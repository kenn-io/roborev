package cipoll

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
	"go.kenn.io/roborev/internal/testutil"
)

func TestMergedPanelDelivery(t *testing.T) {
	for _, tc := range []struct {
		name            string
		enabled, merged bool
		head            string
		keep, post      bool
	}{
		{"default", false, true, "head", false, false},
		{"merged", true, true, "head", true, true},
		{"closed", true, false, "head", false, false},
		{"advanced", true, true, "new", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const repo = "acme/api"
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			h.Cfg.CI.CompleteMergedReviews = tc.enabled
			h.Poller.PrPostTargetFn = func(context.Context, string, int) (PanelPostTarget, error) {
				return PanelPostTarget{Merged: tc.merged, HeadSHA: tc.head}, nil
			}
			comments := h.CaptureComments()
			h.CaptureCommitStatuses()
			_, _, members := h.seedBlockedPanelRun(t, repo, 1, "head", "base..head", []jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})
			require.NoError(t, h.Poller.CleanupClosedPRPanels(t.Context(), repo, nil))
			if tc.keep {
				assert.Equal(t, storage.JobStatusQueued, h.jobStatus(t, members[0].ID))
			} else {
				assert.Equal(t, storage.JobStatusCanceled, h.jobStatus(t, members[0].ID))
			}
			_, synth, _ := h.seedCIPanelRun(t, repo, 2, "head", "base..head", []jobtest.JobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "F"}})
			h.completeSynthesisWithReview(t, synth.ID, "## Combined\nfindings")
			h.Poller.HandleReviewCompleted(jobtest.CiEvent(synth.ID, "review.completed"))
			if tc.post {
				assert.Len(t, *comments, 1)
			} else {
				assert.Empty(t, *comments)
			}
		})
	}
}

func TestMergedPanelRetry(t *testing.T) {
	for _, tc := range []struct {
		name                                                     string
		deletedBase, squash                                      bool
		enabled, merged, advanced, listed, retargeted, wantRetry bool
	}{
		{name: "merged", enabled: true, merged: true, wantRetry: true},
		{name: "squash followed by shared commit", enabled: true, merged: true, squash: true, wantRetry: true},
		{name: "listed then squash and shared", enabled: true, listed: true, merged: true, squash: true, wantRetry: true},
		{name: "deleted base branch", enabled: true, merged: true, deletedBase: true, wantRetry: true},
		{name: "retargeted open PR", enabled: true, listed: true, retargeted: true, wantRetry: true},
		{name: "merged after listing", enabled: true, listed: true, retargeted: true, merged: true, wantRetry: true},
		{name: "retargeted merged PR", enabled: true, merged: true, retargeted: true, wantRetry: true},
		{name: "default", merged: true},
		{name: "closed", enabled: true},
		{name: "advanced", enabled: true, merged: true, advanced: true, wantRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const repo = "acme/api"
			h := newProcessPRHarness(t, "https://github.com/acme/api.git")
			h.CaptureCommitStatuses()
			h.Cfg.CI.CompleteMergedReviews = tc.enabled
			git := testutil.InitTestGitRepo(t, h.RepoPath)
			base := git.HeadSHA()
			git.CheckoutNewBranch("feature")
			wantBase := base
			if tc.squash {
				git.CommitFile("shared", "shared", "shared commit")
			}
			if tc.retargeted {
				wantBase = git.CommitFile("shared", "shared", "shared commit")
			}
			head := git.CommitFile("main.go", "package main\n", "feature")
			git.CheckoutNewBranch("target", wantBase)
			baseSHA := git.CommitFile("other", "other", "unrelated target change")
			if tc.squash {
				git.RunGit("merge", "--squash", "feature")
				git.RunGit("commit", "-m", "squash feature")
				git.RunGit("merge", "--no-ff", "feature~1", "-m", "merge shared commit")
			} else if tc.merged {
				git.RunGit("merge", "--no-ff", "feature", "-m", "merge feature")
			}
			git.RunGit("update-ref", "refs/remotes/origin/target", "HEAD")
			h.Poller.MergeBaseFn = nil
			if tc.deletedBase {
				h.Cfg.CI.AllowedAuthors = []string{"bob"}
				h.Cfg.CI.AllowCodeowners = true
				h.Poller.CodeownersFn = func(_ context.Context, _, ref string) (map[string]struct{}, error) {
					if ref == baseSHA {
						return map[string]struct{}{"alice": {}}, nil
					}
					return nil, nil
				}
			}
			h.Poller.PrPostTargetFn = func(context.Context, string, int) (PanelPostTarget, error) {
				target := PanelPostTarget{Merged: tc.merged, HeadSHA: head, BaseSHA: baseSHA, AuthorLogin: "alice", BaseRefName: "target"}
				if tc.advanced {
					target.HeadSHA = "new"
				}
				return target, nil
			}
			now := time.Now()
			panel, _, _ := h.seedCIPanelRun(t, repo, 7, head, base+".."+head, []jobtest.JobSpec{{Agent: "test", ReviewType: "review", Status: "failed", Error: "unavailable"}})
			require.NoError(t, cistore.MarkPanelRetired(h.DB, panel.ID, cistore.PanelRetireReasonDeferredRetry))
			require.NoError(t, cistore.DeferReviewAttempt(h.DB, repo, 7, head, "transient", "unavailable", &panel.PanelRunUUID, now.Add(-time.Minute), false))
			var open []GhPR
			if tc.listed {
				open = []GhPR{{Number: 7, HeadRefOid: head, BaseRefOid: baseSHA, BaseRefName: "target"}}
				if tc.retargeted && tc.merged {
					open[0].BaseRefName, open[0].BaseRefOid = "main", base
				}
			} else if tc.wantRetry {
				require.NoError(t, h.Poller.CleanupClosedPRPanels(t.Context(), repo, nil))
			}
			require.NoError(t, h.Poller.RetryDueReviewAttempts(t.Context(), repo, open, h.Cfg))
			attempt, err := cistore.GetReviewAttempt(h.DB, repo, 7, head)
			require.NoError(t, err)
			if !tc.wantRetry {
				assert.Nil(t, attempt)
				panels, err := cistore.GetActivePanelsForPR(h.DB, repo, 7)
				require.NoError(t, err)
				assert.Empty(t, panels)
				return
			}
			require.NotNil(t, attempt)
			assert.Equal(t, 2, attempt.Attempt)
			members := h.panelMembers(t, repo, 7, head)
			assert.Equal(t, wantBase+".."+head, members[0].GitRef)
			assert.Equal(t, "target", members[0].CIBaseBranch)
		})
	}
}

func TestMergedPanelCleanup(t *testing.T) {
	const repo = "acme/api"
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.Cfg.CI.CompleteMergedReviews = true
	h.Poller.PrPostTargetFn = func(context.Context, string, int) (PanelPostTarget, error) {
		return PanelPostTarget{Merged: true, HeadSHA: "head"}, nil
	}
	specs := []jobtest.JobSpec{{Agent: "test", ReviewType: "review"}}
	failed, _, _ := h.seedBlockedPanelRun(t, repo, 1, "head", "base..head", specs)
	require.NoError(t, cistore.MarkPanelPosted(h.DB, failed.ID, cistore.PanelOutcomeGiveupPosted, "failure", "gave up"))

	require.NoError(t, h.Poller.CleanupClosedPRPanels(t.Context(), repo, nil))
	attempt, err := cistore.GetReviewAttempt(h.DB, repo, 1, "head")
	require.NoError(t, err)
	assert.Nil(t, attempt)
}

// A crash or a failed write can stop a superseded run's cancellation at any
// step. When the PR merges before the next poll, cleanup must finish that work
// and still keep the review of the merged commit.
func TestMergedPRFinishesInterruptedCancellation(t *testing.T) {
	const repo = "acme/api"
	for _, tc := range []struct {
		name      string
		interrupt func(t *testing.T, h *ciPollerHarness, synth, member *storage.ReviewJob)
	}{
		{"member still queued", func(t *testing.T, h *ciPollerHarness, synth, _ *storage.ReviewJob) {
			require.NoError(t, h.DB.CancelJob(synth.ID))
		}},
		{"attempt not deleted", func(t *testing.T, h *ciPollerHarness, synth, member *storage.ReviewJob) {
			require.NoError(t, h.DB.CancelJob(synth.ID))
			require.NoError(t, h.DB.CancelJob(member.ID))
		}},
		{"attempt scheduled again", func(t *testing.T, h *ciPollerHarness, synth, _ *storage.ReviewJob) {
			require.NoError(t, h.DB.CancelJob(synth.ID))
			require.NoError(t, h.Poller.reconcileStuckAttempts(repo))
			attempt, err := cistore.GetReviewAttempt(h.DB, repo, 1, "old")
			require.NoError(t, err)
			require.Equal(t, "deferred", attempt.State)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			h.Cfg.CI.CompleteMergedReviews = true
			h.Poller.PrPostTargetFn = func(context.Context, string, int) (PanelPostTarget, error) {
				return PanelPostTarget{Merged: true, HeadSHA: "new"}, nil
			}
			specs := []jobtest.JobSpec{{Agent: "test", ReviewType: "review"}}
			// The merged commit was also replaced once and then pushed again.
			replaced, _, _ := h.seedBlockedPanelRun(t, repo, 1, "new", "base..new", specs)
			require.NoError(t, cistore.MarkPanelRetired(h.DB, replaced.ID, cistore.PanelRetireReasonSuperseded))
			old, oldSynth, oldMembers := h.seedBlockedPanelRun(t, repo, 1, "old", "base..old", specs)
			_, newSynth, newMembers := h.seedBlockedPanelRun(t, repo, 1, "new", "base..new", specs)
			require.NoError(t, cistore.MarkPanelRetired(h.DB, old.ID, cistore.PanelRetireReasonSuperseded))
			tc.interrupt(t, h, oldSynth, oldMembers[0])

			require.NoError(t, h.Poller.CleanupClosedPRPanels(t.Context(), repo, nil))

			assert.Equal(t, storage.JobStatusCanceled, h.jobStatus(t, oldMembers[0].ID))
			oldAttempt, err := cistore.GetReviewAttempt(h.DB, repo, 1, "old")
			require.NoError(t, err)
			assert.Nil(t, oldAttempt, "a kept attempt would review the superseded commit again")
			assert.Equal(t, storage.JobStatusQueued, h.jobStatus(t, newSynth.ID))
			assert.Equal(t, storage.JobStatusQueued, h.jobStatus(t, newMembers[0].ID))
			newAttempt, err := cistore.GetReviewAttempt(h.DB, repo, 1, "new")
			require.NoError(t, err)
			assert.NotNil(t, newAttempt)
		})
	}
}

func TestOpenPRRangeAfterBaseAdvances(t *testing.T) {
	const repo = "acme/api"
	h := newProcessPRHarness(t, "https://github.com/acme/api.git")
	h.Cfg.CI.CompleteMergedReviews = true
	h.CaptureCommitStatuses()
	h.Poller.MergeBaseFn = nil
	git := testutil.InitTestGitRepo(t, h.RepoPath)
	base := git.HeadSHA()
	git.CheckoutNewBranch("parent")
	parent := git.CommitFile("parent", "parent", "parent")
	git.CheckoutNewBranch("child")
	head := git.CommitFile("child", "child", "child")
	git.CheckoutNewBranch("target", base)
	git.RunGit("merge", "--no-ff", "parent", "-m", "merge parent")
	git.RunGit("update-ref", "refs/remotes/origin/target", "HEAD")
	pr := GhPR{Number: 7, HeadRefOid: head, BaseRefName: "target", BaseRefOid: base}
	require.NoError(t, h.Poller.ProcessPR(t.Context(), repo, pr, h.Cfg))
	assert.Equal(t, parent+".."+head, h.panelMembers(t, repo, 7, head)[0].GitRef)
}

func TestMergeDuringFetchKeepsPriorPanel(t *testing.T) {
	const repo = "acme/api"
	h := newProcessPRHarness(t, "https://github.com/acme/api.git")
	h.Cfg.CI.CompleteMergedReviews = true
	h.CaptureCommitStatuses()
	_, _, members := h.seedBlockedPanelRun(t, repo, 7, "old", "base..old", []jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})
	h.Poller.PrPostTargetFn = func(context.Context, string, int) (PanelPostTarget, error) {
		return PanelPostTarget{Merged: true, HeadSHA: "new", BaseSHA: "base"}, nil
	}
	pr := GhPR{Number: 7, HeadRefOid: "new", BaseRefName: "main", BaseRefOid: "base"}
	created, err := h.Poller.enqueuePanelRun(t.Context(), repo, pr, h.Cfg)
	require.NoError(t, err)
	require.True(t, created)
	assert.Equal(t, storage.JobStatusQueued, h.jobStatus(t, members[0].ID))
}
