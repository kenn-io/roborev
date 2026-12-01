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
	request := browserRequest(t.Context(), http.MethodPut, "/api/ui/settings", WebSettingsUpdate{Review: WebWorkflowSettings{Agent: "claude-code"}, ExcludePatterns: []string{}})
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
	request := browserRequest(t.Context(), http.MethodPut, "/api/ui/settings", WebSettingsUpdate{Review: WebWorkflowSettings{Agent: "claude-code"}, ExcludePatterns: []string{}})
	request.Header.Set("Authorization", "Bearer "+key)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	cfg, err := config.LoadGlobalFrom(path)
	require.NoError(t, err)
	assert.Equal(t, "codex", cfg.ReviewAgent)
}
