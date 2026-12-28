package fix

import (
	"context"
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
func refineDaemon(t *testing.T, finding string, onComments func(), branches ...[2]string) *httptest.Server {
	t.Helper()
	daemon := clitest.NewMockDaemonBuilder(t).WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
		onComments()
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
	return daemon.WithJobs(jobs).Build()
}

// runRefineCLI runs the command for one iteration with an agent that calls onRun and then fails.
func runRefineCLI(t *testing.T, onRun func(prompt string), args ...string) (string, error) {
	t.Helper()
	unsafe := agent.AllowUnsafeAgents()
	agent.Register(&agent.FakeAgent{NameStr: "refine-cli-test", ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
		onRun(prompt)
		return "", errors.New("provider unavailable")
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
	for _, duringAgent := range []bool{true, false} {
		t.Run(map[bool]string{true: "during agent run", false: "before agent run"}[duringAgent], func(t *testing.T) {
			repo, head := newRefineRepo(t)
			edit := func() {
				assert.NoError(t, os.WriteFile("source.go", []byte("user edit"), 0o600))
				assert.NoError(t, os.WriteFile("notes.txt", []byte("notes"), 0o600))
			}
			refineDaemon(t, "High: bug", func() {
				if !duringAgent {
					edit()
				}
			}, [2]string{"feature", head})
			runs := 0
			_, err := runRefineCLI(t, func(string) { runs++; edit() }, "--all-branches")

			require.ErrorContains(t, err, `stopped on branch "feature" and left its uncommitted changes in place`)
			assert.Equal(t, duringAgent, runs == 1, "an agent must not start on a checkout with user edits")
			assert.Equal(t, "feature", repo.Run("branch", "--show-current"))
			source, err := os.ReadFile("source.go")
			require.NoError(t, err)
			assert.Equal(t, "user edit", string(source))
			assert.FileExists(t, filepath.Join(repo.Dir, "notes.txt"))
		})
	}
}

func TestRefineAllBranchesSkipsOtherSubmoduleCommit(t *testing.T) {
	repo, _ := newRefineRepo(t)
	repo.Run("init", "sub")
	repo.Run("-C", "sub", "commit", "--allow-empty", "-m", "first")
	repo.Run("add", "sub")
	repo.Run("commit", "-m", "Add submodule")
	repo.Run("checkout", "-b", "other")
	repo.Run("-C", "sub", "commit", "--allow-empty", "-m", "second")
	repo.Run("commit", "-am", "Update submodule")
	other := repo.HeadSHA()
	repo.Run("checkout", "-B", "feature", "main")
	repo.Run("-C", "sub", "checkout", "--detach", "HEAD~1")
	feature := repo.CommitFile("next.go", "package source\n", "Next")
	repo.Run("checkout", "main")
	refineDaemon(t, "High: bug", func() {}, [2]string{"other", other}, [2]string{"feature", feature})
	out, err := runRefineCLI(t, func(string) {}, "--all-branches")

	require.ErrorContains(t, err, "refine failed on 2 branch(es): other, feature")
	assert.Contains(t, out, `checkout of "other" left changes`)
	assert.Contains(t, out, `Warning: refine on "feature"`, "the run must go on with the next branch")
	assert.Equal(t, "main", repo.Run("branch", "--show-current"))
}

func TestRefineUsesSelectedServer(t *testing.T) {
	repo, head := newRefineRepo(t)
	repo.Run("checkout", "feature")
	selected := refineDaemon(t, "High: from the selected server", func() {}, [2]string{"feature", head})
	// The local daemon has the same job ID with another review.
	refineDaemon(t, "High: from the local daemon", func() {}, [2]string{"feature", head})
	var prompts []string
	_, err := runRefineCLI(t, func(prompt string) { prompts = append(prompts, prompt) }, "--server", selected.URL)

	require.ErrorContains(t, err, "max iterations")
	require.Len(t, prompts, 1)
	assert.Contains(t, prompts[0], "from the selected server")
}
