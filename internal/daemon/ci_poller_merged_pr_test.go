package daemon

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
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
		{"advanced", true, true, "new", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const repo = "acme/api"
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			h.Cfg.CI.CompleteMergedReviews = tc.enabled
			h.Poller.prPostTargetFn = func(context.Context, string, int) (panelPostTarget, error) {
				return panelPostTarget{Merged: tc.merged, HeadSHA: tc.head}, nil
			}
			comments := h.CaptureComments()
			h.CaptureCommitStatuses()
			_, _, members := h.seedBlockedPanelRun(t, repo, 1, "head", "base..head", []jobSpec{{Agent: "test", ReviewType: "review"}})
			require.NoError(t, h.Poller.cleanupClosedPRPanels(t.Context(), repo, nil))
			if tc.keep {
				assert.Equal(t, storage.JobStatusQueued, h.jobStatus(t, members[0].ID))
			} else {
				assert.Equal(t, storage.JobStatusCanceled, h.jobStatus(t, members[0].ID))
			}
			_, synth, _ := h.seedCIPanelRun(t, repo, 2, "head", "base..head", []jobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "F"}})
			h.completeSynthesisWithReview(t, synth.ID, "## Combined\nfindings")
			h.Poller.handleReviewCompleted(ciEvent(synth.ID, "review.completed"))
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
		name                                                              string
		enabled, merged, advanced, missing, listed, retargeted, wantRetry bool
	}{
		{name: "merged", enabled: true, merged: true, wantRetry: true},
		{name: "retargeted open PR", enabled: true, listed: true, retargeted: true, wantRetry: true},
		{name: "merged after listing", enabled: true, listed: true, wantRetry: true},
		{name: "default", merged: true},
		{name: "closed", enabled: true},
		{name: "advanced", enabled: true, merged: true, advanced: true},
		{name: "missing range", enabled: true, merged: true, missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const repo = "acme/api"
			h := newProcessPRHarness(t, "https://github.com/acme/api.git")
			h.CaptureCommitStatuses()
			if tc.enabled {
				path := filepath.Join(t.TempDir(), "config.toml")
				require.NoError(t, os.WriteFile(path, []byte("[ci]\ncomplete_merged_reviews = true\n"), 0o600))
				cfg, err := config.LoadGlobalFrom(path)
				require.NoError(t, err)
				h.Cfg.CI.CompleteMergedReviews = cfg.CI.CompleteMergedReviews
			}
			git := testutil.InitTestGitRepo(t, h.RepoPath)
			base := git.HeadSHA()
			git.CheckoutNewBranch("feature")
			wantBase := base
			if tc.retargeted {
				wantBase = git.CommitFile("shared", "shared", "shared commit")
			}
			head := git.CommitFile("main.go", "package main\n", "feature")
			git.CheckoutNewBranch("target", wantBase)
			if !tc.retargeted {
				git.RunGit("merge", "--no-ff", "feature", "-m", "merge feature")
			}
			git.RunGit("update-ref", "refs/remotes/origin/target", "HEAD")
			h.Poller.mergeBaseFn = nil
			h.Poller.prPostTargetFn = func(context.Context, string, int) (panelPostTarget, error) {
				target := panelPostTarget{Merged: tc.merged, HeadSHA: head, BaseRefName: "target"}
				if tc.advanced {
					target.HeadSHA = "new"
				}
				return target, nil
			}
			now := time.Now()
			_, err := h.DB.ReserveReviewAttempt(repo, 7, head, now.Add(-time.Hour))
			require.NoError(t, err)
			run := testUUIDPtr("missing")
			if !tc.missing {
				panel, _, _ := h.seedCIPanelRun(t, repo, 7, head, base+".."+head, []jobSpec{{Agent: "test", ReviewType: "review", Status: "failed", Error: "unavailable"}})
				require.NoError(t, h.DB.MarkPanelRetired(panel.ID, storage.PanelRetireReasonDeferredRetry))
				run = &panel.PanelRunUUID
			}
			require.NoError(t, h.DB.DeferReviewAttempt(repo, 7, head, "transient", "unavailable", run, now.Add(-time.Minute), false))
			var open []ghPR
			if tc.listed {
				open = []ghPR{{Number: 7, HeadRefOid: head, BaseRefName: "target"}}
			} else if tc.wantRetry {
				require.NoError(t, h.Poller.cleanupClosedPRPanels(t.Context(), repo, nil))
			}
			require.NoError(t, h.Poller.retryDueReviewAttempts(t.Context(), repo, open, h.Cfg))
			attempt, err := h.DB.GetReviewAttempt(repo, 7, head)
			require.NoError(t, err)
			if !tc.wantRetry {
				assert.Nil(t, attempt)
				panels, err := h.DB.GetActivePanelsForPR(repo, 7)
				require.NoError(t, err)
				assert.Empty(t, panels)
				return
			}
			require.NotNil(t, attempt)
			assert.Equal(t, 2, attempt.Attempt)
			members := h.panelMembers(t, repo, 7, head)
			assert.Equal(t, wantBase+".."+head, members[0].GitRef)
		})
	}
}

func TestMergedPanelCleanup(t *testing.T) {
	const repo = "acme/api"
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.Cfg.CI.CompleteMergedReviews = true
	h.Poller.prPostTargetFn = func(context.Context, string, int) (panelPostTarget, error) {
		return panelPostTarget{Merged: true, HeadSHA: "head"}, nil
	}
	specs := []jobSpec{{Agent: "test", ReviewType: "review"}}
	failed, _, _ := h.seedBlockedPanelRun(t, repo, 1, "head", "base..head", specs)
	require.NoError(t, h.DB.MarkPanelPosted(failed.ID, storage.PanelOutcomeGiveupPosted, "failure", "gave up"))
	retired, _, old := h.seedBlockedPanelRun(t, repo, 2, "head", "base..head", specs)
	require.NoError(t, h.DB.MarkPanelRetired(retired.ID, storage.PanelRetireReasonDeferredRetry))
	_, _, current := h.seedBlockedPanelRun(t, repo, 2, "head", "base..head", specs)

	require.NoError(t, h.Poller.cleanupClosedPRPanels(t.Context(), repo, nil))
	attempt, err := h.DB.GetReviewAttempt(repo, 1, "head")
	require.NoError(t, err)
	assert.Nil(t, attempt)
	assert.Equal(t, storage.JobStatusCanceled, h.jobStatus(t, old[0].ID))
	assert.Equal(t, storage.JobStatusQueued, h.jobStatus(t, current[0].ID))

	var output bytes.Buffer
	original := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(original) })
	require.NoError(t, h.Poller.cleanupClosedPRPanels(t.Context(), repo, nil))
	assert.NotContains(t, output.String(), "canceled panel run for closed PR")
}
