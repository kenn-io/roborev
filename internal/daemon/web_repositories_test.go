package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func repositoriesTestServer(t *testing.T) (*Server, context.Context) {
	t.Helper()
	server, _, _ := newTestServer(t)
	binary := filepath.Join(t.TempDir(), "roborev")
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755))
	server.hookBinary = func() (string, error) { return binary, nil }
	ctx := context.WithValue(t.Context(), browserPrincipalContextKey{}, BrowserPrincipal{Local: true})
	return server, ctx
}

func addWebRepository(ctx context.Context, server *Server, path string) (*WebRepositoriesOutput, error) {
	input := &WebRepositoryAddInput{}
	input.Body.Path = path
	return server.humaAddWebRepository(ctx, input)
}

func setWebRepositoryPaused(t *testing.T, ctx context.Context, server *Server, root string, paused bool) *WebRepositoriesOutput {
	t.Helper()
	input := &WebRepositoryPausedInput{}
	input.Body.RootPath = root
	input.Body.Paused = paused
	out, err := server.humaSetWebRepositoryPaused(ctx, input)
	require.NoError(t, err)
	return out
}

func listedWebRepository(out *WebRepositoriesOutput, root string) (WebRepository, bool) {
	for _, repo := range out.Body.Repositories {
		if filepath.ToSlash(repo.RootPath) == filepath.ToSlash(root) {
			return repo, true
		}
	}
	return WebRepository{}, false
}

func errorStatus(err error) int {
	if status, ok := errors.AsType[huma.StatusError](err); ok {
		return status.GetStatus()
	}
	return 0
}

func postCommitEnqueue(t *testing.T, server *Server, repo *testutil.TestRepo, sha string) *httptest.ResponseRecorder {
	t.Helper()
	return enqueueRaw(t, server, EnqueueRequest{RepoPath: repo.Path(), GitRef: sha, Branch: "main", Source: storage.JobSourcePostCommit})
}

// checkoutFiles records hook files and modes before an attempted change.
func checkoutFiles(t *testing.T, root string) map[string]string {
	return hookFiles(t, filepath.Join(root, ".git", "hooks"))
}

func hookFiles(t *testing.T, hooks string) map[string]string {
	t.Helper()
	files := map[string]string{}
	entries, err := os.ReadDir(hooks)
	if errors.Is(err, os.ErrNotExist) {
		return files
	}
	require.NoError(t, err)
	info, err := os.Stat(hooks)
	require.NoError(t, err)
	files[hooks] = info.Mode().String()
	for _, entry := range entries {
		path := filepath.Join(hooks, entry.Name())
		info, err := os.Lstat(path)
		require.NoError(t, err)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		files[path] = info.Mode().String() + "\n" + string(data)
	}
	return files
}

func TestWebRepositoriesAddPauseRemove(t *testing.T) {
	assert := assert.New(t)
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	first := repo.CommitFile("a.txt", "a\n", "first")
	other := testutil.NewGitRepo(t)
	otherSHA := other.CommitFile("b.txt", "b\n", "other")
	_, err := server.db.GetOrCreateRepo(other.Path())
	require.NoError(t, err)

	nested := filepath.Join(repo.Path(), "src")
	require.NoError(t, os.Mkdir(nested, 0o755))
	out, err := addWebRepository(ctx, server, "  "+nested+"  ")
	require.NoError(t, err)
	row, ok := listedWebRepository(out, repo.Path())
	require.True(t, ok)
	assert.False(row.Paused)
	hook, err := os.ReadFile(filepath.Join(repo.Path(), ".git", "hooks", "post-commit"))
	require.NoError(t, err)
	assert.Contains(string(hook), "post-commit")

	out = setWebRepositoryPaused(t, ctx, server, repo.Path(), true)
	row, _ = listedWebRepository(out, repo.Path())
	assert.True(row.Paused)
	response := postCommitEnqueue(t, server, repo, first)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(response.Body.String(), "reviews are paused for this repository")
	enqueueViaHTTP(t, server, EnqueueRequest{RepoPath: repo.Path(), GitRef: first})

	out = setWebRepositoryPaused(t, ctx, server, repo.Path(), false)
	row, _ = listedWebRepository(out, repo.Path())
	assert.False(row.Paused)
	second := repo.CommitFile("a.txt", "b\n", "second")
	response = postCommitEnqueue(t, server, repo, second)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())

	remove := &WebRepositoryRemoveInput{}
	remove.Body.RootPath = repo.Path()
	out, err = server.humaRemoveWebRepository(ctx, remove)
	require.NoError(t, err)
	_, ok = listedWebRepository(out, repo.Path())
	assert.False(ok)
	_, ok = listedWebRepository(out, other.Path())
	assert.True(ok)
	for _, paused := range []bool{true, false} {
		input := &WebRepositoryPausedInput{}
		input.Body.RootPath = repo.Path()
		input.Body.Paused = paused
		_, err = server.humaSetWebRepositoryPaused(ctx, input)
		require.Error(t, err)
		state, stateErr := server.db.RepoReviewState(ctx, repo.Path())
		require.NoError(t, stateErr)
		assert.Equal(storage.RepoReviewsRemoved, state)
	}
	third := repo.CommitFile("a.txt", "c\n", "third")
	response = postCommitEnqueue(t, server, repo, third)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(response.Body.String(), "paused")
	response = postCommitEnqueue(t, server, other, otherSHA)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	enqueueViaHTTP(t, server, EnqueueRequest{RepoPath: repo.Path(), GitRef: third})
	jobs, err := server.db.ListJobs("", filepath.ToSlash(repo.Path()), 0, 0)
	require.NoError(t, err)
	assert.Len(jobs, 3)

	out, err = addWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	row, ok = listedWebRepository(out, repo.Path())
	require.True(t, ok)
	assert.False(row.Paused)
}

func TestWebRepositoryResumeManualReviewAndRemoveHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test hook uses a shell script")
	}
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	first := repo.CommitFile("a.txt", "first\n", "first")
	enqueueViaHTTP(t, server, EnqueueRequest{RepoPath: repo.Path(), GitRef: first})

	marker := filepath.Join(t.TempDir(), "hook-calls")
	binary := filepath.Join(t.TempDir(), "roborev")
	require.NoError(t, os.WriteFile(binary, []byte(fmt.Sprintf("#!/bin/sh\necho roborev \"$@\" >> %q\n", marker)), 0o755))
	server.hookBinary = func() (string, error) { return binary, nil }
	repo.WriteNamedHook("post-commit", fmt.Sprintf("#!/bin/sh\necho existing-commit >> %q\n", marker))
	repo.WriteNamedHook("pre-push", fmt.Sprintf("#!/bin/sh\necho existing-push >> %q\n", marker))
	repo.WriteNamedHook("post-rewrite", fmt.Sprintf("#!/bin/sh\necho existing-rewrite >> %q\n", marker))
	_, err := addWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	setWebRepositoryPaused(t, ctx, server, repo.Path(), true)
	setWebRepositoryPaused(t, ctx, server, repo.Path(), false)
	repo.WriteFile("a.txt", "second\n")
	repo.Run("add", "a.txt")
	repo.Run("commit", "-m", "second")
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "roborev post-commit\nexisting-commit\n", string(data))

	remove := &WebRepositoryRemoveInput{}
	remove.Body.RootPath = repo.Path()
	hooks := checkoutFiles(t, repo.Path())
	_, err = server.humaRemoveWebRepository(ctx, remove)
	require.NoError(t, err)
	assert.Equal(t, hooks, checkoutFiles(t, repo.Path()))
}

func TestWebRepositoryResumeExternalHooks(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	setWebRepositoryPaused(t, ctx, server, repo.Path(), true)
	hooks := t.TempDir()
	repo.Run("config", "core.hooksPath", hooks)
	binary, err := server.hookBinary()
	require.NoError(t, err)
	require.NoError(t, githook.InstallAllWithOptions(hooks, githook.InstallOptions{BinaryPath: binary}))
	before, err := os.ReadFile(filepath.Join(hooks, "post-commit"))
	require.NoError(t, err)
	input := &WebRepositoryPausedInput{}
	input.Body.RootPath = repo.Path()
	_, err = server.humaSetWebRepositoryPaused(ctx, input)
	require.NoError(t, err)
	state, err := server.db.RepoReviewState(ctx, repo.Path())
	require.NoError(t, err)
	assert.Empty(t, state)
	after, err := os.ReadFile(filepath.Join(hooks, "post-commit"))
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestWebRepositoriesExcludeSyncedIdentity(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	_, err = server.db.ExecContext(ctx, `INSERT INTO repos (root_path, name) VALUES (?, ?)`, "example.com/example/repo", "synced")
	require.NoError(t, err)
	out, err := server.webRepositories(ctx)
	require.NoError(t, err)
	assert.Len(t, out.Body.Repositories, 1)
	assert.Equal(t, filepath.ToSlash(repo.Path()), out.Body.Repositories[0].RootPath)
}

func TestWebRepositoryStateMovesWithRepository(t *testing.T) {
	for _, state := range []string{storage.RepoReviewsPaused, storage.RepoReviewsRemoved} {
		t.Run(state, func(t *testing.T) {
			server, ctx := repositoriesTestServer(t)
			checkout := testutil.NewGitRepo(t)
			repo, err := server.db.GetOrCreateRepo(checkout.Path())
			require.NoError(t, err)
			movedPath := filepath.Join(t.TempDir(), "moved")
			ready, release := make(chan struct{}), make(chan struct{})
			released := false
			t.Cleanup(func() {
				if !released {
					close(release)
				}
			})
			server.testBeforeWebRepoStateSet = func() {
				close(ready)
				<-release
			}
			stateDone := make(chan error, 1)
			go func() {
				_, err := server.setWebRepositoryState(ctx, repo.RootPath, state)
				stateDone <- err
			}()
			testutil.ReceiveWithTimeout(t, ready, workerStartTimeout)
			if server.scheduledRepoMu.TryLock() {
				server.scheduledRepoMu.Unlock()
				t.Error("state update did not hold the repository lifecycle lock")
			}
			moveStarted, moveDone := make(chan struct{}), make(chan error, 1)
			go func() {
				close(moveStarted)
				input := &MoveRepoInput{}
				input.Body.RepoID, input.Body.Path = repo.ID, movedPath
				_, err := server.humaMoveRepo(ctx, input)
				moveDone <- err
			}()
			testutil.ReceiveWithTimeout(t, moveStarted, workerStartTimeout)
			close(release)
			released = true
			require.NoError(t, testutil.ReceiveWithTimeout(t, stateDone, workerStartTimeout))
			err = testutil.ReceiveWithTimeout(t, moveDone, workerStartTimeout)
			require.NoError(t, err)
			oldState, err := server.db.RepoReviewState(ctx, repo.RootPath)
			require.NoError(t, err)
			assert.Empty(t, oldState)
			movedState, err := server.db.RepoReviewState(ctx, movedPath)
			require.NoError(t, err)
			assert.Equal(t, state, movedState)
		})
	}
}

func TestPostCommitStateChangeBeforeEnqueue(t *testing.T) {
	for _, panel := range []bool{false, true} {
		t.Run(fmt.Sprintf("panel=%v", panel), func(t *testing.T) {
			server, ctx := repositoriesTestServer(t)
			repo := testutil.NewGitRepo(t)
			if panel {
				repo.WriteFile(".roborev.toml", panelTOML)
			}
			sha := repo.CommitFile("a.txt", "a", "first")
			_, err := server.db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
			server.testBeforePostCommitCheck = func() {
				setWebRepositoryPaused(t, ctx, server, repo.Path(), true)
			}
			response := postCommitEnqueue(t, server, repo, sha)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), "paused")
			jobs, err := server.db.ListJobs("", "", 0, 0)
			require.NoError(t, err)
			assert.Empty(t, jobs)
		})
	}
}

func TestWebRepositoriesUnknownReviewState(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	_, err = server.db.ExecContext(ctx, `INSERT INTO daemon_state (key, value, updated_at) VALUES (?, ?, datetime('now'))`, "repo_reviews:"+filepath.ToSlash(filepath.Clean(repo.Path())), "unknown")
	require.NoError(t, err)
	_, err = server.webRepositories(ctx)
	assert.Equal(t, http.StatusInternalServerError, errorStatus(err))
}

func TestWebRepositoriesStateClearedByRegistration(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	setWebRepositoryPaused(t, ctx, server, repo.Path(), true)
	body, err := json.Marshal(map[string]string{"repo_path": repo.Path()})
	require.NoError(t, err)
	response := serveHuma(t, server, http.MethodPost, "/api/repos/register", body)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	state, err := server.db.RepoReviewState(ctx, repo.Path())
	require.NoError(t, err)
	assert.Empty(t, state)
}

func TestWebRepositoriesLinkedWorktree(t *testing.T) {
	for _, separate := range []bool{false, true} {
		t.Run(fmt.Sprintf("separate=%v", separate), func(t *testing.T) {
			server, ctx := repositoriesTestServer(t)
			repo := testutil.NewGitRepo(t)
			repo.CommitFile("a.txt", "a\n", "first")
			linked := filepath.Join(t.TempDir(), "linked")
			repo.Run("worktree", "add", "-b", "feature", linked)
			if separate {
				repo.Run("config", "extensions.worktreeConfig", "true")
				hooks := filepath.Join(repo.Path(), ".git", "worktrees", "linked", "hooks")
				relative, err := filepath.Rel(linked, hooks)
				require.NoError(t, err)
				runGitIn(t, linked, "config", "--worktree", "core.hooksPath", relative)
			}
			out, err := addWebRepository(ctx, server, linked)
			if separate {
				assert.Equal(t, http.StatusConflict, errorStatus(err))
				return
			}
			require.NoError(t, err)
			_, ok := listedWebRepository(out, repo.Path())
			assert.True(t, ok)
			assert.FileExists(t, filepath.Join(repo.Path(), ".git", "hooks", "post-commit"))
		})
	}
}

func runGitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	output, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func TestWebRepositoriesRejectInvalidPaths(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	for _, path := range []string{"", "relative/path", t.TempDir()} {
		_, err := addWebRepository(ctx, server, path)
		assert.Equal(t, http.StatusBadRequest, errorStatus(err), path)
	}
	repos, err := server.db.ListRepos()
	require.NoError(t, err)
	assert.Empty(t, repos)
}

func TestWebRepositoriesRefuseHooksAddCantOwn(t *testing.T) {
	cases := []struct {
		name    string
		outside bool
		setup   func(t *testing.T, repo *testutil.TestRepo) string
	}{
		{"shared hooks folder", true, func(t *testing.T, repo *testutil.TestRepo) string {
			hooks := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(hooks, "post-commit"), []byte("existing hook\n"), 0o750))
			repo.Run("config", "core.hooksPath", hooks)
			return hooks
		}},
		{"non-shell pre-push", false, func(t *testing.T, repo *testutil.TestRepo) string {
			repo.WriteNamedHook("pre-push", "#!/usr/bin/env python3\nprint('hi')\n")
			return filepath.Join(repo.Path(), ".git", "hooks")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, ctx := repositoriesTestServer(t)
			repo := testutil.NewGitRepo(t)
			configuredHooks := tc.setup(t, repo)
			before := checkoutFiles(t, repo.Path())
			configuredBefore := hookFiles(t, configuredHooks)
			_, err := addWebRepository(ctx, server, repo.Path())
			assert.Equal(t, http.StatusConflict, errorStatus(err))
			if tc.outside {
				assert.Contains(t, err.Error(), "outside .git")
			}
			assert.NotContains(t, err.Error(), "roborev init")
			assert.Equal(t, before, checkoutFiles(t, repo.Path()))
			assert.Equal(t, configuredBefore, hookFiles(t, configuredHooks))
			repos, err := server.db.ListRepos()
			require.NoError(t, err)
			assert.Empty(t, repos)
		})
	}
}

func TestWebRepositoriesRefuseNonExecutableHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not use Unix execute bits")
	}
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.WriteNamedHook("post-commit", "#!/bin/sh\necho existing\n")
	require.NoError(t, os.Chmod(repo.HookPath, 0o644))
	before := checkoutFiles(t, repo.Path())
	_, err := addWebRepository(ctx, server, repo.Path())
	require.Equal(t, http.StatusConflict, errorStatus(err))
	assert.Contains(t, err.Error(), "post-commit")
	assert.Contains(t, err.Error(), "press Add repository again")
	repos, err := server.db.ListRepos()
	require.NoError(t, err)
	assert.Empty(t, repos)
	_, err = server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	setWebRepositoryPaused(t, ctx, server, repo.Path(), true)
	input := &WebRepositoryPausedInput{}
	input.Body.RootPath = repo.Path()
	_, err = server.humaSetWebRepositoryPaused(ctx, input)
	require.NoError(t, err)
	assert.Equal(t, before, checkoutFiles(t, repo.Path()))
}

func TestWebRepositoriesRequireLocalBrowser(t *testing.T) {
	server, _ := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	before := checkoutFiles(t, repo.Path())
	handler, sessions := newBrowserHandlerFixtureWithCore(t, testBrowserAuthToken, server.httpServer.Handler)
	credentials, err := sessions.Login(testBrowserAuthToken)
	require.NoError(t, err)
	for _, request := range []struct {
		path string
		body any
	}{
		{"/api/ui/repositories", map[string]string{"path": repo.Path()}},
		{"/api/ui/repositories/paused", map[string]any{"root_path": repo.Path(), "paused": true}},
		{"/api/ui/repositories/remove", map[string]string{"root_path": repo.Path()}},
	} {
		req := browserRequest(t.Context(), http.MethodPost, request.path, request.body)
		req.AddCookie(sessions.Cookie(credentials.Ambient))
		req.Header.Set(WebSessionHeader, credentials.Tab)
		req.Header.Set(WebCSRFHeader, credentials.CSRF)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		assert.Equal(t, http.StatusForbidden, recorder.Code, request.path)
	}
	assert.Equal(t, before, checkoutFiles(t, repo.Path()))
	states, err := server.db.RepoReviewStates(t.Context())
	require.NoError(t, err)
	assert.Empty(t, states)
	req := browserRequest(t.Context(), http.MethodGet, "/api/ui/repositories", nil)
	req.AddCookie(sessions.Cookie(credentials.Ambient))
	req.Header.Set(WebSessionHeader, credentials.Tab)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, filepath.ToSlash(recorder.Body.String()), filepath.ToSlash(repo.Path()))
}

func reviewWebRepository(ctx context.Context, server *Server, path string) (*WebReviewOutput, error) {
	input := &WebRepositoryReviewInput{}
	input.Body.RootPath = path
	return server.humaReviewWebRepository(ctx, input)
}

func TestWebRepositoryReviewLatest(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("a.txt", "hello\n", "first")
	_, err := reviewWebRepository(ctx, server, repo.Path())
	require.Equal(t, http.StatusNotFound, errorStatus(err))
	_, err = server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	_, err = reviewWebRepository(t.Context(), server, repo.Path())
	require.Equal(t, http.StatusForbidden, errorStatus(err))
	out, err := reviewWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	assert.True(t, out.Body.Queued, out.Body.Reason)
	reply, err := json.Marshal(out.Body)
	require.NoError(t, err)
	assert.JSONEq(t, `{"queued":true,"reason":""}`, string(reply), "the reply carries no job fields")
	jobs, err := server.db.ListJobs("", filepath.ToSlash(repo.Path()), 0, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, sha, jobs[0].GitRef)

	remove := &WebRepositoryRemoveInput{}
	remove.Body.RootPath = repo.Path()
	_, err = server.humaRemoveWebRepository(ctx, remove)
	require.NoError(t, err)
}

func TestWebRepositoryReviewQueuesPausedRepository(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a", "change")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	require.NoError(t, server.db.SetRepoReviewState(ctx, repo.Path(), storage.RepoReviewsPaused))
	out, err := reviewWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	assert.True(t, out.Body.Queued, out.Body.Reason)
}

func TestWebReviewAgentStatus(t *testing.T) {
	server, _ := repositoriesTestServer(t)
	server.agentHealth.stop()
	server.agentHealth = newAgentHealthCache()
	t.Cleanup(server.agentHealth.stop)
	release := make(chan struct{})
	server.agentHealth.run = func(context.Context, *config.Config) (storage.ComponentHealth, bool) {
		<-release
		return storage.ComponentHealth{Name: "agents"}, false
	}
	out, err := server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	assert.True(t, out.Body.ReviewAgentsAvailable, "available while the first check runs")

	close(release)
	server.agentHealth.wait()
	out, err = server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	assert.False(t, out.Body.ReviewAgentsAvailable)
}

func TestWebRepositoryReviewReportsSkippedAndUnavailable(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", "excluded_commit_patterns = [\"skipme\"]\n")
	repo.CommitFile("a.txt", "a", "skipme: change")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	out, err := reviewWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	assert.False(t, out.Body.Queued)
	assert.Contains(t, out.Body.Reason, "excluded pattern")

	server.agentHealth.wait()
	server.configWatcher.Config().CodexCmd = filepath.Join(t.TempDir(), "missing-codex")
	repo.WriteFile(".roborev.toml", "review_agent = \"codex\"\n")
	repo.CommitFile("a.txt", "b", "change")
	out, err = reviewWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	assert.False(t, out.Body.Queued)
	assert.Contains(t, out.Body.Reason, "no review agent available")
}

func TestWebRepositoryReviewUsesRepositoryAgent(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	server.agentHealth.wait()
	server.configWatcher.Config().DefaultAgent = "unavailable-agent"
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", "review_agent = \"test\"\n")
	repo.CommitFile("a.txt", "a", "change")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	out, err := reviewWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	assert.True(t, out.Body.Queued, out.Body.Reason)
}

func TestWebReviewAgentStatusUsesRepositoryAgent(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	server.agentHealth.wait()
	server.configWatcher.Config().DefaultAgent = "unavailable-agent"
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", "review_agent = \"test\"\n")
	repo.CommitFile("a.txt", "a", "change")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)

	// Wait for the health check to observe the unavailable global agent.
	_, err = server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	server.agentHealth.wait()
	out, err := server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	assert.True(t, out.Body.ReviewAgentsAvailable, "the repository's test agent can run manual reviews")

	review, err := reviewWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	assert.True(t, review.Body.Queued, review.Body.Reason)
}

func TestWebReviewAgentStatusRejectsStaleNestedCheckout(t *testing.T) {
	server, _ := repositoriesTestServer(t)
	server.agentHealth.wait()
	server.configWatcher.Config().DefaultAgent = "unavailable-agent"
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a", "change")
	stale := filepath.Join(repo.Path(), "removed-checkout")
	require.NoError(t, os.Mkdir(stale, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stale, ".roborev.toml"), []byte("review_agent = \"test\"\n"), 0o600))
	_, err := server.db.GetOrCreateRepo(stale)
	require.NoError(t, err)

	_, err = server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	server.agentHealth.wait()
	status, err := server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	assert.False(t, status.Body.ReviewAgentsAvailable, "a directory inside another checkout is not the watched checkout")
}

func TestWebReviewAgentStatusUsesRepositoryACPPanel(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	server.agentHealth.wait()
	server.configWatcher.Config().DefaultAgent = "unavailable-agent"
	repo := testutil.NewGitRepo(t)
	command, err := exec.LookPath("git")
	require.NoError(t, err)
	repo.WriteFile(".roborev.toml", fmt.Sprintf(`
[acp.local]
command = %q
[review]
default_panel = "local"
[review.subagents.one]
agent = "acp.local"
[review.panels.local]
members = ["one"]
`, command))
	repo.CommitFile("a.txt", "a", "change")
	_, err = server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)

	_, err = server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	server.agentHealth.wait()
	status, err := server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	assert.True(t, status.Body.ReviewAgentsAvailable, "the repository's ACP panel can run manual reviews")
	review, err := reviewWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	assert.True(t, review.Body.Queued, review.Body.Reason)
}

func TestWebReviewAgentStatusUsesProjectReasoning(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	server.agentHealth.wait()
	cfg := server.configWatcher.Config()
	cfg.DefaultAgent = "test"
	cfg.CodexCmd = filepath.Join(t.TempDir(), "missing-codex")
	cfg.ReviewReasoning = "thorough"
	cfg.ReviewAgentThorough = "codex"
	cfg.ReviewAgentFast = "test"
	cfg.Projects = map[string]config.ProjectConfig{
		"example.com/team/project-a": {ReviewReasoning: "fast"},
	}
	repo := testutil.NewGitRepo(t)
	repo.AddRemote("origin", "https://example.com/team/project-a.git")
	sha := repo.CommitFile("a.txt", "a", "change")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)

	_, err = server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	server.agentHealth.wait()
	status, err := server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	assert.True(t, status.Body.ReviewAgentsAvailable, "project reasoning selects the available test agent")
	review, err := reviewWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	require.True(t, review.Body.Queued, review.Body.Reason)
	jobs, err := server.db.ListJobs("", filepath.ToSlash(repo.Path()), 0, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, sha, jobs[0].GitRef)
	assert.Equal(t, "test", jobs[0].Agent)
}

func TestWebRepositoryReviewRefreshesSelectedIdentitySource(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	checkout := testutil.NewGitRepo(t)
	checkout.CommitFile("a.txt", "a", "change")
	repo, err := server.db.GetOrCreateRepo(checkout.Path(), "acme/app")
	require.NoError(t, err)
	require.Empty(t, repo.IdentitySource)
	checkout.WriteFile(".roborev-id", "acme/app\n")
	out, err := reviewWebRepository(ctx, server, checkout.Path())
	require.NoError(t, err)
	assert.True(t, out.Body.Queued, out.Body.Reason)
	refreshed, err := server.db.GetOrCreateRepo(checkout.Path())
	require.NoError(t, err)
	assert.Equal(t, repo.ID, refreshed.ID)
	assert.Equal(t, "explicit", refreshed.IdentitySource)
}

func TestWebReviewAgentStatusUsesExperimentAgent(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	server.agentHealth.wait()
	cfg := server.configWatcher.Config()
	cfg.DefaultAgent = "unavailable-agent"
	enabled, ratio := true, 1.0
	cfg.Experiments = map[string]config.ExperimentDefinition{
		"review-test": {
			Enabled: &enabled, Ratio: &ratio,
			Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowReview},
			Config:    map[string]any{"review_agent": "test"},
		},
	}
	repo := testutil.NewGitRepo(t)
	repo.Run("checkout", "-b", "feature")
	sha := repo.CommitFile("a.txt", "a", "change")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)

	_, err = server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	server.agentHealth.wait()
	status, err := server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	assert.True(t, status.Body.ReviewAgentsAvailable, "the experiment's test agent can run manual reviews")

	review, err := reviewWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	require.True(t, review.Body.Queued, review.Body.Reason)
	jobs, err := server.db.ListJobs("", filepath.ToSlash(repo.Path()), 0, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, sha, jobs[0].GitRef)
	assert.Equal(t, "test", jobs[0].Agent)
	require.Len(t, jobs[0].Experiments, 1)
	assert.Equal(t, "experiment", jobs[0].Experiments[0].Arm)
}

func TestWebReviewAgentStatusUsesStoredRepositoryIdentity(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	server.agentHealth.wait()
	cfg := server.configWatcher.Config()
	cfg.DefaultAgent = "unavailable-agent"
	enabled, ratio := true, 0.5
	cfg.Experiments = map[string]config.ExperimentDefinition{
		"review-test": {
			Enabled: &enabled, Ratio: &ratio,
			Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowReview},
			Config:    map[string]any{"review_agent": "test"},
		},
	}
	const savedRemote = "https://example.com/team/project-a.git"
	const currentRemote = "https://example.com/team/project-b.git"
	repo := testutil.NewGitRepo(t)
	repo.Run("checkout", "-b", "feature")
	repo.AddRemote("origin", savedRemote)
	sha := repo.CommitFile("a.txt", "a", "change")
	stored, err := server.db.GetOrCreateRepo(repo.Path(), savedRemote, "remote")
	require.NoError(t, err)
	assert.Equal(t, savedRemote, stored.Identity)
	repo.Run("remote", "set-url", "origin", currentRemote)

	_, err = server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	server.agentHealth.wait()
	status, err := server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	assert.True(t, status.Body.ReviewAgentsAvailable, "the stored identity selects an available experiment agent")
	review, err := reviewWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	require.True(t, review.Body.Queued, review.Body.Reason)
	jobs, err := server.db.ListJobs("", filepath.ToSlash(repo.Path()), 0, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, sha, jobs[0].GitRef)
	assert.Equal(t, "test", jobs[0].Agent)
	require.Len(t, jobs[0].Experiments, 1)
	assert.Equal(t, "experiment", jobs[0].Experiments[0].Arm)
	stored, err = server.db.GetRepoByPath(repo.Path())
	require.NoError(t, err)
	assert.Equal(t, savedRemote, stored.Identity)
}

func TestWebReviewAgentStatusRejectsUnavailableRepositoryOverride(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	server.agentHealth.wait()
	cfg := server.configWatcher.Config()
	cfg.DefaultAgent = "test"
	cfg.CodexCmd = filepath.Join(t.TempDir(), "missing-codex")
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", "review_agent = \"codex\"\n")
	repo.CommitFile("a.txt", "a", "change")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)

	_, err = server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	server.agentHealth.wait()
	status, err := server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	assert.False(t, status.Body.ReviewAgentsAvailable, "the watched repository cannot use the global agent")
	review, err := reviewWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	assert.False(t, review.Body.Queued)
	assert.Contains(t, review.Body.Reason, "no review agent available")
}

func TestWebReviewAgentStatusUsesDetachedHeadExperiment(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	server.agentHealth.wait()
	cfg := server.configWatcher.Config()
	cfg.DefaultAgent = "unavailable-agent"
	enabled, ratio := true, 1.0
	cfg.Experiments = map[string]config.ExperimentDefinition{
		"review-test": {
			Enabled: &enabled, Ratio: &ratio,
			Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowReview},
			Config:    map[string]any{"review_agent": "test"},
		},
	}
	repo := testutil.NewGitRepo(t)
	repo.Run("checkout", "-b", "feature")
	sha := repo.CommitFile("a.txt", "a", "change")
	repo.Run("checkout", "--detach")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)

	_, err = server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	server.agentHealth.wait()
	status, err := server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	assert.True(t, status.Body.ReviewAgentsAvailable, "the inferred branch selects an available experiment agent")
	review, err := reviewWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	require.True(t, review.Body.Queued, review.Body.Reason)
	jobs, err := server.db.ListJobs("", filepath.ToSlash(repo.Path()), 0, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, sha, jobs[0].GitRef)
	assert.Equal(t, "test", jobs[0].Agent)
	assert.Equal(t, "feature", jobs[0].Branch)
	require.Len(t, jobs[0].Experiments, 1)
	assert.Equal(t, "experiment", jobs[0].Experiments[0].Arm)
}

func TestWebRepositoryReviewRejectsMissingNestedGitDirectory(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	parent := testutil.NewGitRepo(t)
	parent.CommitFile("parent.txt", "parent", "parent")
	child := testutil.NewGitRepo(t)
	child.CommitFile("child.txt", "child", "child")
	nested := filepath.Join(parent.Path(), "nested")
	require.NoError(t, os.Rename(child.Path(), nested))
	_, err := server.db.GetOrCreateRepo(parent.Path())
	require.NoError(t, err)
	_, err = server.db.GetOrCreateRepo(nested)
	require.NoError(t, err)
	require.NoError(t, os.Rename(filepath.Join(nested, ".git"), filepath.Join(t.TempDir(), "child-git")))

	review, err := reviewWebRepository(ctx, server, nested)
	if err == nil {
		assert.False(t, review.Body.Queued, "a missing nested checkout must not review its parent")
	}
	jobs, err := server.db.ListJobs("", "", 0, 0)
	require.NoError(t, err)
	assert.Empty(t, jobs, "neither the parent nor the missing checkout should be queued")
}

func TestWebRepositoryReviewRejectsRemovedRepository(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a", "change")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	remove := &WebRepositoryRemoveInput{}
	remove.Body.RootPath = repo.Path()
	_, err = server.humaRemoveWebRepository(ctx, remove)
	require.NoError(t, err)

	_, err = reviewWebRepository(ctx, server, repo.Path())
	assert.Equal(t, http.StatusNotFound, errorStatus(err))
	jobs, err := server.db.ListJobs("", "", 0, 0)
	require.NoError(t, err)
	assert.Empty(t, jobs)
}
