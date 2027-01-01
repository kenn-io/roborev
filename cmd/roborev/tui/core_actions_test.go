package tui

import (
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/tui/splitlayout"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/telemetry"
)

type coreActionReviewVisitFixture struct {
	m         model
	transport *screenRecordingTransport
}

func newCoreActionReviewVisitFixture(t *testing.T) *coreActionReviewVisitFixture {
	t.Helper()
	f := &coreActionReviewVisitFixture{m: splitModel(), transport: &screenRecordingTransport{}}
	f.m.endpoint = testEndpointFromURL("http://127.0.0.1:7373")
	f.m.client = &http.Client{Transport: f.transport}
	f.m.api = newDaemonAPI(f.m.endpoint, f.m.client)
	return f
}

func (f *coreActionReviewVisitFixture) update(msg tea.Msg) {
	updateScreenTestModel(&f.m, msg)
}

func (f *coreActionReviewVisitFixture) review() reviewMsg {
	review := splitTestReview()
	review.JobID, review.Job.ID, review.Job.JobType = f.m.selectedJobID, f.m.selectedJobID, storage.JobTypeReview
	return reviewMsg{review: review, jobID: f.m.selectedJobID, follow: true, gen: f.m.detailFollowGen, fetchSeq: f.m.reviewFetchSeq, attempt: f.m.jobAttemptGen[f.m.selectedJobID]}
}

//nolint:paralleltest // telemetry environment variables
func TestCoreActionReviewVisits(t *testing.T) {
	enableTelemetryEnv(t)
	f := newCoreActionReviewVisitFixture(t)
	f.update(f.review())
	f.update(displayTickMsg{})
	assert.Empty(t, f.transport.events)
	f.m.currentReview = nil
	f.update(tea.KeyPressMsg{Code: '0'})
	f.m.selectedJobID = 43
	f.update(f.review())
	assert.Empty(t, f.transport.events)
	f.m.layout, f.m.currentView = splitlayout.Stacked, viewReview
	f.update(tea.KeyPressMsg{Code: 'q'})
	require.Len(t, f.transport.events, 1)
}

//nolint:paralleltest // telemetry environment variables
func TestCoreActionReviewDeliveryRetriesOnInput(t *testing.T) {
	enableTelemetryEnv(t)
	f := newCoreActionReviewVisitFixture(t)
	f.update(f.review())
	f.transport.fail = true
	for range 2 {
		f.update(tea.KeyPressMsg{Code: '0'})
	}
	require.Len(t, f.transport.events, 2)
	f.transport.fail = false
	f.update(displayTickMsg{})
	require.Len(t, f.transport.events, 2)
	f.update(tea.KeyPressMsg{Code: '0'})
	assert.Equal(t, []string{"review_viewed", "review_viewed", "review_viewed"}, f.transport.events)
}

//nolint:paralleltest // telemetry environment variables
func TestCoreActionReviewInFlightAndNextUTCDay(t *testing.T) {
	enableTelemetryEnv(t)
	synctest.Test(t, func(t *testing.T) {
		f := newCoreActionReviewVisitFixture(t)
		f.update(f.review())
		f.transport.status = "queued"
		// Hold delivery while later input exercises the in-flight gate.
		result, cmd := f.m.Update(tea.KeyPressMsg{Code: '0'})
		f.m = result.(model)
		f.update(tea.KeyPressMsg{Code: '0'})
		for _, msg := range collectMsgs(cmd) {
			f.update(msg)
		}
		f.update(tea.KeyPressMsg{Code: '0'})
		require.Equal(t, []string{"review_viewed"}, f.transport.events)
		time.Sleep(24 * time.Hour)
		f.update(displayTickMsg{})
		require.Len(t, f.transport.events, 1)
		f.update(tea.KeyPressMsg{Code: '0'})
		assert.Equal(t, []string{"review_viewed", "review_viewed"}, f.transport.events)
	})
}

//nolint:paralleltest // telemetry environment variables
func TestCoreActionReviewReconnectResumesReports(t *testing.T) {
	enableTelemetryEnv(t)
	f := newCoreActionReviewVisitFixture(t)
	f.update(f.review())
	f.transport.status = "disabled"
	f.update(tea.KeyPressMsg{Code: '0'})
	require.Equal(t, []string{"review_viewed"}, f.transport.events)
	f.update(reconnectMsg{err: errors.New("no daemon found")})
	f.update(tea.KeyPressMsg{Code: '0'})
	require.Len(t, f.transport.events, 1)
	f.update(reconnectMsg{endpoint: f.m.endpoint})
	f.transport.status = "queued"
	require.Len(t, f.transport.events, 1)
	f.update(tea.KeyPressMsg{Code: '0'})
	require.Equal(t, []string{"review_viewed", "review_viewed"}, f.transport.events)
	f.update(tea.KeyPressMsg{Code: '0'})
	assert.Len(t, f.transport.events, 2)
}

//nolint:paralleltest // telemetry environment variables
func TestCoreActionOpenedReviewCountsOnNextInput(t *testing.T) {
	enableTelemetryEnv(t)
	f := newCoreActionReviewVisitFixture(t)
	f.m.layout = splitlayout.Stacked
	f.m.currentView = viewQueue
	f.update(tea.KeyPressMsg{Code: tea.KeyEnter})
	response := f.review()
	response.follow, response.dispatchedFrom = false, viewQueue
	f.update(response)
	require.Equal(t, viewReview, f.m.currentView)
	assert.Empty(t, f.transport.events, "opening and loading are not a read")
	f.update(tea.KeyPressMsg{Code: 'j'})
	assert.Len(t, f.transport.events, 1)
}

//nolint:paralleltest // telemetry environment variables
func TestCoreActionExplicitClose(t *testing.T) {
	enableTelemetryEnv(t)
	for _, tc := range []struct {
		name   string
		result closedResultMsg
		count  int
	}{
		{name: "queue key", result: closedResultMsg{newState: true, fromKey: true}, count: 1},
		{name: "key", result: closedResultMsg{newState: true, fromKey: true}, count: 1},
		{name: "control socket", result: closedResultMsg{newState: true}},
		{name: "reopen", result: closedResultMsg{fromKey: true}},
		{name: "failure", result: closedResultMsg{newState: true, fromKey: true, err: errors.New("failed")}, count: 1},
		{name: "reopen failure", result: closedResultMsg{fromKey: true, err: errors.New("failed")}, count: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoreActionReviewVisitFixture(t)
			if tc.result.err != nil {
				tc.result.jobID, tc.result.seq = 42, 1
				f.m.pendingClosed[42] = pendingState{seq: 1}
				f.update(tc.result)
			} else {
				var result tea.Model
				var cmd tea.Cmd
				if tc.name == "control socket" {
					f.m.jobs = []storage.ReviewJob{makeJob(42, withClosed(new(false)))}
					updated, response, next := f.m.handleCtrlCloseReview([]byte(`{"job_id":42,"closed":true}`))
					require.True(t, response.OK)
					result, cmd = updated, next
				} else {
					f.m.currentReview = f.review().review
					f.m.currentReview.Closed = !tc.result.newState
					f.m.currentView = viewReview
					if tc.name == "queue key" {
						f.m.jobs = []storage.ReviewJob{makeJob(42, withClosed(new(false)))}
						f.m.selectedIdx, f.m.selectedJobID = 0, 42
						f.m.currentView = viewQueue
					}
					result, cmd = f.m.handleCloseKey()
				}
				f.m = result.(model)
				for _, msg := range collectMsgs(cmd) {
					f.update(msg)
				}
			}
			require.Len(t, f.transport.events, tc.count)
			if tc.count > 0 {
				if tc.result.err != nil {
					assert.Equal(t, "error_shown", f.transport.events[0])
					assert.Equal(t, "review_closed", f.transport.kinds[0])
				} else {
					assert.Equal(t, "review_closed", f.transport.events[0])
				}
			}
		})
	}
}

func TestRerunShowsProblemDetail(t *testing.T) {
	t.Parallel()
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"detail":"no local checkout"}`))
	})
	result := m.rerunJob(rerunSnapshot{jobID: 1})().(rerunResultMsg)
	require.EqualError(t, result.err, "no local checkout")
	updated, _ := m.Update(result)
	assert.Equal(t, "no local checkout", updated.(model).flashMessage)
}

//nolint:paralleltest // telemetry environment variables
func TestCoreActionUnreadReviews(t *testing.T) {
	enableTelemetryEnv(t)
	for _, outcome := range []string{"load failed", "quit: ctrl+c", "quit: ctrl+d"} {
		t.Run(outcome, func(t *testing.T) {
			f := newCoreActionReviewVisitFixture(t)
			response := f.review()
			switch outcome {
			case "load failed":
				f.update(tea.KeyPressMsg{Code: '0'})
				f.update(reviewErrMsg{jobID: response.jobID, gen: response.gen, fetchSeq: response.fetchSeq, attempt: response.attempt, err: errors.New("load failed")})
				f.update(tea.KeyPressMsg{Code: '0'})
			case "quit: ctrl+c":
				f.update(response)
				f.update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
			case "quit: ctrl+d":
				f.update(response)
				f.update(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl})
			}
			assert.Empty(t, f.transport.events)
		})
	}
}

//nolint:paralleltest // telemetry environment variables
func TestCoreActionReviewOpenFailure(t *testing.T) {
	enableTelemetryEnv(t)
	for _, mode := range []string{"ordinary", "follow"} {
		t.Run(mode, func(t *testing.T) {
			f := newCoreActionReviewVisitFixture(t)
			response := f.review()
			f.m.pendingReviewOpenJobID = response.jobID
			f.m.pendingReviewOpenOrigin = f.m.currentView
			msg := reviewErrMsg{
				jobID: response.jobID, gen: response.gen, fetchSeq: response.fetchSeq,
				attempt: response.attempt, err: errors.New("load failed"),
			}
			if mode != "ordinary" {
				f.m.pendingReviewOpenRetried = true
				f.update(reviewFollowErrMsg(msg))
			} else {
				f.update(msg)
			}
			assert.Equal(t, []string{"error_shown"}, f.transport.events)
			assert.Equal(t, []string{"review_viewed"}, f.transport.kinds)
		})
	}
}

//nolint:paralleltest // telemetry environment variables
func TestCoreActionSplitPaneLoadFailureReportsOncePerSelection(t *testing.T) {
	enableTelemetryEnv(t)
	f := newCoreActionReviewVisitFixture(t)
	fail := func() {
		response := f.review()
		f.update(reviewFollowErrMsg{
			jobID: response.jobID, gen: response.gen, fetchSeq: response.fetchSeq,
			attempt: response.attempt, err: errors.New("load failed"),
		})
	}
	f.update(f.review())
	fail()
	assert.Empty(t, f.transport.events, "the loaded review covers the error")
	f.m.currentReview = nil
	f.m.currentView = viewHelp
	fail()
	assert.Empty(t, f.transport.events, "the help screen covers the pane")
	f.m.currentView = viewQueue
	f.update(screenDeliveryMsg{}) // Any message runs the visibility check.
	assert.Equal(t, []string{"error_shown"}, f.transport.events)
	fail() // A background retry shows the same failure.
	assert.Equal(t, []string{"error_shown"}, f.transport.events)
	f.m, _ = f.m.scheduleDetailFollow()
	fail()
	assert.Equal(t, []string{"error_shown", "error_shown"}, f.transport.events)
	assert.Equal(t, []string{"review_viewed", "review_viewed"}, f.transport.kinds)
}

//nolint:paralleltest // telemetry environment variables
func TestCoreActionFlashErrorReportsWhenSeen(t *testing.T) {
	enableTelemetryEnv(t)
	f := newCoreActionReviewVisitFixture(t)
	fail := func() {
		f.m.setFlash("rerun failed", 3*time.Second, viewReview)
		f.m.markFlashError(telemetry.EventReviewViewed, 42)
	}
	f.m.layout = splitlayout.Stacked
	f.m.currentView = viewQueue
	fail()
	f.update(screenDeliveryMsg{})
	assert.Empty(t, f.transport.events, "the review flash is not on the queue screen")
	f.m.currentReview = splitTestReview()
	f.m.currentView = viewReview
	f.update(screenDeliveryMsg{})
	f.update(screenDeliveryMsg{})
	assert.Equal(t, []string{"error_shown"}, f.transport.events)

	f.m.currentView = viewQueue
	fail()
	f.m.flashExpiresAt = time.Now().Add(-time.Second)
	f.m.currentView = viewReview
	f.update(screenDeliveryMsg{})
	assert.Len(t, f.transport.events, 1, "an expired flash was never seen")
}
