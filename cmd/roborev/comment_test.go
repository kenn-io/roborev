package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func mockCommentHandler(t *testing.T, receivedJobID *int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/comment" && r.Method == "POST" {
			var req struct {
				JobID int64 `json:"job_id"`
			}
			decoder := json.NewDecoder(r.Body)
			if err := decoder.Decode(&req); err != nil {
				assert.NoError(t, err, "failed to decode request body: %v", err)
				return
			}
			*receivedJobID = req.JobID
			w.WriteHeader(http.StatusCreated)
			if err := json.NewEncoder(w).Encode(storage.Response{ID: 1, JobID: receivedJobID}); err != nil {
				assert.NoError(t, err, "failed to encode response: %v", err)
			}
			return
		}
	}
}

func TestCommentClose(t *testing.T) {
	reviewUUID := uuid.New()
	for _, tc := range []struct {
		name, ref, wantErr         string
		noReview, noUUID           bool
		commentStatus, closeStatus int
		wantCalls                  []string
	}{
		{name: "closes after comment", ref: "42", wantCalls: []string{"review", "comment", "close"}},
		{name: "rejects SHA", ref: "abc123", wantErr: `--close requires a numeric review job ID, got "abc123"`},
		{name: "rejects zero", ref: "0", wantErr: "--close requires a positive job ID"},
		{name: "rejects negative", ref: "-1", wantErr: "--close requires a positive job ID"},
		{name: "no review", ref: "42", noReview: true, wantErr: "job 42 has no review to close", wantCalls: []string{"review"}},
		{name: "review without UUID", ref: "42", noUUID: true, wantErr: "review for job 42 has no UUID for a safe close", wantCalls: []string{"review"}},
		{name: "comment fails", ref: "42", commentStatus: http.StatusInternalServerError, wantErr: "failed to add comment", wantCalls: []string{"review", "comment"}},
		{name: "review changed before comment", ref: "42", commentStatus: http.StatusConflict, wantErr: "review for job 42 changed; neither the comment nor the close was applied", wantCalls: []string{"review", "comment"}},
		{name: "close fails", ref: "42", closeStatus: http.StatusInternalServerError, wantErr: "comment recorded on job 42 but close failed", wantCalls: []string{"review", "comment", "close"}},
		{name: "review changed before close", ref: "42", closeStatus: http.StatusConflict, wantErr: "comment recorded on job 42 but the review changed before close; the new review was left open", wantCalls: []string{"review", "comment", "close"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/review":
					calls = append(calls, "review")
					assert.Equal(t, "42", r.URL.Query().Get("job_id"))
					if tc.noReview {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					review := storage.Review{JobID: 42, UUID: &reviewUUID}
					if tc.noUUID {
						review.UUID = nil
					}
					assert.NoError(t, json.NewEncoder(w).Encode(review))
				case "/api/comment", "/api/review/close":
					var body struct {
						JobID              int64  `json:"job_id"`
						Comment            string `json:"comment"`
						Closed             bool   `json:"closed"`
						ExpectedReviewUUID string `json:"expected_review_uuid"`
					}
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
						return
					}
					assert.Equal(t, int64(42), body.JobID)
					assert.Equal(t, reviewUUID.String(), body.ExpectedReviewUUID)
					if r.URL.Path == "/api/comment" {
						calls = append(calls, "comment")
						assert.Equal(t, "msg", body.Comment)
						if tc.commentStatus != 0 {
							w.WriteHeader(tc.commentStatus)
							return
						}
						w.WriteHeader(http.StatusCreated)
					} else {
						calls = append(calls, "close")
						assert.True(t, body.Closed)
						if tc.closeStatus != 0 {
							w.WriteHeader(tc.closeStatus)
						}
					}
				case "/api/telemetry/events":
					w.WriteHeader(http.StatusAccepted)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			}))
			cmd := commentCmd()
			cmd.SetArgs([]string{"-m", "msg", "--close", "--", tc.ref})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			var err error
			stdout, _ := captureStdoutStderr(t, func() { err = cmd.Execute() })
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, "Comment added successfully\nJob 42 closed\n", stdout)
			}
			if tc.closeStatus != 0 {
				assert.Contains(t, stdout, "Comment added successfully")
				assert.NotContains(t, stdout, "Job 42 closed")
			}
			if tc.closeStatus == http.StatusInternalServerError {
				require.ErrorContains(t, err, "run 'roborev job close 42'")
			}
			drainCLIReports()
			assert.Equal(t, tc.wantCalls, calls)
		})
	}
}

func TestCommentCloseLeavesReplacementReviewOpen(t *testing.T) {
	db := testutil.OpenTestDB(t)
	repo := testutil.CreateTestRepo(t, db)
	target := testutil.CreateCompletedReview(t, db, repo.ID, "abc123", "test", "first finding")
	other := testutil.CreateCompletedReview(t, db, repo.ID, "def456", "test", "other finding")
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })

	// Replace the target's review after the comment lands and before the close.
	replacementUUID := uuid.New()
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/review/close" {
			_, err := db.ExecContext(r.Context(), `UPDATE reviews SET uuid = ?, closed = 0 WHERE job_id = ?`, replacementUUID, target.ID)
			assert.NoError(t, err)
		}
		server.Handler().ServeHTTP(w, r)
	}))

	cmd := commentCmd()
	cmd.SetArgs([]string{"-m", "Fixed in abc123", "--close", fmt.Sprint(target.ID)})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var err error
	captureStdoutStderr(t, func() { err = cmd.Execute() })
	require.ErrorContains(t, err, "the review changed before close")
	drainCLIReports()

	replacement, err := db.GetReviewByJobID(target.ID)
	require.NoError(t, err)
	assert.Equal(t, replacementUUID, *replacement.UUID)
	assert.False(t, replacement.Closed)
	comments, err := db.GetCommentsForJob(target.ID)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, "Fixed in abc123", comments[0].Response)

	untouched, err := db.GetReviewByJobID(other.ID)
	require.NoError(t, err)
	assert.False(t, untouched.Closed)
	comments, err = db.GetCommentsForJob(other.ID)
	require.NoError(t, err)
	assert.Empty(t, comments)
}

func TestCommentJobFlag(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		wantJobID     int64
		wantErr       bool
		wantErrSubstr string
	}{
		{
			name:      "forces job ID interpretation",
			args:      []string{"--job", "1234567", "-m", "test message"},
			wantJobID: 1234567,
			wantErr:   false,
		},
		{
			name:          "rejects non-numeric input",
			args:          []string{"--job", "abc123", "-m", "test"},
			wantErr:       true,
			wantErrSubstr: "--job requires numeric job ID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var receivedJobID int64

			if !tt.wantErr {
				daemonFromHandler(t, mockCommentHandler(t, &receivedJobID))
			} else {
				_ = mockCommentHandler(t, nil)
			}

			cmd := commentCmd()
			cmd.SetArgs(tt.args)

			if tt.wantErr {
				cmd.SilenceUsage = true
				cmd.SilenceErrors = true
			}
			err := cmd.Execute()

			if tt.wantErr {
				require.Error(t, err, "expected error, got nil")
				require.ErrorContains(t, err, tt.wantErrSubstr, "expected error containing %q", tt.wantErrSubstr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.wantJobID, receivedJobID, "expected job_id %d, got %d", tt.wantJobID, receivedJobID)

			}
		})
	}
}
