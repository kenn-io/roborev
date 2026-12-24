package clitest

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func RunGitForCommit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed:\n%s", args, out)
	return strings.TrimSpace(string(out))
}

// PatchServerAddr safely swaps the global ServerAddr variable and restores it
// when the test completes.
func PatchServerAddr(t *testing.T, newURL string) {
	t.Helper()
	old := lifecycle.ServerAddr
	lifecycle.ServerAddr = newURL
	t.Cleanup(func() { lifecycle.ServerAddr = old })
}

// MustParseEndpoint parses a server URL into a DaemonEndpoint, failing the
// test if parsing fails. Useful for converting httptest.Server.URL to an endpoint.
func MustParseEndpoint(t *testing.T, serverURL string) daemonapi.DaemonEndpoint {
	t.Helper()
	ep, err := daemonapi.ParseEndpoint(serverURL)
	require.NoError(t, err, "parse endpoint %q", serverURL)
	return ep
}

// NewTestCmd creates a cobra.Command with output captured to the returned buffer.
func NewTestCmd(t *testing.T) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	return cmd, &buf
}

type MockServerHandler struct {
	opts  MockServerOpts
	State *MockServerState
	jobID int64
}

func (h *MockServerHandler) HandleEnqueue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if h.opts.OnEnqueue != nil {
		atomic.AddInt32(&h.State.EnqueueCount, 1)
		h.opts.OnEnqueue(w, r)
		return
	}
	id := atomic.AddInt64(&h.jobID, 1)
	atomic.AddInt32(&h.State.EnqueueCount, 1)
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(storage.ReviewJob{
		ID:     id,
		Agent:  h.opts.Agent,
		Status: storage.JobStatusQueued,
	})
}

func (h *MockServerHandler) handleJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if h.opts.OnJobs != nil {
		atomic.AddInt32(&h.State.JobsCount, 1)
		h.opts.OnJobs(w, r)
		return
	}
	count := atomic.AddInt32(&h.State.JobsCount, 1)

	if h.opts.JobNotFound {
		WriteJobs(w, nil)
		return
	}

	var status storage.JobStatus
	if len(h.opts.JobStatusSequence) > 0 {
		idx := int(count) - 1
		if idx >= len(h.opts.JobStatusSequence) {
			idx = len(h.opts.JobStatusSequence) - 1
		}
		status = h.opts.JobStatusSequence[idx]
	} else {
		status = storage.JobStatusQueued
		if count >= h.opts.DoneAfterPolls {
			status = storage.JobStatusDone
		}
	}

	WriteJobs(w, []storage.ReviewJob{{
		ID:     atomic.LoadInt64(&h.jobID),
		Status: status,
		Error:  h.opts.JobError,
	}})
}

func (h *MockServerHandler) handleReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	atomic.AddInt32(&h.State.ReviewCount, 1)
	output := h.opts.ReviewOutput
	if output == "" {
		output = "review output"
	}
	_ = json.NewEncoder(w).Encode(storage.Review{
		VerdictBool: testutil.ReviewFixtureVerdict(output),
		JobID:       atomic.LoadInt64(&h.jobID),
		Agent:       h.opts.Agent,
		Output:      output,
	})
}

func (h *MockServerHandler) handleComment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	atomic.AddInt32(&h.State.CommentCount, 1)
	w.WriteHeader(http.StatusCreated)
}

func (h *MockServerHandler) handleClose(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	atomic.AddInt32(&h.State.CloseCount, 1)
	if h.opts.OnClose != nil {
		h.opts.OnClose(w, r)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func UUID(label string) uuid.UUID {
	sum := sha256.Sum256([]byte(label))
	var id uuid.UUID
	copy(id[:], sum[:len(id)])
	return id
}

func UUIDPtr(label string) *uuid.UUID {
	return new(UUID(label))
}

func UUIDText(label string) string {
	text, _ := UUID(label).MarshalText()
	return string(text)
}

func AssertContains(t *testing.T, s, substr, msg string) {
	t.Helper()
	require.Contains(t, s, substr, "%s: expected string to contain %q\nDocument content:\n%s", msg, substr, s)
}

func MarkIncompletePanel(r *storage.Review) {
	r.Job.JobType = storage.JobTypeSynthesis
	r.VerdictBool = new(0)
	r.StructuredOutput = storage.StructuredOutput{"schema_version": 4, "summary": "Incomplete", "verdict": "pass", "findings": []any{}}
}

func GrammarCommand(t *testing.T, root *cobra.Command, path string) *cobra.Command {
	t.Helper()
	cmd, rest, err := root.Find(strings.Fields(path))
	require.NoError(t, err)
	require.Empty(t, rest)
	require.Equal(t, "roborev "+path, cmd.CommandPath())
	return cmd
}
