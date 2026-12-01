package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	server, path := settingsTestServer(t)
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var first WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &first))
	second := first.WebSettingsUpdate
	first.Review.Agent = "claude-code"
	require.Equal(t, http.StatusOK, putLocalWebSettings(t, server, first.WebSettingsUpdate).Code)
	second.ReviewGuidelines = "new instructions"
	response = putLocalWebSettings(t, server, second)
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	cfg, err := config.LoadGlobalFrom(path)
	require.NoError(t, err)
	assert.Equal(t, "claude-code", cfg.ReviewAgent)
	assert.Equal(t, "initial", cfg.ReviewGuidelines)
}

func TestWebSettingsReloadFailure(t *testing.T) {
	server, path := settingsTestServer(t)
	require.NoError(t, os.WriteFile(path, []byte("invalid = ["), 0o600))
	require.Error(t, server.configWatcher.reloadConfig())
	assert.Equal(t, "codex", server.configWatcher.Config().ReviewAgent)
}

func TestWebSettingsRejectExternalEdit(t *testing.T) {
	server, path := settingsTestServer(t)
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	cfg, err := config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	cfg.ReviewAgent = "claude-code"
	require.NoError(t, config.SaveGlobalTo(path, cfg))
	settings.ReviewGuidelines = "draft"
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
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
	settings.ReviewGuidelines = "draft"
	require.Equal(t, http.StatusOK, putLocalWebSettings(t, server, settings.WebSettingsUpdate).Code)
	cfg, err = config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	assert.Equal(t, "example-secret", cfg.AnthropicAPIKey)
}

func TestWebSettingsSaveAndReload(t *testing.T) {
	server, path := settingsTestServer(t)
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	assert.Equal(t, "codex", settings.Review.Agent)
	settings.Review.Agent = "claude-code"
	settings.ReviewGuidelines = ""
	settings.ExcludePatterns = []string{" generated/** ", " ", "*.lock"}
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	cfg := server.configWatcher.Config()
	assert.Equal(t, "claude-code", config.ResolveAgentForWorkflowFromConfig("", nil, cfg, "review", ""))
	assert.Equal(t, []string{"generated/**", "*.lock"}, cfg.ExcludePatterns)
	assert.Empty(t, cfg.ReviewGuidelines)
	saved, err := config.LoadGlobalFrom(path)
	require.NoError(t, err)
	assert.Equal(t, 37, saved.JobTimeoutMinutes)
	assert.Equal(t, cfg.ExcludePatterns, saved.ExcludePatterns)
}

func TestWebSettingsPreserveUnownedTOML(t *testing.T) {
	server, path := settingsTestServer(t)
	original := "# Keep this policy\nreview_agent = 'codex' # selected agent\nfuture_option = 'kept'\n\n[future_section]\nvalue = 7\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	settings.Review.Agent = "claude-code"
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "# Keep this policy")
	assert.Contains(t, string(data), "# selected agent")
	assert.Contains(t, string(data), "future_option = 'kept'")
	assert.Contains(t, string(data), "[future_section]\nvalue = 7")
	assert.NotContains(t, string(data), "default_backup_agent")
	assert.NotContains(t, string(data), "auto_close_passing_reviews")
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
	var body map[string]any
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	overrides, ok := body["overrides"].([]any)
	require.True(t, ok, "settings must expose existing overrides")
	require.Len(t, overrides, 3)
	var kept []any
	for _, raw := range overrides {
		entry := raw.(map[string]any)
		if entry["key"] == "review_agent_high" {
			assert.Equal(t, "Reviews · High reasoning agent", entry["label"])
		}
		if entry["key"] != "review_agent_high" {
			kept = append(kept, entry)
		}
	}
	require.Len(t, kept, 2)
	body["overrides"] = kept
	delete(body, "agents")
	delete(body, "$schema")
	handler, sessions := newBrowserHandlerFixtureWithCore(t, "", server.httpServer.Handler)
	credentials, err := sessions.NewLocalSession()
	require.NoError(t, err)
	request := browserRequest(t.Context(), http.MethodPut, "/api/ui/settings", body)
	request.AddCookie(sessions.Cookie(credentials.Ambient))
	request.Header.Set(WebSessionHeader, credentials.Tab)
	request.Header.Set(WebCSRFHeader, credentials.CSRF)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	cfg, err = config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	assert.Empty(t, cfg.ReviewAgentHigh)
	assert.Equal(t, "example-model", cfg.FixModelLow)
	assert.Equal(t, "gemini", cfg.ReviewBackupAgent)
}

func TestWebSettingsDeduplicatePatterns(t *testing.T) {
	server, path := settingsTestServer(t)
	response := putLocalWebSettings(t, server, WebSettingsUpdate{ExcludePatterns: []string{"generated/**", " generated/** "}})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	cfg, err := config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	assert.Equal(t, []string{"generated/**"}, cfg.ExcludePatterns)
}

func TestWebSettingsRejectUnsupportedTOMLEdit(t *testing.T) {
	server, path := settingsTestServer(t)
	original := "exclude_patterns = [\n  'old/**', # retain this comment\n]\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	settings.ExcludePatterns = []string{"new/**"}
	response = putLocalWebSettings(t, server, settings.WebSettingsUpdate)
	assert.Equal(t, http.StatusInternalServerError, response.Code, response.Body.String())
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(after))
}

func TestWebSettingsPreserveDottedUnknownKey(t *testing.T) {
	_, path := settingsTestServer(t)
	original := "review_agent.future = 'keep'\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	err := config.UpdateGlobalFields(path, map[string]any{"review_agent": "codex"})
	require.Error(t, err)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(after))
}

func TestWebSettingsRejectChangedOverrides(t *testing.T) {
	server, path := settingsTestServer(t)
	cfg, err := config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	cfg.ReviewAgentHigh = "claude-code"
	require.NoError(t, config.SaveGlobalTo(path, cfg))
	response := serveHuma(t, server, http.MethodGet, "/api/ui/settings", nil)
	var settings WebSettings
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &settings))
	require.Len(t, settings.Overrides, 1)
	for _, overrides := range [][]WebSettingsOverride{
		{{Key: settings.Overrides[0].Key, Label: settings.Overrides[0].Label, Value: "gemini"}},
		{{Key: "unknown", Label: "unknown", Value: "gemini"}},
		{settings.Overrides[0], settings.Overrides[0]},
	} {
		update := settings.WebSettingsUpdate
		update.Overrides = overrides
		response = putLocalWebSettings(t, server, update)
		assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	}
	cfg, err = config.LoadGlobalClientFrom(path)
	require.NoError(t, err)
	assert.Equal(t, "claude-code", cfg.ReviewAgentHigh)
}

func TestWebSettingsApplyToNextReview(t *testing.T) {
	server, _ := settingsTestServer(t)
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFiles(map[string]string{"included.txt": "VISIBLE_CHANGE\n", "generated/output.txt": "EXCLUDED_CHANGE\n"}, "review input")
	update := WebSettingsUpdate{Review: WebWorkflowSettings{Agent: "test"}, ExcludePatterns: []string{"generated/**"}}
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
	server, path := settingsTestServer(t)
	handler, sessions := newBrowserHandlerFixtureWithCore(t, testBrowserAuthToken, server.httpServer.Handler)
	credentials, err := sessions.Login(testBrowserAuthToken)
	require.NoError(t, err)
	request := browserRequest(t.Context(), http.MethodPut, "/api/ui/settings", WebSettingsUpdate{Review: WebWorkflowSettings{Agent: "claude-code"}, ExcludePatterns: []string{}, Overrides: []WebSettingsOverride{}})
	request.AddCookie(sessions.Cookie(credentials.Ambient))
	request.Header.Set(WebSessionHeader, credentials.Tab)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	assert.Equal(t, http.StatusForbidden, recorder.Code)
	request.Header.Set(WebCSRFHeader, credentials.CSRF)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	assert.Equal(t, http.StatusForbidden, recorder.Code)
	cfg, err := config.LoadGlobalFrom(path)
	require.NoError(t, err)
	assert.Equal(t, "codex", cfg.ReviewAgent)
}

func TestWebSettingsBearerCannotSave(t *testing.T) {
	server, path := settingsTestServer(t)
	const key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	handler := withAPIAuthentication(server.httpServer.Handler, key)
	get := browserRequest(t.Context(), http.MethodGet, "/api/ui/settings", nil)
	get.Header.Set("Authorization", "Bearer "+key)
	read := httptest.NewRecorder()
	handler.ServeHTTP(read, get)
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	request := browserRequest(t.Context(), http.MethodPut, "/api/ui/settings", WebSettingsUpdate{Review: WebWorkflowSettings{Agent: "claude-code"}, ExcludePatterns: []string{}, Overrides: []WebSettingsOverride{}})
	request.Header.Set("Authorization", "Bearer "+key)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	cfg, err := config.LoadGlobalFrom(path)
	require.NoError(t, err)
	assert.Equal(t, "codex", cfg.ReviewAgent)
}
