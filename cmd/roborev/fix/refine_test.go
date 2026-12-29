package fix

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/autofix"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

var _ daemonapi.Client = (*mockDaemonClient)(nil)

type mockDaemonClient struct {
	reviews   map[string]*storage.Review
	jobs      map[int64]*storage.ReviewJob
	responses map[int64][]storage.Response

	closedJobIDs    []int64
	addedComments   []addedComment
	enqueuedReviews []enqueuedReview

	nextReviewID int64
	listedJobs   []storage.ReviewJob
	byID         map[int64]*storage.Review

	markClosedErr error
	getReviewErr  error
}

type addedComment struct {
	JobID     int64
	Commenter string
	Comment   string
}

type enqueuedReview struct {
	RepoPath  string
	GitRef    string
	AgentName string
}

func newMockDaemonClient() *mockDaemonClient {
	return &mockDaemonClient{
		byID:      make(map[int64]*storage.Review),
		reviews:   make(map[string]*storage.Review),
		jobs:      make(map[int64]*storage.ReviewJob),
		responses: make(map[int64][]storage.Response),
	}
}

func (m *mockDaemonClient) GetReviewBySHA(_ context.Context, _ string, sha string) (*storage.Review, error) {
	if m.getReviewErr != nil {
		return nil, m.getReviewErr
	}
	review, ok := m.reviews[sha]
	if !ok {
		return nil, nil
	}
	return review, nil
}

func (m *mockDaemonClient) GetReviewByJobID(_ context.Context, jobID int64) (*storage.Review, error) {
	if m.getReviewErr != nil {
		return nil, m.getReviewErr
	}
	if review := m.byID[jobID]; review != nil {
		return review, nil
	}
	job, ok := m.jobs[jobID]
	if !ok {
		return nil, nil
	}
	return m.reviews[job.GitRef], nil
}

func (m *mockDaemonClient) MarkReviewClosed(_ context.Context, jobID int64) error {
	if m.markClosedErr != nil {
		return m.markClosedErr
	}
	m.closedJobIDs = append(m.closedJobIDs, jobID)
	return nil
}

func (m *mockDaemonClient) AddComment(_ context.Context, jobID int64, commenter, comment string) error {
	m.addedComments = append(m.addedComments, addedComment{jobID, commenter, comment})
	return nil
}

func (m *mockDaemonClient) EnqueueReview(_ context.Context, repoPath, gitRef, agentName string) (int64, error) {
	m.enqueuedReviews = append(m.enqueuedReviews, enqueuedReview{repoPath, gitRef, agentName})
	return int64(len(m.enqueuedReviews)), nil
}

func (m *mockDaemonClient) WaitForReview(_ context.Context, jobID int64) (*storage.Review, error) {
	job, ok := m.jobs[jobID]
	if !ok {
		return nil, nil
	}
	return m.reviews[job.GitRef], nil
}

func (m *mockDaemonClient) FindJobForCommit(ctx context.Context, repoPath, sha string) (*storage.ReviewJob, error) {
	for _, job := range m.jobs {
		if job.GitRef == sha {
			return job, nil
		}
	}
	return nil, nil
}

func (m *mockDaemonClient) FindPendingJobForRef(ctx context.Context, repoPath, gitRef string) (*storage.ReviewJob, error) {
	for _, job := range m.jobs {
		if job.GitRef == gitRef {
			if job.Status == storage.JobStatusQueued || job.Status == storage.JobStatusRunning {
				return job, nil
			}
		}
	}
	return nil, nil
}

func (m *mockDaemonClient) FindPostCommitRangeReviewForHead(context.Context, string, string, string) (*storage.ReviewJob, error) {
	return nil, nil
}

func (m *mockDaemonClient) GetCommentsForJob(ctx context.Context, jobID int64) ([]storage.Response, error) {
	return m.responses[jobID], nil
}

func (m *mockDaemonClient) Remap(_ context.Context, req daemonapi.RemapRequest) (*daemonapi.RemapResult, error) {
	return &daemonapi.RemapResult{}, nil
}

func (m *mockDaemonClient) WithReview(sha string, jobID int64, output string, closed bool) *mockDaemonClient {
	m.nextReviewID++
	m.reviews[sha] = &storage.Review{
		VerdictBool: testutil.ReviewFixtureVerdict(output),
		ID:          m.nextReviewID,
		JobID:       jobID,
		Output:      output,
		Closed:      closed,
	}
	m.byID[jobID] = m.reviews[sha]
	m.listedJobs = append(m.listedJobs, storage.ReviewJob{ID: jobID, GitRef: sha, JobType: storage.JobTypeReview, Status: storage.JobStatusDone})
	return m
}

func (m *mockDaemonClient) WithJob(id int64, gitRef string, status storage.JobStatus) *mockDaemonClient {
	m.jobs[id] = &storage.ReviewJob{
		ID:     id,
		GitRef: gitRef,
		Status: status,
	}
	return m
}

func TestSelectRefineAgentUnavailableWithoutBackupFails(t *testing.T) {
	t.Setenv("PATH", "")

	_, err := selectRefineAgent("", nil, "codex", agent.ReasoningFast, "")
	require.ErrorContains(t, err, "no configured agent available")
}

func TestResolveAllowUnsafeAgents(t *testing.T) {
	enabled := &config.Config{AllowUnsafeAgents: new(true)}
	disabled := &config.Config{AllowUnsafeAgents: new(false)}

	tests := []struct {
		name        string
		flag        bool
		flagChanged bool
		cfg         *config.Config
		expected    bool
	}{
		{"config enabled, flag not changed - uses config", false, false, enabled, true},
		{"config disabled, flag not changed - honors config", false, false, disabled, false},
		{"flag explicitly enabled - uses flag over config", true, true, disabled, true},
		{"flag explicitly disabled - uses flag over config", false, true, enabled, false},
		{"nil config, flag not changed - defaults to true", false, false, nil, true},
		{"nil config, flag explicitly enabled - uses flag", true, true, nil, true},
		{"config not set (nil pointer), flag not changed - defaults to true", false, false, &config.Config{}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := resolveAllowUnsafeAgents(tc.flag, tc.flagChanged, tc.cfg)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestSelectRefineAgentCodexUsesRequestedReasoning(t *testing.T) {
	t.Cleanup(testutil.MockExecutable(t, "codex", 0))

	selected, err := selectRefineAgent("", nil, "codex", agent.ReasoningFast, "")
	require.NoError(t, err, "selectRefineAgent failed: %v")

	codexAgent, ok := selected.(*agent.CodexAgent)
	assert.True(t, ok)
	assert.Equal(t, agent.ReasoningFast, codexAgent.Reasoning)
}

func TestSelectRefineAgentNamedACPConfigUsesACPResolution(t *testing.T) {
	t.Cleanup(testutil.MockExecutable(t, "codex", 0))
	t.Cleanup(testutil.MockExecutable(t, "acp-agent", 0))

	cfg := &config.Config{ACP: config.ACPAgentConfigs{
		"codex-acp": {
			Command: "acp-agent",
		},
	}}

	selected, err := selectRefineAgent("", cfg, "acp.codex-acp", agent.ReasoningFast, "")
	require.NoError(t, err, "selectRefineAgent failed: %v")

	acpAgent, ok := selected.(*agent.ACPAgent)
	assert.True(t, ok)
	assert.Equal(t, "acp.codex-acp", acpAgent.Name())
	assert.Equal(t, "acp-agent", acpAgent.CommandName())
}

func TestSelectRefineAgentBackupUsesRequestedReasoning(t *testing.T) {
	t.Cleanup(testutil.MockExecutableIsolated(t, "codex", 0))

	selected, err := selectRefineAgent("", nil, "gemini", agent.ReasoningThorough, "codex")
	require.NoError(t, err, "selectRefineAgent failed: %v")

	codexAgent, ok := selected.(*agent.CodexAgent)
	assert.True(t, ok)
	assert.Equal(t, agent.ReasoningThorough, codexAgent.Reasoning)
}

func TestFindFailedReviewForBranch(t *testing.T) {
	tests := []struct {
		name          string
		setup         func(*mockDaemonClient)
		commits       []string
		skip          map[int64]bool
		wantJobID     int64
		wantErrs      []string
		wantClosedIDs []int64
	}{
		{
			name: "only default-branch failures match by range endpoint",
			setup: func(c *mockDaemonClient) {
				c.WithReview("base..head", 100, "High: local range", false).
					WithReview("base..head", 200, "High: pull request", false).
					WithReview("base..head", 300, "High: default branch", false).
					WithReview("base..head", 400, "No issues found.", false)
				c.listedJobs[1].Source = storage.JobSourceCI
				c.listedJobs[2].Source = storage.JobSourceCIBranch
				c.listedJobs[2].Verdict = new("F")
				c.listedJobs[2].Branch = "main"
			},
			commits:   []string{"head"},
			wantJobID: 300,
		},
		{
			name: "oldest first",
			setup: func(c *mockDaemonClient) {
				c.WithReview("oldest123", 100, "No issues found.", false).
					WithReview("middle456", 200, "Verdict: FAIL\n\nFound a bug in the code.", false).
					WithReview("newest789", 300, "Verdict: FAIL\n\nSecurity vulnerability detected.", false)
			},
			commits:       []string{"oldest123", "middle456", "newest789"},
			wantJobID:     200,
			wantClosedIDs: []int64{100},
		},
		{
			name: "stored verdict overrides rendered review text",
			setup: func(c *mockDaemonClient) {
				c.WithReview("commit1", 100, "No issues found.", false)
				c.reviews["commit1"].VerdictBool = new(0)
			},
			commits:   []string{"commit1"},
			wantJobID: 100,
		},
		{
			name: "skips closed",
			setup: func(c *mockDaemonClient) {
				c.WithReview("commit1", 100, "Verdict: FAIL\n\nBug found.", false).
					WithReview("commit2", 200, "Verdict: FAIL\n\nAnother bug.", true).
					WithReview("commit3", 300, "Verdict: FAIL\n\nMore issues.", false)
			},
			commits:   []string{"commit1", "commit2", "commit3"},
			wantJobID: 100,
		},
		{
			name: "oldest unskipped failure on the same commit",
			setup: func(c *mockDaemonClient) {
				c.WithReview("commit1", 100, "High: first bug", false).
					WithReview("commit1", 200, "High: second bug", false).
					WithReview("commit1", 300, "High: third bug", false)
			},
			commits:   []string{"commit1"},
			skip:      map[int64]bool{1: true},
			wantJobID: 200,
		},
		{
			name: "skips given up reviews",
			setup: func(c *mockDaemonClient) {
				c.WithReview("commit1", 100, "Verdict: FAIL\n\nBug found.", false).
					WithReview("commit2", 200, "Verdict: FAIL\n\nAnother bug.", false).
					WithReview("commit3", 300, "No issues found.", false)
			},
			commits:   []string{"commit1", "commit2", "commit3"},
			skip:      map[int64]bool{1: true},
			wantJobID: 200,
		},
		{
			name: "all skipped returns nil",
			setup: func(c *mockDaemonClient) {
				c.WithReview("commit1", 100, "Verdict: FAIL\n\nBug found.", false).
					WithReview("commit2", 200, "Verdict: FAIL\n\nAnother.", false)
			},
			commits:   []string{"commit1", "commit2"},
			skip:      map[int64]bool{1: true, 2: true},
			wantJobID: 0,
		},
		{
			name: "all pass",
			setup: func(c *mockDaemonClient) {
				c.WithReview("commit1", 100, "No issues found.", false).
					WithReview("commit2", 200, "No findings.", false)
			},
			commits:       []string{"commit1", "commit2"},
			wantJobID:     0,
			wantClosedIDs: []int64{100, 200},
		},
		{
			name:      "no reviews",
			setup:     func(c *mockDaemonClient) {},
			commits:   []string{"unreviewed1", "unreviewed2"},
			wantJobID: 0,
		},
		{
			name: "does not mark already closed",
			setup: func(c *mockDaemonClient) {
				c.WithReview("commit1", 100, "No issues found.", true).
					WithReview("commit2", 200, "Verdict: FAIL\n\nBug found.", false)
			},
			commits:   []string{"commit1", "commit2"},
			wantJobID: 200,
		},
		{
			name: "mixed scenario",
			setup: func(c *mockDaemonClient) {
				c.WithReview("commit1", 100, "No issues found.", false).
					WithReview("commit2", 200, "No issues.", true).
					WithReview("commit3", 300, "Verdict: FAIL\n\nBug found.", true).
					WithReview("commit4", 400, "No findings detected.", false).
					WithReview("commit5", 500, "Verdict: FAIL\n\nCritical error.", false)
			},
			commits:       []string{"commit1", "commit2", "commit3", "commit4", "commit5"},
			wantJobID:     500,
			wantClosedIDs: []int64{100, 400},
		},
		{
			name: "stops at first failure",
			setup: func(c *mockDaemonClient) {
				c.WithReview("commit1", 100, "Verdict: FAIL\n\nBug found.", false).
					WithReview("commit2", 200, "No issues found.", false).
					WithReview("commit3", 300, "Verdict: FAIL\n\nAnother bug.", false)
			},
			commits:   []string{"commit1", "commit2", "commit3"},
			wantJobID: 100,
		},
		{
			name: "mark closed error",
			setup: func(c *mockDaemonClient) {
				c.WithReview("commit1", 100, "No issues found.", false)
				c.markClosedErr = fmt.Errorf("daemon connection failed")
			},
			commits:  []string{"commit1"},
			wantErrs: []string{"closing review (job 100)"},
		},
		{
			name: "get review by job ID error",
			setup: func(c *mockDaemonClient) {
				c.WithReview("commit1", 100, "No issues found.", false)
				c.getReviewErr = fmt.Errorf("daemon connection failed")
			},
			commits:  []string{"commit1", "commit2"},
			wantErrs: []string{"fetching review", "commit1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newMockDaemonClient()
			tt.setup(client)
			slices.Reverse(client.listedJobs)
			clitest.NewMockDaemonBuilder(t).WithJobs(client.listedJobs).Build()

			repo := clitest.NewPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			repo.Run("branch", "-M", "main")
			repo.Run("tag", "head")

			found, err := findFailedReviewForBranch(t.Context(), client, repo.Dir, tt.commits, tt.skip)

			if len(tt.wantErrs) > 0 {
				require.Error(t, err)
				for _, wantErr := range tt.wantErrs {
					require.Contains(t, err.Error(), wantErr, "expected error containing %q, got: %v", wantErr, err)
				}
				require.Nil(t, found)
				return
			}

			require.NoError(t, err, "findFailedReviewForBranch failed: %v")

			if tt.wantJobID == 0 {
				assert.Nil(t, found)
			} else {
				assert.NotNil(t, found)
				assert.Equal(t, tt.wantJobID, found.JobID)
			}

			assert.ElementsMatch(t, tt.wantClosedIDs, client.closedJobIDs)
		})
	}
}

func TestFindPendingJobForBranch(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(*mockDaemonClient)
		commits   []string
		wantJobID int64
	}{
		{
			name: "finds running job",
			setup: func(c *mockDaemonClient) {
				c.WithJob(100, "commit1", storage.JobStatusDone).
					WithJob(200, "commit2", storage.JobStatusRunning)
			},
			commits:   []string{"commit1", "commit2"},
			wantJobID: 200,
		},
		{
			name: "finds queued job",
			setup: func(c *mockDaemonClient) {
				c.WithJob(100, "commit1", storage.JobStatusQueued)
			},
			commits:   []string{"commit1"},
			wantJobID: 100,
		},
		{
			name: "no pending jobs",
			setup: func(c *mockDaemonClient) {
				c.WithJob(100, "commit1", storage.JobStatusDone).
					WithJob(200, "commit2", storage.JobStatusDone)
			},
			commits:   []string{"commit1", "commit2"},
			wantJobID: 0,
		},
		{
			name:      "no jobs for commits",
			setup:     func(c *mockDaemonClient) {},
			commits:   []string{"unreviewed1", "unreviewed2"},
			wantJobID: 0,
		},
		{
			name: "oldest first",
			setup: func(c *mockDaemonClient) {
				c.WithJob(100, "commit1", storage.JobStatusRunning).
					WithJob(200, "commit2", storage.JobStatusRunning)
			},
			commits:   []string{"commit1", "commit2"},
			wantJobID: 100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newMockDaemonClient()
			tt.setup(client)

			pending, err := findPendingJobForBranch(t.Context(), client, "/repo", tt.commits)
			require.NoError(t, err, "findPendingJobForBranch failed: %v")

			if tt.wantJobID == 0 {
				assert.Nil(t, pending)
			} else {
				assert.NotNil(t, pending)
				assert.Equal(t, tt.wantJobID, pending.ID)
			}
		})
	}
}

func TestValidateRefineContext_DefaultBranchOverTag(t *testing.T) {
	repo := testutil.InitTestRepo(t)
	repo.Run("tag", "main")
	base := repo.CommitFile("common.go", "package main", "common")
	repo.CheckoutNewBranch("feature")
	repo.CommitFile("feature.go", "package main", "feature")
	clitest.Chdir(t, repo.Root)

	_, _, _, mergeBase, err := validateRefineContext(t.Context(), "", "", "")
	require.NoError(t, err)
	assert.Equal(t, base, mergeBase)
}

func TestValidateRefineContext_SinceIgnoresUpstreamMissing(t *testing.T) {
	// --since provides the merge base explicitly, so an unfetched or
	// missing @{upstream} must not block a valid --since invocation.
	repo := testutil.InitTestRepo(t)
	baseSHA := repo.RevParse("HEAD")
	repo.CommitFile("second.txt", "second", "second commit")

	// Configure tracking against an upstream that never resolves locally.
	repo.SetBranchConfig("main", "remote", "upstream")
	repo.SetBranchConfig("main", "merge", "refs/heads/main")

	clitest.Chdir(t, repo.Root)

	repoPath, currentBranch, _, mergeBase, err := validateRefineContext(t.Context(), "", baseSHA, "")
	require.NoError(t, err, "--since should bypass upstream resolution: %v", err)

	assert.NotEmpty(t, repoPath)
	assert.Equal(t, "main", currentBranch)
	assert.Equal(t, baseSHA, mergeBase)
}

func TestValidateRefineContext_UpstreamMissingErrorsWithoutSince(t *testing.T) {
	// Without --since, a configured-but-unfetched upstream must surface
	// as UpstreamMissingError rather than silently falling back to the
	// repository default branch (which could yield the wrong range).
	repo := testutil.InitTestRepo(t)
	repo.CheckoutNewBranch("feature")
	repo.CommitFile("feature.txt", "feature", "feature commit")
	repo.SetBranchConfig("feature", "remote", "upstream")
	repo.SetBranchConfig("feature", "merge", "refs/heads/main")

	clitest.Chdir(t, repo.Root)

	_, _, _, _, err := validateRefineContext(t.Context(), "", "", "")
	require.Error(t, err, "expected missing-upstream error without --since")

	var missing *git.UpstreamMissingError
	assert.ErrorAs(t, err, &missing, "expected UpstreamMissingError, got: %v", err)
}

func TestValidateRefineContext_PrefersNonOriginUpstream(t *testing.T) {
	// Fork workflow: origin (stale fork) lags behind upstream (real repo).
	// Feature branch tracks upstream/main. validateRefineContext must
	// pick upstream/main as the base so commits already merged upstream
	// are not refined.
	repo := testutil.InitTestRepo(t)
	staleOriginSHA := repo.RevParse("HEAD")
	upstreamSHA := repo.CommitFile("upstream_c2.go", "package main", "upstream c2")

	repo.AddRemote("upstream", "/dev/null")
	repo.SetRef("refs/remotes/upstream/main", upstreamSHA)
	repo.SetBranchConfig("main", "remote", "upstream")
	repo.SetBranchConfig("main", "merge", "refs/heads/main")

	repo.AddRemote("origin", "/dev/null")
	repo.SetRef("refs/remotes/origin/main", staleOriginSHA)
	repo.SetRemoteHead("origin", "main")

	repo.CheckoutNewBranch("feature", upstreamSHA)
	repo.SetBranchConfig("feature", "remote", "upstream")
	repo.SetBranchConfig("feature", "merge", "refs/heads/main")
	repo.CommitFile("feature.go", "package main", "feature commit")

	clitest.Chdir(t, repo.Root)

	repoPath, currentBranch, base, mergeBase, err := validateRefineContext(t.Context(), "", "", "")
	require.NoError(t, err, "validation should pass on feature tracking upstream/main")

	assert.NotEmpty(t, repoPath)
	assert.Equal(t, "feature", currentBranch)
	assert.Equal(t, "upstream/main", base,
		"base must resolve to the branch's upstream, not origin/main")
	assert.Equal(t, upstreamSHA, mergeBase,
		"merge-base must be upstream/main's tip so already-merged commits aren't refined")
}

func TestValidateRefineContext_RefusesLocalMainTrackingNonOriginUpstream(t *testing.T) {
	// Local main tracking upstream/main must still hit the "refusing to
	// refine on main" guardrail even though base is "upstream/main"
	// (not "origin/main"). Regression for IsOnBaseBranch's non-origin
	// remote handling.
	repo := testutil.InitTestRepo(t)
	mainSHA := repo.HeadSHA()
	repo.AddRemote("upstream", "/dev/null")
	repo.SetRef("refs/remotes/upstream/main", mainSHA)
	repo.SetBranchConfig("main", "remote", "upstream")
	repo.SetBranchConfig("main", "merge", "refs/heads/main")

	clitest.Chdir(t, repo.Root)

	_, _, _, _, err := validateRefineContext(t.Context(), "", "", "")
	require.Error(t, err, "expected refuse-on-base error for main tracking upstream/main")
	assert.Contains(t, err.Error(), "refusing to refine on main")
}

func TestCommitWithHookRetryFailover(t *testing.T) {
	for _, mode := range []string{"same branch", "changed branch"} {
		t.Run(mode, func(t *testing.T) {
			repo := testutil.InitTestRepo(t)

			repo.WriteNamedHook("pre-commit", `#!/bin/sh
COUNT_FILE=".git/hook-count"
COUNT=0
if [ -f "$COUNT_FILE" ]; then
    COUNT=$(cat "$COUNT_FILE")
fi
COUNT=$((COUNT + 1))
echo "$COUNT" > "$COUNT_FILE"
if [ "$COUNT" -le 2 ]; then
    echo "lint error: trailing whitespace" >&2
    exit 1
fi
exit 0
`)

			require.NoError(t, os.WriteFile(filepath.Join(repo.Root, "new.txt"), []byte("hello"), 0o644))
			repo.Run("add", "new.txt")

			var failedPrompt string
			primary := &agent.FakeAgent{ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
				failedPrompt = prompt
				if mode == "changed branch" {
					repo.CheckoutNewBranch("other")
				}
				return "", fmt.Errorf("quota exceeded")
			}}
			var prompts []string
			backup := &agent.FakeAgent{ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
				prompts = append(prompts, prompt)
				return "fixed", nil
			}}
			switches := 0
			sha, err := commitWithHookRetry(t.Context(), repo.Root, repo.Run("write-tree"), "test commit", primary, true, git.CommitOptions{}, func() agent.Agent {
				switches++
				return backup
			})
			if mode == "changed branch" {
				require.ErrorContains(t, err, "aborting hook retry: HEAD was")
				assert.Empty(t, prompts)
				return
			}
			assert.Equal(t, 1, switches)
			require.Len(t, prompts, 2)
			assert.Equal(t, failedPrompt, prompts[0])
			require.NoError(t, err, "commitWithHookRetry should succeed: %v")

			require.NotEmpty(t, sha, "expected non-empty SHA")

			commitSHA := repo.RevParse("HEAD")
			assert.Equal(t, commitSHA, sha)
		})
	}
}

func TestCommitWithHookRetryUsesCommitOptions(t *testing.T) {
	repo := testutil.InitTestRepo(t)

	require.NoError(t, os.WriteFile(filepath.Join(repo.Root, "new.txt"), []byte("hello"), 0o644))
	repo.Run("add", "new.txt")

	testAgent := agent.NewTestAgent()
	_, err := commitWithHookRetry(
		t.Context(),
		repo.Root,
		repo.Run("write-tree"),
		"test commit",
		testAgent,
		true,
		git.CommitOptions{
			Author:    "Fix Author <fix@example.com>",
			CoAuthors: []string{"Pair Reviewer <pair@example.com>"},
		},
		nil,
	)
	require.NoError(t, err)

	show := repo.Run("show", "-s", "--format=%an <%ae>%n%B", "HEAD")
	assert.Contains(t, show, "Fix Author <fix@example.com>")
	assert.Contains(t, show, "Co-authored-by: Pair Reviewer <pair@example.com>")
}

func TestRefinePatchPreservesGlobalLineEndings(t *testing.T) {
	globalConfig := testutil.UseIsolatedGlobalGitConfig(t, t.TempDir())
	parent := clitest.NewGitRepo(t)
	parent.Run("config", "--file", globalConfig, "core.autocrlf", "true")
	parent.CommitFile("file.txt", "before\ncontext\n", "base")
	path := filepath.Join(parent.Dir, "file.txt")
	// Re-checkout so the parent, like the refine worktree, has CRLF on disk.
	require.NoError(t, os.Remove(path))
	_, _, err := git.UserConfigRunner().Run(t.Context(), parent.Dir, nil, "checkout", "--", "file.txt")
	require.NoError(t, err)
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "before\r\ncontext\r\n", string(before))

	wt, err := createRefineWorktreeAtRef(t.Context(), parent.Dir, "HEAD")
	require.NoError(t, err)
	assert.True(t, git.IsAgentWorktree(wt.Dir), "commits by the agent must not queue reviews")
	t.Cleanup(func() {
		assert.NoError(t, wt.Close(context.WithoutCancel(t.Context())))
	})
	worktreePath := filepath.Join(wt.Dir, "file.txt")
	content, err := os.ReadFile(worktreePath)
	require.NoError(t, err)
	require.Equal(t, before, content)
	require.NoError(t, os.WriteFile(worktreePath, []byte("after\r\ncontext\r\n"), 0o644))
	patch, err := wt.CapturePatch(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, patch)

	require.NoError(t, git.CheckPatch(t.Context(), parent.Dir, patch))
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, unchanged, "checking must not modify the parent")
	require.NoError(t, git.ApplyPatch(t.Context(), parent.Dir, patch))
	content, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "after\r\ncontext\r\n", string(content))
}

func TestCreateRefineWorktreeInitializesSubmoduleResolvedFromUserGitConfig(t *testing.T) {
	globalConfig := testutil.UseIsolatedGlobalGitConfig(t, t.TempDir())
	submoduleSource := clitest.NewGitRepo(t)
	markerPath := filepath.Join(t.TempDir(), "post-checkout.marker")
	t.Setenv("ROBOREV_HOOK_MARKER", filepath.ToSlash(markerPath))
	hookPath := filepath.Join(submoduleSource.Dir, ".githooks", "post-checkout")
	require.NoError(t, os.MkdirAll(filepath.Dir(hookPath), 0o755))
	hookScript := "#!/bin/sh\nprintf 'hook ran\\n' > \"$ROBOREV_HOOK_MARKER\"\n"
	require.NoError(t, os.WriteFile(hookPath, []byte(hookScript), 0o755))
	submoduleSource.Run("add", "--chmod=+x", ".githooks/post-checkout")
	submoduleSHA := submoduleSource.CommitFile("sub.txt", "submodule content\n", "submodule base")
	barePath := filepath.Join(t.TempDir(), "sub.git")
	clone := exec.CommandContext(t.Context(), "git", "clone", "--bare", submoduleSource.Dir, barePath)
	require.NoError(t, clone.Run())

	parent := clitest.NewGitRepo(t)
	parent.CommitFile("parent.txt", "parent\n", "parent base")
	gitmodules := "[submodule \"vendor/sub\"]\n\tpath = vendor/sub\n\turl = file:///roborev-test-placeholder/sub.git\n"
	require.NoError(t, os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), []byte(gitmodules), 0o644))
	parent.Run("add", ".gitmodules")
	parent.Run("update-index", "--add", "--cacheinfo", "160000,"+submoduleSHA+",vendor/sub")
	parent.Run("commit", "-m", "add submodule")

	rewriteKey := "url.file://" + filepath.ToSlash(barePath) + ".insteadOf"
	config := exec.CommandContext(t.Context(), "git", "config", "--file", globalConfig, rewriteKey, "file:///roborev-test-placeholder/sub.git")
	require.NoError(t, config.Run())
	config = exec.CommandContext(t.Context(), "git", "config", "--file", globalConfig, "core.hooksPath", ".githooks")
	require.NoError(t, config.Run())

	wt, err := createRefineWorktreeAtRef(t.Context(), parent.Dir, "HEAD")
	require.NoError(t, err)
	require.NotNil(t, wt)
	defer func() { assert.NoError(t, wt.Close(t.Context())) }()

	content, readErr := os.ReadFile(filepath.Join(wt.Dir, "vendor", "sub", "sub.txt"))
	require.NoError(t, readErr)
	assert.Equal(t, "submodule content\n", strings.ReplaceAll(string(content), "\r\n", "\n"))
	assert.NoFileExists(t, markerPath, "submodule checkout must not run tracked hooks")
	t.Log("global url.insteadOf resolved file:///roborev-test-placeholder/sub.git; vendor/sub/sub.txt was initialized")
}

func TestCreateRefineWorktreeIgnoresInheritedGitEnvironment(t *testing.T) {
	testutil.UseIsolatedGlobalGitConfig(t, t.TempDir())
	parent := clitest.NewGitRepo(t)
	parent.CommitFile("parent.txt", "parent\n", "parent base")
	parentHead := parent.Run("rev-parse", "HEAD")
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "not-a-repo"))
	t.Setenv("GIT_WORK_TREE", t.TempDir())

	wt, err := createRefineWorktreeAtRef(t.Context(), parent.Dir, "HEAD")
	require.NoError(t, err)
	require.NotNil(t, wt)
	defer func() { assert.NoError(t, wt.Close(t.Context())) }()

	assert.Equal(t, parentHead, wt.BaseSHA)
	t.Log("StripEnv removed inherited GIT_DIR and GIT_WORK_TREE; worktree HEAD matched the parent")
}

func TestCreateRefineWorktreeDoesNotRunUserHooksOnWorktreeAdd(t *testing.T) {
	globalConfig := testutil.UseIsolatedGlobalGitConfig(t, t.TempDir())
	parent := clitest.NewGitRepo(t)
	parent.CommitFile("parent.txt", "parent\n", "parent base")
	hookDir := t.TempDir()
	markerPath := filepath.Join(t.TempDir(), "post-checkout.marker")
	t.Setenv("ROBOREV_HOOK_MARKER", filepath.ToSlash(markerPath))
	hookScript := "#!/bin/sh\nprintf 'hook ran\\n' > \"$ROBOREV_HOOK_MARKER\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(hookDir, "post-checkout"), []byte(hookScript), 0o755))
	config := exec.CommandContext(t.Context(), "git", "config", "--file", globalConfig, "core.hooksPath", hookDir)
	require.NoError(t, config.Run())

	wt, err := createRefineWorktreeAtRef(t.Context(), parent.Dir, "HEAD")
	require.NoError(t, err)
	require.NotNil(t, wt)
	require.NoError(t, wt.Close(t.Context()))

	assert.NoFileExists(t, markerPath)
	t.Log("core.hooksPath=os.DevNull suppressed post-checkout; marker file is absent")
}

func TestCreateRefineWorktreeDoesNotRunConfiguredAskPass(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="synthetic"`)
		w.Header().Set("Connection", "close")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	submoduleSource := clitest.NewGitRepo(t)
	submoduleSHA := submoduleSource.CommitFile("sub.txt", "submodule content\n", "submodule base")
	parent := clitest.NewGitRepo(t)
	parent.CommitFile("parent.txt", "parent\n", "parent base")
	gitmodules := fmt.Sprintf("[submodule \"vendor/sub\"]\n\tpath = vendor/sub\n\turl = %s/sub.git\n", server.URL)
	require.NoError(t, os.WriteFile(filepath.Join(parent.Dir, ".gitmodules"), []byte(gitmodules), 0o644))
	parent.Run("add", ".gitmodules")
	parent.Run("update-index", "--add", "--cacheinfo", "160000,"+submoduleSHA+",vendor/sub")
	parent.Run("commit", "-m", "add submodule")

	globalConfig := testutil.UseIsolatedGlobalGitConfig(t, t.TempDir())
	markerPath := filepath.Join(t.TempDir(), "askpass.marker")
	t.Setenv("ROBOREV_ASKPASS_MARKER", filepath.ToSlash(markerPath))
	askPassPath := filepath.Join(t.TempDir(), "askpass")
	askPassScript := "#!/bin/sh\nprintf 'askpass ran\\n' > \"$ROBOREV_ASKPASS_MARKER\"\nprintf 'synthetic-user\\n'\n"
	if runtime.GOOS == "windows" {
		askPassPath += ".cmd"
		askPassScript = "@echo off\r\n>\"%ROBOREV_ASKPASS_MARKER%\" echo askpass ran\r\necho synthetic-user\r\n"
	}
	require.NoError(t, os.WriteFile(askPassPath, []byte(askPassScript), 0o755))
	config := exec.CommandContext(t.Context(), "git", "config", "--file", globalConfig, "core.askPass", filepath.ToSlash(askPassPath))
	require.NoError(t, config.Run())
	config = exec.CommandContext(t.Context(), "git", "config", "--file", globalConfig, "credential.helper", "")
	require.NoError(t, config.Run())

	wt, err := createRefineWorktreeAtRef(t.Context(), parent.Dir, "HEAD")
	require.Error(t, err)
	assert.Nil(t, wt)
	assert.Contains(t, err.Error(), "git submodule update")
	assert.Contains(t, err.Error(), "terminal prompts disabled")
	assert.NoFileExists(t, markerPath)
	t.Log("core.askPass=empty suppressed the configured askpass; git submodule update returned terminal prompts disabled")
}

// newRepoWithSubmodule returns a repository that has a second repository
// committed as the submodule vendor/sub.
func newRepoWithSubmodule(t *testing.T) (parent, submoduleSource *clitest.GitRepo) {
	t.Helper()
	submoduleSource = clitest.NewGitRepo(t)
	submoduleSource.CommitFile("sub.txt", "base\n", "submodule base")

	parent = clitest.NewGitRepo(t)
	parent.CommitFile("parent.txt", "base\n", "parent base")
	parent.Run("-c", "protocol.file.allow=always", "submodule", "add", submoduleSource.Dir, "vendor/sub")
	parent.Run("commit", "-m", "add submodule")
	return parent, submoduleSource
}

// requireCommitRefused stages a new file in repo and commits it through
// commitWithHookRetry. The commit must fail with every wantErr, and without
// asking the agent to repair the hook failure. It returns the commit error.
func requireCommitRefused(t *testing.T, repo *clitest.GitRepo, wantErr ...string) error {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "new.txt"), []byte("hello\n"), 0o644))
	repo.Run("add", "new.txt")
	agentCalled := false
	hookFixAgent := &clitest.FunctionalMockAgent{NameVal: "test", ReviewFunc: func(context.Context, string, string, string, io.Writer) (string, error) {
		agentCalled = true
		return "Changes:\n- no-op", nil
	}}

	_, err := commitWithHookRetry(t.Context(), repo.Dir, repo.Run("write-tree"), "test commit", hookFixAgent, true, git.CommitOptions{}, nil)

	require.Error(t, err)
	for _, want := range wantErr {
		assert.Contains(t, err.Error(), want)
	}
	assert.False(t, agentCalled)
	return err
}

func TestChangedRefineSubmodulesDetects(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, parent, submoduleSource *clitest.GitRepo)
	}{
		{"dirty submodule ignored by parent status", func(t *testing.T, parent, _ *clitest.GitRepo) {
			parent.Run("config", "submodule.vendor/sub.ignore", "dirty")
			require.NoError(t, os.WriteFile(filepath.Join(parent.Dir, "vendor", "sub", "sub.txt"), []byte("dirty\n"), 0o644))
			require.True(t, git.IsWorkingTreeClean(parent.Dir))
		}},
		{"gitlink only", func(_ *testing.T, parent, submoduleSource *clitest.GitRepo) {
			nextSHA := submoduleSource.CommitFile("sub.txt", "next\n", "submodule next")
			parent.Run("update-index", "--cacheinfo", "160000", nextSHA, "vendor/sub")
		}},
		{"gitmodules only", func(_ *testing.T, parent, _ *clitest.GitRepo) {
			parent.Run("config", "-f", ".gitmodules", "submodule.vendor/sub.branch", "main")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, submoduleSource := newRepoWithSubmodule(t)
			before, err := autofix.SnapshotSubmodules(t.Context(), parent.Dir)
			require.NoError(t, err)

			tc.change(t, parent, submoduleSource)

			changed, err := autofix.ChangedSubmodules(t.Context(), parent.Dir, before)
			require.NoError(t, err)
			assert.Equal(t, []string{"vendor/sub"}, changed)
		})
	}
}

func TestCommitWithHookRetryDoesNotRunHookFixAgentWithSubmodules(t *testing.T) {
	parent, _ := newRepoWithSubmodule(t)
	require.NoError(t, os.WriteFile(filepath.Join(parent.Dir, ".git", "hooks", "pre-commit"), []byte(`#!/bin/sh
echo "hook failure" >&2
exit 1
`), 0o755))

	requireCommitRefused(t, parent, "cannot automatically retry hooks in repositories with git submodules")
}

func TestCommitWithHookRetryPreservesHiddenFileBeforeSubmoduleBranchSwitch(t *testing.T) {
	parent, _ := newRepoWithSubmodule(t)
	parent.Run("-C", "vendor/sub", "config", "status.showUntrackedFiles", "no")
	keep := filepath.Join(parent.Dir, "vendor/sub/keep.txt")
	require.NoError(t, os.WriteFile(keep, []byte("keep\n"), 0o644))
	hook := `#!/bin/sh
set -e
unset $(git rev-parse --local-env-vars)
git -C vendor/sub checkout -b feature
exit 1
`
	require.NoError(t, os.WriteFile(filepath.Join(parent.Dir, ".git", "hooks", "pre-commit"), []byte(hook), 0o755))

	requireCommitRefused(t, parent, "cannot run with dirty git submodules", "vendor/sub")
	got, err := os.ReadFile(keep)
	require.NoError(t, err)
	assert.Equal(t, "keep\n", string(got))
	assert.Empty(t, parent.Run("-C", "vendor/sub", "branch", "--list", "feature"))
}

func TestCommitWithHookRetryAllowsSubmoduleBranchSwitch(t *testing.T) {
	parent, _ := newRepoWithSubmodule(t)
	hook := `#!/bin/sh
set -e
unset $(git rev-parse --local-env-vars)
git -C vendor/sub checkout -b feature
`
	require.NoError(t, os.WriteFile(filepath.Join(parent.Dir, ".git", "hooks", "pre-commit"), []byte(hook), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(parent.Dir, "new.txt"), []byte("hello\n"), 0o644))
	parent.Run("add", "new.txt")

	sha, err := commitWithHookRetry(t.Context(), parent.Dir, parent.Run("write-tree"), "test commit", nil, true, git.CommitOptions{}, nil)
	require.NoError(t, err)
	assert.Equal(t, sha, parent.Run("rev-parse", "HEAD"))
}

// Refine cannot tell a hook's changes in a submodule from the user's.
func TestCommitWithHookRetryKeepsSubmoduleChanges(t *testing.T) {
	for _, exit := range []string{"0", "1"} {
		t.Run("hook exits "+exit, func(t *testing.T) {
			parent, _ := newRepoWithSubmodule(t)
			head := parent.HeadSHA()
			hook := `#!/bin/sh
printf 'edited\n' > vendor/sub/sub.txt
printf 'new\n' > vendor/sub/new.txt
exit ` + exit + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(parent.Dir, ".git", "hooks", "pre-commit"), []byte(hook), 0o755))

			requireCommitRefused(t, parent, "roborev refine cannot modify git submodules", "vendor/sub")

			assert.Equal(t, head, parent.HeadSHA())
			assert.Equal(t, "edited\n", clitest.ReadFile(t, filepath.Join(parent.Dir, "vendor/sub/sub.txt")))
			assert.Equal(t, "new\n", clitest.ReadFile(t, filepath.Join(parent.Dir, "vendor/sub/new.txt")))
		})
	}
}

func TestCommitWithHookRetryRollsBackIndexedGitmodulesFromSuccessfulHook(t *testing.T) {
	parent := clitest.NewGitRepo(t)
	parent.CommitFile("parent.txt", "base\n", "parent base")
	headBefore := parent.Run("rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(parent.Dir, ".git", "hooks", "pre-commit"), []byte(`#!/bin/sh
blob=$(printf '[submodule "indexed"]\n\tpath = indexed\n\turl = https://example.invalid/indexed.git\n' | git hash-object -w --stdin)
git update-index --add --cacheinfo 100644 "$blob" .gitmodules
exit 0
`), 0o755))

	requireCommitRefused(t, parent, "roborev refine cannot modify git submodules", ".gitmodules")
	assert.Equal(t, headBefore, parent.Run("rev-parse", "HEAD"))
	assert.Empty(t, parent.Run("ls-files", "--stage", "--", ".gitmodules"))
	assert.NoFileExists(t, filepath.Join(parent.Dir, ".gitmodules"))
}

func TestCommitWithHookRetryRollsBackSubmoduleGitlinkFromSuccessfulHook(t *testing.T) {
	parent, submoduleSource := newRepoWithSubmodule(t)
	headBefore := parent.Run("rev-parse", "HEAD")
	nextSHA := submoduleSource.CommitFile("sub.txt", "next\n", "submodule next")
	hookScript := fmt.Sprintf(`#!/bin/sh
set -e
git update-index --cacheinfo 160000 %s vendor/sub
exit 0
`, nextSHA)
	require.NoError(t, os.WriteFile(filepath.Join(parent.Dir, ".git", "hooks", "pre-commit"), []byte(hookScript), 0o755))

	requireCommitRefused(t, parent, "roborev refine cannot modify git submodules", "vendor/sub")
	assert.Equal(t, headBefore, parent.Run("rev-parse", "HEAD"))
}

// newRepoWithRejectedFix returns a repository with a staged fix.txt that the
// pre-commit hook rejects while it says "bad".
func newRepoWithRejectedFix(t *testing.T, onReject string) *clitest.GitRepo {
	t.Helper()
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("fix.txt", "base\n", "base")
	repo.CommitFile("other.txt", "base\n", "other")
	hook := `#!/bin/sh
if grep -q bad fix.txt; then
` + onReject + `
	echo "bad fix" >&2
	exit 1
fi
`
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, ".git", "hooks", "pre-commit"), []byte(hook), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "fix.txt"), []byte("bad\n"), 0o644))
	repo.Run("add", "fix.txt")
	return repo
}

func TestCommitWithHookRetryStopsOnEditsMadeDuringRepair(t *testing.T) {
	for _, tc := range []struct {
		name, file, status string
		stage, repairs     bool
	}{
		{"another file", "other.txt", "M  fix.txt\n M other.txt", false, true},
		{"new file", "notes.txt", "M  fix.txt\n?? notes.txt", false, true},
		{"file of the fix", "fix.txt", "MM fix.txt", false, true},
		{"file of the fix, empty repair", "fix.txt", "MM fix.txt", false, false},
		{"staged file", "other.txt", "M  fix.txt\nM  other.txt", true, true},
		{"staged file, empty repair", "other.txt", "M  fix.txt\nM  other.txt", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepoWithRejectedFix(t, "")
			head := repo.HeadSHA()
			fixer := &agent.FakeAgent{ReviewFn: func(_ context.Context, dir, _, _ string, _ io.Writer) (string, error) {
				assert.NoError(t, os.WriteFile(filepath.Join(repo.Dir, tc.file), []byte("user edit\n"), 0o644))
				if tc.stage {
					repo.Run("add", tc.file)
				}
				if tc.repairs {
					assert.NoError(t, os.WriteFile(filepath.Join(dir, "fix.txt"), []byte("good\n"), 0o644))
				}
				return "done", nil
			}}

			_, err := commitWithHookRetry(t.Context(), repo.Dir, repo.Run("write-tree"), "test commit", fixer, true, git.CommitOptions{}, nil)

			require.ErrorContains(t, err, "left them in place")
			assert.Equal(t, head, repo.HeadSHA())
			assert.Equal(t, "user edit\n", clitest.ReadFile(t, filepath.Join(repo.Dir, tc.file)))
			assert.Equal(t, tc.status, repo.Run("status", "--porcelain"))
			assert.Equal(t, "bad", repo.Run("show", ":fix.txt"), "refine must not apply the repair")
		})
	}
}

func TestCommitWithHookRetryCommitsOnlyStagedFix(t *testing.T) {
	repo := newRepoWithRejectedFix(t, "")
	head := repo.HeadSHA()
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "fix.txt"), []byte("good\n"), 0o644))
	repo.Run("add", "fix.txt")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "other.txt"), []byte("user edit\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "notes.txt"), []byte("notes\n"), 0o644))

	sha, err := commitWithHookRetry(t.Context(), repo.Dir, repo.Run("write-tree"), "test commit", nil, true, git.CommitOptions{}, nil)

	require.NoError(t, err)
	assert.Equal(t, "fix.txt", repo.Run("diff", "--name-only", head, sha))
	assert.Equal(t, "M other.txt\n?? notes.txt", repo.Run("status", "--porcelain"))
}

func TestCommitWithHookRetryRepairsFixInWorktree(t *testing.T) {
	repo := newRepoWithRejectedFix(t, "")
	head := repo.HeadSHA()
	fixer := &agent.FakeAgent{ReviewFn: func(_ context.Context, dir, _, prompt string, _ io.Writer) (string, error) {
		assert.Contains(t, prompt, "bad fix")
		assert.Equal(t, "bad", strings.TrimSpace(clitest.ReadFile(t, filepath.Join(dir, "fix.txt"))), "the agent must see the rejected fix")
		return "fixed", os.WriteFile(filepath.Join(dir, "fix.txt"), []byte("good\n"), 0o644)
	}}

	sha, err := commitWithHookRetry(t.Context(), repo.Dir, repo.Run("write-tree"), "test commit", fixer, true, git.CommitOptions{}, nil)

	require.NoError(t, err)
	assert.Equal(t, "fix.txt", repo.Run("diff", "--name-only", head, sha))
	assert.Equal(t, "good", repo.Run("show", sha+":fix.txt"))
	assert.Empty(t, repo.Run("status", "--porcelain"))
}

// An agent that looks at an old commit and leaves it checked out did no work.
func TestCommitWithHookRetryKeepsFixWhenAgentChecksOutOldCommit(t *testing.T) {
	repo := newRepoWithRejectedFix(t, "")
	fixer := &agent.FakeAgent{ReviewFn: func(ctx context.Context, dir, _, _ string, _ io.Writer) (string, error) {
		_, err := git.UserConfigRunner().Output(ctx, dir, "checkout", "--detach", "HEAD~1")
		return "looked around", err
	}}

	_, err := commitWithHookRetry(t.Context(), repo.Dir, repo.Run("write-tree"), "test commit", fixer, true, git.CommitOptions{}, nil)

	require.ErrorContains(t, err, "after 3 attempts")
	assert.Equal(t, "M  fix.txt", repo.Run("status", "--porcelain"))
	assert.Equal(t, "bad\n", clitest.ReadFile(t, filepath.Join(repo.Dir, "fix.txt")))
}

func TestCommitWithHookRetryRefusesOtherStagedFiles(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	head := repo.CommitFile("fix.txt", "base\n", "base")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "fix.txt"), []byte("good\n"), 0o644))
	repo.Run("add", "fix.txt")
	fix := repo.Run("write-tree")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, "user.txt"), []byte("mine\n"), 0o644))
	repo.Run("add", "user.txt")

	_, err := commitWithHookRetry(t.Context(), repo.Dir, fix, "test commit", nil, true, git.CommitOptions{}, nil)

	require.ErrorContains(t, err, "the staged files are not the fix")
	assert.Equal(t, head, repo.HeadSHA())
	assert.Equal(t, "M  fix.txt\nA  user.txt", repo.Run("status", "--porcelain"))
}

func TestHasEditsInSubmodules(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, parent *clitest.GitRepo)
		want   bool
	}{
		{"unchanged", func(*testing.T, *clitest.GitRepo) {}, false},
		{"other commit", func(_ *testing.T, parent *clitest.GitRepo) {
			parent.Run("-C", "vendor/sub", "commit", "--allow-empty", "-m", "next")
		}, false},
		{"other commit staged", func(_ *testing.T, parent *clitest.GitRepo) {
			parent.Run("-C", "vendor/sub", "commit", "--allow-empty", "-m", "next")
			parent.Run("add", "vendor/sub")
		}, true},
		{"nested file", func(t *testing.T, parent *clitest.GitRepo) {
			require.NoError(t, os.WriteFile(filepath.Join(parent.Dir, "vendor/sub/inner/sub.txt"), []byte("edit\n"), 0o644))
		}, true},
		{"file in a submodule that is not set up", func(t *testing.T, parent *clitest.GitRepo) {
			parent.Run("submodule", "deinit", "--force", "vendor/sub")
			require.NoError(t, os.WriteFile(filepath.Join(parent.Dir, "vendor/sub/new.txt"), []byte("new\n"), 0o644))
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, source := newRepoWithSubmodule(t)
			parent.Run("-C", "vendor/sub", "-c", "protocol.file.allow=always", "submodule", "add", source.Dir, "inner")
			parent.Run("-C", "vendor/sub", "commit", "-m", "add inner")
			parent.Run("commit", "-am", "update outer")
			// These settings hide the changes from a plain git status.
			parent.Run("config", "diff.ignoreSubmodules", "all")
			parent.Run("-C", "vendor/sub", "config", "submodule.inner.ignore", "all")

			tc.change(t, parent)

			got, err := autofix.HasEdits(t.Context(), parent.Dir)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCommitWithHookRetryCommitsHookFormatting(t *testing.T) {
	repo := newRepoWithRejectedFix(t, "printf 'formatted\\n' > fix.txt")
	noChange := &agent.FakeAgent{ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		return "nothing left to fix", nil
	}}

	sha, err := commitWithHookRetry(t.Context(), repo.Dir, repo.Run("write-tree"), "test commit", noChange, true, git.CommitOptions{}, nil)

	require.NoError(t, err)
	assert.Equal(t, "formatted", repo.Run("show", sha+":fix.txt"))
}

func TestCommitWithHookRetryStopsOnChangesOutsideFix(t *testing.T) {
	for _, tc := range []struct{ name, stage, status string }{
		{"unstaged", "", "M  fix.txt\n M other.txt\n?? notes.txt"},
		{"staged", "\ngit add other.txt notes.txt", "M  fix.txt\nA  notes.txt\nM  other.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepoWithRejectedFix(t, "echo changed > other.txt; echo new > notes.txt"+tc.stage)
			head := repo.HeadSHA()

			_, err := commitWithHookRetry(t.Context(), repo.Dir, repo.Run("write-tree"), "test commit", nil, true, git.CommitOptions{}, nil)

			require.ErrorContains(t, err, "files changed while refine committed its fix: notes.txt, other.txt; left them in place; commit hook failed")
			assert.Equal(t, head, repo.HeadSHA())
			assert.Equal(t, tc.status, repo.Run("status", "--porcelain"))
		})
	}
}

func TestCommitWithHookRetryExhausted(t *testing.T) {
	repo := testutil.InitTestRepo(t)

	repo.WriteNamedHook("pre-commit",
		"#!/bin/sh\necho 'always fails' >&2\nexit 1\n")

	require.NoError(t, os.WriteFile(filepath.Join(repo.Root, "new.txt"), []byte("hello"), 0o644))
	repo.Run("add", "new.txt")

	testAgent := agent.NewTestAgent()
	_, err := commitWithHookRetry(t.Context(), repo.Root, repo.Run("write-tree"), "test commit", testAgent, true, git.CommitOptions{}, nil)
	require.Error(t, err, "expected error after exhausting retries")
	assert.Contains(t, err.Error(), "after 3 attempts")
}

// Only a failed pre-commit hook is worth retrying with the agent. Other commit
// failures must come back as they are.
func TestCommitWithHookRetrySkipsNonHookError(t *testing.T) {
	passingHook := "#!/bin/sh\nexit 0\n"
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, repo *testutil.TestRepo)
	}{
		{"empty commit without hook", func(*testing.T, *testutil.TestRepo) {}},
		{"empty commit with passing hook", func(_ *testing.T, repo *testutil.TestRepo) {
			repo.WriteNamedHook("pre-commit", passingHook)
		}},
		{"index locked", func(t *testing.T, repo *testutil.TestRepo) {
			repo.WriteNamedHook("pre-commit", passingHook)
			require.NoError(t, os.WriteFile(filepath.Join(repo.Root, "new.txt"), []byte("hello"), 0o644))
			repo.Run("add", "new.txt")
			require.NoError(t, os.WriteFile(filepath.Join(repo.Root, ".git", "index.lock"), nil, 0o644))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.InitTestRepo(t)
			tc.setup(t, repo)

			_, err := commitWithHookRetry(t.Context(), repo.Root, repo.RevParse("HEAD^{tree}"), "test commit", agent.NewTestAgent(), true, git.CommitOptions{}, nil)

			require.Error(t, err)
			assert.NotContains(t, err.Error(), "pre-commit hook failed")
			assert.NotContains(t, err.Error(), "after 3 attempts")
		})
	}
}

func TestApplyModelForAgent_BackupKeepsOwnModel(t *testing.T) {
	t.Cleanup(testutil.MockExecutableIsolated(t, "codex", 0))

	selected, err := selectRefineAgent(
		"", nil, "gemini", agent.ReasoningStandard, "codex",
	)
	require.NoError(t, err, "selectRefineAgent: %v")

	assert.Equal(t, "codex", selected.Name())

	result, model := cli.ApplyModelForAgent(selected, "gemini", "codex", "", "", nil, "refine", "standard")

	codexAgent, ok := result.(*agent.CodexAgent)
	assert.True(t, ok)
	assert.Empty(t, codexAgent.Model, "backup agent should keep its default model")
	assert.Empty(t, model)
}

func TestRefineFlagValidation(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "all-branches and branch mutually exclusive",
			args:    []string{"--all-branches", "--branch", "main"},
			wantErr: "--all-branches and --branch are mutually exclusive",
		},
		{
			name:    "all-branches and since mutually exclusive",
			args:    []string{"--all-branches", "--since", "abc123"},
			wantErr: "--all-branches and --since are mutually exclusive",
		},
		{
			name:    "newest-first requires all-branches or list",
			args:    []string{"--newest-first"},
			wantErr: "--newest-first requires --all-branches or --list",
		},
		{
			name: "newest-first with list is accepted",
			args: []string{"--newest-first", "--list"},

			wantErr: "",
		},
		{
			name:    "newest-first with all-branches is accepted",
			args:    []string{"--newest-first", "--all-branches"},
			wantErr: "",
		},
		{
			name:    "list and since mutually exclusive",
			args:    []string{"--list", "--since", "abc123"},
			wantErr: "--list and --since are mutually exclusive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := RefineCmd()
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetArgs(tt.args)

			err := cmd.Execute()
			if tt.wantErr != "" {
				require.Error(t, err, "expected error, got nil")
				if !strings.Contains(err.Error(), tt.wantErr) {
					assert.Contains(t, err.Error(), tt.wantErr)
				}
			} else if err != nil {
				msg := err.Error()
				isValidationErr := strings.Contains(msg, "mutually exclusive") ||
					strings.Contains(msg, "requires --")
				assert.False(t, isValidationErr)
			}
		})
	}
}

func TestValidateRefineContextInvalidUTF8Branch(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("platform cannot create names with invalid UTF-8")
	}
	repo := testutil.InitTestRepo(t)
	repo.CheckoutNewBranch("bad\xff")
	_, _, _, _, err := validateRefineContext(t.Context(), repo.Root, "HEAD", "")
	require.ErrorContains(t, err, "invalid UTF-8")
}

func TestValidateRefineContextInvalidUTF8Since(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("platform cannot create names with invalid UTF-8")
	}
	repo := testutil.InitTestRepo(t)
	base := repo.HeadSHA()
	repo.Run("tag", "bad\xff")
	repo.CommitFile("second.txt", "second", "second commit")
	_, _, _, mergeBase, err := validateRefineContext(t.Context(), repo.Root, "bad\xff", "")
	require.NoError(t, err)
	assert.Equal(t, base, mergeBase)
}

func TestRefineInvalidUTF8MainRoot(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("platform cannot create names with invalid UTF-8")
	}
	repo := testutil.InitTestRepo(t)
	root := filepath.Join(t.TempDir(), "bad\xff")
	require.NoError(t, os.Rename(repo.Root, root))
	repo.Root = root
	worktree := clitest.ChdirToLinkedWorktree(t, repo)
	repo.Run("-C", worktree, "commit", "--allow-empty", "-m", "feature")
	clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s", r.URL)
		w.WriteHeader(http.StatusBadRequest)
	}))
	for _, args := range [][]string{{}, {"--plan-only", "--all-branches"}, {"--list"}} {
		cmd := RefineCmd()
		cmd.SetArgs(args)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		assert.ErrorContains(t, cmd.Execute(), "invalid UTF-8", args)
	}
}

func TestRefineInvalidUTF8WorktreeRoot(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("platform cannot create names with invalid UTF-8")
	}
	repo := testutil.InitTestRepo(t)
	root := filepath.Join(t.TempDir(), "bad\xff")
	repo.Run("worktree", "add", root, "-b", "wt")
	clitest.Chdir(t, root)
	clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s", r.URL)
		w.WriteHeader(http.StatusBadRequest)
	}))
	for _, args := range [][]string{{"--all-branches"}, {"--list"}} {
		cmd := RefineCmd()
		cmd.SetArgs(args)
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		assert.ErrorContains(t, cmd.Execute(), "invalid UTF-8", args)
	}
}

func TestRefineInterruptedAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix interrupt delivery")
	}
	const child = "ROBOREV_TEST_REFINE_INTERRUPT"
	phase := os.Getenv(child)
	if phase == "" {
		exe, err := os.Executable()
		require.NoError(t, err)
		for _, phase := range []string{"fix", "hup", "closed-pipe", "plan", "plan-only"} {
			t.Run(phase, func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, exe, "-test.run=^TestRefineInterruptedAgent$")
				repo := clitest.NewPlanTestRepo(t, map[string]string{"main.go": "package main\n", ".roborev.toml": "refine_backup_agent = \"test\"\n"})
				base := repo.HeadSHA()
				head := repo.CommitFile("next.go", "package main\n", "Add source")

				allBranches := phase == "plan-only"
				if allBranches {
					repo.Run("branch", "-M", "feature")
					repo.Run("checkout", "-b", "main", base)
				}
				expected := repo.HeadSHA()
				cmd.Dir = repo.Dir
				cmd.Env = append(os.Environ(), "REFINE_BASE="+base, "REFINE_HEAD="+head, "XDG_RUNTIME_DIR="+t.TempDir(), child+"="+phase, "TMPDIR="+t.TempDir())
				var output strings.Builder
				cmd.Stderr = &output
				if phase == "closed-pipe" {
					// Give the child the only reader so it can close it during the fix.
					reader, writer, err := os.Pipe()
					require.NoError(t, err)
					cmd.Stdout = writer
					cmd.ExtraFiles = []*os.File{reader}
					err = cmd.Start()
					reader.Close()
					writer.Close()
					require.NoError(t, err)
				} else {
					cmd.Stdout = &output
					require.NoError(t, cmd.Start())
				}
				err := cmd.Wait()
				out := output.String()
				if phase == "closed-pipe" {
					require.NoError(t, err, out)
				} else {
					require.Equal(t, 130, cmd.ProcessState.ExitCode(), "%v: %s", err, out)
				}
				assert.Equal(t, 1, strings.Count(out, "agent started"))
				assert.Equal(t, 1, strings.Count(repo.Run("worktree", "list", "--porcelain"), "worktree "))
				assert.Equal(t, expected, repo.HeadSHA())
				assert.Empty(t, repo.Run("status", "--porcelain"))
				assert.NotContains(t, out, "Planning error:")
				assert.NotContains(t, out, "Will retry")
				assert.NotContains(t, out, "switching to backup")
			})
		}
		return
	}

	// Background CI shards inherit ignored SIGINT. Enable it in this child
	// so refine sees the same signal disposition as a foreground command.
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt, syscall.SIGHUP)
	defer signal.Stop(interrupt)

	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	registerTestBackup(t, &agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		t.Fatal("backup ran after interrupt")
		return "", nil
	}})
	base, head := os.Getenv("REFINE_BASE"), os.Getenv("REFINE_HEAD")
	if phase == "plan-only" {
		verdict := "F"
		job := storage.ReviewJob{ID: 7, GitRef: head, Branch: "feature", Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: &verdict}
		_ = clitest.NewMockDaemonBuilder(t).WithJobs([]storage.ReviewJob{job}).
			WithReview(job.ID, "High: missing cancellation check").
			WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
				clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{}})
			}).Build()
	} else {
		newRefineHistoryDaemon(t, head)
	}
	const name = "interrupt-refine-test"
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: name, ReviewFn: func(ctx context.Context, dir, _, _ string, _ io.Writer) (string, error) {
		fmt.Fprintln(os.Stderr, "agent started")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("unfinished"), 0o600))
		self, err := os.FindProcess(os.Getpid())
		require.NoError(t, err)
		if phase == "closed-pipe" {
			require.NoError(t, os.NewFile(3, "stdout reader").Close())
			_, err := fmt.Fprintln(os.Stdout, "progress")
			require.Error(t, err)
			return "fixed", nil
		}
		sig := os.Interrupt
		if phase == "hup" {
			sig = syscall.SIGHUP
		}
		require.NoError(t, self.Signal(sig))
		<-ctx.Done()
		return "", ctx.Err()
	}})
	cmd := RefineCmd()
	args := []string{"--since", base, "--agent", name}
	switch phase {
	case "plan-only":
		args = []string{"--all-branches", "--plan-only", "--agent", name}
	case "plan":
		args = append(args, "--plan")
	}
	cmd.SetArgs(args)
	err := cmd.Execute()
	if phase == "closed-pipe" {
		require.ErrorIs(t, err, syscall.EPIPE)
		os.Exit(0) // The test runner would write PASS to the closed pipe.
	}
	t.Fatalf("refine returned after interrupt: %v", err)
}

func TestRefineInterruptAtRelease(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix signals")
	}
	const child = "ROBOREV_TEST_REFINE_RELEASE"
	if os.Getenv(child) == "" {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRefineInterruptAtRelease$")
		cmd.Env = append(os.Environ(), child+"=1", "GOMAXPROCS=1")
		out, err := cmd.CombinedOutput()
		require.Equal(t, 130, cmd.ProcessState.ExitCode(), "%v: %s", err, out)
		return
	}
	// Enable SIGHUP even when the child inherits an ignored signal.
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, syscall.SIGHUP)
	defer signal.Stop(interrupt)

	self, err := os.FindProcess(os.Getpid())
	require.NoError(t, err)
	_, release := holdSignals(t.Context())
	if err := self.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	<-interrupt // Signal returns before delivery.
	release()
	t.Fatal("continued after interrupt")
}

func TestCoreActionRefineCommit(t *testing.T) {
	for _, mode := range []string{"terminal", "commit failure"} {
		t.Run(mode, func(t *testing.T) {
			clitest.ResetCLIUse(t)
			session.CLIOutputIsTerminal = func(io.Writer) bool { return true }
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			originalUnsafe := agent.AllowUnsafeAgents()
			originalDelay := postCommitWaitDelay
			postCommitWaitDelay = time.Millisecond
			t.Cleanup(func() {
				agent.SetAllowUnsafeAgents(originalUnsafe)
				postCommitWaitDelay = originalDelay
			})
			repo := clitest.CreateTestRepo(t, map[string]string{"main.go": "package main\n"})
			base := repo.HeadSHA()
			head := repo.CommitFile("next.go", "package main\n", "Add source")
			clitest.Chdir(t, repo.Dir)
			job := storage.ReviewJob{ID: 7, GitRef: head, Status: storage.JobStatusDone}
			review := &storage.Review{ID: 7, JobID: 7, Job: &job, Output: "High: missing cancellation", VerdictBool: testutil.ReviewFixtureVerdict("High: missing cancellation")}
			md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{OnReview: func(w http.ResponseWriter, _ *http.Request, _ *clitest.MockRefineState) bool {
				clitest.WriteJSON(w, review)
				return true
			}}, nil)
			md.State.Jobs[7], md.State.Reviews[head] = &job, review
			if mode == "commit failure" {
				require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, ".git", "hooks", "pre-commit"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
			}
			name := "core-action-refine-test"
			agent.RegisterForTest(t, &agent.FakeAgent{NameStr: name, ReviewFn: func(_ context.Context, dir, _, _ string, _ io.Writer) (string, error) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n// fixed\n"), 0o644))
				return "Fixed cancellation", nil
			}})
			args := []string{"refine", "--since", base, "--agent", name, "--max-iterations", "1", "--quiet", "--server", md.Server.URL}
			result := clitest.RunCLI(t, clitest.NewRoot(RefineCmd()), args...)
			if mode == "commit failure" {
				require.ErrorContains(t, result.Err, "failed to commit changes")
			} else {
				require.ErrorContains(t, result.Err, "max iterations")
			}
			expected := 0
			if mode == "terminal" {
				expected = 1
			}
			assert.Equal(t, strconv.Itoa(expected), repo.Run("rev-list", "--count", head+"..HEAD"))
			fixes := func() []string {
				var result []string
				for _, post := range rec.TelemetryPosts() {
					if strings.Contains(post.Body, `"finding_fixed"`) {
						result = append(result, post.Body)
					}
				}
				return result
			}
			if expected == 0 {
				clitest.DrainCLIReports()
			} else {
				// The fix report crosses the mock daemon socket.
				require.Eventually(t, func() bool { return len(fixes()) == expected }, 5*time.Second, 10*time.Millisecond)
			}
			require.Len(t, fixes(), expected)
		})
	}
}
