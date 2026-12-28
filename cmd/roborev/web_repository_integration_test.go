//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// TestWebRepositoryAddCommitQueuesReview adds a checkout from Settings,
// commits in it through the installed hook, and sees a review queued.
func TestWebRepositoryAddCommitQueuesReview(t *testing.T) {
	dbPath, configPath := clitest.SetupTestDaemon(t)
	dataDir := filepath.Dir(dbPath)
	require.NoError(t, os.WriteFile(configPath, []byte("max_workers = 1\nreview_agent = \"test\"\n[web]\nenabled = true\nlisten = \"127.0.0.1:0\"\n"), 0o600))
	binary := clitest.WriteRoborev(t, t.TempDir(), "roborev", "")
	// Any origin works here. The flag serves the web API without built web assets.
	const origin = "http://127.0.0.1:1"
	running := clitest.StartIsolatedUpdateDaemon(t, binary, dataDir, dbPath, configPath, "127.0.0.1:0", "--web-dev-origin", origin)
	// Reviews only have to be queued, not run.
	pause := exec.CommandContext(t.Context(), binary, "pause")
	out, err := pause.CombinedOutput()
	require.NoError(t, err, "%s", out)
	settings := openWebSettings(t, running, origin)
	postCommitJob := func(repo *testutil.TestRepo, sha string) func() bool {
		return func() bool {
			for _, job := range daemonJobs(t, running.Endpoint, repo) {
				if job.GitRef == sha && job.Source == storage.JobSourcePostCommit {
					return true
				}
			}
			return false
		}
	}

	repo := testutil.NewGitRepo(t)
	settings.post(t, "/api/ui/repositories", map[string]any{"path": repo.Path()})
	repo.WriteFile("file.txt", "example\n")
	repo.Run("add", "file.txt")
	repo.Run("commit", "-m", "example commit")
	// Wall-clock wait: the hook sends the review from a separate process.
	hookLog := filepath.Join(dataDir, "post-commit.log")
	if !assert.Eventually(t, postCommitJob(repo, repo.HeadSHA()), 30*time.Second, 50*time.Millisecond) {
		log, err := os.ReadFile(hookLog)
		require.FailNow(t, "the commit queued no review", "hook log: %s (%v)\ndaemon: %s", log, err, running.Output.String())
	}
	assert.Len(t, daemonJobs(t, running.Endpoint, repo), 1)

	manual := testutil.NewGitRepo(t)
	clitest.EnqueueJob(t, running.Endpoint, daemonapi.EnqueueRequest{RepoPath: manual.Path(), GitRef: manual.CommitFile("file.txt", "first\n", "first"), Agent: "test"})
	settings.post(t, "/api/ui/repositories", map[string]any{"path": manual.Path()})
	settings.post(t, "/api/ui/repositories/paused", map[string]any{"root_path": manual.Path(), "paused": true})
	settings.post(t, "/api/ui/repositories/paused", map[string]any{"root_path": manual.Path(), "paused": false})
	manual.WriteFile("file.txt", "second\n")
	manual.Run("add", "file.txt")
	manual.Run("commit", "-m", "second")
	assert.Eventually(t, postCommitJob(manual, manual.HeadSHA()), 30*time.Second, 50*time.Millisecond)

	clitest.ShutdownIsolatedUpdateDaemon(t, running)
}

func daemonJobs(t *testing.T, endpoint daemonapi.DaemonEndpoint, repo *testutil.TestRepo) []storage.ReviewJob {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		endpoint.BaseURL()+"/api/jobs?repo="+url.QueryEscape(filepath.ToSlash(repo.Path())), nil)
	require.NoError(t, err)
	resp, err := endpoint.HTTPClient(5 * time.Second).Do(request)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var listed struct {
		Jobs []storage.ReviewJob `json:"jobs"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&listed))
	return listed.Jobs
}

// webSettings is a signed-in browser on the daemon's web listener.
type webSettings struct {
	client  *http.Client
	base    string
	origin  string
	session daemonapi.WebSessionCredentials
}

func openWebSettings(t *testing.T, running *clitest.IsolatedUpdateDaemon, origin string) *webSettings {
	t.Helper()
	info, err := daemonapi.ReadRuntimeForPID(running.Cmd.Process.Pid)
	require.NoError(t, err)
	require.NotEmpty(t, info.WebAddress, "daemon output:\n%s", running.Output.String())
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	web := &webSettings{client: &http.Client{Jar: jar, Timeout: 30 * time.Second}, base: "http://" + info.WebAddress}
	require.NoError(t, json.Unmarshal(web.post(t, "/api/ui/session/bootstrap", map[string]any{}), &web.session))
	web.origin = origin
	return web
}

func (w *webSettings) post(t *testing.T, path string, body any) []byte {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, w.base+path, bytes.NewReader(data))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	if w.origin != "" {
		request.Header.Set("Origin", w.origin)
		request.Header.Set(daemonapi.WebSessionHeader, w.session.Session)
		request.Header.Set(daemonapi.WebCSRFHeader, w.session.CSRF)
	}
	resp, err := w.client.Do(request)
	require.NoError(t, err)
	defer resp.Body.Close()
	var reply bytes.Buffer
	_, err = reply.ReadFrom(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "%s: %s", path, reply.String())
	return reply.Bytes()
}
