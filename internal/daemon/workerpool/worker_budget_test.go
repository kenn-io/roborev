package workerpool

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/joblog"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/tokens"
)

type budgetStructuredReviewAgent struct{ *jobtest.BudgetRecordingAgent }

func (a *budgetStructuredReviewAgent) ReviewWithSchema(
	context.Context, string, string, string, jsontext.Value, io.Writer,
) (jsontext.Value, error) {
	return jsontext.Value(`{"findings":[]}`), nil
}

func configureUnpricedBudgetRouting(t *testing.T, tc *workerTestContext) (*config.Config, time.Time) {
	t.Helper()
	for _, name := range []string{"codex", "gemini"} {
		original, err := agent.Get(name)
		require.NoError(t, err)
		agent.Register(&jobtest.BudgetRecordingAgent{NameValue: name})
		t.Cleanup(func() { agent.Register(original) })
	}
	cfg := config.DefaultConfig()
	cfg.Budget = config.BudgetConfig{
		Enabled: true, DailyLimitCents: 100, ReserveFloorCents: 100,
		AgentCosts: config.BudgetAgentCosts{"codex": 15, "gemini": 5},
	}
	tc.reconfigurePool(cfg)
	now := time.Now().UTC()
	tc.Pool.BudgetRouter.Now = func() time.Time { return now }
	selected, err := tc.Pool.BudgetRouter.ResolveAgent("codex", nil, cfg, config.ReviewTypeDefault, nil)
	require.NoError(t, err)
	assert.Equal(t, "gemini", selected.Name())
	return cfg, now
}

func TestProcessJobBudgetSelection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		disabled  bool
		setup     func(*config.Config) string
		wantModel string
		mutate    func(*storage.ReviewJob)
		want      string
	}{
		{name: "substitutes agent and clears foreign model", want: "gemini"},
		{name: "native backup ignores foreign global model", want: "gemini", setup: func(c *config.Config) string {
			c.DefaultBackupAgent = "codex"
			c.DefaultBackupModel = "foreign-model"
			return "review_backup_agent = \"gemini\"\n"
		}},
		{name: "native backup uses paired repo model", want: "gemini", wantModel: "paired-model", setup: func(c *config.Config) string {
			c.DefaultBackupAgent = "codex"
			c.DefaultBackupModel = "foreign-model"
			return "review_backup_agent = \"gemini\"\nreview_backup_model = \"paired-model\"\n"
		}},
		{name: "native backup uses paired global model", want: "gemini", wantModel: "paired-model", setup: func(c *config.Config) string {
			c.DefaultBackupAgent = "gemini"
			c.DefaultBackupModel = "paired-model"
			return ""
		}},
		{name: "explicit agent uses backup model when defaults match", want: "gemini", wantModel: "paired-model", setup: func(c *config.Config) string {
			c.DefaultAgent = "gemini"
			c.DefaultBackupAgent = "gemini"
			c.DefaultBackupModel = "paired-model"
			return ""
		}},
		{name: "disabled", disabled: true, want: "codex"},
		{name: "explicit model", mutate: func(j *storage.ReviewJob) { j.RequestedModel = "pinned" }, want: "codex"},
		{name: "explicit provider", mutate: func(j *storage.ReviewJob) { j.RequestedProvider = "pinned" }, want: "codex"},
		{name: "resumed session", mutate: func(j *storage.ReviewJob) { j.SessionID = "session-existing" }, want: "codex"},
		{name: "retry", mutate: func(j *storage.ReviewJob) { j.RetryCount = 1 }, want: "codex"},
		{name: "failover lock", mutate: func(j *storage.ReviewJob) { j.BudgetRoutingLocked = true }, want: "codex"},
		{name: "frozen experiment", mutate: func(j *storage.ReviewJob) { j.FrozenExperimentPlan = &storage.ExperimentAssignmentInput{} }, want: "codex"},
		{name: "panel member", mutate: func(j *storage.ReviewJob) { j.PanelRole = storage.PanelRoleMember }, want: "codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newWorkerTestContext(t, 1)
			primary := &jobtest.BudgetRecordingAgent{NameValue: "codex"}
			cheap := &jobtest.BudgetRecordingAgent{NameValue: "gemini"}
			for _, a := range []*jobtest.BudgetRecordingAgent{primary, cheap} {
				original, err := agent.Get(a.NameValue)
				require.NoError(t, err)
				agent.Register(a)
				t.Cleanup(func() { agent.Register(original) })
			}
			cfg := config.DefaultConfig()
			cfg.Budget = config.BudgetConfig{Enabled: !tc.disabled, DailyLimitCents: 500, ReserveFloorCents: 100, AgentCosts: config.BudgetAgentCosts{"codex": 15, "gemini": 5}}
			if tc.setup != nil {
				repoConfig := tc.setup(cfg)
				if repoConfig != "" {
					require.NoError(t, os.WriteFile(filepath.Join(ctx.TmpDir, ".roborev.toml"), []byte(repoConfig), 0o600))
				}
			}
			ctx.reconfigurePool(cfg)
			prior, err := ctx.DB.EnqueueJob(storage.EnqueueOpts{RepoID: ctx.Repo.ID, GitRef: "HEAD", Agent: "test"})
			require.NoError(t, err)
			_, err = ctx.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status='done',started_at=?,finished_at=?,agent_invoked=1,token_usage='{"has_cost":true,"cost_usd":5}' WHERE id=?`, time.Now().UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339), prior.ID)
			require.NoError(t, err)
			sha := testutil.GetHeadSHA(t, ctx.TmpDir)
			job := ctx.createAndClaimJobWithAgent(t, sha, jobtest.TestWorkerID, "codex")
			job.Model = "primary-model"
			job.Provider = "primary-provider"
			_, err = ctx.DB.ExecContext(t.Context(), `UPDATE review_jobs SET model=?,provider=? WHERE id=?`, job.Model, job.Provider, job.ID)
			require.NoError(t, err)
			if tc.mutate != nil {
				tc.mutate(job)
			}
			ctx.Pool.ProcessJob(jobtest.TestWorkerID, job)
			got := ctx.assertJobStatus(t, job.ID, storage.JobStatusDone)
			assert.Equal(t, tc.want, got.Agent)
			if tc.want == "gemini" {
				assert.Equal(t, tc.wantModel, got.Model)
				assert.Empty(t, got.Provider)
				assert.True(t, got.BudgetRoutingLocked)
				assert.Equal(t, 1, cheap.Calls)
				assert.Zero(t, primary.Calls)
				assert.Equal(t, tc.wantModel, cheap.Model)
				assert.Equal(t, got.Prompt, cheap.Prompt)
			} else {
				assert.Equal(t, "primary-model", got.Model)
				assert.Equal(t, 1, primary.Calls)
				assert.Zero(t, cheap.Calls)
			}
		})
	}
}

func TestBudgetRoutingPreservesTestAgent(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	cfg, _ := configureUnpricedBudgetRouting(t, tc)
	job := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), jobtest.TestWorkerID, "test")

	selected, proceed := tc.Pool.selectBudgetJobAgent(t.Context(), jobtest.TestWorkerID, job, cfg)

	require.True(t, proceed)
	assert.Nil(t, selected)
	assert.Equal(t, "test", job.Agent)
	assert.False(t, job.BudgetRoutingLocked)
}

func TestBudgetRoutingPreservesGoalReviewAgent(t *testing.T) {
	ctx := newWorkerTestContext(t, 1)
	primary := &jobtest.BudgetRecordingAgent{NameValue: "pi"}
	cheaper := &budgetStructuredReviewAgent{BudgetRecordingAgent: &jobtest.BudgetRecordingAgent{NameValue: "grok"}}
	for _, candidate := range []agent.Agent{primary, cheaper} {
		original, err := agent.Get(candidate.Name())
		require.NoError(t, err)
		agent.Register(candidate)
		t.Cleanup(func() { agent.Register(original) })
	}
	require.NoError(t, agent.ValidateStructuredReviewSelection(config.ReviewTypeGoal, cheaper))

	cfg := config.DefaultConfig()
	cfg.Budget = config.BudgetConfig{
		Enabled: true, DailyLimitCents: 500, ReserveFloorCents: 100,
		AgentCosts: config.BudgetAgentCosts{"pi": 15, "grok": 5},
	}
	ctx.reconfigurePool(cfg)
	now := time.Now().UTC()
	ctx.Pool.BudgetRouter.Now = func() time.Time { return now }

	prior, err := ctx.DB.EnqueueJob(storage.EnqueueOpts{RepoID: ctx.Repo.ID, GitRef: "HEAD", Agent: "test"})
	require.NoError(t, err)
	stamp := now.Format(time.RFC3339)
	_, err = ctx.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status='done',started_at=?,finished_at=?,agent_invoked=1,token_usage='{"has_cost":true,"cost_usd":5}' WHERE id=?`, stamp, stamp, prior.ID)
	require.NoError(t, err)

	queued, err := ctx.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: ctx.Repo.ID, GitRef: "goal-review-digest", Agent: "pi",
		ReviewType: config.ReviewTypeGoal, JobType: storage.JobTypeGoalReview,
	})
	require.NoError(t, err)
	job, err := ctx.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, queued.ID, job.ID)

	selected, proceed := ctx.Pool.selectBudgetJobAgent(t.Context(), jobtest.TestWorkerID, job, cfg)

	assert := assert.New(t)
	require.True(t, proceed)
	require.NotNil(t, selected)
	assert.Equal("pi", selected.Name())
	assert.Equal("pi", job.Agent)
	assert.False(job.BudgetRoutingLocked)
	stored, err := ctx.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal("pi", stored.Agent)
	assert.False(stored.BudgetRoutingLocked)
}

func TestBudgetRoutingStoredPromptIgnoresMalformedRepoConfig(t *testing.T) {
	for _, price := range []string{"priced", "unpriced"} {
		t.Run(price, func(t *testing.T) {
			daemontest.SetupTestEnv(t)
			tc := newWorkerTestContext(t, 1)
			cfg, _ := configureUnpricedBudgetRouting(t, tc)
			if price == "unpriced" {
				delete(cfg.Budget.AgentCosts, "codex")
			}
			job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
				RepoID: tc.Repo.ID, GitRef: "run:task", Agent: "codex",
				Prompt: "Do the task", JobType: storage.JobTypeTask,
			})
			require.NoError(t, err)
			claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
			require.NoError(t, err)
			require.NotNil(t, claimed)
			require.Equal(t, job.ID, claimed.ID)
			require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, ".roborev.toml"), []byte("invalid = ["), 0o600))

			tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
			got := tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
			assert.Equal(t, "codex", got.Agent)
			assert.False(t, got.BudgetRoutingLocked)
			assert.Zero(t, got.RetryCount)
		})
	}
}

func TestBudgetRoutingErrorsPreserveAgentAndIsolateLog(t *testing.T) {
	for _, failure := range []string{"repo config", "persist selection"} {
		t.Run(failure, func(t *testing.T) {
			daemontest.SetupTestEnv(t)
			assert := assert.New(t)
			tc := newWorkerTestContext(t, 1)
			configureUnpricedBudgetRouting(t, tc)
			job := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), jobtest.TestWorkerID, "codex")
			require.NoError(t, os.MkdirAll(filepath.Dir(joblog.JobLogPath(job.ID)), 0o700))
			require.NoError(t, os.WriteFile(joblog.JobLogPath(job.ID), []byte("previous attempt output\n"), 0o600))
			if failure == "repo config" {
				require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, ".roborev.toml"), []byte("invalid = ["), 0o600))
			} else {
				_, err := tc.DB.ExecContext(t.Context(), `CREATE TRIGGER reject_budget_selection BEFORE UPDATE OF budget_routing_locked ON review_jobs
					WHEN NEW.budget_routing_locked = 1 BEGIN SELECT RAISE(FAIL, 'budget selection unavailable'); END`)
				require.NoError(t, err)
			}
			tc.Pool.ProcessJob(jobtest.TestWorkerID, job)
			got := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
			assert.Equal("codex", got.Agent)
			assert.False(got.BudgetRoutingLocked)
			data, err := os.ReadFile(joblog.JobLogPath(job.ID))
			require.NoError(t, err)
			assert.NotContains(string(data), "previous attempt output")
		})
	}
}

func TestBudgetReconciliationInvalidatesCachedSpend(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	cfg.CodexCmd = "go"
	cfg.GeminiCmd = "go"
	cfg.Budget = config.BudgetConfig{Enabled: true, DailyLimitCents: 500, AgentCosts: config.BudgetAgentCosts{"codex": 15, "gemini": 5}}
	tc.reconfigurePool(cfg)
	job := seedTokenCostCandidate(t, tc, "budget-session", `{"total_output_tokens":1}`)
	now := time.Now()
	tc.Pool.BudgetRouter.Now = func() time.Time { return now }
	before, err := tc.Pool.BudgetRouter.ResolveAgent("codex", nil, cfg, config.ReviewTypeDefault, nil)
	require.NoError(t, err)
	assert.Equal(t, "codex", before.Name())
	tc.Pool.TokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
		return &tokens.Usage{HasCost: true, CostUSD: 5}, nil
	}
	updated, err := tc.Pool.reconcileTokenCostJob(t.Context(), job.ID)
	require.NoError(t, err)
	require.True(t, updated)
	after, err := tc.Pool.BudgetRouter.ResolveAgent("codex", nil, cfg, config.ReviewTypeDefault, nil)
	require.NoError(t, err)
	assert.Equal(t, "gemini", after.Name())
}

func TestBudgetRoutingSkipsUnsupportedCustomReviewCandidates(t *testing.T) {
	original, err := agent.Get("gemini")
	require.NoError(t, err)
	agent.Register(&jobtest.BudgetRecordingAgent{NameValue: "gemini"})
	t.Cleanup(func() { agent.Register(original) })

	for _, tc := range []struct {
		name  string
		costs config.BudgetAgentCosts
		want  string
	}{
		{name: "keep capable configured agent", costs: config.BudgetAgentCosts{"codex": 15, "gemini": 5}, want: "codex"},
		{name: "leave unpriced agent to ordinary resolution", costs: config.BudgetAgentCosts{"gemini": 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newWorkerTestContext(t, 1)
			cfg := config.DefaultConfig()
			cfg.CodexCmd = "go"
			cfg.Budget = config.BudgetConfig{
				Enabled: true, DailyLimitCents: 500, ReserveFloorCents: 100, AgentCosts: tc.costs,
			}
			ctx.reconfigurePool(cfg)
			prior, err := ctx.DB.EnqueueJob(storage.EnqueueOpts{RepoID: ctx.Repo.ID, GitRef: "HEAD", Agent: "test"})
			require.NoError(t, err)
			now := time.Now().UTC().Format(time.RFC3339)
			_, err = ctx.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status='done',started_at=?,finished_at=?,agent_invoked=1,token_usage='{"has_cost":true,"cost_usd":5}' WHERE id=?`, now, now, prior.ID)
			require.NoError(t, err)

			job := ctx.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, ctx.TmpDir), jobtest.TestWorkerID, "codex")
			job.ReviewType = "custom"
			selected, proceed := ctx.Pool.selectBudgetJobAgent(t.Context(), jobtest.TestWorkerID, job, cfg)
			require.True(t, proceed)
			if tc.want == "" {
				assert.Nil(t, selected)
			} else {
				require.NotNil(t, selected)
				assert.Equal(t, tc.want, selected.Name())
			}
			assert.Equal(t, "codex", job.Agent)
			assert.False(t, job.BudgetRoutingLocked)
		})
	}
}

type budgetStrictReviewAgent struct{ *budgetStructuredReviewAgent }

func (a *budgetStrictReviewAgent) WithStrictReview(config.ReviewToolPolicy, agent.ReviewMCP) agent.Agent {
	return a
}

func TestBudgetRoutingUsesLinkedWorktreeToolPolicy(t *testing.T) {
	ctx := newWorkerTestContext(t, 1)
	for _, a := range []agent.Agent{
		&budgetStrictReviewAgent{&budgetStructuredReviewAgent{&jobtest.BudgetRecordingAgent{NameValue: "codex"}}},
		&budgetStructuredReviewAgent{&jobtest.BudgetRecordingAgent{NameValue: "gemini"}},
	} {
		original, err := agent.Get(a.Name())
		require.NoError(t, err)
		agent.Register(a)
		t.Cleanup(func() { agent.Register(original) })
	}
	// Only the caller's linked worktree makes the custom type strict.
	linked := filepath.Join(t.TempDir(), "linked")
	ctx.GitRepo.RunGit("worktree", "add", "--detach", linked)
	require.NoError(t, os.WriteFile(filepath.Join(ctx.TmpDir, ".roborev.toml"),
		[]byte("[review.types.custom]\ntemplate = \"custom.md\"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"), []byte(jobtest.StrictCustomTypeConfig), 0o600))

	cfg := config.DefaultConfig()
	cfg.Budget = config.BudgetConfig{
		Enabled: true, DailyLimitCents: 500, ReserveFloorCents: 100,
		AgentCosts: config.BudgetAgentCosts{"codex": 15, "gemini": 5},
	}
	ctx.reconfigurePool(cfg)
	prior, err := ctx.DB.EnqueueJob(storage.EnqueueOpts{RepoID: ctx.Repo.ID, GitRef: "HEAD", Agent: "test"})
	require.NoError(t, err)
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = ctx.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status='done',started_at=?,finished_at=?,agent_invoked=1,token_usage='{"has_cost":true,"cost_usd":5}' WHERE id=?`, now, now, prior.ID)
	require.NoError(t, err)

	job := ctx.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, ctx.TmpDir), jobtest.TestWorkerID, "codex")
	job.ReviewType = "custom"
	job.WorktreePath = linked
	selected, proceed := ctx.Pool.selectBudgetJobAgent(t.Context(), jobtest.TestWorkerID, job, cfg)
	require.True(t, proceed)
	require.NotNil(t, selected)
	assert.Equal(t, "codex", selected.Name(), "the cheaper agent cannot run the worktree's strict review")
	assert.Equal(t, "codex", job.Agent)
}

func TestBudgetRoutingPreservesConfiguredAgentAsFailover(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	primary := &jobtest.BudgetRecordingAgent{NameValue: "codex"}
	backup := &jobtest.BudgetRecordingAgent{NameValue: "gemini", Err: errors.New("quota exceeded")}
	for _, a := range []*jobtest.BudgetRecordingAgent{primary, backup} {
		original, err := agent.Get(a.NameValue)
		require.NoError(t, err)
		agent.Register(a)
		t.Cleanup(func() { agent.Register(original) })
	}

	cfg := config.DefaultConfig()
	cfg.DefaultBackupAgent = "gemini"
	cfg.Budget = config.BudgetConfig{
		Enabled: true, DailyLimitCents: 500, ReserveFloorCents: 100,
		AgentCosts: config.BudgetAgentCosts{"codex": 15, "gemini": 5},
	}
	tc.reconfigurePool(cfg)

	prior, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: "HEAD", Agent: "test"})
	require.NoError(t, err)
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = tc.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status='done',started_at=?,finished_at=?,agent_invoked=1,token_usage='{"has_cost":true,"cost_usd":5}' WHERE id=?`, now, now, prior.ID)
	require.NoError(t, err)

	job := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), jobtest.TestWorkerID, "codex")
	tc.Pool.ProcessJob(jobtest.TestWorkerID, job)

	requeued := tc.assertJobStatus(t, job.ID, storage.JobStatusQueued)
	assert.Equal(t, "codex", requeued.Agent)
	assert.Equal(t, "codex", requeued.BackupAgent)
	assert.Empty(t, requeued.BackupModel)
	job, err = tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, job)

	done := tc.assertJobStatus(t, requeued.ID, storage.JobStatusDone)
	assert.Equal(t, "codex", done.Agent)
	assert.Equal(t, "codex", done.BackupAgent)
	assert.Equal(t, 1, backup.Calls)
	assert.Equal(t, 1, primary.Calls)
}

func TestBudgetRoutingInvalidatesSpendAfterUnpricedAgentFailure(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	primary := &jobtest.BudgetRecordingAgent{NameValue: "codex"}
	cheap := &jobtest.BudgetRecordingAgent{NameValue: "gemini", Err: errors.New("quota exceeded")}
	for _, a := range []*jobtest.BudgetRecordingAgent{primary, cheap} {
		original, err := agent.Get(a.NameValue)
		require.NoError(t, err)
		agent.Register(a)
		t.Cleanup(func() { agent.Register(original) })
	}

	cfg := config.DefaultConfig()
	cfg.Budget = config.BudgetConfig{
		Enabled: true, DailyLimitCents: 100, ReserveFloorCents: 100,
		AgentCosts: config.BudgetAgentCosts{"codex": 15, "gemini": 5},
	}
	tc.reconfigurePool(cfg)
	now := time.Now().UTC()
	tc.Pool.BudgetRouter.Now = func() time.Time { return now }

	job := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), jobtest.TestWorkerID, "codex")
	tc.Pool.ProcessJob(jobtest.TestWorkerID, job)

	failed := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.Equal(t, "gemini", failed.Agent)
	assert.Equal(t, 1, cheap.Calls)

	spend, err := jobcost.GetBudgetSpend(tc.DB, now)
	require.NoError(t, err)
	assert.Equal(t, 1, spend.JobsTotal)
	assert.Zero(t, spend.JobsWithCost)

	// Let the candidate back into selection so this assertion isolates spend
	// cache freshness from the quota cooldown applied by the failed attempt.
	tc.Pool.cooldownAgent("gemini", time.Now().Add(-time.Second))
	selected, err := tc.Pool.BudgetRouter.ResolveAgent("codex", nil, cfg, config.ReviewTypeDefault, nil)
	require.NoError(t, err)
	assert.Equal(t, "codex", selected.Name())
}

func TestBudgetRoutingInvalidatesSpendAfterUnpricedAgentCancellation(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	for _, name := range []string{"codex", "gemini"} {
		original, err := agent.Get(name)
		require.NoError(t, err)
		agent.Register(&jobtest.BudgetRecordingAgent{NameValue: name})
		t.Cleanup(func() { agent.Register(original) })
	}
	cfg := config.DefaultConfig()
	cfg.CodexCmd = "go"
	cfg.GeminiCmd = "go"
	cfg.Budget = config.BudgetConfig{
		Enabled: true, DailyLimitCents: 100, ReserveFloorCents: 100,
		AgentCosts: config.BudgetAgentCosts{"codex": 15, "gemini": 5},
	}
	tc.reconfigurePool(cfg)
	now := time.Now().UTC()
	tc.Pool.BudgetRouter.Now = func() time.Time { return now }

	job := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), jobtest.TestWorkerID, "codex")
	require.NoError(t, tc.DB.MarkJobAgentInvoked(job.ID, jobtest.TestWorkerID, "budget-test-agent"))
	before, err := tc.Pool.BudgetRouter.ResolveAgent("codex", nil, cfg, config.ReviewTypeDefault, nil)
	require.NoError(t, err)
	assert.Equal(t, "gemini", before.Name())

	require.NoError(t, tc.DB.CancelJob(job.ID))
	require.True(t, tc.Pool.CancelJob(job.ID))
	tc.Pool.finishRunningJob(t.Context(), jobtest.TestWorkerID, job.ID)

	spend, err := jobcost.GetBudgetSpend(tc.DB, now)
	require.NoError(t, err)
	assert.Equal(t, 1, spend.JobsTotal)
	assert.Zero(t, spend.JobsWithCost)
	selected, err := tc.Pool.BudgetRouter.ResolveAgent("codex", nil, cfg, config.ReviewTypeDefault, nil)
	require.NoError(t, err)
	assert.Equal(t, "codex", selected.Name())
}

func TestBudgetRoutingInvalidatesSpendAfterClassifierSkip(t *testing.T) {
	for _, tc := range []struct {
		name       string
		transition func(*workerTestContext, *storage.ReviewJob)
	}{
		{
			name: "clean verdict",
			transition: func(tc *workerTestContext, job *storage.ReviewJob) {
				tc.Pool.applyClassifyVerdictContext(t.Context(), jobtest.TestWorkerID, job, false, "no design review needed")
			},
		},
		{
			name: "classifier failure",
			transition: func(tc *workerTestContext, job *storage.ReviewJob) {
				tc.Pool.completeClassifyAsSkipContext(t.Context(), jobtest.TestWorkerID, job, "classifier failed", "provider error")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := newWorkerTestContext(t, 1)
			cfg, now := configureUnpricedBudgetRouting(t, ctx)
			job := ctx.createAndClaimClassifyJob(t, "budget-classifier", "classifier", "+change\n")
			require.NoError(t, ctx.DB.MarkJobAgentInvoked(job.ID, jobtest.TestWorkerID, "budget classifier"))

			tc.transition(ctx, job)

			ctx.assertJobStatus(t, job.ID, storage.JobStatusSkipped)
			spend, err := jobcost.GetBudgetSpend(ctx.DB, now)
			require.NoError(t, err)
			assert.Equal(t, 1, spend.JobsTotal)
			assert.Zero(t, spend.JobsWithCost)
			selected, err := ctx.Pool.BudgetRouter.ResolveAgent("codex", nil, cfg, config.ReviewTypeDefault, nil)
			require.NoError(t, err)
			assert.Equal(t, "codex", selected.Name())
		})
	}
}

func TestBudgetRoutingInvalidatesSpendAfterSynthesisCompletionWithoutUsage(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	cfg, now := configureUnpricedBudgetRouting(t, tc)

	queued, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, GitRef: "budget-synthesis", Agent: "codex",
		JobType: storage.JobTypeSynthesis,
	})
	require.NoError(t, err)
	job, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.Equal(t, queued.ID, job.ID)
	require.NoError(t, tc.DB.MarkJobAgentInvoked(job.ID, jobtest.TestWorkerID, "budget synthesis"))

	tc.Pool.completeSynthesisContext(jobtest.TestWorkerID, job, synthesisResult{
		review: reviewpkg.ReviewResult{
			Agent: "codex", Verdict: storage.VerdictPass,
			StructuredOutput: testutil.ReviewFixtureJSON("No issues found."),
		},
	})

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	spend, err := jobcost.GetBudgetSpend(tc.DB, now)
	require.NoError(t, err)
	assert.Equal(t, 1, spend.JobsTotal)
	assert.Zero(t, spend.JobsWithCost)
	selected, err := tc.Pool.BudgetRouter.ResolveAgent("codex", nil, cfg, config.ReviewTypeDefault, nil)
	require.NoError(t, err)
	assert.Equal(t, "codex", selected.Name())
}

func TestBudgetRoutingSelectsEligibleGoalReviewer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("controlled capability probe uses a POSIX shell")
	}
	for _, tc := range []struct {
		name, help, key, backupAgent, backupModel, jobBackupAgent, jobBackupModel, want, wantModel string
		source                                                                                     string
		linkedWorktree                                                                             bool
	}{
		{name: "native key", help: "--tools --bare", key: "synthetic-key", want: "claude-code"},
		{name: "missing native key", help: "--tools --bare", want: "pi"},
		{name: "missing bare capability", help: "--tools", key: "synthetic-key", want: "pi"},
		{name: "missing tools capability", help: "--bare", key: "synthetic-key", want: "pi"},
		{name: "paired proxy model", help: "--tools --bare", backupAgent: "claude-code", backupModel: "review@https://proxy.example.com", want: "claude-code", wantModel: "review@https://proxy.example.com"},
		{name: "job proxy model wins", help: "--tools --bare", backupAgent: "claude-code", backupModel: "native", jobBackupAgent: "claude-code", jobBackupModel: "review@https://proxy.example.com", want: "claude-code", wantModel: "review@https://proxy.example.com"},
		{name: "job native model wins", help: "--tools --bare", backupAgent: "claude-code", backupModel: "review@https://proxy.example.com", jobBackupAgent: "claude-code", jobBackupModel: "native", want: "pi"},
		{name: "malformed paired model", help: "--tools --bare", key: "synthetic-key", backupAgent: "claude-code", backupModel: "native@", want: "pi"},
		{name: "unpaired proxy model", help: "--tools --bare", backupAgent: "grok", backupModel: "review@https://proxy.example.com", want: "pi"},
		{name: "manual uses linked worktree proxy", help: "--tools --bare", linkedWorktree: true, source: "manual", want: "claude-code", wantModel: "review@https://proxy.example.com"},
		{name: "watcher uses main repo native model", help: "--tools --bare", linkedWorktree: true, source: "goal_watch", want: "pi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newWorkerTestContext(t, 1)
			cfg := config.DefaultConfig()
			var worktreePath string
			if tc.linkedWorktree {
				worktreePath = filepath.Join(t.TempDir(), "linked")
				c.GitRepo.RunGit("worktree", "add", "--detach", worktreePath)
				require.NoError(t, os.WriteFile(filepath.Join(c.TmpDir, ".roborev.toml"), []byte("review_backup_agent = \"claude-code\"\nreview_backup_model = \"native\"\n"), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(worktreePath, ".roborev.toml"), []byte("review_backup_agent = \"claude-code\"\nreview_backup_model = \"review@https://proxy.example.com\"\n"), 0o600))
			}
			probeLog := filepath.Join(t.TempDir(), "probe.log")
			command := filepath.Join(t.TempDir(), "claude")
			script := fmt.Sprintf(`#!/bin/sh
case "$1" in
  *etxtbsy*) exit 0 ;;
  --help) printf '%%s\n' %q; printf 'probe\n' >> %q; exit 0 ;;
  *) exit 9 ;;
esac
`, tc.help, probeLog)
			require.NoError(t, os.WriteFile(command, []byte(script), 0o700))
			cfg.PiCmd, cfg.ClaudeCodeCmd, cfg.GrokCmd = command, command, command
			for _, a := range []agent.Agent{agent.NewPiAgent(command), agent.NewClaudeAgent(command), &budgetStructuredReviewAgent{BudgetRecordingAgent: &jobtest.BudgetRecordingAgent{NameValue: "grok"}}} {
				original, err := agent.Get(a.Name())
				require.NoError(t, err)
				agent.Register(a)
				t.Cleanup(func() { agent.Register(original) })
			}
			previousKey := agent.AnthropicAPIKey()
			agent.SetAnthropicAPIKey(tc.key)
			t.Cleanup(func() { agent.SetAnthropicAPIKey(previousKey) })
			t.Setenv("ROBOREV_CLAUDE_PROXY_TOKEN", "")
			cfg.DefaultBackupAgent, cfg.DefaultBackupModel = tc.backupAgent, tc.backupModel
			cfg.Budget = config.BudgetConfig{
				Enabled: true, DailyLimitCents: 0,
				AgentCosts: config.BudgetAgentCosts{"pi": 15, "claude-code": 5, "grok": 1},
			}
			c.reconfigurePool(cfg)
			queued, err := c.DB.EnqueueJob(storage.EnqueueOpts{
				RepoID: c.Repo.ID, Agent: "pi", GitRef: "snapshot-digest", JobType: storage.JobTypeGoalReview, ReviewType: config.ReviewTypeGoal,
				BackupAgent: tc.jobBackupAgent, BackupModel: tc.jobBackupModel,
				Source: tc.source, WorktreePath: worktreePath,
			})
			require.NoError(t, err)
			job, err := c.DB.ClaimJob(jobtest.TestWorkerID)
			require.NoError(t, err)
			require.NotNil(t, job)
			require.Equal(t, queued.ID, job.ID)
			selected, proceed := c.Pool.selectBudgetJobAgent(t.Context(), jobtest.TestWorkerID, job, cfg)
			require.True(t, proceed)
			require.NotNil(t, selected)
			assert := assert.New(t)
			assert.Equal(tc.want, selected.Name())
			stored, err := c.DB.GetJobByID(job.ID)
			require.NoError(t, err)
			assert.Equal(tc.want, stored.Agent)
			assert.Equal(tc.wantModel, stored.Model)
			assert.Equal(tc.want == "claude-code", stored.BudgetRoutingLocked)
			assert.FileExists(probeLog, "candidate capabilities must be checked before budget substitution")
		})
	}
}

func TestBudgetRoutingDoesNotPairRepoGenericBackupModelWithDifferentReviewBackupAgent(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	primary := &jobtest.BudgetRecordingAgent{NameValue: "claude-code"}
	backup := &jobtest.BudgetRecordingAgent{NameValue: "droid"}
	for _, a := range []agent.Agent{primary, backup} {
		original, err := agent.Get(a.Name())
		require.NoError(t, err)
		agent.Register(a)
		t.Cleanup(func() { agent.Register(original) })
	}
	require.NoError(t, os.WriteFile(filepath.Join(c.TmpDir, ".roborev.toml"), []byte(
		"backup_agent = \"codex\"\nbackup_model = \"gpt-5.4-mini\"\nreview_backup_agent = \"droid\"\n",
	), 0o600))

	cfg := config.DefaultConfig()
	cfg.Budget = config.BudgetConfig{
		Enabled: true, DailyLimitCents: 0,
		AgentCosts: config.BudgetAgentCosts{"claude-code": 15, "droid": 1},
	}
	c.reconfigurePool(cfg)

	queued, err := c.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: c.Repo.ID, Agent: "claude-code", GitRef: testutil.GetHeadSHA(t, c.TmpDir),
	})
	require.NoError(t, err)
	job, err := c.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, queued.ID, job.ID)

	selected, proceed := c.Pool.selectBudgetJobAgent(t.Context(), jobtest.TestWorkerID, job, cfg)
	require.True(t, proceed)
	require.NotNil(t, selected)
	assert.Equal(t, "droid", selected.Name())
	assert.Empty(t, job.Model, "droid must not inherit codex's repo backup_model")
}
