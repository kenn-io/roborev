package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

type TestGitRepo = testutil.TestGitRepo

func newTestGitRepo(t *testing.T) *TestGitRepo {
	t.Helper()
	return testutil.NewTestGitRepo(t)
}

// chdir changes to dir and registers a t.Cleanup to restore the original directory.
func chdir(t *testing.T, dir string) {
	t.Helper()
	orig, err := os.Getwd()
	require.NoError(t, err, "Failed to getwd: %v")

	err = os.Chdir(dir)
	require.NoError(t, err, "Failed to chdir: %v")
	t.Cleanup(func() { os.Chdir(orig) })
}

// patchServerAddr safely swaps the global serverAddr variable and restores it
// when the test completes.
func patchServerAddr(t *testing.T, newURL string) {
	t.Helper()
	old := serverAddr
	serverAddr = newURL
	t.Cleanup(func() { serverAddr = old })
}

// mustParseEndpoint parses a server URL into a DaemonEndpoint, failing the
// test if parsing fails. Useful for converting httptest.Server.URL to an endpoint.
func mustParseEndpoint(t *testing.T, serverURL string) daemon.DaemonEndpoint {
	t.Helper()
	ep, err := daemon.ParseEndpoint(serverURL)
	require.NoError(t, err, "parse endpoint %q", serverURL)
	return ep
}

// createTestRepo creates a temporary git repository with the given files
// committed. It returns the TestGitRepo.
func createTestRepo(t *testing.T, files map[string]string) *TestGitRepo {
	t.Helper()

	r := newTestGitRepo(t)
	r.CommitFiles(files, "initial")
	return r
}

// writeTestFiles creates files in a directory without git. Returns the directory.
func writeTestFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	testutil.WriteFiles(t, dir, files)
	return dir
}

// mockReviewDaemon sets up a mock daemon that returns the given review on
// GET /api/review. It returns a function to retrieve the last received query
// string.
func mockReviewDaemon(t *testing.T, review storage.Review) func() string {
	t.Helper()
	var mu sync.Mutex
	var receivedQuery string
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/review" && r.Method == "GET" {
			mu.Lock()
			receivedQuery = r.URL.RawQuery
			mu.Unlock()
			json.NewEncoder(w).Encode(review)
			return
		}
	}))
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return receivedQuery
	}
}

// runShowCmd executes showCmd() with the given args and returns captured stdout.
func runShowCmd(t *testing.T, args ...string) string {
	t.Helper()
	cmd := showCmd()
	cmd.SetArgs(args)
	return captureStdout(t, func() {
		err := cmd.Execute()
		require.NoError(t, err)
	})
}

func runForStdout(t *testing.T, cmd *cobra.Command, args ...string) string {
	t.Helper()
	cmd.SetArgs(args)
	var err error
	out, stderr := captureStdoutStderr(t, func() { err = cmd.ExecuteContext(t.Context()) })
	require.NoError(t, err)
	assert.Empty(t, stderr)
	return out
}

// newTestCmd creates a cobra.Command with output captured to the returned buffer.
func newTestCmd(t *testing.T) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	return cmd, &buf
}

type MockServerOpts = testutil.MockServerOpts

func newMockServer(t *testing.T, opts MockServerOpts) (*httptest.Server, *testutil.MockServerState) {
	t.Helper()
	handler, state := testutil.NewMockDaemonHandler(opts)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, state
}

func TestShortRef(t *testing.T) {
	const fullSHA = "8ef9037c1d2e3f4a5b6c7d8e9f0a1b2c3d4e5f60"
	tests := []struct {
		name string
		ref  string
		want string
	}{
		{"single SHA", fullSHA, "8ef9037"},
		{"SHA range", fullSHA + "..abcdef1234567890", "8ef9037..abcdef1"},
		{"symbolic endpoint", fullSHA + "..HEAD", "8ef9037..HEAD"},
		{"branch endpoint", fullSHA + "..feature/long-name", "8ef9037..feature/long-name"},
		{"revision suffix", fullSHA + "^..feature/long-name", "8ef9037^..feature/long-name"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, shortRef(tt.ref))
		})
	}
}
