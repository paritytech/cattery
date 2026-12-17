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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

// --- Agent token helpers ---

// testToken is the agent token of the trays these tests seed with
// testTokenHash. agentRequest sends it, so the handlers under test run with
// the tray token check on, as they do by default.
const testToken = "test-token"

var testTokenHash = trays.HashToken(testToken)

func agentRequest(method string, target string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.Header.Set("Authorization", "Bearer "+testToken)
	return req
}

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

	req := agentRequest("POST", "/agent/nonexistent/ping", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "unknown agent")
}

func TestAgentPing_TrayRunning(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		TokenHash:     testTokenHash,
		Id:            "tray-1",
		Status:        trays.TrayStatusRunning,
		StatusChanged: time.Now(),
	}
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

	req := agentRequest("POST", "/agent/tray-1/ping", nil)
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
		TokenHash:     testTokenHash,
		Id:            "tray-1",
		Status:        trays.TrayStatusRegistered,
		StatusChanged: time.Now().Add(-20 * time.Minute),
	}
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

	req := agentRequest("POST", "/agent/tray-1/ping", nil)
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
		TokenHash:     testTokenHash,
		Id:            "tray-1",
		Status:        trays.TrayStatusRegistered,
		StatusChanged: time.Now(),
	}
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/ping", h.AgentPing)

	req := agentRequest("POST", "/agent/tray-1/ping", nil)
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
				TokenHash:      testTokenHash,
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

			req := agentRequest("POST", "/agent/tray-1/ping", nil)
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

	req := agentRequest("POST", "/agent/nonexistent/unregister", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestAgentUnregister_InvalidBody(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{TokenHash: testTokenHash, Id: "tray-1", Status: trays.TrayStatusRunning}
	h := setupHandlers(repo)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/unregister", h.AgentUnregister)

	req := agentRequest("POST", "/agent/tray-1/unregister", bytes.NewBufferString("not json"))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestAgentUnregister_OversizedBodyHasNoEffect(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		TokenHash:     testTokenHash,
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
	req := agentRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, repo.Trays, "tray-1")
	assert.Empty(t, restarterRepository.requests)
}

func TestAgentUnregister_Success_RowDeleted(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		TokenHash:    testTokenHash,
		Id:           "tray-1",
		Status:       trays.TrayStatusRunning,
		ProviderData: map[string]string{},
	}
	h := setupHandlersWithProvider(repo, &mockProvider{})

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/unregister", h.AgentUnregister)

	body, _ := json.Marshal(messages.UnregisterRequest{Reason: messages.UnregisterReasonDone})
	req := agentRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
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
		TokenHash:    testTokenHash,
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
	req := agentRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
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

	req := agentRequest("POST", "/agent/nonexistent/interrupt", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestAgentInterrupt_Success(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		TokenHash:     testTokenHash,
		Id:            "tray-1",
		WorkflowRunId: 123,
		GitHubOrgName: "test-org",
		Repository:    "test-org/repo",
	}
	restarterRepository := &mockRestarterRepository{}
	h := setupHandlersWithRestarter(repo, restarterRepository)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/interrupt", h.AgentInterrupt)

	req := agentRequest("POST", "/agent/tray-1/interrupt", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Len(t, restarterRepository.requests, 1)
	assert.Equal(t, int64(123), restarterRepository.requests[0].WorkflowRunId)
}

func TestAgentInterrupt_IdleTraySkipsRequest(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		TokenHash:     testTokenHash,
		Id:            "tray-1",
		GitHubOrgName: "test-org",
		Repository:    "test-org/repo",
		// no WorkflowRunId: preempted before picking up a job
	}
	restarterRepository := &mockRestarterRepository{}
	h := setupHandlersWithRestarter(repo, restarterRepository)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/interrupt", h.AgentInterrupt)

	req := agentRequest("POST", "/agent/tray-1/interrupt", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, restarterRepository.requests, "a tray without a job must not create a restart request")
}

func TestAgentUnregister_PreemptedRequestsRestart(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		TokenHash:     testTokenHash,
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
	req := agentRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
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
		TokenHash:    testTokenHash,
		Id:           "tray-1",
		Status:       trays.TrayStatusRunning,
		ProviderData: map[string]string{},
	}
	restarterRepository := &mockRestarterRepository{}
	h := setupHandlersWithRestarter(repo, restarterRepository)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/{id}/unregister", h.AgentUnregister)

	body, _ := json.Marshal(messages.UnregisterRequest{Reason: messages.UnregisterReasonPreempted})
	req := agentRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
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
		TokenHash:     testTokenHash,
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
	req := agentRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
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
			TokenHash:     testTokenHash,
			Id:            "tray-1",
			Status:        trays.TrayStatusRunning,
			WorkflowRunId: 123,
			GitHubOrgName: "test-org",
			Repository:    "test-org/repo",
			ProviderData:  map[string]string{},
		}
		body, _ := json.Marshal(messages.UnregisterRequest{Reason: reason})
		req := agentRequest("POST", "/agent/tray-1/unregister", bytes.NewReader(body))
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

	req := agentRequest("GET", "/agent/register/nonexistent", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "unknown agent")
}

// stubJitGenerator hands out a JIT config to every caller, each for a new
// runner id starting at 42. Unlike GitHub it does not refuse a second runner
// with the same name, so the tests see what the server alone guarantees.
type stubJitGenerator struct {
	mu      sync.Mutex
	issued  int
	removed []int64
	// onGenerate, when set, runs in every GenerateJitRunnerConfig call before
	// it returns.
	onGenerate func()
}

func (s *stubJitGenerator) GenerateJitRunnerConfig(_ context.Context, runnerName string) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	s.mu.Lock()
	s.issued++
	runnerId := 41 + s.issued
	s.mu.Unlock()

	if s.onGenerate != nil {
		s.onGenerate()
	}
	return &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner:           &scaleset.RunnerReference{ID: runnerId, Name: runnerName},
		EncodedJITConfig: "jit-config",
	}, nil
}

// RemoveRunner fails on a cancelled context, as a request to GitHub would.
func (s *stubJitGenerator) RemoveRunner(ctx context.Context, runnerId int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removed = append(s.removed, runnerId)
	return nil
}

// A tray gets one runner registration. Its token stays valid for ping and
// unregister, but must not buy a second JIT config: a job can read the token,
// and with a second registration it could run a runner of its own.
func TestAgentRegister_OnlyOnce(t *testing.T) {
	config.SetForTest(t, &config.CatteryConfig{
		TrayTypes: []*config.TrayType{{Name: "t1", Provider: "mock", GitHubOrg: "test-org"}},
	})

	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:           "tray-1",
		TrayTypeName: "t1",
		Status:       trays.TrayStatusCreating,
		TokenHash:    testTokenHash,
	}
	jit := &stubJitGenerator{}
	h := setupHandlers(repo)
	h.JitRegistry.Register("t1", jit)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /agent/register/{id}", h.AgentRegister)

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, agentRequest("GET", "/agent/register/tray-1", nil))

	require.Equal(t, http.StatusOK, w.Code)
	var first messages.RegisterResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&first))
	assert.Equal(t, "jit-config", first.JitConfig)
	assert.Equal(t, trays.TrayStatusRegistered, repo.Trays["tray-1"].Status)

	w = httptest.NewRecorder()
	mux.ServeHTTP(w, agentRequest("GET", "/agent/register/tray-1", nil))

	assert.Equal(t, http.StatusConflict, w.Code)
	assert.NotContains(t, w.Body.String(), "jit-config")
	assert.Equal(t, 1, jit.issued, "no second JIT config may be generated")
	assert.Equal(t, trays.TrayStatusRegistered, repo.Trays["tray-1"].Status, "a refused registration must leave the tray untouched")
}

func TestAgentRegister_RefusedAfterRegistration(t *testing.T) {
	for _, status := range []trays.TrayStatus{trays.TrayStatusRegistered, trays.TrayStatusRunning, trays.TrayStatusDeleting} {
		t.Run(status.String(), func(t *testing.T) {
			repo := testutil.NewMockTrayRepository()
			repo.Trays["tray-1"] = &trays.Tray{Id: "tray-1", Status: status, TokenHash: testTokenHash}
			h := setupHandlers(repo)

			mux := http.NewServeMux()
			mux.HandleFunc("GET /agent/register/{id}", h.AgentRegister)

			w := httptest.NewRecorder()
			mux.ServeHTTP(w, agentRequest("GET", "/agent/register/tray-1", nil))

			assert.Equal(t, http.StatusConflict, w.Code)
			assert.Equal(t, status, repo.Trays["tray-1"].Status)
		})
	}
}

// registerTestSetup seeds tray-1 as a booting tray of type t1 and serves the
// register endpoint with the given JIT generator.
func registerTestSetup(t *testing.T, jit *stubJitGenerator) (*testutil.MockTrayRepository, *http.ServeMux) {
	t.Helper()
	config.SetForTest(t, &config.CatteryConfig{
		TrayTypes: []*config.TrayType{{Name: "t1", Provider: "mock", GitHubOrg: "test-org"}},
	})

	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{
		Id:           "tray-1",
		TrayTypeName: "t1",
		Status:       trays.TrayStatusCreating,
		TokenHash:    testTokenHash,
	}
	h := setupHandlers(repo)
	h.JitRegistry.Register("t1", jit)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /agent/register/{id}", h.AgentRegister)
	return repo, mux
}

// The JIT config is handed out only once the registration is saved. If the
// save fails the config stays on the server, its runner is removed again, and
// the agent's retry gets a new one.
func TestAgentRegister_NoConfigUnlessRegistrationIsSaved(t *testing.T) {
	jit := &stubJitGenerator{}
	repo, mux := registerTestSetup(t, jit)

	// The tray repository goes down after the JIT config was generated.
	jit.onGenerate = func() { repo.UpdateErr = errors.New("mongo unavailable") }

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, agentRequest("GET", "/agent/register/tray-1", nil))

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.NotContains(t, w.Body.String(), "jit-config")
	assert.Equal(t, []int64{42}, jit.removed, "the runner of the dropped config must be removed")
	assert.Equal(t, trays.TrayStatusRegistering, repo.Trays["tray-1"].Status)

	// The repository is back: the retry registers the tray.
	jit.onGenerate = nil
	repo.UpdateErr = nil

	w = httptest.NewRecorder()
	mux.ServeHTTP(w, agentRequest("GET", "/agent/register/tray-1", nil))

	require.Equal(t, http.StatusOK, w.Code)
	var resp messages.RegisterResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	assert.Equal(t, "jit-config", resp.JitConfig)
	assert.Equal(t, int64(43), resp.Agent.RunnerId)
	assert.Equal(t, trays.TrayStatusRegistered, repo.Trays["tray-1"].Status)
	assert.Equal(t, int64(43), repo.Trays["tray-1"].GitHubRunnerId)
}

// An agent that disconnects while it registers cancels the request, and with
// it the save of the registration. The runner of the dropped config must be
// removed all the same, or it keeps the tray's name and no retry can register.
func TestAgentRegister_RemovesRunnerWhenAgentDisconnects(t *testing.T) {
	jit := &stubJitGenerator{}
	repo, mux := registerTestSetup(t, jit)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The agent goes away after the JIT config was generated.
	jit.onGenerate = func() {
		cancel()
		repo.UpdateErr = context.Canceled
	}

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, agentRequest("GET", "/agent/register/tray-1", nil).WithContext(ctx))

	assert.NotContains(t, w.Body.String(), "jit-config")
	assert.Equal(t, []int64{42}, jit.removed)
	assert.Equal(t, trays.TrayStatusRegistering, repo.Trays["tray-1"].Status)
}

// Requests for one tray that arrive together all get past the status check and
// all get a JIT config generated. Only one of them may hand its config out.
func TestAgentRegister_ConcurrentRequestsGetOneConfig(t *testing.T) {
	const requests = 8

	// Every request waits in the generator until all of them are there, so
	// none has saved its registration when the others pass the status check.
	arrived := make(chan struct{}, requests)
	release := make(chan struct{})
	jit := &stubJitGenerator{onGenerate: func() {
		arrived <- struct{}{}
		<-release
	}}
	repo, mux := registerTestSetup(t, jit)

	responses := make([]*httptest.ResponseRecorder, requests)
	var wg sync.WaitGroup
	for i := range responses {
		responses[i] = httptest.NewRecorder()
		wg.Add(1)
		go func() {
			defer wg.Done()
			mux.ServeHTTP(responses[i], agentRequest("GET", "/agent/register/tray-1", nil))
		}()
	}
	for range requests {
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("not every request reached the JIT generator")
		}
	}
	close(release)
	wg.Wait()

	var winner *messages.RegisterResponse
	for _, w := range responses {
		if w.Code == http.StatusOK {
			require.Nil(t, winner, "more than one request got a JIT config")
			winner = &messages.RegisterResponse{}
			require.NoError(t, json.NewDecoder(w.Body).Decode(winner))
			continue
		}
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.NotContains(t, w.Body.String(), "jit-config")
	}
	require.NotNil(t, winner, "no request got a JIT config")

	assert.Equal(t, trays.TrayStatusRegistered, repo.Trays["tray-1"].Status)
	assert.Equal(t, winner.Agent.RunnerId, repo.Trays["tray-1"].GitHubRunnerId, "the tray must record the runner that was handed out")
	assert.Len(t, jit.removed, requests-1, "the runners of the dropped configs must be removed")
	assert.NotContains(t, jit.removed, winner.Agent.RunnerId)
}

// --- authenticateAgent tests ---

// agentTestMux serves the agent endpoints under their production routes.
func agentTestMux(h *Handlers) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /agent/register/{id}", h.AgentRegister)
	mux.HandleFunc("POST /agent/unregister/{id}", h.AgentUnregister)
	mux.HandleFunc("POST /agent/ping/{id}", h.AgentPing)
	mux.HandleFunc("POST /agent/interrupt/{id}", h.AgentInterrupt)
	return mux
}

// pingAs pings trayId with the given Authorization header ("" sends none) and
// returns the response status.
func pingAs(h *Handlers, trayId string, authorization string) int {
	req := httptest.NewRequest("POST", "/agent/ping/"+trayId, nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	agentTestMux(h).ServeHTTP(w, req)
	return w.Code
}

func TestAuthenticateAgent(t *testing.T) {
	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{Id: "tray-1", Status: trays.TrayStatusRunning, TokenHash: trays.HashToken("token-1")}
	repo.Trays["tray-2"] = &trays.Tray{Id: "tray-2", Status: trays.TrayStatusRunning, TokenHash: trays.HashToken("token-2")}
	// A row written before trays had tokens has no hash. It accepts nothing.
	repo.Trays["no-hash"] = &trays.Tray{Id: "no-hash", Status: trays.TrayStatusRunning}
	h := setupHandlers(repo)

	tests := []struct {
		name          string
		trayId        string
		authorization string
		want          int
	}{
		{"own token", "tray-1", "Bearer token-1", http.StatusOK},
		{"missing header", "tray-1", "", http.StatusUnauthorized},
		{"token without the Bearer scheme", "tray-1", "token-1", http.StatusUnauthorized},
		{"another scheme", "tray-1", "Basic token-1", http.StatusUnauthorized},
		{"wrong token", "tray-1", "Bearer nope", http.StatusUnauthorized},
		{"empty token", "tray-1", "Bearer ", http.StatusUnauthorized},
		{"another tray's token", "tray-1", "Bearer token-2", http.StatusUnauthorized},
		{"the stored hash is not a token", "tray-1", "Bearer " + trays.HashToken("token-1"), http.StatusUnauthorized},
		{"tray without a hash, empty token", "no-hash", "Bearer ", http.StatusUnauthorized},
		{"tray without a hash, any token", "no-hash", "Bearer token-1", http.StatusUnauthorized},
		{"unknown tray", "nonexistent", "Bearer token-1", http.StatusNotFound},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, pingAs(h, tc.trayId, tc.authorization))
		})
	}
}

func TestAuthenticateAgent_Disabled(t *testing.T) {
	off := false
	config.SetForTest(t, &config.CatteryConfig{
		Server: config.ServerConfig{AgentAuth: &off},
	})

	repo := testutil.NewMockTrayRepository()
	repo.Trays["tray-1"] = &trays.Tray{Id: "tray-1", Status: trays.TrayStatusRunning, TokenHash: trays.HashToken("token-1")}
	h := setupHandlers(repo)

	assert.Equal(t, http.StatusOK, pingAs(h, "tray-1", ""), "no token is needed when the check is off")
	assert.Equal(t, http.StatusOK, pingAs(h, "tray-1", "Bearer nope"), "a token is not looked at when the check is off")
	assert.Equal(t, http.StatusNotFound, pingAs(h, "nonexistent", ""))
}

// Every agent endpoint acts on the tray named in its URL, so none of them may
// do anything for a caller that does not hold that tray's token: knowing a
// tray's id must not be enough to take its runner registration, delete it or
// re-run its workflow.
func TestAgentEndpoints_DoNothingWithoutTheTraysToken(t *testing.T) {
	// A preempted unregister both deletes the tray and requests a restart.
	unregisterBody, _ := json.Marshal(messages.UnregisterRequest{Reason: messages.UnregisterReasonPreempted})

	endpoints := []struct {
		method string
		path   string
		body   []byte
	}{
		{"GET", "/agent/register/tray-1", nil},
		{"POST", "/agent/unregister/tray-1", unregisterBody},
		{"POST", "/agent/ping/tray-1", nil},
		{"POST", "/agent/interrupt/tray-1", nil},
	}
	callers := []struct {
		name          string
		authorization string
	}{
		{"no token", ""},
		{"another tray's token", "Bearer token-2"},
	}

	for _, endpoint := range endpoints {
		for _, caller := range callers {
			t.Run(endpoint.path+" "+caller.name, func(t *testing.T) {
				repo := testutil.NewMockTrayRepository()
				// Stale enough that an accepted ping would delete it, and with
				// a workflow run an accepted interrupt would restart.
				repo.Trays["tray-1"] = &trays.Tray{
					Id:            "tray-1",
					Status:        trays.TrayStatusCreating,
					StatusChanged: time.Now().Add(-20 * time.Minute),
					WorkflowRunId: 123,
					GitHubOrgName: "test-org",
					Repository:    "test-org/repo",
					ProviderData:  map[string]string{},
					TokenHash:     trays.HashToken("token-1"),
				}
				repo.Trays["tray-2"] = &trays.Tray{Id: "tray-2", TokenHash: trays.HashToken("token-2")}
				restarterRepository := &mockRestarterRepository{}
				h := setupHandlersWithRestarter(repo, restarterRepository)

				req := httptest.NewRequest(endpoint.method, endpoint.path, bytes.NewReader(endpoint.body))
				if caller.authorization != "" {
					req.Header.Set("Authorization", caller.authorization)
				}
				w := httptest.NewRecorder()
				agentTestMux(h).ServeHTTP(w, req)

				assert.Equal(t, http.StatusUnauthorized, w.Code)
				require.Contains(t, repo.Trays, "tray-1", "the tray must not be deleted")
				assert.Equal(t, trays.TrayStatusCreating, repo.Trays["tray-1"].Status, "the tray's status must not change")
				assert.Empty(t, restarterRepository.requests, "no restart may be requested")
			})
		}
	}
}

