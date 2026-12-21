package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
)

func TestPreviewGoalFinding(t *testing.T) {
	thread := goalreview.FindingThread{Ref: "reviews#abc", Finding: 1, Root: kata.FindingRoot{Body: "delete \x7f control \u0085 bidi \u202e"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/goal-finding/preview", r.URL.Path)
		assert.NoError(t, json.NewEncoder(w).Encode(daemon.KataFindingPreviewResponse{SnapshotID: "digest", Finding: thread}))
	}))
	t.Cleanup(server.Close)
	ep, err := daemon.ParseEndpoint(server.URL)
	require.NoError(t, err)
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(&out)
	id, err := previewGoalFinding(cmd, ep, daemon.GoalFindingRequest{}, false)
	require.NoError(t, err)
	assert.Equal(t, "digest", id)
	assert.Contains(t, out.String(), `\u007f`)
	assert.Contains(t, out.String(), `\u0085`)
	assert.Contains(t, out.String(), `\u202e`)
	var decoded goalreview.FindingThread
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, thread, decoded)
	out.Reset()
	_, err = previewGoalFinding(cmd, ep, daemon.GoalFindingRequest{}, true)
	require.NoError(t, err)
	assert.Empty(t, out.String())
	cmd.SetOut(failingCLISearchWriter{})
	_, err = previewGoalFinding(cmd, ep, daemon.GoalFindingRequest{}, false)
	require.ErrorContains(t, err, "output unavailable")
}

func TestPreviewGoalFindingSanitizesDaemonError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusBadRequest, daemon.ErrorResponse{Error: "bad\x1b[31m\nfinding\x7f"})
	}))
	t.Cleanup(server.Close)
	ep, err := daemon.ParseEndpoint(server.URL)
	require.NoError(t, err)
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	_, err = previewGoalFinding(cmd, ep, daemon.GoalFindingRequest{}, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "goal finding preview failed:")
	assert.NotContains(t, err.Error(), "\x1b")
	assert.NotContains(t, err.Error(), "\x7f")
	assert.NotContains(t, err.Error(), "\n")
}

func TestGoalFindingBoundSubmission(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			newMockRefineState().handlePing(w, r)
			return
		}
		requests = append(requests, r.URL.Path)
		var req daemon.GoalFindingRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.NotNil(t, req.KataFinding)
		if r.URL.Path == "/api/goal-finding/preview" {
			respondJSON(w, http.StatusOK, daemon.KataFindingPreviewResponse{SnapshotID: "snapshot", Finding: goalreview.FindingThread{Ref: "reviews#abc", Finding: 1}})
		} else {
			assert.Equal(t, "/api/goal-finding/submit", r.URL.Path)
			assert.Equal(t, "snapshot", req.KataFindingSnapshotID)
			respondJSON(w, http.StatusCreated, storage.ReviewJob{ID: 7})
		}
	}))
	t.Cleanup(server.Close)
	patchServerAddr(t, server.URL)
	cmd, _ := newTestCmd(t)
	cmd.SetContext(t.Context())
	cmd.Flags().String("kata-finding", "", "")
	cmd.Flags().Bool("kata-finding-preview", false, "")
	require.NoError(t, cmd.Flags().Set("kata-finding", "reviews#abc/1"))
	require.NoError(t, runGoalReview(cmd, t.TempDir(), goalreview.AgentOptions{}, false, false, false, false, nil, nil))
	assert.Equal(t, []string{"/api/goal-finding/preview", "/api/goal-finding/submit"}, requests)
	requests = nil
	var quietOut bytes.Buffer
	cmd.SetOut(&quietOut)
	require.NoError(t, runGoalReview(cmd, t.TempDir(), goalreview.AgentOptions{}, false, false, true, false, nil, nil))
	assert.Empty(t, quietOut.String())
	assert.Equal(t, []string{"/api/goal-finding/preview", "/api/goal-finding/submit"}, requests)
	requests = nil
	require.NoError(t, cmd.Flags().Set("kata-finding-preview", "true"))
	require.NoError(t, runGoalReview(cmd, t.TempDir(), goalreview.AgentOptions{}, false, false, false, false, nil, nil))
	assert.Equal(t, []string{"/api/goal-finding/preview"}, requests)
}

func TestGoalFindingFlagValidation(t *testing.T) {
	for _, tc := range []struct {
		goal, local, finding, preview bool
		want                          string
	}{
		{false, false, true, false, "--type goal"},
		{true, true, true, false, "--local"},
	} {
		require.ErrorContains(t, validateGoalFindingFlags(tc.goal, tc.local, tc.finding, tc.preview, false), tc.want)
	}
	require.NoError(t, validateGoalFindingFlags(true, false, true, true, false))
}

func TestGoalFindingOldDaemonDoesNotSubmit(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			newMockRefineState().handlePing(w, r)
			return
		}
		requests = append(requests, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	patchServerAddr(t, server.URL)
	cmd, _ := newTestCmd(t)
	cmd.SetContext(t.Context())
	cmd.Flags().String("kata-finding", "", "")
	require.NoError(t, cmd.Flags().Set("kata-finding", "reviews#abc/1"))
	require.ErrorContains(t, runGoalReview(cmd, t.TempDir(), goalreview.AgentOptions{}, false, false, false, false, nil, nil), "preview failed")
	assert.Equal(t, []string{"/api/goal-finding/preview"}, requests)
}

func TestGoalFindingQuietAndDisabledPreview(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--kata-finding-preview=false"}, ""},
		{[]string{"--kata-finding-preview"}, "requires --kata-finding"},
		{[]string{"--kata-finding-preview", "--quiet"}, "does not support --quiet"},
	} {
		cmd := reviewCmd()
		require.NoError(t, cmd.Flags().Parse(tc.args))
		preview, err := cmd.Flags().GetBool("kata-finding-preview")
		require.NoError(t, err)
		quiet, err := cmd.Flags().GetBool("quiet")
		require.NoError(t, err)
		err = validateGoalFindingFlags(true, false, false, preview, quiet)
		if tc.want == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, tc.want)
		}
	}
}

func TestGoalReviewSubmissionTransportError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withFinding bool
		dropPath    string
	}{
		{name: "enqueue", withFinding: false, dropPath: "/api/enqueue"},
		{name: "kata finding submit", withFinding: true, dropPath: "/api/goal-finding/submit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/ping" {
					newMockRefineState().handlePing(w, r)
					return
				}
				if r.URL.Path == "/api/goal-finding/preview" {
					respondJSON(w, http.StatusOK, daemon.KataFindingPreviewResponse{SnapshotID: "snapshot", Finding: goalreview.FindingThread{Ref: "reviews#abc", Finding: 1}})
					return
				}
				if r.URL.Path == tc.dropPath {
					hj, ok := w.(http.Hijacker)
					if assert.True(t, ok) {
						conn, _, err := hj.Hijack()
						if assert.NoError(t, err) {
							_ = conn.Close()
						}
					}
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(server.Close)
			patchServerAddr(t, server.URL)
			cmd, _ := newTestCmd(t)
			cmd.SetContext(t.Context())
			if tc.withFinding {
				cmd.Flags().String("kata-finding", "", "")
				require.NoError(t, cmd.Flags().Set("kata-finding", "reviews#abc/1"))
			}
			err := runGoalReview(cmd, t.TempDir(), goalreview.AgentOptions{}, false, false, true, false, nil, nil)
			require.Error(t, err)
		})
	}
}
