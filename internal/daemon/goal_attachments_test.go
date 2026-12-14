package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestGoalAttachmentsPreviewAndConfirmation(t *testing.T) {
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR"} {
		t.Setenv(name, "")
	}
	server, fake := kataAPIServer(t)
	registerGoalReviewPi(t, server.configWatcher.Config())
	repo := testutil.NewGitRepo(t)
	bindToReviews(t, repo, fake)
	issue := fake.AddIssue(7, "ab12", "Feature", "")
	specID := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	planID := "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	content := map[string]string{specID: "the agreed spec", planID: "Spec: spec.md\nplan"}
	for id, name := range map[string]string{specID: "spec.md", planID: "plan.md"} {
		sum := sha256.Sum256([]byte(content[id]))
		issue.Out.Metadata["attachment."+id] = map[string]any{"name": name, "docbank_version": "6f1c2e8a-2222-4222-8222-222222222222", "size": len(content[id]), "sha256": hex.EncodeToString(sum[:])}
	}
	status := http.StatusOK
	fake.Override = func(w http.ResponseWriter, r *http.Request) bool {
		for id, text := range content {
			if strings.HasSuffix(r.URL.Path, "/attachments/"+id+"/content") {
				if status != http.StatusOK {
					w.WriteHeader(status)
					return true
				}
				_, _ = w.Write([]byte(text))
				return true
			}
		}
		return false
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	server.configWatcher.Config().ClaudeCodeCmd = executable
	req := GoalAttachmentsRequest{RepoPath: repo.Path(), Issue: "ab12", Spec: specID, Plan: planID, Agent: "claude-code", Provider: "synthetic-provider"}
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/goal-review/attachments", req))
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "provider requires the resolved reviewer to be pi")
	// The requested Pi reviewer can resolve to Claude when Pi is unavailable.
	cfg := server.configWatcher.Config()
	cfg.PiCmd = "/nonexistent/synthetic-pi"
	cfg.ReviewBackupAgent = "claude-code"
	req.Agent = "pi"
	w = httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/goal-review/attachments", req))
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "provider requires the resolved reviewer to be pi")
	cfg.PiCmd = executable
	cfg.ReviewBackupAgent = "claude-code"
	cfg.ReviewBackupModel = "synthetic-backup-model"
	post := func() GoalAttachmentsResponse {
		t.Helper()
		w := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/goal-review/attachments", req))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var response GoalAttachmentsResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		return response
	}
	preview := post()
	require.Nil(t, preview.Job)
	// Disclose both the running worker and a setting pending restart.
	for _, enabledAtStart := range []bool{false, true} {
		server.syncEnabledAtStart = enabledAtStart
		cfg.Sync.Enabled = enabledAtStart
		beforeReload := post()
		assert.Equal(t, enabledAtStart, beforeReload.Preview.Sync)
		cfg.Sync.Enabled = !enabledAtStart
		afterReload := post()
		assert.True(t, afterReload.Preview.Sync)
		if enabledAtStart {
			assert.Equal(t, beforeReload.Digest, afterReload.Digest)
		} else {
			assert.NotEqual(t, beforeReload.Digest, afterReload.Digest)
		}
		server.syncEnabledAtStart = cfg.Sync.Enabled
		afterRestart := post()
		assert.Equal(t, !enabledAtStart, afterRestart.Preview.Sync)
		if enabledAtStart {
			assert.NotEqual(t, afterReload.Digest, afterRestart.Digest)
		} else {
			assert.Equal(t, afterReload.Digest, afterRestart.Digest)
		}
	}
	server.syncEnabledAtStart = false
	cfg.Sync.Enabled = false
	preview = post()
	assert.Equal(t, "synthetic-provider", preview.Preview.Provider)
	assert.Equal(t, "claude-code", preview.Preview.BackupAgent)
	assert.Equal(t, "synthetic-backup-model", preview.Preview.BackupModel)
	require.Len(t, preview.Preview.Artifacts, 2)
	assert.Equal(t, "spec", preview.Preview.Artifacts[0].Kind)
	assert.Equal(t, "plan", preview.Preview.Artifacts[1].Kind)
	assert.Equal(t, issue.Out.UID, preview.Preview.Artifacts[0].Attachment.IssueUID)
	req.ConfirmDigest = "stale"
	assert.Nil(t, post().Job)
	req.ConfirmDigest = preview.Digest
	submitted := post()
	require.NotNil(t, submitted.Job)
	assert.Equal(t, preview.Preview.BackupAgent, submitted.Job.BackupAgent)
	assert.Equal(t, preview.Preview.BackupModel, submitted.Job.BackupModel)
	snapshot, err := goalreview.ParseSnapshot(submitted.Job.Prompt)
	require.NoError(t, err)
	assert.Equal(t, preview.Preview.SnapshotID, snapshot.ID())
	assert.Contains(t, submitted.Job.Prompt, "the agreed spec")
	assert.Equal(t, storage.JobSourceGoalEvidence, submitted.Job.Source)

	// The worker reads the stored snapshot after the live attachment disappears.
	delete(content, specID)
	var seen goalreview.Snapshot
	server.workerPool.goalReviewRunner = func(_ context.Context, a agent.Agent, _ string, snapshot goalreview.Snapshot, _ prompt.SnapshotResult, _ io.Writer) ([]goalreview.Finding, error) {
		pi, ok := a.(*agent.PiAgent)
		require.True(t, ok)
		assert.Equal(t, "synthetic-provider", pi.Provider)
		seen = snapshot
		return []goalreview.Finding{{Severity: "medium", Message: "graph mismatch", Fix: "fix", Location: goalreview.Location{KataID: "ab12"}}, {Severity: "low", Message: "unanchored", Fix: "fix"}}, nil
	}
	claimed, err := server.db.ClaimJob("attachment-test-worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	server.workerPool.processGoalReview(t.Context(), "attachment-test-worker", claimed, server.configWatcher.Config())
	assert.Equal(t, snapshot.ID(), seen.ID())
	assert.Contains(t, goalreview.BuildPrompt(seen), "the agreed spec")
	review, err := server.db.GetReviewByJobID(claimed.ID)
	require.NoError(t, err)
	assert.Contains(t, review.Output, "spec.md@6f1c2e8a-2222-4222-8222-222222222222")
	raw, err := json.Marshal(review.StructuredOutput)
	require.NoError(t, err)
	doc, err := structuredreview.Decode(raw)
	require.NoError(t, err)
	assert.Contains(t, doc.Summary, "spec.md@6f1c2e8a-2222-4222-8222-222222222222")
	require.Len(t, doc.Findings, 2)
	assert.Equal(t, "Kata ab12", doc.Findings[0].Location)
	assert.Empty(t, doc.Findings[1].Location)
	// Select a new version, then pin the same bytes under another version.
	content[specID] = "the revised spec"
	metadata := issue.Out.Metadata["attachment."+specID].(map[string]any)
	sum := sha256.Sum256([]byte(content[specID]))
	metadata["size"] = len(content[specID])
	metadata["sha256"] = hex.EncodeToString(sum[:])
	metadata["docbank_version"] = "6f1c2e8a-3333-4333-8333-333333333333"
	req.ConfirmDigest = preview.Digest
	assert.Nil(t, post().Job)
	req.ConfirmDigest = ""
	next := post()
	req.ConfirmDigest = next.Digest
	revised := post()
	require.NotNil(t, revised.Job)
	assert.Contains(t, revised.Job.Prompt, "the revised spec")
	metadata["docbank_version"] = "6f1c2e8a-4444-4444-8444-444444444444"
	req.ConfirmDigest = ""
	sameBytes := post()
	assert.NotEqual(t, next.Preview.SnapshotID, sameBytes.Preview.SnapshotID)
	assert.NotEqual(t, next.Preview.Artifacts[0].Attachment.Version, sameBytes.Preview.Artifacts[0].Attachment.Version)
	// Kata errors and missing checksum reject capture without queueing.
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusGone, http.StatusServiceUnavailable} {
		status = code
		w := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/goal-review/attachments", req))
		assert.Equal(t, http.StatusBadRequest, w.Code)
	}
	status = http.StatusOK
	delete(metadata, "sha256")
	w = httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/goal-review/attachments", req))
	assert.Equal(t, http.StatusBadRequest, w.Code)
	jobs, err := server.db.ListJobs("", "", 0, 0)
	require.NoError(t, err)
	assert.Len(t, jobs, 2)
}

func TestAttachmentGoalRoutingIsFrozen(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	cfg := config.DefaultConfig()
	registerGoalReviewPi(t, cfg)
	executable, err := os.Executable()
	require.NoError(t, err)
	cfg.ClaudeCodeCmd = executable
	cfg.Budget.Enabled = false
	cfg.Budget.DailyLimitCents = 100
	cfg.Budget.AgentCosts = config.BudgetAgentCosts{"pi": 100}
	c.reconfigurePool(cfg)
	require.NotNil(t, c.Pool.budgetRouter)
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md@v", Content: "spec", Attachment: kata.Attachment{ID: "attachment"}}}}
	queued, err := c.DB.EnqueueJob(storage.EnqueueOpts{RepoID: c.Repo.ID, GitRef: snapshot.ID(), JobType: storage.JobTypeGoalReview, Source: storage.JobSourceGoalEvidence, Agent: "pi", Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true})
	require.NoError(t, err)
	job, err := c.DB.ClaimJob("worker")
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.Equal(t, queued.ID, job.ID)
	cfg.Budget.Enabled = true
	selected, proceed := c.Pool.selectBudgetJobAgent(t.Context(), "worker", job, cfg)
	assert.Nil(t, selected)
	assert.True(t, proceed)
	cfg.ReviewBackupAgent = "claude-code"
	cfg.ReviewBackupModel = "synthetic-backup"
	assert.Empty(t, c.Pool.resolveBackupAgent(job))
	assert.Empty(t, c.Pool.resolveBackupModel(job))
	job.Prompt = goalreview.BuildPrompt(goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md", Content: "spec"}}})
	assert.False(t, isAttachmentGoalJob(job))
}

func TestGoalAttachmentsRequiresRepoPath(t *testing.T) {
	server, _ := kataAPIServer(t)
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, "/api/goal-review/attachments", GoalAttachmentsRequest{}))
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "repo_path is required")
}

func TestAttachmentGoalRerunUsesFrozenSettings(t *testing.T) {
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR"} {
		t.Setenv(name, "")
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	cfg.PiCmd = executable
	cfg.ClaudeCodeCmd = executable
	cfg.ReviewBackupAgent = "claude-code"
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md@v", Content: "spec", Attachment: kata.Attachment{ID: "attachment"}}}}
	job := &storage.ReviewJob{JobType: storage.JobTypeGoalReview, Source: storage.JobSourceGoalEvidence, Agent: "pi", Model: "stored-model", Provider: "stored-provider", Prompt: goalreview.BuildPrompt(snapshot), RepoPath: t.TempDir()}
	opts, err := resolveRerunOpts(job, cfg, nil, "")
	require.NoError(t, err)
	assert.Equal(t, "stored-model", opts.Model)
	assert.Equal(t, "stored-provider", opts.Provider)
	opts, err = resolveRerunOpts(job, cfg, nil, "pi")
	require.NoError(t, err)
	assert.Equal(t, "stored-model", opts.Model)
	assert.Equal(t, "stored-provider", opts.Provider)
	cfg.PiCmd = "/nonexistent/synthetic-pi"
	_, err = resolveRerunOpts(job, cfg, nil, "")
	require.ErrorContains(t, err, "no agent available")
	job.BackupAgent = "claude-code"
	_, err = resolveRerunOpts(job, cfg, nil, "")
	require.NoError(t, err)
}

func TestAttachmentGoalRerunUsesAvailableConfirmedBackup(t *testing.T) {
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR"} {
		t.Setenv(name, "")
	}
	for _, tc := range []struct {
		name       string
		disappears bool
	}{{"unavailable at rerun", false}, {"disappears after rerun", true}} {
		t.Run(tc.name, func(t *testing.T) {
			server, db, _ := newTestServer(t)
			repo := testutil.NewGitRepo(t)
			registered, err := db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
			executable, err := os.Executable()
			require.NoError(t, err)
			cfg := server.configWatcher.Config()
			cfg.PiCmd = executable
			cfg.ClaudeCodeCmd = executable
			if !tc.disappears {
				cfg.PiCmd = "/nonexistent/synthetic-pi"
			}
			snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md@v", Content: "frozen spec", Attachment: kata.Attachment{ID: "attachment"}}}}
			frozen := goalreview.BuildPrompt(snapshot)
			job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: snapshot.ID(), JobType: storage.JobTypeGoalReview, ReviewType: "goal", Source: storage.JobSourceGoalEvidence, Agent: "pi", Model: "primary-model", Provider: "primary-provider", BackupAgent: "claude-code", BackupModel: "backup-model", Prompt: frozen, PromptPrebuilt: true})
			require.NoError(t, err)
			claimed, err := db.ClaimJob("original-worker")
			require.NoError(t, err)
			require.NotNil(t, claimed)
			changed, err := db.FailJob(job.ID, "original-worker", "synthetic failure")
			require.NoError(t, err)
			require.True(t, changed)
			_, err = server.humaRerunJob(t.Context(), &RerunJobInput{Body: RerunJobRequest{JobID: job.ID}})
			require.NoError(t, err)
			if tc.disappears {
				cfg.PiCmd = "/nonexistent/synthetic-pi"
			}
			rerun, err := db.ClaimJob("rerun-worker")
			require.NoError(t, err)
			require.NotNil(t, rerun)
			if tc.disappears {
				assert.Equal(t, "pi", rerun.Agent)
				server.workerPool.processGoalReview(t.Context(), "rerun-worker", rerun, cfg)
				rerun, err = db.ClaimJob("backup-worker")
				require.NoError(t, err)
				require.NotNil(t, rerun)
			} else {
				assert.Empty(t, rerun.Provider)
			}
			assert.Equal(t, "claude-code", rerun.Agent)
			assert.Equal(t, "backup-model", rerun.Model)
			assert.Equal(t, frozen, rerun.Prompt)
			called := false
			server.workerPool.goalReviewRunner = func(_ context.Context, a agent.Agent, _ string, captured goalreview.Snapshot, _ prompt.SnapshotResult, _ io.Writer) ([]goalreview.Finding, error) {
				called = true
				claude, ok := a.(*agent.ClaudeAgent)
				require.True(t, ok)
				assert.Equal(t, "backup-model", claude.Model)
				assert.Equal(t, snapshot.ID(), captured.ID())
				return nil, nil
			}
			worker := "rerun-worker"
			if tc.disappears {
				worker = "backup-worker"
			}
			server.workerPool.processGoalReview(t.Context(), worker, rerun, cfg)
			finished, err := db.GetJobByID(job.ID)
			require.NoError(t, err)
			assert.True(t, called)
			assert.Equal(t, storage.JobStatusDone, finished.Status)
			assert.Equal(t, frozen, finished.Prompt)
			// The saved backup cannot fail over back to the original primary.
			cfg.PiCmd = executable
			cfg.ClaudeCodeCmd = "/nonexistent/synthetic-claude"
			_, err = server.humaRerunJob(t.Context(), &RerunJobInput{Body: RerunJobRequest{JobID: job.ID}})
			require.ErrorContains(t, err, "no agent available")
		})
	}
}

func TestAttachmentGoalUnavailableWithoutBackupRetries(t *testing.T) {
	c := newWorkerTestContext(t, 1)
	cfg := c.Pool.cfgGetter.Config()
	cfg.PiCmd = "/nonexistent/synthetic-pi"
	snapshot := goalreview.Snapshot{Source: "superpowers", Stage: "spec", Artifacts: []goalreview.Artifact{{Kind: "spec", Path: "spec.md@v", Content: "spec", Attachment: kata.Attachment{ID: "attachment"}}}}
	queued, err := c.DB.EnqueueJob(storage.EnqueueOpts{RepoID: c.Repo.ID, GitRef: snapshot.ID(), JobType: storage.JobTypeGoalReview, Source: storage.JobSourceGoalEvidence, Agent: "pi", Prompt: goalreview.BuildPrompt(snapshot), PromptPrebuilt: true})
	require.NoError(t, err)
	job, err := c.DB.ClaimJob("worker")
	require.NoError(t, err)
	require.NotNil(t, job)
	c.Pool.processGoalReview(t.Context(), "worker", job, cfg)
	stored, err := c.DB.GetJobByID(queued.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusQueued, stored.Status)
	assert.Equal(t, 1, stored.RetryCount)
}
