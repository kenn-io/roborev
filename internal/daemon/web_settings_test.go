package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/browser"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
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
	server.configWatcher.ConfigPath = path
	server.configWatcher.ReloadConfig()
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
		cfg, err := config.LoadGlobalClientFrom(server.configWatcher.ConfigPath)
		require.NoError(t, err)
		update.Revision = webSettingsUpdateFromConfig(cfg).Revision
	}
	handler, sessions := newBrowserHandlerFixtureWithCore(t, "", server.httpServer.Handler)
	credentials, err := sessions.NewLocalSession()
	require.NoError(t, err)
	request := browserRequest(t.Context(), http.MethodPut, "/api/ui/settings", update)
	request.AddCookie(sessions.Cookie(credentials.Ambient))
	request.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
	request.Header.Set(daemonapi.WebCSRFHeader, credentials.CSRF)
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

func TestWebSettingsLocalModelSuggestions(t *testing.T) {
	server, path := settingsTestServer(t)
	cfg, err := config.LoadGlobalFrom(path)
	require.NoError(t, err)
	cfg.CodexCmd = filepath.Join(t.TempDir(), "missing-codex")
	cfg.DefaultAgent = "claude"
	cfg.DefaultModel = "model-configured"
	cfg.FixAgent = "claude"
	cfg.FixModel = "model-shared"
	cfg.ReviewAgentHigh = "claude-code"
	cfg.ReviewModelHigh = "model-for-high"
	cfg.FixBackupAgent = "gemini"
	cfg.FixBackupModel = "model-for-backup"
	require.NoError(t, config.SaveGlobalTo(path, cfg))

	_, jobs := seedRepoWithJobs(t, server.db, filepath.Join(t.TempDir(), "project"), 8, "project")
	for i, row := range []struct{ agent, model, status string }{
		{"claude-code", "model-history", "done"},
		{"claude", "model-shared", "done"},
		{"claude", "model-history", "applied"},
		{"codex", "other-agent-model", "done"},
		{"claude", "model-failed", "failed"},
	} {
		_, err := server.db.ExecContext(t.Context(), "UPDATE review_jobs SET agent = ?, model = ?, status = ? WHERE id = ?",
			row.agent, row.model, row.status, jobs[i].ID)
		require.NoError(t, err)
	}
	for i, row := range []struct {
		primary, model, backup, backupModel string
		agentInvoked                        bool
	}{
		{"codex", "model-unused-primary", "claude", "model-used-by-backup", true},
		{"claude", "model-used-by-primary", "claude-code", "model-unused-backup", true},
		{"claude", "model-from-passthrough", "", "", false},
	} {
		jobID := jobs[5+i].ID
		_, err := server.db.ExecContext(t.Context(), `
			UPDATE review_jobs SET status = 'running', job_type = ?, agent = ?, model = ?, backup_agent = ?, backup_model = ?, agent_invoked = ?
			WHERE id = ?
		`, storage.JobTypeSynthesis, row.primary, row.model, row.backup, row.backupModel, row.agentInvoked, jobID)
		require.NoError(t, err)
		require.NoError(t, testutil.CompleteReviewFixture(server.db, jobID, "claude-code", "", "No issues found."))
	}

	read := func(local bool) WebSettings {
		t.Helper()
		ctx := context.WithValue(t.Context(), browserPrincipalContextKey{}, browser.BrowserPrincipal{Local: local})
		response := serve(server, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/ui/settings", nil))
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var settings WebSettings
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
		return settings
	}
	local := read(true)
	expected := []string{"model-configured", "model-for-high", "model-history", "model-shared", "model-used-by-backup", "model-used-by-primary"}
	assert.Equal(t, expected, local.ModelSuggestions["claude-code"])
	assert.Equal(t, []string{"other-agent-model"}, local.ModelSuggestions["codex"])
	assert.Equal(t, []string{"model-for-backup"}, local.ModelSuggestions["gemini"])
	assert.Empty(t, read(false).ModelSuggestions)
}

func TestWebModelSuggestionsFromNamedConfig(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "codex"
	cfg.ReviewAgent, cfg.SecurityAgent = "claude-code", "claude"
	cfg.ReviewAgentHigh, cfg.SecurityAgentHigh = "gemini", "gemini"
	cfg.ReviewModel = "review-base"
	cfg.AnalyzeAgent, cfg.AnalyzeReasoning, cfg.AnalyzeModel = "gemini", "high", "shared-analysis"
	cfg.Analyze = map[string]config.AnalyzeConfig{
		"refactor":                 {Model: "refactor-analysis"},
		config.ReviewTypeLookahead: {Agent: "claude", Model: "lookahead-review"},
	}
	cfg.RefineAgentHigh, cfg.RefineModelHigh = "codex", "refine-high"
	cfg.DesignAgent, cfg.DesignModel = "codex", "design-default"
	cfg.ClassifyModel = "classification"
	cfg.ClassifyBackupAgent, cfg.ClassifyBackupModel = "codex", "classify-backup"
	cfg.CI.Agents, cfg.CI.Model = []string{"codex"}, "ci-review"
	cfg.CI.SynthesisAgent, cfg.CI.SynthesisModel = "codex", "ci-synthesis"
	cfg.Review.Types = map[string]config.ReviewTypeSpec{
		"style": {Agent: "codex", Model: "style-review"},
	}
	cfg.Review.Subagents = map[string]config.SubagentSpec{
		"member": {Agent: "gemini", Model: "panel-member"},
	}
	cfg.Review.Panels = map[string]config.PanelSpec{
		"example": {
			Members: []string{"member"}, SynthesisAgent: "codex", SynthesisModel: "panel-synthesis",
			SynthesisBackupAgent: "claude", SynthesisBackupModel: "panel-backup",
		},
	}

	models := webModelSuggestions(cfg, nil)
	assert.Equal(t, []string{"ci-review", "ci-synthesis", "classify-backup", "design-default", "panel-synthesis", "refine-high", "style-review"}, models["codex"])
	assert.Equal(t, []string{"classification", "lookahead-review", "panel-backup", "review-base"}, models["claude-code"])
	assert.Equal(t, []string{"panel-member", "refactor-analysis", "review-base", "shared-analysis"}, models["gemini"])
	assert.Equal(t, "gemini", commonWebAnalysisAgent(cfg))

	cfg.Analyze["refactor"] = config.AnalyzeConfig{Agent: "codex", Model: "named-override"}
	assert.Equal(t, "gemini", commonWebAnalysisAgent(cfg))
	assert.Contains(t, webModelSuggestions(cfg, nil)["codex"], "named-override")
	cfg.Analyze["duplication"] = config.AnalyzeConfig{Agent: "codex"}
	assert.Empty(t, commonWebAnalysisAgent(cfg))
	assert.Equal(t, []string{"codex"}, webAnalysisModelOverrideAgents(cfg))
	assert.NotContains(t, webModelSuggestions(cfg, nil)["gemini"], "shared-analysis")
}

func TestWebAnalysisSharedModelUsesOneAgentAtEveryReasoningLevel(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "codex"
	assert.Equal(t, "codex", commonWebAnalysisAgent(cfg))

	cfg.ReviewAgentLow = "claude-code"
	assert.Empty(t, commonWebAnalysisAgent(cfg))

	cfg.AnalyzeAgent = "codex"
	assert.Equal(t, "codex", commonWebAnalysisAgent(cfg))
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

func TestWebSettingsDefaultAgent(t *testing.T) {
	server, path := settingsTestServer(t)
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	assert.Equal(t, "codex", settings.DefaultAgent)

	cfg, err := config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	cfg.DefaultAgent = "gemini"
	require.NoError(t, config.SaveGlobalTo(path, cfg))
	response = serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var updated WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &updated))
	assert.Equal(t, "gemini", updated.DefaultAgent)
	assert.NotEqual(t, settings.Revision, updated.Revision)
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	assert.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	response = putLocalWebSettings(t, server, updated.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var saved WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &saved))
	assert.Equal(t, "gemini", saved.DefaultAgent)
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

func TestWebSettingsMarkSignedOutAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell-script stub for the agent CLI")
	}
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\n"), 0o755))
	t.Setenv("PATH", bin)
	server, _ := settingsTestServer(t)
	signedIn := func() bool {
		response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var settings WebSettings
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
		for _, a := range settings.Agents {
			if a.Name == "codex" {
				return !a.SignInNeeded
			}
		}
		require.Fail(t, "codex agent missing from settings")
		return false
	}
	require.True(t, signedIn())

	agent.MarkSignInNeeded("codex", "codex")
	t.Cleanup(func() { agent.ClearSignInNeeded("codex") })
	assert.False(t, signedIn())

	agent.ClearSignInNeeded("codex")
	assert.True(t, signedIn())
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
	cfg, err := config.LoadGlobalClientFrom(server.configWatcher.ConfigPath)
	require.NoError(t, err)
	update := webSettingsUpdateFromConfig(cfg)
	update.Review.Agent = "test"
	update.ExcludePatterns = []string{"generated/**"}
	response := putLocalWebSettings(t, server, update)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{RepoPath: repo.Path(), GitRef: sha})
	claimed, err := server.db.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, "test", claimed.Agent)
	server.workerPool.ProcessJob(jobtest.TestWorkerID, claimed)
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
	cfg, err := config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	for _, change := range []func(*WebSettingsUpdate){
		func(update *WebSettingsUpdate) { update.Review.Reasoning = "invalid" },
		func(update *WebSettingsUpdate) { update.ReviewMinSeverity = "invalid" },
	} {
		update := webSettingsUpdateFromConfig(cfg)
		change(&update)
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
				var sessions *browser.BrowserSessionManager
				handler, sessions = newBrowserHandlerFixtureWithCore(t, daemontest.BrowserAuthToken, server.httpServer.Handler)
				credentials, err := sessions.Login(daemontest.BrowserAuthToken)
				require.NoError(t, err)
				request.AddCookie(sessions.Cookie(credentials.Ambient))
				request.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
				request.Header.Set(daemonapi.WebCSRFHeader, credentials.CSRF)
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
	server, _ := settingsTestServer(t)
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
	assert.Equal(t, 45, config.ResolveJobTimeoutFromConfig(nil, server.configWatcher.Config()))
	assert.Equal(t, 7, saved.PromptRetentionDays)
	assert.Equal(t, 1, saved.JobLogRetentionDays)
}

func TestWebSettingsBudgetAliases(t *testing.T) {
	server, path := settingsTestServer(t)
	original := "[budget.agent_costs]\nclaude = 12 # keep\ncodex = 5\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	assert.Equal(t, config.BudgetAgentCosts{"claude-code": 12, "codex": 5}, settings.Budget.AgentCosts)
	settings.MaxWorkers = 2
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "claude = 12 # keep")
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	settings.Budget.AgentCosts["codex"] = 6
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "claude = 12 # keep")
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	settings.Budget.AgentCosts["claude-code"] = 15
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	cfg, err := config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	assert.Equal(t, config.BudgetAgentCosts{"claude": 15, "codex": 6}, cfg.Budget.AgentCosts)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "claude = 15 # keep")
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	settings.Budget.AgentCosts["claude"] = 15
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
}

func TestWebSettingsAddsPriceBeforeBudgetTable(t *testing.T) {
	server, path := settingsTestServer(t)
	require.NoError(t, os.WriteFile(path, []byte("[budget.agent_costs]\ncodex = 3\n[budget]\nenabled = false\n"), 0o600))
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	settings.Budget.AgentCosts["gemini"] = 5
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	cfg, err := config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	assert.Equal(t, config.BudgetAgentCosts{"codex": 3, "gemini": 5}, cfg.Budget.AgentCosts)
}

func TestWebSettingsPinnedWorkers(t *testing.T) {
	server, _ := settingsTestServer(t)
	WithPinnedMaxWorkers(8)(server)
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

func TestWebSettingsSavesInlineBudget(t *testing.T) {
	original := "budget = { enabled = false, agent_costs = { codex = 12 } }\n"
	server, path := settingsTestServer(t)
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	settings.Budget.DailyLimitCents = 100
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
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
	for _, update := range []WebSettingsUpdate{func() WebSettingsUpdate { v := settings.WebSettingsUpdate; v.MaxWorkers = 0; return v }(), func() WebSettingsUpdate { v := settings.WebSettingsUpdate; v.PromptRetentionDays = -1; return v }(), func() WebSettingsUpdate { v := settings.WebSettingsUpdate; v.JobLogRetentionDays = -1; return v }(), func() WebSettingsUpdate {
		v := settings.WebSettingsUpdate
		v.Budget.Enabled = true
		v.Budget.DailyLimitCents = 0
		return v
	}()} {
		response = putLocalWebSettings(t, server, update)
		assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	}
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
