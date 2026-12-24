package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// tryBranchReview exercises tryBranchReviewForRef against the current
// checkout, the shape production used before batching pinned the planned
// branch and head.
func tryBranchReview(
	ctx context.Context, root, baseBranchOverride string,
) (string, bool) {
	current := gitrepo.CurrentBranch(ctx, root)
	return tryBranchReviewForRef(
		ctx, root, baseBranchOverride, "HEAD", current,
	)
}

func respondJSON(
	w http.ResponseWriter, status int, payload any,
) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(payload)
}

func executeReviewCmd(
	args ...string,
) (string, string, error) {
	var stdout, stderr bytes.Buffer

	cmd := reviewCmd()
	// Mirror main.go: the production root sets SilenceUsage in
	// PersistentPreRunE, which a standalone reviewCmd() bypasses.
	cmd.SilenceUsage = true
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func setupTestEnvironment(
	t *testing.T,
) (*TestGitRepo, *http.ServeMux) {
	t.Helper()
	mux := http.NewServeMux()
	daemonFromHandler(t, mux)
	return newTestGitRepo(t), mux
}

type capturedEnqueue struct {
	RepoPath  string `json:"repo_path"`
	GitRef    string `json:"git_ref"`
	Branch    string `json:"branch"`
	Reasoning string `json:"reasoning"`
}

type repoCommitSpec struct {
	path    string
	content string
	message string
}

func setupRepoWithCommits(
	t *testing.T, repo *TestGitRepo, commits ...repoCommitSpec,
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

func mockEnqueue(
	t *testing.T, mux *http.ServeMux,
) <-chan capturedEnqueue {
	t.Helper()
	ch := make(chan capturedEnqueue, 1)
	mux.HandleFunc("/api/enqueue", func(
		w http.ResponseWriter, r *http.Request,
	) {
		var req capturedEnqueue
		err := json.NewDecoder(r.Body).Decode(&req)
		assert.NoError(t, err, "decode enqueue request")
		select {
		case ch <- req:
		default:
			assert.Condition(t, func() bool {
				return false
			}, "mockEnqueue: unexpected extra enqueue request")
			http.Error(w, "duplicate request", http.StatusConflict)
			return
		}
		respondJSON(w, http.StatusCreated, storage.ReviewJob{
			ID: 1, GitRef: req.GitRef, Agent: "test",
		})
	})
	return ch
}

func mockEnqueueQueued(
	mux *http.ServeMux, gitRef string,
) {
	mux.HandleFunc("/api/enqueue", func(
		w http.ResponseWriter, r *http.Request,
	) {
		respondJSON(w, http.StatusCreated, storage.ReviewJob{
			ID: 1, GitRef: gitRef, Agent: "test",
			Status: "queued",
		})
	})
}

func handleJobsDone(
	w http.ResponseWriter, _ *http.Request, status storage.JobStatus,
) {
	job := storage.ReviewJob{
		ID: 1, GitRef: "abc123", Agent: "test",
		Status: status,
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"jobs": []storage.ReviewJob{job}, "has_more": false,
	})
}

func mockWaitableReview(
	t *testing.T, mux *http.ServeMux, output string, verdict int,
) {
	t.Helper()
	mockEnqueueQueued(mux, "abc123")
	mux.HandleFunc("/api/jobs", func(
		w http.ResponseWriter, r *http.Request,
	) {
		handleJobsDone(w, r, storage.JobStatusDone)
	})
	mux.HandleFunc("/api/review", func(
		w http.ResponseWriter, r *http.Request,
	) {
		respondJSON(w, http.StatusOK, storage.Review{
			ID: 1, JobID: 1, Agent: "test", Output: output,
			VerdictBool: new(verdict),
		})
	})
}

func TestReviewDirtyFileIsNotARef(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueue(t, mux)
	repo.CommitFile("dirty", "contents", "initial")
	_, _, err := executeReviewCmd("--repo", repo.Dir, "dirty", "--quiet")
	require.ErrorContains(t, err, "no such ref")
	assert.Empty(t, reqCh)
}

func TestReviewQualifiedBranchParent(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueue(t, mux)
	base := repo.CommitFile("file.txt", "base", "initial")
	repo.CheckoutNewBranch("clean")
	parent := repo.CommitFile("file.txt", "parent", "parent")
	repo.CommitFile("file.txt", "tip", "tip")
	repo.Run("checkout", "main")
	_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch=refs/heads/clean~1", "--base", "main", "--quiet")
	require.NoError(t, err)
	assert.Equal(t, base+".."+parent, (<-reqCh).GitRef)
}

func TestEnqueueCmdPositionalArg(t *testing.T) {
	t.Run("dirty names a commit", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)
		first := repo.CommitFile("file.txt", "first", "initial")
		repo.Run("branch", "dirty")
		second := repo.CommitFile("file.txt", "second", "advance HEAD")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "dirty", "--quiet")
		require.NoError(t, err)
		assert.Equal(t, first, (<-reqCh).GitRef)

		repo.Run("tag", "dirty")
		_, _, err = executeReviewCmd("--repo", repo.Dir, "dirty", "--quiet")
		require.NoError(t, err)
		assert.Equal(t, second, (<-reqCh).GitRef)
	})

	t.Run("positional arg overrides default HEAD", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)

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
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)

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
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)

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
		repo, mux := setupTestEnvironment(t)
		mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
			respondJSON(w, http.StatusOK, map[string]any{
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
		repo, mux := setupTestEnvironment(t)
		mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
			respondJSON(w, http.StatusOK, map[string]any{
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
	setupFastPolling(t)

	t.Run("passing review exits 0 with no output", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		repo.CommitFile("file.txt", "content", "initial commit")
		mockWaitableReview(t, mux, "No issues found.", 1)

		stdout, stderr, err := executeReviewCmd("--repo", repo.Dir, "--wait", "--quiet")

		require.NoError(t, err)
		assert.Empty(t, stdout)
		assert.Empty(t, stderr)
	})

	t.Run("failing review exits 1 with no output", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		repo.CommitFile("file.txt", "content", "initial commit")
		mockWaitableReview(t, mux,
			"Found 2 issues:\n1. Bug in foo.go\n2. Missing error handling",
			0,
		)

		stdout, stderr, err := executeReviewCmd("--repo", repo.Dir, "--wait", "--quiet")

		require.Error(t, err, "expected review command to fail in this case")
		var exitErr *exitError
		require.ErrorAs(t, err, &exitErr)
		require.Equal(t, 1, exitErr.code, "expected exit code 1")
		assert.Empty(t, stdout)
		assert.Empty(t, stderr)
	})

	t.Run("stored verdict overrides rendered review text", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		repo.CommitFile("file.txt", "content", "initial commit")
		mockWaitableReview(t, mux, "No issues found.", 0)

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--wait", "--quiet")

		var exitErr *exitError
		require.ErrorAs(t, err, &exitErr)
		assert.Equal(t, 1, exitErr.code)
	})
}

// A skipped review ran no agent and has no verdict. --wait reports the reason
// and exits zero: having nothing to review is not a failure.
func TestWaitForJobSkipped(t *testing.T) {
	setupFastPolling(t)
	repo, mux := setupTestEnvironment(t)
	setupRepoWithCommits(t, repo,
		repoCommitSpec{"file.txt", "content", "initial commit"},
	)
	mockEnqueueQueued(mux, "abc123")
	mux.HandleFunc("/api/jobs", func(w http.ResponseWriter, _ *http.Request) {
		respondJSON(w, http.StatusOK, map[string]any{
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
	setupFastPolling(t)

	t.Run("unknown status exceeds max retries", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		setupRepoWithCommits(t, repo,
			repoCommitSpec{"file.txt", "content", "initial commit"},
		)

		callCount := 0
		mockEnqueueQueued(mux, "abc123")
		mux.HandleFunc("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			callCount++
			handleJobsDone(w, r, storage.JobStatus("future_status"))
		})

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--wait", "--quiet")

		require.ErrorContains(t, err, "unknown status")
		require.ErrorContains(t, err, "daemon may be newer than CLI")

		assert.Equal(t, 10, callCount)
	})

	t.Run("counter resets on known status", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		setupRepoWithCommits(t, repo,
			repoCommitSpec{"file.txt", "content", "initial commit"},
		)

		poller := &mockJobPoller{}

		mockEnqueueQueued(mux, "abc123")
		mux.HandleFunc("/api/jobs", poller.HandleJobs)
		mux.HandleFunc("/api/review", func(w http.ResponseWriter, r *http.Request) {
			respondJSON(w, http.StatusOK, storage.Review{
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
	handleJobsDone(w, r, storage.JobStatus(status))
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
		{"since with base", []string{"--since", "HEAD", "--base", "main"}, baseRequiresBranch},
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
			repo, _ := setupTestEnvironment(t)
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
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)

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
		repo, _ := setupTestEnvironment(t)
		repo.CommitFile("file.txt", "content", "initial")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--since", "nonexistent123", "--quiet")
		require.ErrorContains(t, err, "invalid --since commit")
	})

	t.Run("since with no commits ahead fails", func(t *testing.T) {
		repo, _ := setupTestEnvironment(t)
		repo.CommitFile("file.txt", "content", "initial")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--since", "HEAD", "--quiet")
		require.ErrorContains(t, err, "no commits since")
	})
}

func TestReviewBranchFlag(t *testing.T) {
	t.Run("default and explicit bases prefer a branch over a tag", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)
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
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)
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

	t.Run("local branch name begins with refs/heads", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)
		repo.CommitFile("file.txt", "initial", "initial")
		repo.CheckoutNewBranch("refs/heads/topic")
		base := repo.CommitFile("file.txt", "common", "common")
		repo.Run("branch", "baseline")
		repo.SetBranchConfig("refs/heads/topic", "base", "baseline")
		tip := repo.CommitFile("file.txt", "tip", "tip")
		repo.Run("checkout", "main")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch=refs/heads/refs/heads/topic", "--quiet")
		require.NoError(t, err)
		req := <-reqCh
		assert.Equal(t, base+".."+tip, req.GitRef)
		assert.Equal(t, "refs/heads/topic", req.Branch)
	})

	t.Run("search revisions and remote refs with tracing", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)
		base := repo.CommitFile("file.txt", "base", "initial")
		repo.CheckoutNewBranch("feature")
		tip := repo.CommitFile("file.txt", "tip", "fix parser")
		repo.SetRef("refs/remotes/origin/topic", tip)
		repo.Run("config", "trace2.normalTarget", "2")

		for _, name := range []string{":/fix parser", "origin/topic"} {
			_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch="+name, "--base", "main", "--quiet")
			require.NoError(t, err)
			assert.Equal(t, base+".."+tip, (<-reqCh).GitRef)
		}
	})

	t.Run("ambiguous nonlocal name requires a full ref", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)
		base := repo.CommitFile("file.txt", "base", "initial")
		repo.CheckoutNewBranch("feature")
		tip := repo.CommitFile("file.txt", "tip", "tip")
		repo.SetRef("refs/remotes/origin/topic", tip)
		repo.SetRef("refs/tags/origin/topic", base)

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch=origin/topic", "--base", "main", "--quiet")
		require.ErrorContains(t, err, "specify a full ref")
		assert.Empty(t, reqCh)
	})

	t.Run("branch on default branch fails", func(t *testing.T) {
		repo, _ := setupTestEnvironment(t)

		repo.CommitFile("file.txt", "content", "initial")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--quiet")
		require.ErrorContains(t, err, "already on main")
	})

	t.Run("branch with no commits fails", func(t *testing.T) {
		repo, _ := setupTestEnvironment(t)

		repo.CommitFile("file.txt", "content", "initial")
		repo.CheckoutNewBranch("feature")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--quiet")
		require.ErrorContains(t, err, "no commits on branch")
	})

	t.Run("branch review succeeds with commits", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)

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
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)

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
		runGitForCommit(t, targetRoot, "commit", "--allow-empty", "-m", "feature commit")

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
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)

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
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)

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
	newFeatureRepo := func(t *testing.T, remote, merge string) (*TestGitRepo, *http.ServeMux, string) {
		t.Helper()
		repo, mux := setupTestEnvironment(t)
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
		reqCh := mockEnqueue(t, mux)
		worktree := filepath.Join(t.TempDir(), "checkout")
		repo.Run("checkout", "main")
		repo.Run("worktree", "add", worktree, "feature")

		_, _, err := executeReviewCmd("--repo", worktree, "--branch", "--quiet")
		require.NoError(t, err)
		assert.Equal(t, mainSHA+"..HEAD", (<-reqCh).GitRef)
	})

	t.Run("missing feature counterpart falls back to default branch", func(t *testing.T) {
		repo, mux, mainSHA := newFeatureRepo(t, "origin", "refs/heads/feature")
		reqCh := mockEnqueue(t, mux)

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
		reqCh := mockEnqueue(t, mux)
		developSHA := repo.Run("rev-parse", "HEAD")
		repo.SetRef("refs/remotes/origin/develop", developSHA)
		repo.Run("commit", "--allow-empty", "-m", "second feature commit")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--base", "origin/develop", "--quiet")
		require.NoError(t, err)
		assert.Equal(t, developSHA+"..HEAD", (<-reqCh).GitRef)
	})

	t.Run("configured base overrides missing PR upstream", func(t *testing.T) {
		repo, mux, _ := newFeatureRepo(t, "origin", "refs/pull/123/head")
		reqCh := mockEnqueue(t, mux)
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
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)

		repo.CommitFile("file.txt", "content", "initial")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--fast", "--quiet")
		require.NoError(t, err)

		req := <-reqCh
		assert.Equal(t, "fast", req.Reasoning)
	})

	t.Run("explicit reasoning takes precedence over fast", func(t *testing.T) {
		repo, mux := setupTestEnvironment(t)
		reqCh := mockEnqueue(t, mux)

		repo.CommitFile("file.txt", "content", "initial")

		_, _, err := executeReviewCmd("--repo", repo.Dir, "--fast", "--reasoning", "thorough", "--quiet")
		require.NoError(t, err)

		req := <-reqCh
		assert.Equal(t, "thorough", req.Reasoning)
	})
}

func TestReviewInclusiveEndpoints(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueue(t, mux)
	first := repo.CommitFile("one", "one", "first")
	second := repo.CommitFile("two", "two", "second")
	third := repo.CommitFile("three", "three", "third")

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"HEAD~2", "HEAD"}, first + "^.." + third},
		{[]string{"HEAD~1", "HEAD"}, first + ".." + third},
		{[]string{"HEAD", "HEAD"}, second + ".." + third},
		{[]string{"HEAD~1..HEAD"}, second + ".." + third},
	} {
		_, _, err := executeReviewCmd(append([]string{"--repo", repo.Dir, "--quiet"}, tc.args...)...)
		require.NoError(t, err)
		assert.Equal(t, tc.want, (<-reqCh).GitRef)
	}
}

func TestReviewSiblingCommits(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	reqCh := mockEnqueue(t, mux)
	repo.CommitFile("base", "base", "base")
	left := repo.CommitFile("left", "left", "left")
	repo.Run("checkout", "-b", "right", "HEAD~1")
	right := repo.CommitFile("right", "right", "right")

	_, _, err := executeReviewCmd("--repo", repo.Dir, "--quiet", left, right)
	require.ErrorContains(t, err, "is not an ancestor")
	_, _, err = executeReviewCmd("--repo", repo.Dir, "--quiet", left+".."+right)
	require.NoError(t, err)
	assert.Equal(t, left+".."+right, (<-reqCh).GitRef)
}

func TestReviewRebaseValidation(t *testing.T) {
	repo := newTestGitRepo(t)
	require.NoError(t, os.Mkdir(filepath.Join(repo.Dir, ".git", "rebase-merge"), 0o755))
	for _, args := range [][]string{{"--since="}, {"--dirty", "HEAD"}, {"a", "b", "c"}, {"--sha="}, {""}} {
		_, _, err := executeReviewCmd(append([]string{"--repo", repo.Dir}, args...)...)
		require.Error(t, err, "%q", args)
	}
	out, _, err := executeReviewCmd("--repo", repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, out, "Skipping: rebase in progress")
}

func TestReviewInvalidArgsNoSideEffects(t *testing.T) {
	repo, mux := setupTestEnvironment(t)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		assert.Condition(t, func() bool {
			return false
		}, "unexpected request %s %s", r.Method, r.URL.Path)
	})

	hooksDir := filepath.Join(repo.Dir, ".git", "hooks")

	repo.CommitFile("one", "one", "first")
	repo.CommitFile("two", "two", "second")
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
		{[]string{"HEAD..HEAD~1"}, "no commits in range HEAD..HEAD~1"},
		{[]string{"--sha=HEAD..HEAD~1"}, "no commits in range HEAD..HEAD~1"},
		{[]string{"HEAD", "HEAD~1"}, "HEAD is not an ancestor of HEAD~1"},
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
}

func writeRoborevConfig(t *testing.T, repo *TestGitRepo, content string) {
	t.Helper()
	err := os.WriteFile(
		filepath.Join(repo.Dir, ".roborev.toml"),
		[]byte(content), 0o644,
	)
	require.NoError(t, err, "write .roborev.toml: %v")
}

func TestTryBranchReview(t *testing.T) {
	t.Run("returns false when no config", func(t *testing.T) {
		repo := newTestGitRepo(t)

		_, ok := tryBranchReview(t.Context(), repo.Dir, "")
		assert.False(t, ok)
	})

	t.Run("returns false when config is commit", func(t *testing.T) {
		repo := newTestGitRepo(t)
		writeRoborevConfig(t, repo, `post_commit_review = "commit"`)

		_, ok := tryBranchReview(t.Context(), repo.Dir, "")
		assert.False(t, ok)
	})

	t.Run("returns merge-base range when config is branch", func(t *testing.T) {
		repo := newTestGitRepo(t)
		mainSHA := repo.CommitFile("file.txt", "content", "initial")
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("feature.txt", "feature", "feature commit")
		writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Dir, "")
		require.True(t, ok, "expected true with branch config")

		assert.Contains(t, ref, mainSHA)
		assert.True(t, strings.HasSuffix(ref, "..HEAD"))
	})

	t.Run("covers multiple commits on feature branch", func(t *testing.T) {
		repo := newTestGitRepo(t)
		mainSHA := repo.CommitFile("file.txt", "content", "initial")
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("a.txt", "a", "first feature commit")
		repo.CommitFile("b.txt", "b", "second feature commit")
		repo.CommitFile("c.txt", "c", "third feature commit")
		writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Dir, "")
		require.True(t, ok, "expected true")

		want := mainSHA + "..HEAD"
		assert.Equal(t, want, ref)
	})

	t.Run("returns false on base branch", func(t *testing.T) {
		repo := newTestGitRepo(t)
		repo.CommitFile("file.txt", "content", "initial")
		writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

		_, ok := tryBranchReview(t.Context(), repo.Dir, "")
		assert.False(t, ok)
	})

	t.Run("uses baseBranch override", func(t *testing.T) {
		repo := newTestGitRepo(t)
		repo.SetHeadBranch("develop")
		repo.CommitFile("file.txt", "content", "initial")
		repo.Run("tag", "develop")
		developSHA := repo.CommitFile("file.txt", "updated", "update develop")
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("feature.txt", "feature", "feature commit")
		writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Dir, "develop")
		require.True(t, ok, "expected true with baseBranch override")

		want := developSHA + "..HEAD"
		assert.Equal(t, want, ref)
	})

	t.Run("uses branch base before url upstream", func(t *testing.T) {
		repo := newTestGitRepo(t)
		mainSHA := repo.CommitFile("file.txt", "content", "initial")
		repo.CheckoutNewBranch("feature")
		repo.SetBranchConfig("feature", "remote", "https://example.com/fork.git")
		repo.SetBranchConfig("feature", "merge", "refs/heads/feature")
		repo.SetBranchConfig("feature", "base", "main")
		repo.CommitFile("feature.txt", "feature", "feature commit")
		writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Dir, "")
		require.True(t, ok, "expected branch base config to enable branch review")
		assert.Equal(t, mainSHA+"..HEAD", ref)
	})

	t.Run("uses pushed branch config with immutable head", func(t *testing.T) {
		repo := newTestGitRepo(t)
		repo.CommitFile("main.txt", "main", "main")
		repo.CheckoutNewBranch("develop")
		developHead := repo.CommitFile("develop.txt", "develop", "develop")
		repo.CheckoutNewBranch("feature")
		pushedHead := repo.CommitFile("feature.txt", "feature", "feature")
		repo.SetBranchConfig("feature", "base", "develop")
		repo.Run("checkout", "main")
		writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

		ref, ok := tryBranchReviewForRef(
			t.Context(), repo.Dir, "", pushedHead, "feature",
		)

		require.True(t, ok)
		assert.Equal(t, developHead+".."+pushedHead, ref)
	})

	t.Run("returns false on detached HEAD", func(t *testing.T) {
		repo := newTestGitRepo(t)
		sha := repo.CommitFile("file.txt", "content", "initial")
		repo.DetachHead(sha)
		writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

		_, ok := tryBranchReview(t.Context(), repo.Dir, "")
		assert.False(t, ok)
	})

	t.Run("allows feature branch tracking its own remote counterpart", func(t *testing.T) {
		// Regression: using @{upstream} as base for a feature tracking
		// origin/feature would skip already-pushed feature commits, which
		// contradicts "--branch reviews all commits since trunk". With
		// UpstreamIsTrunk gating, origin/feature (not trunk-named) is
		// rejected and the review falls back to the repository's default
		// branch for the merge base.
		repo := newTestGitRepo(t)
		mainSHA := repo.CommitFile("file.txt", "content", "initial")
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", mainSHA)
		repo.SetRemoteHead("origin", "main")
		repo.CheckoutNewBranch("feature")
		firstFeatureSHA := repo.CommitFile("first.txt", "first", "first feature commit")
		repo.SetRef("refs/remotes/origin/feature", firstFeatureSHA)
		repo.SetBranchConfig("feature", "remote", "origin")
		repo.SetBranchConfig("feature", "merge", "refs/heads/feature")
		repo.CommitFile("second.txt", "second", "unpushed commit")
		writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Dir, "")
		require.True(t, ok, "feature tracking origin/feature with unpushed commits must still enqueue a review")
		// Merge-base range runs from origin/main (trunk), covering BOTH the
		// pushed and unpushed feature commits — the documented --branch
		// semantic. Using @{u}=origin/feature would have skipped the pushed
		// one.
		assert.Equal(t, mainSHA+"..HEAD", ref)
	})

	t.Run("skips when upstream is configured but unresolvable", func(t *testing.T) {
		// Regression: when @{upstream} is configured but the remote-tracking
		// ref has not been fetched, tryBranchReview must skip rather than
		// silently fall back to origin/main or local main — that fallback
		// would enqueue a review against the wrong commit range in fork
		// workflows.
		repo := newTestGitRepo(t)
		repo.CommitFile("file.txt", "content", "initial")
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("feature.txt", "feature", "feature commit")
		// Configure tracking against an upstream that never resolves locally.
		repo.SetBranchConfig("feature", "remote", "upstream")
		repo.SetBranchConfig("feature", "merge", "refs/heads/main")
		writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Dir, "")
		assert.False(t, ok, "must skip when upstream is configured but missing")
		assert.Empty(t, ref)
	})

	t.Run("blocks local main tracking non-origin upstream", func(t *testing.T) {
		// Regression: LocalBranchName only stripped "origin/", so
		// current="main" vs base="upstream/main" missed the guardrail
		// and produced a branch review on the base branch itself.
		repo := newTestGitRepo(t)
		mainSHA := repo.CommitFile("file.txt", "content", "initial")
		repo.AddRemote("upstream", "/dev/null")
		repo.SetRef("refs/remotes/upstream/main", mainSHA)
		repo.SetBranchConfig("main", "remote", "upstream")
		repo.SetBranchConfig("main", "merge", "refs/heads/main")
		writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

		_, ok := tryBranchReview(t.Context(), repo.Dir, "")
		assert.False(t, ok, "local main tracking upstream/main must be treated as base branch")
	})

	t.Run("uses origin counterpart when local base is stale ancestor", func(t *testing.T) {
		// Mirrors the rebase-onto-origin/main scenario for the post-commit
		// hook path (tryBranchReview): branch.<feature>.base = main with a
		// stale local main must resolve to origin/main, not the rewound
		// pointer, so the hook enqueues only the real branch commits.
		repo := newTestGitRepo(t)
		staleMainSHA := repo.CommitFile("base.txt", "base", "initial")
		freshOriginSHA := repo.CommitFile("trunk.txt", "t", "trunk advance")
		repo.SetRef("refs/heads/main", staleMainSHA)
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", freshOriginSHA)
		repo.CheckoutNewBranch("feature", freshOriginSHA)
		repo.CommitFile("feature.txt", "f", "feature commit")
		repo.SetBranchConfig("feature", "base", "main")
		writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Dir, "")
		require.True(t, ok, "expected branch review with stale local main")
		assert.Equal(t, freshOriginSHA+"..HEAD", ref,
			"range must start at origin/main, not stale local main")
	})

	t.Run("prefers branch upstream over default branch", func(t *testing.T) {
		// Reproduces the "single commit past upstream" bug: when the default
		// branch (e.g., origin/main) lags behind the tip the branch actually
		// diverged from (e.g., upstream/main), the review must use the
		// upstream tracking ref, not the default branch, so already-merged
		// commits are not re-reviewed.
		repo := newTestGitRepo(t)
		staleOriginSHA := repo.CommitFile("file.txt", "u1", "upstream c1")
		repo.CommitFile("file.txt", "u1\nu2", "upstream c2")
		upstreamSHA := repo.CommitFile("file.txt", "u1\nu2\nu3", "upstream c3")
		repo.AddRemote("upstream", "/dev/null")
		repo.SetRef("refs/remotes/upstream/main", upstreamSHA)

		// Simulate origin lagging behind upstream by 2 commits.
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", staleOriginSHA)
		repo.SetRemoteHead("origin", "main")

		repo.CheckoutNewBranch("feature", upstreamSHA)
		repo.SetBranchConfig("feature", "remote", "upstream")
		repo.SetBranchConfig("feature", "merge", "refs/heads/main")
		repo.CommitFile("feature.txt", "only-new-commit", "feature commit")
		writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

		ref, ok := tryBranchReview(t.Context(), repo.Dir, "")
		require.True(t, ok, "expected branch review to run")

		want := upstreamSHA + "..HEAD"
		assert.Equal(t, want, ref,
			"review must compare against upstream/main, not origin/main")
	})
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
			repo, mux := setupTestEnvironment(t)
			reqCh := mockEnqueue(t, mux)

			repo.CommitFile("file.txt", "content", "initial")
			repo.CheckoutNewBranch("feature")
			repo.CommitFile("feature.txt", "feature", "feature commit")
			writeRoborevConfig(t, repo, `post_commit_review = "branch"`)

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

func TestReviewDirtySubmitsLargeDiff(t *testing.T) {
	repo, mux := setupTestEnvironment(t)
	repo.CommitFile("large.txt", "initial\n", "initial")
	content := strings.Repeat("added line\n", 40000) + "final finding line\n"
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "large.txt"), []byte(content), 0o600))
	var received string
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			DiffContent string `json:"diff_content"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		received = req.DiffContent
		respondJSON(w, http.StatusCreated, storage.ReviewJob{ID: 1, GitRef: "dirty", Agent: "test", Status: "queued"})
	})
	_, _, err := executeReviewCmd("--repo", repo.Dir, "--dirty", "--agent", "test")
	require.NoError(t, err)
	assert.Contains(t, received, "+final finding line\n")
	assert.Greater(t, len(received), 200*1024)
}

func TestReviewDirtyExcludedFiles(t *testing.T) {
	repo, _ := setupTestEnvironment(t)
	repo.CommitFile(".roborev.toml", "exclude_patterns = [\"gen/\"]\n", "exclude generated files")
	repo.CommitFile("gen/a.py", "initial\n", "initial")
	repo.WriteFile("gen/a.py", "changed\n")
	_, _, err := executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.ErrorContains(t, err, "the only changed file is excluded from review by exclude_patterns")
}

func TestReviewDirtyExcludedLocalKataFile(t *testing.T) {
	repo, _ := setupTestEnvironment(t)
	repo.WriteFile("nested/.kata.local.toml", "[project]\n")
	_, _, err := executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.ErrorContains(t, err, "the only changed file is excluded")
}

func TestReviewDirtyStagedTrackedKataFile(t *testing.T) {
	repo, _ := setupTestEnvironment(t)
	repo.CommitFile(".kata.local.toml", "[project]\n", "track local override")
	repo.WriteFile(".kata.local.toml", "[server]\n")
	repo.RunGit("add", ".kata.local.toml")
	repo.WriteFile(".kata.local.toml", "[project]\n")
	_, _, err := executeReviewCmd("--repo", repo.Dir, "--dirty")
	require.ErrorContains(t, err, "no changes to review (diff is empty)")
}

func TestReviewEmptyBase(t *testing.T) {
	repo, _ := setupTestEnvironment(t)
	repo.CommitFile("one", "one", "first")
	_, _, err := executeReviewCmd("--repo", repo.Dir, "--branch", "--base=")
	require.ErrorContains(t, err, "--base requires a branch name")
}
