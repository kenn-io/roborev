package fix

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/storage"
)

// newRefineRepo returns a repository on main with a feature branch, and the feature commit.
func newRefineRepo(t *testing.T) (*clitest.GitRepo, string) {
	t.Helper()
	clitest.IsolateDaemonSelection(t)
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("source.go", "package source\n", "Base")
	repo.Run("branch", "-M", "main")
	repo.Run("checkout", "-b", "feature")
	head := repo.CommitFile("next.go", "package source\n", "Next")
	repo.Run("checkout", "main")
	t.Chdir(repo.Dir)
	return repo, head
}

// refineDaemon serves one failed review per branch, oldest first, with its job ID counted from 1.
// It calls onRequest with the path of each request for jobs and comments.
func refineDaemon(t *testing.T, finding string, onRequest func(path string), branches ...[2]string) *httptest.Server {
	t.Helper()
	daemon := clitest.NewMockDaemonBuilder(t).WithHandler("/api/comments", func(w http.ResponseWriter, r *http.Request) {
		onRequest(r.URL.Path)
		_, _ = io.WriteString(w, `{"responses":[]}`)
	})
	var jobs []storage.ReviewJob
	for i, b := range branches {
		finished := time.Date(2020, 1, 1, 0, i, 0, 0, time.UTC)
		jobs = append(jobs, storage.ReviewJob{
			ID: int64(i + 1), Branch: b[0], GitRef: b[1], Status: storage.JobStatusDone,
			JobType: storage.JobTypeReview, Verdict: new("F"), FinishedAt: &finished,
		})
		daemon.WithReview(int64(i+1), finding)
	}
	return daemon.WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		onRequest(r.URL.Path)
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"jobs": jobs}))
	}).Build()
}

// runRefineCLI runs the command for one iteration with an agent that calls onRun with its worktree and prompt.
func runRefineCLI(t *testing.T, onRun func(dir, prompt string) error, args ...string) (string, error) {
	t.Helper()
	unsafe := agent.AllowUnsafeAgents()
	agent.Register(&agent.FakeAgent{NameStr: "refine-cli-test", ReviewFn: func(_ context.Context, dir, _, prompt string, _ io.Writer) (string, error) {
		return "", onRun(dir, prompt)
	}})
	t.Cleanup(func() {
		agent.Unregister("refine-cli-test")
		agent.SetAllowUnsafeAgents(unsafe)
	})
	root := clitest.NewRoot(RefineCmd())
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs(append([]string{"refine", "--quiet", "--agent", "refine-cli-test", "--max-iterations", "1"}, args...))
	var err error
	out := clitest.CaptureOutput(t, func() error {
		err = root.ExecuteContext(t.Context())
		return err
	})
	return out, err
}

func TestRefineAllBranchesKeepsUserEdits(t *testing.T) {
	for _, tc := range []struct {
		editDuring, branch, message string
	}{
		{"/api/jobs", "main", `stopped before branch "feature"`},
		{"/api/comments", "feature", `stopped on branch "feature"`},
		{"agent run", "feature", `stopped on branch "feature"`},
	} {
		t.Run(tc.editDuring, func(t *testing.T) {
			repo, head := newRefineRepo(t)
			step := func(name string) {
				if name == tc.editDuring {
					assert.NoError(t, os.WriteFile("source.go", []byte("user edit"), 0o600))
					assert.NoError(t, os.WriteFile("notes.txt", []byte("notes"), 0o600))
				}
			}
			refineDaemon(t, "High: bug", step, [2]string{"feature", head})
			runs := 0
			_, err := runRefineCLI(t, func(dir, _ string) error {
				runs++
				step("agent run")
				return os.WriteFile(filepath.Join(dir, "next.go"), []byte("package fixed\n"), 0o600)
			}, "--all-branches")

			require.ErrorContains(t, err, tc.message)
			assert.Equal(t, tc.editDuring == "agent run", runs == 1, "an agent must not start on a checkout with user edits")
			assert.Equal(t, tc.branch, repo.Run("branch", "--show-current"))
			assert.Equal(t, head, repo.Run("rev-parse", "feature"), "refine must not commit its fix over user edits")
			source, err := os.ReadFile("source.go")
			require.NoError(t, err)
			assert.Equal(t, "user edit", string(source))
			assert.FileExists(t, filepath.Join(repo.Dir, "notes.txt"))
		})
	}
}

// newRefineSubmoduleRepo returns a repository on main with a submodule, a branch
// named other with a newer submodule commit, and a branch named feature.
func newRefineSubmoduleRepo(t *testing.T) (repo *clitest.GitRepo, other, feature [2]string) {
	t.Helper()
	repo, _ = newRefineRepo(t)
	source := clitest.NewGitRepo(t)
	source.CommitFile("sub.txt", "base\n", "first")
	repo.Run("-c", "protocol.file.allow=always", "submodule", "add", source.Dir, "sub")
	repo.Run("-C", "sub", "config", "user.name", "Test")
	repo.Run("-C", "sub", "config", "user.email", "test@example.com")
	repo.Run("commit", "-m", "Add submodule")
	repo.Run("checkout", "-b", "other")
	repo.Run("-C", "sub", "commit", "--allow-empty", "-m", "second")
	repo.Run("commit", "-am", "Update submodule")
	other = [2]string{"other", repo.HeadSHA()}
	repo.Run("checkout", "-B", "feature", "main")
	repo.Run("-C", "sub", "checkout", "--detach", "HEAD~1")
	feature = [2]string{"feature", repo.CommitFile("next.go", "package source\n", "Next")}
	repo.Run("checkout", "main")
	return repo, other, feature
}

// Git settings can hide a submodule edit, which must still stop the run before it
// switches to a branch or back to the original one.
func TestRefineAllBranchesKeepsSubmoduleEdits(t *testing.T) {
	for _, tc := range []struct {
		name, request, branch string
	}{
		{"before the first branch", "/api/jobs", "main"},
		{"on a branch", "/api/comments", "feature"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, feature := newRefineSubmoduleRepo(t)
			repo.Run("config", "diff.ignoreSubmodules", "dirty")
			refineDaemon(t, "High: bug", func(path string) {
				if path == tc.request {
					assert.NoError(t, os.WriteFile("sub/notes.txt", []byte("notes"), 0o600))
				}
			}, feature)
			runs := 0
			_, err := runRefineCLI(t, func(string, string) error { runs++; return nil }, "--all-branches")

			assert.Zero(t, runs, "an agent must not start on a checkout with user edits")
			require.ErrorContains(t, err, "stopped")
			assert.Equal(t, tc.branch, repo.Run("branch", "--show-current"))
			assert.Equal(t, "notes", clitest.ReadFile(t, "sub/notes.txt"))
		})
	}
}

func TestRefineAllBranchesSkipsOtherSubmoduleCommit(t *testing.T) {
	repo, other, feature := newRefineSubmoduleRepo(t)
	refineDaemon(t, "High: bug", func(string) {}, other, feature)
	runs := 0
	out, err := runRefineCLI(t, func(string, string) error {
		runs++
		return errors.New("provider unavailable")
	}, "--all-branches")

	assert.Equal(t, 1, runs, "refine must run the agent on the branch with the same submodule commit")
	require.ErrorContains(t, err, "refine failed on 2 branch(es): other, feature")
	assert.Contains(t, out, `branch "other" uses a different submodule commit`)
	assert.Equal(t, "main", repo.Run("branch", "--show-current"))
}

func TestRefineUsesSelectedServer(t *testing.T) {
	repo, head := newRefineRepo(t)
	repo.Run("checkout", "feature")
	selected := refineDaemon(t, "High: from the selected server", func(string) {}, [2]string{"feature", head})
	// The local daemon has the same job ID with another review.
	refineDaemon(t, "High: from the local daemon", func(string) {}, [2]string{"feature", head})
	var prompts []string
	_, err := runRefineCLI(t, func(_, prompt string) error {
		prompts = append(prompts, prompt)
		return errors.New("provider unavailable")
	}, "--server", selected.URL)

	require.ErrorContains(t, err, "max iterations")
	require.Len(t, prompts, 1)
	assert.Contains(t, prompts[0], "from the selected server")
}
