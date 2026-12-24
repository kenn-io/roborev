package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// TestMCPServeSpeaksProtocolOverStdio drives the real serve command over the
// process stdio against a mock daemon, proving stdout carries only protocol
// frames and tools read through the daemon HTTP API.
func TestMCPServeSpeaksProtocolOverStdio(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	clitest.ResetCLIUse(t)
	md, rec := clitest.NewCLIUseDaemon(t, clitest.MockRefineHooks{}, nil)
	md.State.Jobs[42] = &storage.ReviewJob{ID: 42, GitRef: "abc", Agent: "codex", JobType: "review", Status: storage.JobStatusDone, Prompt: "secret"}

	stdinR, stdinW, err := os.Pipe()
	require.NoError(err)
	stdoutR, stdoutW, err := os.Pipe()
	require.NoError(err)
	origStdin, origStdout, origLifecycle := os.Stdin, os.Stdout, cli.LifecycleOut
	os.Stdin, os.Stdout = stdinR, stdoutW
	t.Cleanup(func() {
		os.Stdin, os.Stdout, cli.LifecycleOut = origStdin, origStdout, origLifecycle
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stderr bytes.Buffer
	cmd := MCPCmd()
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"serve"})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: stdoutR, Writer: stdinW}, nil)
	require.NoError(err)

	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "roborev_list_jobs"})
	require.NoError(err)
	require.False(result.IsError, "%v", result.Content)
	text := result.Content[0].(*mcp.TextContent).Text
	assert.Contains(text, `"id":42`)
	assert.NotContains(text, "secret")
	// Wall-clock wait: asynchronous telemetry crosses the mock daemon's TCP socket.
	require.Eventually(func() bool { return len(rec.TelemetryPosts()) == 1 }, time.Second, time.Millisecond)
	assert.Contains(rec.AllPaths(), "POST "+daemonapi.TelemetryAgentCallPath)

	require.NoError(session.Close())
	_ = stdinW.Close()
	var serveErr error
	// Wall-clock wait: MCP subprocess stdio delivery.
	require.Eventually(func() bool {
		select {
		case serveErr = <-done:
			return true
		default:
			return false
		}
	}, 10*time.Second, 50*time.Millisecond, "mcp serve did not exit after stdin closed")
	require.NoError(serveErr)
	assert.NotContains(stderr.String(), "Error")
}

func stubMCPStatusDiscovery(
	t *testing.T,
	runtimes []*daemonapi.RuntimeInfo,
	probe func(daemonapi.DaemonEndpoint, time.Duration) (*daemonapi.PingInfo, error),
) {
	t.Helper()
	origList, origProbe, origStale := mcpStatusListRuntimes, mcpStatusProbe, mcpStatusRuntimeStale
	mcpStatusListRuntimes = func() ([]*daemonapi.RuntimeInfo, error) { return runtimes, nil }
	mcpStatusProbe = probe
	// Synthetic PIDs are not real processes; tests opt into staleness.
	mcpStatusRuntimeStale = func(*daemonapi.RuntimeInfo) bool { return false }
	t.Cleanup(func() {
		mcpStatusListRuntimes, mcpStatusProbe, mcpStatusRuntimeStale = origList, origProbe, origStale
	})
	clitest.PatchServerAddr(t, "")
}

func TestMCPStatusListsAdvertisedListeners(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	stubMCPStatusDiscovery(t,
		[]*daemonapi.RuntimeInfo{
			{PID: 11, Network: "tcp", Address: "127.0.0.1:7373"},
			{PID: 12, Network: "tcp", Address: "127.0.0.1:7374"},
			{PID: 13, Network: "tcp", Address: "127.0.0.1:7375"},
		},
		func(ep daemonapi.DaemonEndpoint, _ time.Duration) (*daemonapi.PingInfo, error) {
			switch ep.Address {
			case "127.0.0.1:7373":
				return &daemonapi.PingInfo{OK: true, PID: 11, MCPURL: "http://127.0.0.1:7373/mcp"}, nil
			case "127.0.0.1:7374":
				// MCP disabled on this daemon.
				return &daemonapi.PingInfo{OK: true, PID: 12}, nil
			default:
				// Stale record: a different process answers on the port.
				return &daemonapi.PingInfo{OK: true, PID: 99, MCPURL: "http://127.0.0.1:7375/mcp"}, nil
			}
		})

	var out bytes.Buffer
	cmd := MCPCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"status", "--json"})
	require.NoError(cmd.Execute())

	var listeners []mcpListenerStatus
	require.NoError(json.Unmarshal(out.Bytes(), &listeners))
	assert.Equal([]mcpListenerStatus{{
		PID: 11, Transport: "http",
		URL: "http://127.0.0.1:7373/mcp", BackendURL: "http://127.0.0.1:7373",
	}}, listeners)

	out.Reset()
	cmd = MCPCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"status"})
	require.NoError(cmd.Execute())
	assert.Equal("MCP http://127.0.0.1:7373/mcp (pid 11, daemon http://127.0.0.1:7373)\n", out.String())
}

func TestMCPStatusListsAuthenticatedDaemon(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	const key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`auth_key = "`+key+`"`), 0o600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"service":"roborev","pid":11,"mcp_url":"http://%s/mcp"}`, r.Host)
	}))
	defer server.Close()
	address := strings.TrimPrefix(server.URL, "http://")
	stubMCPStatusDiscovery(t, []*daemonapi.RuntimeInfo{{PID: 11, Network: "tcp", Address: address}}, daemonapi.ProbeDaemonPing)

	listeners, err := discoverMCPListeners(time.Second)
	require.NoError(t, err)
	assert.Equal(t, []mcpListenerStatus{{
		PID: 11, Transport: "http", URL: server.URL + "/mcp", BackendURL: server.URL,
	}}, listeners)
}

func TestMCPStatusProbesSocketFirst(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket endpoints are not published on Windows")
	}
	var probed []string
	stubMCPStatusDiscovery(t,
		[]*daemonapi.RuntimeInfo{{
			PID: 11, Network: "tcp", Address: "127.0.0.1:7373",
			AlternateNetwork: "unix", AlternateAddress: "/tmp/rr-mcp-status/d.sock",
		}},
		func(ep daemonapi.DaemonEndpoint, _ time.Duration) (*daemonapi.PingInfo, error) {
			probed = append(probed, ep.Address)
			return &daemonapi.PingInfo{OK: true, PID: 11, MCPURL: "http://127.0.0.1:7373/mcp"}, nil
		})

	listeners, err := discoverMCPListeners(time.Second)
	require.NoError(t, err)
	assert.Equal(t, []string{"/tmp/rr-mcp-status/d.sock"}, probed, "the socket answers, so TCP is never probed")
	assert.Equal(t, []mcpListenerStatus{{
		PID: 11, Transport: "http", URL: "http://127.0.0.1:7373/mcp", BackendURL: "http://127.0.0.1:7373",
	}}, listeners)
}

func TestMCPStatusSkipsStaleRecordsBeforeProbing(t *testing.T) {
	var probed []string
	stubMCPStatusDiscovery(t,
		[]*daemonapi.RuntimeInfo{
			{PID: 11, Network: "tcp", Address: "127.0.0.1:7373"},
			{PID: 12, Network: "tcp", Address: "127.0.0.1:7374"},
		},
		func(ep daemonapi.DaemonEndpoint, _ time.Duration) (*daemonapi.PingInfo, error) {
			probed = append(probed, ep.Address)
			return &daemonapi.PingInfo{OK: true, PID: 12, MCPURL: "http://127.0.0.1:7374/mcp"}, nil
		})
	// PID 11 crashed; another account may now hold its port.
	mcpStatusRuntimeStale = func(rt *daemonapi.RuntimeInfo) bool { return rt.PID == 11 }

	listeners, err := discoverMCPListeners(time.Second)
	require.NoError(t, err)
	assert.Equal(t, []string{"127.0.0.1:7374"}, probed, "a stale record's port must not receive the key")
	assert.Len(t, listeners, 1)
}

func TestMCPStatusReportsEmptyListWithoutListeners(t *testing.T) {
	stubMCPStatusDiscovery(t, nil, func(daemonapi.DaemonEndpoint, time.Duration) (*daemonapi.PingInfo, error) {
		return nil, errors.New("unreachable")
	})

	var out bytes.Buffer
	cmd := MCPCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"status", "--json"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "[]\n", out.String())

	out.Reset()
	cmd = MCPCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"status"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "No HTTP MCP listeners are running.\n", out.String())
}

func TestMCPStatusHonorsServerFlag(t *testing.T) {
	var probed []string
	stubMCPStatusDiscovery(t,
		[]*daemonapi.RuntimeInfo{{PID: 11, Network: "tcp", Address: "127.0.0.1:7373"}},
		func(ep daemonapi.DaemonEndpoint, _ time.Duration) (*daemonapi.PingInfo, error) {
			probed = append(probed, ep.Address)
			return &daemonapi.PingInfo{OK: true, PID: 5, MCPURL: "http://" + ep.Address + "/mcp"}, nil
		})
	clitest.PatchServerAddr(t, "127.0.0.1:9999")

	var out bytes.Buffer
	cmd := MCPCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"status", "--json"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, []string{"127.0.0.1:9999"}, probed)
	assert.Contains(t, out.String(), `"backend_url":"http://127.0.0.1:9999"`)
}

func TestMCPServeDoesNotStartDaemonForExplicitServer(t *testing.T) {
	origProbe := mcpProbeDaemon
	var probed []string
	mcpProbeDaemon = func(ep daemonapi.DaemonEndpoint, _ time.Duration) (*daemonapi.PingInfo, error) {
		probed = append(probed, ep.Address)
		return nil, errors.New("connection refused")
	}
	t.Cleanup(func() { mcpProbeDaemon = origProbe })
	clitest.PatchServerAddr(t, "127.0.0.1:9999")

	err := ensureMCPDaemon()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not started automatically")
	assert.Equal(t, []string{"127.0.0.1:9999"}, probed)
}

func TestMCPServeRejectsStaleExplicitServer(t *testing.T) {
	origProbe := mcpProbeDaemon
	mcpProbeDaemon = func(daemonapi.DaemonEndpoint, time.Duration) (*daemonapi.PingInfo, error) {
		return &daemonapi.PingInfo{OK: true, Service: "roborev", Version: "v0.0.1-stale", PID: 7}, nil
	}
	t.Cleanup(func() { mcpProbeDaemon = origProbe })
	clitest.PatchServerAddr(t, "127.0.0.1:9999")

	err := ensureMCPDaemon()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "v0.0.1-stale")
	assert.Contains(t, err.Error(), "restart")

	t.Setenv("ROBOREV_SKIP_VERSION_CHECK", "1")
	require.NoError(t, ensureMCPDaemon())
}

func TestMCPStatusSkipsUnjudgedEndpoints(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	rec := testutil.UnknownRuntimeRecord("tcp", "127.0.0.1:12345")
	_, err := daemonapi.RuntimeStore().Write(rec)
	require.NoError(t, err)
	listeners, err := mcpStatusListRuntimes()
	require.NoError(t, err)
	assert.Empty(t, listeners)
}
