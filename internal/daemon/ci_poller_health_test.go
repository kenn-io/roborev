package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	googlegithub "github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
	"go.kenn.io/roborev/internal/testutil"
)

func newCIHealthHarness(t *testing.T) (*ciPollerHarness, *Server) {
	t.Helper()
	t.Setenv("GH_TOKEN", "test-token")
	h := newCIPollerHarness(t, "https://github.com/acme/api.git")
	h.Cfg.Cost.Endpoint = "https://usage.example.test/{session_id}"
	h.Poller.RepoResolver.CanonicalRepoFn = nil
	server := newServerWithLogs(h.DB, h.Cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
	server.SetCIPoller(h.Poller)
	// Drive polls synchronously so each health request observes a complete poll.
	h.Poller.Running = true
	t.Cleanup(func() {
		h.Poller.Running = false
		require.NoError(t, server.Close())
	})
	return h, server
}

func TestHealthCIPollerRepositoryFailureAndRecovery(t *testing.T) {
	h, server := newCIHealthHarness(t)
	h.Cfg.CI.Repos = []string{"acme/api", "acme/web"}
	listErr := errors.New("provider unavailable")
	var visited []string
	h.Poller.ListOpenPRsFn = func(_ context.Context, repo string) ([]cipoll.GhPR, error) {
		visited = append(visited, repo)
		if repo == "acme/api" {
			return nil, listErr
		}
		return nil, nil
	}

	for range 2 {
		visited = nil
		h.Poller.Poll(t.Context())
		health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		assert := assert.New(t)
		assert.Equal([]string{"acme/api", "acme/web"}, visited)
		assert.False(health.Healthy)
		assert.False(health.Ready, "repository polling failure blocks activation")
		assert.Contains(health.Components, storage.ComponentHealth{
			Name: "ci", Healthy: false, Message: "polling failed for acme/api",
		})
		require.NotEmpty(t, health.RecentErrors)
		assert.Equal("ci", health.RecentErrors[0].Component)
		assert.Equal("polling failed for acme/api; see daemon log for details", health.RecentErrors[0].Message)
	}

	listErr = nil
	h.Poller.Poll(t.Context())
	health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
	assert.True(t, health.Healthy)
	assert.True(t, health.Ready)
	assert.Contains(t, health.Components, storage.ComponentHealth{
		Name: "ci", Healthy: true, Message: "running",
	})
	assert.NotEmpty(t, health.RecentErrors, "recovery preserves error history")
}

func TestHealthCIPollerSkippedCheckPermission(t *testing.T) {
	h, server := newCIHealthHarness(t)
	h.Cfg.CI.Repos = []string{"acme/api", "acme/web"}
	h.Cfg.CI.SkipLabels = []string{"skip-review"}
	h.Poller.ErrorLog.LogError("worker", "earlier error", 0)
	h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) {
		var prs []cipoll.GhPR
		for n := 1; n <= 12; n++ {
			prs = append(prs, cipoll.GhPR{Number: n, HeadRefOid: fmt.Sprintf("head-%d", n), Labels: []string{"skip-review"}})
		}
		return prs, nil
	}
	checks := 0
	h.Poller.SetSkippedCheckFn = func(string, string, string) error {
		checks++
		return fmt.Errorf("create skipped check run: %w", jobtest.GitHubIntegrationDenied())
	}
	statuses := h.CaptureCommitStatuses()
	assert := assert.New(t)
	for range 2 {
		h.Poller.Poll(t.Context())
		health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		assert.True(health.Healthy)
		assert.True(health.Ready)
		assert.Equal(3, health.ErrorCount)
		require.Len(t, health.RecentErrors, 3)
		assert.Contains(health.RecentErrors[0].Message, "acme/web")
		assert.Contains(health.RecentErrors[1].Message, "acme/api")
		assert.Equal("earlier error", health.RecentErrors[2].Message)
		assert.Equal("ci", health.RecentErrors[0].Component)
		assert.Contains(health.RecentErrors[0].Message, "Checks: Read and write")
		assert.Equal(24, checks)
		assert.Len(*statuses, 24)
		assert.Contains(*statuses, jobtest.CapturedStatus{Repo: "acme/api", SHA: "head-1", State: "success", Desc: "Review skipped: label skip-review"})
	}
}

func TestHealthCIPollerPRFailureContinuesPolling(t *testing.T) {
	h, server := newCIHealthHarness(t)
	h.stubProcessPRGit()
	h.Cfg.CI.Repos = []string{"acme/api", "acme/web"}
	h.Cfg.CI.SkipLabels = []string{"skip-review"}
	fetchErr := errors.New("fetch failed with diagnostic output")
	h.Poller.GitFetchFn = func(context.Context, string, []string) error { return fetchErr }
	var visited []string
	h.Poller.ListOpenPRsFn = func(_ context.Context, repo string) ([]cipoll.GhPR, error) {
		visited = append(visited, repo)
		if repo == "acme/web" {
			return nil, nil
		}
		return []cipoll.GhPR{
			{Number: 1, HeadRefOid: "head-a", BaseRefName: "main"},
			{Number: 2, HeadRefOid: "head-b", Labels: []string{"skip-review"}},
		}, nil
	}
	skipped := h.CaptureSkippedChecks()

	h.Poller.Poll(t.Context())
	health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
	assert := assert.New(t)
	assert.False(health.Healthy)
	assert.Contains(health.Components, storage.ComponentHealth{
		Name: "ci", Healthy: false, Message: "polling failed for acme/api",
	})
	assert.Equal([]string{"acme/api", "acme/web"}, visited)
	require.Len(t, *skipped, 1)
	assert.Equal("head-b", (*skipped)[0].SHA)
	require.NotEmpty(t, health.RecentErrors)
	assert.Equal("polling failed for acme/api; see daemon log for details", health.RecentErrors[0].Message)

	// The repository poll must propagate processing errors to its caller.
	err := h.Poller.PollRepo(t.Context(), "acme/api", h.Cfg)
	assert.ErrorIs(err, fetchErr)
}

func TestHealthCIPollerReviewRecovery(t *testing.T) {
	assert := assert.New(t)
	h, server := newCIHealthHarness(t)
	h.stubProcessPRGit()
	h.Cfg.CI.Repos = []string{"acme/api"}
	h.Cfg.CI.Agents = []string{"test"}
	h.Cfg.CI.ReviewTypes = []string{"security"}
	pr := cipoll.GhPR{Number: 1, HeadRefOid: "head-a", BaseRefName: "main"}
	h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return []cipoll.GhPR{pr}, nil }
	comments := h.CaptureComments()
	h.Poller.Poll(t.Context())
	assert.True(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy,
		"ordinary queued reviews are healthy")

	for range 2 {
		synthID := h.drivePanelOutcome(t, "acme/api", pr.Number, pr.HeadRefOid, "transient")
		h.Poller.HandleReviewFailed(jobtest.CiEvent(synthID, "review.failed"))
		h.Poller.Poll(t.Context())
		assert.False(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)

		_, err := cistore.MakeTransientReviewAttemptsDue(h.DB, time.Now())
		require.NoError(t, err)
		// Observe health inside enqueue, before end-of-poll reconciliation can
		// hide a premature recovery from a concurrent health request.
		h.Poller.SetCommitStatusFn = func(_, _, state, _ string) error {
			if state == "pending" {
				assert.False(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy,
					"enqueueing a retry does not prove recovery")
			}
			return nil
		}
		h.Poller.Poll(t.Context())
		assert.False(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy,
			"a queued retry must retain its previous failure")
		for _, member := range h.panelMembers(t, "acme/api", pr.Number, pr.HeadRefOid) {
			h.markJobRunning(t, member.ID)
		}
		h.Poller.Poll(t.Context())
		health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		assert.False(health.Healthy,
			"a running retry must retain its previous failure")
		assert.True(health.Ready, "a running recovery must not fail deployment readiness")
		assert.Len(health.RecentErrors, 1, "retries continue the same failure without recording a fresh alert")
	}
	assert.Empty(*comments, "failed runs produce no review")
	synthID := h.drivePanelOutcome(t, "acme/api", pr.Number, pr.HeadRefOid, "done")
	h.Poller.HandleReviewCompleted(jobtest.CiEvent(synthID, "review.completed"))
	require.Len(t, *comments, 1, "recovery requires delivery of usable review output")
	h.Poller.Poll(t.Context())
	assert.True(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
}

func TestHealthCIPollerFirstAttemptWithoutOutput(t *testing.T) {
	assert := assert.New(t)
	h, server := newCIHealthHarness(t)
	h.stubProcessPRGit()
	h.Cfg.CI.Repos = []string{"acme/api"}
	h.Cfg.CI.Agents = []string{"test"}
	h.Cfg.CI.ReviewTypes = []string{"security"}
	pr := cipoll.GhPR{Number: 1, HeadRefOid: "head-a", BaseRefName: "main"}
	h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return []cipoll.GhPR{pr}, nil }
	h.Poller.Poll(t.Context())
	assert.True(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)

	panel, err := cistore.GetActiveCIPanelByPRSHA(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	for _, member := range h.panelMembers(t, "acme/api", pr.Number, pr.HeadRefOid) {
		h.markJobCanceled(t, member.ID, review.TimeoutErrorPrefix+"review deadline reached")
	}
	require.NotNil(t, panel.SynthesisJobID)
	h.markJobFailed(t, *panel.SynthesisJobID, "synthesis released after all members timed out")
	h.Poller.HandleReviewFailed(jobtest.CiEvent(*panel.SynthesisJobID, "review.failed"))
	h.Poller.Poll(t.Context())

	attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.Equal(1, attempt.Attempt)
	assert.Equal("done", attempt.State)
	assert.Empty(attempt.LastErrorClass)
	assert.Empty(attempt.LastErrorExcerpt)
	health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
	assert.False(health.Healthy)
	assert.Contains(health.Components, storage.ComponentHealth{
		Name: "ci", Healthy: false, Message: "review failed for acme/api#1",
	})
}

func TestHealthCIPollerSkipStatusIsNotRepeated(t *testing.T) {
	for _, tc := range []struct {
		name        string
		state       string
		description string
		readError   bool
		wantWrites  int
	}{
		{name: "no status", wantWrites: 1},
		{name: "failed review", state: "error", description: "Review unavailable", wantWrites: 1},
		{name: "pending review", state: "pending", description: "Review in progress", wantWrites: 1},
		{name: "already skipped", state: "success", description: "Review skipped: label skip-review"},
		{name: "changed label", state: "success", description: "Review skipped: label old-label", wantWrites: 1},
		{name: "lookup failed", readError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assert := assert.New(t)
				h, healthServer := newCIHealthHarness(t)
				h.Cfg.CI.Repos = []string{"acme/api"}
				h.Cfg.CI.SkipLabels = []string{"skip-review"}
				pr := cipoll.GhPR{Number: 1, HeadRefOid: "head-a", Labels: []string{"skip-review"}}
				h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return []cipoll.GhPR{pr}, nil }
				current := googlegithub.RepoStatus{
					Context: new("roborev"), State: &tc.state, Description: &tc.description,
				}
				var writes []googlegithub.RepoStatus
				api := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v3/repos/acme/api/commits/head-a/status":
						if tc.readError {
							http.Error(w, `{"message":"status lookup unavailable"}`, http.StatusBadGateway)
							return
						}
						if r.URL.Query().Get("page") == "" {
							w.Header().Set("Link", fmt.Sprintf("<http://%s%s?page=2>; rel=\"next\"", r.Host, r.URL.Path))
							fmt.Fprint(w, `{"statuses":[{"context":"build","state":"success","description":"Review skipped: label skip-review"}]}`)
							return
						}
						statuses := []googlegithub.RepoStatus{}
						if current.GetState() != "" {
							statuses = append(statuses, current)
						}
						assert.NoError(json.NewEncoder(w).Encode(map[string]any{"statuses": statuses}))
					case r.Method == http.MethodPost && r.URL.Path == "/api/v3/repos/acme/api/statuses/head-a":
						assert.NoError(json.NewDecoder(r.Body).Decode(&current))
						writes = append(writes, current)
						w.WriteHeader(http.StatusCreated)
						assert.NoError(json.NewEncoder(w).Encode(current))
					default:
						http.NotFound(w, r)
					}
				}))
				transport := http.DefaultTransport
				http.DefaultTransport = api.Client().Transport
				defer func() { http.DefaultTransport = transport }()
				h.Poller.GithubAPIURL = api.URL + "/api/v3"
				h.Poller.SetCommitStatusFn = nil
				for range 2 {
					h.Poller.Poll(t.Context())
					assert.Equal(!tc.readError, decodeHealthStatus(t, executeHealthCheck(t.Context(), healthServer, http.MethodGet)).Healthy)
				}
				require.Len(t, writes, tc.wantWrites)
				for _, status := range writes {
					assert.Equal("roborev", status.GetContext())
					assert.Equal("success", status.GetState())
					assert.Equal("Review skipped: label skip-review", status.GetDescription())
				}
			})
		})
	}
}

func TestHealthCIPollerExhaustedRetry(t *testing.T) {
	for _, draft := range []bool{false, true} {
		t.Run(fmt.Sprintf("draft %t", draft), func(t *testing.T) { testHealthCIPollerExhaustedRetry(t, draft) })
	}
}

func testHealthCIPollerExhaustedRetry(t *testing.T, draft bool) {
	t.Helper()
	reason := "Review skipped: label skip-review"
	if draft {
		reason = "Review skipped: draft"
	}
	for _, recovery := range []string{"closed", "new head", "retire without ownership lookup", "skipped"} {
		if draft && recovery != "skipped" {
			continue
		}
		t.Run(recovery, func(t *testing.T) {
			assert := assert.New(t)
			h, server := newCIHealthHarness(t)
			h.stubProcessPRGit()
			h.Cfg.CI.Repos = []string{"acme/api"}
			h.Cfg.CI.Agents = []string{"test"}
			h.Cfg.CI.ReviewTypes = []string{"security"}
			h.Cfg.CI.ThrottleInterval = "0"
			pr := cipoll.GhPR{Number: 1, HeadRefOid: "head-a", BaseRefName: "main"}
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return []cipoll.GhPR{pr}, nil }
			comments := h.CaptureComments()
			h.Poller.Poll(t.Context())
			// Exhaust the existing retry window through the normal finalizer.
			_, err := h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET first_attempt_at = datetime('now', '-4 days')`)
			require.NoError(t, err)
			synthID := h.drivePanelOutcome(t, "acme/api", pr.Number, pr.HeadRefOid, "transient")
			h.Poller.HandleReviewFailed(jobtest.CiEvent(synthID, "review.failed"))
			h.Poller.Poll(t.Context())
			failedPanel, err := cistore.GetActiveCIPanelByPRSHA(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
			require.NoError(t, err)
			assert.Empty(*comments)
			assert.False(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy,
				"giving up without a review is not recovery")
			var skipped *[]jobtest.CapturedSkippedCheck
			switch recovery {
			case "closed":
				h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return nil, nil }
				h.Poller.IsPROpenFn = func(string, int) bool { return false }
				_, err := h.DB.ExecContext(t.Context(), `CREATE TRIGGER fail_cleanup BEFORE DELETE ON ci_pr_review_attempts
					BEGIN SELECT RAISE(FAIL, 'cleanup unavailable'); END`)
				require.NoError(t, err)
				h.Poller.Poll(t.Context())
				assert.False(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
				panel, err := cistore.GetCIPanelByRunUUID(h.DB, failedPanel.PanelRunUUID)
				require.NoError(t, err)
				assert.Nil(panel.RetiredAt, "failed cleanup must roll back panel retirement")
				_, err = h.DB.ExecContext(t.Context(), `DROP TRIGGER fail_cleanup`)
				require.NoError(t, err)
			case "new head":
				pr.HeadRefOid = "head-b"
			case "retire without ownership lookup":
				pr.HeadRefOid = "head-b"
				pr.Author.Login = "mallory"
				h.Cfg.CI.AllowCodeowners = true
				h.Poller.CodeownersFn = func(context.Context, string, string) (map[string]struct{}, error) {
					return nil, errors.New("CODEOWNERS unavailable")
				}
				require.NoError(t, h.Poller.ReconcileRetryHealth(t.Context(), "acme/api", []cipoll.GhPR{pr}, h.Cfg, nil),
					"retiring an exhausted failure at an old head needs no ownership lookup")
				attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, "head-a")
				require.NoError(t, err)
				require.Nil(t, attempt)
				return
			case "skipped":
				h.Cfg.CI.SkipLabels = []string{"skip-review"}
				pr.Labels = []string{"skip-review"}
				if draft {
					h.Cfg.CI.SkipDrafts = true
					pr.Labels = nil
					pr.Draft = true
				}
				h.Poller.SetSkippedCheckFn = func(string, string, string) error {
					return errors.New("check publishing unavailable")
				}
				h.Poller.Poll(t.Context())
				assert.False(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy,
					"failed check publishing must retain the failure for the next poll")
				attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
				require.NoError(t, err)
				require.NotNil(t, attempt, "publication failure retains retry state")
				assert.Equal("done", attempt.State)
				skipped = h.CaptureSkippedChecks()
				h.Poller.SetCommitStatusFn = func(string, string, string, string) error {
					return errors.New("status publishing unavailable")
				}
				h.Poller.Poll(t.Context())
				assert.False(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy,
					"failed status publishing must retain the failure for the next poll")
				attempt, err = cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
				require.NoError(t, err)
				require.NotNil(t, attempt, "publication failure retains retry state")
				assert.Equal("done", attempt.State)
			}
			statuses := h.CaptureCommitStatuses()
			h.Poller.Poll(t.Context())
			assert.True(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy,
				"a failed review no longer needed by the PR must not hold health unhealthy")
			if recovery == "skipped" {
				attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
				require.NoError(t, err)
				assert.Nil(attempt, "successful publication removes the failed attempt")
				var finalStatus string
				require.NoError(t, h.DB.QueryRowContext(t.Context(), `SELECT final_status_state FROM ci_pr_panels WHERE id = ?`, failedPanel.ID).Scan(&finalStatus))
				assert.Empty(finalStatus, "obsolete panel status cannot overwrite the skip")
				assert.Contains(*skipped, jobtest.CapturedSkippedCheck{
					Repo: "acme/api", SHA: "head-a", Summary: reason,
				})
				assert.Contains(*statuses, jobtest.CapturedStatus{
					Repo: "acme/api", SHA: "head-a", State: "success", Desc: reason,
				})
			}

			// Reopen, unskip, or return to the same commit. The failed panel
			// must not suppress a fresh review of that commit.
			pr.HeadRefOid = "head-a"
			pr.Labels = nil
			pr.Draft = false
			h.Poller.IsPROpenFn = func(string, int) bool { return true }
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return []cipoll.GhPR{pr}, nil }
			h.Poller.Poll(t.Context())
			panel, err := cistore.GetActiveCIPanelByPRSHA(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
			require.NoError(t, err)
			require.NotEqual(t, failedPanel.PanelRunUUID, panel.PanelRunUUID)
			synthID = h.drivePanelOutcome(t, "acme/api", pr.Number, pr.HeadRefOid, "done")
			h.Poller.HandleReviewCompleted(jobtest.CiEvent(synthID, "review.completed"))
			assert.Len(*comments, 1, "the reopened review delivers output")
		})
	}
}

func TestHealthCIPollerEnqueueFailure(t *testing.T) {
	for _, draft := range []bool{false, true} {
		t.Run(fmt.Sprintf("draft %t", draft), func(t *testing.T) { testHealthCIPollerEnqueueFailure(t, draft) })
	}
}

func testHealthCIPollerEnqueueFailure(t *testing.T, draft bool) {
	t.Helper()
	for _, recovery := range []string{"retry", "new head", "reviewed head", "active", "done", "older done", "removed", "closed", "skipped", "disabled"} {
		if draft && recovery != "active" && recovery != "done" && recovery != "skipped" {
			continue
		}
		t.Run(recovery, func(t *testing.T) {
			h, server := newCIHealthHarness(t)
			h.stubProcessPRGit()
			h.Cfg.CI.Repos = []string{"acme/api"}
			h.Cfg.CI.Agents = []string{"test"}
			h.Cfg.CI.ReviewTypes = []string{"security"}
			pr := cipoll.GhPR{Number: 1, HeadRefOid: "head-a", BaseRefName: "main"}
			now := time.Now()
			created, err := cistore.ReserveReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid, now.Add(-time.Hour))
			require.NoError(t, err)
			require.True(t, created)
			// A stranded enqueue has no provider failure to recover from.
			_, err = cistore.RearmStuckReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid, now.Add(-time.Minute))
			require.NoError(t, err)
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) {
				return []cipoll.GhPR{pr}, nil
			}
			fetches := 0
			h.Poller.GitFetchFn = func(context.Context, string, []string) error {
				fetches++
				return errors.New("fetch failed")
			}

			// A deferred head skips the ordinary enqueue path before the retry sweep.
			require.NoError(t, h.Poller.ProcessPR(t.Context(), "acme/api", pr, h.Cfg))
			require.Zero(t, fetches)
			h.Poller.Poll(t.Context())
			health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
			assert.Equal(t, 1, fetches)
			assert.False(t, health.Healthy)
			assert.Contains(t, health.Components, storage.ComponentHealth{
				Name: "ci", Healthy: false, Message: "review failed for acme/api#1",
			})

			// Reconciliation defers the stranded attempt; skipping it during backoff
			// is not evidence that enqueueing has recovered.
			h.Poller.Poll(t.Context())
			assert.Equal(t, 1, fetches)
			assert.False(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)

			h.Poller.GitFetchFn = func(context.Context, string, []string) error { return nil }
			skipped := h.CaptureSkippedChecks()
			comments := h.CaptureComments()
			statuses := h.CaptureCommitStatuses()
			var completedPanel *cistore.CIPanel
			var completedReview *storage.Review
			switch recovery {
			case "new head":
				pr.HeadRefOid = "head-b"
			case "reviewed head":
				pr.HeadRefOid = "head-b"
				_, err := cistore.ReserveReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid, now)
				require.NoError(t, err)
				require.NoError(t, cistore.MarkReviewAttemptDone(h.DB, "acme/api", pr.Number, pr.HeadRefOid))
			case "active", "done":
				// The retry was committed, but its caller did not observe success.
				opts := storage.EnqueueOpts{RepoID: h.Repo.ID, GitRef: "base..head-a", Agent: "test"}
				created, members, synth, err := cistore.CreateCIPanelRun(h.DB, "acme/api", pr.Number, pr.HeadRefOid,
					[]storage.EnqueueOpts{opts}, opts)
				require.NoError(t, err)
				require.True(t, created)
				_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET state = 'pending', next_attempt_at = NULL`)
				require.NoError(t, err)
				if recovery == "done" {
					for _, member := range members {
						h.markJobDoneWithReview(t, member.ID, "test", "No issues found.")
						require.Equal(t, storage.JobStatusDone, h.jobStatus(t, member.ID))
					}
					h.completeSynthesisWithReview(t, synth.ID, "No issues found.")
					h.Poller.HandleReviewCompleted(jobtest.CiEvent(synth.ID, "review.completed"))
					require.Equal(t, storage.JobStatusDone, h.jobStatus(t, synth.ID), "completed fixture must finish synthesis")
					completedPanel, err = cistore.GetCIPanelByPRSHA(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
					require.NoError(t, err)
					require.NotNil(t, completedPanel.PostedAt, "review is delivered before applying the skip input")
					completedReview, err = h.DB.GetReviewByJobID(synth.ID)
					require.NoError(t, err)
					require.NotNil(t, completedReview)
					require.Len(t, *comments, 1)
					require.Equal(t, []jobtest.CapturedStatus{{Repo: "acme/api", SHA: pr.HeadRefOid, State: "success", Desc: "Review complete"}}, *statuses)
				}
				h.Cfg.CI.SkipLabels = []string{"skip-review"}
				pr.Labels = []string{"skip-review"}
				if draft {
					h.Cfg.CI.SkipDrafts = true
					pr.Labels = nil
					pr.Draft = true
				}
			case "closed":
				h.Poller.IsPROpenFn = func(string, int) bool { return false }
				h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return nil, nil }
			case "skipped":
				h.Cfg.CI.SkipLabels = []string{"skip-review"}
				pr.Labels = []string{"skip-review"}
				if draft {
					h.Cfg.CI.SkipDrafts = true
					pr.Labels = nil
					pr.Draft = true
				}
			case "disabled":
				h.Cfg.CI.Reviews = map[string][]string{"test": {}}
			case "older done", "removed":
				// A worker can finish or remove the failed attempt before the next
				// poll, after which the PR may already point at a newer commit.
				if recovery == "older done" {
					require.NoError(t, cistore.MarkReviewAttemptDone(h.DB, "acme/api", pr.Number, pr.HeadRefOid))
				} else {
					require.NoError(t, cistore.DeleteReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid))
				}
				pr.HeadRefOid = "head-b"
			}
			if recovery == "new head" || recovery == "reviewed head" {
				h.Poller.Poll(t.Context())
				assert.False(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy,
					"a newer review does not resolve the older attempt until it is removed")
			}
			if recovery == "retry" || recovery == "new head" || recovery == "reviewed head" || recovery == "disabled" {
				_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET next_attempt_at = datetime('now', '-1 minute')
					WHERE state = 'deferred'`)
				require.NoError(t, err)
			}
			h.Poller.Poll(t.Context())
			assert.True(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
			if recovery == "skipped" || recovery == "disabled" {
				h.Poller.Poll(t.Context())
				attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
				require.NoError(t, err)
				assert.Nil(t, attempt, "canceled attempts must not be re-armed")
			}
			if recovery == "active" || recovery == "done" {
				assert.True(t, h.hasPanel(t, "acme/api", pr.Number, pr.HeadRefOid))
				assert.Empty(t, *skipped, "skip inputs leave active and completed reviews unchanged")
				if recovery == "done" {
					panel, err := cistore.GetActiveCIPanelByPRSHA(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
					require.NoError(t, err)
					assert.Equal(t, completedPanel.ID, panel.ID)
					review, err := h.DB.GetReviewByJobID(completedReview.JobID)
					require.NoError(t, err)
					require.NotNil(t, review)
					assert.Equal(t, completedReview.ID, review.ID)
					assert.Len(t, *comments, 1, "polling must preserve the delivered review")
					assert.Equal(t, []jobtest.CapturedStatus{{Repo: "acme/api", SHA: pr.HeadRefOid, State: "success", Desc: "Review complete"}}, *statuses)
				}
			}
			if recovery == "retry" || recovery == "new head" {
				assert.True(t, h.hasPanel(t, "acme/api", pr.Number, pr.HeadRefOid))
			}
		})
	}
}

func TestHealthCIPollerStartRestoresRetryHealth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		h, server := newCIHealthHarness(t)
		h.Cfg.CI.Repos = []string{"acme/api"}
		h.Cfg.CI.PollInterval = "30s"
		pr := cipoll.GhPR{Number: 1, HeadRefOid: "head-a", BaseRefName: "main"}
		nextAt := time.Now().Add(time.Hour).Truncate(time.Second)
		for _, repo := range []string{"acme/api", "acme/unconfigured"} {
			_, err := cistore.ReserveReviewAttempt(h.DB, repo, pr.Number, pr.HeadRefOid, time.Now())
			require.NoError(t, err)
			require.NoError(t, cistore.DeferReviewAttempt(h.DB, repo, pr.Number, pr.HeadRefOid,
				"genuine", "review failed", nil, nextAt, true))
		}
		h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return []cipoll.GhPR{pr}, nil }
		// Start a fresh poller over persisted failures. Unlike transient failures,
		// genuine failures retain their backoff across startup.
		h.Poller.Running = false
		require.NoError(t, h.Poller.Start())
		defer h.Poller.Stop()
		synctest.Wait()

		health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		assert.False(health.Healthy)
		assert.Contains(health.Components, storage.ComponentHealth{
			Name: "ci", Healthy: false, Message: "review failed for acme/api#1",
		})
		require.Len(t, health.RecentErrors, 1, "only configured repositories contribute retry health")
		attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
		require.NoError(t, err)
		require.NotNil(t, attempt)
		assert.Equal("deferred", attempt.State)
		require.NotNil(t, attempt.NextAttemptAt)
		assert.WithinDuration(nextAt, *attempt.NextAttemptAt, 0, "hydration must not accelerate retries")

		time.Sleep(30 * time.Second)
		synctest.Wait()
		health = decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		assert.False(health.Healthy)
		assert.Len(health.RecentErrors, 1, "restoring the same failure must not duplicate error history")

		require.NoError(t, cistore.MarkReviewAttemptDone(h.DB, "acme/api", pr.Number, pr.HeadRefOid))
		time.Sleep(30 * time.Second)
		synctest.Wait()
		health = decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		assert.True(health.Healthy, "the unconfigured repository must not keep CI unhealthy")
		assert.Len(health.RecentErrors, 1, "recovery preserves error history")
	})
}

func TestHealthCIPollerRestartRecognizesRetryOutcome(t *testing.T) {
	for _, recovery := range []string{"active", "posted", "exhausted", "abandoned", "removed"} {
		t.Run(recovery, func(t *testing.T) {
			h, server := newCIHealthHarness(t)
			h.Cfg.CI.Repos = []string{"acme/api"}
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return nil, nil }
			_, err := cistore.ReserveReviewAttempt(h.DB, "acme/api", 1, "head-a", time.Now())
			require.NoError(t, err)
			require.NoError(t, cistore.DeferReviewAttempt(h.DB, "acme/api", 1, "head-a",
				"genuine", "review failed", nil, time.Now().Add(-time.Minute), true))
			switch recovery {
			case "active", "posted", "exhausted", "abandoned":
				claimed, _, _, err := cistore.ClaimDueReviewAttempt(h.DB, "acme/api", 1, "head-a", time.Now())
				require.NoError(t, err)
				require.True(t, claimed)
				// Successful re-enqueue retains the previous attempt's error fields.
				opts := storage.EnqueueOpts{RepoID: h.Repo.ID, GitRef: "base..head-a", Agent: "test"}
				created, _, _, err := cistore.CreateCIPanelRun(h.DB, "acme/api", 1, "head-a", []storage.EnqueueOpts{opts}, opts)
				require.NoError(t, err)
				require.True(t, created)
				if recovery != "active" {
					panel, err := cistore.GetActiveCIPanelByPRSHA(h.DB, "acme/api", 1, "head-a")
					require.NoError(t, err)
					outcome := cistore.PanelOutcomeReviewPosted
					switch recovery {
					case "exhausted":
						outcome = cistore.PanelOutcomeNoReviewPosted
					case "abandoned":
						outcome = cistore.PanelOutcomeAbandoned
					}
					require.NoError(t, cistore.MarkPanelPosted(h.DB, panel.ID, outcome, "", ""))
				}
			case "removed":
				require.NoError(t, cistore.DeleteReviewAttempt(h.DB, "acme/api", 1, "head-a"))
			}
			h.Poller.Poll(t.Context())
			health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
			if recovery == "posted" || recovery == "removed" {
				assert.True(t, health.Healthy)
				assert.Empty(t, health.RecentErrors, "recovered retries must not create fresh alerts")
			} else {
				assert.False(t, health.Healthy, "retry health must survive a restart until a review is delivered")
				assert.Len(t, health.RecentErrors, 1)
			}
		})
	}
}

func TestHealthCIPollerRetryErrorsBelongToHead(t *testing.T) {
	h, server := newCIHealthHarness(t)
	h.stubProcessPRGit()
	h.Cfg.CI.Repos = []string{"acme/api"}
	pr := cipoll.GhPR{Number: 1, HeadRefOid: "head-new", BaseRefName: "main"}
	// The current retry fails before the sweep removes the older attempt.
	for _, head := range []string{"head-new", "head-old"} {
		_, err := cistore.ReserveReviewAttempt(h.DB, "acme/api", pr.Number, head, time.Now())
		require.NoError(t, err)
		require.NoError(t, cistore.DeferReviewAttempt(h.DB, "acme/api", pr.Number, head,
			"transient", "provider unavailable", nil, time.Now().Add(-time.Minute), false))
	}
	h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return []cipoll.GhPR{pr}, nil }
	h.Poller.GitFetchFn = func(context.Context, string, []string) error { return errors.New("fetch unavailable") }
	h.Poller.Poll(t.Context())
	assert.False(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
	old, err := cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, "head-old")
	require.NoError(t, err)
	assert.Nil(t, old)
	current, err := cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, "pending", current.State)
}

func TestHealthCIPollerRetrySweepFailures(t *testing.T) {
	for _, failure := range []string{"list", "lookup", "missing refs", "claim", "delete stale", "delete skipped", "delete closed"} {
		t.Run(failure, func(t *testing.T) {
			h, server := newCIHealthHarness(t)
			h.stubProcessPRGit()
			h.Cfg.CI.Repos = []string{"acme/api"}
			h.Cfg.CI.Agents = []string{"test"}
			h.Cfg.CI.ReviewTypes = []string{"security"}
			pr := cipoll.GhPR{Number: 1, HeadRefOid: "head-a", BaseRefName: "main"}
			_, err := cistore.ReserveReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid, time.Now())
			require.NoError(t, err)
			require.NoError(t, cistore.DeferReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid,
				"transient", "provider unavailable", nil, time.Now().Add(-time.Minute), false))
			// The ordinary list can omit a PR; the retry sweep checks it directly.
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return nil, nil }
			target := cipoll.PanelPostTarget{Open: true, HeadSHA: pr.HeadRefOid, BaseRefName: pr.BaseRefName}
			var lookupErr error
			h.Poller.PrPostTargetFn = func(_ context.Context, repo string, number int) (cipoll.PanelPostTarget, error) {
				require.Equal(t, "acme/api", repo)
				require.Equal(t, pr.Number, number)
				return target, lookupErr
			}
			switch failure {
			case "list":
				_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET last_panel_run_uuid = 'invalid'`)
			case "lookup":
				lookupErr = errors.New("provider unavailable")
			case "missing refs":
				target.HeadSHA = ""
			case "claim":
				_, err = h.DB.ExecContext(t.Context(), `CREATE TRIGGER fail_retry BEFORE UPDATE ON ci_pr_review_attempts
					BEGIN SELECT RAISE(FAIL, 'claim unavailable'); END`)
			case "delete stale", "delete skipped", "delete closed":
				_, err = h.DB.ExecContext(t.Context(), `CREATE TRIGGER fail_retry BEFORE DELETE ON ci_pr_review_attempts
					BEGIN SELECT RAISE(FAIL, 'delete unavailable'); END`)
				switch failure {
				case "delete stale":
					target.HeadSHA = "head-b"
				case "delete skipped":
					h.Cfg.CI.SkipLabels = []string{"skip-review"}
					target.Labels = []string{"skip-review"}
				case "delete closed":
					target.Open = false
				}
			}
			require.NoError(t, err)
			h.Poller.Poll(t.Context())
			health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
			assert.False(t, health.Healthy)
			require.NotEmpty(t, health.RecentErrors)
			assert.Equal(t, "ci", health.RecentErrors[0].Component)

			// Repair the dependency, then let the real sweep enqueue or clean up.
			_, err = h.DB.ExecContext(t.Context(), `DROP TRIGGER IF EXISTS fail_retry`)
			require.NoError(t, err)
			_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET last_panel_run_uuid = ''`)
			require.NoError(t, err)
			lookupErr = nil
			if failure == "missing refs" {
				target.HeadSHA = pr.HeadRefOid
			}
			h.Poller.Poll(t.Context())
			if failure == "delete stale" || failure == "delete skipped" || failure == "delete closed" {
				assert.True(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
			} else {
				assert.False(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy,
					"a repaired sweep must still deliver the failed review")
				comments := h.CaptureComments()
				synthID := h.drivePanelOutcome(t, "acme/api", pr.Number, pr.HeadRefOid, "done")
				h.Poller.HandleReviewCompleted(jobtest.CiEvent(synthID, "review.completed"))
				require.Len(t, *comments, 1)
				h.Poller.Poll(t.Context())
				assert.True(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
			}
		})
	}
}

func TestHealthCIPollerCleanupNonPullRequestTarget(t *testing.T) {
	for _, tc := range []struct {
		name        string
		issueStatus int
		issueBody   string
		wantCleanup bool
	}{
		{"ordinary issue", http.StatusOK, `{"number":1,"state":"open"}`, true},
		{"actual pull request", http.StatusOK, `{"number":1,"state":"open","pull_request":{"url":"https://api.github.com/repos/acme/api/pulls/1"}}`, false},
		{"missing issue", http.StatusNotFound, `{"message":"Not Found"}`, false},
		{"inaccessible issue", http.StatusForbidden, `{"message":"Resource not accessible by integration"}`, false},
		{"issue lookup unavailable", http.StatusBadGateway, `{"message":"Unavailable"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assert := assert.New(t)
				h, server := newCIHealthHarness(t)
				h.Cfg.CI.Repos = []string{"acme/api"}
				panel, synth, members := h.seedBlockedPanelRun(t, "acme/api", 1, "head-a", "base..head-a",
					[]jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})
				require.NoError(t, cistore.MarkPanelRetired(h.DB, panel.ID, cistore.PanelRetireReasonCanceled))
				require.NoError(t, cistore.DeferReviewAttempt(h.DB, "acme/api", 1, "head-a",
					"genuine", "review failed", &panel.PanelRunUUID, time.Now().Add(time.Hour), true))
				api := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(http.MethodGet, r.Method, "cleanup must not publish to an issue")
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/api/v3/repos/acme/api/pulls/1":
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprint(w, `{"message":"Not Found"}`)
					case "/api/v3/repos/acme/api/issues/1":
						w.WriteHeader(tc.issueStatus)
						fmt.Fprint(w, tc.issueBody)
					default:
						http.NotFound(w, r)
					}
				}))
				transport := http.DefaultTransport
				http.DefaultTransport = api.Client().Transport
				defer func() { http.DefaultTransport = transport }()
				h.Poller.GithubAPIURL = api.URL + "/api/v3"
				h.Poller.PrPostTargetFn = nil
				h.Poller.IsPROpenFn = nil
				h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return nil, nil }
				for range 2 {
					h.Poller.Poll(t.Context())
					assert.Equal(tc.wantCleanup, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
				}
				attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", 1, "head-a")
				require.NoError(t, err)
				panel, panelErr := cistore.GetCIPanelByPRSHA(h.DB, "acme/api", 1, "head-a")
				if tc.wantCleanup {
					assert.Nil(attempt, "confirmed issue must no longer reserve a review attempt")
					require.NoError(t, panelErr)
					assert.NotNil(panel.RetiredAt)
					assert.Equal(storage.JobStatusCanceled, h.jobStatus(t, synth.ID))
					assert.Equal(storage.JobStatusCanceled, h.jobStatus(t, members[0].ID))
				} else {
					assert.NotNil(attempt, "ambiguous access failure must retain the attempt")
					require.NoError(t, panelErr)
					assert.Equal(storage.JobStatusQueued, h.jobStatus(t, synth.ID))
					assert.Equal(storage.JobStatusQueued, h.jobStatus(t, members[0].ID))
				}
			})
		})
	}
}

func TestHealthCIPollerClosedPRCleanupFailure(t *testing.T) {
	for _, failure := range []string{"lookup", "parent cancellation", "member cancellation", "mapping retirement", "attempt deletion"} {
		t.Run(failure, func(t *testing.T) {
			assert := assert.New(t)
			h, server := newCIHealthHarness(t)
			h.Cfg.CI.Repos = []string{"acme/api"}
			_, synth, members := h.seedBlockedPanelRun(t, "acme/api", 1, "head-a", "base..head-a",
				[]jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return nil, nil }
			h.Poller.IsPROpenFn = func(string, int) bool { return false }
			var lookupErr error
			h.Poller.PrPostTargetFn = func(context.Context, string, int) (cipoll.PanelPostTarget, error) {
				return cipoll.PanelPostTarget{Open: false}, lookupErr
			}
			// Workers can emit cancellation before the rest of the sweep finishes.
			// The synthesis event removes its attempt, so cleanup must remain
			// discoverable through the panel mapping if a later operation fails.
			h.Poller.JobCancelFn = func(id int64) {
				h.Poller.HandleReviewCanceled(daemonapi.Event{Type: "review.canceled", JobID: id})
			}
			var trigger string
			switch failure {
			case "lookup":
				lookupErr = errors.New("provider unavailable")
			case "parent cancellation":
				trigger = `CREATE TRIGGER fail_cleanup BEFORE UPDATE OF status ON review_jobs
					WHEN OLD.panel_role = 'synthesis' AND NEW.status = 'canceled'
					BEGIN SELECT RAISE(FAIL, 'cancel unavailable'); END`
			case "member cancellation":
				trigger = `CREATE TRIGGER fail_cleanup BEFORE UPDATE OF status ON review_jobs
					WHEN OLD.panel_role = 'member' AND NEW.status = 'canceled'
					BEGIN SELECT RAISE(FAIL, 'cancel unavailable'); END`
			case "mapping retirement":
				trigger = `CREATE TRIGGER fail_cleanup BEFORE UPDATE OF retired_at ON ci_pr_panels
					BEGIN SELECT RAISE(FAIL, 'retire unavailable'); END`
			case "attempt deletion":
				trigger = `CREATE TRIGGER fail_cleanup BEFORE DELETE ON ci_pr_review_attempts
					BEGIN SELECT RAISE(FAIL, 'delete unavailable'); END`
			}
			if trigger != "" {
				_, err := h.DB.ExecContext(t.Context(), trigger)
				require.NoError(t, err)
			}
			for range 2 {
				h.Poller.Poll(t.Context())
				health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
				assert.False(health.Healthy, "an unrelated successful sweep must not clear the failure")
				assert.Contains(health.Components, storage.ComponentHealth{
					Name: "ci", Healthy: false, Message: "polling failed for acme/api",
				})
			}
			if failure == "lookup" || failure == "parent cancellation" {
				assert.Equal(storage.JobStatusQueued, h.jobStatus(t, synth.ID))
			}
			if failure == "lookup" || failure == "parent cancellation" || failure == "member cancellation" {
				assert.Equal(storage.JobStatusQueued, h.jobStatus(t, members[0].ID))
			}
			if failure == "member cancellation" {
				attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", 1, "head-a")
				require.NoError(t, err)
				assert.Nil(attempt, "the cancellation event has removed the attempt")
				panel, err := cistore.GetCIPanelByPRSHA(h.DB, "acme/api", 1, "head-a")
				require.NoError(t, err, "unfinished cleanup must retain its mapping")
				assert.NotNil(panel.RetiredAt, "the canceled run must not post")
			}
			_, err := h.DB.ExecContext(t.Context(), `DROP TRIGGER IF EXISTS fail_cleanup`)
			require.NoError(t, err)
			lookupErr = nil
			h.Poller.Poll(t.Context())
			assert.True(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
			assert.Equal(storage.JobStatusCanceled, h.jobStatus(t, synth.ID))
			assert.Equal(storage.JobStatusCanceled, h.jobStatus(t, members[0].ID))
			panel, err := cistore.GetCIPanelByPRSHA(h.DB, "acme/api", 1, "head-a")
			require.NoError(t, err)
			assert.NotNil(panel.RetiredAt)
			attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", 1, "head-a")
			require.NoError(t, err)
			assert.Nil(attempt)
		})
	}
}

func TestHealthCIPollerSupersededCleanupFailure(t *testing.T) {
	for _, failure := range []string{"parent cancellation", "member cancellation", "attempt deletion"} {
		t.Run(failure, func(t *testing.T) {
			assert := assert.New(t)
			h, server := newCIHealthHarness(t)
			h.stubProcessPRGit()
			h.Cfg.CI.Repos = []string{"acme/api"}
			oldPanel, oldSynth, oldMembers := h.seedBlockedPanelRun(t, "acme/api", 1, "head-old", "base..head-old",
				[]jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})
			pr := cipoll.GhPR{Number: 1, HeadRefOid: "head-new", BaseRefName: "main"}
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return []cipoll.GhPR{pr}, nil }
			h.Poller.JobCancelFn = func(id int64) {
				h.Poller.HandleReviewCanceled(daemonapi.Event{Type: "review.canceled", JobID: id})
			}
			var trigger string
			switch failure {
			case "parent cancellation":
				trigger = `CREATE TRIGGER fail_supersede BEFORE UPDATE OF status ON review_jobs
					WHEN OLD.panel_role = 'synthesis' AND NEW.status = 'canceled'
					BEGIN SELECT RAISE(FAIL, 'cancel unavailable'); END`
			case "member cancellation":
				trigger = `CREATE TRIGGER fail_supersede BEFORE UPDATE OF status ON review_jobs
					WHEN OLD.panel_role = 'member' AND NEW.status = 'canceled'
					BEGIN SELECT RAISE(FAIL, 'cancel unavailable'); END`
			case "attempt deletion":
				trigger = `CREATE TRIGGER fail_supersede BEFORE DELETE ON ci_pr_review_attempts
					BEGIN SELECT RAISE(FAIL, 'delete unavailable'); END`
			}
			_, err := h.DB.ExecContext(t.Context(), trigger)
			require.NoError(t, err)
			require.Error(t, h.Poller.ProcessPR(t.Context(), "acme/api", pr, h.Cfg))

			// A replacement may already have been queued by another poller. Its
			// deduplication gate must not hide unfinished cleanup of the old run.
			_, newSynth, newMembers := h.seedBlockedPanelRun(t, "acme/api", 1, pr.HeadRefOid, "base..head-new",
				[]jobtest.JobSpec{{Agent: "test", ReviewType: "review"}})
			for range 2 {
				h.Poller.Poll(t.Context())
				assert.False(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
			}
			if failure == "parent cancellation" {
				assert.Equal(storage.JobStatusQueued, h.jobStatus(t, oldSynth.ID))
				assert.True(h.synthBlocked(t, oldSynth.PanelRunUUID), "failed parent cancellation must not release synthesis")
			}
			if failure != "attempt deletion" {
				assert.Equal(storage.JobStatusQueued, h.jobStatus(t, oldMembers[0].ID))
			}
			assert.True(h.panelRetiredAt(t, oldPanel.ID), "unfinished cleanup must remain non-postable")

			_, err = h.DB.ExecContext(t.Context(), `DROP TRIGGER fail_supersede`)
			require.NoError(t, err)
			h.Poller.Poll(t.Context())
			assert.True(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
			assert.Equal(storage.JobStatusCanceled, h.jobStatus(t, oldSynth.ID))
			assert.Equal(storage.JobStatusCanceled, h.jobStatus(t, oldMembers[0].ID))
			assert.Equal(storage.JobStatusQueued, h.jobStatus(t, newSynth.ID))
			assert.Equal(storage.JobStatusQueued, h.jobStatus(t, newMembers[0].ID))
			attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", 1, "head-old")
			require.NoError(t, err)
			assert.Nil(attempt)
			panel, err := cistore.GetCIPanelByPRSHA(h.DB, "acme/api", 1, "head-old")
			require.NoError(t, err)
			assert.Equal(oldPanel.CreatedAt, panel.CreatedAt, "cleanup retains the throttle clock")
		})
	}
}

func TestHealthCIPollerRetiredCurrentRetryKeepsBackoff(t *testing.T) {
	h, server := newCIHealthHarness(t)
	h.Cfg.CI.Repos = []string{"acme/api"}
	pr := cipoll.GhPR{Number: 1, HeadRefOid: "head-a", BaseRefName: "main"}
	panel, synth, _ := h.seedBlockedPanelRun(t, "acme/api", pr.Number, pr.HeadRefOid, "base..head-a",
		[]jobtest.JobSpec{{Agent: "test", ReviewType: "review", Status: "failed", Error: "provider unavailable"}})
	h.markJobFailed(t, synth.ID, "provider unavailable")
	require.NoError(t, cistore.MarkPanelRetired(h.DB, panel.ID, cistore.PanelRetireReasonCanceled))
	nextAt := time.Now().Add(time.Hour).Truncate(time.Second)
	require.NoError(t, cistore.DeferReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid,
		"transient", "provider unavailable", &panel.PanelRunUUID, nextAt, false))
	h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return []cipoll.GhPR{pr}, nil }
	h.Poller.Poll(t.Context())
	assert.False(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
	attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.Equal(t, "deferred", attempt.State)
	require.NotNil(t, attempt.NextAttemptAt)
	assert.WithinDuration(t, nextAt, *attempt.NextAttemptAt, 0, "current-head backoff must survive retired-panel cleanup")
}

func TestHealthCIPollerStuckAttemptFailure(t *testing.T) {
	for _, failure := range []string{"list", "rearm"} {
		t.Run(failure, func(t *testing.T) {
			assert := assert.New(t)
			h, server := newCIHealthHarness(t)
			h.Cfg.CI.Repos = []string{"acme/api"}
			pr := cipoll.GhPR{Number: 1, HeadRefOid: "head-a", BaseRefName: "main"}
			_, err := cistore.ReserveReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid, time.Now())
			require.NoError(t, err)
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) { return nil, nil }
			switch failure {
			case "list":
				_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET last_panel_run_uuid = 'invalid'`)
			case "rearm":
				_, err = h.DB.ExecContext(t.Context(), `CREATE TRIGGER fail_rearm BEFORE UPDATE ON ci_pr_review_attempts
					BEGIN SELECT RAISE(FAIL, 'rearm unavailable'); END`)
			}
			require.NoError(t, err)
			for range 2 {
				h.Poller.Poll(t.Context())
				assert.False(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
				var state string
				require.NoError(t, h.DB.QueryRowContext(t.Context(), `SELECT state FROM ci_pr_review_attempts`).Scan(&state))
				assert.Equal("pending", state, "failed reconciliation must not change an indeterminate attempt")
			}
			_, err = h.DB.ExecContext(t.Context(), `DROP TRIGGER IF EXISTS fail_rearm`)
			require.NoError(t, err)
			_, err = h.DB.ExecContext(t.Context(), `UPDATE ci_pr_review_attempts SET last_panel_run_uuid = ''`)
			require.NoError(t, err)
			h.Poller.Poll(t.Context())
			assert.True(decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
			attempt, err := cistore.GetReviewAttempt(h.DB, "acme/api", pr.Number, pr.HeadRefOid)
			require.NoError(t, err)
			require.NotNil(t, attempt)
			assert.Equal("deferred", attempt.State)
			assert.NotNil(attempt.NextAttemptAt)
		})
	}
}

func TestHealthCIPollerDiscoveryFailureAndRecovery(t *testing.T) {
	for _, discovery := range []string{"wildcard", "canonical name"} {
		t.Run(discovery, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, server := newCIHealthHarness(t)
				discoveryErr := errors.New("provider unavailable")
				h.Cfg.CI.Repos = []string{"acme/api"}
				if discovery == "wildcard" {
					h.Cfg.CI.Repos = append(h.Cfg.CI.Repos, "acme/*")
					h.Poller.RepoResolver.ListReposFn = func(context.Context, string, string) ([]string, error) {
						if discoveryErr != nil {
							return nil, discoveryErr
						}
						return []string{"acme/api"}, nil
					}
				} else {
					h.Poller.RepoResolver.CanonicalRepoFn = func(context.Context, string, string) (string, error) {
						if discoveryErr != nil {
							return "", discoveryErr
						}
						return "acme/api", nil
					}
				}
				var visited []string
				h.Poller.ListOpenPRsFn = func(_ context.Context, repo string) ([]cipoll.GhPR, error) {
					visited = append(visited, repo)
					return nil, nil
				}

				h.Poller.Poll(t.Context())
				health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
				assert.False(t, health.Healthy)
				assert.Contains(t, health.Components, storage.ComponentHealth{
					Name: "ci", Healthy: false, Message: "repository discovery failed",
				})
				assert.Equal(t, []string{"acme/api"}, visited, "fallback repositories still poll")

				discoveryErr = nil
				time.Sleep(15 * time.Minute)
				h.Poller.Poll(t.Context())
				health = decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
				assert.True(t, health.Healthy)
			})
		})
	}
}

func TestHealthCIPollerRemovedRepository(t *testing.T) {
	h, server := newCIHealthHarness(t)
	h.Cfg.CI.Repos = []string{"acme/api"}
	h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) {
		return nil, errors.New("provider unavailable")
	}
	h.Poller.Poll(t.Context())
	assert.False(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)

	h.Cfg.CI.Repos = nil
	h.Poller.Poll(t.Context())
	assert.True(t, decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet)).Healthy)
}

func TestHealthCIPollerStopped(t *testing.T) {
	server := setupTestServer(t)
	cfg := config.DefaultConfig()
	cfg.CI.Enabled = true
	p := cipoll.NewCIPoller(server.db, daemontest.NewStaticConfig(cfg), nil)
	server.SetCIPoller(p)
	require.NoError(t, p.Start())
	p.Stop()

	health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
	assert.False(t, health.Healthy)
	assert.Contains(t, health.Components, storage.ComponentHealth{
		Name: "ci", Healthy: false, Message: "not running",
	})
}

// A fork force-push can leave GitHub's refs/pull/<N>/head on the old commit
// while the API reports the new one. The poller must review the API head.
func TestHealthCIPollerForkHeadWithStalePullRef(t *testing.T) {
	for _, tc := range []struct {
		name          string
		headPublished bool
	}{
		{name: "head fetchable by SHA", headPublished: true},
		{name: "head unavailable", headPublished: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			h, server := newCIHealthHarness(t)
			h.Cfg.CI.Repos = []string{"acme/api"}
			h.Cfg.CI.Agents = []string{"test"}
			h.Cfg.CI.ReviewTypes = []string{"security"}
			h.Poller.AgentResolverFn = func(name string) (string, error) { return name, nil }

			upstream := testutil.NewBareTestRepo(t)
			fork := testutil.NewBareTestRepo(t)
			dev := testutil.NewTestRepoWithCommit(t)
			base := dev.HeadSHA()
			dev.Run("push", "--quiet", upstream.Root, "HEAD:refs/heads/main")
			dev.Run("push", "--quiet", fork.Root, "HEAD:refs/heads/main")
			dev.CheckoutNewBranch("feature")
			oldHead := dev.CommitFile("feature.txt", "first try\n", "feature: first try")
			dev.Run("push", "--quiet", fork.Root, "HEAD:refs/heads/feature")
			dev.Run("push", "--quiet", upstream.Root, "HEAD:refs/pull/7/head")
			dev.CheckoutNewBranch("rewrite", base)
			newHead := dev.CommitFile("feature.txt", "second try\n", "feature: second try")
			if tc.headPublished {
				dev.Run("push", "--quiet", "--force", fork.Root, "HEAD:refs/heads/feature")
			}
			// GitHub serves fork objects from the upstream repository, but the
			// pull ref still names the commit from before the force-push.
			require.NoError(t, os.WriteFile(
				filepath.Join(upstream.Root, "objects", "info", "alternates"),
				[]byte(filepath.Join(fork.Root, "objects")+"\n"), 0o644))
			require.NoError(t, os.Remove(filepath.Join(h.RepoPath, ".git"))) // clone needs an empty folder
			dev.Run("clone", "--quiet", "--no-local", upstream.Root, h.RepoPath)
			require.Equal(t, oldHead,
				strings.Fields(dev.Run("ls-remote", upstream.Root, "refs/pull/7/head"))[0])

			pr := cipoll.GhPR{Number: 7, HeadRefOid: newHead, HeadRefName: "feature", BaseRefName: "main"}
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) {
				return []cipoll.GhPR{pr}, nil
			}

			for range 2 {
				h.Poller.Poll(t.Context())
			}
			health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))

			if tc.headPublished {
				assert.True(health.Healthy)
				panel, err := cistore.GetCIPanelByPRSHA(h.DB, "acme/api", pr.Number, newHead)
				require.NoError(t, err)
				members, err := h.DB.GetPanelMembers(panel.PanelRunUUID)
				require.NoError(t, err)
				require.NotEmpty(t, members)
				for _, m := range members {
					assert.Equal(base+".."+newHead, m.GitRef)
				}
				return
			}

			// The missing head fails its PR, not the repository, and stays
			// failed across polls until the commit can be fetched.
			assert.False(health.Healthy)
			assert.Contains(health.Components, storage.ComponentHealth{
				Name: "ci", Healthy: false, Message: "review failed for acme/api#7",
			})
			err := h.Poller.ProcessPR(t.Context(), "acme/api", pr, h.Cfg)
			assert.ErrorContains(err, "PR #7 head commit "+newHead+" is not available locally")
		})
	}
}
