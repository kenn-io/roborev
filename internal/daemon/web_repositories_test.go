package daemon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		if repo.RootPath == root {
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

// checkoutFiles records the files a failed Add must leave as it found them:
// Git config, .gitignore, and every hook file with its mode.
func checkoutFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, path := range []string{filepath.Join(root, ".git", "config"), filepath.Join(root, ".gitignore")} {
		if data, err := os.ReadFile(path); err == nil {
			files[path] = string(data)
		}
	}
	hooks := filepath.Join(root, ".git", "hooks")
	entries, err := os.ReadDir(hooks)
	if errors.Is(err, os.ErrNotExist) {
		return files
	}
	require.NoError(t, err)
	files[hooks] = "dir"
	for _, entry := range entries {
		path := filepath.Join(hooks, entry.Name())
		info, err := os.Lstat(path)
		require.NoError(t, err)
		data, _ := os.ReadFile(path)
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
	assert.NoFileExists(filepath.Join(repo.Path(), ".gitignore"))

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
	third := repo.CommitFile("a.txt", "c\n", "third")
	response = postCommitEnqueue(t, server, repo, third)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(response.Body.String(), "paused")
	response = postCommitEnqueue(t, server, other, otherSHA)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	jobs, err := server.db.ListJobs("", repo.Path(), 0, 0)
	require.NoError(t, err)
	assert.Len(jobs, 2)

	out, err = addWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	row, ok = listedWebRepository(out, repo.Path())
	require.True(t, ok)
	assert.False(row.Paused)
	assert.Equal(2, row.Reviews)
}

func TestWebRepositoriesUnknownReviewState(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("a.txt", "a\n", "first")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	require.NoError(t, server.db.SetRepoReviewState(ctx, repo.Path(), "unknown"))
	_, err = server.webRepositories(ctx)
	assert.Equal(t, http.StatusInternalServerError, errorStatus(err))
	response := postCommitEnqueue(t, server, repo, sha)
	assert.Equal(t, http.StatusInternalServerError, response.Code)
}

func TestWebRepositoriesStateClearedByRegistration(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	out, err := server.humaGetWebRepositories(ctx, nil)
	require.NoError(t, err)
	row, ok := listedWebRepository(out, repo.Path())
	require.True(t, ok)
	assert.False(t, row.Paused, "a repo registered without hooks lists as not paused")

	setWebRepositoryPaused(t, ctx, server, repo.Path(), true)
	response := serveHuma(t, server, http.MethodPost, "/api/repos/register", []byte(`{"repo_path":"`+repo.Path()+`"}`))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	state, err := server.db.RepoReviewState(ctx, repo.Path())
	require.NoError(t, err)
	assert.Empty(t, state)
}

func TestWebRepositoriesLinkedWorktree(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	logPath := filepath.Join(t.TempDir(), "commits.log")
	t.Setenv("ROBOREV_TEST_COMMIT_LOG", logPath)
	binary := filepath.Join(t.TempDir(), "roborev")
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' \"$PWD\" >> \"$ROBOREV_TEST_COMMIT_LOG\"\n"), 0o755))
	server.hookBinary = func() (string, error) { return binary, nil }
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a\n", "first")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "-b", "feature", linked)
	hooks := filepath.Join(repo.Path(), ".git", "worktrees", "linked", "hooks")
	repo.Run("config", "extensions.worktreeConfig", "true")
	relativeHooks, err := filepath.Rel(linked, hooks)
	require.NoError(t, err)
	runGitIn(t, linked, "config", "--worktree", "core.hooksPath", relativeHooks)

	out, err := addWebRepository(ctx, server, linked)
	require.NoError(t, err)
	_, ok := listedWebRepository(out, repo.Path())
	assert.True(t, ok, "state groups under the main checkout")
	assert.FileExists(t, filepath.Join(hooks, "post-commit"))
	assert.FileExists(t, filepath.Join(repo.Path(), ".git", "hooks", "post-commit"))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), "main.txt"), []byte("main\n"), 0o644))
	runGitIn(t, repo.Path(), "add", "main.txt")
	runGitIn(t, repo.Path(), "commit", "-m", "main commit")
	require.NoError(t, os.WriteFile(filepath.Join(linked, "linked.txt"), []byte("linked\n"), 0o644))
	runGitIn(t, linked, "add", "linked.txt")
	runGitIn(t, linked, "commit", "-m", "linked commit")
	log, err := os.ReadFile(logPath)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{repo.Path(), linked}, strings.Fields(string(log)))
}

func TestWebRepositoriesLinkedWorktreePreflightsBoth(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a\n", "first")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "-b", "feature", linked)
	hooks := filepath.Join(repo.Path(), ".git", "worktrees", "linked", "hooks")
	repo.Run("config", "extensions.worktreeConfig", "true")
	runGitIn(t, linked, "config", "--worktree", "core.hooksPath", hooks)
	repo.WriteNamedHook("pre-push", "#!/usr/bin/env python3\nprint('existing')\n")
	before := checkoutFiles(t, repo.Path())
	_, err := addWebRepository(ctx, server, linked)
	assert.Equal(t, http.StatusConflict, errorStatus(err))
	assert.Equal(t, before, checkoutFiles(t, repo.Path()))
	assert.NoFileExists(t, filepath.Join(hooks, "post-commit"))
	repos, err := server.db.ListRepos()
	require.NoError(t, err)
	assert.Empty(t, repos)
}

func TestWebRepositoriesLinkedWorktreeDefaultHooks(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a\n", "first")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "-b", "feature", linked)
	out, err := addWebRepository(ctx, server, linked)
	require.NoError(t, err)
	_, ok := listedWebRepository(out, repo.Path())
	assert.True(t, ok)
	assert.FileExists(t, filepath.Join(repo.Path(), ".git", "hooks", "post-commit"))
}

func TestWebRepositoriesLinkedWorktreeDefaultHooksRollback(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a\n", "first")
	repo.CommitFile(".gitignore", "existing\n", "ignore")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "-b", "feature", linked)
	before := checkoutFiles(t, repo.Path())
	_, err := server.db.ExecContext(ctx, `CREATE TRIGGER fail_repo_insert BEFORE INSERT ON repos BEGIN SELECT RAISE(FAIL, 'injected'); END`)
	require.NoError(t, err)
	_, err = addWebRepository(ctx, server, linked)
	assert.Equal(t, http.StatusInternalServerError, errorStatus(err))
	after := checkoutFiles(t, repo.Path())
	assert.Equal(t, before, after)
}

func TestWebRepositoriesLinkedWorktreeRejectsRelativeOutsideHooks(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a\n", "first")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "-b", "feature", linked)
	repo.Run("config", "extensions.worktreeConfig", "true")
	runGitIn(t, linked, "config", "--worktree", "core.hooksPath", ".git/hooks")
	before := checkoutFiles(t, repo.Path())
	_, err := addWebRepository(ctx, server, linked)
	assert.Equal(t, http.StatusConflict, errorStatus(err))
	assert.Equal(t, before, checkoutFiles(t, repo.Path()))
}

func TestWebRepositoriesLinkedWorktreeFailedAddRestoresBoth(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a\n", "first")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "-b", "feature", linked)
	hooks := filepath.Join(repo.Path(), ".git", "worktrees", "linked", "hooks")
	repo.Run("config", "extensions.worktreeConfig", "true")
	relativeHooks, err := filepath.Rel(linked, hooks)
	require.NoError(t, err)
	runGitIn(t, linked, "config", "--worktree", "core.hooksPath", relativeHooks)
	worktreeConfig := filepath.Join(repo.Path(), ".git", "worktrees", "linked", "config.worktree")
	configBefore, err := os.ReadFile(worktreeConfig)
	require.NoError(t, err)
	before := checkoutFiles(t, repo.Path())
	_, err = server.db.ExecContext(ctx, `CREATE TRIGGER fail_repo_insert BEFORE INSERT ON repos BEGIN SELECT RAISE(FAIL, 'injected'); END`)
	require.NoError(t, err)
	_, err = addWebRepository(ctx, server, linked)
	assert.Equal(t, http.StatusInternalServerError, errorStatus(err))
	after := checkoutFiles(t, repo.Path())
	assert.Equal(t, before, after)
	configAfter, err := os.ReadFile(worktreeConfig)
	require.NoError(t, err)
	assert.Equal(t, configBefore, configAfter)
	assert.NoDirExists(t, hooks)
	repos, err := server.db.ListRepos()
	require.NoError(t, err)
	assert.Empty(t, repos)
}

func TestWebRepositoriesLinkedWorktreeSecondInstallFailureRestoresBoth(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a\n", "first")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "-b", "feature", linked)
	hooks := filepath.Join(repo.Path(), ".git", "worktrees", "linked", "hooks")
	repo.Run("config", "extensions.worktreeConfig", "true")
	runGitIn(t, linked, "config", "--worktree", "core.hooksPath", hooks)
	repo.WriteNamedHook("post-rewrite", "#!/bin/sh\necho existing\n")
	require.NoError(t, os.Chmod(repo.GetHookPath("post-rewrite"), 0o555))
	before := checkoutFiles(t, repo.Path())
	_, err := addWebRepository(ctx, server, linked)
	assert.Equal(t, http.StatusInternalServerError, errorStatus(err))
	after := checkoutFiles(t, repo.Path())
	assert.Equal(t, before, after)
	assert.NoDirExists(t, hooks)
	repos, err := server.db.ListRepos()
	require.NoError(t, err)
	assert.Empty(t, repos)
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
		name       string
		suggestCLI bool
		setup      func(t *testing.T, repo *testutil.TestRepo)
	}{
		{"shared hooks folder", true, func(t *testing.T, repo *testutil.TestRepo) {
			repo.Run("config", "core.hooksPath", t.TempDir())
		}},
		{"hooks folder in working tree", true, func(t *testing.T, repo *testutil.TestRepo) {
			require.NoError(t, os.Mkdir(filepath.Join(repo.Path(), ".githooks"), 0o755))
			repo.Run("config", "core.hooksPath", ".githooks")
		}},
		{"non-shell pre-push", false, func(t *testing.T, repo *testutil.TestRepo) {
			repo.WriteNamedHook("pre-push", "#!/usr/bin/env python3\nprint('hi')\n")
		}},
		{"non-shell hook mentioning roborev", false, func(t *testing.T, repo *testutil.TestRepo) {
			repo.WriteNamedHook("post-commit", "#!/usr/bin/env python3\n# roborev\n")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, ctx := repositoriesTestServer(t)
			repo := testutil.NewGitRepo(t)
			tc.setup(t, repo)
			before := checkoutFiles(t, repo.Path())
			_, err := addWebRepository(ctx, server, repo.Path())
			assert.Equal(t, http.StatusConflict, errorStatus(err))
			if tc.suggestCLI {
				assert.Contains(t, err.Error(), "run roborev init in a terminal")
			} else {
				assert.NotContains(t, err.Error(), "roborev init")
			}
			assert.Equal(t, before, checkoutFiles(t, repo.Path()))
			repos, err := server.db.ListRepos()
			require.NoError(t, err)
			assert.Empty(t, repos)
		})
	}
}

func TestWebRepositoriesFailedAddRestoresCheckout(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	oldHook := "#!/bin/sh\n# roborev post-commit hook v1 - auto-reviews every commit\nroborev enqueue --quiet 2>/dev/null\n"
	cases := []struct {
		name     string
		setup    func(t *testing.T, server *Server, repo *testutil.TestRepo)
		contains string
	}{
		{"registration fails after install", func(t *testing.T, server *Server, repo *testutil.TestRepo) {
			_, err := server.db.ExecContext(t.Context(), `CREATE TRIGGER fail_repo_insert BEFORE INSERT ON repos BEGIN SELECT RAISE(FAIL, 'injected'); END`)
			require.NoError(t, err)
		}, "injected"},
		{"upgrade fails after removing the old hook", func(t *testing.T, _ *Server, repo *testutil.TestRepo) {
			repo.WriteNamedHook("post-commit", oldHook)
			require.NoError(t, os.Chmod(repo.GetHookPath("post-commit"), 0o750))
			// The upgrade deletes the old standalone hook, then re-reads it.
			githook.ReadFile = func(string) ([]byte, error) { return nil, errors.New("injected read") }
			t.Cleanup(func() { githook.ReadFile = os.ReadFile })
		}, "injected read"},
		{"middle hook write fails", func(t *testing.T, _ *Server, repo *testutil.TestRepo) {
			repo.WriteNamedHook("post-rewrite", "#!/bin/sh\necho mine\n")
			require.NoError(t, os.Chmod(repo.GetHookPath("post-rewrite"), 0o555))
		}, "post-rewrite"},
		{"relative hooks path rewritten then registration fails", func(t *testing.T, server *Server, repo *testutil.TestRepo) {
			repo.Run("config", "core.hooksPath", ".git/hooks")
			_, err := server.db.ExecContext(t.Context(), `CREATE TRIGGER fail_repo_insert BEFORE INSERT ON repos BEGIN SELECT RAISE(FAIL, 'injected'); END`)
			require.NoError(t, err)
		}, "injected"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, ctx := repositoriesTestServer(t)
			repo := testutil.NewGitRepo(t)
			tc.setup(t, server, repo)
			before := checkoutFiles(t, repo.Path())
			_, err := addWebRepository(ctx, server, repo.Path())
			assert.Equal(t, http.StatusInternalServerError, errorStatus(err))
			assert.Contains(t, err.Error(), tc.contains)
			after := checkoutFiles(t, repo.Path())
			assert.Equal(t, before, after)
			_, err = server.db.ExecContext(t.Context(), `DROP TRIGGER IF EXISTS fail_repo_insert`)
			require.NoError(t, err)
			repos, err := server.db.ListRepos()
			require.NoError(t, err)
			assert.Empty(t, repos)
		})
	}
}

func TestWebRepositoriesFailedAddRemovesCreatedHooksFolder(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.RemoveHooksDir()
	_, err := server.db.ExecContext(t.Context(), `CREATE TRIGGER fail_repo_insert BEFORE INSERT ON repos BEGIN SELECT RAISE(FAIL, 'injected'); END`)
	require.NoError(t, err)
	_, err = addWebRepository(ctx, server, repo.Path())
	require.Error(t, err)
	assert.NoDirExists(t, filepath.Join(repo.Path(), ".git", "hooks"))
}

func TestWebRepositoriesFailedAddKeepsRemovedState(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	_, err := addWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	remove := &WebRepositoryRemoveInput{}
	remove.Body.RootPath = repo.Path()
	_, err = server.humaRemoveWebRepository(ctx, remove)
	require.NoError(t, err)
	// Drop the row so registration has to insert it, then fail the insert.
	_, err = server.db.ExecContext(t.Context(), `DELETE FROM repos WHERE root_path = ?`, repo.Path())
	require.NoError(t, err)
	_, err = server.db.ExecContext(t.Context(), `CREATE TRIGGER fail_repo_insert BEFORE INSERT ON repos BEGIN SELECT RAISE(FAIL, 'injected'); END`)
	require.NoError(t, err)
	_, err = addWebRepository(ctx, server, repo.Path())
	require.Error(t, err)
	state, err := server.db.RepoReviewState(ctx, repo.Path())
	require.NoError(t, err)
	assert.Equal(t, storage.RepoReviewsRemoved, state)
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
	assert.Contains(t, recorder.Body.String(), repo.Path())
}
