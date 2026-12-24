package cipoll

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage/cistore"
)

func TestCIPanelFinalStatusDoesNotOverwriteSkip(t *testing.T) {
	for _, state := range []string{"success", "error"} {
		t.Run(state, func(t *testing.T) {
			assert := assert.New(t)
			h := newCIPollerHarness(t, "https://github.com/acme/api.git")
			h.CaptureComments()
			spec := jobtest.JobSpec{Agent: "test", Status: "done", Output: "No issues found."}
			if state == "error" {
				spec = jobtest.JobSpec{Agent: "test", Status: "canceled", Error: reviewpkg.TimeoutErrorPrefix + "deadline"}
			}
			_, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a", []jobtest.JobSpec{spec})
			h.completeSynthesisWithReview(t, synth.ID, "No issues found.")
			pr := GhPR{Number: 7, HeadRefOid: "head-a"}
			finalAttempts := 0
			failSkip := true
			var statuses []jobtest.CapturedStatus
			h.Poller.SetCommitStatusFn = func(repo, sha, gotState, desc string) error {
				assert.Equal("acme/api", repo)
				assert.Equal("head-a", sha)
				if desc != "Review skipped: label skip-review" {
					assert.Equal(state, gotState)
					finalAttempts++
					attempt, err := cistore.GetReviewAttempt(h.DB, repo, pr.Number, sha)
					require.NoError(t, err)
					require.NotNil(t, attempt)
					err = h.Poller.SkipPR(repo, pr, skipReviewLabel, attempt)
					require.ErrorIs(t, err, cistore.ErrCIPanelActive)
					return errors.New("GitHub unavailable")
				}
				if failSkip {
					return errors.New("skip status unavailable")
				}
				statuses = append(statuses, jobtest.CapturedStatus{Repo: repo, SHA: sha, State: gotState, Desc: desc})
				return nil
			}
			h.Poller.HandleReviewCompleted(jobtest.CiEvent(synth.ID, "review.completed"))
			attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
			require.NoError(t, err)
			require.NotNil(t, attempt)
			require.ErrorContains(t, h.Poller.SkipPR("acme/api", pr, skipReviewLabel, attempt), "skip status unavailable")
			failSkip = false
			require.NoError(t, h.Poller.SkipPR("acme/api", pr, skipReviewLabel, attempt))
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]GhPR, error) { return nil, nil }
			require.NoError(t, h.Poller.PollRepo(t.Context(), "acme/api", h.Cfg))
			assert.Equal(1, finalAttempts)
			assert.Equal([]jobtest.CapturedStatus{{Repo: "acme/api", SHA: "head-a", State: "success", Desc: "Review skipped: label skip-review"}}, statuses)
		})
	}
}

func TestCIPanelFinalStatusWithoutTokenRemainsPending(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	jobtest.InstallFakeGHAuthToken(t, "")
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	comments := h.CaptureComments()
	panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 7, "head-a", "base..head-a",
		[]jobtest.JobSpec{{Agent: "test", Status: "done", Output: "No issues found."}})
	h.completeSynthesisWithReview(t, synth.ID, "No issues found.")
	h.Poller.SetCommitStatusFn = nil
	h.Poller.HandleReviewCompleted(jobtest.CiEvent(synth.ID, "review.completed"))
	require.Len(t, *comments, 1)
	attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", 7, "head-a")
	require.NoError(t, err)
	require.NotNil(t, attempt)
	err = h.Poller.SkipPR("acme/api", GhPR{Number: 7, HeadRefOid: "head-a"}, skipReviewLabel, attempt)
	require.ErrorContains(t, err, "GitHub token")
	attempt, err = cistore.GetReviewAttempt(h.DB, "acme/api", 7, "head-a")
	require.NoError(t, err)
	require.NotNil(t, attempt, "an undelivered skip must retain the attempt")
	var state string
	require.NoError(t, h.DB.QueryRowContext(t.Context(), `SELECT final_status_state FROM ci_pr_panels WHERE id = ?`, panel.ID).Scan(&state))
	assert.Equal(t, "success", state, "an undelivered final must remain retryable")
	statuses := h.CaptureCommitStatuses()
	h.Poller.ListOpenPRsFn = func(context.Context, string) ([]GhPR, error) {
		return []GhPR{{Number: 7, HeadRefOid: "head-a"}}, nil
	}
	require.NoError(t, h.Poller.PollRepo(t.Context(), "acme/api", h.Cfg))
	assert.Equal(t, []jobtest.CapturedStatus{{Repo: "acme/api", SHA: "head-a", State: "success", Desc: "Review complete"}}, *statuses)
	assert.Len(t, *comments, 1)
}
