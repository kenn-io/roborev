package workerpool

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/joblog"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/tokens"
)

// GoalReviewRunner is set only by package tests. Production leaves it nil and
// uses goalreview.RunPrepared's concrete safe-agent allowlist.
type GoalReviewRunner func(context.Context, agent.Agent, string, goalreview.Snapshot, prompt.SnapshotResult, io.Writer) ([]goalreview.Finding, error)

func JobEventType(job *storage.ReviewJob, event string) string {
	if job != nil && job.IsGoalReviewJob() {
		return "goal_review." + event
	}
	return "review." + event
}

func (wp *WorkerPool) processGoalReview(ctx context.Context, workerID string, job *storage.ReviewJob, cfg *config.Config) {
	root := job.RepoPath
	if worktreePath := daemonapi.ValidatedWorktreePath(job.WorktreePath, job.RepoPath); worktreePath != "" {
		root = worktreePath
	}
	fail := func(err error) { wp.failOrRetryContext(ctx, workerID, job, job.Agent, err.Error()) }
	snapshot, err := goalreview.ParseSnapshot(job.Prompt)
	if err != nil {
		fail(err)
		return
	}
	if snapshot.ID() != job.GitRef {
		fail(fmt.Errorf("frozen Superpowers snapshot digest mismatch"))
		return
	}
	prepared, err := prompt.NewBuilderWithConfig(wp.db, cfg).ForRepo(root, job.RepoID).Prepare(
		goalreview.BuildPrompt(snapshot),
		prompt.SnapshotTarget{RepoPath: root, ConfigRepoPath: daemonapi.GoalReviewConfigRepoPath(job)},
	)
	if err != nil {
		fail(fmt.Errorf("prepare goal review prompt: %w", err))
		return
	}
	if prepared.Cleanup != nil {
		defer prepared.Cleanup()
	}
	a, err := ResolveReviewJobAgent(job, cfg)
	if err != nil {
		fail(err)
		return
	}
	a = a.WithReasoning(agent.ParseReasoningLevel(job.Reasoning)).WithModel(job.Model)
	if job.Provider != "" {
		if pi, ok := a.(*agent.PiAgent); ok {
			a = pi.WithProvider(job.Provider)
		}
	}
	if err := goalreview.ValidateAgent(a); err != nil {
		fail(err)
		return
	}
	event := daemonapi.Event{Type: "goal_review.started", TS: time.Now(), JobID: job.ID, JobUUID: job.UUID, Repo: job.RepoPath, RepoName: job.RepoName, SHA: job.GitRef, Branch: job.Branch, Agent: a.Name(), WorktreePath: job.WorktreePath}
	wp.Broadcaster.Broadcast(event)
	wp.markAgentInvoked(workerID, job, a)
	runner := wp.GoalReviewRunner
	if runner == nil {
		runner = goalreview.RunPrepared
	}
	outputWriter := wp.outputBuffers.Writer(job.ID, joblog.GetNormalizer(a.Name()))
	defer outputWriter.Flush()
	jobLog := joblog.NewAgentJobLogWriter(job.ID, a.Name())
	defer func() {
		if err := jobLog.Close(); err != nil {
			log.Printf("[%s] close goal review log: %v", workerID, err)
		}
		wp.captureSessionlessUsage(workerID, job, a.Name())
	}()
	logOutput := joblog.NewPiInvocationLogWriter(a.Name(), jobLog)
	findings, err := runner(ctx, a, root, snapshot, prepared, io.MultiWriter(logOutput, outputWriter))
	if ctx.Err() != nil {
		// ctx has ended; this lookup decides how to report that.
		if current, getErr := wp.db.GetJobByIDContext(context.WithoutCancel(ctx), job.ID); getErr == nil && current.Status == storage.JobStatusCanceled {
			wp.runAttemptTransition(workerID, job, func() {
				event.Type = "goal_review.canceled"
				event.TS = time.Now()
				if !wp.cancellationEventOwnedByCaller(job.ID) {
					wp.Broadcaster.Broadcast(event)
				}
			})
			return
		}
	}
	if err != nil {
		if execution, ok := errors.AsType[*goalreview.ExecutionError](err); ok {
			wp.failOrRetryAgentExecutionContext(ctx, workerID, job, a.Name(), agent.Executable(a), execution.Err)
		} else {
			fail(err)
		}
		return
	}
	output := goalreview.Render(findings)
	document := goalreview.Document(findings)
	raw, err := json.Marshal(document)
	if err != nil {
		fail(err)
		return
	}
	completed := false
	wp.runAttemptTransition(workerID, job, func() {
		// Completion must finish after the review deadline; the running-status
		// guard still honors cancellation.
		closedSourceJobID, err := wp.db.CompleteJobResultWithSuperseded(
			context.WithoutCancel(ctx),
			job.ID, a.Name(), storage.ReviewCompletion{Output: output, Verdict: storage.VerdictFromPassed(len(findings) == 0), StructuredOutput: jsontext.Value(raw)},
		)
		if err != nil {
			log.Printf("[%s] store goal review: %v", workerID, err)
			// Same rule as other non-fix jobs: no rerun after the agent finished.
			wp.failNonRetryableJobLocked(workerID, job, a.Name(), fmt.Sprintf("store goal review: %v", err))
			return
		}
		current, err := wp.db.GetJobByID(job.ID)
		if err != nil || current.Status != storage.JobStatusDone {
			return
		}
		completed = true
		wp.broadcastSupersededRerunClosed(ctx, workerID, closedSourceJobID)
		agent.ClearSignInNeeded(a.Name())
		verdict := storage.ParseVerdict(output)
		closed := wp.autoClosePassingReview(workerID, job, verdict)
		event.Type = "goal_review.completed"
		event.TS = time.Now()
		event.Verdict = string(verdict)
		event.Findings = output
		wp.BroadcastReviewCompletion(job, event, closed)
	})
	if completed && wp.CaptureSetupFinished != nil {
		wp.CaptureSetupFinished()
	}
}

// Goal reviewers and strict Claude reviewers disable session persistence, so
// their own output is the source of usage. Store only the terminal attempt
// that produced this log.
func (wp *WorkerPool) captureSessionlessUsage(workerID string, job *storage.ReviewJob, agentName string) {
	file, err := os.Open(joblog.JobLogPath(job.ID))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		log.Printf("[%s] open usage log: %v", workerID, err)
		return
	}
	defer file.Close()
	usage, err := tokens.ParseSchemaUsage(agentName, file)
	if err != nil {
		log.Printf("[%s] read usage log: %v", workerID, err)
		return
	}
	if usage == nil {
		return
	}
	updated, err := wp.db.BackfillJobTokenUsageIfCurrent(storage.TokenUsageWrite{
		JobID: job.ID, SessionID: usage.ThreadID,
		ExpectedTokenUsage: job.TokenUsage, ExpectedStartedAt: job.StartedAtRaw,
		TokenUsageJSON: tokens.ToJSON(usage),
	})
	if err != nil {
		log.Printf("[%s] save usage: %v", workerID, err)
	}
	if updated {
		wp.InvalidateBudgetSpend()
	}
}
