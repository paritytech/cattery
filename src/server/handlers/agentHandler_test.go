package handlers

import (
	"bytes"
	"cattery/lib/agentBinaries"
	"cattery/lib/config"
	"cattery/lib/messages"
	"cattery/lib/restarter"
	restarterRepo "cattery/lib/restarter/repositories"
	"cattery/lib/scaleSetClient"
	"cattery/lib/scaleSetPoller"
	"cattery/lib/testutil"
	"cattery/lib/trays"
	"cattery/lib/trays/providers"
	"cattery/lib/trayManager"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Mock provider factory ---

type mockProvider struct {
	cleanErr error
}

func (m *mockProvider) GetProviderName() string                             { return "mock" }
func (m *mockProvider) StartDeploy(_ context.Context, _ *trays.Tray) error { return nil }
func (m *mockProvider) WaitDeploy(_ context.Context, _ *trays.Tray) error  { return nil }
func (m *mockProvider) CleanTray(_ context.Context, _ *trays.Tray) error   { return m.cleanErr }

type mockProviderFactory struct {
	provider *mockProvider
}

func (m *mockProviderFactory) GetProvider(_ string) (providers.TrayProvider, error) {
	return m.providerOrDefault(), nil
}
func (m *mockProviderFactory) GetProviderForTray(_ *trays.Tray) (providers.TrayProvider, error) {
	return m.providerOrDefault(), nil
}
func (m *mockProviderFactory) providerOrDefault() *mockProvider {
	if m.provider != nil {
		return m.provider
	}
	return &mockProvider{}
}

// --- Mock restarter repository ---

type mockRestarterRepository struct {
	requests []restarterRepo.RestartRequest
	saveErr  error
}

func (m *mockRestarterRepository) SaveRestartRequest(_ context.Context, workflowRunId int64, orgName string, repoName string) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	m.requests = append(m.requests, restarterRepo.RestartRequest{
		WorkflowRunId: workflowRunId,
		OrgName:       orgName,
		RepoName:      repoName,
		CreatedAt:     time.Now(),
	})
	return nil
}

func (m *mockRestarterRepository) DeleteRestartRequest(_ context.Context, _ int64) error {
	return nil
}

func (m *mockRestarterRepository) GetAllPendingRestartRequests(_ context.Context) ([]restarterRepo.RestartRequest, error) {
	return m.requests, nil
}

var _ restarterRepo.RestarterRepository = (*mockRestarterRepository)(nil)

// --- Helper to create test handlers ---

func setupHandlers(repo *testutil.MockTrayRepository) *Handlers {
	return &Handlers{
		TrayManager:     trayManager.NewTrayManager(repo, &mockProviderFactory{}, nil),
		RestartManager:  restarter.NewWorkflowRestarter(&mockRestarterRepository{}),
		ScaleSetManager: scaleSetPoller.NewManager(),
		JitRegistry:     scaleSetClient.NewJitRegistry(),
	}
}

func setupHandlersWithRestarter(repo *testutil.MockTrayRepository, restarterRepo *mockRestarterRepository) *Handlers {
	return &Handlers{
		TrayManager:     trayManager.NewTrayManager(repo, &mockProviderFactory{}, nil),
		RestartManager:  restarter.NewWorkflowRestarter(restarterRepo),
		ScaleSetManager: scaleSetPoller.NewManager(),
		JitRegistry:     scaleSetClient.NewJitRegistry(),
	}
}

func setupHandlersWithProvider(repo *testutil.MockTrayRepository, prov *mockProvider) *Handlers {
	return &Handlers{
		TrayManager:     trayManager.NewTrayManager(repo, &mockProviderFactory{provider: prov}, nil),
		RestartManager:  restarter.NewWorkflowRestarter(&mockRestarterRepository{}),
		ScaleSetManager: scaleSetPoller.NewManager(),
		JitRegistry:     scaleSetClient.NewJitRegistry(),
	}
}

// --- AgentPing tests ---

func TestAgentPing_TrayNotFound(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

	req := httptest.NewRequest("POST", "/agent/nonexistent/ping", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "unknown agent")
}

func TestAgentPing_TrayRunning(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:            "tray-1",
		Status:        trays.TrayStatusRunning,
		StatusChanged: time.Now(),
	}
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

	req := httptest.NewRequest("POST", "/agent/tray-1/ping", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var resp messages.PingResponse
	err := json.NewDecoder(w.Body).Decode(&resp)
	assert.NoError(t, err)
	assert.False(t, resp.Terminate)
}

func TestAgentPing_StaleNonRunningTray(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:            "tray-1",
		Status:        trays.TrayStatusRegistered,
		StatusChanged: time.Now().Add(-20 * time.Minute),
	}
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

	req := httptest.NewRequest("POST", "/agent/tray-1/ping", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var resp messages.PingResponse
	err := json.NewDecoder(w.Body).Decode(&resp)
	assert.NoError(t, err)
	assert.True(t, resp.Terminate)
	assert.Contains(t, resp.Message, "not changed in 15 minutes")
}

func TestAgentPing_RecentNonRunningTray(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:            "tray-1",
		Status:        trays.TrayStatusRegistered,
		StatusChanged: time.Now(),
	}
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

	req := httptest.NewRequest("POST", "/agent/tray-1/ping", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var resp messages.PingResponse
	err := json.NewDecoder(w.Body).Decode(&resp)
	assert.NoError(t, err)
	assert.False(t, resp.Terminate)
}

// mockRunnerRemover implements trayManager.RunnerRemover with a fixed answer.
type mockRunnerRemover struct {
	err   error
	calls []int64
}

func (m *mockRunnerRemover) RemoveRunner(_ context.Context, _ string, runnerId int64) error {
	m.calls = append(m.calls, runnerId)
	return m.err
}

// A tray that still reads "registered" may be running a job whose JobStarted
// message is late or lost. GitHub refuses to deregister such a runner, and the
// agent must then be left alone instead of being told to kill the job.
func TestAgentPing_StaleRegisteredTray_ChecksRunner(t *testing.T) {
	tests := []struct {
		name          string
		removeErr     error
		wantTerminate bool
	}{
		{name: "runner busy", removeErr: errors.New("job still running")},
		{name: "runner deregistered", wantTerminate: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.NewMockTrayRepository()
			repo.Trays["tray-1"] = &trays.Tray{
				Id:             "tray-1",
				TrayTypeName:   "t1",
				GitHubRunnerId: 99,
				Status:         trays.TrayStatusRegistered,
				StatusChanged:  time.Now().Add(-20 * time.Minute),
			}
			remover := &mockRunnerRemover{err: tc.removeErr}
			h := setupHandlers(repo)
			h.TrayManager = trayManager.NewTrayManager(repo, &mockProviderFactory{}, remover)

			mux := http.NewServeMux()
			mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

			req := httptest.NewRequest("POST", "/agent/tray-1/ping", nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)

			require.Equal(t, http.StatusOK, w.Code)

			var resp messages.PingResponse
			require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
			assert.Equal(t, tc.wantTerminate, resp.Terminate)
			assert.Equal(t, []int64{99}, remover.calls)

			if tc.wantTerminate {
				assert.Empty(t, repo.Trays, "the tray is removed before the agent is told to stop")
			} else if assert.Contains(t, repo.Trays, "tray-1") {
				assert.Equal(t, trays.TrayStatusRegistered, repo.Trays["tray-1"].Status, "a kept tray must be left untouched")
			}
		})
	}
}

// --- AgentUnregister tests ---

func TestAgentUnregister_TrayNotFound(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/unregister", h.AgentUnregister)

	req := httptest.NewRequest("POST", "/agent/nonexistent/unregister", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestAgentUnregister_InvalidBody(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{Id: "tray-1", Status: trays.TrayStatusRunning}
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/unregister", h.AgentUnregister)

	req := httptest.NewRequest("POST", "/agent/tray-1/unregister", bytes.NewBufferString("not json"))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestAgentUnregister_OversizedBodyHasNoEffect(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:            "tray-1",
		Status:        trays.TrayStatusRunning,
		WorkflowRunId: 123,
		GitHubOrgName: "test-org",
		Repository:    "test-org/repo",
		ProviderData:  map[string]string{},
	}
	restarterRepository := &mockRestarterRepository{}
	h := setupHandlersWithRestarter(repo, restarterRepository)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/unregister", h.AgentUnregister)

	// Valid apart from its size: it would delete the tray and request a restart.
	body, _ := json.Marshal(messages.UnregisterRequest{
		Reason:  messages.UnregisterReasonPreempted,
		Message: strings.Repeat("a", 2<<20),
	})
	req := httptest.NewRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, repo.Trays, "tray-1")
	assert.Empty(t, restarterRepository.requests)
}

func TestAgentUnregister_Success_RowDeleted(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:           "tray-1",
		Status:       trays.TrayStatusRunning,
		ProviderData: map[string]string{},
	}
	h := setupHandlersWithProvider(repo, &mockProvider{})

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/unregister", h.AgentUnregister)

	body, _ := json.Marshal(messages.UnregisterRequest{Reason: messages.UnregisterReasonDone})
	req := httptest.NewRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, repo.Trays, "row removed when cleanup succeeds")
}

func TestAgentUnregister_Returns200_EvenWhenCleanupFails(t *testing.T) {
	// Load-bearing for the new lifecycle: when CleanTray fails, the agent
	// (which is shutting down anyway) must still see a successful HTTP
	// response. The row is left in deleting status for the stale handler
	// to retry. Returning 500 here used to break agents that retried
	// unregister on error.
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:           "tray-1",
		Status:       trays.TrayStatusRunning,
		ProviderData: map[string]string{},
	}
	h := setupHandlersWithProvider(repo, &mockProvider{
		cleanErr: errors.New("cloud API rate limit"),
	})

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/unregister", h.AgentUnregister)

	body, _ := json.Marshal(messages.UnregisterRequest{Reason: messages.UnregisterReasonDone})
	req := httptest.NewRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code, "cleanup failure must not propagate to the agent")
	require.Contains(t, repo.Trays, "tray-1", "row must remain so stale handler can retry")
	assert.Equal(t, trays.TrayStatusDeleting, repo.Trays["tray-1"].Status,
		"row must be marked deleting even though cleanup failed")
}

// --- AgentInterrupt tests ---

func TestAgentInterrupt_TrayNotFound(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/interrupt", h.AgentInterrupt)

	req := httptest.NewRequest("POST", "/agent/nonexistent/interrupt", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestAgentInterrupt_Success(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:            "tray-1",
		WorkflowRunId: 123,
		GitHubOrgName: "test-org",
		Repository:    "test-org/repo",
	}
	restarterRepository := &mockRestarterRepository{}
	h := setupHandlersWithRestarter(repo, restarterRepository)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/interrupt", h.AgentInterrupt)

	req := httptest.NewRequest("POST", "/agent/tray-1/interrupt", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Len(t, restarterRepository.requests, 1)
	assert.Equal(t, int64(123), restarterRepository.requests[0].WorkflowRunId)
}

func TestAgentInterrupt_IdleTraySkipsRequest(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:            "tray-1",
		GitHubOrgName: "test-org",
		Repository:    "test-org/repo",
		// no WorkflowRunId: preempted before picking up a job
	}
	restarterRepository := &mockRestarterRepository{}
	h := setupHandlersWithRestarter(repo, restarterRepository)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/interrupt", h.AgentInterrupt)

	req := httptest.NewRequest("POST", "/agent/tray-1/interrupt", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, restarterRepository.requests, "a tray without a job must not create a restart request")
}

func TestAgentUnregister_PreemptedRequestsRestart(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:            "tray-1",
		Status:        trays.TrayStatusRunning,
		WorkflowRunId: 123,
		GitHubOrgName: "test-org",
		Repository:    "test-org/repo",
		ProviderData:  map[string]string{},
	}
	restarterRepository := &mockRestarterRepository{}
	h := setupHandlersWithRestarter(repo, restarterRepository)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/unregister", h.AgentUnregister)

	body, _ := json.Marshal(messages.UnregisterRequest{Reason: messages.UnregisterReasonPreempted})
	req := httptest.NewRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, repo.Trays)
	assert.Len(t, restarterRepository.requests, 1, "a preempted unregister must schedule a restart")
	assert.Equal(t, int64(123), restarterRepository.requests[0].WorkflowRunId)
	assert.Equal(t, "test-org/repo", restarterRepository.requests[0].RepoName)
}

func TestAgentUnregister_PreemptedIdleTraySkipsRestart(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:           "tray-1",
		Status:       trays.TrayStatusRunning,
		ProviderData: map[string]string{},
	}
	restarterRepository := &mockRestarterRepository{}
	h := setupHandlersWithRestarter(repo, restarterRepository)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/unregister", h.AgentUnregister)

	body, _ := json.Marshal(messages.UnregisterRequest{Reason: messages.UnregisterReasonPreempted})
	req := httptest.NewRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, restarterRepository.requests)
}

func TestAgentUnregister_SigTermWithJobRequestsRestart(t *testing.T) {
	// The VM was stopped under a running job without the shutdown handler
	// noticing a preemption (e.g. parity-int-ubuntu-xl-91e787182e6fa6ed,
	// 2026-09-09): the job is lost either way, so it must be re-run.
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:            "tray-1",
		Status:        trays.TrayStatusRunning,
		WorkflowRunId: 123,
		GitHubOrgName: "test-org",
		Repository:    "test-org/repo",
		ProviderData:  map[string]string{},
	}
	restarterRepository := &mockRestarterRepository{}
	h := setupHandlersWithRestarter(repo, restarterRepository)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/unregister", h.AgentUnregister)

	body, _ := json.Marshal(messages.UnregisterRequest{Reason: messages.UnregisterReasonSigTerm})
	req := httptest.NewRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Len(t, restarterRepository.requests, 1, "a signal-stopped agent with a running job must schedule a restart")
	assert.Equal(t, int64(123), restarterRepository.requests[0].WorkflowRunId)
}

func TestAgentUnregister_OtherReasonsDoNotRequestRestart(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	restarterRepository := &mockRestarterRepository{}
	h := setupHandlersWithRestarter(repo, restarterRepository)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/unregister", h.AgentUnregister)

	for _, reason := range []messages.UnregisterReason{messages.UnregisterReasonDone, messages.UnregisterReasonControllerKill, messages.UnregisterReasonUnknown} {
		repo.Trays["tray-1"] = &trays.Tray{
			Id:            "tray-1",
			Status:        trays.TrayStatusRunning,
			WorkflowRunId: 123,
			GitHubOrgName: "test-org",
			Repository:    "test-org/repo",
			ProviderData:  map[string]string{},
		}
		body, _ := json.Marshal(messages.UnregisterRequest{Reason: reason})
		req := httptest.NewRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	}
	assert.Empty(t, restarterRepository.requests, "only preemption and signal shutdowns schedule a restart")
}

// --- AgentDownloadBinary tests ---

// foreignPlatform returns a supported platform other than the test host's, so
// the binary is looked up in the folder instead of being the test executable.
func foreignPlatform() (string, string) {
	if runtime.GOOS == "linux" && runtime.GOARCH == "arm64" {
		return "linux", "amd64"
	}
	return "linux", "arm64"
}

func setupDownloadMux(t *testing.T) (*http.ServeMux, string) {
	t.Helper()
	dir := t.TempDir()
	h := &Handlers{
		AgentBinaries: agentBinaries.NewStore(config.AgentBinariesConfig{Dir: dir}, "1.2.3"),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /agent/download", h.AgentDownloadBinary)
	return mux, dir
}

func TestAgentDownloadBinary_NoParamsServesOwnExecutable(t *testing.T) {
	mux, _ := setupDownloadMux(t)

	req := httptest.NewRequest("GET", "/agent/download", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	executable, err := os.Executable()
	require.NoError(t, err)
	info, err := os.Stat(executable)
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.EqualValues(t, info.Size(), w.Body.Len())
}

func TestAgentDownloadBinary_ForeignPlatformFromFolder(t *testing.T) {
	mux, dir := setupDownloadMux(t)
	goos, goarch := foreignPlatform()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, agentBinaries.AssetName(goos, goarch, "1.2.3")), []byte("foreign binary"), 0o755))

	req := httptest.NewRequest("GET", "/agent/download?os="+goos+"&arch="+goarch, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "foreign binary", w.Body.String())
	assert.Equal(t, `attachment; filename="cattery"`, w.Header().Get("Content-Disposition"))
}

func TestAgentDownloadBinary_WindowsBinaryKeepsExeName(t *testing.T) {
	if runtime.GOOS == "windows" && runtime.GOARCH == "arm64" {
		t.Skip("windows/arm64 is the test host's own platform")
	}
	mux, dir := setupDownloadMux(t)
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, agentBinaries.AssetName("windows", "arm64", "1.2.3")), []byte("exe"), 0o755))

	req := httptest.NewRequest("GET", "/agent/download?os=Windows_NT&arch=ARM64", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "exe", w.Body.String())
	assert.Equal(t, `attachment; filename="cattery.exe"`, w.Header().Get("Content-Disposition"))
}

func TestAgentDownloadBinary_UnsupportedPlatform(t *testing.T) {
	mux, _ := setupDownloadMux(t)

	req := httptest.NewRequest("GET", "/agent/download?os=linux&arch=bogus", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestAgentDownloadBinary_NotAvailable(t *testing.T) {
	mux, _ := setupDownloadMux(t)
	goos, goarch := foreignPlatform()

	req := httptest.NewRequest("GET", "/agent/download?os="+goos+"&arch="+goarch, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), agentBinaries.AssetName(goos, goarch, "1.2.3"))
}

// --- writeResponse tests ---

func TestWriteResponse(t *testing.T) {
	w := httptest.NewRecorder()
	resp := &messages.PingResponse{Terminate: false, Message: "ok"}

	logger := log.WithField("test", true)
	writeResponse(w, resp, logger)

	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))

	var decoded messages.PingResponse
	err := json.NewDecoder(w.Body).Decode(&decoded)
	assert.NoError(t, err)
	assert.False(t, decoded.Terminate)
	assert.Equal(t, "ok", decoded.Message)
}

// --- AgentRegister tests ---

func TestAgentRegister_UnknownTray(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /agent/register/{id}", h.AgentRegister)

	req := httptest.NewRequest("GET", "/agent/register/nonexistent", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "unknown agent")
}

// stubJitGenerator issues runner 42. onIssued runs once the runner exists on
// GitHub; removed lists the runners deregistered again.
type stubJitGenerator struct {
	onIssued func()
	removed  []int64
}

func (s *stubJitGenerator) GenerateJitRunnerConfig(_ context.Context, runnerName string) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	if s.onIssued != nil {
		s.onIssued()
	}
	return &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner:           &scaleset.RunnerReference{ID: 42, Name: runnerName},
		EncodedJITConfig: "jit-config",
	}, nil
}

func (s *stubJitGenerator) RemoveRunner(_ context.Context, runnerId int64) error {
	s.removed = append(s.removed, runnerId)
	return nil
}

// setupRegister serves AgentRegister for one tray, "tray-1", that has not
// registered yet, wired to gen the way the server wires the JIT registry.
func setupRegister(t *testing.T, gen *stubJitGenerator) (*testutil.MockTrayRepository, *http.ServeMux) {
	config.SetForTest(t, &config.CatteryConfig{
		TrayTypes: []*config.TrayType{{Name: "t1", Provider: "mock", GitHubOrg: "org"}},
	})

	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{Id: "tray-1", TrayTypeName: "t1", Status: trays.TrayStatusCreating}

	h := setupHandlers(repo)
	h.JitRegistry.Register("t1", gen)
	h.TrayManager = trayManager.NewTrayManager(repo, &mockProviderFactory{}, h.JitRegistry)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /agent/register/{id}", h.AgentRegister)
	return repo, mux
}

// An agent that drops its connection once GitHub has issued the runner must
// not keep that runner from being recorded.
func TestAgentRegister_ClientGone_RunnerStillRecorded(t *testing.T) {
	ctx, clientGone := context.WithCancel(context.Background())
	gen := &stubJitGenerator{onIssued: clientGone}
	repo, mux := setupRegister(t, gen)

	req := httptest.NewRequest("GET", "/agent/register/tray-1", nil).WithContext(ctx)
	mux.ServeHTTP(httptest.NewRecorder(), req)

	assert.Equal(t, trays.TrayStatusRegistered, repo.Trays["tray-1"].Status)
	assert.Equal(t, int64(42), repo.Trays["tray-1"].GitHubRunnerId)
	assert.Empty(t, gen.removed)
}

// A runner that could not be recorded is deregistered, and its credential is
// not sent.
func TestAgentRegister_NotRecorded_NoCredential(t *testing.T) {
	gen := &stubJitGenerator{}
	repo, mux := setupRegister(t, gen)
	gen.onIssued = func() { repo.UpdateErr = errors.New("db error") }

	req := httptest.NewRequest("GET", "/agent/register/tray-1", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.NotContains(t, w.Body.String(), "jit-config")
	assert.Equal(t, []int64{42}, gen.removed)
}

// --- authenticateAgent tests ---

func TestAuthenticateAgent_NoSecretAndTrayExists(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{Id: "tray-1"}
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

	req := httptest.NewRequest("POST", "/agent/tray-1/ping", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestAuthenticateAgent_NoSecretAndTrayMissing(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

	req := httptest.NewRequest("POST", "/agent/nonexistent/ping", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestAuthenticateAgent_ValidTokenAndTrayExists(t *testing.T) {
	config.SetForTest(t, &config.CatteryConfig{
		Server: config.ServerConfig{AgentSecret: "test-secret-123"},
	})

	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{Id: "tray-1", Status: trays.TrayStatusRunning}
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

	req := httptest.NewRequest("POST", "/agent/tray-1/ping", nil)
	req.Header.Set("Authorization", "Bearer test-secret-123")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestAuthenticateAgent_MissingHeader(t *testing.T) {
	config.SetForTest(t, &config.CatteryConfig{
		Server: config.ServerConfig{AgentSecret: "test-secret-123"},
	})

	repo := testutil.NewMockTrayRepository()
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

	req := httptest.NewRequest("POST", "/agent/tray-1/ping", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestAuthenticateAgent_WrongSecret(t *testing.T) {
	config.SetForTest(t, &config.CatteryConfig{
		Server: config.ServerConfig{AgentSecret: "test-secret-123"},
	})

	repo := testutil.NewMockTrayRepository()
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

	req := httptest.NewRequest("POST", "/agent/tray-1/ping", nil)
	req.Header.Set("Authorization", "Bearer wrong-secret")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}
