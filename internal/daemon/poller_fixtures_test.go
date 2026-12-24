package daemon

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	ghpkg "go.kenn.io/roborev/internal/github"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
	"go.kenn.io/roborev/internal/testutil"
)

// ciPollerHarness bundles DB, repo, config, and poller for CI poller tests.
type ciPollerHarness struct {
	DB       *storage.DB
	RepoPath string
	Repo     *storage.Repo
	Cfg      *config.Config
	Poller   *cipoll.CIPoller
}

// newCIPollerHarness creates a test DB, temp dir repo, and a CIPoller with
// git stubs that succeed without doing real git operations.
func newCIPollerHarness(t testing.TB, identity string) *ciPollerHarness {
	t.Helper()
	db := testutil.OpenTestDB(t)
	repoPath := t.TempDir()
	repo, err := db.GetOrCreateRepo(repoPath, identity)
	require.NoError(t, err, "GetOrCreateRepo")
	cfg := config.DefaultConfig()
	cfg.CI.Enabled = true
	// Keep CI poller tests hermetic. Any test that exercises synthesis without
	// an explicit override should use the in-process test agent, not probe real
	// agent binaries from the developer environment.
	cfg.CI.SynthesisAgent = "test"
	p := cipoll.NewCIPoller(db, daemontest.NewStaticConfig(cfg), nil)
	stubCIPollerGitHubSideEffects(p)
	// Most tests never make this folder a Git repository. An empty .git folder
	// and a known answer spare them the Git processes that would only fail.
	require.NoError(t, os.Mkdir(filepath.Join(repoPath, ".git"), 0o755))
	p.RememberSettingsFn = func(ctx context.Context) context.Context {
		if _, err := os.Stat(filepath.Join(repoPath, ".git", "HEAD")); err != nil {
			return config.AssumeNoDefaultBranch(ctx, repo.RootPath)
		}
		return config.RememberDefaultBranchConfigs(ctx)
	}
	// Default to assuming PR is open so tests don't shell out to `gh pr view`.
	// Tests that need specific isPROpen behavior can override this.
	p.IsPROpenFn = func(string, int) bool { return true }
	p.PrPostTargetFn = func(_ context.Context, ghRepo string, prNumber int) (cipoll.PanelPostTarget, error) {
		return cipoll.PanelPostTarget{Open: p.IsPROpenFn == nil || p.IsPROpenFn(ghRepo, prNumber)}, nil
	}
	return &ciPollerHarness{DB: db, RepoPath: repo.RootPath, Repo: repo, Cfg: cfg, Poller: p}
}

// stubProcessPRGit wires up git stubs on the poller so ProcessPR doesn't
// call real git. MergeBaseFn returns "base-" + ref2.
// Also stubs agent resolution so tests don't need real agents in PATH.
func (h *ciPollerHarness) stubProcessPRGit() {
	stubCIPollerGitHubSideEffects(h.Poller)
	h.Poller.GitFetchFn = func(context.Context, string, []string) error { return nil }
	h.Poller.GitFetchPRHeadFn = func(context.Context, string, string, []string) error { return nil }
	h.Poller.MergeBaseFn = func(_, _, ref2 string) (string, error) { return "base-" + ref2, nil }
	h.Poller.AgentResolverFn = func(name string) (string, error) { return name, nil }
}

func stubCIPollerGitHubSideEffects(p *cipoll.CIPoller) {
	p.ListTrustedActorsFn = func(context.Context, string) (map[string]struct{}, error) {
		return nil, nil
	}
	p.ListPRDiscussionFn = func(context.Context, string, int) ([]ghpkg.PRDiscussionComment, error) {
		return nil, nil
	}
	p.SetCommitStatusFn = func(string, string, string, string) error {
		return nil
	}
	p.SetSkippedCheckFn = func(string, string, string) error {
		return nil
	}
}

// panelMembers returns the member jobs of the panel run for a PR at a HEAD SHA.
// It fails the test if no panel mapping exists.
func (h *ciPollerHarness) panelMembers(t *testing.T, ghRepo string, pr int, headSHA string) []storage.ReviewJob {
	t.Helper()
	panel, err := cistore.GetCIPanelByPRSHA(h.DB, ghRepo, pr, headSHA)
	require.NoError(t, err, "GetCIPanelByPRSHA(%s,%d,%s)", ghRepo, pr, headSHA)
	require.NotNil(t, panel)
	members, err := h.DB.GetPanelMembers(panel.PanelRunUUID)
	require.NoError(t, err, "GetPanelMembers")
	return members
}

// hasPanel reports whether a panel run exists for a PR at a HEAD SHA.
func (h *ciPollerHarness) hasPanel(t *testing.T, ghRepo string, pr int, headSHA string) bool {
	t.Helper()
	_, err := cistore.GetCIPanelByPRSHA(h.DB, ghRepo, pr, headSHA)
	if err == nil {
		return true
	}
	require.ErrorIs(t, err, sql.ErrNoRows, "GetCIPanelByPRSHA unexpected error")
	return false
}

func (h *ciPollerHarness) CaptureComments() *[]jobtest.CapturedComment {
	var captured []jobtest.CapturedComment
	h.Poller.PostPRCommentFn = func(repo string, pr int, body string) error {
		captured = append(captured, jobtest.CapturedComment{Repo: repo, PR: pr, Body: body})
		return nil
	}
	return &captured
}

func (h *ciPollerHarness) CaptureCommitStatuses() *[]jobtest.CapturedStatus {
	var captured []jobtest.CapturedStatus
	h.Poller.SetCommitStatusFn = func(repo, sha, state, desc string) error {
		captured = append(captured, jobtest.CapturedStatus{Repo: repo, SHA: sha, State: state, Desc: desc})
		return nil
	}
	return &captured
}

func (h *ciPollerHarness) CaptureSkippedChecks() *[]jobtest.CapturedSkippedCheck {
	var captured []jobtest.CapturedSkippedCheck
	h.Poller.SetSkippedCheckFn = func(repo, sha, summary string) error {
		captured = append(captured, jobtest.CapturedSkippedCheck{Repo: repo, SHA: sha, Summary: summary})
		return nil
	}
	return &captured
}

// markJobDoneWithReview sets a job to "done" and inserts a review row.
func (h *ciPollerHarness) markJobDoneWithReview(t *testing.T, jobID int64, agent, output string) {
	t.Helper()
	_, err := h.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status='done' WHERE id = ?`, jobID)
	require.NoError(t, err, "mark done")
	_, err = h.DB.ExecContext(t.Context(), `INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool) VALUES (?, ?, '', ?, ?)`, jobID, agent, string(testutil.ReviewFixtureJSON(output)), testutil.ReviewFixtureVerdict(output))
	require.NoError(t, err, "insert review")
}

// markJobFailed sets a job to "failed" with the given error text.
func (h *ciPollerHarness) markJobFailed(t *testing.T, jobID int64, errText string) {
	t.Helper()
	_, err := h.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status='failed', error=? WHERE id = ?`, errText, jobID)
	require.NoError(t, err, "mark failed")
}

// markJobCanceled sets a job to "canceled" with the given error text.
func (h *ciPollerHarness) markJobCanceled(t *testing.T, jobID int64, errText string) {
	t.Helper()
	_, err := h.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status='canceled', error=? WHERE id = ?`, errText, jobID)
	require.NoError(t, err, "mark canceled")
}

// markJobRunning sets a job to "running" (a non-terminal in-flight member).
func (h *ciPollerHarness) markJobRunning(t *testing.T, jobID int64) {
	t.Helper()
	_, err := h.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status='running' WHERE id = ?`, jobID)
	require.NoError(t, err, "mark running")
}

// drivePanelOutcome resolves the panel run for a PR HEAD and drives every
// member to terminal status with the spec'd outcome, then drives the synthesis
// job: "transient" fails each member with an outage error and fails the
// synthesis (the all-transient defer path), while "done" completes each member
// and the synthesis with a stored review (the post path). It returns the
// synthesis job ID so the caller can fire its review.completed/failed event.
func (h *ciPollerHarness) drivePanelOutcome(t *testing.T, ghRepo string, pr int, headSHA, outcome string) int64 {
	t.Helper()
	panel, err := cistore.GetCIPanelByPRSHA(h.DB, ghRepo, pr, headSHA)
	require.NoError(t, err)
	members, err := h.DB.GetPanelMembers(panel.PanelRunUUID)
	require.NoError(t, err)
	require.NotEmpty(t, members, "panel has at least one member")
	synth, err := h.DB.GetSynthesisJob(panel.PanelRunUUID)
	require.NoError(t, err)
	require.NotNil(t, synth)

	switch outcome {
	case "transient":
		outage := review.OutageErrorPrefix + "429 Too Many Requests"
		for i := range members {
			h.markJobFailed(t, members[i].ID, outage)
		}
		h.markJobFailed(t, synth.ID, "synthesis released after all members failed")
	case "done":
		for i := range members {
			h.markJobDoneWithReview(t, members[i].ID, members[i].Agent, "finding")
		}
		h.markJobDoneWithReview(t, synth.ID, "test", "## Combined\nVerified.")
	default:
		t.Fatalf("unknown outcome %q", outcome)
	}
	return synth.ID
}
