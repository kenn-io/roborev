package review

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func executeReviewCmd(
	args ...string,
) (string, string, error) {
	var stdout, stderr bytes.Buffer

	cmd := ReviewCmd()
	// Mirror main.go: the production root sets SilenceUsage in
	// PersistentPreRunE, which a standalone ReviewCmd() bypasses.
	cmd.SilenceUsage = true
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

type repoCommitSpec struct {
	path    string
	content string
	message string
}

func setupRepoWithCommits(
	t *testing.T, repo *clitest.GitRepo, commits ...repoCommitSpec,
) []string {
	t.Helper()
	shas := make([]string, 0, len(commits))
	for _, commit := range commits {
		shas = append(shas, repo.CommitFile(
			commit.path, commit.content, commit.message,
		))
	}
	return shas
}

func TestEnqueueCmdPositionalArg(t *testing.T) {
	t.Run("dirty names a commit", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)
		first := repo.CommitFile("dirty", "first", "initial")
		_, _, err := executeReviewCmd("--repo", repo.Dir, "dirty", "--quiet")
		require.ErrorContains(t, err, "no such ref")
		assert.Empty(t, reqCh)

		repo.Run("branch", "dirty")
		second := repo.CommitFile("file.txt", "second", "advance HEAD")

		_, _, err = executeReviewCmd("--repo", repo.Dir, "dirty", "--quiet")
		require.NoError(t, err)
		assert.Equal(t, first, (<-reqCh).GitRef)

		repo.Run("tag", "dirty")
		_, _, err = executeReviewCmd("--repo", repo.Dir, "dirty", "--quiet")
		require.NoError(t, err)
		assert.Equal(t, second, (<-reqCh).GitRef)
	})

	t.Run("positional arg overrides default HEAD", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)

		shas := setupRepoWithCommits(t, repo,
			repoCommitSpec{"file1.txt", "first", "first commit"},
			repoCommitSpec{"file2.txt", "second", "second commit"},
		)

		shortFirstSHA := shas[0][:7]
		_, _, err := executeReviewCmd("--repo", repo.Dir, shortFirstSHA, "--quiet")
		require.NoError(t, err, "enqueue failed: %v")

		req := <-reqCh
		assert.Equal(t, req.GitRef, shortFirstSHA)
		assert.NotEqual(t, "HEAD", req.GitRef)
	})

	t.Run("sha flag works", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)

		shas := setupRepoWithCommits(t, repo,
			repoCommitSpec{"file1.txt", "first", "first commit"},
			repoCommitSpec{"file2.txt", "second", "second commit"},
		)

		shortFirstSHA := shas[0][:7]
		_, _, err := executeReviewCmd("--repo", repo.Dir, "--sha", shortFirstSHA, "--quiet")
		require.NoError(t, err, "enqueue failed: %v")

		req := <-reqCh
		assert.Equal(t, req.GitRef, shortFirstSHA)
	})

	t.Run("defaults to HEAD", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)

		setupRepoWithCommits(t, repo,
			repoCommitSpec{"file1.txt", "first", "first commit"},
		)

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--quiet")
		require.NoError(t, err, "enqueue failed: %v")

		req := <-reqCh
		assert.Equal(t, "HEAD", req.GitRef)
	})
}

func TestEnqueueSkippedBranch(t *testing.T) {
	t.Run("skipped response prints message and exits successfully", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
			clitest.RespondJSON(w, http.StatusOK, map[string]any{
				"skipped": true,
				"reason":  "branch \"wip\" is excluded from reviews",
			})
		})

		repo.CommitFile("file.txt", "content", "initial commit")

		stdout, _, err := executeReviewCmd("--repo", repo.Dir)
		require.NoError(t, err)

		assert.Contains(t, stdout, "Skipped")
	})

	t.Run("skipped response in quiet mode suppresses output", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
			clitest.RespondJSON(w, http.StatusOK, map[string]any{
				"skipped": true,
				"reason":  "branch \"wip\" is excluded from reviews",
			})
		})

		repo.CommitFile("file.txt", "content", "initial commit")

		stdout, _, err := executeReviewCmd("--repo", repo.Dir, "--quiet")
		require.NoError(t, err)

		assert.Empty(t, stdout)
	})
}

func TestWaitQuietVerdictExitCode(t *testing.T) {
	clitest.SetupFastPolling(t)

	t.Run("passing review exits 0 with no output", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		repo.CommitFile("file.txt", "content", "initial commit")
		clitest.MockWaitableReview(t, mux, "No issues found.", 1)

		stdout, stderr, err := executeReviewCmd("--repo", repo.Dir, "--wait", "--quiet")

		require.NoError(t, err)
		assert.Empty(t, stdout)
		assert.Empty(t, stderr)
	})

	t.Run("failing review exits 1 with no output", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		repo.CommitFile("file.txt", "content", "initial commit")
		clitest.MockWaitableReview(t, mux,
			"Found 2 issues:\n1. Bug in foo.go\n2. Missing error handling",
			0,
		)

		stdout, stderr, err := executeReviewCmd("--repo", repo.Dir, "--wait", "--quiet")

		require.Error(t, err, "expected review command to fail in this case")
		var exitErr *cli.ExitError
		require.ErrorAs(t, err, &exitErr)
		require.Equal(t, 1, exitErr.Code, "expected exit code 1")
		assert.Empty(t, stdout)
		assert.Empty(t, stderr)
	})

	t.Run("stored verdict overrides rendered review text", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		repo.CommitFile("file.txt", "content", "initial commit")
		clitest.MockWaitableReview(t, mux, "No issues found.", 0)

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--wait", "--quiet")

		var exitErr *cli.ExitError
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(t, 1, exitErr.Code)
	})
}

// A skipped review ran no agent and has no verdict. --wait reports the reason
// and exits zero: having nothing to review is not a failure.
func TestWaitForJobSkipped(t *testing.T) {
	clitest.SetupFastPolling(t)
	repo, mux := clitest.SetupTestEnvironment(t)
	setupRepoWithCommits(t, repo,
		repoCommitSpec{"file.txt", "content", "initial commit"},
	)
	clitest.MockEnqueueQueued(mux, "abc123")
	mux.HandleFunc("/api/jobs", func(w http.ResponseWriter, _ *http.Request) {
		clitest.RespondJSON(w, http.StatusOK, map[string]any{
			"jobs": []storage.ReviewJob{{
				ID: 1, GitRef: "abc123", Agent: "test", Status: storage.JobStatusSkipped,
				SkipReason: "nothing to review in abc123: the diff is empty",
			}},
			"has_more": false,
		})
	})

	stdout, _, err := executeReviewCmd("--repo", repo.Dir, "--wait")

	require.NoError(t, err)
	assert.Contains(t, stdout, "Skipped: nothing to review in abc123: the diff is empty")
	assert.Equal(t, 1, strings.Count(strings.ToLower(stdout), "skipped"), "the outcome is printed once")
}

func TestWaitForJobUnknownStatus(t *testing.T) {
	clitest.SetupFastPolling(t)

	t.Run("unknown status exceeds max retries", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		setupRepoWithCommits(t, repo,
			repoCommitSpec{"file.txt", "content", "initial commit"},
		)

		callCount := 0
		clitest.MockEnqueueQueued(mux, "abc123")
		mux.HandleFunc("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			callCount++
			clitest.HandleJobsDone(w, r, storage.JobStatus("future_status"))
		})

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--wait", "--quiet")

		require.ErrorContains(t, err, "unknown status")
		require.ErrorContains(t, err, "daemon may be newer than CLI")

		assert.Equal(t, 10, callCount)
	})

	t.Run("counter resets on known status", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		setupRepoWithCommits(t, repo,
			repoCommitSpec{"file.txt", "content", "initial commit"},
		)

		poller := &mockJobPoller{}

		clitest.MockEnqueueQueued(mux, "abc123")
		mux.HandleFunc("/api/jobs", poller.HandleJobs)
		mux.HandleFunc("/api/review", func(w http.ResponseWriter, r *http.Request) {
			clitest.RespondJSON(w, http.StatusOK, storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("No issues found. LGTM!"),
				ID:          1,
				JobID:       1,
				Agent:       "test",
				Output:      "No issues found. LGTM!",
			})
		})

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--wait", "--quiet")

		require.NoError(t, err)
		assert.Equal(t, 12, poller.callCount)
	})
}

type mockJobPoller struct {
	callCount int
}

func (m *mockJobPoller) HandleJobs(
	w http.ResponseWriter, r *http.Request,
) {
	m.callCount++
	var status string
	switch {
	case m.callCount <= 5:
		status = "future_status"
	case m.callCount == 6:
		status = "running"
	case m.callCount <= 11:
		status = "future_status"
	default:
		status = "done"
	}
	clitest.HandleJobsDone(w, r, storage.JobStatus(status))
}

func TestReviewFlagValidation(t *testing.T) {
	baseRequiresBranch := []string{"--base requires --branch", "use --branch --base <branch>"}
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{"base without branch", []string{"--base", "main"}, baseRequiresBranch},
		{"empty base without branch", []string{"--base="}, baseRequiresBranch},
		{
			"since and branch exclusive",
			[]string{"--since", "abc123", "--branch"},
			[]string{"cannot use --branch with --since"},
		},
		{
			"since and dirty exclusive",
			[]string{"--since", "abc123", "--dirty"},
			[]string{"cannot use --since with --dirty"},
		},
		{
			"since with positional args",
			[]string{"--since", "abc123", "def456"},
			[]string{"cannot specify commits with --since"},
		},
		{
			"invalid review type",
			[]string{"--type", "bogus"},
			[]string{`invalid --type "bogus"`, "security, design, lookahead"},
		},
		{
			"branch and dirty exclusive",
			[]string{"--branch", "--dirty"},
			[]string{"cannot use --branch with --dirty"},
		},
		{
			"branch with positional args",
			[]string{"--branch", "abc123"},
			[]string{
				"cannot specify commits with --branch",
				"--branch=<name>",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, _ := clitest.SetupTestEnvironment(t)
			_, _, err := executeReviewCmd(
				append([]string{"--repo", repo.Dir}, tt.args...)...,
			)
			for _, w := range tt.want {
				require.ErrorContains(t, err, w)
			}
		})
	}
}

func TestReviewSinceFlag(t *testing.T) {
	t.Run("since with valid ref succeeds", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)

		shas := setupRepoWithCommits(t, repo,
			repoCommitSpec{"file1.txt", "first", "first commit"},
			repoCommitSpec{"file2.txt", "second", "second commit"},
		)

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--since", shas[0][:7], "--quiet")
		require.NoError(t, err)

		req := <-reqCh
		assert.Contains(t, req.GitRef, shas[0])
		assert.True(t, strings.HasSuffix(req.GitRef, "..HEAD"))
	})

	t.Run("since with invalid ref fails", func(t *testing.T) {
		repo, _ := clitest.SetupTestEnvironment(t)
		repo.CommitFile("file.txt", "content", "initial")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--since", "nonexistent123", "--quiet")
		require.ErrorContains(t, err, "invalid --since commit")
	})

	t.Run("since with no commits ahead fails", func(t *testing.T) {
		repo, _ := clitest.SetupTestEnvironment(t)
		repo.CommitFile("file.txt", "content", "initial")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--since", "HEAD", "--quiet")
		require.ErrorContains(t, err, "no commits since")
	})
}

func TestReviewBranchFlag(t *testing.T) {
	t.Run("default and explicit bases prefer a branch over a tag", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)
		initial := repo.CommitFile("file.txt", "initial", "initial")
		repo.Run("tag", "main")
		base := repo.CommitFile("file.txt", "common", "common")
		repo.CheckoutNewBranch("release")
		tip := repo.CommitFile("file.txt", "tip", "tip")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch=release", "--quiet")
		require.NoError(t, err)
		assert.Equal(t, base+".."+tip, (<-reqCh).GitRef)

		for ref, want := range map[string]string{"main": base, "refs/tags/main": initial, initial: initial} {
			_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch=release", "--base", ref, "--quiet")
			require.NoError(t, err)
			assert.Equal(t, want+".."+tip, (<-reqCh).GitRef, ref)
		}
	})

	t.Run("short and qualified names select the local tip over a tag", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)
		repo.CommitFile("file.txt", "initial", "initial")
		repo.CheckoutNewBranch("feature/parse")
		base := repo.CommitFile("file.txt", "common", "common")
		repo.Run("branch", "baseline")
		repo.Run("tag", "feature/parse")
		repo.SetBranchConfig("feature/parse", "base", "baseline")
		tip := repo.CommitFile("file.txt", "tip", "tip")
		repo.Run("checkout", "main")

		for _, name := range []string{"feature/parse", "refs/heads/feature/parse", "heads/feature/parse"} {
			_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch="+name, "--quiet")
			require.NoError(t, err)
			req := <-reqCh
			assert.Equal(t, base+".."+tip, req.GitRef)
			assert.Equal(t, "feature/parse", req.Branch)
		}
	})

	t.Run("branch on default branch fails", func(t *testing.T) {
		repo, _ := clitest.SetupTestEnvironment(t)

		repo.CommitFile("file.txt", "content", "initial")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--quiet")
		require.ErrorContains(t, err, "already on main")
	})

	t.Run("branch with no commits fails", func(t *testing.T) {
		repo, _ := clitest.SetupTestEnvironment(t)

		repo.CommitFile("file.txt", "content", "initial")
		repo.CheckoutNewBranch("feature")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--quiet")
		require.ErrorContains(t, err, "no commits on branch")
	})

	t.Run("branch review succeeds with commits", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)

		mainSHA := repo.CommitFile("file.txt", "content", "initial")
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("feature.txt", "feature", "feature commit")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--quiet")
		require.NoError(t, err)

		req := <-reqCh
		assert.Contains(t, req.GitRef, mainSHA)
		assert.True(t, strings.HasSuffix(req.GitRef, "..HEAD"))
	})

	t.Run("branch review stays in the invoked linked worktree", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)

		mainSHA := repo.CommitFile("base.txt", "base", "initial")
		other := filepath.Join(t.TempDir(), "other")
		target := filepath.Join(t.TempDir(), "target")
		otherParent, err := filepath.EvalSymlinks(filepath.Dir(other))
		require.NoError(t, err)
		otherRoot := filepath.Join(otherParent, filepath.Base(other))
		targetParent, err := filepath.EvalSymlinks(filepath.Dir(target))
		require.NoError(t, err)
		targetRoot := filepath.Join(targetParent, filepath.Base(target))
		repo.Run("worktree", "add", "-b", "other", otherRoot)
		repo.Run("worktree", "add", "-b", "feature", targetRoot)
		testutil.RunGitForCommit(t, targetRoot, "commit", "--allow-empty", "-m", "feature commit")

		// A shared core.worktree value can point Git's reported top level at a
		// sibling even though target's .git file and HEAD identify target.
		repo.Run("config", "--file", filepath.Join(repo.Dir, ".git", "config"), "core.worktree", otherRoot)

		_, _, err = executeReviewCmd("--repo", targetRoot, "--branch", "--quiet")
		require.NoError(t, err)

		req := <-reqCh
		assert.Equal(t, targetRoot, req.RepoPath)
		assert.Equal(t, "feature", req.Branch)
		assert.Equal(t, mainSHA+"..HEAD", req.GitRef)
	})

	t.Run("branch review uses branch base before url upstream", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)

		mainSHA := repo.CommitFile("file.txt", "content", "initial")
		repo.CheckoutNewBranch("feature")
		repo.SetBranchConfig("feature", "remote", "https://example.com/fork.git")
		repo.SetBranchConfig("feature", "merge", "refs/heads/feature")
		repo.SetBranchConfig("feature", "base", "main")
		repo.CommitFile("feature.txt", "feature", "feature commit")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--quiet")
		require.NoError(t, err)

		req := <-reqCh
		assert.Equal(t, mainSHA+"..HEAD", req.GitRef)
	})

	t.Run("branch review uses origin counterpart when local main is stale after rebase", func(t *testing.T) {
		// Regression: a feature branch rebased onto origin/main with a stale
		// local main pointing at an older commit must review only the new
		// branch commits — not the trunk commits that already landed on
		// origin/main between the local main pointer and the rebase target.
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)

		staleMainSHA := repo.CommitFile("base.txt", "base", "initial")
		// Two commits land on the trunk after local main was last updated.
		repo.CommitFile("trunk1.txt", "t1", "trunk advance 1")
		freshOriginSHA := repo.CommitFile("trunk2.txt", "t2", "trunk advance 2")
		// Rewind local main to simulate a stale checkout.
		repo.SetRef("refs/heads/main", staleMainSHA)
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", freshOriginSHA)
		// Feature branch was rebased onto origin/main.
		repo.CheckoutNewBranch("feature", freshOriginSHA)
		repo.CommitFile("feature.txt", "f", "feature commit")
		repo.SetBranchConfig("feature", "base", "main")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--quiet")
		require.NoError(t, err)

		req := <-reqCh
		assert.Equal(t, freshOriginSHA+"..HEAD", req.GitRef,
			"range must start at origin/main, not stale local main")
	})
}

func TestReviewBranchMissingUpstream(t *testing.T) {
	newFeatureRepo := func(t *testing.T, remote, merge string) (*clitest.GitRepo, *http.ServeMux, string) {
		t.Helper()
		repo, mux := clitest.SetupTestEnvironment(t)
		mainSHA := repo.CommitFile("main.txt", "main", "initial")
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", mainSHA)
		repo.SetRemoteHead("origin", "main")
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("feature.txt", "feature", "feature commit")
		repo.SetBranchConfig("feature", "remote", remote)
		repo.SetBranchConfig("feature", "merge", merge)
		return repo, mux, mainSHA
	}

	t.Run("PR head missing in linked worktree falls back to default branch", func(t *testing.T) {
		repo, mux, mainSHA := newFeatureRepo(t, "origin", "refs/pull/123/head")
		reqCh := clitest.MockEnqueue(t, mux)
		worktree := filepath.Join(t.TempDir(), "checkout")
		repo.Run("checkout", "main")
		repo.Run("worktree", "add", worktree, "feature")

		_, _, err := executeReviewCmd("--repo", worktree, "--branch", "--quiet")
		require.NoError(t, err)
		assert.Equal(t, mainSHA+"..HEAD", (<-reqCh).GitRef)
	})

	t.Run("missing feature counterpart falls back to default branch", func(t *testing.T) {
		repo, mux, mainSHA := newFeatureRepo(t, "origin", "refs/heads/feature")
		reqCh := clitest.MockEnqueue(t, mux)

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--quiet")
		require.NoError(t, err)
		assert.Equal(t, mainSHA+"..HEAD", (<-reqCh).GitRef)
	})

	t.Run("missing trunk upstream still fails closed", func(t *testing.T) {
		repo, _, _ := newFeatureRepo(t, "upstream", "refs/heads/main")
		repo.AddRemote("upstream", "/dev/null")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--quiet")
		require.ErrorContains(t, err, `upstream "upstream/main" for HEAD does not resolve locally`)
	})

	t.Run("explicit base overrides missing PR upstream", func(t *testing.T) {
		repo, mux, _ := newFeatureRepo(t, "origin", "refs/pull/123/head")
		reqCh := clitest.MockEnqueue(t, mux)
		developSHA := repo.Run("rev-parse", "HEAD")
		repo.SetRef("refs/remotes/origin/develop", developSHA)
		repo.Run("commit", "--allow-empty", "-m", "second feature commit")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--base", "origin/develop", "--quiet")
		require.NoError(t, err)
		assert.Equal(t, developSHA+"..HEAD", (<-reqCh).GitRef)
	})

	t.Run("configured base overrides missing PR upstream", func(t *testing.T) {
		repo, mux, _ := newFeatureRepo(t, "origin", "refs/pull/123/head")
		reqCh := clitest.MockEnqueue(t, mux)
		developSHA := repo.Run("rev-parse", "HEAD")
		repo.SetRef("refs/remotes/origin/develop", developSHA)
		repo.Run("commit", "--allow-empty", "-m", "second feature commit")
		repo.SetBranchConfig("feature", "base", "origin/develop")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--quiet")
		require.NoError(t, err)
		assert.Equal(t, developSHA+"..HEAD", (<-reqCh).GitRef)
	})
}

func TestReviewFastFlag(t *testing.T) {
	t.Run("fast flag sets reasoning to fast", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)

		repo.CommitFile("file.txt", "content", "initial")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--fast", "--quiet")
		require.NoError(t, err)

		req := <-reqCh
		assert.Equal(t, "fast", req.Reasoning)
	})

	t.Run("explicit reasoning takes precedence over fast", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		reqCh := clitest.MockEnqueue(t, mux)

		repo.CommitFile("file.txt", "content", "initial")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--fast", "--reasoning", "thorough", "--quiet")
		require.NoError(t, err)

		req := <-reqCh
		assert.Equal(t, "thorough", req.Reasoning)
	})
}

func TestReviewInclusiveEndpoints(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	reqCh := clitest.MockEnqueue(t, mux)
	first := repo.CommitFile("one", "one", "first")
	second := repo.CommitFile("two", "two", "second")
	third := repo.CommitFile("three", "three", "third")

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"HEAD~2", "HEAD"}, first + "^.." + third},
		{[]string{"HEAD~1", "HEAD"}, second + "^.." + third},
		{[]string{"HEAD", "HEAD"}, third + "^.." + third},
	} {
		_, _, err := executeReviewCmd(append([]string{"--repo", repo.Dir, "--quiet"}, tc.args...)...)
		require.NoError(t, err)
		assert.Equal(t, tc.want, (<-reqCh).GitRef)
	}
}

func TestReviewInvalidArgsNoSideEffects(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		assert.Condition(t, func() bool {
			return false
		}, "unexpected request %s %s", r.Method, r.URL.Path)
	})

	hooksDir := filepath.Join(repo.Dir, ".git", "hooks")

	first := repo.CommitFile("one", "one", "first")
	repo.CheckoutNewBranch("sibling", first)
	repo.CommitFile("other", "other", "sibling")
	repo.CheckoutNewBranch("topic", first)
	repo.CommitFile("two", "two", "second")
	require.NoError(t, os.Mkdir(filepath.Join(repo.Dir, ".git", "rebase-merge"), 0o755))
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--branch", "--dirty"}, "cannot use --branch with --dirty"},
		{[]string{"HEAD", "HEAD", "missing"}, "<start> <end>"},
		{[]string{"--sha", "HEAD~1", "HEAD"}, "cannot specify commits with --sha"},
		{[]string{"--dirty", "--sha=HEAD"}, "cannot specify commits with --dirty"},
		{[]string{"--branch", "--sha=HEAD"}, "cannot specify commits with --branch"},
		{[]string{"--since=HEAD~1", "--sha=HEAD"}, "cannot specify commits with --since"},
		{[]string{"--dirty", "HEAD"}, "cannot specify commits with --dirty"},
		{[]string{"--since="}, "--since requires a commit"},
		{[]string{"--branch="}, "--branch= requires a branch name"},
		{[]string{"--local", "--agent=test", "--sha="}, "commit argument cannot be empty"},
		{[]string{"HEAD~1", ""}, "commit argument cannot be empty"},
		{[]string{"--local", "", "HEAD"}, "commit argument cannot be empty"},
		{[]string{""}, "commit argument cannot be empty"},
		{[]string{"HEAD", "HEAD~1"}, "HEAD is not an ancestor of HEAD~1"},
		{[]string{"sibling", "HEAD"}, "sibling is not an ancestor of HEAD"},
		{[]string{"--branch", "--base="}, "--base requires a branch name"},
	} {
		_, _, err := executeReviewCmd(append([]string{"--repo", repo.Dir}, tc.args...)...)
		require.ErrorContains(t, err, tc.want)
	}

	for _, name := range []string{"post-commit", "post-rewrite"} {
		_, statErr := os.Stat(
			filepath.Join(hooksDir, name),
		)
		require.ErrorIs(t, statErr, os.ErrNotExist, "%s should not exist after invalid args", name)
	}

	_, _, err := executeReviewCmd("--repo", repo.Dir, "HEAD")
	require.NoError(t, err)
}

func TestReviewIgnoresBranchConfig(t *testing.T) {
	for _, tc := range []struct {
		name      string
		extraArgs []string
	}{
		{name: "default"},
		{name: "quiet", extraArgs: []string{"--quiet"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, mux := clitest.SetupTestEnvironment(t)
			reqCh := clitest.MockEnqueue(t, mux)

			repo.CommitFile("file.txt", "content", "initial")
			repo.CheckoutNewBranch("feature")
			repo.CommitFile("feature.txt", "feature", "feature commit")
			clitest.WriteRoborevConfig(t, repo, `post_commit_review = "branch"`)

			args := append([]string{"--repo", repo.Dir}, tc.extraArgs...)
			_, _, err := executeReviewCmd(args...)
			require.NoError(t, err)

			req := <-reqCh
			assert.Equal(t, "HEAD", req.GitRef)
		})
	}
}

func TestFindChildGitRepos(t *testing.T) {
	parent := t.TempDir()

	regularRepo := filepath.Join(parent, "regular")
	os.Mkdir(regularRepo, 0o755)
	os.Mkdir(filepath.Join(regularRepo, ".git"), 0o755)

	worktreeRepo := filepath.Join(parent, "worktree")
	os.Mkdir(worktreeRepo, 0o755)
	os.WriteFile(
		filepath.Join(worktreeRepo, ".git"),
		[]byte("gitdir: /some/main/.git/worktrees/wt"),
		0o644,
	)

	plainDir := filepath.Join(parent, "plain")
	os.Mkdir(plainDir, 0o755)

	hiddenDir := filepath.Join(parent, ".hidden")
	os.Mkdir(hiddenDir, 0o755)
	os.Mkdir(filepath.Join(hiddenDir, ".git"), 0o755)

	repos := findChildGitRepos(parent)

	assert.Len(t, repos, 2)

	found := make(map[string]bool)
	for _, r := range repos {
		found[r] = true
	}
	assert.True(t, found["regular"])
	assert.True(t, found["worktree"])
	assert.False(t, found["plain"])
	assert.False(t, found[".hidden"])
}

func TestFindChildGitReposHintPaths(t *testing.T) {
	parent := t.TempDir()
	testutil.NonGitDir(t, parent)

	repoDir := filepath.Join(parent, "my-repo")
	os.Mkdir(repoDir, 0o755)
	os.Mkdir(filepath.Join(repoDir, ".git"), 0o755)

	_, _, err := executeReviewCmd("--repo", parent)
	require.Error(t, err, "Expected error for non-git directory")

	errMsg := err.Error()
	expectedPath := filepath.Join(parent, "my-repo")
	assert.Contains(t, errMsg, expectedPath, "Hint should contain full path %q, got: %s", expectedPath, errMsg)
}

func TestReviewRejectsInvalidUTF8Ref(t *testing.T) {
	repo, _ := clitest.SetupTestEnvironment(t)
	repo.CommitFile("file.txt", "initial\n", "initial")
	_, _, err := executeReviewCmd("--repo", repo.Dir, "--agent", "test", "caf\xe9")
	require.ErrorContains(t, err, "encode review request")
}

func TestReviewDirtyNormalizesLegacyText(t *testing.T) {
	received := submitDirtyDiff(t, "legacy.txt", "old caf\xe9\n", "new caf\xe9 and café\n")
	assert.Contains(t, received.DiffContent, "-old caf\uFFFD\n")
	assert.Contains(t, received.DiffContent, "+new caf\uFFFD and café\n")
}

func TestReviewDirtyNormalizesLegacyFilename(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux filename byte handling")
	}
	received := submitDirtyDiff(t, "caf\xe9.txt", "old\n", "new\n")
	assert.Equal(t, []string{"caf\uFFFD.txt"}, received.DirtyFiles)
}

func TestReviewDirtySubmitsLargeDiff(t *testing.T) {
	content := strings.Repeat("added line\n", 40000) + "final finding line\n"
	received := submitDirtyDiff(t, "large.txt", "initial\n", content)
	assert.Contains(t, received.DiffContent, "+final finding line\n")
	assert.Greater(t, len(received.DiffContent), 200*1024)
}

func submitDirtyDiff(t *testing.T, name, initial, content string) daemonapi.EnqueueRequest {
	t.Helper()
	repo, mux := clitest.SetupTestEnvironment(t)
	repo.CommitFile(name, initial, "initial")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, name), []byte(content), 0o600))
	var received daemonapi.EnqueueRequest
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&received))
		clitest.RespondJSON(w, http.StatusCreated, storage.ReviewJob{ID: 1, GitRef: "dirty", Agent: "test", Status: "queued"})
	})
	_, _, err := executeReviewCmd("--repo", repo.Dir, "--dirty", "--agent", "test")
	require.NoError(t, err)
	return received
}

func TestReviewDirtyIncludesHiddenUntrackedFiles(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	repo.CommitFile("tracked.txt", "initial\n", "initial")
	repo.Run("config", "status.showUntrackedFiles", "no")
	repo.WriteFiles(map[string]string{"new.txt": "new content\n"})
	captured := clitest.CaptureEnqueue(t, mux)

	_, _, err := executeReviewCmd("--repo", repo.Dir, "--dirty", "--agent", "test")
	require.NoError(t, err)
	require.Len(t, captured, 1)
	req := <-captured
	assert.Equal(t, []string{"new.txt"}, req.DirtyFiles)
	assert.Contains(t, req.DiffContent, "+++ b/new.txt")
	assert.Contains(t, req.DiffContent, "+new content\n")
}

func TestReviewDirtyExcludedFiles(t *testing.T) {
	repo, _ := clitest.SetupTestEnvironment(t)
	repo.CommitFile(".roborev.toml", "exclude_patterns = [\"gen/\"]\n", "exclude generated files")
	repo.CommitFile("gen/a.py", "initial\n", "initial")
	repo.WriteFile("gen/a.py", "changed\n")
	_, _, err := executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.ErrorContains(t, err, "the only changed file is excluded from review by exclude_patterns")
}

func TestReviewDirtyPanelWithSecurityMemberIncludesExcludedFiles(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	repo.CommitFile(".roborev.toml", `
exclude_patterns = ["hide.py"]

[review]
default_panel = "with_sec"

[review.subagents.general]
agent = "test"
review_type = "default"

[review.subagents.sec]
agent = "test"
review_type = "security"

[review.panels.with_sec]
members = ["general", "sec"]

[review.panels.no_sec]
members = ["general"]
`, "configure panels")
	repo.CommitFile("hide.py", "safe = True\n", "add hide.py")
	repo.WriteFile("hide.py", "safe = False\n")

	captured := clitest.CaptureEnqueue(t, mux)
	_, _, err := executeReviewCmd("--repo", repo.Dir, "--dirty", "--panel", "with_sec")
	require.NoError(t, err)
	require.Len(t, captured, 1)
	req := <-captured
	assert.Contains(t, req.DiffContent, "+safe = False")

	// Pair deny with allow: a panel without a security member still excludes hide.py.
	_, _, err = executeReviewCmd("--repo", repo.Dir, "--dirty", "--panel", "no_sec")
	require.ErrorContains(t, err, "the only changed file is excluded from review by exclude_patterns")

	// Default panel with a security member preserves excluded files.
	_, _, err = executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.NoError(t, err)
	require.Len(t, captured, 1)
	reqDefault := <-captured
	assert.Contains(t, reqDefault.DiffContent, "+safe = False")

	// --panel none explicitly disables default_panel, so hide.py stays excluded.
	_, _, err = executeReviewCmd("--repo", repo.Dir, "--dirty", "--panel", "none")
	require.ErrorContains(t, err, "the only changed file is excluded from review by exclude_patterns")

	// Explicit --type without --panel disables default_panel in the daemon, so
	// a standalone design review must still exclude hide.py.
	_, _, err = executeReviewCmd("--repo", repo.Dir, "--dirty", "--type", "design")
	require.ErrorContains(t, err, "the only changed file is excluded from review by exclude_patterns")
}

func TestReviewDirtyUnusedSecurityPanelRespectsExclusions(t *testing.T) {
	for _, tc := range []struct {
		name         string
		defaultPanel string
	}{
		{name: "no default panel", defaultPanel: ""},
		{name: "non-security default panel", defaultPanel: `default_panel = "no_sec"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, mux := clitest.SetupTestEnvironment(t)
			repo.CommitFile(".roborev.toml", fmt.Sprintf(`
exclude_patterns = ["hide.py"]

[review]
%s

[review.subagents.general]
agent = "test"
review_type = "default"

[review.subagents.sec]
agent = "test"
review_type = "security"

[review.panels.with_sec]
members = ["general", "sec"]

[review.panels.no_sec]
members = ["general"]
`, tc.defaultPanel), "configure panels")
			repo.CommitFile("keep.py", "keep = 1\n", "add keep.py")
			repo.CommitFile("hide.py", "secret = 1\n", "add hide.py")
			repo.WriteFile("keep.py", "keep = 2\n")
			repo.WriteFile("hide.py", "secret = 2\n")

			captured := clitest.CaptureEnqueue(t, mux)
			_, _, err := executeReviewCmd("--repo", repo.Dir, "--dirty")
			require.NoError(t, err)
			require.Len(t, captured, 1)
			req := <-captured
			assert.Contains(t, req.DiffContent, "+keep = 2")
			assert.NotContains(t, req.DiffContent, "hide.py")
			assert.NotContains(t, req.DiffContent, "secret = 2")

			// Explicitly selecting the security panel still includes hide.py.
			_, _, err = executeReviewCmd("--repo", repo.Dir, "--dirty", "--panel", "with_sec")
			require.NoError(t, err)
			require.Len(t, captured, 1)
			reqSec := <-captured
			assert.Contains(t, reqSec.DiffContent, "+secret = 2")
		})
	}
}

func TestReviewDirtyExperimentSelectingSecurityPanelIncludesExcludedFiles(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	cfgPath := filepath.Join(os.Getenv("ROBOREV_DATA_DIR"), "config.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`
[experiments.sec_panel_exp]
enabled = true
ratio = 1.0
workflows = ["review"]

[experiments.sec_panel_exp.config.review]
default_panel = "with_sec"
`), 0o600))

	repo.CommitFile(".roborev.toml", `
exclude_patterns = ["hide.py"]

[review]
default_panel = "no_sec"

[review.subagents.general]
agent = "test"
review_type = "default"

[review.subagents.sec]
agent = "test"
review_type = "security"

[review.panels.with_sec]
members = ["general", "sec"]

[review.panels.no_sec]
members = ["general"]
`, "configure panels")
	repo.CommitFile("hide.py", "safe = True\n", "add hide.py")
	repo.WriteFile("hide.py", "safe = False\n")

	captured := clitest.CaptureEnqueue(t, mux)
	repoDetailStatus := http.StatusNotFound
	var storedIdentity string
	mux.HandleFunc("/api/repos/detail", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "true", r.URL.Query().Get("by_path"))
		w.Header().Set("Content-Type", "application/json")
		switch repoDetailStatus {
		case http.StatusNotFound:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "repository not found"})
		case http.StatusOK:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"repo": map[string]any{
					"id":        1,
					"root_path": repo.Dir,
					"identity":  storedIdentity,
					"name":      "test-repo",
				},
			})
		default:
			w.WriteHeader(repoDetailStatus)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "internal server error"})
		}
	})

	_, _, err := executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.NoError(t, err)
	require.Len(t, captured, 1)
	req := <-captured
	assert.Contains(t, req.DiffContent, "+safe = False")

	// When an experiment uses a partial rollout and the daemon stores a
	// different repository identity than the current remote, dirty diff capture
	// must use the daemon's stored identity so it matches panel assignment.
	branchName := git.GetCurrentBranch(repo.Dir)
	repoCfg, rawRepoCfg, err := config.LoadRepoConfigWithRaw(repo.Dir)
	require.NoError(t, err)
	var expIdentity, defaultIdentity string
	for i := range 200 {
		cand := fmt.Sprintf("https://example.com/org/repo-%d", i)
		sel, selErr := config.SelectReviewExperiment(config.ExperimentSelectionInput{
			Workflow: config.ExperimentWorkflowReview,
			Subject:  config.ExperimentSubject{Repository: cand, Branch: branchName},
			Global: &config.Config{Experiments: map[string]config.ExperimentDefinition{
				"partial_sec": {
					Enabled:   new(true),
					Ratio:     new(0.5),
					Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowReview},
					Config:    map[string]any{"review": map[string]any{"default_panel": "with_sec"}},
				},
			}},
			Repo:    repoCfg,
			RawRepo: rawRepoCfg,
		})
		require.NoError(t, selErr)
		if sel.Assignment != nil && sel.Assignment.Arm == "experiment" && expIdentity == "" {
			expIdentity = cand
		}
		if sel.Assignment != nil && sel.Assignment.Arm == "default" && defaultIdentity == "" {
			defaultIdentity = cand
		}
		if expIdentity != "" && defaultIdentity != "" {
			break
		}
	}
	require.NotEmpty(t, expIdentity)
	require.NotEmpty(t, defaultIdentity)

	repo.RunGit("remote", "add", "origin", defaultIdentity)
	require.NoError(t, os.WriteFile(cfgPath, []byte(`
[experiments.partial_sec]
enabled = true
ratio = 0.5
workflows = ["review"]

[experiments.partial_sec.config.review]
default_panel = "with_sec"
`), 0o600))
	storedIdentity = expIdentity
	repoDetailStatus = http.StatusOK

	_, _, err = executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.NoError(t, err)
	require.Len(t, captured, 1)
	req2 := <-captured
	assert.Contains(t, req2.DiffContent, "+safe = False", "dirty capture must follow daemon's stored repo identity for experiment bucketing")

	// A daemon lookup error on /api/repos/detail must fail before diff capture
	// instead of silently bucketing with the local remote identity.
	repoDetailStatus = http.StatusInternalServerError
	_, _, err = executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.ErrorContains(t, err, "get repository")
	assert.Empty(t, captured)
	repoDetailStatus = http.StatusOK

	// When the stored identity buckets into the default (non-security) arm,
	// exclude_patterns must remain enforced.
	storedIdentity = defaultIdentity
	_, _, err = executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.ErrorContains(t, err, "the only changed file is excluded from review by exclude_patterns")

	// An active experiment that promotes an existing member of the selected
	// panel to review_type = "security" must also preserve excluded files.
	require.NoError(t, os.WriteFile(cfgPath, []byte(`
[experiments.promote_sec]
enabled = true
ratio = 1.0
workflows = ["review"]

[experiments.promote_sec.config.review.subagents.general]
review_type = "security"
`), 0o600))
	_, _, err = executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.NoError(t, err)
	require.Len(t, captured, 1)
	reqPromote := <-captured
	assert.Contains(t, reqPromote.DiffContent, "+safe = False")

	// Experiments defined solely in repository configuration (.roborev.toml)
	// must also be evaluated when global config defines no experiments.
	require.NoError(t, os.WriteFile(cfgPath, []byte(""), 0o600))
	repo.WriteFile(".roborev.toml", `
exclude_patterns = ["hide.py"]

[experiments.repo_only_sec]
enabled = true
ratio = 1.0
workflows = ["review"]

[experiments.repo_only_sec.config.review]
default_panel = "with_sec"

[review]
default_panel = "no_sec"

[review.subagents.general]
agent = "test"
review_type = "default"

[review.subagents.sec]
agent = "test"
review_type = "security"

[review.panels.with_sec]
members = ["general", "sec"]

[review.panels.no_sec]
members = ["general"]
`)
	_, _, err = executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.NoError(t, err)
	require.Len(t, captured, 1)
	req3 := <-captured
	assert.Contains(t, req3.DiffContent, "+safe = False", "repo-only experiment selecting security panel must include excluded files")
}

func TestReviewDirtyExcludedLocalKataFile(t *testing.T) {
	repo, _ := clitest.SetupTestEnvironment(t)
	repo.WriteFile("nested/.kata.local.toml", "[project]\n")
	_, _, err := executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.ErrorContains(t, err, "the only changed file is excluded")
}

func TestReviewDirtyStagedTrackedKataFile(t *testing.T) {
	repo, _ := clitest.SetupTestEnvironment(t)
	repo.CommitFile(".kata.local.toml", "[project]\n", "track local override")
	repo.WriteFile(".kata.local.toml", "[server]\n")
	repo.RunGit("add", ".kata.local.toml")
	repo.WriteFile(".kata.local.toml", "[project]\n")
	_, _, err := executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.ErrorContains(t, err, "no changes to review (diff is empty)")
}
