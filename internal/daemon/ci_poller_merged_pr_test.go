package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		{"advanced", true, true, "new", true, true},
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
		name                                                     string
		deletedBase, squash                                      bool
		enabled, merged, advanced, listed, retargeted, wantRetry bool
	}{
		{name: "merged", enabled: true, merged: true, wantRetry: true},
		{name: "squash followed by shared commit", enabled: true, merged: true, squash: true, wantRetry: true},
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
			h.Poller.mergeBaseFn = nil
			if tc.deletedBase {
				h.Cfg.CI.AllowedAuthors = []string{"bob"}
				h.Cfg.CI.AllowCodeowners = true
				h.Poller.codeownersFn = func(_ context.Context, _, ref string) (map[string]struct{}, error) {
					if ref == baseSHA {
						return map[string]struct{}{"alice": {}}, nil
					}
					return nil, nil
				}
			}
			h.Poller.prPostTargetFn = func(context.Context, string, int) (panelPostTarget, error) {
				target := panelPostTarget{Merged: tc.merged, HeadSHA: head, BaseSHA: baseSHA, AuthorLogin: "alice", BaseRefName: "target"}
				if tc.advanced {
					target.HeadSHA = "new"
				}
				return target, nil
			}
			now := time.Now()
			panel, _, _ := h.seedCIPanelRun(t, repo, 7, head, base+".."+head, []jobSpec{{Agent: "test", ReviewType: "review", Status: "failed", Error: "unavailable"}})
			require.NoError(t, h.DB.MarkPanelRetired(panel.ID, storage.PanelRetireReasonDeferredRetry))
			require.NoError(t, h.DB.DeferReviewAttempt(repo, 7, head, "transient", "unavailable", &panel.PanelRunUUID, now.Add(-time.Minute), false))
			var open []ghPR
			if tc.listed {
				open = []ghPR{{Number: 7, HeadRefOid: head, BaseRefOid: baseSHA, BaseRefName: "target"}}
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

	require.NoError(t, h.Poller.cleanupClosedPRPanels(t.Context(), repo, nil))
	attempt, err := h.DB.GetReviewAttempt(repo, 1, "head")
	require.NoError(t, err)
	assert.Nil(t, attempt)
}

func TestMergedPanelRetryEnqueueFailureExpires(t *testing.T) {
	const repo = "acme/api"
	for _, tc := range []struct {
		name      string
		age       time.Duration
		statusErr error
	}{
		{"within window", time.Hour, nil},
		{"expired", 73 * time.Hour, nil},
		{"status unavailable", 73 * time.Hour, errors.New("status failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newProcessPRHarness(t, "https://github.com/acme/api.git")
			h.Cfg.CI.CompleteMergedReviews = true
			h.Poller.prPostTargetFn = func(context.Context, string, int) (panelPostTarget, error) {
				return panelPostTarget{Merged: true, AuthorLogin: "alice", HeadSHA: "head", BaseSHA: "base", BaseRefName: "main"}, nil
			}
			h.Poller.gitFetchFn = func(context.Context, string, []string) error { return errors.New("fetch failed") }
			var posted bool
			h.Poller.setCommitStatusFn = func(repo, sha, state, desc string) error {
				assert.Equal(t, "error", state)
				posted = true
				return tc.statusErr
			}
			now := time.Now()
			_, err := h.DB.ReserveReviewAttempt(repo, 7, "head", now.Add(-tc.age))
			require.NoError(t, err)
			require.NoError(t, h.DB.DeferReviewAttempt(repo, 7, "head", "transient", "unavailable", nil, now.Add(-time.Minute), false))
			require.NoError(t, h.Poller.retryDueReviewAttempts(t.Context(), repo, nil, h.Cfg))
			attempt, err := h.DB.GetReviewAttempt(repo, 7, "head")
			require.NoError(t, err)
			assert.Equal(t, tc.age > 72*time.Hour, posted)
			assert.Equal(t, posted && tc.statusErr == nil, attempt == nil)
		})
	}
}

func TestOpenPRRangeAfterBaseAdvances(t *testing.T) {
	const repo = "acme/api"
	h := newProcessPRHarness(t, "https://github.com/acme/api.git")
	h.Cfg.CI.CompleteMergedReviews = true
	h.CaptureCommitStatuses()
	h.Poller.mergeBaseFn = nil
	git := testutil.InitTestGitRepo(t, h.RepoPath)
	base := git.HeadSHA()
	git.CheckoutNewBranch("parent")
	parent := git.CommitFile("parent", "parent", "parent")
	git.CheckoutNewBranch("child")
	head := git.CommitFile("child", "child", "child")
	git.CheckoutNewBranch("target", base)
	git.RunGit("merge", "--no-ff", "parent", "-m", "merge parent")
	git.RunGit("update-ref", "refs/remotes/origin/target", "HEAD")
	pr := ghPR{Number: 7, HeadRefOid: head, BaseRefName: "target", BaseRefOid: base}
	require.NoError(t, h.Poller.processPR(t.Context(), repo, pr, h.Cfg))
	assert.Equal(t, parent+".."+head, h.panelMembers(t, repo, 7, head)[0].GitRef)
}

func TestMergedRetryCodeownersFailureExpires(t *testing.T) {
	const repo = "acme/api"
	h := newProcessPRHarness(t, "https://github.com/acme/api.git")
	h.Cfg.CI.CompleteMergedReviews = true
	h.Cfg.CI.AllowedAuthors = []string{"bob"}
	h.Cfg.CI.AllowCodeowners = true
	h.Poller.prPostTargetFn = func(context.Context, string, int) (panelPostTarget, error) {
		return panelPostTarget{Merged: true, AuthorLogin: "alice", HeadSHA: "head", BaseSHA: "base", BaseRefName: "main"}, nil
	}
	h.Poller.codeownersFn = func(context.Context, string, string) (map[string]struct{}, error) {
		return nil, errors.New("403 Forbidden")
	}
	statuses := h.CaptureCommitStatuses()
	now := time.Now()
	_, err := h.DB.ReserveReviewAttempt(repo, 7, "head", now.Add(-73*time.Hour))
	require.NoError(t, err)
	require.NoError(t, h.DB.DeferReviewAttempt(repo, 7, "head", "transient", "unavailable", nil, now.Add(-time.Minute), false))
	require.NoError(t, h.Poller.retryDueReviewAttempts(t.Context(), repo, nil, h.Cfg))
	attempt, err := h.DB.GetReviewAttempt(repo, 7, "head")
	require.NoError(t, err)
	assert.Nil(t, attempt)
	require.Len(t, *statuses, 1)
	assert.Equal(t, "error", (*statuses)[0].State)
}
