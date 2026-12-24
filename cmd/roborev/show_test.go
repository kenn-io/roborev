package main

// Tests for the show command

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/storage"
)

// A job without a review reports why, so a caller can tell whether to keep
// waiting. A missing job ID stays distinguishable from a job without a review.
func TestShowJobWithoutReviewReportsState(t *testing.T) {
	waitHint := "wait for the review: roborev job wait --job 42"
	for _, tc := range []struct {
		name        string
		jobs        []storage.ReviewJob
		wantMessage string
		wantHint    string
	}{
		{name: "queued", jobs: []storage.ReviewJob{{ID: 42, Status: storage.JobStatusQueued}}, wantMessage: "job 42 has no review yet: it is queued", wantHint: waitHint},
		{name: "running", jobs: []storage.ReviewJob{{ID: 42, Status: storage.JobStatusRunning}}, wantMessage: "job 42 has no review yet: it is running", wantHint: waitHint},
		{name: "canceled", jobs: []storage.ReviewJob{{ID: 42, Status: storage.JobStatusCanceled}}, wantMessage: "job 42 has no review: it was canceled", wantHint: "run 'roborev job show --help' for usage and examples"},
		{name: "failed", jobs: []storage.ReviewJob{{ID: 42, Status: storage.JobStatusFailed, Error: "agent exited with status 2"}}, wantMessage: "job 42 has no review: it failed: agent exited with status 2", wantHint: "run 'roborev job show --help' for usage and examples"},
		{name: "failed without reason", jobs: []storage.ReviewJob{{ID: 42, Status: storage.JobStatusFailed}}, wantMessage: "job 42 has no review: it failed", wantHint: "run 'roborev job show --help' for usage and examples"},
		{name: "missing", jobs: []storage.ReviewJob{}, wantMessage: "job 42 not found", wantHint: "run 'roborev job show --help' for usage and examples"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			clitest.IsolateCLIErrorGlobals(t)
			clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/review":
					http.Error(w, "not found", http.StatusNotFound)
				case "/api/jobs":
					assert.Equal("42", r.URL.Query().Get("id"))
					clitest.WriteJobs(w, tc.jobs)
				default:
					http.Error(w, "unexpected path: "+r.URL.Path, http.StatusBadRequest)
				}
			}))

			code, stdout, stderr := executeCLISearch("job", "show", "--job", "42")
			assert.Equal(1, code)
			assert.Empty(stdout)
			assert.Equal("Error: "+tc.wantMessage+"\nhint: "+tc.wantHint+"\n", stderr)

			code, stdout, stderr = executeCLISearch("job", "show", "--job", "42", "--json")
			assert.Equal(1, code)
			assert.Empty(stdout)
			var envelope struct {
				Error struct {
					Code     string `json:"code"`
					Message  string `json:"message"`
					Hint     string `json:"hint"`
					ExitCode int    `json:"exit_code"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
			assert.Equal("runtime", envelope.Error.Code)
			assert.Equal(tc.wantMessage, envelope.Error.Message)
			assert.Equal(tc.wantHint, envelope.Error.Hint)
			assert.Equal(1, envelope.Error.ExitCode)
		})
	}
}
