package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitcmd "go.kenn.io/kit/git/cmd"
	"go.kenn.io/kit/stacktest"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	gitpkg "go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/tokens"
)

const testWorkerID = "test-worker"

func TestApplyJobProvider(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "fixture-secret")
	cfg := openRouterConfig()
	base := agent.NewCodexAgent("codex").WithModel("openai/gpt-5-nano")
	selected, err := applyJobProvider(base, " openrouter ", "openai/gpt-5-nano", cfg)
	require.NoError(t, err)
	command := selected.CommandLine()
	assert.Contains(t, command, `model_provider="openrouter"`)
	assert.Contains(t, command, "openai/gpt-5-nano")
	assert.NotContains(t, command, "fixture-secret")
	pi, err := applyJobProvider(agent.NewPiAgent("pi"), "anthropic", "", cfg)
	require.NoError(t, err)
	assert.Equal(t, "anthropic", pi.(*agent.PiAgent).Provider)
	_, err = applyJobProvider(base, "unknown", "", cfg)
	require.ErrorContains(t, err, "unknown Codex provider")
}

func TestValidateExecutionProviderRequiresExplicitModelOnlyForCodex(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "fixture-secret")
	executable, err := os.Executable()
	require.NoError(t, err)
	cfg := openRouterConfig()
	cfg.PiCmd = executable
	cfg.CodexCmd = executable

	require.NoError(t, validateExecutionProvider(nil, cfg, "pi", "anthropic", ""))
	require.ErrorContains(t, validateExecutionProvider(nil, cfg, "codex", "openrouter", ""), "model is required")
	require.NoError(t, validateExecutionProvider(nil, cfg, "codex", "openrouter", "openai/gpt-5-nano"))
}

func TestPinnedCodexProviderDoesNotFailOver(t *testing.T) {
	pool := &WorkerPool{}
	job := &storage.ReviewJob{Agent: "codex", Provider: "openrouter", RequestedProvider: "openrouter", BackupAgent: "test"}
	assert.Empty(t, pool.resolveBackupAgent(job))
}

func TestSuccessfulCodexProviderOnlyClearsItsSignInStatus(t *testing.T) {
	t.Cleanup(func() { agent.ClearSignInNeeded("codex") })
	agent.MarkSignInNeeded("codex", "codex")
	cfg := config.DefaultConfig()
	cfg.Agent.Codex.Config = map[string]any{"model_provider": "azure"}
	clearSignInOnSuccess("codex", "openrouter", cfg)
	assert.True(t, agent.SignInNeeded("codex"))
	clearSignInOnSuccess("codex", "openai", cfg)
	assert.True(t, agent.SignInNeeded("codex"))
	clearSignInOnSuccess("codex", "", cfg)
	assert.False(t, agent.SignInNeeded("codex"))
}

// workerTestContext encapsulates the common setup for worker pool tests.
type workerTestContext struct {
	DB          *storage.DB
	TmpDir      string
	GitRepo     *testutil.TestRepo
	Repo        *storage.Repo
	Pool        *WorkerPool
	Broadcaster Broadcaster
}

type structuredWorkerTestAgent struct {
	name   string
	result jsontext.Value
	// prompt records the last prompt passed to ReviewWithSchema.
	prompt   string
	onPrompt func(string, string)
}

func (a *structuredWorkerTestAgent) Name() string { return a.name }
func (a *structuredWorkerTestAgent) Review(
	context.Context, string, string, string, io.Writer,
) (string, error) {
	return "", errors.New("unexpected prose review call")
}

func (a *structuredWorkerTestAgent) ReviewWithSchema(
	_ context.Context,
	repoPath, _, reviewPrompt string,
	_ jsontext.Value,
	_ io.Writer,
) (jsontext.Value, error) {
	a.prompt = reviewPrompt
	if a.onPrompt != nil {
		a.onPrompt(repoPath, reviewPrompt)
	}
	return a.result, nil
}

func (a *structuredWorkerTestAgent) WithReasoning(agent.ReasoningLevel) agent.Agent {
	return a
}
func (a *structuredWorkerTestAgent) WithAgentic(bool) agent.Agent { return a }
func (a *structuredWorkerTestAgent) WithModel(string) agent.Agent { return a }
func (a *structuredWorkerTestAgent) CommandLine() string          { return a.name }

// newWorkerTestContext creates a DB, repo, broadcaster, and worker pool with
// the given number of workers. Pass 0 to use the config default.
// workerStartTimeout bounds how long a test waits for processJob to reach
// its agent. Before the agent runs, job setup starts about 30 git processes.
// Across 623 jobs in failed Windows CI shards, setup took a median of 1.1 s,
// 4.4 s at the 99th percentile, and up to 6.7 s, so 5 s waits flaked.
const workerStartTimeout = 30 * time.Second

func newWorkerTestContext(t *testing.T, workers int) *workerTestContext {
	t.Helper()
	db, tmpDir := testutil.OpenTestDBWithDir(t)
	gitRepo := testutil.InitTestGitRepo(t, tmpDir)

	cfg := config.DefaultConfig()
	if workers > 0 {
		cfg.MaxWorkers = workers
	}

	repo, err := db.GetOrCreateRepo(tmpDir)
	require.NoError(t, err, "GetOrCreateRepo failed")

	b := NewBroadcaster()
	pool := NewWorkerPool(db, NewStaticConfig(cfg), cfg.MaxWorkers, b, nil, nil)
	pool.retryBackoff = 0 // keep retry-driven tests fast
	pool.tokenUsageIndexRetryWindow = 20 * time.Millisecond
	pool.tokenUsageIndexRetryInterval = time.Millisecond

	return &workerTestContext{
		DB:          db,
		TmpDir:      tmpDir,
		GitRepo:     gitRepo,
		Repo:        repo,
		Pool:        pool,
		Broadcaster: b,
	}
}

// createJobWithAgent enqueues a job for the given SHA and agent and returns it.
func (c *workerTestContext) createJobWithAgent(t *testing.T, sha, agent string) *storage.ReviewJob {
	t.Helper()
	commit, err := c.DB.GetOrCreateCommit(c.Repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err, "GetOrCreateCommit failed")
	job, err := c.DB.EnqueueJob(storage.EnqueueOpts{RepoID: c.Repo.ID, CommitID: commit.ID, GitRef: sha, Agent: agent})
	require.NoError(t, err, "EnqueueJob failed")
	return job
}

// createAndClaimJobWithAgent enqueues and claims a job with a specific agent.
func (c *workerTestContext) createAndClaimJobWithAgent(t *testing.T, sha, workerID, agent string) *storage.ReviewJob {
	t.Helper()
	job := c.createJobWithAgent(t, sha, agent)
	claimed, err := c.DB.ClaimJob(workerID)
	require.NoError(t, err, "ClaimJob failed")
	require.Equal(t, job.ID, claimed.ID)
	return claimed
}

// createJob enqueues a job for the given SHA and returns it.
func (c *workerTestContext) createJob(t *testing.T, sha string) *storage.ReviewJob {
	t.Helper()
	return c.createJobWithAgent(t, sha, "test")
}

// createAndClaimJob enqueues and claims a job, returning both.
func (c *workerTestContext) createAndClaimJob(t *testing.T, sha, workerID string) *storage.ReviewJob {
	t.Helper()
	return c.createAndClaimJobWithAgent(t, sha, workerID, "test")
}

// exhaustRetries exhausts retries for a job to simulate failure loop
func (c *workerTestContext) exhaustRetries(t *testing.T, job *storage.ReviewJob, workerID, agent string) *storage.ReviewJob {
	t.Helper()
	for i := range maxRetries {
		c.Pool.failOrRetryAgentContext(t.Context(), workerID, job, agent, "connection reset")
		reclaimed, err := c.DB.ClaimJob(workerID)
		require.False(t, err != nil || reclaimed == nil, "re-claim after retry %d: %v", i, err)
		job = reclaimed
	}
	return job
}

func (c *workerTestContext) assertJobPendingCancel(t *testing.T, jobID int64, expected bool) {
	t.Helper()
	assert.Equal(t, expected, c.Pool.IsJobPendingCancel(jobID), "IsJobPendingCancel(%d)", jobID)
}

// assertJobStatus fetches the job by ID and asserts its status matches want.
// Returns the fetched job for further assertions on other fields.
func (c *workerTestContext) assertJobStatus(t *testing.T, jobID int64, want storage.JobStatus) *storage.ReviewJob {
	t.Helper()
	job, err := c.DB.GetJobByID(jobID)
	require.NoError(t, err, "GetJobByID(%d)", jobID)
	require.Equal(t, want, job.Status, "job %d status", jobID)
	return job
}

// startPool starts the worker pool and returns it for chaining.
func (c *workerTestContext) startPool() {
	c.Pool.Start()
}

// reconfigurePool replaces the pool with a new one using the given config
// and 1 worker, preserving the existing DB and broadcaster.
func (c *workerTestContext) reconfigurePool(cfg *config.Config) {
	c.Pool = NewWorkerPool(c.DB, NewStaticConfig(cfg), 1, c.Broadcaster, nil, nil)
	c.Pool.retryBackoff = 0
}

func requireOutputChannelClosed(t *testing.T, ch <-chan OutputLine) {
	t.Helper()
	closed := false
	for draining := true; draining; {
		select {
		case _, ok := <-ch:
			closed = !ok
			draining = !closed
		default:
			draining = false
		}
	}
	require.True(t, closed, "job output channel remained open")
}

func TestSubscribeJobOutputClosesLateTerminalSubscription(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createJob(t, "terminal-output")
	setJobStatus(t, tc.DB, job.ID, storage.JobStatusDone)

	_, ch, cancel := tc.Pool.SubscribeJobOutput(job.ID)
	defer cancel()

	requireOutputChannelClosed(t, ch)
	assert.False(t, tc.Pool.HasJobOutput(job.ID))
}

func TestWorkerPoolConcurrency(t *testing.T) {
	t.Parallel()
	const workers = 4
	tc := newWorkerTestContext(t, workers)

	const agentName = "worker-concurrency-blocking"
	started := make(chan struct{}, workers+1)
	release := make(chan struct{})
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
			started <- struct{}{}
			select {
			case <-release:
				return `{"schema_version":4,"summary":"No issues found.","verdict":"pass","findings":[]}`, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
	})

	// Task jobs carry their prompt, so workers reach the agent without the
	// dozens of git commands a commit review runs first. On a loaded Windows
	// runner those commands took longer than the wait below.
	for range workers + 1 {
		_, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
			RepoID:  tc.Repo.ID,
			GitRef:  "prompt",
			Agent:   agentName,
			Prompt:  "Review this codebase",
			JobType: storage.JobTypeTask,
		})
		require.NoError(t, err)
	}

	tc.startPool()
	defer tc.Pool.Stop()
	defer close(release)

	for range workers {
		testutil.ReceiveWithTimeout(t, started, 10*time.Second)
	}
	assert.Equal(t, workers, tc.Pool.ActiveWorkers())
}

func TestWorkerPoolPendingCancellation(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "pending-cancel", testWorkerID)

	// Don't start the pool - test pending cancellation manually
	assert.True(t, tc.Pool.CancelJob(job.ID), "CancelJob should return true for valid running job")

	tc.assertJobPendingCancel(t, job.ID, true)

	canceled := false
	tc.Pool.registerRunningJob(job.ID, func() { canceled = true }, time.Time{}, nil)

	assert.True(t, canceled, "Job should have been canceled immediately on registration")

	tc.assertJobPendingCancel(t, job.ID, false)
}

func TestWorkerPoolPendingCancellationAfterDBCancel(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "api-cancel-race", testWorkerID)

	// Simulate the API path: db.CancelJob first
	require.NoError(t, tc.DB.CancelJob(job.ID), "db.CancelJob failed")

	jobAfterDBCancel := tc.assertJobStatus(t, job.ID, storage.JobStatusCanceled)
	require.NotEmpty(t, jobAfterDBCancel.WorkerID)

	assert.True(t, tc.Pool.CancelJob(job.ID), "CancelJob should return true for canceled-but-claimed job")

	tc.assertJobPendingCancel(t, job.ID, true)

	canceled := false
	tc.Pool.registerRunningJob(job.ID, func() { canceled = true }, time.Time{}, nil)

	assert.True(t, canceled, "Job should have been canceled immediately on registration")
}

func TestWorkerStoresStructuredCustomReviewWithEveryFinding(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	agentName := "structured-review-test"
	agent.RegisterForTest(t, &structuredWorkerTestAgent{
		name: agentName,
		result: jsontext.Value(`{
  "schema_version":4,
  "summary":"Review complete.",
  "verdict":"fail",
  "findings":[
    {"severity":"high","kind":"defect","confidence":0.9,"problem":"State diverges.","fix":"Use one owner.","file":null,"start_line":null,"end_line":null},
    {"severity":"low","kind":"improvement","confidence":0.5,"problem":"Name is vague.","fix":"Rename it.","file":null,"start_line":null,"end_line":null}
  ]
}`),
	})
	require.NoError(t, os.WriteFile(
		filepath.Join(tc.TmpDir, "custom-review.md"),
		[]byte("Review state ownership."), 0o644,
	))
	cfg := config.DefaultConfig()
	cfg.Review.Types = map[string]config.ReviewTypeSpec{
		"custom-state": {Template: "custom-review.md"},
	}
	tc.Pool.cfgGetter = NewStaticConfig(cfg)

	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createJobWithAgent(t, sha, agentName)
	_, err := tc.DB.ExecContext(t.Context(),
		`UPDATE review_jobs SET review_type = ?, min_severity = ? WHERE id = ?`,
		"custom-state", "high", job.ID,
	)
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)

	tc.Pool.processJob(testWorkerID, claimed)

	stored, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Contains(t, stored.Output, "State diverges.")
	assert.Contains(t, stored.Output, "Name is vague.", "findings below the threshold stay in the review")
	require.NotNil(t, stored.VerdictBool)
	assert.Equal(t, 0, *stored.VerdictBool, "the high finding fails the review")
}

func registerUnreadableDiffAgent(t *testing.T, name string) {
	t.Helper()
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: name,
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			return "I am unable to read the diff file because it is ignored by configured ignore patterns.", nil
		},
	})
}

func TestWorkerFailsReviewWithoutVerdictKeepingOutput(t *testing.T) {
	t.Parallel()
	const agentName = "unreadable-diff-test"
	registerUnreadableDiffAgent(t, agentName)

	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, agentName)

	tc.Pool.processJob(testWorkerID, job)

	assert := assert.New(t)
	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.True(strings.HasPrefix(updated.Error, review.NoVerdictErrorPrefix), updated.Error)
	assert.Contains(updated.Error, "review produced no recognizable verdict")
	assert.Contains(updated.Error, "unable to read the diff file")
	assert.Equal(0, updated.RetryCount, "no-verdict output must not burn same-agent retries")
	_, err := tc.DB.GetReviewByJobID(job.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestWorkerFailsOverReviewWithoutVerdictWithoutRetry(t *testing.T) {
	t.Parallel()
	const agentName = "unreadable-diff-failover-test"
	registerUnreadableDiffAgent(t, agentName)

	tc := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	cfg.DefaultBackupAgent = "test"
	tc.reconfigurePool(cfg)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, agentName)

	tc.Pool.processJob(testWorkerID, job)

	assert := assert.New(t)
	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert.Equal("test", updated.Agent)
	assert.Equal(0, updated.RetryCount)
}

func TestWorkerUsesConfiguredSeverityForStructuredVerdict(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	agentName := "structured-review-config-severity-test"
	agent.RegisterForTest(t, &structuredWorkerTestAgent{
		name: agentName,
		result: jsontext.Value(`{
	  "schema_version":4,
	  "summary":"High: no actionable findings.",
	  "verdict":"pass",
  "findings":[
    {"severity":"low","kind":"improvement","confidence":0.5,"problem":"Name is vague.","fix":"Rename it.","file":null,"start_line":null,"end_line":null}
  ]
}`),
	})
	require.NoError(t, os.WriteFile(
		filepath.Join(tc.TmpDir, "custom-review.md"),
		[]byte("Review state ownership."), 0o644,
	))
	cfg := config.DefaultConfig()
	cfg.ReviewMinSeverity = "high"
	cfg.AutoClosePassingReviews = true
	cfg.Review.Types = map[string]config.ReviewTypeSpec{
		"custom-state": {Template: "custom-review.md"},
	}
	tc.Pool.cfgGetter = NewStaticConfig(cfg)
	_, eventCh := tc.Broadcaster.Subscribe("")

	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createJobWithAgent(t, sha, agentName)
	_, err := tc.DB.ExecContext(t.Context(),
		`UPDATE review_jobs SET review_type = ? WHERE id = ?`,
		"custom-state", job.ID,
	)
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)

	tc.Pool.processJob(testWorkerID, claimed)

	stored, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.VerdictBool)
	assert.Equal(t, 1, *stored.VerdictBool)
	assert.True(t, stored.Closed)
	assert.Equal(t, "high", stored.Job.MinSeverity)

	_, ok := waitForEvent(t, eventCh, time.Second)
	require.True(t, ok, "expected review.started event")
	completed, ok := waitForEvent(t, eventCh, time.Second)
	require.True(t, ok, "expected review.completed event")
	assert.Equal(t, "P", completed.Verdict)
}

func TestCanceledJobCannotRerunUntilBlockedAgentExits(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	started := make(chan struct{})
	cancelObserved := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	var releaseOnce sync.Once
	releaseAgent := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseAgent()
		<-finished
	})

	agentName := "blocked-cancel-rerun"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
			close(started)
			<-ctx.Done()
			close(cancelObserved)
			<-release
			return "", ctx.Err()
		},
	})

	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, agentName)
	go func() {
		defer close(finished)
		tc.Pool.processJob(testWorkerID, job)
	}()

	<-started
	require.NoError(t, tc.DB.CancelJob(job.ID))
	require.True(t, tc.Pool.CancelJob(job.ID))
	<-cancelObserved

	require.ErrorIs(t, tc.DB.ReenqueueJob(job.ID, storage.ReenqueueOpts{}), sql.ErrNoRows)

	releaseAgent()
	<-finished
	updated, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Empty(t, updated.WorkerID)
	require.NoError(t, tc.DB.ReenqueueJob(job.ID, storage.ReenqueueOpts{}))
}

func TestWorkerPoolCancelInvalidJob(t *testing.T) {
	db := testutil.OpenTestDB(t)

	cfg := config.DefaultConfig()
	broadcaster := NewBroadcaster()
	pool := NewWorkerPool(db, NewStaticConfig(cfg), 1, broadcaster, nil, nil)

	assert.False(t, pool.CancelJob(99999), "CancelJob should return false for non-existent job")

	assert.False(t, pool.IsJobPendingCancel(99999), "Non-existent job should not be added to pendingCancels")
}

func TestWorkerPoolCancelJobFinishedDuringWindow(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "finish-window", testWorkerID)

	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, job.ID, "test", "prompt", "output"), "CompleteJob failed")

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)

	assert.False(t, tc.Pool.CancelJob(job.ID), "CancelJob should return false for completed job")

	assert.False(t, tc.Pool.IsJobPendingCancel(job.ID), "Completed job should not be added to pendingCancels")
}

func TestWorkerPoolCancelJobRegisteredDuringCheck(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "register-during", testWorkerID)

	canceled := false
	tc.Pool.registerRunningJob(job.ID, func() { canceled = true }, time.Time{}, nil)

	assert.True(t, tc.Pool.CancelJob(job.ID), "CancelJob should return true for registered job")

	assert.True(t, canceled, "Job should have been canceled")

	tc.assertJobPendingCancel(t, job.ID, false)
}

func TestWorkerPoolCancelJobConcurrentRegister(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "concurrent-register", testWorkerID)

	var canceled atomic.Int32
	cancelFunc := func() { canceled.Add(1) }

	tc.Pool.testHookAfterSecondCheck = func() {
		tc.Pool.registerRunningJob(job.ID, cancelFunc, time.Time{}, nil)
	}

	result := tc.Pool.CancelJob(job.ID)

	assert.True(t, result, "CancelJob should return true")
	assert.Equal(t, int32(1), canceled.Load(), "Job should have been canceled exactly once")
}

func TestWorkerCIPanelMemberRunsAgainstReviewedHeadWorktree(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())

	db := testutil.OpenTestDB(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("go.mod", "module github.com/wesm/middleman\n", "old module")
	staleHead := repo.HeadSHA()
	baseSHA := repo.CommitFile("README.md", "base\n", "base")
	repo.CommitFile("go.mod", "module go.kenn.io/middleman\n", "module migration")
	headSHA := repo.CommitFile("internal/testenv/forgeguard/forgeguard.go", "package forgeguard\n", "guard")
	repo.Checkout("--detach", staleHead)

	storedRepo, err := db.GetOrCreateRepo(repo.Path(), "https://github.com/kenn-io/middleman.git")
	require.NoError(t, err)

	const agentName = "ci-module-reader"
	var (
		agentRepoPath string
		agentHead     string
		moduleLine    string
	)
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, reviewPrompt string, output io.Writer) (string, error) {
			agentRepoPath = repoPath
			headOut, err := exec.CommandContext(ctx, "git", "-C", repoPath, "rev-parse", "HEAD").Output()
			if err != nil {
				return "", err
			}
			agentHead = strings.TrimSpace(string(headOut))
			data, err := os.ReadFile(filepath.Join(repoPath, "go.mod"))
			if err != nil {
				return "", err
			}
			moduleLine = strings.TrimSpace(string(data))
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})

	gitRef := baseSHA + ".." + headSHA
	created, members, _, err := db.CreateCIPanelRun("kenn-io/middleman", 20446, headSHA,
		[]storage.EnqueueOpts{{
			RepoID:           storedRepo.ID,
			GitRef:           gitRef,
			Agent:            agentName,
			JobType:          storage.JobTypeRange,
			PanelName:        "ci",
			PanelMemberName:  "module-reader",
			PanelMemberIndex: 0,
		}},
		storage.EnqueueOpts{RepoID: storedRepo.ID, GitRef: gitRef, Agent: "test", PanelName: "ci"},
	)
	require.NoError(t, err)
	require.True(t, created)
	require.Len(t, members, 1)

	broadcaster := NewBroadcaster()
	_, eventCh := broadcaster.Subscribe("")
	pool := NewWorkerPool(db, NewStaticConfig(config.DefaultConfig()), 1, broadcaster, nil, nil)
	claimed, err := db.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, members[0].ID, claimed.ID)

	pool.processJob(testWorkerID, claimed)

	startedEvent, ok := waitForEvent(t, eventCh, time.Second)
	require.True(t, ok, "expected review.started event")
	require.Equal(t, "review.started", startedEvent.Type)
	assert.Empty(t, startedEvent.WorktreePath, "CI exact worktree should not be exposed to hooks or event consumers")
	completedEvent, ok := waitForEvent(t, eventCh, time.Second)
	require.True(t, ok, "expected review.completed event")
	require.Equal(t, "review.completed", completedEvent.Type)
	assert.Empty(t, completedEvent.WorktreePath, "CI exact worktree should not be exposed to hooks or event consumers")

	stored := repo.RevParse("HEAD")
	assert.Equal(t, staleHead, stored, "shared CI clone checkout should not move")
	assert.Equal(t, headSHA, agentHead, "agent should run in a checkout of the reviewed PR head")
	assert.Equal(t, "module go.kenn.io/middleman", moduleLine)
	assert.NotEqual(t, repo.Path(), agentRepoPath, "agent should not run in the stale shared clone")
	require.NotEmpty(t, agentRepoPath)
	_, statErr := os.Stat(agentRepoPath)
	require.ErrorIs(t, statErr, os.ErrNotExist, "temporary CI worktree should be removed after the job")
	tcJob, err := db.GetJobByID(claimed.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusDone, tcJob.Status)
}

func TestWorkerCIPanelPromptSnapshotUsesTrustedConfigAndAgentCheckout(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())

	db := testutil.OpenTestDB(t)
	repo := testutil.NewGitRepo(t)
	baseSHA := repo.CommitFile("README.md", "base\n", "base")
	repo.Checkout("-b", "pr-head")
	var big strings.Builder
	for range 400 {
		big.WriteString(strings.Repeat("large diff content ", 8))
		big.WriteString("\n")
	}
	headSHA := repo.CommitFiles(map[string]string{
		".roborev.toml": "exclude_patterns = [\"secret.txt\"]\nsnapshot_dir = \"pr-controlled-snapshots\"\n",
		"secret.txt":    "SECRET_SENTINEL_FROM_PR\n",
		"big.txt":       big.String(),
	}, "pr adds untrusted config and files")
	repo.Checkout("main")

	storedRepo, err := db.GetOrCreateRepo(repo.Path(), "https://github.com/acme/api.git")
	require.NoError(t, err)

	const agentName = "ci-snapshot-reader"
	var (
		agentRepoPath   string
		snapshotPath    string
		snapshotContent string
	)
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, reviewPrompt string, output io.Writer) (string, error) {
			agentRepoPath = repoPath
			files, err := filepath.Glob(filepath.Join(repoPath, ".roborev", "*", "prompt.md"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			snapshotPath = files[0]
			assert.Contains(t, reviewPrompt, "Read the complete task prompt")
			data, err := os.ReadFile(snapshotPath)
			if err != nil {
				return "", err
			}
			snapshotContent = string(data)
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})

	cfg := config.DefaultConfig()
	cfg.DefaultMaxPromptSize = 10000
	gitRef := baseSHA + ".." + headSHA
	created, members, _, err := db.CreateCIPanelRun("acme/api", 104, headSHA,
		[]storage.EnqueueOpts{{
			RepoID:           storedRepo.ID,
			GitRef:           gitRef,
			Agent:            agentName,
			JobType:          storage.JobTypeRange,
			PanelName:        "ci",
			PanelMemberName:  "snapshot-reader",
			PanelMemberIndex: 0,
		}},
		storage.EnqueueOpts{RepoID: storedRepo.ID, GitRef: gitRef, Agent: "test", PanelName: "ci"},
	)
	require.NoError(t, err)
	require.True(t, created)
	require.Len(t, members, 1)

	pool := NewWorkerPool(db, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil)
	claimed, err := db.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, members[0].ID, claimed.ID)

	pool.processJob(testWorkerID, claimed)

	job, err := db.GetJobByID(claimed.ID)
	require.NoError(t, err)
	require.Equal(t, storage.JobStatusDone, job.Status)
	require.NotEqual(t, repo.Path(), agentRepoPath, "agent should still run in the exact PR-head worktree")
	require.NotEmpty(t, snapshotPath)
	snapshotRoot := filepath.Clean(filepath.Dir(filepath.Dir(snapshotPath)))
	assert.Equal(t, filepath.Join(agentRepoPath, ".roborev"), snapshotRoot,
		"CI snapshots should be created where the exact-checkout agent can read them")
	assert.NotContains(t, snapshotPath, "pr-controlled-snapshots",
		"PR-head snapshot_dir must not control CI snapshot placement")
	assert.Contains(t, snapshotContent, "SECRET_SENTINEL_FROM_PR",
		"PR-head exclude_patterns must not suppress files from CI diff snapshots")
}

func TestCleanupStaleCIWorktreesRemovesOrphanedDetachedWorktree(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())

	repo := testutil.NewGitRepo(t)
	headSHA := repo.CommitFile("marker.txt", "head\n", "head")

	pool := NewWorkerPool(nil, NewStaticConfig(config.DefaultConfig()), 1, NewBroadcaster(), nil, nil)
	worktreeDir, normalCleanup, err := pool.createExactCheckout(t.Context(), testWorkerID, &storage.ReviewJob{
		ID:       42,
		RepoPath: repo.Path(),
		GitRef:   headSHA,
	}, gitcmd.Runner{})
	require.NoError(t, err)
	require.NotEmpty(t, worktreeDir)
	require.NotNil(t, normalCleanup)
	t.Cleanup(func() {
		if _, err := os.Stat(worktreeDir); err == nil {
			normalCleanup()
		}
	})
	markerPath, err := ciWorktreeMarkerPath(worktreeDir)
	require.NoError(t, err)
	assert.FileExists(t, markerPath)
	_, rootMarkerErr := os.Stat(filepath.Join(worktreeDir, ciWorktreeRepoMarker))
	require.ErrorIs(t, rootMarkerErr, os.ErrNotExist, "CI marker should not be agent-visible in the worktree")

	normalizedWorktreeDir := normalizeGitListPath(t, worktreeDir)
	listBefore := repo.Run("worktree", "list", "--porcelain")
	require.Contains(t, normalizeGitListOutput(listBefore), normalizedWorktreeDir)

	require.NoError(t, cleanupStaleCIWorktrees(t.Context()))

	_, statErr := os.Stat(worktreeDir)
	require.ErrorIs(t, statErr, os.ErrNotExist, "stale CI worktree directory should be removed")
	listAfter := repo.Run("worktree", "list", "--porcelain")
	assert.NotContains(t, normalizeGitListOutput(listAfter), normalizedWorktreeDir)
}

func normalizeGitListPath(t *testing.T, path string) string {
	t.Helper()
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return filepath.ToSlash(filepath.Clean(path))
}

func normalizeGitListOutput(output string) string {
	return filepath.ToSlash(strings.ReplaceAll(output, "\\", "/"))
}

func TestWorkerCIPanelMembersAtDifferentHeadsRunConcurrentlyInSeparateWorktrees(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())

	db := testutil.OpenTestDB(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("go.mod", "module example.com/ci\n", "module")
	staleHead := repo.HeadSHA()
	baseSHA := repo.CommitFile("README.md", "base\n", "base")
	headA := repo.CommitFile("marker.txt", "A\n", "marker A")
	headB := repo.CommitFile("marker.txt", "B\n", "marker B")
	repo.Checkout("--detach", staleHead)

	storedRepo, err := db.GetOrCreateRepo(repo.Path(), "https://github.com/acme/api.git")
	require.NoError(t, err)

	const agentName = "ci-concurrent-reader"
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var mu sync.Mutex
	seenMarkers := map[string]string{}
	seenPaths := map[string]string{}
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, reviewPrompt string, output io.Writer) (string, error) {
			headOut, err := exec.CommandContext(ctx, "git", "-C", repoPath, "rev-parse", "HEAD").Output()
			if err != nil {
				return "", err
			}
			head := strings.TrimSpace(string(headOut))
			data, err := os.ReadFile(filepath.Join(repoPath, "marker.txt"))
			if err != nil {
				return "", err
			}
			mu.Lock()
			seenMarkers[head] = strings.TrimSpace(string(data))
			seenPaths[head] = repoPath
			mu.Unlock()
			started <- struct{}{}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-release:
			}
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})

	createRun := func(pr int, head, gitRef string) *storage.ReviewJob {
		t.Helper()
		created, members, _, err := db.CreateCIPanelRun("acme/api", pr, head,
			[]storage.EnqueueOpts{{
				RepoID:           storedRepo.ID,
				GitRef:           gitRef,
				Agent:            agentName,
				JobType:          storage.JobTypeRange,
				PanelName:        "ci",
				PanelMemberName:  fmt.Sprintf("reader-%d", pr),
				PanelMemberIndex: 0,
			}},
			storage.EnqueueOpts{RepoID: storedRepo.ID, GitRef: gitRef, Agent: "test", PanelName: "ci"},
		)
		require.NoError(t, err)
		require.True(t, created)
		require.Len(t, members, 1)
		return members[0]
	}
	memberA := createRun(1, headA, baseSHA+".."+headA)
	memberB := createRun(2, headB, headA+".."+headB)

	claimedA, err := db.ClaimJob("worker-ci-a")
	require.NoError(t, err)
	require.NotNil(t, claimedA)
	require.Equal(t, memberA.ID, claimedA.ID)
	claimedB, err := db.ClaimJob("worker-ci-b")
	require.NoError(t, err)
	require.NotNil(t, claimedB)
	require.Equal(t, memberB.ID, claimedB.ID)

	pool := NewWorkerPool(db, NewStaticConfig(config.DefaultConfig()), 2, NewBroadcaster(), nil, nil)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		pool.processJob("worker-ci-a", claimedA)
	}()
	go func() {
		defer wg.Done()
		pool.processJob("worker-ci-b", claimedB)
	}()
	workersDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(workersDone)
	}()

	var releaseOnce sync.Once
	releaseAgents := func() {
		releaseOnce.Do(func() { close(release) })
	}
	defer func() {
		releaseAgents()
		select {
		case <-workersDone:
		case <-time.After(30 * time.Second):
			stacktest.Dump(t)
			t.Log("timed out waiting for concurrent CI workers to finish")
		}
	}()

	deadline := time.After(30 * time.Second)
	for received := range 2 {
		select {
		case <-started:
		case <-deadline:
			stacktest.Dump(t)
			require.Equal(t, 2, received, "timed out waiting for concurrent CI agents to start")
		}
	}
	releaseAgents()
	<-workersDone

	mu.Lock()
	assert.Equal(t, "A", seenMarkers[headA])
	assert.Equal(t, "B", seenMarkers[headB])
	assert.NotEqual(t, seenPaths[headA], seenPaths[headB])
	mu.Unlock()
	assert.Equal(t, staleHead, repo.RevParse("HEAD"), "shared CI clone checkout should not move")
	for _, id := range []int64{claimedA.ID, claimedB.ID} {
		job, err := db.GetJobByID(id)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusDone, job.Status)
	}
}

type sessionStreamingTestAgent struct {
	name       string
	streamLine string
	sessionCLI string
	sessionID  string
	resumeErr  error
	state      *sessionStreamingTestAgentState
}

type sessionStreamingTestAgentState struct {
	mu              sync.Mutex
	observedSession string
	reviewDir       string // repoPath passed to Review
	checkedDir      string // dir passed to CheckSessionResume
}

func (a *sessionStreamingTestAgent) Name() string { return a.name }

func (a *sessionStreamingTestAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	if a.state != nil {
		a.state.mu.Lock()
		a.state.observedSession = a.sessionID
		a.state.reviewDir = repoPath
		a.state.mu.Unlock()
	}
	if output != nil {
		if _, err := io.WriteString(output, a.streamLine+"\n"); err != nil {
			return "", err
		}
	}
	return string(testutil.ReviewFixtureJSON("No issues found.")), nil
}

func (a *sessionStreamingTestAgent) WithReasoning(level agent.ReasoningLevel) agent.Agent {
	return a
}

func (a *sessionStreamingTestAgent) WithAgentic(agentic bool) agent.Agent {
	return a
}

func (a *sessionStreamingTestAgent) WithModel(model string) agent.Agent {
	return a
}

func (a *sessionStreamingTestAgent) CommandLine() string { return a.name }
func (a *sessionStreamingTestAgent) SessionCLI() string  { return a.sessionCLI }
func (a *sessionStreamingTestAgent) WithSessionID(sessionID string) agent.Agent {
	clone := *a
	clone.sessionID = sessionID
	return &clone
}

func (a *sessionStreamingTestAgent) CheckSessionResume(sessionID, dir string) error {
	if a.state != nil {
		a.state.mu.Lock()
		a.state.checkedDir = dir
		a.state.mu.Unlock()
	}
	return a.resumeErr
}

func TestProcessJob_UnresumableSessionStartsFresh(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		resumeErr  error
		wantResume bool
	}{
		{name: "unresumable", resumeErr: errors.New("recorded in another directory")},
		{name: "resumable", wantResume: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tcxt := newWorkerTestContext(t, 1)
			sha := testutil.GetHeadSHA(t, tcxt.TmpDir)
			agentName := "session-precheck-" + tc.name
			state := &sessionStreamingTestAgentState{}
			agent.RegisterForTest(t, &sessionStreamingTestAgent{name: agentName, sessionCLI: "precheck", resumeErr: tc.resumeErr, state: state})

			linked := filepath.Join(t.TempDir(), "linked")
			tcxt.GitRepo.RunGit("worktree", "add", "--detach", linked)
			job := tcxt.createJobWithAgent(t, sha, agentName)
			_, err := tcxt.DB.ExecContext(t.Context(), `UPDATE review_jobs SET session_id='old-session', session_cli='precheck', session_resumed=1, resume_source_job_uuid=?, worktree_path=? WHERE id=?`, uuid.New().String(), linked, job.ID)
			require.NoError(t, err)
			claimed, err := tcxt.DB.ClaimJob(testWorkerID)
			require.NoError(t, err)
			require.Equal(t, "old-session", claimed.SessionID)
			tcxt.Pool.processJob(testWorkerID, claimed)

			updated := tcxt.assertJobStatus(t, job.ID, storage.JobStatusDone)
			state.mu.Lock()
			observed, reviewDir, checkedDir := state.observedSession, state.reviewDir, state.checkedDir
			state.mu.Unlock()
			// The check must ask about the directory the agent runs in.
			assert.Equal(t, reviewDir, checkedDir)
			assert.NotEqual(t, tcxt.TmpDir, checkedDir, "the job's worktree, not its repository")
			var resumed bool
			var source sql.NullString
			require.NoError(t, tcxt.DB.QueryRowContext(t.Context(), `SELECT session_resumed, resume_source_job_uuid FROM review_jobs WHERE id=?`, job.ID).Scan(&resumed, &source))
			if tc.wantResume {
				assert.True(t, source.Valid, "a resumed job keeps its resume source")
				assert.Equal(t, "old-session", observed)
				assert.Equal(t, "old-session", updated.SessionID)
				assert.True(t, resumed)
				return
			}
			assert.Empty(t, observed, "an unresumable session must not reach the agent")
			assert.Empty(t, updated.SessionID)
			assert.False(t, resumed)
			assert.False(t, source.Valid, "a cleared session must not keep its resume source")
		})
	}
}

func TestProcessJob_CapturesSessionID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		streamLine string
		want       string
	}{
		{
			name:       "claude session_id",
			streamLine: `{"type":"system","subtype":"init","session_id":"claude-session-123"}`,
			want:       "claude-session-123",
		},
		{
			name:       "codex thread_id",
			streamLine: `{"type":"thread.started","thread_id":"codex-thread-456"}`,
			want:       "codex-thread-456",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tcxt := newWorkerTestContext(t, 1)
			sha := testutil.GetHeadSHA(t, tcxt.TmpDir)
			agentName := fmt.Sprintf("session-stream-%s", strings.ReplaceAll(tc.name, " ", "-"))
			agent.RegisterForTest(t, &sessionStreamingTestAgent{name: agentName, streamLine: tc.streamLine})

			job := tcxt.createAndClaimJobWithAgent(t, sha, testWorkerID, agentName)
			tcxt.Pool.processJob(testWorkerID, job)

			updated := tcxt.assertJobStatus(t, job.ID, storage.JobStatusDone)
			require.Equal(t, tc.want, updated.SessionID, "session_id=%q, want %q", updated.SessionID, tc.want)

			review, err := tcxt.DB.GetReviewByJobID(job.ID)
			require.NoError(t, err, "GetReviewByJobID")
			require.NotNil(t, review.Job)
			require.Equal(t, tc.want, review.Job.SessionID, "review job session_id=%q, want %q", review.Job.SessionID, tc.want)
		})
	}
}

func TestProcessJob_FetchesConfiguredSessionUsageEndpoint(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	sessionID := "codex:thread/789"

	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		assert.Equal(t, http.MethodGet, r.Method)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"session_id":"codex:thread/789","agent":"codex",`+
			`"project":"roborev","total_output_tokens":28800,`+
			`"peak_context_tokens":118000,"has_token_data":true,`+
			`"cost_usd":0.42,"has_cost":true}`)
	}))
	t.Cleanup(server.Close)

	cfg := config.DefaultConfig()
	cfg.Cost.Endpoint = server.URL + "/api/v1/sessions/{session_id}/usage"
	cfg.Cost.Timeout = "1s"
	tc.reconfigurePool(cfg)

	agentName := "configured-session-usage-endpoint"
	agent.RegisterForTest(t, &sessionStreamingTestAgent{
		name:       agentName,
		streamLine: fmt.Sprintf(`{"type":"thread.started","thread_id":%q}`, sessionID),
	})

	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, agentName)
	tc.Pool.processJob(testWorkerID, job)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.Equal(t, sessionID, updated.SessionID)
	assert.Equal(t, "/api/v1/sessions/codex:thread%2F789/usage", gotPath)

	usage := tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.Equal(t, int64(28800), usage.OutputTokens)
	assert.Equal(t, int64(118000), usage.PeakContextTokens)
	assert.True(t, usage.HasCost)
	assert.InDelta(t, 0.42, usage.CostUSD, 1e-9)
}

func TestProcessJob_UsageEndpointFailureKeepsCompletedJob(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	sessionID := "codex:thread/fail"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"code":"usage_query_failed"}}`, http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	cfg := config.DefaultConfig()
	cfg.Cost.Endpoint = server.URL + "/api/v1/sessions/{session_id}/usage"
	cfg.Cost.Timeout = "1s"
	tc.reconfigurePool(cfg)

	agentName := "failing-session-usage-endpoint"
	agent.RegisterForTest(t, &sessionStreamingTestAgent{
		name:       agentName,
		streamLine: fmt.Sprintf(`{"type":"thread.started","thread_id":%q}`, sessionID),
	})

	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, agentName)
	tc.Pool.processJob(testWorkerID, job)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.Equal(t, sessionID, updated.SessionID)
	assert.Empty(t, updated.TokenUsage)
}

// captureTokenUsageForSession collects and stores usage in one step, the way
// completion does across its attempt transition.
func (wp *WorkerPool) captureTokenUsageForSession(
	ctx context.Context, workerID string, job *storage.ReviewJob, capturedSession string,
) {
	wp.storeTokenUsageForSession(
		workerID, job, wp.collectTokenUsageForSession(ctx, workerID, job, capturedSession),
	)
}

// A new attempt registers for cancellation and timeout only after it takes the
// attempt lock, so a slow usage lookup while completing another job must not
// hold that lock.
func TestProcessJobFetchesTokenUsageOutsideAttemptLock(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	const agentName = "slow-usage-lookup"
	agent.RegisterForTest(t, &sessionStreamingTestAgent{
		name:       agentName,
		streamLine: `{"type":"thread.started","thread_id":"slow-usage-session"}`,
	})

	fetching, finishFetch := make(chan struct{}), make(chan struct{})
	var finishOnce sync.Once
	unblockFetch := func() { finishOnce.Do(func() { close(finishFetch) }) }
	t.Cleanup(unblockFetch)
	tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
		close(fetching)
		<-finishFetch
		return &tokens.Usage{CostUSD: 0.05, HasCost: true}, nil
	}

	first := tc.createAndClaimJobWithAgent(t, sha, "worker-a", agentName)
	processed := make(chan struct{})
	go func() {
		defer close(processed)
		tc.Pool.processJob("worker-a", first)
	}()
	select {
	case <-fetching:
	case <-processed:
		require.FailNow(t, "job completed without looking up token usage")
	}

	next := tc.createAndClaimJobWithAgent(t, sha, "worker-b", "test")
	// Wall-clock bound: StartJobAttempt reads the claimed row from SQLite.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release, err := tc.DB.StartJobAttempt(ctx, next, "worker-b", cancel)
	require.NoError(t, err, "the next attempt waited for the usage lookup")
	release()

	unblockFetch()
	<-processed
	updated := tc.assertJobStatus(t, first.ID, storage.JobStatusDone)
	assert.Contains(t, updated.TokenUsage, `"cost_usd":0.05`)
}

func TestCaptureTokenUsageForSessionUsesCodexJobLog(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, job.ID, "codex", "prompt", "No issues found."))

	writeCodexUsageLog(t, job, "thread-123", 79150, 2560, 3389)

	tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
		return &tokens.Usage{CostUSD: 0.42, HasCost: true}, nil
	}

	tc.Pool.captureTokenUsageForSession(
		t.Context(), testWorkerID, job, "thread-123",
	)

	updated, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.Equal(t, int64(79150), usage.InputTokens)
	assert.Equal(t, int64(2560), usage.CachedInputTokens)
	assert.Equal(t, int64(3389), usage.OutputTokens)
	assert.True(t, usage.HasCost)
	assert.InDelta(t, 0.42, usage.CostUSD, 1e-9)
	assert.Equal(t, "job_log_turn_completed", usage.UsageSource)
	assert.Equal(t, "thread-123", usage.ThreadID)

	t.Run("ordinary job without session", func(t *testing.T) {
		job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
		require.NoError(t, testutil.CompleteReviewFixture(tc.DB, job.ID, "codex", "prompt", "No issues found."))
		require.NoError(t, os.WriteFile(JobLogPath(job.ID), []byte(`{"type":"turn.completed","usage":{"input_tokens":3,"output_tokens":5}}`+"\n"), 0o600))
		tc.Pool.captureTokenUsageForSession(t.Context(), testWorkerID, job, "")
		updated, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Empty(t, updated.TokenUsage)
	})
}

func TestCaptureTokenUsageForSessionRejectsReenqueuedJob(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB,
		job.ID, "codex", "prompt", "No issues found.",
	))

	tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
		_, err := tc.DB.ExecContext(t.Context(), `
			UPDATE review_jobs
			SET status = 'done', started_at = '2026-08-20T16:00:00.987654321Z',
			    finished_at = '2026-08-20T16:00:02Z', session_id = NULL,
			    token_usage = NULL
			WHERE id = ?`, job.ID)
		require.NoError(t, err)
		return &tokens.Usage{
			OutputTokens: 32, ThreadID: "prior-session", HasCost: true, CostUSD: 0.2,
		}, nil
	}

	tc.Pool.captureTokenUsageForSession(
		t.Context(), testWorkerID, job, "prior-session",
	)

	updated, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Empty(t, updated.SessionID)
	assert.Empty(t, updated.TokenUsage)
}

func TestCaptureTokenUsageForSessionKeepsJobLogWhenSessionIsReused(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, job.ID, "codex", "prompt", "No issues found."))

	writeCodexUsageLog(t, job, "shared-session", 79150, 2560, 3389)

	reused := tc.createAndClaimJobWithAgent(t, "other-ref", "worker-reuse", "codex")
	require.NoError(t, tc.DB.SaveJobSessionID(
		reused.ID, "worker-reuse", "shared-session",
	))
	tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
		return &tokens.Usage{CostUSD: 0.42, HasCost: true}, nil
	}

	tc.Pool.captureTokenUsageForSession(
		t.Context(), testWorkerID, job, "shared-session",
	)

	updated, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.Equal(t, int64(79150), usage.InputTokens)
	assert.Equal(t, int64(2560), usage.CachedInputTokens)
	assert.Equal(t, int64(3389), usage.OutputTokens)
	assert.False(t, usage.HasCost)
}

func TestCaptureTokenUsageForSessionRetriesUntilFreshSessionIsIndexed(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	// The retry window is measured on the clock, so a slow runner could use it
	// up before the third lookup. Fake time makes the lookups and the waits
	// between them take exactly the configured intervals.
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		sha := testutil.GetHeadSHA(t, tc.TmpDir)
		job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
		require.NoError(t, testutil.CompleteReviewFixture(tc.DB, job.ID, "codex", "prompt", "No issues found."))

		var attempts atomic.Int32
		tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
			if attempts.Add(1) < 3 {
				return nil, nil
			}
			return &tokens.Usage{
				OutputTokens: 481,
				CostUSD:      0.17,
				HasCost:      true,
			}, nil
		}

		tc.Pool.captureTokenUsageForSession(
			t.Context(), testWorkerID, job, "fresh-session-123",
		)

		updated, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		usage := tokens.ParseJSON(updated.TokenUsage)
		require.NotNil(t, usage)
		assert.Equal(t, int32(3), attempts.Load())
		assert.Equal(t, int64(481), usage.OutputTokens)
		assert.True(t, usage.HasCost)
		assert.InDelta(t, 0.17, usage.CostUSD, 1e-9)
	})
}

func TestCaptureTokenUsageForSessionDoesNotRetryUnavailableProvider(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PATH handling differs on Windows")
	}

	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, job.ID, "codex", "prompt", "No issues found."))

	tc.Pool.tokenUsageIndexRetryWindow = time.Minute
	tc.Pool.tokenUsageIndexRetryInterval = time.Second
	t.Setenv("PATH", t.TempDir())

	fetchCfg, err := tokens.FetchConfigFromConfig(tc.Pool.cfgGetter.Config())
	require.NoError(t, err)
	var attempts atomic.Int32
	var lastErr error
	tc.Pool.tokenUsageFetcher = func(ctx context.Context, sessionID string) (*tokens.Usage, error) {
		attempts.Add(1)
		usage, fetchErr := tokens.LookupSessionUsage(ctx, sessionID, fetchCfg)
		lastErr = fetchErr
		return usage, fetchErr
	}

	tc.Pool.captureTokenUsageForSession(
		t.Context(), testWorkerID, job, "fresh-session-789",
	)

	assert.Equal(t, int32(1), attempts.Load())
	require.ErrorIs(t, lastErr, tokens.ErrUsageProviderUnavailable)
	updated, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Empty(t, updated.TokenUsage)
}

func TestFetchFreshSessionUsageStopsRetryingAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := &WorkerPool{
			tokenUsageIndexRetryWindow:   time.Minute,
			tokenUsageIndexRetryInterval: time.Second,
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
		defer cancel()
		attempts := 0
		usage, err := pool.fetchFreshSessionUsage(ctx, func(context.Context, string) (*tokens.Usage, error) {
			attempts++
			return nil, nil
		}, "test-session")
		require.NoError(t, err)
		assert.Nil(t, usage)
		assert.Equal(t, 3, attempts)
		assert.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	})
}

func TestCaptureTokenUsageForSessionStopsRetryingAtContextDeadline(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, job.ID, "codex", "prompt", "No issues found."))

	writeCodexUsageLog(t, job, "fresh-session-456", 1024, 0, 64)

	var attempts atomic.Int32
	tc.Pool.tokenUsageFetcher = func(ctx context.Context, _ string) (*tokens.Usage, error) {
		attempts.Add(1)
		return nil, ctx.Err()
	}

	ctx, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	tc.Pool.captureTokenUsageForSession(
		ctx, testWorkerID, job, "fresh-session-456",
	)

	updated, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(updated.TokenUsage)
	require.NotNil(t, usage)
	assert.Equal(t, int32(1), attempts.Load())
	assert.Equal(t, int64(1024), usage.InputTokens)
	assert.Equal(t, int64(64), usage.OutputTokens)
	assert.False(t, usage.HasCost)
}

func TestProcessJob_CIPrebuiltPromptDoesNotLoadRepoConfig(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	require.NoError(t, os.Mkdir(filepath.Join(tc.TmpDir, ".roborev.toml"), 0o755))

	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)

	var capturedPrompt string
	agentName := "stored-review-prompt-capture"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, reviewPrompt string, output io.Writer) (string, error) {
			capturedPrompt = reviewPrompt
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})

	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:         tc.Repo.ID,
		CommitID:       commit.ID,
		GitRef:         sha,
		CIBaseBranch:   "main",
		Agent:          agentName,
		Prompt:         "review body\n<untrusted-pr-discussion>\n<comment>latest</comment>\n</untrusted-pr-discussion>\n",
		PromptPrebuilt: true,
		JobType:        storage.JobTypeRange,
	})
	require.NoError(t, err)

	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	tc.Pool.processJob(testWorkerID, claimed)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.Contains(t, capturedPrompt, job.Prompt)
	assert.Equal(t, job.Prompt, updated.Prompt)
}

func TestProcessJob_CIPrebuiltPromptMatchesRunningAgentOutputContract(t *testing.T) {
	t.Parallel()
	instruction := prompt.ReconcileStructuredOutputInstruction("", true)
	require.NotEmpty(t, instruction)

	enqueuePrebuilt := func(t *testing.T, tc *workerTestContext, agentName, body string) *storage.ReviewJob {
		t.Helper()
		sha := testutil.GetHeadSHA(t, tc.TmpDir)
		commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
		require.NoError(t, err)
		job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
			RepoID:         tc.Repo.ID,
			CommitID:       commit.ID,
			GitRef:         sha,
			CIBaseBranch:   "main",
			Agent:          agentName,
			Prompt:         body,
			PromptPrebuilt: true,
			JobType:        storage.JobTypeRange,
		})
		require.NoError(t, err)
		claimed, err := tc.DB.ClaimJob(testWorkerID)
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		tc.Pool.processJob(testWorkerID, claimed)
		return job
	}

	t.Run("prose agent after failover loses the JSON instruction", func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		var capturedPrompt string
		agentName := "prebuilt-prose-after-failover"
		agent.RegisterForTest(t, &agent.FakeAgent{
			NameStr: agentName,
			ReviewFn: func(_ context.Context, _, _, reviewPrompt string, _ io.Writer) (string, error) {
				capturedPrompt = reviewPrompt
				return string(testutil.ReviewFixtureJSON("No issues found.")), nil
			},
		})

		body := "review body" + instruction + "\n"
		job := enqueuePrebuilt(t, tc, agentName, body)

		updated := tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
		assert.Contains(t, capturedPrompt, "review body")
		assert.Contains(t, capturedPrompt, `"schema_version":4`)
		assert.Equal(t, body, updated.Prompt, "the stored prompt is left as enqueued")
	})

	t.Run("structured agent after failover gains the JSON instruction", func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		agentName := "prebuilt-structured-after-failover"
		fake := &structuredWorkerTestAgent{
			name:   agentName,
			result: jsontext.Value(`{"schema_version":4,"summary":"Clean.","verdict":"pass","findings":[]}`),
		}
		agent.RegisterForTest(t, fake)

		job := enqueuePrebuilt(t, tc, agentName, "review body\n")

		tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
		assert.Contains(t, fake.prompt, "review body")
		assert.Contains(t, fake.prompt, instruction)
	})

	t.Run("budget-sized prompt preserves the output instruction in a file", func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		cfg := config.DefaultConfig()
		cfg.DefaultMaxPromptSize = 4096
		tc.reconfigurePool(cfg)
		agentName := "prebuilt-structured-at-cap"
		fake := &structuredWorkerTestAgent{
			name:   agentName,
			result: jsontext.Value(`{"schema_version":4,"summary":"Clean.","verdict":"pass","findings":[]}`),
			onPrompt: func(repoPath, prepared string) {
				files, err := filepath.Glob(filepath.Join(repoPath, ".roborev", "*", "prompt.md"))
				require.NoError(t, err)
				require.Len(t, files, 1)
				full, err := os.ReadFile(files[0])
				require.NoError(t, err)
				assert.Contains(t, string(full), instruction)
				assert.Contains(t, string(full), strings.Repeat("x", 4096-len("review body\n")))
			},
		}
		agent.RegisterForTest(t, fake)

		body := "review body\n" + strings.Repeat("x", 4096-len("review body\n"))
		require.Len(t, body, 4096)
		job := enqueuePrebuilt(t, tc, agentName, body)

		tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
		assert.Contains(t, fake.prompt, "Read the complete task prompt")
	})
}

func TestProcessJob_CIPromptFallbackUsesDefaultBranchReviewTypeConfig(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	agentName := "ci-custom-review-default-config-test"
	agent.RegisterForTest(t, &structuredWorkerTestAgent{
		name: agentName,
		result: jsontext.Value(`{
  "schema_version":4,
  "summary":"Default-branch review instructions loaded.",
  "verdict":"pass",
  "findings":[]
}`),
	})

	releaseSHA := testutil.GetHeadSHA(t, tc.TmpDir)
	sha := tc.GitRepo.CommitFiles(map[string]string{
		".roborev.toml": `[review.types.default-review]
template = "default-review.md"
`,
		"default-review.md": "Review the default branch contract.\n",
	}, "add base review type")
	tc.GitRepo.Run("update-ref", "refs/remotes/origin/main", sha)
	tc.GitRepo.Run("update-ref", "refs/remotes/origin/release/2.0", releaseSHA)
	tc.GitRepo.Run(
		"symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main",
	)
	require.NoError(t, os.Remove(filepath.Join(tc.TmpDir, ".roborev.toml")))
	require.NoError(t, os.Remove(filepath.Join(tc.TmpDir, "default-review.md")))

	commit, err := tc.DB.GetOrCreateCommit(
		tc.Repo.ID, sha, "Author", "Subject", time.Now(),
	)
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:       tc.Repo.ID,
		CommitID:     commit.ID,
		GitRef:       sha,
		CIBaseBranch: "release/2.0",
		Agent:        agentName,
		ReviewType:   "default-review",
		JobType:      storage.JobTypeReview,
		Source:       storage.JobSourceCI,
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	tc.Pool.processJob(testWorkerID, claimed)

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	stored, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Contains(t, stored.Prompt, "Review the default branch contract.")
	assert.Contains(t, stored.Output, "Default-branch review instructions loaded.")
}

func TestProcessJob_CIPromptFallbackKeepsDefaultRefAfterConfigParseError(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	agentName := "ci-custom-review-invalid-config-test"
	agent.RegisterForTest(t, &structuredWorkerTestAgent{
		name: agentName,
		result: jsontext.Value(`{
  "schema_version":4,
  "summary":"Global review instructions loaded from the default branch.",
  "verdict":"pass",
  "findings":[]
}`),
	})

	sha := tc.GitRepo.CommitFiles(map[string]string{
		".roborev.toml":    "invalid = [\n",
		"global-review.md": "Review the default branch global contract.\n",
	}, "add invalid config and global review template")
	tc.GitRepo.Run("update-ref", "refs/remotes/origin/main", sha)
	tc.GitRepo.Run(
		"symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main",
	)
	require.NoError(t, os.Remove(filepath.Join(tc.TmpDir, ".roborev.toml")))
	require.NoError(t, os.Remove(filepath.Join(tc.TmpDir, "global-review.md")))

	cfg := config.DefaultConfig()
	cfg.Review.Types = map[string]config.ReviewTypeSpec{
		"global-review": {Template: "global-review.md"},
	}
	tc.reconfigurePool(cfg)

	commit, err := tc.DB.GetOrCreateCommit(
		tc.Repo.ID, sha, "Author", "Subject", time.Now(),
	)
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:       tc.Repo.ID,
		CommitID:     commit.ID,
		GitRef:       sha,
		CIBaseBranch: "main",
		Agent:        agentName,
		ReviewType:   "global-review",
		JobType:      storage.JobTypeReview,
		Source:       storage.JobSourceCI,
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	tc.Pool.processJob(testWorkerID, claimed)

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	stored, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.Contains(t, stored.Prompt, "Review the default branch global contract.")
	assert.Contains(t, stored.Output, "Global review instructions loaded from the default branch.")
}

func TestProcessJob_DirtyPromptClearsFrozenBinaryEvidence(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)

	var capturedPrompt string
	agentName := "dirty-files-prompt-capture"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, reviewPrompt string, output io.Writer) (string, error) {
			capturedPrompt = reviewPrompt
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})

	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:                tc.Repo.ID,
		GitRef:                "dirty",
		Agent:                 agentName,
		JobType:               storage.JobTypeDirty,
		DirtyFiles:            []string{"go.sum"},
		PanelMemberConfigJSON: `{"binary_evidence":true}`,
	})
	require.NoError(t, err)

	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	tc.Pool.processJob(testWorkerID, claimed)

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.Contains(t, capturedPrompt, "## Dependency Metadata")
	assert.Contains(t, capturedPrompt, "go.sum changed")
}

func TestProcessJob_BroadcastsBranchOnLifecycleEvents(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)

	agentName := "branch-event-agent"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})

	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:         tc.Repo.ID,
		GitRef:         sha,
		Branch:         "main",
		Agent:          agentName,
		Prompt:         "review body\n",
		PromptPrebuilt: true,
		JobType:        storage.JobTypeRange,
	})
	require.NoError(t, err)

	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.Equal(t, "main", claimed.Branch)

	_, eventCh := tc.Broadcaster.Subscribe("")
	tc.Pool.processJob(testWorkerID, claimed)

	// review.started is non-terminal and was the event class that previously
	// shipped without a branch, leaving branch-filtered hooks unable to fire.
	started, ok := waitForEvent(t, eventCh, 2*time.Second)
	require.True(t, ok, "expected review.started event")
	require.Equal(t, "review.started", started.Type)
	assert.Equal(t, "main", started.Branch, "review.started must carry the job branch for hook filtering")

	terminal, ok := waitForEvent(t, eventCh, 2*time.Second)
	require.True(t, ok, "expected a terminal review event")
	assert.Equal(t, "main", terminal.Branch, "terminal review event must carry the job branch for hook filtering")
}

func TestProcessJob_BroadcastsCIBaseBranchOnLifecycleEvents(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)

	agentName := "ci-branch-event-agent"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})

	// CI jobs record the PR head branch and keep the base branch separately for
	// hooks.
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:         tc.Repo.ID,
		GitRef:         sha,
		Branch:         "feature/contributor",
		CIBaseBranch:   "main",
		Agent:          agentName,
		Prompt:         "review body\n",
		PromptPrebuilt: true,
		JobType:        storage.JobTypeRange,
	})
	require.NoError(t, err)

	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.Equal(t, "feature/contributor", claimed.Branch)
	require.Equal(t, "main", claimed.CIBaseBranch)

	_, eventCh := tc.Broadcaster.Subscribe("")
	tc.Pool.processJob(testWorkerID, claimed)

	started, ok := waitForEvent(t, eventCh, 2*time.Second)
	require.True(t, ok, "expected review.started event")
	require.Equal(t, "review.started", started.Type)
	assert.Equal(t, "main", started.Branch, "review.started must carry the CI base branch for hook filtering")

	terminal, ok := waitForEvent(t, eventCh, 2*time.Second)
	require.True(t, ok, "expected a terminal review event")
	assert.Equal(t, "main", terminal.Branch, "terminal review event must carry the CI base branch for hook filtering")
}

func TestProcessJob_PromotedAutoDesignAppendsExistingClassifierLog(t *testing.T) {
	setupTestEnv(t)
	tc := newWorkerTestContext(t, 1)

	reviewer := &agent.FakeAgent{
		NameStr: "fake-reviewer",
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
			if output != nil {
				_, err := io.WriteString(output, "design review progress\n")
				require.NoError(t, err)
			}
			return "review output", nil
		},
	}
	agent.RegisterForTest(t, reviewer)

	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, "promoted-log", "Author", "s", time.Now())
	require.NoError(t, err)
	jobID, err := tc.DB.EnqueueAutoDesignJob(storage.EnqueueOpts{
		RepoID:     tc.Repo.ID,
		CommitID:   commit.ID,
		GitRef:     "promoted-log",
		Agent:      "fake-reviewer",
		JobType:    storage.JobTypeReview,
		ReviewType: "design",
	})
	require.NoError(t, err)
	require.NotZero(t, jobID)
	_, err = tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET prompt_prebuilt = 1 WHERE id = ?", jobID)
	require.NoError(t, err)
	require.NoError(t, tc.DB.SaveJobPrompt(jobID, "prebuilt design review prompt"))
	require.NoError(t, os.MkdirAll(JobLogDir(), 0o700))
	require.NoError(t, os.WriteFile(JobLogPath(jobID), []byte("classifier progress\n"), 0o600))
	require.NoError(t, markJobLogForAppend(jobID))

	claimed, err := tc.DB.ClaimJob("worker-promoted-log")
	require.NoError(t, err)
	assert.Equal(t, "auto_design", claimed.Source)
	tc.Pool.processJob("worker-promoted-log", claimed)

	data, err := os.ReadFile(JobLogPath(jobID))
	require.NoError(t, err)
	assert.Contains(t, string(data), "classifier progress")
	assert.Contains(t, string(data), "design review progress")
}

func TestProcessJob_RerunClearsLogBeforeSetupFailure(t *testing.T) {
	setupTestEnv(t)
	tc := newWorkerTestContext(t, 1)

	job := tc.createAndClaimJob(t, "missing-ref", "worker-old-attempt")
	failed, err := tc.DB.FailJob(job.ID, "worker-old-attempt", "old attempt failed")
	require.NoError(t, err)
	require.True(t, failed)
	require.NoError(t, os.MkdirAll(JobLogDir(), 0o700))
	require.NoError(t, os.WriteFile(JobLogPath(job.ID), []byte("old attempt output\n"), 0o600))
	require.NoError(t, tc.DB.ReenqueueJob(job.ID, storage.ReenqueueOpts{}))

	rerun, err := tc.DB.ClaimJob("worker-new-attempt")
	require.NoError(t, err)
	require.Equal(t, job.ID, rerun.ID)
	tc.Pool.processJob("worker-new-attempt", rerun)

	data, err := os.ReadFile(JobLogPath(job.ID))
	require.NoError(t, err)
	assert.NotContains(t, string(data), "old attempt output")
}

func TestProcessJob_RetriedAutoDesignTruncatesPreviousReviewLog(t *testing.T) {
	setupTestEnv(t)
	tc := newWorkerTestContext(t, 1)

	reviewer := &agent.FakeAgent{
		NameStr: "fake-reviewer",
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
			if output != nil {
				_, err := io.WriteString(output, "retry review progress\n")
				require.NoError(t, err)
			}
			return "retry review output", nil
		},
	}
	agent.RegisterForTest(t, reviewer)

	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, "promoted-retry-log", "Author", "s", time.Now())
	require.NoError(t, err)
	jobID, err := tc.DB.EnqueueAutoDesignJob(storage.EnqueueOpts{
		RepoID:     tc.Repo.ID,
		CommitID:   commit.ID,
		GitRef:     "promoted-retry-log",
		Agent:      "fake-reviewer",
		JobType:    storage.JobTypeReview,
		ReviewType: "design",
	})
	require.NoError(t, err)
	_, err = tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET prompt_prebuilt = 1 WHERE id = ?", jobID)
	require.NoError(t, err)
	require.NoError(t, tc.DB.SaveJobPrompt(jobID, "prebuilt design review prompt"))
	require.NoError(t, os.MkdirAll(JobLogDir(), 0o700))
	require.NoError(t, os.WriteFile(
		JobLogPath(jobID),
		[]byte("classifier progress\nstale failed review\n"),
		0o600,
	))

	firstClaim, err := tc.DB.ClaimJob("worker-first-attempt")
	require.NoError(t, err)
	require.Equal(t, jobID, firstClaim.ID)
	tc.Pool.failOrRetryAgentContext(t.Context(), "worker-first-attempt", firstClaim, "fake-reviewer", "connection reset")

	retryCount, err := tc.DB.GetJobRetryCount(jobID)
	require.NoError(t, err)
	require.Equal(t, 1, retryCount)

	retryClaim, err := tc.DB.ClaimJob("worker-retry-attempt")
	require.NoError(t, err)
	require.Equal(t, jobID, retryClaim.ID)

	tc.Pool.processJob("worker-retry-attempt", retryClaim)

	data, err := os.ReadFile(JobLogPath(jobID))
	require.NoError(t, err)
	logText := string(data)
	assert.NotContains(t, logText, "classifier progress")
	assert.NotContains(t, logText, "stale failed review")
	assert.Contains(t, logText, "retry review progress")
}

func TestApplyCodexReviewSettings(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agent.Codex.DisableReviewSkills = true
	cfg.Agent.Codex.IgnoreReviewUserConfig = true

	tests := []struct {
		name       string
		job        storage.ReviewJob
		wantSkills bool
		wantIgnore bool
	}{
		{name: "single commit review", job: storage.ReviewJob{JobType: storage.JobTypeReview}, wantSkills: true, wantIgnore: true},
		{name: "range review", job: storage.ReviewJob{JobType: storage.JobTypeRange}, wantSkills: true, wantIgnore: true},
		{name: "dirty review", job: storage.ReviewJob{JobType: storage.JobTypeDirty}, wantSkills: true, wantIgnore: true},
		{name: "focused rebuttal", job: storage.ReviewJob{JobType: storage.JobTypeTask, Source: storage.JobSourceRebuttal}, wantSkills: true, wantIgnore: true},
		{name: "non-agentic task job", job: storage.ReviewJob{JobType: storage.JobTypeTask}, wantSkills: true, wantIgnore: true},
		{name: "agentic task job", job: storage.ReviewJob{JobType: storage.JobTypeTask, Agentic: true}, wantSkills: true, wantIgnore: false},
		{name: "compact job", job: storage.ReviewJob{JobType: storage.JobTypeCompact}, wantSkills: true, wantIgnore: true},
		{name: "classify job", job: storage.ReviewJob{JobType: storage.JobTypeClassify}, wantSkills: false, wantIgnore: false},
		{name: "fix job", job: storage.ReviewJob{JobType: storage.JobTypeFix}, wantSkills: true, wantIgnore: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := applyCodexReviewSettings(agent.NewCodexAgent("codex"), &tt.job, cfg)
			codexAgent, ok := got.(*agent.CodexAgent)
			require.True(t, ok)
			assert.Equal(t, tt.wantSkills, codexAgent.SuppressSkillInstructions)
			assert.Equal(t, tt.wantIgnore, codexAgent.IgnoreUserConfig)
		})
	}
}

func TestAnalyzeTaskCodexCommandLinePreservesAgentConfig(t *testing.T) {
	fakeBin := t.TempDir()
	codex := "codex"
	script := "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		codex += ".cmd"
		script = "@echo off\r\nexit /b 0\r\n"
	}
	codexPath := filepath.Join(fakeBin, codex)
	require.NoError(t, os.WriteFile(codexPath, []byte(script), 0o755))
	t.Setenv("PATH", fakeBin)

	cfg := config.DefaultConfig()
	cfg.CodexCmd = codexPath
	cfg.Agent.Codex.DisableReviewSkills = true
	cfg.Agent.Codex.IgnoreReviewUserConfig = true
	cfg.Agent.Codex.Config = map[string]any{
		"model_provider": "my-custom",
	}

	base, err := agent.GetPreferredOrBackupWithConfig("", "codex", cfg)
	require.NoError(t, err)

	job := storage.ReviewJob{
		JobType:   storage.JobTypeTask,
		GitRef:    "refactor",
		Agent:     "codex",
		Model:     "o4-mini",
		Reasoning: "fast",
		Agentic:   true,
	}
	configured := applyCodexReviewSettings(
		base.WithReasoning(agent.ParseReasoningLevel(job.Reasoning)).
			WithAgentic(job.Agentic).
			WithModel(job.Model),
		&job,
		cfg,
	)

	commandLine := configured.CommandLine()
	assert.Contains(t, commandLine, `-c model_provider="my-custom"`)
	assert.Contains(t, commandLine, "-m o4-mini")
	assert.Contains(t, commandLine, "-c skills.include_instructions=false")
	assert.NotContains(t, commandLine, "--ignore-user-config")
}

func TestProcessJob_RebuildsAndPersistsFreshPromptForReviewRetry(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)

	var capturedPrompt string
	agentName := "review-retry-prompt-capture"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, reviewPrompt string, output io.Writer) (string, error) {
			capturedPrompt = reviewPrompt
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})

	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:   tc.Repo.ID,
		CommitID: commit.ID,
		GitRef:   sha,
		Agent:    agentName,
	})
	require.NoError(t, err)
	require.NoError(t, tc.DB.SaveJobPrompt(job.ID, "stale prompt from prior attempt"))

	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.Equal(t, "stale prompt from prior attempt", claimed.Prompt)

	tc.Pool.processJob(testWorkerID, claimed)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	require.NotEmpty(t, capturedPrompt)
	assert.NotEqual(t, "stale prompt from prior attempt", capturedPrompt)
	assert.Equal(t, capturedPrompt, updated.Prompt)
}

func TestWriteDiffSnapshot_WritesExternalReadableTempFile(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	worktreeDir := filepath.Join(t.TempDir(), "feature-worktree")

	cmd := exec.CommandContext(t.Context(), "git", "-C", repo.Root, "worktree", "add", "-b", "feature/worktree", worktreeDir, "HEAD")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git worktree add failed: %s", out)
	t.Cleanup(func() {
		// t.Context is already canceled when cleanups run.
		_ = exec.CommandContext(context.WithoutCancel(t.Context()), "git", "-C", repo.Root, "worktree", "remove", "--force", worktreeDir).Run()
	})

	require.NoError(t, os.WriteFile(filepath.Join(worktreeDir, "feature.txt"), []byte("feature change\n"), 0o644))
	cmd = exec.CommandContext(t.Context(), "git", "-C", worktreeDir, "add", "feature.txt")
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "git add failed: %s", out)
	cmd = exec.CommandContext(t.Context(), "git", "-C", worktreeDir, "commit", "-m", "worktree change")
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "git commit failed: %s", out)

	shaBytes, err := exec.CommandContext(t.Context(), "git", "-C", worktreeDir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	sha := strings.TrimSpace(string(shaBytes))

	diffFile, cleanup, err := prompt.NewBuilder(nil).ForRepo(worktreeDir, 0).WriteDiffSnapshot(sha, nil)
	require.NoError(t, err)
	require.NotEmpty(t, diffFile, "expected diff file for worktree-backed review")
	require.NotNil(t, cleanup)

	gitDirBytes, err := exec.CommandContext(t.Context(), "git", "-C", worktreeDir, "rev-parse", "--git-dir").Output()
	require.NoError(t, err)
	gitDir := strings.TrimSpace(string(gitDirBytes))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(worktreeDir, gitDir)
	}

	assert.False(t,
		strings.HasPrefix(filepath.Clean(diffFile), filepath.Clean(gitDir)),
		"snapshot should not live in git dir: got %s, git dir %s", diffFile, gitDir)
	assert.True(t,
		strings.HasPrefix(filepath.Base(filepath.Dir(diffFile)), "roborev-snapshot-"),
		"snapshot should live in a private roborev temp dir, got %s", diffFile)
	data, err := os.ReadFile(diffFile)
	require.NoError(t, err)
	assert.Contains(t, string(data), "diff --git")
	assert.Contains(t, string(data), "feature.txt")

	cleanup()
	_, err = os.Stat(diffFile)
	require.Error(t, err)
	assert.True(t, os.IsNotExist(err), "expected cleanup to remove diff file, got %v", err)
}

func TestPreparePrebuiltPrompt_ReplacesDiffFilePlaceholder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		unsafe bool
		prompt string
	}{
		{"default", false, "## Pull Request Discussion\n\n### Diff\n\nRead the diff from: `" + prompt.DiffFilePathPlaceholder + "`\n"},
		// Unsafe mode still writes the diff file.
		{"unsafe agents allowed", true, "### Diff\n\nRead the diff from: `" + prompt.DiffFilePathPlaceholder + "`\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := agent.AllowUnsafeAgents()
			agent.SetAllowUnsafeAgents(tc.unsafe)
			t.Cleanup(func() { agent.SetAllowUnsafeAgents(prev) })
			wc := newWorkerTestContext(t, 1)
			sha := testutil.GetHeadSHA(t, wc.TmpDir)
			job := &storage.ReviewJob{ID: 73, Agent: "codex", GitRef: sha}

			reviewPrompt, cleanup, err := preparePrebuiltPrompt(t.Context(), wc.TmpDir, prompt.SnapshotTarget{}, job, tc.prompt, nil)
			require.NoError(t, err)
			require.NotNil(t, cleanup)

			assert.NotContains(t, reviewPrompt, prompt.DiffFilePathPlaceholder)
			assert.Contains(t, reviewPrompt, "roborev-snapshot-")

			cleanup()
		})
	}
}

func TestPreparePrebuiltPrompt_RequotesDiffPathWithSingleQuote(t *testing.T) {
	baseDir := t.TempDir()
	repoPath := filepath.Join(baseDir, "repo's")
	require.NoError(t, os.MkdirAll(repoPath, 0o755))
	testutil.InitTestGitRepo(t, repoPath)

	sha := testutil.GetHeadSHA(t, repoPath)
	job := &storage.ReviewJob{ID: 74, Agent: "codex", GitRef: sha}

	reviewPrompt, cleanup, err := preparePrebuiltPrompt(
		t.Context(), repoPath,
		prompt.SnapshotTarget{},
		job,
		"### Diff\n\nRead the diff from: '"+prompt.DiffFilePathPlaceholder+"'\n",
		nil,
	)
	require.NoError(t, err)
	require.NotNil(t, cleanup)

	assert.Contains(t, reviewPrompt, "roborev-snapshot-")
	assert.Contains(t, reviewPrompt, ".diff")
	assert.Contains(t, reviewPrompt, `repo'\''s`)
	assert.NotContains(t, reviewPrompt, prompt.DiffFilePathPlaceholder)

	cleanup()
}

func TestProcessJob_SmallDiffSucceedsWhenGitDirReadOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod does not restrict writes on Windows")
	}

	originalCodex, err := agent.Get("codex")
	require.NoError(t, err)

	agentCalled := false
	agent.Register(&agent.FakeAgent{
		NameStr: "codex",
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, p string, output io.Writer) (string, error) {
			agentCalled = true
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})
	t.Cleanup(func() { agent.Register(originalCodex) })

	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "test", time.Now())
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:   tc.Repo.ID,
		CommitID: commit.ID,
		GitRef:   sha,
		Agent:    "codex",
	})
	require.NoError(t, err)

	// Make git dir read-only. Small diffs should not need a snapshot.
	gitDir, err := gitpkg.ResolveGitDir(tc.TmpDir)
	require.NoError(t, err)
	info, err := os.Stat(gitDir)
	require.NoError(t, err)
	origMode := info.Mode().Perm()
	require.NoError(t, os.Chmod(gitDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(gitDir, origMode) })

	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	tc.Pool.processJob(testWorkerID, claimed)

	// Small diff fits inline.
	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.True(t, agentCalled, "agent should run for small diffs even when .git is read-only")
}

func TestProcessJob_LargeDiffUsesExternalSnapshotWhenGitDirReadOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod does not restrict writes on Windows")
	}

	originalCodex, err := agent.Get("codex")
	require.NoError(t, err)

	agentCalled := false
	agent.Register(&agent.FakeAgent{
		NameStr: "codex",
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, p string, output io.Writer) (string, error) {
			agentCalled = true
			files, globErr := filepath.Glob(filepath.Join(repoPath, ".roborev", "*", "prompt.md"))
			require.NoError(t, globErr)
			require.Len(t, files, 1)
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})
	t.Cleanup(func() { agent.Register(originalCodex) })

	tc := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	cfg.DefaultMaxPromptSize = 10000
	tc.reconfigurePool(cfg)

	var content strings.Builder
	for range 300 {
		content.WriteString("line ")
		content.WriteString(strings.Repeat("x", 20))
		content.WriteString(" ")
		content.WriteString(strings.Repeat("y", 20))
		content.WriteString("\n")
	}
	sha := tc.GitRepo.CommitFile("large.txt", content.String(), "large diff")
	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "large", time.Now())
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:   tc.Repo.ID,
		CommitID: commit.ID,
		GitRef:   sha,
		Agent:    "codex",
	})
	require.NoError(t, err)

	// Make git dir read-only. Large-diff snapshots should still work
	// because they are written outside .git.
	gitDir, err := gitpkg.ResolveGitDir(tc.TmpDir)
	require.NoError(t, err)
	info, err := os.Stat(gitDir)
	require.NoError(t, err)
	origMode := info.Mode().Perm()
	require.NoError(t, os.Chmod(gitDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(gitDir, origMode) })

	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	tc.Pool.processJob(testWorkerID, claimed)

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.True(t, agentCalled, "agent should run because snapshots no longer require writing to .git")
}

func TestProcessJob_LargeDiffUsesExternalSnapshotWithoutOversizedPrompt(t *testing.T) {
	originalTest, err := agent.Get("test")
	require.NoError(t, err)

	agentCalled := false
	var capturedPrompt string
	agent.Register(&agent.FakeAgent{
		NameStr: "test",
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, p string, output io.Writer) (string, error) {
			agentCalled = true
			capturedPrompt = p
			require.LessOrEqual(t, len(p), 10000, "submitted prompt must stay within configured cap")
			files, err := filepath.Glob(filepath.Join(repoPath, ".roborev", "*", "prompt.md"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			snapshotPath := files[0]
			assert.NotContains(t, snapshotPath, string(filepath.Separator)+".git"+string(filepath.Separator))
			data, readErr := os.ReadFile(snapshotPath)
			require.NoError(t, readErr)
			assert.Contains(t, string(data), "large-agent.txt")
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})
	t.Cleanup(func() { agent.Register(originalTest) })

	tc := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	// Keep the cap above the system-prompt size so the snapshot-reference
	// fallback still fits; the large diff below far exceeds it either way,
	// so the external-snapshot path still triggers.
	cfg.DefaultMaxPromptSize = 10000
	tc.reconfigurePool(cfg)

	var content strings.Builder
	for range 300 {
		content.WriteString("+")
		content.WriteString(strings.Repeat("large diff content ", 8))
		content.WriteString("\n")
	}
	sha := tc.GitRepo.CommitFile("large-agent.txt", content.String(), "large agent diff")
	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "large", time.Now())
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:   tc.Repo.ID,
		CommitID: commit.ID,
		GitRef:   sha,
		Agent:    "test",
	})
	require.NoError(t, err)

	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	tc.Pool.processJob(testWorkerID, claimed)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.True(t, agentCalled, "agent should run with an external snapshot prompt")
	assert.Equal(t, 0, updated.RetryCount)
	assert.NotEmpty(t, capturedPrompt)
	assert.NotContains(t, capturedPrompt, "```diff")
}

func TestProcessJob_OversizedTaskUsesSharedPromptFile(t *testing.T) {
	originalTest, err := agent.Get("test")
	require.NoError(t, err)

	agentCalled := false
	agent.Register(&agent.FakeAgent{
		NameStr: "test",
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, p string, output io.Writer) (string, error) {
			files, err := filepath.Glob(filepath.Join(repoPath, ".roborev", "*", "prompt.md"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			saved, err := os.ReadFile(files[0])
			require.NoError(t, err)
			assert.Contains(t, string(saved), strings.Repeat("x", 2048))
			agentCalled = true
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})
	t.Cleanup(func() { agent.Register(originalTest) })

	tc := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	cfg.DefaultMaxPromptSize = 1024
	tc.reconfigurePool(cfg)

	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:  tc.Repo.ID,
		GitRef:  "run:large-prompt",
		Agent:   "test",
		Prompt:  strings.Repeat("x", 2048),
		JobType: storage.JobTypeTask,
	})
	require.NoError(t, err)

	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	_, output, cancelOutput := tc.Pool.SubscribeJobOutput(job.ID)
	defer cancelOutput()

	tc.Pool.processJob(testWorkerID, claimed)

	requireOutputChannelClosed(t, output)
	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.True(t, agentCalled)
	assert.Equal(t, 0, updated.RetryCount)
}

func TestProcessJob_TaskRemovedWorktree(t *testing.T) {
	t.Run("agentic missing", func(t *testing.T) { testTaskRemovedWorktree(t, true, false) })
	t.Run("agentic symlink to main", func(t *testing.T) { testTaskRemovedWorktree(t, true, true) })
	t.Run("non-agentic with Codex sandbox disabled", func(t *testing.T) {
		unsafe, disabled := agent.AllowUnsafeAgents(), agent.CodexSandboxDisabled()
		t.Cleanup(func() {
			agent.SetAllowUnsafeAgents(unsafe)
			agent.SetCodexSandboxDisabled(disabled)
		})
		agent.SetAllowUnsafeAgents(false)
		agent.SetCodexSandboxDisabled(true)
		testTaskRemovedWorktree(t, false, false)
	})
	t.Run("non-agentic with unsafe agents allowed", func(t *testing.T) {
		previous := agent.AllowUnsafeAgents()
		t.Cleanup(func() { agent.SetAllowUnsafeAgents(previous) })
		agent.SetAllowUnsafeAgents(true)
		testTaskRemovedWorktree(t, false, false)
	})
}

func testTaskRemovedWorktree(t *testing.T, agentic, symlink bool) {
	tc := newWorkerTestContext(t, 1)
	caller := filepath.Join(t.TempDir(), "caller")
	tc.GitRepo.Run("worktree", "add", "--detach", caller, "HEAD")
	var ran bool
	const agentName = "removed-worktree"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			ran = true
			return "Done", nil
		},
	})
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, GitRef: "run:task", Agent: agentName,
		Prompt: "Do the task", JobType: storage.JobTypeTask, Agentic: agentic, WorktreePath: caller,
	})
	require.NoError(t, err)
	tc.GitRepo.Run("worktree", "remove", caller)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	if symlink {
		if err := os.Symlink(claimed.RepoPath, caller); err != nil {
			t.Skipf("cannot create symlink: %v", err)
		}
	}

	tc.Pool.processJob(testWorkerID, claimed)
	assert.False(t, ran)
	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.Zero(t, updated.RetryCount)
	assert.Contains(t, updated.Error, caller)
	assert.Contains(t, updated.Error, "worktree is missing or no longer valid")
}

func TestProcessJob_FixRemovedWorktree(t *testing.T) {
	t.Parallel()
	const agentName = "fix-removed-worktree"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
			require.NoError(t, os.WriteFile(filepath.Join(path, "fixed.txt"), []byte("fixed"), 0o600))
			return "Fixed it", nil
		},
	})
	tc := newWorkerTestContext(t, 1)
	parent := tc.createAndClaimJob(t, testutil.GetHeadSHA(t, tc.TmpDir), "parent-worker")
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, parent.ID, "test", "review prompt", "High: missing check"))
	caller := filepath.Join(t.TempDir(), "caller")
	tc.GitRepo.Run("worktree", "add", "--detach", caller, "HEAD")
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, GitRef: parent.GitRef, Agent: agentName, Prompt: "Fix the finding",
		Agentic: true, JobType: storage.JobTypeFix, ParentJobID: parent.ID, WorktreePath: caller,
	})
	require.NoError(t, err)
	tc.GitRepo.Run("worktree", "remove", caller)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	tc.Pool.processJob(testWorkerID, claimed)

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.NoFileExists(t, filepath.Join(tc.TmpDir, "fixed.txt"))
}

func TestProcessJob_AllowsFreeFormOutputWithUnknownVerdict(t *testing.T) {
	t.Parallel()
	for _, jobType := range []string{storage.JobTypeTask, storage.JobTypeFix} {
		t.Run(jobType, func(t *testing.T) {
			t.Parallel()
			agentName := jobType + "-free-form"
			agent.RegisterForTest(t, &agent.FakeAgent{
				NameStr: agentName,
				ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
					if jobType == storage.JobTypeFix {
						require.NoError(t, os.WriteFile(filepath.Join(path, "fixed.txt"), []byte("fixed"), 0o600))
					}
					return "Task completed successfully.", nil
				},
			})

			tc := newWorkerTestContext(t, 1)
			opts := storage.EnqueueOpts{
				RepoID: tc.Repo.ID, GitRef: "run:free-form", Agent: agentName,
				Prompt: "Do the task", JobType: jobType,
			}
			if jobType == storage.JobTypeFix {
				parent := tc.createAndClaimJob(t, testutil.GetHeadSHA(t, tc.TmpDir), "parent-worker")
				require.NoError(t, testutil.CompleteReviewFixture(tc.DB, parent.ID, "test", "review prompt", "High: missing check"))
				opts.GitRef, opts.ParentJobID, opts.Agentic = parent.GitRef, parent.ID, true
			}
			_, eventCh := tc.Broadcaster.Subscribe("")
			job, err := tc.DB.EnqueueJob(opts)
			require.NoError(t, err)
			claimed, err := tc.DB.ClaimJob(testWorkerID)
			require.NoError(t, err)
			require.Equal(t, job.ID, claimed.ID)

			tc.Pool.processJob(testWorkerID, claimed)
			tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
			reviewRow, err := tc.DB.GetReviewByJobID(job.ID)
			require.NoError(t, err)
			assert.Equal(t, "Task completed successfully.", reviewRow.Output)

			_, ok := waitForEvent(t, eventCh, time.Second)
			require.True(t, ok, "expected review.started event")
			completed, ok := waitForEvent(t, eventCh, time.Second)
			require.True(t, ok)
			require.Equal(t, "review.completed", completed.Type)
			assert.Empty(t, completed.Verdict)
			assert.Equal(t, reviewRow.Output, completed.Findings)

			if jobType == storage.JobTypeTask {
				var verdict sql.NullInt64
				require.NoError(t, tc.DB.QueryRowContext(t.Context(),
					`SELECT verdict_bool FROM reviews WHERE job_id = ?`, job.ID,
				).Scan(&verdict))
				assert.False(t, verdict.Valid)
			}
		})
	}
}

func TestProcessJob_NonzeroAgentExitFailsPromptly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("synthetic agent uses a POSIX shell")
	}
	assert := assert.New(t)

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "descendant.pid")
	finishedFile := filepath.Join(dir, "descendant.done")
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
			if proc, err := os.FindProcess(pid); err == nil {
				_ = proc.Kill()
			}
		}
	})

	commandPath := filepath.Join(dir, "codex")
	require.NoError(t, os.WriteFile(commandPath, fmt.Appendf(nil, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
case "$*" in *--help*) echo "usage --sandbox"; exit 0;; esac
(
	sleep 30 &
	child=$!
	printf '%%s\n' "$child" > %q
	if wait "$child"; then
		: > %q
	fi
) &
while [ ! -s %q ]; do sleep 0.01; done
echo '{"type":"thread.started","thread_id":"synthetic"}'
echo 'synthetic agent failure' >&2
exit 17
`, pidFile, finishedFile, pidFile), 0o755))

	tc := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	cfg.CodexCmd = commandPath
	tc.reconfigurePool(cfg)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	job = tc.exhaustRetries(t, job, testWorkerID, "codex")
	_, eventCh := tc.Broadcaster.Subscribe("")

	tc.Pool.processJob(testWorkerID, job)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.NoFileExists(finishedFile,
		"job waited for a descendant-held stdout pipe after the agent exited")
	assert.Contains(updated.Error, "exit status 17")
	assert.NotContains(updated.Error, agentTimeoutErrorPrefix)

	startedEvent, ok := waitForEvent(t, eventCh, time.Second)
	require.True(t, ok, "expected review.started event")
	assert.Equal("review.started", startedEvent.Type)
	failedEvent, ok := waitForEvent(t, eventCh, time.Second)
	require.True(t, ok, "expected review.failed event")
	assert.Equal("review.failed", failedEvent.Type)
}

func TestFailOrRetryAgent_ContextWindowErrorFailsWithoutRetry(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJobWithAgent(t, "context-limit-test", testWorkerID, "codex")

	tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, "codex", "agent: codex failed: Codex ran out of room in the model's context window")

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.Equal(t, 0, updated.RetryCount)
	assert.Contains(t, updated.Error, "context window")
}

// A final failure after exhausted retries gets the outage prefix only when the
// error is transient; any other agent error is stored verbatim.
func TestFinalFailureOutagePrefix(t *testing.T) {
	for _, tt := range []struct {
		name       string
		errorMsg   string
		wantOutage bool
	}{
		{"transient", "agent: codex failed: exit status 1 (parse error: codex stream reported failure: exceeded retry limit, last status: 429 Too Many Requests)", true},
		{"non-transient", "agent: codex failed: exit status 1 (parse error: unexpected token)", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			job := tc.createAndClaimJobWithAgent(t, "outage-"+tt.name, testWorkerID, "test")
			job = tc.exhaustRetries(t, job, testWorkerID, "test")
			// No backup is configured, so the final failure fails the job.
			tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, "codex", tt.errorMsg)
			updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
			if tt.wantOutage {
				assert.True(t, strings.HasPrefix(updated.Error, review.OutageErrorPrefix), updated.Error)
			} else {
				assert.Equal(t, tt.errorMsg, updated.Error, "raw error should be stored verbatim")
			}
		})
	}
}

func TestWorkerPoolCancelJobFinalCheckDeadlockSafe(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "deadlock-test", testWorkerID)

	canceled := false
	cancelFunc := func() {
		canceled = true
		// The cancel takes the running-jobs lock, so CancelJob deadlocks if it
		// calls cancel while holding that lock.
		tc.Pool.runningJobsMu.Lock()
		delete(tc.Pool.runningJobs, job.ID)
		tc.Pool.runningJobsMu.Unlock()
	}

	tc.Pool.testHookAfterSecondCheck = func() {
		tc.Pool.registerRunningJob(job.ID, cancelFunc, time.Time{}, nil)
	}

	done := make(chan bool)
	go func() {
		done <- tc.Pool.CancelJob(job.ID)
	}()

	select {
	case result := <-done:
		assert.True(t, result, "CancelJob should return true")
	case <-time.After(2 * time.Second):
		require.Condition(t, func() bool {
			return false
		}, "CancelJob deadlocked - cancel() called while holding lock")
	}

	assert.True(t, canceled, "Job should have been canceled via final check path")
}

func TestAgentCooldown(t *testing.T) {
	cfg := config.DefaultConfig()
	pool := NewWorkerPool(nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil)

	// Not cooling down initially
	assert.False(t, pool.isAgentCoolingDown("gemini"), "expected gemini not in cooldown initially")

	// Set cooldown
	pool.cooldownAgent("gemini", time.Now().Add(1*time.Hour))
	assert.True(t, pool.isAgentCoolingDown("gemini"), "expected gemini in cooldown after set")

	// Different agent not affected
	assert.False(t, pool.isAgentCoolingDown("codex"), "expected codex not in cooldown")

	// Expired cooldown returns false
	pool.cooldownAgent("codex", time.Now().Add(-1*time.Second))
	assert.False(t, pool.isAgentCoolingDown("codex"), "expected expired cooldown to return false")

	// A later shorter cooldown still leaves the agent cooling down.
	// Duration-specific shortening behavior is covered below.
	pool.cooldownAgent("gemini", time.Now().Add(1*time.Minute))
	assert.True(t, pool.isAgentCoolingDown("gemini"), "expected gemini to remain in cooldown")
}

func TestAgentCooldown_ShorterCooldownReplacesExisting(t *testing.T) {
	cfg := config.DefaultConfig()
	pool := NewWorkerPool(nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil)

	start := time.Now()
	pool.cooldownAgent("codex", start.Add(30*time.Minute))
	pool.cooldownAgent("codex", start.Add(2*time.Minute))

	pool.agentCooldownsMu.RLock()
	expiry, ok := pool.agentCooldowns["codex"]
	pool.agentCooldownsMu.RUnlock()
	require.True(t, ok, "expected codex cooldown entry")
	assert.WithinDuration(t, start.Add(2*time.Minute), expiry, time.Minute)
}

func TestAgentCooldown_CheckClampsExistingCooldownToConfiguredCap(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.AgentQuotaCooldown = "5m"
	pool := NewWorkerPool(nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil)

	start := time.Now()
	pool.agentCooldownsMu.Lock()
	pool.agentCooldowns["codex"] = start.Add(time.Hour)
	pool.agentCooldownsMu.Unlock()

	require.True(t, pool.isAgentCoolingDown("codex"))

	pool.agentCooldownsMu.RLock()
	expiry, ok := pool.agentCooldowns["codex"]
	pool.agentCooldownsMu.RUnlock()
	require.True(t, ok, "expected codex cooldown entry")
	assert.WithinDuration(t, start.Add(5*time.Minute), expiry, time.Minute)
}

func TestAgentCooldown_ExpiredEntryDeleted(t *testing.T) {
	cfg := config.DefaultConfig()
	pool := NewWorkerPool(
		nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil,
	)

	// Set an already-expired cooldown
	pool.cooldownAgent("gemini", time.Now().Add(-1*time.Second))

	// Should return false and clean up the entry
	assert.False(t, pool.isAgentCoolingDown("gemini"), "expected expired cooldown to return false")

	// Entry should be deleted from the map
	pool.agentCooldownsMu.RLock()
	_, exists := pool.agentCooldowns["gemini"]
	pool.agentCooldownsMu.RUnlock()
	assert.False(t, exists, "expected expired entry to be deleted from map")
}

func TestAgentCooldown_RefreshDuringUpgrade(t *testing.T) {
	cfg := config.DefaultConfig()
	pool := NewWorkerPool(
		nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil,
	)

	// Set an already-expired cooldown so RLock path enters upgrade
	pool.cooldownAgent("gemini", time.Now().Add(-1*time.Second))

	// Use the test hook to refresh the cooldown in the window
	// between RUnlock and Lock, simulating a concurrent goroutine.
	pool.testHookCooldownLockUpgrade = func() {
		pool.agentCooldownsMu.Lock()
		pool.agentCooldowns["gemini"] = time.Now().Add(1 * time.Hour)
		pool.agentCooldownsMu.Unlock()
	}

	// The read-lock path sees expired, upgrades, recheck sees
	// refreshed entry — should return true.
	assert.True(t, pool.isAgentCoolingDown("gemini"), "expected refreshed cooldown to return true")
}

func TestProcessJob_CooldownResolvesAlias(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	// Enqueue a job with the alias "claude" (canonical: "claude-code")
	claimed := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "claude")
	job := claimed

	// Cool down "claude-code" (canonical name)
	tc.Pool.cooldownAgent(
		"claude-code", time.Now().Add(1*time.Hour),
	)

	// processJob should detect cooldown via alias resolution
	tc.Pool.processJob(testWorkerID, claimed)

	tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
}

func TestProcessJob_CIReviewCooldownFailsOverToBackup(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	cfg := config.DefaultConfig()
	cfg.DefaultBackupAgent = "test"
	tc.reconfigurePool(cfg)

	claimed := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	claimed.Source = storage.JobSourceCI
	claimed.CIBaseBranch = "main"
	tc.Pool.cooldownAgent("codex", time.Now().Add(time.Hour))

	tc.Pool.processJob(testWorkerID, claimed)

	updated := tc.assertJobStatus(t, claimed.ID, storage.JobStatusQueued)
	assert := assert.New(t)
	assert.Equal("test", updated.Agent)
	assert.Empty(updated.Error)
}

func TestFailOrRetryInner_CIQuotaFailsOverToBackup(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	job := tc.createJobWithAgent(t, sha, "codex")
	_, err := tc.DB.ExecContext(t.Context(),
		`UPDATE review_jobs
		 SET source = ?, ci_base_branch = ?, backup_agent = ?, backup_model = ?
		 WHERE id = ?`,
		storage.JobSourceCI, "main", "test", "ci-backup-model", job.ID,
	)
	require.NoError(t, err)
	job, err = tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)

	tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, "codex", "resource exhausted: reset after 1h")

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert := assert.New(t)
	assert.Equal("test", updated.Agent)
	assert.Equal("ci-backup-model", updated.Model)
	assert.Empty(updated.Error)
	assert.True(tc.Pool.isAgentCoolingDown("codex"), "quota should cool down the configured agent")
}

func TestResolveBackupAgent_AliasMatchesPrimary(t *testing.T) {
	// "claude" is an alias for "claude-code". If job.Agent is "claude"
	// and backup resolves to "claude-code", they are the same agent.
	cfg := config.DefaultConfig()
	cfg.DefaultBackupAgent = "claude-code"
	pool := NewWorkerPool(
		nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil,
	)
	job := &storage.ReviewJob{
		Agent:    "claude",
		RepoPath: t.TempDir(),
	}
	got := pool.resolveBackupAgent(job)
	// Should return "" because claude == claude-code after alias
	// resolution. (May also return "" if claude-code binary is not
	// installed, which is fine — both reasons are correct.)
	assert.Empty(t, got, "resolveBackupAgent() = %q, want empty (alias match)", got)
}

func TestResolveBackupIgnoresMalformedRepoConfig(t *testing.T) {
	repoPath := t.TempDir()
	err := os.WriteFile(
		filepath.Join(repoPath, ".roborev.toml"),
		[]byte("review_backup_agent = ["),
		0o644,
	)
	require.NoError(t, err)

	cfg := config.DefaultConfig()
	cfg.DefaultBackupAgent = "test"
	cfg.DefaultBackupModel = "backup-model"

	pool := NewWorkerPool(
		nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil,
	)
	job := &storage.ReviewJob{
		Agent:    "codex",
		RepoPath: repoPath,
	}

	assert.Equal(t, "test", pool.resolveBackupAgent(job))
	assert.Equal(t, "backup-model", pool.resolveBackupModel(job))
}

// TestResolveBackupPrefersStoredJobBackup verifies F7: an explicit per-job
// backup (job.BackupAgent) wins over the workflow resolution, and both backup
// functions gate on the SAME presence check (job.BackupAgent != ""). When a
// stored backup agent is present, resolveBackupModel returns the stored model
// verbatim — even when empty — never the workflow backup model (which is
// resolved for a different agent). With no stored backup, both functions fall
// through to the workflow resolution. Uses registered agent names (codex,
// claude-code) so agent.Get resolves deterministically from the registry,
// independent of PATH.
func TestResolveBackupPrefersStoredJobBackup(t *testing.T) {
	assert := assert.New(t)

	// Workflow backup uses the "test" agent (always available) so the
	// fallthrough case returns a concrete value, proving it is distinct from
	// the stored path.
	cfg := config.DefaultConfig()
	cfg.ReviewBackupAgent = "test"
	cfg.ReviewBackupModel = "review-model"
	pool := NewWorkerPool(nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil)
	repoPath := t.TempDir()

	// Stored backup agent present, stored model empty: stored agent wins and
	// the empty stored model is returned, NOT the workflow "review-model".
	stored := &storage.ReviewJob{
		Agent: "codex", RepoPath: repoPath,
		BackupAgent: "claude-code", BackupModel: "",
	}
	assert.Equal("claude-code", pool.resolveBackupAgent(stored))
	assert.Empty(pool.resolveBackupModel(stored))

	// Stored backup agent present, stored model set: the stored model wins.
	storedWithModel := &storage.ReviewJob{
		Agent: "codex", RepoPath: repoPath,
		BackupAgent: "claude-code", BackupModel: "opus",
	}
	assert.Equal("claude-code", pool.resolveBackupAgent(storedWithModel))
	assert.Equal("opus", pool.resolveBackupModel(storedWithModel))

	// No stored backup: both functions fall through to the workflow resolution.
	none := &storage.ReviewJob{Agent: "codex", RepoPath: repoPath}
	assert.Equal("test", pool.resolveBackupAgent(none))
	assert.Equal("review-model", pool.resolveBackupModel(none))

	// Synthesis backups are explicit opt-in. Without a stored synthesis backup,
	// the job must not inherit the generic review backup workflow.
	synthesisNoBackup := &storage.ReviewJob{
		Agent: "codex", RepoPath: repoPath, JobType: storage.JobTypeSynthesis,
	}
	assert.Empty(pool.resolveBackupAgent(synthesisNoBackup))
	assert.Empty(pool.resolveBackupModel(synthesisNoBackup))

	synthesisStored := &storage.ReviewJob{
		Agent: "codex", RepoPath: repoPath, JobType: storage.JobTypeSynthesis,
		BackupAgent: "claude-code", BackupModel: "opus",
	}
	assert.Equal("claude-code", pool.resolveBackupAgent(synthesisStored))
	assert.Equal("opus", pool.resolveBackupModel(synthesisStored))
}

// TestResolveBackupModelSkipsMispairedACPInheritedDefault verifies the
// failover path applies the ACP backup pairing guard: a global
// default_backup_model inherited by a workflow-selected ACP backup agent
// pairs with default_backup_agent (unset here), so persisting it would hand
// the ACP agent a model it never advertised and the failover attempt would
// fail again. The guard surfaces [acp.<name>].model instead. Non-ACP backups keep
// legacy inheritance.
func TestResolveBackupModelSkipsMispairedACPInheritedDefault(t *testing.T) {
	assert := assert.New(t)
	repoPath := t.TempDir()
	job := &storage.ReviewJob{Agent: "codex", RepoPath: repoPath}

	// Mispaired: ACP backup agent from review_backup_agent, model inherited
	// from default_backup_model -> [acp.<name>].model wins.
	cfg := config.DefaultConfig()
	cfg.ACP = config.ACPAgentConfigs{"agy-acp": {Model: "gemini-3.5-flash"}}
	cfg.ReviewBackupAgent = "acp.agy-acp"
	cfg.DefaultBackupModel = "gpt-5.4-mini"
	pool := NewWorkerPool(nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil)
	assert.Equal("gemini-3.5-flash", pool.resolveBackupModel(job))

	// Same-layer pair: default_backup_agent IS the ACP agent, so the
	// default_backup_model configured alongside it is honored.
	cfgPaired := config.DefaultConfig()
	cfgPaired.ACP = config.ACPAgentConfigs{"agy-acp": {Model: "gemini-3.5-flash"}}
	cfgPaired.DefaultBackupAgent = "acp.agy-acp"
	cfgPaired.DefaultBackupModel = "gemini-3.0-pro"
	poolPaired := NewWorkerPool(nil, NewStaticConfig(cfgPaired), 1, NewBroadcaster(), nil, nil)
	assert.Equal("gemini-3.0-pro", poolPaired.resolveBackupModel(job))

	// Non-ACP backup: inherited default_backup_model keeps legacy behavior.
	cfgLegacy := config.DefaultConfig()
	cfgLegacy.ReviewBackupAgent = "claude"
	cfgLegacy.DefaultBackupModel = "claude-sonnet"
	poolLegacy := NewWorkerPool(nil, NewStaticConfig(cfgLegacy), 1, NewBroadcaster(), nil, nil)
	assert.Equal("claude-sonnet", poolLegacy.resolveBackupModel(job))

	// Cross-file mispair: a repo-layer review_backup_agent selects the ACP
	// agent while the only backup model is a global review_backup_model
	// written against the global backup agent resolution (empty here). The
	// repo agent override must not capture the global model on failover
	// either.
	repoOverridePath := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(repoOverridePath, ".roborev.toml"),
		[]byte("review_backup_agent = \"acp.agy-acp\"\n"),
		0o644,
	))
	cfgCross := config.DefaultConfig()
	cfgCross.ACP = config.ACPAgentConfigs{"agy-acp": {Model: "gemini-3.5-flash"}}
	cfgCross.ReviewBackupModel = "gpt-5.4"
	poolCross := NewWorkerPool(nil, NewStaticConfig(cfgCross), 1, NewBroadcaster(), nil, nil)
	crossJob := &storage.ReviewJob{Agent: "codex", RepoPath: repoOverridePath}
	assert.Equal("gemini-3.5-flash", poolCross.resolveBackupModel(crossJob))
}

func TestResolveBackupAgentHonorsConfiguredCommands(t *testing.T) {
	for _, tt := range []struct {
		name       string
		binary     string
		windowsExt string // "" skips the case on Windows
		configure  func(cfg *config.Config, binPath string)
		want       string
	}{
		{
			name: "agent command override", binary: "backup-claude",
			configure: func(cfg *config.Config, _ string) {
				cfg.ReviewBackupAgent, cfg.ClaudeCodeCmd = "claude-code", "backup-claude"
			},
			want: "claude-code",
		},
		{
			name: "config command path", binary: "gemini-wrapper", windowsExt: ".exe",
			configure: func(cfg *config.Config, binPath string) {
				cfg.ReviewBackupAgent, cfg.GeminiCmd = "gemini", binPath
			},
			want: "gemini",
		},
		{
			name: "missing configured command does not use default candidate", binary: "agy", windowsExt: ".exe",
			configure: func(cfg *config.Config, _ string) {
				cfg.ReviewBackupAgent, cfg.GeminiCmd = "gemini", "gemini"
			},
		},
		{
			name: "ACP name", binary: "custom-acp", windowsExt: ".cmd",
			configure: func(cfg *config.Config, binPath string) {
				cfg.ReviewBackupAgent = "acp.my-acp"
				cfg.ACP = config.ACPAgentConfigs{"my-acp": {Command: binPath}}
			},
			want: "acp.my-acp",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			binPath := filepath.Join(t.TempDir(), tt.binary)
			script := "#!/bin/sh\nexit 0\n"
			if runtime.GOOS == "windows" {
				if tt.windowsExt == "" {
					t.Skip("shell fake command uses POSIX permissions")
				}
				binPath += tt.windowsExt
				if tt.windowsExt == ".cmd" {
					script = "@echo off\r\nexit /b 0\r\n"
				}
			}
			require.NoError(t, os.WriteFile(binPath, []byte(script), 0o755))
			t.Setenv("PATH", filepath.Dir(binPath))
			cfg := config.DefaultConfig()
			tt.configure(cfg, binPath)
			pool := NewWorkerPool(nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil)

			assert.Equal(t, tt.want, pool.resolveBackupAgent(&storage.ReviewJob{Agent: "codex", RepoPath: t.TempDir()}))
		})
	}
}

func TestResolveReviewJobAgentUsesCISnapshottedACPConfig(t *testing.T) {
	binDir := t.TempDir()
	frozenCommand := filepath.Join(binDir, "frozen-goose")
	liveCommand := filepath.Join(binDir, "live-goose")
	if runtime.GOOS == "windows" {
		frozenCommand += ".cmd"
		liveCommand += ".cmd"
	}
	script := []byte("#!/bin/sh\nexit 0\n")
	require.NoError(t, os.WriteFile(frozenCommand, script, 0o755))
	require.NoError(t, os.WriteFile(liveCommand, script, 0o755))

	repoPath := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoPath, ".roborev.toml"),
		fmt.Appendf(nil, "[acp.goose]\ncommand = %q\n", liveCommand), 0o644))
	snapshot, err := json.Marshal(struct {
		ACP config.ACPAgentConfigs `json:"acp"`
	}{ACP: config.ACPAgentConfigs{"goose": {Command: frozenCommand}}})
	require.NoError(t, err)
	job := &storage.ReviewJob{
		Source: storage.JobSourceCI, RepoPath: repoPath, Agent: "acp.goose",
		PanelMemberConfigJSON: string(snapshot),
	}

	configured, err := resolveReviewJobAgent(job, config.DefaultConfig())
	require.NoError(t, err)
	configuredACP, ok := configured.(*agent.ACPAgent)
	require.True(t, ok)
	assert.Equal(t, "acp.goose", configuredACP.Name())
	assert.Equal(t, frozenCommand, configuredACP.CommandName())
}

func TestResolveReviewJobAgentLegacyCIUsesWorkingTreeACPConfig(t *testing.T) {
	binDir := t.TempDir()
	liveCommand := filepath.Join(binDir, "live-goose")
	if runtime.GOOS == "windows" {
		liveCommand += ".cmd"
	}
	require.NoError(t, os.WriteFile(liveCommand, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	repoPath := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoPath, ".roborev.toml"),
		fmt.Appendf(nil, "[acp.goose]\ncommand = %q\n", liveCommand), 0o644))
	job := &storage.ReviewJob{
		Source: storage.JobSourceCI, RepoPath: repoPath, Agent: "acp.goose",
		PanelMemberConfigJSON: `{"name":"legacy-member"}`,
	}

	configured, err := resolveReviewJobAgent(job, config.DefaultConfig())
	require.NoError(t, err)
	configuredACP, ok := configured.(*agent.ACPAgent)
	require.True(t, ok)
	assert.Equal(t, liveCommand, configuredACP.CommandName())
}

func TestCIMemberFailoverUsesSnapshottedACPBackup(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	binDir := t.TempDir()
	frozenCommand := filepath.Join(binDir, "frozen-backup-goose")
	liveCommand := filepath.Join(binDir, "live-backup-goose")
	if runtime.GOOS == "windows" {
		frozenCommand += ".cmd"
		liveCommand += ".cmd"
	}
	script := []byte("#!/bin/sh\nexit 0\n")
	require.NoError(t, os.WriteFile(frozenCommand, script, 0o755))
	require.NoError(t, os.WriteFile(liveCommand, script, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, ".roborev.toml"),
		fmt.Appendf(nil, "[acp.goose]\ncommand = %q\n", liveCommand), 0o644))
	snapshot, err := json.Marshal(ciPanelMemberConfig{
		Agent: "test", BackupAgent: "acp.goose", BackupModel: "backup-model",
		ACP: config.ACPAgentConfigs{"goose": {Command: frozenCommand}},
	})
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, GitRef: testutil.GetHeadSHA(t, tc.TmpDir),
		Agent: "test", Model: "primary-model", Source: storage.JobSourceCI,
		BackupAgent: "acp.goose", BackupModel: "backup-model",
		PanelMemberConfigJSON: string(snapshot),
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	failedOver, err := tc.DB.FailoverJobToTarget(t.Context(), job.ID, testWorkerID, "acp.goose", "backup-model", "", "")
	require.NoError(t, err)
	require.True(t, failedOver)
	failedOverJob, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, "acp.goose", failedOverJob.Agent)
	assert.Equal(t, "backup-model", failedOverJob.Model)

	configured, err := resolveReviewJobAgent(failedOverJob, config.DefaultConfig())
	require.NoError(t, err)
	configuredACP, ok := configured.(*agent.ACPAgent)
	require.True(t, ok)
	assert.Equal(t, frozenCommand, configuredACP.CommandName())
}

func TestFailOrRetryInner_ProviderQuotaCooldownDoesNotExceedConfiguredCooldown(t *testing.T) {
	resetAt := func(d time.Duration) func(time.Time) agent.LimitClassification {
		return func(start time.Time) agent.LimitClassification {
			return agent.LimitClassification{ResetAt: start.Add(d)}
		}
	}
	cooldownFor := func(d time.Duration) func(time.Time) agent.LimitClassification {
		return func(time.Time) agent.LimitClassification { return agent.LimitClassification{CooldownFor: d} }
	}
	tests := []struct {
		name  string
		limit func(start time.Time) agent.LimitClassification
		want  time.Duration
	}{
		{"later provider reset is capped by config", resetAt(time.Hour), 5 * time.Minute},
		{"earlier provider reset is honored", resetAt(2 * time.Minute), 2 * time.Minute},
		{"longer provider duration is capped by config", cooldownFor(time.Hour), 5 * time.Minute},
		{"shorter provider duration is honored", cooldownFor(2 * time.Minute), 2 * time.Minute},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			cfg := config.DefaultConfig()
			cfg.AgentQuotaCooldown = "5m"
			tc.reconfigurePool(cfg)

			sha := testutil.GetHeadSHA(t, tc.TmpDir)
			job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
			start := time.Now()
			tc.Pool.classify = func(agentName, msg string) agent.LimitClassification {
				cls := tt.limit(start)
				cls.Kind, cls.Agent, cls.Message = agent.LimitKindQuota, agentName, msg
				return cls
			}

			tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, "codex",
				"codex stream reported failure: You've hit your usage limit.",
			)

			tc.Pool.agentCooldownsMu.RLock()
			expiry, ok := tc.Pool.agentCooldowns["codex"]
			tc.Pool.agentCooldownsMu.RUnlock()
			require.True(t, ok, "expected codex cooldown entry")
			assert.WithinDuration(t, start.Add(tt.want), expiry, time.Minute)
		})
	}
}

func TestFailOrRetryInner_SessionLimitCoolsDownAndSkipsRetries(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJob(t, sha, testWorkerID)

	// Stub classifier: any error message containing the marker yields
	// KindSession with a 1-hour CooldownFor. Tests the seam without
	// depending on real Claude wording.
	tc.Pool.classify = func(agentName, msg string) agent.LimitClassification {
		if strings.Contains(msg, "MARKER-SESSION-LIMIT") {
			return agent.LimitClassification{
				Kind:        agent.LimitKindSession,
				Agent:       agentName,
				CooldownFor: 1 * time.Hour,
				Message:     msg,
			}
		}
		return agent.LimitClassification{Kind: agent.LimitKindNone, Agent: agentName, Message: msg}
	}

	tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, "test", "boom MARKER-SESSION-LIMIT")

	assert := assert.New(t)
	assert.True(tc.Pool.isAgentCoolingDown("test"), "agent should be in cooldown")

	// retry_count must NOT have advanced — quota/session errors skip
	// retries entirely (matches the original isQuotaError semantics).
	got, err := tc.DB.GetJobRetryCount(job.ID)
	require.NoError(t, err)
	assert.Equal(0, got, "session-limit error must not consume a retry slot")
}

func TestFailOrRetryInner_RebuttalLimitErrorsCoolDownWithoutRetryOrFailover(t *testing.T) {
	originalBackup, err := agent.Get("claude-code")
	require.NoError(t, err)
	agent.Register(&agent.FakeAgent{NameStr: "claude-code"})
	t.Cleanup(func() { agent.Register(originalBackup) })

	for _, limit := range []struct {
		name string
		kind agent.LimitKind
	}{
		{name: "quota", kind: agent.LimitKindQuota},
		{name: "session", kind: agent.LimitKindSession},
	} {
		t.Run(limit.name, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			cfg := config.DefaultConfig()
			cfg.ReviewBackupAgent = "claude-code"
			tc.reconfigurePool(cfg)
			sha := testutil.GetHeadSHA(t, tc.TmpDir)
			commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
			require.NoError(t, err)
			queued, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
				RepoID: tc.Repo.ID, CommitID: commit.ID, GitRef: sha, Agent: "test",
				JobType: storage.JobTypeTask, Source: storage.JobSourceRebuttal,
			})
			require.NoError(t, err)
			job, err := tc.DB.ClaimJob(testWorkerID)
			require.NoError(t, err)
			require.NotNil(t, job)
			assert.Equal(t, queued.ID, job.ID)

			tc.Pool.classify = func(agentName, msg string) agent.LimitClassification {
				return agent.LimitClassification{
					Kind: limit.kind, Agent: agentName, CooldownFor: time.Hour, Message: msg,
				}
			}

			tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, "test", "provider limit")

			updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
			assert.Equal(t, "test", updated.Agent)
			assert.True(t, tc.Pool.isAgentCoolingDown("test"))
			retryCount, err := tc.DB.GetJobRetryCount(job.ID)
			require.NoError(t, err)
			assert.Zero(t, retryCount)
		})
	}
}

func TestFailOrRetryInner_SessionLimitFinalFailureIsRetryableOutage(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJobWithAgent(t, "session-limit-outage-test", testWorkerID, "claude-code")
	job = tc.exhaustRetries(t, job, testWorkerID, "claude-code")

	errText := "agent: claude-code failed\nstream: stream errors: You've hit your session limit · resets 5:50am (UTC): exit status 1"
	tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, "claude-code", errText)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert := assert.New(t)
	assert.True(tc.Pool.isAgentCoolingDown("claude-code"), "agent should be in cooldown")
	assert.True(strings.HasPrefix(updated.Error, review.OutageErrorPrefix),
		"session-limit failure should be retryable outage, got %q", updated.Error)
	assert.False(strings.HasPrefix(updated.Error, review.QuotaErrorPrefix),
		"session-limit failure should not be stored as quota skip")
}

func TestFailOrRetryInner_UnmatchedAgentErrorLogsWarn(t *testing.T) {
	tc := newWorkerTestContext(t, 1)

	// Capture log output by swapping the standard logger's writer.
	var buf bytes.Buffer
	origOutput := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(origOutput) })

	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJob(t, sha, testWorkerID)

	tc.Pool.classify = func(agentName, msg string) agent.LimitClassification {
		return agent.LimitClassification{Kind: agent.LimitKindNone, Agent: agentName, Message: msg}
	}

	tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, "test", "some brand new error wording from a future agent")

	logged := buf.String()
	assert := assert.New(t)
	assert.Contains(logged, "unclassified agent error", "expected WARN line for unmatched error")
	assert.Contains(logged, "from test:", "log line should include agent name as 'from <agent>:'")
	assert.Contains(logged, "some brand new error wording", "log line should include error preview")
}

func TestNonRetryableAgentErrorsSkipRetries(t *testing.T) {
	const message = "stream disconnected before completion: Access denied: web search is not authorized for this identity."
	for _, tt := range []struct {
		name, backup string
		executionErr error
		wantStatus   storage.JobStatus
		wantError    string
	}{
		{"unavailable without backup", "", agent.MarkUnavailable(errors.New("native package missing: platform helper absent")), storage.JobStatusFailed, review.UnavailableErrorPrefix + "agent: native package missing: platform helper absent"},
		{"unavailable with backup", "test", agent.MarkUnavailable(errors.New("native package missing")), storage.JobStatusQueued, ""},
		{"permission refusal", "", errors.New(message), storage.JobStatusFailed, "agent: " + message},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			cfg := config.DefaultConfig()
			cfg.DefaultBackupAgent = tt.backup
			tc.reconfigurePool(cfg)
			job := tc.createAndClaimJobWithAgent(t, "non-retryable", testWorkerID, "codex")
			job.RepoPath = tc.TmpDir

			tc.Pool.failOrRetryAgentExecutionContext(
				t.Context(), testWorkerID, job, tc.Pool.cfgGetter.Config(), "codex", "", tt.executionErr,
			)

			updated := tc.assertJobStatus(t, job.ID, tt.wantStatus)
			assert := assert.New(t)
			if tt.backup != "" {
				assert.Equal(tt.backup, updated.Agent)
			} else {
				assert.Equal(tt.wantError, updated.Error)
			}
			retries, err := tc.DB.GetJobRetryCount(job.ID)
			require.NoError(t, err)
			assert.Zero(retries)
			assert.False(tc.Pool.isAgentCoolingDown("codex"))
		})
	}
}

func TestSignedOutAgentFailsWithSignInMessage(t *testing.T) {
	t.Cleanup(func() { agent.ClearSignInNeeded("codex") })
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJobWithAgent(t, "signed-out", testWorkerID, "codex")
	job.RepoPath = tc.TmpDir
	stderr := "exit status 1 (parse error: no valid codex --json events parsed from output) stderr: Error: Not logged in"

	tc.Pool.failOrRetryAgentExecutionContext(
		t.Context(), testWorkerID, job, tc.Pool.cfgGetter.Config(), "codex", "codex",
		agent.MarkUnavailable(errors.New(stderr)),
	)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.True(t, strings.HasPrefix(updated.Error, "codex isn't signed in. Run `codex login`."), updated.Error)
	assert.Contains(t, updated.Error, "Details: ")
	assert.Contains(t, updated.Error, "Not logged in")
	retries, err := tc.DB.GetJobRetryCount(job.ID)
	require.NoError(t, err)
	assert.Zero(t, retries)
	assert.True(t, agent.SignInNeeded("codex"))
}

func TestCodexMissingCredentialsFailsWithSignInMessage(t *testing.T) {
	t.Cleanup(func() { agent.ClearSignInNeeded("codex") })
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJobWithAgent(t, "codex-401", testWorkerID, "codex")
	job.RepoPath = tc.TmpDir

	tc.Pool.failOrRetryAgentExecutionContext(
		t.Context(), testWorkerID, job, tc.Pool.cfgGetter.Config(), "codex", "codex-nightly",
		errors.New("unexpected status 401 Unauthorized: Missing bearer or basic authentication"),
	)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.True(t, strings.HasPrefix(updated.Error, "codex isn't signed in. Sign in to its CLI."), updated.Error)
	assert.True(t, agent.SignInNeeded("codex"))
}

func TestOpenRouterAuthenticationFailureDoesNotMarkOpenAISignedOut(t *testing.T) {
	agent.ClearSignInNeeded("codex")
	t.Cleanup(func() { agent.ClearSignInNeeded("codex") })
	t.Setenv("OPENROUTER_API_KEY", "sk-or-secret")
	tc := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	cfg.Agent.Codex.Providers = map[string]config.CodexProviderProfile{"openrouter": {EnvKey: "OPENROUTER_API_KEY"}}
	// The daemon has dropped the profile since the job launched.
	tc.reconfigurePool(config.DefaultConfig())
	job := tc.createAndClaimJobWithAgent(t, "openrouter-401", testWorkerID, "codex")
	job.Provider = " openrouter "
	job.RequestedProvider = "openrouter"
	tc.Pool.failOrRetryAgentExecutionContext(
		t.Context(), testWorkerID, job, cfg, "codex", "codex",
		errors.New("unexpected status 401 Unauthorized: Missing bearer or basic authentication (key sk-or-secret)"),
	)
	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.NotContains(t, updated.Error, "sk-or-secret")
	assert.Contains(t, updated.Error, `provider "openrouter" authentication failed; check the daemon's Codex login or the provider's API key`)
	assert.Contains(t, updated.Error, "401 Unauthorized: Missing bearer or basic authentication")
	assert.False(t, agent.SignInNeeded("codex"))
}

func TestClaudeWeeklyLimitFailsOverToBackupWithoutRetry(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	cfg.DefaultBackupAgent = "test"
	cfg.DefaultBackupModel = "claude-sonnet"
	cfg.AgentQuotaCooldown = "10m"
	tc.reconfigurePool(cfg)

	job := tc.createAndClaimJobWithAgent(t, "claude-weekly-limit", testWorkerID, "claude-code")
	job.RepoPath = tc.TmpDir
	start := time.Now()
	executionErr := errors.New("claude-code failed\nstream: stream errors: You've hit your weekly limit · resets 4pm (UTC): exit status 1")
	classification := agent.ClassifyLimit("claude-code", executionErr.Error())
	assert.Equal(t, agent.LimitKindQuota, classification.Kind)
	assert.True(t, classification.ResetAt.IsZero())
	assert.Zero(t, classification.CooldownFor)

	tc.Pool.failOrRetryAgentExecutionContext(
		t.Context(), testWorkerID, job, tc.Pool.cfgGetter.Config(), "claude-code", "", executionErr,
	)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert.Equal(t, "test", updated.Agent)
	assert.Equal(t, "claude-sonnet", updated.Model)
	retryCount, err := tc.DB.GetJobRetryCount(job.ID)
	require.NoError(t, err)
	assert.Zero(t, retryCount)

	tc.Pool.agentCooldownsMu.RLock()
	expiry, ok := tc.Pool.agentCooldowns["claude-code"]
	tc.Pool.agentCooldownsMu.RUnlock()
	require.True(t, ok, "expected claude-code cooldown entry")
	assert.WithinDuration(t, start.Add(10*time.Minute), expiry, time.Minute)
}

func TestUnavailableAgentErrorSkipsCoolingBackup(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	cfg.DefaultBackupAgent = "test"
	tc.reconfigurePool(cfg)
	tc.Pool.cooldownAgent("test", time.Now().Add(time.Hour))
	job := tc.createAndClaimJobWithAgent(t, "unavailable-cooling-backup", testWorkerID, "codex")
	job.RepoPath = tc.TmpDir

	tc.Pool.failOrRetryAgentExecutionContext(
		t.Context(), testWorkerID, job, tc.Pool.cfgGetter.Config(), "codex", "",
		agent.MarkUnavailable(errors.New("native package missing")),
	)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.Equal(t, "codex", updated.Agent)
	assert.True(t, strings.HasPrefix(updated.Error, review.UnavailableErrorPrefix))
}

// Quota and session limits skip retries, cool the agent down, and fail with a
// prefix that tells users to wait; other agent errors retry.
func TestFailOrRetryInner_AgentLimitsSkipRetries(t *testing.T) {
	tests := []struct {
		name       string
		agentName  string
		errorText  string
		wantPrefix string // "" means the error is retried
	}{
		{
			name:       "quota",
			agentName:  "gemini",
			errorText:  "resource exhausted: reset after 1h",
			wantPrefix: review.QuotaErrorPrefix,
		},
		{
			name:       "quota exhausted wording",
			agentName:  "gemini",
			errorText:  "quota exhausted, reset after 2h",
			wantPrefix: review.QuotaErrorPrefix,
		},
		{name: "non-quota error still retries", agentName: "gemini", errorText: "connection reset"},
		{
			name:      "codex usage limit",
			agentName: "codex",
			// Captured from a production daemon log; Codex renders "You’ve" with U+2019.
			errorText: "agent: codex failed: exit status 1 (parse error: codex stream reported " +
				"failure: You\u2019ve hit your usage limit. Visit " +
				"https://chatgpt.com/settings/usage to purchase more credits or try again at " +
				"Oct 14th, 2026 3:31 AM.)",
			wantPrefix: review.QuotaErrorPrefix,
		},
		{
			name:       "claude session limit",
			agentName:  "claude-code",
			errorText:  "stream errors: You\u2019ve hit your session limit \u00b7 resets 5:50am (UTC)",
			wantPrefix: review.OutageErrorPrefix,
		},
		{
			name:       "claude weekly limit",
			agentName:  "claude-code",
			errorText:  "stream errors: You\u2019ve hit your weekly limit \u00b7 resets 4pm (UTC)",
			wantPrefix: review.QuotaErrorPrefix,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			sha := testutil.GetHeadSHA(t, tc.TmpDir)
			job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, tt.agentName)
			_, eventCh := tc.Broadcaster.Subscribe("")

			tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, tt.agentName, tt.errorText)

			retryCount, err := tc.DB.GetJobRetryCount(job.ID)
			require.NoError(t, err)
			if tt.wantPrefix == "" {
				tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
				assert.Equal(t, 1, retryCount)
				assert.False(t, tc.Pool.isAgentCoolingDown(tt.agentName), "expected no cooldown for a non-limit error")
				return
			}
			updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
			assert.True(t, strings.HasPrefix(updated.Error, tt.wantPrefix), updated.Error)
			assert.Zero(t, retryCount)
			assert.True(t, tc.Pool.isAgentCoolingDown(tt.agentName), "expected cooldown after a limit error")
			ev, ok := waitForEvent(t, eventCh, time.Second)
			require.True(t, ok, "no broadcast event received")
			assert.Equal(t, "review.failed", ev.Type)
			assert.True(t, strings.HasPrefix(ev.Error, tt.wantPrefix), ev.Error)
		})
	}
}

func TestUnavailableAgentErrorPreservesLimitClassification(t *testing.T) {
	tests := []struct {
		name       string
		agentName  string
		errorText  string
		wantStatus storage.JobStatus
		wantPrefix string
		wantRetry  int
		wantCool   bool
	}{
		{
			name:       "transient",
			agentName:  "codex",
			errorText:  "503 Service Unavailable",
			wantStatus: storage.JobStatusQueued,
			wantRetry:  1,
		},
		{
			name:       "quota",
			agentName:  "codex",
			errorText:  "you've hit your usage limit",
			wantStatus: storage.JobStatusFailed,
			wantPrefix: review.QuotaErrorPrefix,
			wantCool:   true,
		},
		{
			name:       "session",
			agentName:  "claude-code",
			errorText:  "you've hit your session limit",
			wantStatus: storage.JobStatusFailed,
			wantPrefix: review.OutageErrorPrefix,
			wantCool:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			job := tc.createAndClaimJobWithAgent(t, "unavailable-"+tt.name, testWorkerID, tt.agentName)
			job.RepoPath = tc.TmpDir

			tc.Pool.failOrRetryAgentExecutionContext(
				t.Context(), testWorkerID, job, tc.Pool.cfgGetter.Config(), tt.agentName, "",
				agent.MarkUnavailable(errors.New(tt.errorText)),
			)

			updated := tc.assertJobStatus(t, job.ID, tt.wantStatus)
			if tt.wantPrefix != "" {
				assert.True(t, strings.HasPrefix(updated.Error, tt.wantPrefix))
				assert.False(t, strings.HasPrefix(updated.Error, review.UnavailableErrorPrefix))
			}
			retryCount, err := tc.DB.GetJobRetryCount(job.ID)
			require.NoError(t, err)
			assert.Equal(t, tt.wantRetry, retryCount)
			assert.Equal(t, tt.wantCool, tc.Pool.isAgentCoolingDown(tt.agentName))
		})
	}
}

func TestUnavailableAgentErrorUsesAttachedLimitClassification(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJobWithAgent(t, "unavailable-attached-quota", testWorkerID, "codex")
	job.RepoPath = tc.TmpDir

	tc.Pool.failOrRetryAgentExecutionContext(
		t.Context(), testWorkerID, job, tc.Pool.cfgGetter.Config(), "codex", "",
		agent.MarkUnavailable(agent.WithLimitClassification(
			errors.New("bounded diagnostics"),
			agent.LimitClassification{Kind: agent.LimitKindQuota, Agent: "codex"},
		)),
	)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.True(t, strings.HasPrefix(updated.Error, review.QuotaErrorPrefix))
	assert.True(t, tc.Pool.isAgentCoolingDown("codex"))
}

func TestFailOrRetryInner_SetsRetryNotBefore(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJob(t, sha, testWorkerID)

	// A long backoff makes the test robust to setup overhead. We don't
	// wait for it to elapse — we just verify the column is populated and
	// is in the future.
	tc.Pool.retryBackoff = time.Hour

	tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, "gemini", "connection reset")
	tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)

	var stored sql.NullString
	require.NoError(t, tc.DB.QueryRowContext(t.Context(), `SELECT retry_not_before FROM review_jobs WHERE id = ?`, job.ID).Scan(&stored))
	require.True(t, stored.Valid, "retry_not_before should be set with non-zero retryBackoff")

	parsed, err := time.Parse(time.RFC3339Nano, stored.String)
	require.NoError(t, err, "retry_not_before should parse as RFC3339-with-nanos")
	assert.True(t, parsed.After(time.Now()),
		"retry_not_before should be in the future, got %s", stored.String)
}

func TestClaimJob_HonorsRetryNotBeforeAcrossWorkers(t *testing.T) {
	// A different worker than the one that failed must also be blocked
	// by retry_not_before — that's the whole point of moving the gate
	// from a per-worker sleep to a job column.
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJob(t, sha, "worker-A")

	tc.Pool.retryBackoff = time.Hour
	tc.Pool.failOrRetryAgentContext(t.Context(), "worker-A", job, "gemini", "connection reset")
	tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)

	claimed, err := tc.DB.ClaimJob("worker-B")
	require.NoError(t, err)
	assert.Nil(t, claimed, "a second worker must also honor retry_not_before")
}

func TestFailoverOrFail_PassesBackupModel(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	// Configure backup agent AND backup model
	cfg := config.DefaultConfig()
	cfg.DefaultBackupAgent = "test"
	cfg.DefaultBackupModel = "claude-sonnet"
	tc.reconfigurePool(cfg)

	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	job.RepoPath = tc.TmpDir

	tc.Pool.failCooldownOrFailoverContext(t.Context(), testWorkerID, job, "codex", "quota exhausted")

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert.Equal(t, "test", updated.Agent, "agent=%q, want test (failover)", updated.Agent)
	assert.Equal(t, "claude-sonnet", updated.Model, "model=%q, want claude-sonnet (backup model)", updated.Model)
}

func TestFailoverOrFail_NoBackupFailsWithQuotaPrefix(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	job := tc.createAndClaimJob(t, sha, testWorkerID)

	// No backup configured — should fail with quota prefix
	tc.Pool.failCooldownOrFailoverContext(t.Context(), testWorkerID, job, "test", "quota exhausted")

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.True(t, strings.HasPrefix(updated.Error, review.QuotaErrorPrefix), "error=%q, want prefix %q", updated.Error, review.QuotaErrorPrefix)
}

func TestFailOrRetryInner_RetryExhaustedBackupInCooldown(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	// Configure backup agent
	cfg := config.DefaultConfig()
	cfg.DefaultBackupAgent = "test"
	tc.reconfigurePool(cfg)

	// Enqueue with agent "codex"
	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	job.RepoPath = tc.TmpDir

	// Exhaust retries
	job = tc.exhaustRetries(t, job, testWorkerID, "codex")

	// Put the backup agent in cooldown
	tc.Pool.cooldownAgent(
		"test", time.Now().Add(30*time.Minute),
	)

	// Final failure — retries exhausted, backup in cooldown
	tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, "codex", "connection reset")

	// Should be failed, NOT queued for failover to cooled-down agent
	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	// Agent should still be codex (not failed over)
	assert.Equal(t, "codex", updated.Agent, "agent=%q, want codex (no failover)", updated.Agent)
}

func TestResolveBackupAgent(t *testing.T) {
	tests := []struct {
		name       string
		jobAgent   string
		reviewType string
		config     config.Config
		want       string
	}{
		{name: "no backup configured", jobAgent: "test", config: config.Config{}, want: ""},
		{
			name:     "unknown backup agent",
			jobAgent: "test",
			config: config.Config{
				DefaultBackupAgent: "nonexistent-agent-xyz",
			},
			want: "",
		},
		{
			name:     "backup same as primary",
			jobAgent: "test",
			config: config.Config{
				DefaultBackupAgent: "test",
			},
			want: "",
		},
		{
			name:     "default review type uses review workflow",
			jobAgent: "codex",
			config: config.Config{
				ReviewBackupAgent: "test",
			},
			want: "test",
		},
		{
			name:       "security review type uses security workflow",
			jobAgent:   "codex",
			reviewType: "security",
			config: config.Config{
				SecurityBackupAgent: "test",
			},
			want: "test",
		},
		{
			name:       "design review type uses design workflow",
			jobAgent:   "codex",
			reviewType: "design",
			config: config.Config{
				DesignBackupAgent: "test",
			},
			want: "test",
		},
		{
			name:       "workflow mismatch returns empty",
			jobAgent:   "codex",
			reviewType: "security",
			config: config.Config{
				ReviewBackupAgent: "test",
			},
			want: "",
		},
		{
			name:     "default_backup_agent fallback",
			jobAgent: "codex",
			config: config.Config{
				DefaultBackupAgent: "test",
			},
			want: "test",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.DefaultConfig()

			// Merge test config with defaults
			cfg.DefaultBackupAgent = tt.config.DefaultBackupAgent
			cfg.ReviewBackupAgent = tt.config.ReviewBackupAgent
			cfg.SecurityBackupAgent = tt.config.SecurityBackupAgent
			cfg.DesignBackupAgent = tt.config.DesignBackupAgent

			pool := NewWorkerPool(nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil)
			job := &storage.ReviewJob{
				Agent:      tt.jobAgent,
				RepoPath:   t.TempDir(),
				ReviewType: tt.reviewType,
			}

			got := pool.resolveBackupAgent(job)
			assert.Equal(t, tt.want, got, "resolveBackupAgent() = %q, want %q", got, tt.want)
		})
	}
}

func TestFailoverWorkflow_FixJob(t *testing.T) {
	// Fix jobs should use "fix" workflow, not "review"
	cfg := config.DefaultConfig()
	cfg.FixBackupAgent = "test"
	cfg.FixBackupModel = "fix-model"

	pool := NewWorkerPool(nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil)
	job := &storage.ReviewJob{
		Agent:    "codex",
		RepoPath: t.TempDir(),
		JobType:  storage.JobTypeFix,
		// ReviewType is empty for fix jobs
	}

	gotAgent := pool.resolveBackupAgent(job)
	assert.Equal(t, "test", gotAgent, "resolveBackupAgent(fix job) = %q, want %q", gotAgent, "test")

	gotModel := pool.resolveBackupModel(job)
	assert.Equal(t, "fix-model", gotModel, "resolveBackupModel(fix job) = %q, want %q", gotModel, "fix-model")
}

func TestFailoverWorkflow_FixJobDoesNotUseReviewBackup(t *testing.T) {
	// A fix job should NOT pick up review_backup_agent/model
	cfg := config.DefaultConfig()
	cfg.ReviewBackupAgent = "test"
	cfg.ReviewBackupModel = "review-model"

	pool := NewWorkerPool(nil, NewStaticConfig(cfg), 1, NewBroadcaster(), nil, nil)
	job := &storage.ReviewJob{
		Agent:    "codex",
		RepoPath: t.TempDir(),
		JobType:  storage.JobTypeFix,
	}

	gotAgent := pool.resolveBackupAgent(job)
	assert.Empty(t, gotAgent, "resolveBackupAgent(fix job) = %q, want empty (no fix-specific backup)", gotAgent)

	gotModel := pool.resolveBackupModel(job)
	assert.Empty(t, gotModel, "resolveBackupModel(fix job) = %q, want empty", gotModel)
}

func TestFailOrRetryInner_RetryExhaustedPassesBackupModel(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	cfg := config.DefaultConfig()
	cfg.DefaultBackupAgent = "test"
	cfg.DefaultBackupModel = "backup-model"
	tc.reconfigurePool(cfg)

	job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, "codex")
	job.RepoPath = tc.TmpDir

	// Exhaust retries
	job = tc.exhaustRetries(t, job, testWorkerID, "codex")

	// Final failure — retries exhausted, backup available
	tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, "codex", "connection reset")

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert.Equal(t, "test", updated.Agent, "agent=%q, want test (failover)", updated.Agent)
	assert.Equal(t, "backup-model", updated.Model, "model=%q, want backup-model", updated.Model)
}

func assertCompletionEvents(t *testing.T, events <-chan Event, jobID int64, prefix string, closed bool) {
	t.Helper()
	var got []string
	for len(events) > 0 {
		event := <-events
		if event.Type == prefix+".completed" || event.Type == prefix+".closed" {
			assert.Equal(t, jobID, event.JobID)
			assert.False(t, event.SuppressHooks)
			got = append(got, event.Type)
		}
	}
	want := []string{prefix + ".completed"}
	if closed {
		want = append(want, prefix+".closed")
	}
	assert.Equal(t, want, got)
}

func TestAutoClosePreservesReviewContext(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	job := &storage.ReviewJob{ID: 1, Agent: "requested"}
	event := eventForJob("review.completed", job, job.ID)
	event.Agent = "fallback"
	event.WorktreePath = t.TempDir()
	_, events := tc.Broadcaster.Subscribe("")

	tc.Pool.broadcastReviewCompletion(job, event, true)

	require.Len(t, events, 2)
	completed, closed := <-events, <-events
	require.Equal(t, "review.completed", completed.Type)
	require.Equal(t, "review.closed", closed.Type)
	assert.Equal(t, completed.Agent, closed.Agent)
	assert.Equal(t, completed.WorktreePath, closed.WorktreePath)
}

func TestAutoClosePassingReviews(t *testing.T) {
	t.Parallel()
	const passAgentName = "auto-close-pass-agent"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: passAgentName,
		ReviewFn: func(_ context.Context, _, _, _ string, w io.Writer) (string, error) {
			out := string(testutil.ReviewFixtureJSON("No issues found."))
			_, _ = w.Write([]byte(out))
			return out, nil
		},
	})

	tests := []struct {
		name       string
		enabled    bool
		wantClosed bool
	}{
		{"enabled", true, true},
		{"disabled", false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tc := newWorkerTestContext(t, 1)
			cfg := config.DefaultConfig()
			cfg.AutoClosePassingReviews = tt.enabled
			tc.reconfigurePool(cfg)

			sha := testutil.GetHeadSHA(t, tc.TmpDir)
			job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, passAgentName)

			_, events := tc.Broadcaster.Subscribe("")
			tc.Pool.processJob(testWorkerID, job)
			assertCompletionEvents(t, events, job.ID, "review", tt.wantClosed)

			tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
			review, err := tc.DB.GetReviewByJobID(job.ID)
			require.NoError(t, err)
			assert.Equal(t, tt.wantClosed, review.Closed)
		})
	}

	t.Run("linked", func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		linked := filepath.Join(t.TempDir(), "linked")
		tc.GitRepo.RunGit("worktree", "add", "--detach", linked)
		tc.GitRepo.WriteFile(".roborev.toml", "auto_close_passing_reviews = false")
		require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"),
			[]byte("auto_close_passing_reviews = true"), 0o644))
		job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
			RepoID: tc.Repo.ID, WorktreePath: linked, GitRef: "dirty",
			Agent: passAgentName, DiffContent: "+new line\n",
		})
		require.NoError(t, err)
		claimed, err := tc.DB.ClaimJob(testWorkerID)
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		tc.Pool.processJob(testWorkerID, claimed)
		review, err := tc.DB.GetReviewByJobID(job.ID)
		require.NoError(t, err)
		assert.True(t, review.Closed)
	})

	// Non-review job types must never be auto-closed, even with the setting enabled.
	t.Run("skips_non_review_jobs", func(t *testing.T) {
		t.Parallel()
		tc := newWorkerTestContext(t, 1)
		cfg := config.DefaultConfig()
		cfg.AutoClosePassingReviews = true
		tc.reconfigurePool(cfg)

		sha := testutil.GetHeadSHA(t, tc.TmpDir)
		commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
		require.NoError(t, err)
		job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
			RepoID:   tc.Repo.ID,
			CommitID: commit.ID,
			GitRef:   sha,
			Agent:    passAgentName,
			JobType:  "task",
			Prompt:   "test prompt",
		})
		require.NoError(t, err)
		claimed, err := tc.DB.ClaimJob(testWorkerID)
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)

		tc.Pool.processJob(testWorkerID, claimed)

		tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
		review, err := tc.DB.GetReviewByJobID(job.ID)
		require.NoError(t, err)
		assert.False(t, review.Closed, "task job should not be auto-closed")
	})
}

func TestProcessJob_MinSeverityCascade(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	var capturedPrompt string
	agentName := "min-sev-cascade-capture"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
			capturedPrompt = prompt
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})

	// Set global config with ReviewMinSeverity
	cfg := config.DefaultConfig()
	cfg.ReviewMinSeverity = "medium"
	tc.Pool = NewWorkerPool(tc.DB, NewStaticConfig(cfg), 1, tc.Broadcaster, nil, nil)

	job := tc.createJobWithAgent(t, sha, agentName)
	claimed, err := tc.DB.ClaimJob("test-worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	tc.Pool.processJob("test-worker", claimed)

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.NotContains(t, capturedPrompt, "Severity threshold",
		"the threshold is post-processing and never reaches the agent")
	assert.NotContains(t, capturedPrompt, "SEVERITY_THRESHOLD_MET",
		"review prompts must not ask the agent to drop findings")
	stored, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, "medium", stored.MinSeverity, "the cascaded threshold is recorded on the job")
}

func TestProcessJob_MinSeverityJobOverrideWins(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	var capturedPrompt string
	agentName := "min-sev-override-capture"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
			capturedPrompt = prompt
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})

	// Global says "medium" but job says "critical"
	cfg := config.DefaultConfig()
	cfg.ReviewMinSeverity = "medium"
	tc.Pool = NewWorkerPool(tc.DB, NewStaticConfig(cfg), 1, tc.Broadcaster, nil, nil)

	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:      tc.Repo.ID,
		CommitID:    commit.ID,
		GitRef:      sha,
		Agent:       agentName,
		MinSeverity: "critical",
	})
	require.NoError(t, err)

	claimed, err := tc.DB.ClaimJob("test-worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	tc.Pool.processJob("test-worker", claimed)

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.NotContains(t, capturedPrompt, "Severity threshold")
	stored, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, "critical", stored.MinSeverity, "the job override wins over global config")
}

func TestProcessJobExperimentPlanKeepsClearedExecutionSettings(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	var capturedPrompt string
	agentName := "experiment-clear-capture"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(_ context.Context, _, _, reviewPrompt string, _ io.Writer) (string, error) {
			capturedPrompt = reviewPrompt
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})

	cfg := config.DefaultConfig()
	cfg.ReviewMinSeverity = "medium"
	cfg.ReviewBackupAgent = "test"
	cfg.ReviewBackupModel = "runtime-backup-model"
	tc.Pool = NewWorkerPool(tc.DB, NewStaticConfig(cfg), 1, tc.Broadcaster, nil, nil)

	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)
	plan := experimentJobPlan{
		Agent: agentName, JobType: storage.JobTypeReview,
		MinSeverity: "", BackupAgent: "", BackupModel: "",
	}
	assignment, err := storageAssignmentForExperiment(&config.ExperimentAssignment{
		ID: "clear-settings-v1", DefinitionHash: "definition-hash",
		DefinitionJSON: `{"ratio":1}`, Arm: config.ExperimentArmExperimental,
		SubjectHash: "subject-hash",
	}, plan)
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, CommitID: commit.ID, GitRef: sha,
		Agent: agentName, Experiment: assignment,
	})
	require.NoError(t, err)

	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	tc.Pool.processJob(testWorkerID, claimed)

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.NotNil(t, claimed.FrozenExperimentPlan)
	assert.NotContains(t, capturedPrompt, "Severity threshold:")
	assert.Empty(t, tc.Pool.resolveBackupAgent(claimed))
	assert.Empty(t, tc.Pool.resolveBackupModel(claimed))
}

// createAndClaimClassifyJob enqueues a classify job and claims it with testWorkerID.
func (c *workerTestContext) createAndClaimClassifyJob(
	t *testing.T, sha, subject, diff string,
) *storage.ReviewJob {
	t.Helper()
	commit, err := c.DB.GetOrCreateCommit(c.Repo.ID, sha, "Author", subject, time.Now())
	require.NoError(t, err)
	job, err := c.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID:      c.Repo.ID,
		CommitID:    commit.ID,
		GitRef:      sha,
		Agent:       "test",
		JobType:     storage.JobTypeClassify,
		ReviewType:  "design",
		DiffContent: diff,
		Prompt:      subject,
	})
	require.NoError(t, err)
	// Mark the job as auto_design source so it participates in dedup.
	_, err = c.DB.ExecContext(t.Context(), `UPDATE review_jobs SET source = 'auto_design' WHERE id = ?`, job.ID)
	require.NoError(t, err)
	claimed, err := c.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	return claimed
}

func TestWorker_ClassifyJob_Yes_PromotesToDesignReview(t *testing.T) {
	tc := newWorkerTestContext(t, 0)

	job := tc.createAndClaimClassifyJob(t, "feedcafe", "feat: new package", "+lots of new code\n")

	SetTestClassifierVerdict(true, "new package detected")
	t.Cleanup(func() { SetTestClassifierVerdict(false, "") })

	tc.Pool.processJob(testWorkerID, job)

	after, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert := assert.New(t)
	assert.Equal("review", after.JobType)
	assert.Equal(storage.JobStatusQueued, after.Status)
	assert.Equal("design", after.ReviewType)
	assert.Equal("auto_design", after.Source, "source preserved across promotion")
	assert.Empty(after.WorkerID, "worker_id cleared so a new worker can claim")
	assert.Nil(after.StartedAt, "started_at cleared")

	var n int
	require.NoError(t, tc.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM review_jobs rj JOIN commits c ON rj.commit_id = c.id
		 WHERE rj.repo_id = ? AND c.sha = ? AND rj.source = 'auto_design'`,
		tc.Repo.ID, "feedcafe").Scan(&n))
	assert.Equal(1, n, "exactly one auto_design row must exist (no second INSERT)")
}

func TestWorkerPoolWakesIdleWorkersOnNewJob(t *testing.T) {
	const agentName = "idle-worker-wake"
	for _, test := range []struct {
		name    string
		viaHTTP bool
	}{
		{"enqueue", true},
		{"poll fallback without a wake", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db := testutil.OpenTestDB(t)
				// Serialize SQLite operations through database/sql. On macOS, a
				// busy-handler sleep cannot advance while another goroutine
				// waits on the machine-ID mutex inside this synctest bubble.
				db.SetMaxOpenConns(1)
				cfg := config.DefaultConfig()
				cfg.MaxWorkers = 1
				server := newServerWithLogs(db, cfg, "", newTestErrorLog(), newTestActivityLog())
				t.Cleanup(func() { _ = server.Close() })
				repo := testutil.NewTestRepoWithCommit(t)
				storedRepo, err := db.GetOrCreateRepo(repo.Path())
				require.NoError(t, err)
				release := make(chan struct{})
				agent.RegisterForTest(t, &agent.FakeAgent{NameStr: agentName, ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
					select {
					case <-release:
						return "No issues found.", nil
					case <-ctx.Done():
						return "", ctx.Err()
					}
				}})
				subscriber, events := server.broadcaster.Subscribe("")
				defer server.broadcaster.Unsubscribe(subscriber)
				server.workerPool.Start()
				defer server.workerPool.Stop()
				defer close(release)
				synctest.Wait()
				queuedAt := time.Now()
				var job storage.ReviewJob
				if test.viaHTTP {
					job = enqueueViaHTTP(t, server, EnqueueRequest{RepoPath: repo.Path(), GitRef: "prompt", Agent: agentName, CustomPrompt: "Review this codebase"})
				} else {
					queued, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: storedRepo.ID, GitRef: "prompt", Agent: agentName, Prompt: "Review this codebase", JobType: storage.JobTypeTask})
					require.NoError(t, err)
					job = *queued
				}
				deadline := time.After(3 * time.Second)
				var event Event
			waitStarted:
				for {
					select {
					case event = <-events:
						if event.Type == "review.started" && event.JobID == job.ID {
							break waitStarted
						}
					case <-deadline:
						break waitStarted
					}
				}
				require.Equal(t, "review.started", event.Type, "idle worker must start the job")
				require.Equal(t, job.ID, event.JobID)
				if test.viaHTTP {
					assert.Less(t, time.Since(queuedAt), 2*time.Second, "enqueue wakes the idle worker before the fallback poll")
				} else {
					assert.Equal(t, 2*time.Second, time.Since(queuedAt), "the fallback poll starts a job inserted without a wake")
				}
			})
		})
	}
}

func TestServerWakesWorkerPoolWhenWorkBecomesClaimable(t *testing.T) {
	const agentName = "test"
	type fixture struct {
		*workerTestContext
		server      *Server
		postTrigger func(string, any, int)
		enqueue     func(string, string) *storage.ReviewJob
		panel       func() (*storage.ReviewJob, *storage.ReviewJob)
		trigger     func()
	}
	makeParent := func(t *testing.T, f *fixture, parentAgent string) *storage.ReviewJob {
		return testutil.CreateCompletedReview(t, f.DB, f.Repo.ID, testutil.GetHeadSHA(t, f.TmpDir), parentAgent, "The guard is missing.")
	}
	for _, test := range []struct {
		name  string
		setup func(*testing.T, *fixture)
	}{
		{"rerun", func(t *testing.T, f *fixture) {
			parent := makeParent(t, f, agentName)
			f.postTrigger("/api/job/rerun", RerunJobRequest{JobID: parent.ID}, http.StatusOK)
		}},
		{"fix", func(t *testing.T, f *fixture) {
			parent := makeParent(t, f, agentName)
			f.postTrigger("/api/job/fix", fixJobRequest{ParentJobID: parent.ID}, http.StatusCreated)
		}},
		{"goal review", func(t *testing.T, f *fixture) {
			registerGoalReviewPi(t, f.server.configWatcher.Config())
			goalArtifacts(t, f.TmpDir)
			f.postTrigger("/api/enqueue", EnqueueRequest{RepoPath: f.TmpDir, Agent: "pi", JobType: storage.JobTypeGoalReview, ReviewType: "goal"}, http.StatusCreated)
		}},
		{"rebuttal", func(t *testing.T, f *fixture) {
			parent := makeParent(t, f, "test")
			_, err := f.DB.ExecContext(t.Context(), "UPDATE review_jobs SET session_id = 'original-session' WHERE id = ?", parent.ID)
			require.NoError(t, err)
			f.postTrigger("/api/rebuttal", RebuttalRequest{JobID: parent.ID, Finding: "The guard is missing.", Comment: "Check the caller.", Commenter: "operator"}, http.StatusCreated)
		}},
		{"panel sweep release", func(t *testing.T, f *fixture) {
			member, claimed := f.panel()
			// Fail the member first so the sweep only releases synthesis.
			updated, err := f.DB.FailJob(member.ID, claimed.WorkerID, "synthetic member failure")
			require.NoError(t, err)
			require.True(t, updated)
			f.trigger = func() { f.server.sweepStuckPanels(t.Context()) }
		}},
		{"unpause", func(t *testing.T, f *fixture) {
			require.NoError(t, f.DB.SetQueuePaused(true))
			f.enqueue("", "")
			f.postTrigger("/api/queue/unpause", struct{}{}, http.StatusOK)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, db, _ := newTestServer(t)
			repo := testutil.NewTestRepoWithCommit(t)
			storedRepo, err := db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
			server.configWatcher.Config().FixAgent = agentName
			f := &fixture{workerTestContext: &workerTestContext{DB: db, TmpDir: repo.Path(), Repo: storedRepo}, server: server}
			f.postTrigger = func(path string, body any, status int) {
				f.trigger = func() {
					response := httptest.NewRecorder()
					server.httpServer.Handler.ServeHTTP(response, testutil.MakeJSONRequest(t, http.MethodPost, path, body))
					require.Equal(t, status, response.Code, response.Body.String())
				}
			}
			f.enqueue = func(session, source string) *storage.ReviewJob {
				job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: storedRepo.ID, GitRef: "prompt", Agent: agentName, Prompt: "Review this codebase", JobType: storage.JobTypeTask, SessionID: session, Source: source})
				require.NoError(t, err)
				return job
			}
			f.panel = func() (*storage.ReviewJob, *storage.ReviewJob) {
				_, members, _ := enqueuePanelRun(t, f.workerTestContext, "wake-panel", []memberSpec{{name: "member", agent: "test"}})
				claimed, err := db.ClaimJob("orphan-worker")
				require.NoError(t, err)
				require.NotNil(t, claimed)
				require.Equal(t, members[0].ID, claimed.ID)
				return members[0], claimed
			}
			test.setup(t, f)
			wakeCh := server.workerPool.wakeSignal()
			f.trigger()
			assert.True(t, isClosed(wakeCh), "claimable work must wake the worker pool")
		})
	}
}

// Four workers sharing one SQLite file can deadlock a synctest bubble, so the
// fan-out is checked on the wake channel alone.
func TestWorkerPoolWakeReachesEveryIdleWorker(t *testing.T) {
	pool := NewWorkerPool(nil, NewStaticConfig(config.DefaultConfig()), 4, NewBroadcaster(), nil, nil)
	idle := make([]<-chan struct{}, 6)
	for i := range idle {
		idle[i] = pool.wakeSignal()
	}
	pool.wake()
	pool.wake()
	for i, ch := range idle {
		assert.True(t, isClosed(ch), "idle worker %d must wake, even beyond the initial pool size", i)
	}
	assert.False(t, isClosed(pool.wakeSignal()), "a worker that starts waiting after the wake waits for the next one")
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestWorkerPoolNegativeWorkerCount(t *testing.T) {
	pool := NewWorkerPool(nil, NewStaticConfig(config.DefaultConfig()), -1, NewBroadcaster(), nil, nil)
	pool.wake()
}

// Idle workers wait for a wake instead of polling the queue themselves; the
// pool probes it once per tick. Hiding the jobs table turns every queue query
// into a logged claim error, so the error log counts the idle queries.
func TestIdleWorkerPoolProbesQueueOncePerTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db := testutil.OpenTestDB(t)
		db.SetMaxOpenConns(1) // see TestWorkerPoolWakesIdleWorkersOnNewJob
		errorLog := newTestErrorLog()
		pool := NewWorkerPool(db, NewStaticConfig(config.DefaultConfig()), 8, NewBroadcaster(), errorLog, nil)
		pool.Start()
		defer pool.Stop()
		synctest.Wait()
		_, err := db.ExecContext(t.Context(), `ALTER TABLE review_jobs RENAME TO review_jobs_hidden`)
		require.NoError(t, err)
		defer func() {
			_, err := db.ExecContext(context.WithoutCancel(t.Context()), `ALTER TABLE review_jobs_hidden RENAME TO review_jobs`)
			require.NoError(t, err)
		}()

		time.Sleep(9 * time.Second)
		synctest.Wait()

		entries := errorLog.Recent()
		assert.Len(t, entries, 4, "one probe per 2s tick, none from the 8 idle workers")
		for _, entry := range entries {
			assert.Contains(t, entry.Message, "check for claimable jobs")
		}
	})
}

func TestWorkerPoolDoesNotClaimNewJobsWhenQueuePaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		require.NoError(t, tc.DB.SetQueuePaused(true))
		job := tc.createJob(t, "pausedsha")

		tc.Pool.Start()
		t.Cleanup(tc.Pool.Stop)
		// Cover the first claim and two 2s queue polls.
		time.Sleep(5 * time.Second)
		synctest.Wait()

		after, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusQueued, after.Status)
		assert.Empty(t, after.WorkerID)
		assert.Equal(t, 0, tc.Pool.ActiveWorkers())
	})
}

func TestWorker_ClassifyJob_No_MarksSkipped(t *testing.T) {
	tc := newWorkerTestContext(t, 0)

	job := tc.createAndClaimClassifyJob(t, "beefc0de", "fix: local rename", "+x\n")

	SetTestClassifierVerdict(false, "local rename only")
	t.Cleanup(func() { SetTestClassifierVerdict(false, "") })

	tc.Pool.processJob(testWorkerID, job)

	after, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert := assert.New(t)
	assert.Equal("review", after.JobType, "job_type flipped from classify to review")
	assert.Equal(storage.JobStatusSkipped, after.Status)
	assert.Equal("design", after.ReviewType)
	assert.Equal("auto_design", after.Source)
	assert.Equal("local rename only", after.SkipReason)

	var n int
	require.NoError(t, tc.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM review_jobs rj JOIN commits c ON rj.commit_id = c.id
		 WHERE rj.repo_id = ? AND c.sha = ? AND rj.source = 'auto_design'`,
		tc.Repo.ID, "beefc0de").Scan(&n))
	assert.Equal(1, n, "exactly one auto_design row must exist (no second INSERT)")
}

func TestProcessJob_PromptSaveFailureRetriesBeforeAgentRuns(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)
	calls := 0
	agentName := "prompt-save-failure"
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: agentName, ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		calls++
		return "No issues found.", nil
	}})
	_, err := tc.DB.ExecContext(t.Context(), `CREATE TRIGGER reject_prompt BEFORE INSERT ON job_content
		BEGIN SELECT RAISE(ABORT, 'prompt write rejected'); END`)
	require.NoError(t, err)
	job := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), testWorkerID, agentName)

	tc.Pool.processJob(testWorkerID, job)

	assert.Zero(t, calls)
	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert.Equal(t, 1, updated.RetryCount)
}

func TestProcessJob_ReviewStoreFailureFailsWithoutRerun(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	calls := 0
	const agentName = "review-store-failure"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			calls++
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})
	tc := newWorkerTestContext(t, 1)
	_, err := tc.DB.ExecContext(t.Context(), `CREATE TRIGGER reject_review_insert BEFORE INSERT ON reviews
		BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`)
	require.NoError(t, err)
	job := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), testWorkerID, agentName)

	tc.Pool.processJob(testWorkerID, job)

	failed := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.Zero(failed.RetryCount)
	assert.Contains(failed.Error, "store review: ")
	assert.Contains(failed.Error, "database or disk is full")
	assert.Equal(1, calls)
}

func TestProcessJob_FixStoreFailureRetries(t *testing.T) {
	t.Parallel()
	const agentName = "fix-store-failure"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
			require.NoError(t, os.WriteFile(filepath.Join(path, "fixed.txt"), []byte("fixed"), 0o600))
			return "Fixed it", nil
		},
	})
	tc := newWorkerTestContext(t, 1)
	parent := tc.createAndClaimJob(t, testutil.GetHeadSHA(t, tc.TmpDir), "parent-worker")
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, parent.ID, "test", "review prompt", "High: missing check"))
	_, err := tc.DB.ExecContext(t.Context(), `CREATE TRIGGER reject_review_insert BEFORE INSERT ON reviews
		BEGIN SELECT RAISE(ABORT, 'database or disk is full'); END`)
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, GitRef: parent.GitRef, Agent: agentName, Prompt: "Fix the finding",
		Agentic: true, JobType: storage.JobTypeFix, ParentJobID: parent.ID,
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	tc.Pool.processJob(testWorkerID, claimed)

	retried := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert.Equal(t, 1, retried.RetryCount)
}

func TestReviewTimeoutUsesLinkedWorktree(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	linked := filepath.Join(t.TempDir(), "linked")
	tc.GitRepo.RunGit("worktree", "add", "--detach", linked)
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"), []byte("job_timeout_minutes = 2\n"), 0o600))
	calls := 0
	registerTimeoutAgents(t, &calls, "timeout-linked")
	_, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, GitRef: testutil.GetHeadSHA(t, tc.TmpDir), Agent: "timeout-linked", WorktreePath: linked,
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	assertTimeoutFailsOver(t, tc, claimed, "", &calls)
}

func TestReviewTimeoutFailsOverOnce(t *testing.T) {
	for _, backup := range []string{"timeout-backup", ""} {
		t.Run(fmt.Sprintf("backup=%q", backup), func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, ".roborev.toml"), []byte("job_timeout_minutes = 2\n"), 0o600))
			calls := 0
			registerTimeoutAgents(t, &calls, "timeout-primary", "timeout-backup")
			job := tc.createJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), "timeout-primary")
			_, err := tc.DB.ExecContext(t.Context(), `UPDATE review_jobs SET backup_agent = ? WHERE id = ?`, backup, job.ID)
			require.NoError(t, err)
			claimed, err := tc.DB.ClaimJob(testWorkerID)
			require.NoError(t, err)
			assertTimeoutFailsOver(t, tc, claimed, backup, &calls)
		})
	}
}

// registerTimeoutAgents registers agents that block until the job deadline
// and then exit as a killed CLI does, counting their calls.
func registerTimeoutAgents(t *testing.T, calls *int, names ...string) {
	for _, name := range names {
		agent.RegisterForTest(t, &agent.FakeAgent{NameStr: name, ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
			*calls++
			<-ctx.Done()
			return "", errors.New("signal: killed")
		}})
	}
}

// assertTimeoutFailsOver runs a claimed job whose agents all block until a
// two-minute job timeout, and checks each agent runs once before it fails.
func assertTimeoutFailsOver(t *testing.T, tc *workerTestContext, job *storage.ReviewJob, backup string, calls *int) {
	t.Helper()
	require.NotNil(t, job)
	assert := assert.New(t)
	synctest.Test(t, func(t *testing.T) { tc.Pool.processJob(testWorkerID, job) })
	assert.Equal(1, *calls)
	if backup != "" {
		queued := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
		assert.Equal(backup, queued.Agent)
		assert.Zero(queued.RetryCount)
		claimed, err := tc.DB.ClaimJob(testWorkerID)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		synctest.Test(t, func(t *testing.T) { tc.Pool.processJob(testWorkerID, claimed) })
		assert.Equal(2, *calls)
	}
	failed := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.Equal("agent timeout after 2m0s", failed.Error)
	assert.Zero(failed.RetryCount)
}

func TestRebuttalRejectsUnavailableProvider(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.CodexCmd = "go"
	_, err := rebuttalAgent(&storage.ReviewJob{Agent: "codex", Provider: "unknown", RepoPath: t.TempDir(), SessionID: "fixture"}, cfg)
	require.ErrorContains(t, err, "unknown Codex provider")
}

func TestSuppliedRerunRejectsNamedAgentWithoutProvider(t *testing.T) {
	_, err := suppliedReviewRerunOpts(&storage.ReviewJob{Agent: "test"}, config.DefaultConfig(), "test")
	require.ErrorContains(t, err, "cannot change agents")
}

func TestValidateAlreadySelectedProvider(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.CodexCmd = "go"
	selected, err := agent.GetAvailableExactWithConfigFromConfig(nil, "codex", cfg)
	require.NoError(t, err)
	cfg.CodexCmd = filepath.Join(t.TempDir(), "missing")
	require.NoError(t, validateExecutionProvider(selected, cfg, selected.Name(), "openai", ""))
}

func openRouterConfig() *config.Config {
	cfg := config.DefaultConfig()
	cfg.Agent.Codex = testutil.OpenRouterConfig()
	return cfg
}

func TestCodexProviderQuotaIsolation(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	cfg := openRouterConfig()
	cfg.Agent.Codex.Config = map[string]any{"model_provider": "azure"}
	tc.reconfigurePool(cfg)
	job := tc.createAndClaimJobWithAgent(t, "router-quota", testWorkerID, "codex")
	job.Provider, job.RequestedProvider = "openrouter", "openrouter"
	tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, job, "codex", "resource exhausted: reset after 1h")
	require.True(t, tc.Pool.isJobCoolingDown(job, cfg))
	assert.False(t, tc.Pool.isJobCoolingDown(&storage.ReviewJob{Agent: "codex", Provider: "openai"}, cfg))
	assert.False(t, tc.Pool.isJobCoolingDown(&storage.ReviewJob{Agent: "codex"}, cfg))
}

func TestExplicitOpenAIHealth(t *testing.T) {
	for _, provider := range []string{"", "openai", "azure"} {
		t.Run("default="+provider, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			cfg := config.DefaultConfig()
			if provider != "" {
				cfg.Agent.Codex.Config = map[string]any{"model_provider": provider}
			}
			tc.reconfigurePool(cfg)
			t.Cleanup(func() { agent.ClearSignInNeeded("codex") })
			job := tc.createAndClaimJobWithAgent(t, "openai-401", testWorkerID, "codex")
			job.Provider, job.RequestedProvider = "openai", "openai"
			tc.Pool.failOrRetryAgentExecutionContext(t.Context(), testWorkerID, job, tc.Pool.cfgGetter.Config(), "codex", "codex", errors.New("unexpected status 401 Unauthorized: Missing bearer or basic authentication"))
			updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
			shared := provider != "azure"
			assert.Equal(t, shared, agent.IsSignInFailure(updated.Error), updated.Error)
			assert.Equal(t, shared, agent.SignInNeeded("codex"))
			agent.MarkSignInNeeded("codex", "codex")
			clearSignInOnSuccess("codex", "openai", cfg)
			assert.Equal(t, !shared, agent.SignInNeeded("codex"))
			quota := tc.createAndClaimJobWithAgent(t, "openai-quota", testWorkerID, "codex")
			quota.Provider, quota.RequestedProvider = "openai", "openai"
			tc.Pool.failOrRetryAgentContext(t.Context(), testWorkerID, quota, "codex", "resource exhausted: reset after 1h")
			assert.Equal(t, shared, tc.Pool.isJobCoolingDown(&storage.ReviewJob{Agent: "codex"}, cfg))
			for _, next := range []string{"openai", "azure"} {
				cfg.Agent.Codex.Config = map[string]any{"model_provider": next}
				assert.True(t, tc.Pool.isJobCoolingDown(&storage.ReviewJob{Agent: "codex", Provider: "openai"}, cfg))
				assert.Equal(t, next == "openai", tc.Pool.isJobCoolingDown(&storage.ReviewJob{Agent: "codex"}, cfg))
			}
		})
	}
}

func TestCodexProviderInvalidKeyError(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "fixture-secret")
	tc := newWorkerTestContext(t, 1)
	cfg := openRouterConfig()
	tc.reconfigurePool(cfg)
	job := tc.createAndClaimJobWithAgent(t, "router-invalid-key", testWorkerID, "codex")
	job.Provider = "openrouter"
	tc.Pool.failOrRetryAgentExecutionContext(t.Context(), testWorkerID, job, cfg, "codex", "codex", errors.New("unexpected status 401 Unauthorized: Invalid API key: fixture-secret"))
	failed := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.Contains(t, failed.Error, "Invalid API key: [redacted]")
	retries, err := tc.DB.GetJobRetryCount(job.ID)
	require.NoError(t, err)
	assert.Zero(t, retries)
	assert.False(t, agent.SignInNeeded("codex"))
}
