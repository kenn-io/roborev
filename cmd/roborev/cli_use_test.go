package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/telemetry"
	"go.kenn.io/roborev/internal/testutil"
)

const cliUseBody = `{"event":"app_opened","properties":{"surface":"cli"}}`

type cliRun struct {
	stdout string
	stderr string
	err    error
}

// runCLI runs the real root command the way main() does, applying the bounded exit wait after Execute.
func runCLI(t *testing.T, args ...string) cliRun {
	t.Helper()
	root := newRootCmd()
	var outBuf, errBuf bytes.Buffer
	root.SetOut(&outBuf)
	root.SetErr(&errBuf)
	root.SetArgs(args)
	var run cliRun
	stdout, stderr := clitest.CaptureStdoutStderr(t, func() {
		run.err = root.Execute()
		session.WaitCLIUse()
	})
	run.stdout = stdout + outBuf.String()
	run.stderr = stderr + errBuf.String()
	return run
}

// runCLIFresh runs one command as its own process would: fresh telemetry state and telemetry on or off.
func runCLIFresh(t *testing.T, telemetryOn bool, args ...string) cliRun {
	t.Helper()
	clitest.ClearCLIUseState()
	session.CLITelemetryEnabled = func() bool { return telemetryOn }
	return runCLI(t, args...)
}

func stubStatusWebRuntime(t *testing.T) {
	t.Helper()
	withStatusWebRuntime(t, func() (*daemon.RuntimeInfo, error) {
		return &daemon.RuntimeInfo{}, nil
	})
}

func TestCLIUseLeavesOutputAndExitUnchanged(t *testing.T) {
	assert := assert.New(t)
	clitest.ResetCLIUse(t)
	stubStatusWebRuntime(t)
	session.CLIUseTimeout = telemetry.NotificationTimeout

	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	mode := atomic.Value{}
	mode.Store("hang")
	md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, func(w http.ResponseWriter, _ *http.Request) {
		if mode.Load() == "404" {
			http.NotFound(w, nil)
			return
		}
		entered <- struct{}{}
		<-release
	})
	// Registered after the mock, so it runs first and lets the hanging handler return before the server closes.
	t.Cleanup(func() { close(release) })

	off := runCLIFresh(t, false, "status", "--server", md.Server.URL)
	require.NoError(t, off.err)
	require.Contains(t, off.stdout, "Daemon: running")
	assert.Empty(rec.TelemetryPosts())

	hang := runCLIFresh(t, true, "status", "--server", md.Server.URL)
	require.NoError(t, hang.err)
	assert.Equal(off.stdout, hang.stdout)
	assert.Equal(off.stderr, hang.stderr)
	// Telemetry receipt across the socket can happen before or after command completion.
	require.Eventually(t, func() bool { return len(entered) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Len(rec.TelemetryPosts(), 1)

	mode.Store("404")
	notFound := runCLIFresh(t, true, "status", "--server", md.Server.URL)
	require.NoError(t, notFound.err)
	assert.Equal(off.stdout, notFound.stdout)
	assert.Equal(off.stderr, notFound.stderr)
	// The 404 response crosses the test-server socket.
	require.Eventually(t, func() bool { return len(rec.TelemetryPosts()) == 2 }, 5*time.Second, 10*time.Millisecond)
}

func closedLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func TestCLIUseWithoutDaemonStartsNothing(t *testing.T) {
	t.Run("observer posts only to the answering endpoint", func(t *testing.T) {
		assert := assert.New(t)
		clitest.ResetCLIUse(t)
		counts := clitest.StubStartupSeams(t)

		var mu sync.Mutex
		var seen []string
		received := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen = append(seen, r.Method+" "+r.URL.Path)
			mu.Unlock()
			received <- struct{}{}
			w.WriteHeader(http.StatusAccepted)
		}))
		t.Cleanup(srv.Close)
		ep, err := daemon.ParseEndpoint(srv.URL)
		require.NoError(t, err)

		session.ObserveCLIUse(ep, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/jobs", nil), &http.Response{StatusCode: http.StatusOK})
		// The activity post crosses the test-server socket.
		require.Eventually(t, func() bool { return len(received) == 1 }, 5*time.Second, 10*time.Millisecond)
		assert.Equal([5]int32{}, counts.Snapshot())
		mu.Lock()
		assert.Equal([]string{"POST " + daemon.TelemetryEventsPath}, seen)
		mu.Unlock()

		clitest.ClearCLIUseState()
		closed, err := daemon.ParseEndpoint("http://" + closedLoopbackAddr(t))
		require.NoError(t, err)
		session.ObserveCLIUse(closed, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/jobs", nil), &http.Response{StatusCode: http.StatusOK})
		session.WaitCLIUse()
		assert.Equal([5]int32{}, counts.Snapshot())
	})

	t.Run("daemon down end to end", func(t *testing.T) {
		assert := assert.New(t)
		clitest.ResetCLIUse(t)
		t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
		counts := clitest.StubStartupSeams(t)
		server := "http://" + closedLoopbackAddr(t)

		off := runCLIFresh(t, false, "list", "--server", server)
		offCounts := counts.Snapshot()
		counts.Reset()
		on := runCLIFresh(t, true, "list", "--server", server)

		require.Error(t, off.err)
		require.Error(t, on.err)
		assert.Equal(off.err.Error(), on.err.Error())
		assert.Equal(off.stdout, on.stdout)
		assert.Equal(off.stderr, on.stderr)
		assert.Equal(offCounts, counts.Snapshot())
		assert.Nil(session.CLIUseEndpoint.Load(), "no post may start without an answering daemon")
	})
}

func TestCLIUseReportsAppOpenedAfterDaemonCommand(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		business string
	}{
		{name: "status", args: []string{"status"}, business: "GET /api/status"},
		{name: "list", args: []string{"list"}, business: "GET /api/jobs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			clitest.ResetCLIUse(t)
			stubStatusWebRuntime(t)
			md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)

			run := runCLI(t, append(tc.args, "--server", md.Server.URL)...)
			require.NoError(t, run.err)

			// Activity reporting crosses the test-server socket.
			require.Eventually(t, func() bool { return len(rec.TelemetryPosts()) == 1 }, 5*time.Second, 10*time.Millisecond)
			posts := rec.TelemetryPosts()
			require.Len(t, posts, 1)
			assert.Equal(http.MethodPost, posts[0].Method)
			assert.Equal("application/json", posts[0].ContentType)
			assert.JSONEq(cliUseBody, posts[0].Body)
			paths := rec.AllPaths()
			businessAt := slices.Index(paths, tc.business)
			telemetryAt := slices.Index(paths, "POST "+daemon.TelemetryEventsPath)
			require.GreaterOrEqual(t, businessAt, 0)
			assert.Greater(telemetryAt, businessAt)
		})
	}
}

func TestCLIUseCommandSet(t *testing.T) {
	assert := assert.New(t)
	want := []string{
		"roborev review", "roborev wait", "roborev status", "roborev doctor", "roborev show", "roborev list", "roborev search",
		"roborev comment", "roborev respond", "roborev close", "roborev cancel", "roborev fix", "roborev refine",
		"roborev run", "roborev prompt", "roborev analyze", "roborev compact", "roborev insights", "roborev summary",
		"roborev cost", "roborev stream", "roborev snooze", "roborev pause", "roborev unpause",
		"roborev export reviews", "roborev export ci-metrics", "roborev export ci-costs", "roborev sync now",
		"roborev init", "roborev log", "roborev log clean", "roborev repo list", "roborev repo show",
		"roborev repo rename", "roborev repo move", "roborev repo delete", "roborev repo merge",
		"roborev legacy-reviews convert", "roborev legacy-reviews export", "roborev legacy-reviews import",
		"roborev backfill-verdicts", "roborev backfill-tokens", "roborev sync status",
	}
	got := make([]string, 0, len(session.CLIUseCommands))
	for path, counted := range session.CLIUseCommands {
		require.True(t, counted)
		got = append(got, path)
	}
	assert.ElementsMatch(want, got)

	got = got[:0]
	for path, counted := range session.AgentUseCommands {
		require.True(t, counted)
		got = append(got, path)
	}
	assert.ElementsMatch([]string{"roborev agent-hook run", "roborev agent-hook fix-done", "roborev post-commit", "roborev enqueue", "roborev remap"}, got)

	root := newRootCmd()
	for path := range session.CLIUseCommands {
		found, _, err := root.Find(strings.Fields(path)[1:])
		require.NoError(t, err, path)
		assert.Equal(path, found.CommandPath())
	}

	for _, excluded := range []string{
		"roborev post-commit", "roborev enqueue", "roborev remap", "roborev quickstart", "roborev tui",
		"roborev ui", "roborev daemon run", "roborev daemon start", "roborev daemon stop",
		"roborev daemon restart", "roborev update",
	} {
		assert.False(session.CLIUseCommands[excluded], excluded)
	}
	for path := range session.CLIUseCommands {
		assert.False(strings.HasPrefix(path, "roborev agent-hook"), path)
		assert.False(strings.HasPrefix(path, "roborev mcp"), path)
	}

	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		for _, child := range cmd.Commands() {
			flag := child.InheritedFlags().Lookup("from-skill")
			require.NotNil(t, flag, child.CommandPath())
			assert.True(flag.Hidden, child.CommandPath())
			walk(child)
		}
	}
	walk(root)

	t.Run("post-commit reports agent activity", func(t *testing.T) {
		clitest.ResetCLIUse(t)
		md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{
			OnEnqueue: func(w http.ResponseWriter, _ *http.Request, _ *clitest.MockRefineState) bool {
				clitest.RespondJSON(w, http.StatusCreated, storage.ReviewJob{ID: 1, GitRef: "abc123", Agent: "test"})
				return true
			},
		}, nil)
		repo := clitest.NewGitRepo(t)
		repo.CommitFile("file.txt", "content", "initial commit")

		run := runCLI(t, "post-commit", "--repo", repo.Dir, "--server", md.Server.URL)
		require.NoError(t, run.err)
		require.Contains(t, rec.BusinessPaths(), "POST /api/enqueue")
		// Activity reporting crosses the test-server socket.
		require.Eventually(t, func() bool { return len(rec.TelemetryPosts()) == 1 }, 5*time.Second, 10*time.Millisecond)
		require.Len(t, rec.TelemetryPosts(), 1)
		assert.Contains(rec.AllPaths(), "POST "+daemon.TelemetryAgentCallPath)
	})
}

func TestCLIUseSkipsWhenTelemetryOff(t *testing.T) {
	clitest.ResetCLIUse(t)
	stubStatusWebRuntime(t)
	session.CLITelemetryEnabled = func() bool { return false }
	md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)

	run := runCLI(t, "status", "--server", md.Server.URL)
	require.NoError(t, run.err)
	require.Contains(t, rec.BusinessPaths(), "GET /api/status")
	assert.Empty(t, rec.TelemetryPosts())
}

func TestCLIUseReportsOnDaemonSuccessNotExit(t *testing.T) {
	t.Run("failing review verdict still reports the enqueue", func(t *testing.T) {
		clitest.ResetCLIUse(t)
		setupFastPolling(t)
		mux := http.NewServeMux()
		md := clitest.DaemonFromHandler(t, mux)
		var posts atomic.Int32
		mux.HandleFunc(daemon.TelemetryEventsPath, func(w http.ResponseWriter, _ *http.Request) {
			posts.Add(1)
			w.WriteHeader(http.StatusAccepted)
		})
		repo := clitest.NewGitRepo(t)
		repo.CommitFile("file.txt", "content", "initial commit")
		clitest.MockWaitableReview(t, mux, "Found 1 issue", 0)

		run := runCLI(t, "review", "--repo", repo.Dir, "--wait", "--quiet", "--server", md.Server.URL)
		var exitErr *cli.ExitError
		require.ErrorAs(t, run.err, &exitErr)
		assert.Equal(t, 1, exitErr.Code)
		// Activity reporting crosses the test-server socket.
		require.Eventually(t, func() bool { return posts.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
		assert.Equal(t, int32(1), posts.Load())
	})

	t.Run("local review sends nothing", func(t *testing.T) {
		clitest.ResetCLIUse(t)
		md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)
		repo := clitest.NewGitRepo(t)
		repo.CommitFile("file.txt", "content", "initial commit")

		run := runCLI(t, "review", "--local", "--agent", "test", "--repo", repo.Dir, "--quiet", "--server", md.Server.URL)
		require.NoError(t, run.err)
		assert.Empty(t, rec.TelemetryPosts())
	})

	t.Run("status with a failing status route sends nothing", func(t *testing.T) {
		clitest.ResetCLIUse(t)
		stubStatusWebRuntime(t)
		md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{
			OnStatus: func(w http.ResponseWriter, _ *http.Request, _ *clitest.MockRefineState) bool {
				http.Error(w, "boom", http.StatusInternalServerError)
				return true
			},
		}, nil)

		run := runCLI(t, "status", "--server", md.Server.URL)
		require.NoError(t, run.err)
		assert.Contains(t, run.stdout, "Status: unavailable")
		assert.Empty(t, rec.TelemetryPosts())
	})

	t.Run("list with a failing jobs route sends nothing", func(t *testing.T) {
		assert := assert.New(t)
		clitest.ResetCLIUse(t)
		md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{
			OnGetJobs: func(w http.ResponseWriter, _ *http.Request, _ *clitest.MockRefineState) bool {
				http.Error(w, "boom", http.StatusInternalServerError)
				return true
			},
		}, nil)

		off := runCLIFresh(t, false, "list", "--server", md.Server.URL)
		on := runCLIFresh(t, true, "list", "--server", md.Server.URL)
		require.Error(t, on.err)
		require.Error(t, off.err)
		assert.Equal(off.err.Error(), on.err.Error())
		assert.Equal(off.stdout, on.stdout)
		assert.Empty(rec.TelemetryPosts())
	})
}

func TestCLIUseOncePerProcess(t *testing.T) {
	clitest.ResetCLIUse(t)
	stubStatusWebRuntime(t)
	md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)

	run := runCLI(t, "status", "--server", md.Server.URL)
	require.NoError(t, run.err)
	paths := rec.BusinessPaths()
	require.Contains(t, paths, "GET /api/status")
	require.Contains(t, paths, "GET /api/jobs")
	// Activity reporting crosses the test-server socket.
	require.Eventually(t, func() bool { return len(rec.TelemetryPosts()) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Len(t, rec.TelemetryPosts(), 1)
}

func TestCLIUseRecoveryShutdownDoesNotCount(t *testing.T) {
	t.Run("eligibility", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
			status int
			want   bool
		}{
			{http.MethodGet, "/api/ping", 200, false},
			{http.MethodPost, "/api/shutdown", 200, false},
			{http.MethodPost, "/api/shutdown/interrupt", 200, false},
			{http.MethodPost, "/api/update/prepare", 200, false},
			{http.MethodPost, "/api/update/renew", 200, false},
			{http.MethodPost, "/api/update/release", 200, false},
			{http.MethodPost, daemon.TelemetryEventsPath, 202, false},
			{http.MethodPost, daemon.TelemetryAgentCallPath, 202, false},
			{http.MethodGet, "/api/status", 200, true},
			{http.MethodGet, "/api/jobs", 200, true},
			{http.MethodPost, "/api/enqueue", 201, true},
			{http.MethodPost, "/api/comment", 201, true},
			{http.MethodPost, "/api/review/close", 200, true},
			{http.MethodGet, "/api/stream/events", 200, true},
			{http.MethodGet, "/api/status", 304, false},
			{http.MethodGet, "/api/status", 404, false},
			{http.MethodGet, "/api/jobs", 500, false},
		} {
			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil)
			got := session.CLIUseEligible(req, &http.Response{StatusCode: tc.status})
			assert.Equal(t, tc.want, got, "%s %s %d", tc.method, tc.path, tc.status)
		}
	})

	t.Run("restart against the old daemon leaves the report to the new one", func(t *testing.T) {
		assert := assert.New(t)
		clitest.ResetCLIUse(t)
		stubStatusWebRuntime(t)
		mdA, recA := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{
			OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *clitest.MockRefineState) bool {
				if r.URL.Path == "/api/shutdown" {
					w.WriteHeader(http.StatusOK)
					return true
				}
				return false
			},
		}, nil)
		mdB, recB := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)
		epA, err := daemon.ParseEndpoint(mdA.Server.URL)
		require.NoError(t, err)

		root := newRootCmd()
		list, _, err := root.Find([]string{"job", "list"})
		require.NoError(t, err)
		runList := list.RunE
		list.RunE = func(cmd *cobra.Command, args []string) error {
			if _, err := daemon.ProbeDaemonPing(epA, 2*time.Second); err != nil {
				return err
			}
			resp, err := epA.APIClient(0).ShutdownRaw(t.Context())
			if err != nil {
				return err
			}
			_ = resp.Body.Close()
			return runList(cmd, args)
		}
		root.SetArgs([]string{"job", "list", "--server", mdB.Server.URL})
		root.SetOut(io.Discard)
		require.NoError(t, root.Execute())
		session.WaitCLIUse()
		assert.Equal([]string{"GET /api/ping", "POST /api/shutdown"}, recA.BusinessPaths())
		assert.Empty(recA.TelemetryPosts())
		// Activity reporting crosses the test-server socket.
		require.Eventually(t, func() bool { return len(recB.TelemetryPosts()) == 1 }, 5*time.Second, 10*time.Millisecond)
		assert.Len(recB.TelemetryPosts(), 1)
	})
}

func TestCLIUseReportsAgentActivityForSkillMarkedCommands(t *testing.T) {
	clitest.ResetCLIUse(t)
	md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)
	md.State.Mu.Lock()
	md.State.Jobs[1] = &storage.ReviewJob{ID: 1, GitRef: "abc123", Agent: "test", Status: storage.JobStatusDone}
	md.State.Reviews["abc123"] = &storage.Review{ID: 1, JobID: 1, Agent: "test", Output: "No issues found."}
	md.State.Mu.Unlock()

	for _, tc := range []struct {
		name   string
		marked []string
		plain  []string
	}{
		{
			name:   "show",
			marked: []string{"show", "--from-skill", "--job", "1", "--json"},
			plain:  []string{"show", "--job", "1", "--json"},
		},
		{
			name:   "comment",
			marked: []string{"comment", "--from-skill", "--commenter", "roborev-fix", "--job", "1", "-m", "checked"},
			plain:  []string{"comment", "--commenter", "roborev-fix", "--job", "1", "-m", "checked"},
		},
		{
			name:   "close",
			marked: []string{"close", "--from-skill", "1"},
			plain:  []string{"close", "1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			rec.Reset()
			marked := runCLIFresh(t, true, append(tc.marked, "--server", md.Server.URL)...)
			markedBusiness := rec.BusinessPaths()
			// Activity reporting crosses the test-server socket.
			require.Eventually(t, func() bool { return len(rec.TelemetryPosts()) == 1 }, 5*time.Second, 10*time.Millisecond)
			require.Len(t, rec.TelemetryPosts(), 1)
			assert.Contains(rec.AllPaths(), "POST "+daemon.TelemetryAgentCallPath)

			rec.Reset()
			plain := runCLIFresh(t, true, append(tc.plain, "--server", md.Server.URL)...)
			require.NoError(t, marked.err)
			require.NoError(t, plain.err)
			// Activity reporting crosses the test-server socket.
			require.Eventually(t, func() bool { return len(rec.TelemetryPosts()) == 1 }, 5*time.Second, 10*time.Millisecond)
			assert.Len(rec.TelemetryPosts(), 1)
			assert.Equal(plain.stdout, marked.stdout)
			assert.Equal(plain.stderr, marked.stderr)
			assert.Equal(rec.BusinessPaths(), markedBusiness)
			assert.NotEmpty(markedBusiness)
		})
	}
}

func TestCLIUseWaitBoundsExit(t *testing.T) {
	clitest.ResetCLIUse(t)
	synctest.Test(t, func(t *testing.T) {
		var deadline time.Time
		var hasDeadline bool
		release := make(chan struct{})
		session.CLIUsePost = func(ctx context.Context, _ *http.Client, _, _ string) {
			deadline, hasDeadline = ctx.Deadline()
			<-release
		}
		start := time.Now()
		ep := daemon.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7373"}
		session.ObserveCLIUse(ep, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status", nil), &http.Response{StatusCode: http.StatusOK})
		session.WaitCLIUse()
		synctest.Wait()

		assert.Equal(t, 50*time.Millisecond, time.Since(start))
		require.True(t, hasDeadline)
		assert.Equal(t, start.Add(time.Second), deadline)
		close(release)
		synctest.Wait()
		clitest.ClearCLIUseState()
	})
}

func TestMCPActivity(t *testing.T) {
	t.Run("enabled", func(t *testing.T) {
		clitest.ResetCLIUse(t)
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			var deadline time.Time
			var hasDeadline bool
			session.CLIAgentPost = func(ctx context.Context, _ *http.Client, url string) {
				assert.Equal(t, "http://127.0.0.1:7373"+daemon.TelemetryAgentCallPath, url)
				deadline, hasDeadline = ctx.Deadline()
				<-release
			}
			start := time.Now()
			session.ReportMCPActivity(t.Context(), daemon.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7373"})
			assert.Equal(t, time.Duration(0), time.Since(start))
			session.WaitCLIUse()
			assert.Equal(t, 50*time.Millisecond, time.Since(start))
			synctest.Wait()
			require.True(t, hasDeadline)
			assert.Equal(t, start.Add(time.Second), deadline)
			close(release)
			synctest.Wait()
			clitest.ClearCLIUseState()
		})
	})
	t.Run("opted out", func(t *testing.T) {
		clitest.ResetCLIUse(t)
		counts := clitest.StubStartupSeams(t)
		session.CLITelemetryEnabled = func() bool { return false }
		calls := 0
		session.CLIAgentPost = func(context.Context, *http.Client, string) { calls++ }
		session.ReportMCPActivity(t.Context(), daemon.DaemonEndpoint{})
		session.WaitCLIUse()
		assert.Zero(t, calls)
		assert.Equal(t, [5]int32{}, counts.Snapshot())
	})
}

func TestCoreActionCloseOutputStream(t *testing.T) {
	clitest.ResetCLIUse(t)
	md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)
	ep := clitest.MustParseEndpoint(t, md.Server.URL)
	session.CLIUseEndpoint.Store(&ep)
	stdout, stderr := clitest.CaptureStdoutStderr(t, func() {
		session.CLIOutputIsTerminal = func(out io.Writer) bool { return out == os.Stdout }
		cmd := closeCmd()
		cmd.SetOut(io.Discard)
		cmd.SetContext(t.Context())
		cmd.SetArgs([]string{"1"})
		require.NoError(t, cmd.Execute())
	})
	assert.Equal(t, "Job 1 closed\n", stdout)
	assert.Empty(t, stderr)
	// Telemetry crosses a test-server socket and can outlive the exit wait.
	require.Eventually(t, func() bool { return len(rec.TelemetryPosts()) == 1 }, 5*time.Second, 10*time.Millisecond)
	posts := rec.TelemetryPosts()
	require.Len(t, posts, 1)
	assert.JSONEq(t, `{"event":"review_closed","properties":{"surface":"cli"}}`, posts[0].Body)
}

func TestCoreActionDefaultOutputStreams(t *testing.T) {
	for _, stdoutTerminal := range []bool{false, true} {
		t.Run(strconv.FormatBool(stdoutTerminal), func(t *testing.T) {
			clitest.ResetCLIUse(t)
			md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)
			job := &storage.ReviewJob{ID: 1, JobType: storage.JobTypeCompact}
			md.State.Reviews["abc123"] = &storage.Review{ID: 1, JobID: 1, Output: "Consolidated findings", VerdictBool: new(1), Job: job}
			ep := clitest.MustParseEndpoint(t, md.Server.URL)
			session.CLIUseEndpoint.Store(&ep)
			stdout, stderr := clitest.CaptureStdoutStderr(t, func() {
				session.CLIOutputIsTerminal = func(out io.Writer) bool {
					return stdoutTerminal && out == os.Stdout || !stdoutTerminal && out == os.Stderr
				}
				cmd := &cobra.Command{}
				require.Nil(t, cmd.Context())
				require.NoError(t, session.ShowReview(cmd, ep, 1, false, false))
			})
			assert.Empty(t, stderr)
			assert.Contains(t, stdout, "Consolidated findings")
			if !stdoutTerminal {
				clitest.DrainCLIReports()
				assert.Empty(t, rec.TelemetryPosts())
			} else {
				// Telemetry crosses a test-server socket and can outlive the exit wait.
				require.Eventually(t, func() bool { return len(rec.TelemetryPosts()) == 1 }, 5*time.Second, 10*time.Millisecond)
				require.Len(t, rec.TelemetryPosts(), 1)
				assert.Contains(t, rec.TelemetryPosts()[0].Body, `"review_viewed"`)
			}
		})
	}
}

func TestCoreActionRemoteLocalFallback(t *testing.T) {
	for _, mode := range []string{"running", "missing", "timeout", "opt-out", "skill", "redirected", "latest observed"} {
		t.Run(mode, func(t *testing.T) {
			clitest.ResetCLIUse(t)
			md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)
			lifecycle.ParsedServerEndpoint = &daemon.DaemonEndpoint{Network: "https", Address: "remote.example.com"}
			session.CLITelemetryEnabled = func() bool { return mode != "opt-out" }
			session.FromSkill = mode == "skill"
			original := lifecycle.GetAnyRunningDaemonForStart
			t.Cleanup(func() { lifecycle.GetAnyRunningDaemonForStart = original })
			calls := 0
			lifecycle.GetAnyRunningDaemonForStart = func(ctx context.Context) (*daemon.RuntimeInfo, error) {
				calls++
				if mode == "timeout" {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				if mode == "missing" {
					return nil, os.ErrNotExist
				}
				return &daemon.RuntimeInfo{Network: "tcp", Address: strings.TrimPrefix(md.Server.URL, "http://")}, nil
			}
			cmd, out := clitest.NewTestCmd(t)
			session.CLIOutputIsTerminal = func(w io.Writer) bool { return mode != "redirected" && w == out }
			if mode == "latest observed" {
				session.CLIUsePost = func(context.Context, *http.Client, string, string) {}
				second, secondPosts := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)
				for _, server := range []string{md.Server.URL, second.Server.URL} {
					session.ObserveCLIUse(clitest.MustParseEndpoint(t, server), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/jobs", nil), &http.Response{StatusCode: http.StatusOK})
				}
				session.WaitCLIUse()
				assert.Empty(t, rec.TelemetryPosts())
				md.Server.Close()
				rec = secondPosts
			}
			session.ReportActionOutput(cmd.OutOrStdout(), "review_viewed")
			clitest.DrainCLIReports()
			if mode == "running" || mode == "latest observed" {
				require.Len(t, rec.TelemetryPosts(), 1)
				assert.JSONEq(t, `{"event":"review_viewed","properties":{"surface":"cli"}}`, rec.TelemetryPosts()[0].Body)
			} else {
				assert.Empty(t, rec.TelemetryPosts())
			}
			if mode == "latest observed" || mode == "opt-out" || mode == "skill" || mode == "redirected" {
				assert.Zero(t, calls)
			} else {
				assert.Equal(t, 1, calls)
			}
		})
	}
}

func TestCoreActionCompactWait(t *testing.T) {
	setupFastPolling(t)
	for _, mode := range []string{"terminal", "quiet"} {
		t.Run(mode, func(t *testing.T) {
			clitest.ResetCLIUse(t)
			md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)
			job := &storage.ReviewJob{ID: 1, GitRef: "abc123", Status: storage.JobStatusDone, JobType: storage.JobTypeCompact}
			output := "Consolidated findings"
			md.State.Jobs[1] = job
			md.State.Reviews["abc123"] = &storage.Review{ID: 1, JobID: 1, Output: output, Job: job}
			clitest.PatchServerAddr(t, md.Server.URL)
			ep := clitest.MustParseEndpoint(t, md.Server.URL)
			session.CLIUseEndpoint.Store(&ep)
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			cmd.SetOut(&out)
			session.CLIOutputIsTerminal = func(w io.Writer) bool { return w == nil || w == &out }
			require.NoError(t, waitForConsolidation(t.Context(), cmd, 1, compactOptions{quiet: mode == "quiet"}))
			if mode == "quiet" {
				assert.Empty(t, out.String())
			} else {
				assert.Equal(t, output, out.String())
			}
			if mode == "terminal" {
				// The report can outlive the exit wait and crosses a test-server socket.
				require.Eventually(t, func() bool { return len(rec.TelemetryPosts()) == 1 }, 5*time.Second, 10*time.Millisecond)
				assert.JSONEq(t, `{"event":"review_viewed","properties":{"surface":"cli"}}`, rec.TelemetryPosts()[0].Body)
			} else {
				clitest.DrainCLIReports()
				assert.Empty(t, rec.TelemetryPosts())
			}
		})
	}
}

func TestCoreActionDeliverySurvivesCommandReturn(t *testing.T) {
	clitest.ResetCLIUse(t)
	bodies := make(chan string, 1)
	returned := make(chan struct{})
	releaseResponse := sync.OnceFunc(func() { close(returned) })
	defer releaseResponse()
	var accepted atomic.Int32
	daemon.SetClientResponseObserver(func(_ daemon.DaemonEndpoint, r *http.Request, resp *http.Response) {
		if r.URL.Path == daemon.TelemetryEventsPath && resp.StatusCode == http.StatusAccepted {
			accepted.Add(1)
		}
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- string(body)
		// Hold the response until the command context has been canceled on return.
		<-returned
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	ep := clitest.MustParseEndpoint(t, server.URL)
	session.CLIUseEndpoint.Store(&ep)
	var out bytes.Buffer
	session.CLIOutputIsTerminal = func(w io.Writer) bool { return w == &out }
	cmd := &cobra.Command{Run: func(cmd *cobra.Command, _ []string) {
		ctx, cancel := context.WithCancel(cmd.Context())
		defer cancel()
		cmd.SetContext(ctx)
		session.ReportActionOutput(cmd.OutOrStdout(), "finding_fixed")
	}}
	cmd.SetContext(t.Context())
	cmd.SetOut(&out)
	require.NoError(t, cmd.Execute())
	require.ErrorIs(t, cmd.Context().Err(), context.Canceled)
	releaseResponse()
	// The observer runs after the telemetry response crosses the test-server socket.
	require.Eventually(t, func() bool { return accepted.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, int32(1), accepted.Load())
	require.Len(t, bodies, 1)
	assert.JSONEq(t, `{"event":"finding_fixed","properties":{"surface":"cli"}}`, <-bodies)
}

func TestCLIActionHonorsDisabledReceipt(t *testing.T) {
	clitest.ResetCLIUse(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"status":"disabled"}`)
	}))
	t.Cleanup(srv.Close)
	ep := clitest.MustParseEndpoint(t, srv.URL)
	session.ObserveCLIUse(ep, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/jobs", nil), &http.Response{StatusCode: http.StatusOK})
	clitest.DrainCLIReports()
	session.ReportMCPActivity(t.Context(), ep)
	clitest.DrainCLIReports()
	session.CLIOutputIsTerminal = func(io.Writer) bool { return true }
	session.ReportActionOutput(io.Discard, telemetry.EventReviewViewed)
	clitest.DrainCLIReports()
	assert.Equal(t, int32(1), calls.Load())
}

func TestMCPKeepsConsentAtProcessStart(t *testing.T) {
	if os.Getenv("ROBOREV_TEST_DAEMON_TELEMETRY") != "1" {
		executable, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestMCPKeepsConsentAtProcessStart$")
		cmd.Env = append(os.Environ(), "ROBOREV_TEST_DAEMON_TELEMETRY=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	clitest.ResetCLIUse(t)
	testutil.SetTelemetryReleaseEnv(t)
	t.Setenv(telemetry.EnabledEnv, "1")
	t.Setenv(telemetry.GenericEnabledEnv, "1")
	session.SnapshotCLIConsent()
	t.Setenv(telemetry.GenericEnabledEnv, "0")
	var calls atomic.Int32
	session.CLIAgentPost = func(context.Context, *http.Client, string) { calls.Add(1) }
	session.ReportMCPActivity(t.Context(), daemon.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7373"})
	session.WaitCLIUse()
	assert.Equal(t, int32(1), calls.Load())
	session.SnapshotCLIConsent()
	session.ReportMCPActivity(t.Context(), daemon.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7373"})
	session.WaitCLIUse()
	assert.Equal(t, int32(1), calls.Load())
}
