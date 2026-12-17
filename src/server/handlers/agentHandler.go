package handlers

import (
	"cattery/lib/agentBinaries"
	"cattery/lib/agents"
	"cattery/lib/config"
	"cattery/lib/messages"
	"cattery/lib/metrics"
	"cattery/lib/trayManager"
	"cattery/lib/trays"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

// AgentRegister is a handler for agent registration requests
func (h *Handlers) AgentRegister(responseWriter http.ResponseWriter, r *http.Request) {

	logger := log.WithFields(log.Fields{
		"handler": "agent",
		"call":    "AgentRegister",
	})

	logger.Tracef("AgentRegister: %s %s", r.Method, r.URL.Path)

	_, code, errMsg := h.authenticateAgent(r)
	if code != 0 {
		logger.Warn(errMsg)
		http.Error(responseWriter, errMsg, code)
		return
	}

	agentId := r.PathValue("id")

	logger = logger.WithFields(log.Fields{
		"agentId": agentId,
	})

	logger.Debug("Agent registration request")

	tray, err := h.TrayManager.Registering(r.Context(), agentId)
	if errors.Is(err, trayManager.ErrAlreadyRegistered) {
		logger.Warnf("Registration refused: %v", err)
		http.Error(responseWriter, "agent is already registered", http.StatusConflict)
		return
	}
	if err != nil {
		errMsg := fmt.Sprintf("Failed to update tray status for agent '%s': %v", agentId, err)
		logger.Error(errMsg)
		http.Error(responseWriter, errMsg, http.StatusInternalServerError)
		return
	}

	trayType := config.Get().GetTrayType(tray.TrayTypeName)
	if trayType == nil {
		errMsg := fmt.Sprintf("Tray type '%s' not found", tray.TrayTypeName)
		logger.Error(errMsg)
		http.Error(responseWriter, errMsg, http.StatusInternalServerError)
		return
	}
	logger = logger.WithFields(log.Fields{"trayType": trayType.Name})

	logger.Debugf("Found tray %s for agent %s, with organization %s", tray.Id, agentId, tray.GitHubOrgName)

	jitGenerator := h.JitRegistry.Get(trayType.Name)
	if jitGenerator == nil {
		errMsg := fmt.Sprintf("No JIT generator found for tray type '%s'", trayType.Name)
		logger.Error(errMsg)
		http.Error(responseWriter, errMsg, http.StatusInternalServerError)
		return
	}

	jitRunnerConfig, err := jitGenerator.GenerateJitRunnerConfig(r.Context(), tray.Id)
	if err != nil {
		logger.Errorf("Failed to generate jitRunnerConfig: %v", err)
		http.Error(responseWriter, "Failed to generate jitRunnerConfig", http.StatusInternalServerError)
		return
	}

	jitConfig := jitRunnerConfig.EncodedJITConfig
	runnerId := int64(jitRunnerConfig.Runner.ID)

	// The registration is saved before the JIT config leaves the server, and
	// only the request that saved it hands the config out. That is what keeps
	// a tray to one registration when its requests race, or when the save
	// fails.
	if _, err = h.TrayManager.Registered(r.Context(), agentId, runnerId); err != nil {
		// The config is dropped, so its runner must not stay on GitHub: it
		// would hold the tray's name and a retry could not get another. An
		// agent that went away is one reason to end up here, and it cancels
		// the request context, so the removal must not depend on it.
		// RemoveRunner sets its own timeout.
		if removeErr := jitGenerator.RemoveRunner(context.WithoutCancel(r.Context()), runnerId); removeErr != nil {
			logger.Warnf("Failed to remove runner %d of a dropped registration: %v", runnerId, removeErr)
		}

		if errors.Is(err, trayManager.ErrAlreadyRegistered) {
			logger.Warnf("Registration refused: %v", err)
			http.Error(responseWriter, "agent is already registered", http.StatusConflict)
			return
		}
		logger.Errorf("Failed to save registration: %v", err)
		http.Error(responseWriter, "Failed to save registration", http.StatusInternalServerError)
		return
	}

	newAgent := agents.Agent{
		AgentId:  agentId,
		RunnerId: runnerId,
		Shutdown: trayType.Shutdown,
	}

	registerResponse := messages.RegisterResponse{
		Agent:     newAgent,
		JitConfig: jitConfig,
	}

	responseWriter.Header().Set("Content-Type", "application/json")
	if err = json.NewEncoder(responseWriter).Encode(registerResponse); err != nil {
		// Response headers already sent; can only log, not send http.Error
		logger.Errorf("Failed to encode response: %v", err)
		return
	}

	logger.Infof("Agent %s registered with runner ID %d", agentId, newAgent.RunnerId)
}

// authenticateAgent verifies the tray exists and, unless server.agentAuth is
// off, that the request carries that tray's own token as a Bearer token.
// Returns the tray on success, or (nil, statusCode, errorMessage) on failure.
//
// The token is per tray, so a caller can only act on the tray it was issued
// for. It is not a secret from the job running on that tray.
func (h *Handlers) authenticateAgent(r *http.Request) (*trays.Tray, int, string) {
	tray, err := h.TrayManager.GetTrayById(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, http.StatusInternalServerError, "failed to look up agent"
	}
	if tray == nil {
		return nil, http.StatusNotFound, "unknown agent"
	}

	if !config.Get().Server.IsAgentAuthEnabled() {
		return tray, 0, ""
	}

	header := r.Header.Get("Authorization")
	if header == "" {
		return nil, http.StatusUnauthorized, "missing Authorization header"
	}

	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		return nil, http.StatusUnauthorized, "invalid Authorization header format"
	}

	if !tray.CheckToken(token) {
		return nil, http.StatusUnauthorized, "invalid agent token"
	}

	return tray, 0, ""
}

// AgentUnregister is a handler for agent unregister requests
func (h *Handlers) AgentUnregister(responseWriter http.ResponseWriter, r *http.Request) {
	logger := log.WithFields(log.Fields{
		"handler": "agent",
		"call":    "AgentUnregister",
	})

	logger.Tracef("AgentUnregister: %s %s", r.Method, r.URL.Path)

	tray, code, errMsg := h.authenticateAgent(r)
	if code != 0 {
		logger.Warn(errMsg)
		http.Error(responseWriter, errMsg, code)
		return
	}

	unregisterRequest := messages.UnregisterRequest{}
	r.Body = http.MaxBytesReader(responseWriter, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&unregisterRequest); err != nil {
		decodeErr := fmt.Sprintf("Failed to decode unregister request for trayId '%s': %v", tray.Id, err)
		logger.Error(decodeErr)
		http.Error(responseWriter, decodeErr, http.StatusBadRequest)
		return
	}

	logger = logger.WithFields(log.Fields{
		"trayId": tray.Id,
	})

	logger.Tracef("Agent unregister request")

	// A preempted agent normally has its restart requested by the VM's
	// shutdown handler via /agent/interrupt before it gets here, but that
	// handler races the ACPI power-off systemd starts at the same moment and
	// can be killed first. Requesting here too is idempotent (upsert by run
	// id) and must happen before the tray, and its workflow run id, is
	// deleted. Failure is logged only: the agent is shutting down regardless.
	//
	// SigTerm is treated the same: the agent only receives a signal while
	// its listener is still running, so if the tray has a job that job is in
	// progress and about to fail with "runner lost communication". Whatever
	// stopped the VM (a preemption the handler missed, a host event, a
	// manual delete), re-running the failed job is the right outcome.
	if unregisterRequest.Reason == messages.UnregisterReasonPreempted ||
		unregisterRequest.Reason == messages.UnregisterReasonSigTerm {
		_ = h.requestRestartForTray(r.Context(), logger, tray)
	}

	_, deleteErr := h.TrayManager.DeleteTray(r.Context(), tray)

	if deleteErr != nil {
		logger.Errorf("Failed to delete tray: %v", deleteErr)
		http.Error(responseWriter, "Failed to delete tray", http.StatusInternalServerError)
		return
	}

	logger.Infof("Agent %s unregistered, reason: %d", unregisterRequest.Agent.AgentId, unregisterRequest.Reason)

	if unregisterRequest.Reason == messages.UnregisterReasonPreempted {
		metrics.PreemptedTraysInc(tray.GitHubOrgName, tray.TrayTypeName)
	}

	responseWriter.WriteHeader(http.StatusOK)
}

// agentDownloadTimeout bounds AgentDownloadBinary: the wait for an on-demand
// download plus sending the binary to a tray on a slow link.
const agentDownloadTimeout = 10 * time.Minute

// AgentDownloadBinary serves the cattery binary a tray runs its agent from.
//
// The optional `os` and `arch` query parameters select the platform; each
// defaults to the server's own. They accept Go names (linux, arm64) as well as
// raw `uname -s` / `uname -m` output (Linux, aarch64, x86_64), so a bootstrap
// script can pass those through unchanged.
func (h *Handlers) AgentDownloadBinary(responseWriter http.ResponseWriter, r *http.Request) {
	logger := log.WithFields(log.Fields{
		"handler": "agent",
		"call":    "AgentDownloadBinary",
	})

	// Replaces the server's write timeout, which is too short for this route.
	// Not supported by every ResponseWriter (tests), hence the ignored error.
	_ = http.NewResponseController(responseWriter).SetWriteDeadline(time.Now().Add(agentDownloadTimeout))

	query := r.URL.Query()

	binaryPath, err := h.AgentBinaries.Path(r.Context(), query.Get("os"), query.Get("arch"))
	if err != nil {
		if r.Context().Err() != nil {
			// The tray went away while waiting; nobody is left to answer.
			logger.Debugf("Agent binary request os=%q arch=%q abandoned: %v", query.Get("os"), query.Get("arch"), err)
			return
		}

		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, agentBinaries.ErrUnsupportedPlatform):
			code = http.StatusBadRequest
		case errors.Is(err, agentBinaries.ErrNotAvailable):
			code = http.StatusNotFound
		case errors.Is(err, agentBinaries.ErrDownloadFailed):
			code = http.StatusBadGateway
		}

		logger.Warnf("Agent binary request os=%q arch=%q failed: %v", query.Get("os"), query.Get("arch"), err)
		http.Error(responseWriter, err.Error(), code)
		return
	}

	filename := "cattery"
	if strings.EqualFold(filepath.Ext(binaryPath), ".exe") {
		filename += ".exe"
	}

	responseWriter.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", filename))
	http.ServeFile(responseWriter, r, binaryPath)
}

func (h *Handlers) AgentPing(responseWriter http.ResponseWriter, r *http.Request) {
	logger := log.WithFields(log.Fields{
		"handler": "agent",
		"call":    "AgentPing",
	})

	logger.Tracef("AgentPing: %s %s", r.Method, r.URL.Path)

	tray, code, authErr := h.authenticateAgent(r)
	if code != 0 {
		logger.Warn(authErr)
		http.Error(responseWriter, authErr, code)
		return
	}

	pingResponse := &messages.PingResponse{
		Terminate: false,
		Message:   "",
	}

	if tray.Status == trays.TrayStatusRunning {
		writeResponse(responseWriter, pingResponse, logger)
		return
	}

	if time.Now().UTC().Sub(tray.StatusChanged) > time.Minute*15 {
		// The status may only be lagging behind a job that is already running.
		// DeleteTray checks that with GitHub, so the agent is told to stop only
		// once its tray is really being removed.
		if _, err := h.TrayManager.DeleteTray(r.Context(), tray); err != nil {
			logger.Warnf("Tray '%s' status not changed in 15 minutes, but it was not deleted: %v", tray.Id, err)
			writeResponse(responseWriter, pingResponse, logger)
			return
		}

		errMsg := fmt.Sprintf("Tray '%s' status not changed in 15 minutes", tray.Id)
		logger.Error(errMsg)

		pingResponse.Terminate = true
		pingResponse.Message = errMsg
		writeResponse(responseWriter, pingResponse, logger)
		return
	}

	writeResponse(responseWriter, pingResponse, logger)
}

func writeResponse(responseWriter http.ResponseWriter, pingResponse any, logger *log.Entry) {
	responseWriter.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(responseWriter).Encode(pingResponse); err != nil {
		logger.Errorf("Failed to encode ping response: %v", err)
		http.Error(responseWriter, "Failed to encode response", http.StatusInternalServerError)
		return
	}
}

func (h *Handlers) AgentInterrupt(responseWriter http.ResponseWriter, r *http.Request) {
	logger := log.WithFields(log.Fields{
		"handler": "agent",
		"call":    "AgentRestart",
	})

	logger.Tracef("AgentRestart: %s %s", r.Method, r.URL.Path)

	tray, code, errMsg := h.authenticateAgent(r)
	if code != 0 {
		logger.Warn(errMsg)
		http.Error(responseWriter, errMsg, code)
		return
	}

	logger = logger.WithFields(log.Fields{
		"agentId": tray.Id,
	})

	logger.Debug("Agent restart request with id " + tray.Id)

	if err := h.requestRestartForTray(r.Context(), logger, tray); err != nil {
		http.Error(responseWriter, "Failed to request restart", http.StatusInternalServerError)
		return
	}
}

// requestRestartForTray schedules a workflow restart for the job running on
// the tray. A tray that has not picked up a job yet (WorkflowRunId 0) has
// nothing to restart; saving a request for it would make the poller hit
// GitHub with run id 0 every 30s until the request expires.
func (h *Handlers) requestRestartForTray(ctx context.Context, logger *log.Entry, tray *trays.Tray) error {
	if tray.WorkflowRunId == 0 {
		logger.Infof("Tray %s has no workflow run assigned, nothing to restart", tray.Id)
		return nil
	}

	if err := h.RestartManager.RequestRestart(ctx, tray.WorkflowRunId, tray.GitHubOrgName, tray.Repository); err != nil {
		logger.Errorf("Failed to request restart for workflow %d: %v", tray.WorkflowRunId, err)
		return err
	}
	return nil
}
