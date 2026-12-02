package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func settingsTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	server, _, dir := newTestServer(t)
	path := filepath.Join(dir, "config.toml")
	cfg := config.DefaultConfig()
	cfg.ReviewAgent = "codex"
	cfg.ReviewGuidelines = "initial"
	cfg.JobTimeoutMinutes = 37
	require.NoError(t, config.SaveGlobalTo(path, cfg))
	server.configWatcher.configPath = path
	server.configWatcher.reloadConfig()
	return server, path
}

func putLocalWebSettings(t *testing.T, server *Server, update WebSettingsUpdate) *httptest.ResponseRecorder {
	t.Helper()
	if update.Budget.AgentCosts == nil {
		update.Budget.AgentCosts = map[string]int{}
	}
	if update.Overrides == nil {
		update.Overrides = []WebSettingsOverride{}
	}
	if update.Revision == "" {
		cfg, err := config.LoadGlobalClientFrom(server.configWatcher.configPath)
		require.NoError(t, err)
		update.Revision = webSettingsUpdateFromConfig(cfg).Revision
	}
	handler, sessions := newBrowserHandlerFixtureWithCore(t, "", server.httpServer.Handler)
	credentials, err := sessions.NewLocalSession()
	require.NoError(t, err)
	request := browserRequest(t.Context(), http.MethodPut, "/api/ui/settings", update)
	request.AddCookie(sessions.Cookie(credentials.Ambient))
	request.Header.Set(WebSessionHeader, credentials.Tab)
	request.Header.Set(WebCSRFHeader, credentials.CSRF)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestWebSettingsRejectStaleDraft(t *testing.T) {
	for _, source := range []string{"settings", "external edit"} {
		t.Run(source, func(t *testing.T) {
			server, path := settingsTestServer(t)
			response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
			var first WebSettings
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &first))
			second := first.WebSettingsUpdate
			if source == "settings" {
				first.Review.Agent = "claude-code"
				require.Equal(t, http.StatusOK, putLocalWebSettings(t, server, first.WebSettingsUpdate).Code)
			} else {
				cfg, err := config.LoadGlobalClientFrom(path)
				require.NoError(t, err)
				cfg.ReviewAgent = "claude-code"
				require.NoError(t, config.SaveGlobalTo(path, cfg))
			}
			second.ReviewGuidelines = "new instructions"
			response = putLocalWebSettings(t, server, second)
			require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
			cfg, err := config.LoadGlobalFrom(path)
			require.NoError(t, err)
			assert.Equal(t, "claude-code", cfg.ReviewAgent)
			assert.Equal(t, "initial", cfg.ReviewGuidelines)
		})
	}
}

func TestWebSettingsRevisionIgnoresSecretChanges(t *testing.T) {
	server, path := settingsTestServer(t)
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	cfg, err := config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	cfg.AnthropicAPIKey = "example-secret"
	require.NoError(t, config.SaveGlobalTo(path, cfg))
	response = serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var updated WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &updated))
	assert.Equal(t, settings.Revision, updated.Revision)
}

func TestWebSettingsSaveAndReload(t *testing.T) {
	server, path := settingsTestServer(t)
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append([]byte("future_option = 'kept'\n"), original...), 0o600))
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	assert.Equal(t, "codex", settings.Review.Agent)
	settings.Review.Agent = "claude-code"
	settings.ReviewGuidelines = ""
	settings.ExcludePatterns = []string{"generated/**", " generated/** ", " ", "*.lock"}
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	cfg := server.configWatcher.Config()
	assert.Equal(t, "claude-code", config.ResolveAgentForWorkflowFromConfig("", nil, cfg, "review", ""))
	assert.Equal(t, []string{"generated/**", "*.lock"}, cfg.ExcludePatterns)
	assert.Empty(t, cfg.ReviewGuidelines)
	saved, err := config.LoadGlobalFrom(path)
	require.NoError(t, err)
	assert.Equal(t, 37, saved.JobTimeoutMinutes)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "future_option = 'kept'")
}

func TestWebSettingsExposeAndClearOverrides(t *testing.T) {
	server, path := settingsTestServer(t)
	cfg, err := config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	cfg.ReviewAgentHigh = "claude-code"
	cfg.FixModelLow = "example-model"
	cfg.ReviewBackupAgent = "gemini"
	require.NoError(t, config.SaveGlobalTo(path, cfg))
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	require.Len(t, settings.Overrides, 3)
	var retained []WebSettingsOverride
	for _, entry := range settings.Overrides {
		if entry.Key == "review_agent_high" {
			assert.Equal(t, "Reviews · High reasoning agent", entry.Label)
			continue
		}
		retained = append(retained, entry)
	}
	require.Len(t, retained, 2)
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, entries := range [][]WebSettingsOverride{
		{{Key: "review_agent_high", Label: "Reviews · High reasoning agent", Value: "gemini"}},
		{{Key: "unknown", Label: "unknown", Value: "gemini"}},
		{settings.Overrides[0], settings.Overrides[0]},
	} {
		update := settings.WebSettingsUpdate
		update.Overrides = entries
		response = putLocalWebSettings(t, server, update)
		assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, original, after)
	}
	settings.Overrides = retained
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	cfg, err = config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	assert.Empty(t, cfg.ReviewAgentHigh)
	assert.Equal(t, "example-model", cfg.FixModelLow)
	assert.Equal(t, "gemini", cfg.ReviewBackupAgent)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "review_agent_high")
}

func TestWebSettingsRejectInvalidDaemonConfigBeforeSave(t *testing.T) {
	server, path := settingsTestServer(t)
	original := "review_agent = 'codex'\n[web]\nauth_token_file = 'missing-token'\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	settings.Review.Agent = "claude-code"
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	assert.NotEqual(t, http.StatusOK, response.Code, response.Body.String())
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(after))
	require.NoError(t, os.WriteFile(path, []byte("review_agent = 'codex'\n"), 0o600))
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "claude-code", server.configWatcher.Config().ReviewAgent)
}

func TestWebSettingsApplyToNextReview(t *testing.T) {
	server, _ := settingsTestServer(t)
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFiles(map[string]string{"included.txt": "VISIBLE_CHANGE\n", "generated/output.txt": "EXCLUDED_CHANGE\n"}, "review input")
	cfg, err := config.LoadGlobalClientFrom(server.configWatcher.configPath)
	require.NoError(t, err)
	update := webSettingsUpdateFromConfig(cfg)
	update.Review.Agent = "test"
	update.ExcludePatterns = []string{"generated/**"}
	response := putLocalWebSettings(t, server, update)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	job := enqueueViaHTTP(t, server, EnqueueRequest{RepoPath: repo.Path(), GitRef: sha})
	claimed, err := server.db.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, "test", claimed.Agent)
	server.workerPool.processJob(testWorkerID, claimed)
	stored, err := server.db.GetJobByID(job.ID)
	require.NoError(t, err)
	require.Equal(t, storage.JobStatusDone, stored.Status, stored.Error)
	review, err := server.db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Contains(t, review.Prompt, "VISIBLE_CHANGE")
	assert.NotContains(t, review.Prompt, "EXCLUDED_CHANGE")
}

func TestWebSettingsRejectsInvalidValues(t *testing.T) {
	server, path := settingsTestServer(t)
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, update := range []WebSettingsUpdate{
		{Review: WebWorkflowSettings{Reasoning: "invalid"}, ExcludePatterns: []string{}},
		{ReviewMinSeverity: "invalid", ExcludePatterns: []string{}},
	} {
		response := putLocalWebSettings(t, server, update)
		assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, original, after)
	}
}

func TestWebSettingsBrowserAccess(t *testing.T) {
	for _, mode := range []string{"remote browser", "bearer"} {
		t.Run(mode, func(t *testing.T) {
			server, path := settingsTestServer(t)
			request := browserRequest(t.Context(), http.MethodPut, "/api/ui/settings", WebSettingsUpdate{Review: WebWorkflowSettings{Agent: "claude-code"}, ExcludePatterns: []string{}, Overrides: []WebSettingsOverride{}, Budget: WebBudgetSettings{AgentCosts: map[string]int{}}})
			var handler http.Handler
			if mode == "remote browser" {
				var sessions *BrowserSessionManager
				handler, sessions = newBrowserHandlerFixtureWithCore(t, testBrowserAuthToken, server.httpServer.Handler)
				credentials, err := sessions.Login(testBrowserAuthToken)
				require.NoError(t, err)
				request.AddCookie(sessions.Cookie(credentials.Ambient))
				request.Header.Set(WebSessionHeader, credentials.Tab)
				request.Header.Set(WebCSRFHeader, credentials.CSRF)
			} else {
				const key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
				handler = withAPIAuthentication(server.httpServer.Handler, key)
				request.Header.Set("Authorization", "Bearer "+key)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			assert.Equal(t, http.StatusForbidden, recorder.Code)
			cfg, err := config.LoadGlobalFrom(path)
			require.NoError(t, err)
			assert.Equal(t, "codex", cfg.ReviewAgent)
		})
	}
}

func TestWebSettingsLimits(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	server, path := settingsTestServer(t)
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	originalRevision := settings.Revision
	settings.MaxWorkers = 2
	settings.JobTimeoutMinutes = 45
	settings.JobLogRetentionDays = 1
	settings.PromptRetentionDays = 7
	settings.Budget = WebBudgetSettings{Enabled: true, DailyLimitCents: 500, ReserveFloorCents: 100, AgentCosts: map[string]int{"codex": 12, "gemini": 5}}
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var saved WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &saved))
	assert.NotEqual(t, originalRevision, saved.Revision)
	assert.Equal(t, settings.Budget, saved.Budget)
	assert.Equal(t, 2, server.workerPool.MaxWorkers())
	assert.Equal(t, 45, saved.JobTimeoutMinutes)
	assert.Equal(t, 7, saved.PromptRetentionDays)
	assert.Equal(t, 1, saved.JobLogRetentionDays)
	require.NoError(t, os.MkdirAll(JobLogDir(), 0o700))
	logPath := JobLogPath(12345)
	require.NoError(t, os.WriteFile(logPath, []byte("old"), 0o600))
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(logPath, old, old))
	server.applyRetention(t.Context(), time.Now())
	assert.NoFileExists(t, logPath)
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, invalid := range []WebSettingsUpdate{func() WebSettingsUpdate { v := saved.WebSettingsUpdate; v.MaxWorkers = 0; return v }(), func() WebSettingsUpdate { v := saved.WebSettingsUpdate; v.Budget.DailyLimitCents = 0; return v }()} {
		response = putLocalWebSettings(t, server, invalid)
		assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	}
}

func TestWebSettingsPinnedWorkers(t *testing.T) {
	server, _ := settingsTestServer(t)
	server.configWatcher.pinnedMaxWorkers = 8
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	assert.Equal(t, 8, settings.PinnedMaxWorkers)
	original := settings.MaxWorkers
	settings.MaxWorkers = original + 1
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	settings.MaxWorkers = original
	settings.JobTimeoutMinutes++
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var saved WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &saved))
	assert.Equal(t, original, saved.MaxWorkers)
	assert.Equal(t, 8, saved.PinnedMaxWorkers)
}

func TestWebSettingsTimeoutDurationBound(t *testing.T) {
	server, path := settingsTestServer(t)
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	settings.JobTimeoutMinutes = 153722868
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "153722867")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	settings.JobTimeoutMinutes = 153722867
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
}

func TestWebSettingsRejectsUnsupportedBudgetFormat(t *testing.T) {
	for _, original := range []string{
		"budget = { enabled = false, agent_costs = { codex = 12 } }\n",
		"budget.enabled = false\nbudget.agent_costs.codex = 12\n",
	} {
		t.Run(original, func(t *testing.T) {
			server, path := settingsTestServer(t)
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
			response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
			var settings WebSettings
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
			settings.Budget.DailyLimitCents = 100
			settings.JobLogRetentionDays = 3
			response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
			assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), "budget settings require")
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, original, string(after))
		})
	}
}

func TestWebSettingsWorkerAndRetentionBounds(t *testing.T) {
	server, path := settingsTestServer(t)
	cfg, err := config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	cfg.MaxWorkers = 300
	cfg.JobTimeoutMinutes = 0
	cfg.PromptRetentionDays = -7
	cfg.JobLogRetentionDays = -3
	require.NoError(t, config.SaveGlobalTo(path, cfg))
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	assert.Equal(t, 300, settings.MaxWorkers)
	assert.Equal(t, 0, settings.JobTimeoutMinutes)
	assert.Equal(t, 0, settings.PromptRetentionDays)
	assert.Equal(t, 0, settings.JobLogRetentionDays)
	settings.ReviewGuidelines = "updated"
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, update := range []WebSettingsUpdate{func() WebSettingsUpdate { v := settings.WebSettingsUpdate; v.MaxWorkers = 0; return v }(), func() WebSettingsUpdate { v := settings.WebSettingsUpdate; v.PromptRetentionDays = -1; return v }(), func() WebSettingsUpdate { v := settings.WebSettingsUpdate; v.JobLogRetentionDays = -1; return v }()} {
		response = putLocalWebSettings(t, server, update)
		assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	}
	settings.MaxWorkers = 1
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	settings.MaxWorkers = 300
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, 300, server.workerPool.MaxWorkers())
}

func TestWebSettingsTimeoutAppliesToWorker(t *testing.T) {
	server, _ := settingsTestServer(t)
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	settings.JobTimeoutMinutes = 2
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var remaining time.Duration
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "settings-timeout-test", ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
		deadline, ok := ctx.Deadline()
		if ok {
			remaining = time.Until(deadline)
		}
		return "No issues found.", nil
	}})
	repo := testutil.NewTestRepoWithCommit(t)
	storedRepo, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	_, err = server.db.EnqueueJob(storage.EnqueueOpts{RepoID: storedRepo.ID, GitRef: "prompt", Agent: "settings-timeout-test", Prompt: "Review this codebase", JobType: storage.JobTypeTask})
	require.NoError(t, err)
	job, err := server.db.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	server.workerPool.processJob(testWorkerID, job)
	assert.InDelta(t, (2 * time.Minute).Seconds(), remaining.Seconds(), 5)
}

func TestWebSettingsSavesRepoACPPrice(t *testing.T) {
	server, _ := settingsTestServer(t)
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	for _, known := range settings.Agents {
		assert.NotEqual(t, "acp.reviewer", known.Name)
	}
	settings.Budget.AgentCosts["acp.reviewer"] = 5
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	response = serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	assert.Equal(t, 5, settings.Budget.AgentCosts["acp.reviewer"])
}
