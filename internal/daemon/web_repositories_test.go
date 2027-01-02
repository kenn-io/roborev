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
	"sync"
	"testing"
	"uuid"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/browser"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/testutil"
)

func repositoriesTestServer(t *testing.T) (*Server, context.Context) {
	t.Helper()
	server, _, _ := newTestServer(t)
	binary := filepath.Join(t.TempDir(), "roborev")
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755))
	server.hookBinary = func() (string, error) { return binary, nil }
	ctx := context.WithValue(t.Context(), browserPrincipalContextKey{}, browser.BrowserPrincipal{Local: true})
	return server, ctx
}

func addWebRepository(ctx context.Context, server *Server, path string) (*WebRepositoriesOutput, error) {
	input := &WebRepositoryAddInput{}
	input.Body.Path = path
	out, err := server.humaAddWebRepository(ctx, input)
	// Drain the async agentHealth refresh started by humaAddWebRepository so
	// callers can remove hook files and t.TempDir cleanup can remove checkouts
	// without racing open file handles on Windows.
	server.agentHealth.wait()
	return out, err
}

func setWebRepositoryPaused(t *testing.T, ctx context.Context, server *Server, root string, paused bool) *WebRepositoriesOutput {
	t.Helper()
	input := &WebRepositoryPausedInput{}
	input.Body.RootPath = root
	input.Body.Paused = paused
	out, err := server.humaSetWebRepositoryPaused(ctx, input)
	server.agentHealth.wait()
	require.NoError(t, err)
	return out
}

func removeWebRepository(ctx context.Context, server *Server, root string) (*WebRepositoriesOutput, error) {
	input := &WebRepositoryRemoveInput{}
	input.Body.RootPath = root
	out, err := server.humaRemoveWebRepository(ctx, input)
	server.agentHealth.wait()
	return out, err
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
	return enqueueRaw(t, server, daemonapi.EnqueueRequest{RepoPath: repo.Path(), GitRef: sha, Branch: "main", Source: storage.JobSourcePostCommit})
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
	assert.True(row.PostCommitHook)
	otherRow, ok := listedWebRepository(out, other.Path())
	require.True(t, ok)
	assert.False(otherRow.PostCommitHook)
	hook, err := os.ReadFile(filepath.Join(repo.Path(), ".git", "hooks", "post-commit"))
	require.NoError(t, err)
	assert.Contains(string(hook), "post-commit")

	out = setWebRepositoryPaused(t, ctx, server, repo.Path(), true)
	row, _ = listedWebRepository(out, repo.Path())
	assert.True(row.Paused)
	response := postCommitEnqueue(t, server, repo, first)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(response.Body.String(), "reviews are paused for this repository")
	enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{RepoPath: repo.Path(), GitRef: first})

	out = setWebRepositoryPaused(t, ctx, server, repo.Path(), false)
	row, _ = listedWebRepository(out, repo.Path())
	assert.False(row.Paused)
	second := repo.CommitFile("a.txt", "b\n", "second")
	response = postCommitEnqueue(t, server, repo, second)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())

	out, err = removeWebRepository(ctx, server, repo.Path())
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
	assert.Contains(response.Body.String(), "removed")
	response = postCommitEnqueue(t, server, other, otherSHA)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{RepoPath: repo.Path(), GitRef: third})
	jobs, err := listing.ListJobs(server.db, "", filepath.ToSlash(repo.Path()), 0, 0)
	require.NoError(t, err)
	assert.Len(jobs, 3)

	out, err = addWebRepository(ctx, server, repo.Path())
	require.NoError(t, err)
	row, ok = listedWebRepository(out, repo.Path())
	require.True(t, ok)
	assert.False(row.Paused)
}

func TestWebRepositoriesHead(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	sha := repo.CommitFile("a.txt", "a\n", "latest change")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	missing := filepath.Join(t.TempDir(), "missing")
	_, err = server.db.GetOrCreateRepo(missing)
	require.NoError(t, err)
	out, err := server.humaGetWebRepositories(ctx, nil)
	require.NoError(t, err)
	row, found := listedWebRepository(out, repo.Path())
	require.True(t, found)
	assert.Equal(t, sha, row.HeadSHA)
	assert.Equal(t, "latest change", row.HeadSubject)
	row, found = listedWebRepository(out, missing)
	require.True(t, found)
	assert.Empty(t, row.HeadSHA)
	assert.Empty(t, row.ReviewOrigin)
	assert.False(t, row.NoCommits, "a Git failure is not an empty repository")

	empty := testutil.NewGitRepo(t)
	_, err = server.db.GetOrCreateRepo(empty.Path())
	require.NoError(t, err)
	out, err = server.humaGetWebRepositories(ctx, nil)
	require.NoError(t, err)
	row, found = listedWebRepository(out, empty.Path())
	require.True(t, found)
	assert.True(t, row.NoCommits)
	assert.Equal(t, filepath.ToSlash(empty.Path()), row.ReviewOrigin)
}

func TestWebRepositoriesReviewOrigin(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	main := testutil.NewGitRepo(t)
	main.CommitFile("file", "content", "first")
	main.AddRemote("origin", "https://user:secret@example.com/team/app.git?token=secret")
	linked := filepath.Join(t.TempDir(), "linked")
	main.Run("worktree", "add", "-b", "feature", linked)
	clone := testutil.NewGitRepo(t)
	clone.AddRemote("origin", "git@example.com:team/app.git")
	for _, path := range []string{main.Path(), linked, clone.Path()} {
		identity, source := config.ResolveRepoIdentitySource(path, nil)
		_, err := server.db.GetOrCreateRepo(path, identity, source)
		require.NoError(t, err)
	}

	out, err := server.webRepositories(ctx)
	require.NoError(t, err)
	for _, path := range []string{main.Path(), clone.Path()} {
		row, found := listedWebRepository(out, path)
		require.True(t, found)
		assert.Equal(t, "example.com/team/app", row.ReviewOrigin)
	}
	row, found := listedWebRepository(out, linked)
	require.True(t, found)
	assert.Empty(t, row.ReviewOrigin)
}

func TestWebRepositoryStateFollowsOrigin(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	newCheckout := func(origin string) *testutil.TestRepo {
		t.Helper()
		// Match the resolved root Git registers when the temp directory is a symlink.
		repo := testutil.NewGitRepo(t)
		repo.CommitFile("file", "content", "first")
		repo.AddRemote("origin", origin)
		return repo
	}
	first := newCheckout("https://example.com/team/app.git")
	clone := newCheckout("git@example.com:team/app.git")
	fork := newCheckout("https://example.com/other/app.git")
	for _, path := range []string{first.Path(), clone.Path(), fork.Path()} {
		_, err := addWebRepository(ctx, server, path)
		require.NoError(t, err)
	}
	out := setWebRepositoryPaused(t, ctx, server, first.Path(), true)
	for _, path := range []string{first.Path(), clone.Path(), fork.Path()} {
		row, found := listedWebRepository(out, path)
		require.True(t, found)
		assert.Equal(t, path != fork.Path(), row.Paused)
	}
	response := postCommitEnqueue(t, server, clone, clone.HeadSHA())
	require.Contains(t, response.Body.String(), "paused")
	late := newCheckout("https://example.com/team/app")
	response = postCommitEnqueue(t, server, late, late.HeadSHA())
	require.Contains(t, response.Body.String(), "paused")
	out, err := removeWebRepository(ctx, server, clone.Path())
	require.NoError(t, err)
	require.Len(t, out.Body.Repositories, 1)
	assert.Equal(t, filepath.ToSlash(fork.Path()), out.Body.Repositories[0].RootPath)
	out, err = addWebRepository(ctx, server, late.Path())
	require.NoError(t, err)
	require.Len(t, out.Body.Repositories, 4)
	for _, row := range out.Body.Repositories {
		assert.False(t, row.Paused)
	}
}

func TestWebRepositoriesLocalBareOrigin(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewTestRepoWithCommit(t)
	bare := filepath.Join(t.TempDir(), "app.git")
	repo.Run("clone", "--bare", repo.Path(), bare)
	repo.Run("-C", bare, "remote", "remove", "origin")
	for _, branch := range []string{"feature-a", "feature-b"} {
		path := filepath.Join(t.TempDir(), branch)
		repo.Run("-C", bare, "worktree", "add", "-b", branch, path)
		_, err := server.db.GetOrCreateRepo(path)
		require.NoError(t, err)
	}
	out, err := server.webRepositories(ctx)
	require.NoError(t, err)
	require.Len(t, out.Body.Repositories, 2)
	for _, row := range out.Body.Repositories {
		assert.True(t, workerpool.SamePath(bare, row.ReviewOrigin), row.ReviewOrigin)
	}
}

func TestWebRepositoryResumeManualReviewAndRemoveHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test hook uses a shell script")
	}
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	first := repo.CommitFile("a.txt", "first\n", "first")
	enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{RepoPath: repo.Path(), GitRef: first})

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

	hooks := checkoutFiles(t, repo.Path())
	_, err = removeWebRepository(ctx, server, repo.Path())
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
	server.agentHealth.wait()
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
			testutil.ReceiveWithTimeout(t, ready, jobtest.WorkerStartTimeout)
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
			testutil.ReceiveWithTimeout(t, moveStarted, jobtest.WorkerStartTimeout)
			close(release)
			released = true
			require.NoError(t, testutil.ReceiveWithTimeout(t, stateDone, jobtest.WorkerStartTimeout))
			err = testutil.ReceiveWithTimeout(t, moveDone, jobtest.WorkerStartTimeout)
			server.agentHealth.wait()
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
			jobs, err := listing.ListJobs(server.db, "", "", 0, 0)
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
	server.agentHealth.wait()
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var out daemonapi.RegisterRepoResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &out))
	assert.Equal(t, storage.RepoReviewsPaused, out.PreviousReviewState)
	state, err := server.db.RepoReviewState(ctx, repo.Path())
	require.NoError(t, err)
	assert.Empty(t, state)
}

func TestRegisterSecondCloneReportsPriorPausedState(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	bare := t.TempDir()
	clone1 := testutil.NewGitRepo(t)
	clone1.RunGit("init", "--bare", bare)
	clone1.AddRemote("origin", bare)
	clone1.CommitFile("a.txt", "a\n", "init")
	clone1.RunGit("push", "-u", "origin", "HEAD")

	clone2Path := filepath.Join(t.TempDir(), "clone2")
	clone1.RunGit("clone", bare, clone2Path)

	id1, src1 := config.ResolveRepoIdentitySource(clone1.Path(), nil)
	_, err := server.db.GetOrCreateRepo(clone1.Path(), id1, src1)
	require.NoError(t, err)
	setWebRepositoryPaused(t, ctx, server, clone1.Path(), true)

	body, err := json.Marshal(map[string]string{"repo_path": clone2Path})
	require.NoError(t, err)
	response := serveHuma(t, server, http.MethodPost, "/api/repos/register", body)
	server.agentHealth.wait()
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var out daemonapi.RegisterRepoResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &out))
	assert.Equal(t, storage.RepoReviewsPaused, out.PreviousReviewState)
	state, err := server.db.RepoReviewState(ctx, clone1.Path())
	require.NoError(t, err)
	assert.Empty(t, state)
}

func TestRegisterRepoReportsReviewAgentProblem(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell script agent stubs")
	}
	register := func(t *testing.T, server *Server, path string) daemonapi.RegisterRepoResponse {
		t.Helper()
		body, err := json.Marshal(map[string]string{"repo_path": path})
		require.NoError(t, err)
		response := serveHuma(t, server, http.MethodPost, "/api/repos/register", body)
		// The next registration can change the config this check reads.
		server.agentHealth.wait()
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var out daemonapi.RegisterRepoResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &out))
		return out
	}
	const panel = `
[review]
hook_review_panel = "team"
[review.subagents.security]
%s
[review.panels.team]
members = ["security"]
`
	t.Run("registration reports a signed-out Codex", func(t *testing.T) {
		server, _ := repositoriesTestServer(t)
		server.agentHealth.wait()
		// Only registration may probe Codex.
		server.agentHealth.repos = nil
		server.agentHealth.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
			return storage.ComponentHealth{Name: "agents", Healthy: true}, agentAvailability{manual: true, automatic: true}
		}
		t.Cleanup(func() { agent.SetProbedSignOut("codex", "", false) })
		command := filepath.Join(t.TempDir(), "codex")
		script := `#!/bin/sh
if [ "$1" = exec ]; then echo --ignore-user-config; exit 0; fi
while IFS= read -r line; do
 case "$line" in
 *'"id":2'*) echo '{"id":2,"result":{"requiresOpenaiAuth":true,"account":null}}' ;;
 *'"id":3'*) echo '{"id":3,"result":{"config":{"openai_base_url":null},"origins":{}}}' ;;
 esac
done
`
		require.NoError(t, os.WriteFile(command, []byte(script), 0o755))
		t.Setenv("CODEX_API_KEY", "")
		server.configWatcher.Config().CodexCmd = command
		repo := testutil.NewGitRepo(t)
		out := register(t, server, repo.Path())
		assert.Equal(t, "codex", out.ReviewAgent)
		assert.Contains(t, out.ReviewAgentProblem, "codex isn't signed in")
	})

	t.Run("single agent", func(t *testing.T) {
		server, _ := repositoriesTestServer(t)
		server.configWatcher.Config().CodexCmd = filepath.Join(t.TempDir(), "missing-codex")
		repo := testutil.NewGitRepo(t)
		out := register(t, server, repo.Path())
		assert.Equal(t, "codex", out.ReviewAgent)
		assert.Contains(t, out.ReviewAgentProblem, "codex")

		server.configWatcher.Config().CodexCmd = ""
		out = register(t, server, repo.Path())
		assert.Empty(t, out.ReviewAgent)
		assert.Empty(t, out.ReviewAgentProblem)
	})

	for _, member := range []struct{ name, spec string }{
		{"member sets agent", `agent = "codex"`},
		{"member without agent", `reasoning = "standard"`},
	} {
		t.Run("panel "+member.name, func(t *testing.T) {
			server, _ := repositoriesTestServer(t)
			repo := testutil.NewGitRepo(t)
			repo.WriteFile(".roborev.toml", fmt.Sprintf(panel, member.spec))

			jobtest.PathWithOnlyGit(t)
			out := register(t, server, repo.Path())
			assert.Empty(t, out.ReviewAgent)
			assert.Contains(t, out.ReviewAgentProblem, "panel team")
			assert.Contains(t, out.ReviewAgentProblem, `"security"`)
			assert.Contains(t, out.ReviewAgentProblem, `"codex"`)
		})
	}

	t.Run("linked worktree config", func(t *testing.T) {
		server, _ := repositoriesTestServer(t)
		repo := testutil.NewGitRepo(t)
		repo.CommitFile("a.txt", "a\n", "first")
		linked := filepath.Join(t.TempDir(), "linked")
		repo.Run("worktree", "add", "-b", "feature", linked)
		require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"), []byte(`
agent = "acp.broken"
[acp.broken]
command = "roborev-missing-agent"
`), 0o644))

		assert.Equal(t, "acp.broken", register(t, server, linked).ReviewAgent)
		assert.Empty(t, register(t, server, repo.Path()).ReviewAgentProblem)
	})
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
				assert.Equal(t, http.StatusUnprocessableEntity, errorStatus(err))
				require.ErrorContains(t, err, "Run roborev init in this checkout instead.")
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

func TestWebRepositoriesExactRoot(t *testing.T) {
	t.Run("installs hooks at checkout root", func(t *testing.T) {
		server, ctx := repositoriesTestServer(t)
		repo := testutil.NewGitRepo(t)
		repo.CommitFile("a.txt", "a\n", "init")
		_, err := server.db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)

		input := &WebRepositoryAddInput{}
		input.Body.Path = repo.Path()
		input.Body.ExactRoot = true
		out, err := server.humaAddWebRepository(ctx, input)
		server.agentHealth.wait()
		require.NoError(t, err)
		row, ok := listedWebRepository(out, repo.Path())
		require.True(t, ok)
		assert.True(t, row.PostCommitHook)
	})

	t.Run("missing checkout returns not found", func(t *testing.T) {
		server, ctx := repositoriesTestServer(t)
		input := &WebRepositoryAddInput{}
		input.Body.Path = t.TempDir()
		input.Body.ExactRoot = true
		_, err := server.humaAddWebRepository(ctx, input)
		assert.Equal(t, http.StatusNotFound, errorStatus(err))
	})

	for _, parentState := range []string{"unregistered", storage.RepoReviewsPaused, storage.RepoReviewsRemoved} {
		t.Run("rejects enclosing parent "+parentState, func(t *testing.T) {
			server, ctx := repositoriesTestServer(t)
			parent := testutil.NewGitRepo(t)
			parent.CommitFile("a.txt", "a\n", "parent")
			if parentState != "unregistered" {
				_, err := server.db.GetOrCreateRepo(parent.Path())
				require.NoError(t, err)
				require.NoError(t, server.db.SetRepoReviewState(ctx, parent.Path(), parentState))
			}

			child := testutil.NewGitRepo(t)
			child.CommitFile("b.txt", "b\n", "child")
			nested := filepath.Join(parent.Path(), "nested")
			require.NoError(t, os.Rename(child.Path(), nested))
			_, err := server.db.GetOrCreateRepo(nested)
			require.NoError(t, err)
			require.NoError(t, os.Rename(filepath.Join(nested, ".git"), filepath.Join(t.TempDir(), "child-git")))

			beforeHooks := checkoutFiles(t, parent.Path())
			input := &WebRepositoryAddInput{}
			input.Body.Path = nested
			input.Body.ExactRoot = true
			_, err = server.humaAddWebRepository(ctx, input)
			assert.Equal(t, http.StatusNotFound, errorStatus(err))
			assert.Equal(t, beforeHooks, checkoutFiles(t, parent.Path()))

			if parentState == "unregistered" {
				_, err = server.db.GetRepoByPath(parent.Path())
				assert.Error(t, err, "parent repo must not be registered")
			} else {
				state, stateErr := server.db.RepoReviewState(ctx, parent.Path())
				require.NoError(t, stateErr)
				assert.Equal(t, parentState, state, "parent review state must not be cleared")
			}
		})
	}
}

func TestWebRepositoriesRejectInvalidPaths(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	for _, path := range []string{"", "relative/path", t.TempDir(), filepath.Join(t.TempDir(), "missing")} {
		_, err := addWebRepository(ctx, server, path)
		assert.Equal(t, http.StatusBadRequest, errorStatus(err), path)
		if filepath.IsAbs(path) {
			require.ErrorContains(t, err, "is not inside a Git checkout")
		}
	}
	repos, err := server.db.ListRepos()
	require.NoError(t, err)
	assert.Empty(t, repos)
}

func TestWebRepositoriesAddPathPastedInQuotes(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a\n", "init")
	out, err := addWebRepository(ctx, server, `  "`+repo.Path()+`"  `)
	if runtime.GOOS != "windows" {
		// Quotes are legal in file names here, so the path stays as typed.
		assert.Equal(t, http.StatusBadRequest, errorStatus(err))
		return
	}
	require.NoError(t, err)
	_, ok := listedWebRepository(out, repo.Path())
	assert.True(t, ok)
}

func TestWebRepositoriesExplainGitUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub")
	}
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	t.Cleanup(testutil.MockExecutableIsolated(t, "git", 1))
	for _, exact := range []bool{false, true} {
		input := &WebRepositoryAddInput{}
		input.Body.Path, input.Body.ExactRoot = repo.Path(), exact
		_, err := server.humaAddWebRepository(ctx, input)
		require.Equal(t, http.StatusBadRequest, errorStatus(err))
		require.ErrorContains(t, err, "can't run Git")
		require.ErrorContains(t, err, "then restart the daemon with roborev daemon restart and try again")
		assert.NotContains(t, err.Error(), "not inside a Git checkout")
	}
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
			if tc.outside {
				// The web page offers no Retry for a 422.
				assert.Equal(t, http.StatusUnprocessableEntity, errorStatus(err))
				require.ErrorContains(t, err, "outside .git")
				require.ErrorContains(t, err, "Run roborev init in this checkout instead.")
			} else {
				assert.Equal(t, http.StatusConflict, errorStatus(err))
				assert.NotContains(t, err.Error(), "roborev init")
			}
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
	server.agentHealth.wait()
	require.NoError(t, err)
	assert.Equal(t, before, checkoutFiles(t, repo.Path()))
}

func TestWebRepositoriesRequireLocalBrowser(t *testing.T) {
	server, _ := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	before := checkoutFiles(t, repo.Path())
	handler, sessions := newBrowserHandlerFixtureWithCore(t, daemontest.BrowserAuthToken, server.httpServer.Handler)
	credentials, err := sessions.Login(daemontest.BrowserAuthToken)
	require.NoError(t, err)
	for _, request := range []struct {
		path string
		body any
	}{
		{"/api/ui/repositories", map[string]string{"path": repo.Path()}},
		{"/api/ui/repositories/paused", map[string]any{"root_path": repo.Path(), "paused": true}},
		{"/api/ui/repositories/remove", map[string]string{"root_path": repo.Path()}},
		{"/api/ui/repositories/review", map[string]string{"root_path": repo.Path()}},
	} {
		req := browserRequest(t.Context(), http.MethodPost, request.path, request.body)
		req.AddCookie(sessions.Cookie(credentials.Ambient))
		req.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
		req.Header.Set(daemonapi.WebCSRFHeader, credentials.CSRF)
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
	req.Header.Set(daemonapi.WebSessionHeader, credentials.Tab)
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

func TestWebRepositoryReview(t *testing.T) {
	for _, outcome := range []string{"queued", "enqueue error", "unregistered", "removed", "missing nested checkout", "storage failure"} {
		t.Run(outcome, func(t *testing.T) {
			server, ctx := repositoriesTestServer(t)
			repo := testutil.NewGitRepo(t)
			message := "change"
			if outcome == "queued" {
				message = "skipme: change"
				repo.WriteFile(".roborev.toml", "excluded_commit_patterns = [\"skipme\"]\n")
			}
			if outcome == "enqueue error" {
				server.agentHealth.wait()
				server.configWatcher.Config().CodexCmd = filepath.Join(t.TempDir(), "missing-codex")
				repo.WriteFile(".roborev.toml", "review_agent = \"codex\"\n")
			}
			sha := repo.CommitFile("a.txt", "a", message)
			path := repo.Path()
			if outcome == "missing nested checkout" {
				child := testutil.NewGitRepo(t)
				child.CommitFile("child.txt", "child", "child")
				path = filepath.Join(repo.Path(), "nested")
				require.NoError(t, os.Rename(child.Path(), path))
				_, err := server.db.GetOrCreateRepo(repo.Path())
				require.NoError(t, err)
			}
			if outcome != "unregistered" {
				_, err := server.db.GetOrCreateRepo(path)
				require.NoError(t, err)
			}
			if outcome == "removed" {
				_, err := removeWebRepository(ctx, server, path)
				require.NoError(t, err)
			}
			if outcome == "missing nested checkout" {
				require.NoError(t, os.Rename(filepath.Join(path, ".git"), filepath.Join(t.TempDir(), "child-git")))
			}
			if outcome == "storage failure" {
				_, err := server.db.ExecContext(t.Context(), `CREATE TRIGGER fail_review BEFORE INSERT ON review_jobs BEGIN SELECT RAISE(FAIL, 'database is locked'); END`)
				require.NoError(t, err)
			}
			out, err := reviewWebRepository(ctx, server, path)
			switch outcome {
			case "storage failure":
				assert.Equal(t, http.StatusInternalServerError, errorStatus(err))
				require.ErrorContains(t, err, "database is locked")
			case "enqueue error":
				// The page offers Retry, which works once the agent is installed.
				assert.Equal(t, http.StatusServiceUnavailable, errorStatus(err))
				require.ErrorContains(t, err, "no review agent available")
			case "unregistered", "removed", "missing nested checkout":
				assert.Equal(t, http.StatusNotFound, errorStatus(err))
			default:
				require.NoError(t, err)
				assert.True(t, out.Body.Queued)
				assert.Empty(t, out.Body.Reason)
			}
			jobs, err := listing.ListJobs(server.db, "", "", 0, 0)
			require.NoError(t, err)
			if outcome == "queued" {
				require.Len(t, jobs, 1)
				assert.Equal(t, sha, jobs[0].GitRef)
			} else {
				assert.Empty(t, jobs)
			}
		})
	}
}

func reviewWebRepositoryRequest(ctx context.Context, server *Server, path string, id uuid.UUID) (*WebReviewOutput, error) {
	input := &WebRepositoryReviewInput{}
	input.Body.RootPath, input.Body.RequestID = path, &id
	return server.humaReviewWebRepository(ctx, input)
}

func countJobs(t *testing.T, server *Server) int {
	t.Helper()
	jobs, err := listing.ListJobs(server.db, "", "", 0, 0)
	require.NoError(t, err)
	return len(jobs)
}

// A browser that loses the response retries with the same request ID.
func TestWebRepositoryReviewRetryQueuesOnce(t *testing.T) {
	for name, config := range map[string]string{
		"single": "",
		"panel":  "[review]\ndefault_panel = \"guard\"\n[review.subagents.ok]\nagent = \"test\"\n[review.panels.guard]\nmembers = [\"ok\"]\nsynthesis_agent = \"test\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			server, ctx := repositoriesTestServer(t)
			repo := testutil.NewGitRepo(t)
			if config != "" {
				repo.WriteFile(".roborev.toml", config)
			}
			repo.CommitFile("a.txt", "a", "change")
			_, err := server.db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)

			id := uuid.New()
			out, err := reviewWebRepositoryRequest(ctx, server, repo.Path(), id)
			require.NoError(t, err)
			require.True(t, out.Body.Queued, out.Body.Reason)
			queued := countJobs(t, server)
			if config != "" {
				require.Greater(t, queued, 1, "panel jobs")
			}
			out, err = reviewWebRepositoryRequest(ctx, server, repo.Path(), id)
			require.NoError(t, err)
			assert.True(out.Body.Queued)
			assert.Equal(queued, countJobs(t, server), "retry")
		})
	}
}

func TestWebRepositoryReviewRejectsInvalidRetry(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a", "change")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	other := testutil.NewGitRepo(t)
	other.CommitFile("b.txt", "b", "change")
	_, err = server.db.GetOrCreateRepo(other.Path())
	require.NoError(t, err)
	id := uuid.New()
	out, err := reviewWebRepositoryRequest(ctx, server, repo.Path(), id)
	require.NoError(t, err)
	require.True(t, out.Body.Queued, out.Body.Reason)
	queued := countJobs(t, server)
	_, err = reviewWebRepositoryRequest(ctx, server, other.Path(), id)
	assert.Equal(t, http.StatusConflict, errorStatus(err))
	_, err = reviewWebRepositoryRequest(ctx, server, repo.Path(), uuid.Nil())
	assert.Equal(t, http.StatusBadRequest, errorStatus(err))
	assert.Equal(t, queued, countJobs(t, server), "refused requests")
}

// Two overlapping requests that share an ID queue one review between them.
func TestWebRepositoryReviewSameRequestIDAtOnce(t *testing.T) {
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a", "change")
	_, err := server.db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	paths := []string{repo.Path(), repo.Path()}
	var arrived sync.WaitGroup
	arrived.Add(len(paths))
	server.testBeforeWebReviewEnqueue = func() {
		arrived.Done()
		arrived.Wait()
	}
	id := uuid.New()
	errs := make(chan error, len(paths))
	for _, path := range paths {
		go func() {
			_, err := reviewWebRepositoryRequest(ctx, server, path, id)
			errs <- err
		}()
	}
	statuses := []int{}
	for range paths {
		err := testutil.ReceiveWithTimeout(t, errs, jobtest.WorkerStartTimeout)
		statuses = append(statuses, errorStatus(err))
	}
	assert.Equal(t, []int{0, 0}, statuses)
	assert.Equal(t, 1, countJobs(t, server))
}

// A hooks folder roborev can't write reports a daemon-side failure, so the
// page offers Retry once the user fixes the folder.
func TestWebRepositoriesReadOnlyHooksFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce Unix directory permissions")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	server, ctx := repositoriesTestServer(t)
	repo := testutil.NewGitRepo(t)
	hooks := filepath.Join(repo.Path(), ".git", "hooks")
	require.NoError(t, os.Chmod(hooks, 0o555))
	t.Cleanup(func() { _ = os.Chmod(hooks, 0o755) })
	_, err := addWebRepository(ctx, server, repo.Path())
	require.Equal(t, http.StatusInternalServerError, errorStatus(err))
	require.ErrorContains(t, err, "Fix the problem")
	require.ErrorContains(t, err, "press Add repository again")

	input := &WebRepositoryAddInput{}
	input.Body.Path = repo.Path()
	input.Body.ExactRoot = true
	_, err = server.humaAddWebRepository(ctx, input)
	server.agentHealth.wait()
	require.Equal(t, http.StatusInternalServerError, errorStatus(err))
	assert.ErrorContains(t, err, "press Install hook again")
}

func TestWebRepositoriesPostCommitHook(t *testing.T) {
	server, ctx := repositoriesTestServer(t)

	active := testutil.NewGitRepo(t)
	active.CommitFile("a.txt", "a\n", "init")
	shim, err := os.Executable()
	require.NoError(t, err)
	active.WriteNamedHook("post-commit", githook.GeneratePostCommitWithBinary(shim))
	_, err = addWebRepository(ctx, server, active.Path())
	require.NoError(t, err)
	body, err := os.ReadFile(filepath.Join(active.Path(), ".git", "hooks", "post-commit"))
	require.NoError(t, err)
	assert.Equal(t, githook.GeneratePostCommitWithBinary(shim), string(body))

	removed := testutil.NewGitRepo(t)
	removed.CommitFile("a.txt", "a\n", "init")
	_, err = addWebRepository(ctx, server, removed.Path())
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(removed.Path(), ".git", "hooks", "post-commit")))

	nonShell := testutil.NewGitRepo(t)
	nonShell.CommitFile("a.txt", "a\n", "init")
	nonShell.WriteNamedHook("post-commit", "#!/usr/bin/env python3\nprint('hi')\n")
	_, err = server.db.GetOrCreateRepo(nonShell.Path())
	require.NoError(t, err)

	staleNested := filepath.Join(active.Path(), "stale-nested")
	require.NoError(t, os.Mkdir(staleNested, 0o755))
	_, err = server.db.GetOrCreateRepo(staleNested)
	require.NoError(t, err)

	external := testutil.NewGitRepo(t)
	external.CommitFile("a.txt", "a\n", "init")
	hooksDir := t.TempDir()
	external.Run("config", "core.hooksPath", hooksDir)
	binary, err := server.hookBinary()
	require.NoError(t, err)
	require.NoError(t, githook.InstallAllWithOptions(hooksDir, githook.InstallOptions{BinaryPath: binary}))
	_, err = server.db.GetOrCreateRepo(external.Path())
	require.NoError(t, err)

	out, err := server.humaGetWebRepositories(ctx, nil)
	require.NoError(t, err)
	cases := []struct {
		name string
		root string
		want bool
	}{
		{"active hook", active.Path(), true},
		{"removed hook", removed.Path(), false},
		{"non-shell hook without roborev", nonShell.Path(), false},
		{"stale nested dir does not inherit parent hook", staleNested, false},
		{"external hooksPath with roborev hook", external.Path(), true},
	}
	for _, tc := range cases {
		row, found := listedWebRepository(out, tc.root)
		require.True(t, found, tc.name)
		assert.Equal(t, tc.want, row.PostCommitHook, tc.name)
	}
}

func TestWebReviewAgentStatusRepositoryConfig(t *testing.T) {
	installHook := func(t *testing.T, server *Server, repo *testutil.TestRepo) {
		t.Helper()
		binary, err := server.hookBinary()
		require.NoError(t, err)
		require.NoError(t, githook.InstallAllWithOptions(filepath.Join(repo.Path(), ".git", "hooks"), githook.InstallOptions{BinaryPath: binary}))
	}
	cases := []struct {
		name      string
		manual    bool
		automatic bool
		setup     func(*testing.T, *Server)
	}{
		{"UsesRepositoryAgent", true, true, func(t *testing.T, server *Server) {
			server.configWatcher.Config().DefaultAgent = "unavailable-agent"
			repo := testutil.NewGitRepo(t)
			repo.WriteFile(".roborev.toml", "review_agent = \"test\"\n")
			repo.CommitFile("a.txt", "a", "change")
			_, err := server.db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
		}},
		{"RejectsStaleNestedCheckout", false, false, func(t *testing.T, server *Server) {
			server.configWatcher.Config().DefaultAgent = "unavailable-agent"
			repo := testutil.NewGitRepo(t)
			repo.CommitFile("a.txt", "a", "change")
			stale := filepath.Join(repo.Path(), "removed-checkout")
			require.NoError(t, os.Mkdir(stale, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(stale, ".roborev.toml"), []byte("review_agent = \"test\"\n"), 0o600))
			_, err := server.db.GetOrCreateRepo(stale)
			require.NoError(t, err)
		}},
		{"UsesRepositoryACPPanel", true, false, func(t *testing.T, server *Server) {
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
		}},
		{"UsesProjectReasoning", true, true, func(t *testing.T, server *Server) {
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
			repo.CommitFile("a.txt", "a", "change")
			_, err := server.db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
		}},
		{"UsesStoredRepositoryIdentity", true, true, func(t *testing.T, server *Server) {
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
			repo.CommitFile("a.txt", "a", "change")
			_, err := server.db.GetOrCreateRepo(repo.Path(), savedRemote, "remote")
			require.NoError(t, err)
			repo.Run("remote", "set-url", "origin", currentRemote)
		}},
		{"RejectsUnavailableRepositoryOverride", false, false, func(t *testing.T, server *Server) {
			cfg := server.configWatcher.Config()
			cfg.DefaultAgent = "test"
			cfg.CodexCmd = filepath.Join(t.TempDir(), "missing-codex")
			repo := testutil.NewGitRepo(t)
			repo.WriteFile(".roborev.toml", "review_agent = \"codex\"\n")
			repo.CommitFile("a.txt", "a", "change")
			_, err := server.db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
		}},
		{"UsesDetachedHeadExperiment", true, true, func(t *testing.T, server *Server) {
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
			repo.CommitFile("a.txt", "a", "change")
			repo.Run("checkout", "--detach")
			_, err := server.db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
		}},
		{"BrokenHookPanelAloneMarksAutomaticUnavailable", true, false, func(t *testing.T, server *Server) {
			cfg := server.configWatcher.Config()
			cfg.DefaultAgent = "test"
			cfg.CodexCmd = filepath.Join(t.TempDir(), "missing-codex")
			repo := testutil.NewGitRepo(t)
			repo.WriteFile(".roborev.toml", `
[review]
hook_review_panel = "broken"
[review.subagents.one]
agent = "codex"
[review.panels.broken]
members = ["one"]
`)
			repo.CommitFile("a.txt", "a", "change")
			installHook(t, server, repo)
			_, err := server.db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
		}},
		{"WorkingHookPanelWithBrokenManualAgent", false, true, func(t *testing.T, server *Server) {
			cfg := server.configWatcher.Config()
			cfg.DefaultAgent = "codex"
			cfg.CodexCmd = filepath.Join(t.TempDir(), "missing-codex")
			repo := testutil.NewGitRepo(t)
			repo.WriteFile(".roborev.toml", `
[review]
hook_review_panel = "ok"
[review.subagents.one]
agent = "test"
[review.panels.ok]
members = ["one"]
`)
			repo.CommitFile("a.txt", "a", "change")
			installHook(t, server, repo)
			_, err := server.db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
		}},
		{"PausedRepoWorkingAgentDoesNotMaskBrokenEligibleRepo", true, false, func(t *testing.T, server *Server) {
			cfg := server.configWatcher.Config()
			cfg.DefaultAgent = "test"
			cfg.CodexCmd = filepath.Join(t.TempDir(), "missing-codex")

			paused := testutil.NewGitRepo(t)
			paused.WriteFile(".roborev.toml", "review_agent = \"test\"\n")
			paused.CommitFile("a.txt", "a", "change")
			installHook(t, server, paused)
			_, err := server.db.GetOrCreateRepo(paused.Path())
			require.NoError(t, err)
			require.NoError(t, server.db.SetRepoReviewState(t.Context(), paused.Path(), storage.RepoReviewsPaused))

			eligible := testutil.NewGitRepo(t)
			eligible.WriteFile(".roborev.toml", "review_agent = \"codex\"\n")
			eligible.CommitFile("a.txt", "a", "change")
			installHook(t, server, eligible)
			_, err = server.db.GetOrCreateRepo(eligible.Path())
			require.NoError(t, err)
		}},
		{"NoHookRepoWorkingAgentDoesNotMaskBrokenEligibleRepo", true, false, func(t *testing.T, server *Server) {
			cfg := server.configWatcher.Config()
			cfg.DefaultAgent = "test"
			cfg.CodexCmd = filepath.Join(t.TempDir(), "missing-codex")

			noHook := testutil.NewGitRepo(t)
			noHook.WriteFile(".roborev.toml", "review_agent = \"test\"\n")
			noHook.CommitFile("a.txt", "a", "change")
			_, err := server.db.GetOrCreateRepo(noHook.Path())
			require.NoError(t, err)

			eligible := testutil.NewGitRepo(t)
			eligible.WriteFile(".roborev.toml", "review_agent = \"codex\"\n")
			eligible.CommitFile("a.txt", "a", "change")
			installHook(t, server, eligible)
			_, err = server.db.GetOrCreateRepo(eligible.Path())
			require.NoError(t, err)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := repositoriesTestServer(t)
			server.agentHealth.wait()
			tc.setup(t, server)
			_, err := server.humaGetStatus(t.Context(), &daemonapi.GetStatusInput{})
			require.NoError(t, err)
			server.agentHealth.wait()
			status, err := server.humaGetStatus(t.Context(), &daemonapi.GetStatusInput{})
			server.agentHealth.wait()
			require.NoError(t, err)
			assert.Equal(t, tc.manual, status.Body.ReviewAgentsAvailable)
			assert.Equal(t, tc.automatic, status.Body.AutomaticReviewAgentsAvailable)
		})
	}
}

// Include the work that finishes after the HTTP response. A client can
// otherwise see a fast response while the daemon keeps running Git.
func BenchmarkIdleStatus(b *testing.B) {
	db := testutil.OpenTestDB(b)
	for range 12 {
		dir := b.TempDir()
		require.NoError(b, exec.CommandContext(b.Context(), "git", "init", "-q", dir).Run())
		require.NoError(b, os.WriteFile(filepath.Join(dir, ".git", "hooks", "post-commit"), []byte("#!/bin/sh\nroborev review\n"), 0o755))
		_, err := db.GetOrCreateRepo(dir)
		require.NoError(b, err)
	}
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "test"
	server := newServerWithLogs(db, cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	b.Cleanup(func() { _ = server.Close() })
	server.agentHealth.start(cfg)
	server.agentHealth.wait()
	for b.Loop() {
		status, err := server.humaGetStatus(b.Context(), &daemonapi.GetStatusInput{})
		require.NoError(b, err)
		require.True(b, status.Body.ReviewAgentsAvailable && status.Body.AutomaticReviewAgentsAvailable)
		server.agentHealth.wait()
	}
}
