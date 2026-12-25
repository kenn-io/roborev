package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/testenv"
)

func TestWaitForGracefulDaemonExitHasNoTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var dead atomic.Bool
		var returned atomic.Bool
		go func() {
			waitForGracefulDaemonExit(time.Second, dead.Load)
			returned.Store(true)
		}()

		time.Sleep(time.Hour)
		synctest.Wait()
		assert.False(t, returned.Load())

		dead.Store(true)
		time.Sleep(time.Second)
		synctest.Wait()
		assert.True(t, returned.Load())
	})
}

const (
	defaultTestPort = 7373
	defaultTestAddr = "127.0.0.1:7373"
)

type runtimeData struct {
	PID     int    `json:"pid"`
	Address string `json:"address"`
	Version string `json:"version"`
}

// createRuntimeFile creates a daemon runtime JSON file in dir. If data is
// nil a valid default is generated from pid.
func createRuntimeFile(t *testing.T, dir string, pid int, data *runtimeData) string {
	t.Helper()
	if data == nil {
		data = &runtimeData{
			PID:     pid,
			Address: defaultTestAddr,
			Version: "test",
		}
	}
	bytes, err := json.Marshal(data)
	require.NoError(t, err, "Failed to marshal runtime data")
	path := filepath.Join(dir, fmt.Sprintf("daemon.%d.json", pid))
	require.NoError(t, os.WriteFile(path, bytes, 0o644))
	return path
}

// startMockDaemon starts an httptest server with an http.ServeMux and returns the
// "host:port" address and the mux. The server is closed automatically when the test ends.
func startMockDaemon(t *testing.T) (string, *http.ServeMux) {
	t.Helper()
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://"), mux
}

// mockIdentifyProcess replaces the global identifyProcess function with mock
// for the duration of the test. Not safe for use with t.Parallel().
func mockIdentifyProcess(t *testing.T, mock func(int) processIdentity) {
	t.Helper()
	orig := identifyProcess
	identifyProcess = mock
	t.Cleanup(func() { identifyProcess = orig })
}

// otherProcessIdentity returns another live process's identity. A record for
// this test process that carries it reads as a reused PID.
func otherProcessIdentity(t *testing.T) kitdaemon.ProcessIdentity {
	t.Helper()
	identity, ok := kitdaemon.ReadProcessIdentity(os.Getppid())
	if !ok {
		t.Skip("parent process identity unavailable")
	}
	return identity
}

// A daemon started from a renamed build fails the command-line check, so a saved
// identity or an answered ping must keep that check from running. A daemon that
// saved no identity and misses its ping is asked to stop when its command line
// shows it is a daemon.
func TestRenamedDaemonKeepsRecordAndReceivesShutdown(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity string // "" keeps the matching one
		pings    bool
		command  processIdentity
	}{
		{name: "matching identity", command: processNotRoborev},
		{name: "uncomparable identity", identity: "other-format", pings: true, command: processNotRoborev},
		{name: "no identity, answers ping", identity: "none", pings: true, command: processNotRoborev},
		{name: "no identity, roborev command line, misses ping", identity: "none", command: processIsRoborev},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testenv.SetDataDir(t)
			key := strings.Repeat("0123456789abcdef", 4)
			writeAuthClientConfig(t, key)
			mockIdentifyProcess(t, func(int) processIdentity { return tc.command })
			addr, mux := startMockDaemon(t)
			var shutdowns atomic.Int32
			mux.HandleFunc("/api/shutdown", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer "+key, r.Header.Get("Authorization"))
				shutdowns.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
			})
			rec := kitdaemon.NewRuntimeRecord(
				daemonServiceName, "test", DaemonEndpoint{Network: "tcp", Address: addr}.kitEndpoint(),
			)
			switch tc.identity {
			case "":
			case "none":
				rec.ProcessIdentity, rec.ProcessIdentityV2 = "", ""
			default:
				rec.ProcessIdentity, rec.ProcessIdentityV2 = kitdaemon.ProcessIdentity(tc.identity), ""
			}
			if tc.pings {
				mux.HandleFunc("/api/ping", func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprintf(w, `{"ok":true,"service":"roborev","pid":%d}`, os.Getpid())
				})
			}
			path, err := runtimeStore().Write(rec)
			require.NoError(t, err)

			if tc.pings {
				found, err := GetAnyRunningDaemon()
				require.NoError(t, err)
				assert.Equal(t, os.Getpid(), found.PID)
			}
			assert.Zero(t, CleanupZombieDaemons(DaemonEndpoint{}))
			runtimes, err := ListAllRuntimes()
			require.NoError(t, err)
			require.Len(t, runtimes, 1)

			require.ErrorIs(t, KillDaemon(runtimes[0]), ErrDaemonAccessDenied)
			assert.EqualValues(t, 1, shutdowns.Load())
			assert.FileExists(t, path)
		})
	}
}

// Another program can hold the PID of a leftover record that saved no identity,
// and listen at its address. It gets no auth_key and no shutdown request. A
// config or permission error proves nothing about it, so the record stays.
func TestKillDaemonWithholdsAuthKeyFromAnotherProgram(t *testing.T) {
	key := `auth_key = "` + strings.Repeat("0123456789abcdef", 4) + `"`
	for _, tc := range []struct {
		name   string
		config string
		status int
		socket bool  // answer on a Unix socket; the TCP address is closed
		want   error // nil removes the record
	}{
		{name: "not a daemon", config: key, status: http.StatusNotFound},
		{name: "rejects the ping", config: key, status: http.StatusUnauthorized, want: ErrDaemonAccessDenied},
		{name: "rejects the first of two endpoints", config: key, status: http.StatusUnauthorized, socket: true, want: ErrDaemonAccessDenied},
		{name: "unreadable config", config: "invalid = [", status: http.StatusNotFound, want: ErrClientConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testenv.SetDataDir(t)
			require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(tc.config), 0o600))
			mockIdentifyProcess(t, func(int) processIdentity { return processNotRoborev })
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Empty(t, r.Header.Get("Authorization"))
				assert.Equal(t, "/api/ping", r.URL.Path)
				w.WriteHeader(tc.status)
			}))
			rec := kitdaemon.RuntimeRecord{PID: os.Getpid(), Network: "tcp"}
			if tc.socket {
				if runtime.GOOS == "windows" {
					t.Skip("publishes no Unix socket")
				}
				dir, err := os.MkdirTemp("", "rr")
				require.NoError(t, err)
				t.Cleanup(func() { _ = os.RemoveAll(dir) })
				socket := filepath.Join(dir, "d.sock")
				require.NoError(t, server.Listener.Close())
				server.Listener, err = (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
				require.NoError(t, err)
				rec.Address = "127.0.0.1:1"
				rec.Metadata = map[string]string{
					runtimeAlternateNetworkKey: "unix", runtimeAlternateAddressKey: socket,
				}
			} else {
				rec.Address = server.Listener.Addr().String()
			}
			server.Start()
			t.Cleanup(server.Close)
			path, err := runtimeStore().Write(rec)
			require.NoError(t, err)
			runtimes, err := ListAllRuntimes()
			require.NoError(t, err)
			require.Len(t, runtimes, 1)

			err = KillDaemon(runtimes[0])

			if tc.want == nil {
				require.NoError(t, err)
				assert.NoFileExists(t, path)
				return
			}
			require.ErrorIs(t, err, tc.want)
			assert.FileExists(t, path)
		})
	}
}

// startWithCommandLine starts a process whose command line ends in args, and
// which runs until the returned function is called and lingers briefly after.
func startWithCommandLine(t *testing.T, args ...string) (int, func()) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses sh to choose a process's command line")
	}
	cmd := exec.CommandContext(t.Context(), "sh", append([]string{"-c", "echo ready; read -r line; sleep 0.3"}, args...)...)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	// Output shows the child has its own command line.
	_, err = bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	// Reap the child as soon as it exits, so it stops counting as alive.
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	stop := func() { _ = stdin.Close() }
	t.Cleanup(func() {
		stop()
		<-exited
	})
	return cmd.Process.Pid, stop
}

// Another program that also takes "daemon run" can hold a leftover record's
// PID. Nothing answers, so the record goes and startup is not blocked.
func TestCleanupRemovesRecordHeldByAnotherDaemonRun(t *testing.T) {
	testenv.SetDataDir(t)
	pid, _ := startWithCommandLine(t, "kata", "daemon", "run")
	addr, _ := startMockDaemon(t)
	path, err := runtimeStore().Write(kitdaemon.RuntimeRecord{PID: pid, Network: "tcp", Address: addr})
	require.NoError(t, err)

	assert.Equal(t, 1, CleanupZombieDaemons(DaemonEndpoint{}))
	assert.NoFileExists(t, path)
}

func TestKillDaemonStopsWaitingWhenPIDIsReused(t *testing.T) {
	testenv.SetDataDir(t)
	reused := otherProcessIdentity(t)
	addr, mux := startMockDaemon(t)
	ep := DaemonEndpoint{Network: "tcp", Address: addr}
	path, err := runtimeStore().Write(kitdaemon.NewRuntimeRecord(daemonServiceName, "test", ep.kitEndpoint()))
	require.NoError(t, err)
	runtimes, err := ListAllRuntimes()
	require.NoError(t, err)
	require.Len(t, runtimes, 1)

	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"ok":true,"service":"roborev","pid":%d}`, os.Getpid())
	})
	// The daemon exits, and a replacement reuses its PID and publishes its
	// record at the same path.
	mux.HandleFunc("/api/shutdown", func(http.ResponseWriter, *http.Request) {
		runtimes[0].processIdentity, runtimes[0].processIdentityV2 = "", reused
		_, err := runtimeStore().Write(kitdaemon.NewRuntimeRecord(daemonServiceName, "next", ep.kitEndpoint()))
		assert.NoError(t, err)
	})

	require.NoError(t, KillDaemon(runtimes[0]))
	assert.FileExists(t, path)
}

func TestKillDaemonWaitsForAcceptedDaemonToExit(t *testing.T) {
	testenv.SetDataDir(t)
	pid, stop := startWithCommandLine(t, "roborev", "daemon", "run")
	addr, mux := startMockDaemon(t)
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"ok":true,"service":"roborev","pid":%d}`, pid)
	})
	var shutdowns atomic.Int32
	mux.HandleFunc("/api/shutdown", func(http.ResponseWriter, *http.Request) {
		shutdowns.Add(1)
		// The daemon accepts, then takes a moment to exit.
		stop()
	})

	require.NoError(t, KillDaemon(&RuntimeInfo{PID: pid, Network: "tcp", Address: addr}))
	assert.False(t, kitdaemon.ProcessAlive(pid), "returned while the daemon was still running")
	assert.EqualValues(t, 1, shutdowns.Load())
}

func TestFindAvailablePort(t *testing.T) {
	// Test finding an available port
	addr, port, err := FindAvailablePort(t.Context(), defaultTestAddr)
	require.NoError(t, err, "FindAvailablePort failed")

	assert.NotEmpty(t, addr)
	assert.GreaterOrEqual(t, port, defaultTestPort)
}

func TestFindAvailablePort_Ephemeral(t *testing.T) {
	// Test finding an available port with ephemeral :0
	addr, port, err := FindAvailablePort(t.Context(), "127.0.0.1:0")
	require.NoError(t, err, "FindAvailablePort failed for ephemeral port")

	assert.NotEmpty(t, addr)
	assert.NotEqual(t, 0, port)
	expectedAddr := fmt.Sprintf("127.0.0.1:%d", port)
	assert.Equal(t, expectedAddr, addr)
}

func TestFindAvailablePort_IPv6Loopback(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback not available: %v", err)
	}
	ln.Close()

	addr, port, err := FindAvailablePort(t.Context(), "[::1]:0")
	require.NoError(t, err, "FindAvailablePort failed for IPv6 loopback")

	host, portText, err := net.SplitHostPort(addr)
	require.NoError(t, err, "returned address %q is invalid: %v", addr, err)
	require.Equal(t, "::1", host)
	require.False(t, portText == "0" || port == 0, "expected an assigned port, got addr=%q port=%d", addr, port)
}

func TestRuntimeInfoReadWrite(t *testing.T) {
	testenv.SetDataDir(t)

	t.Run("WriteAndRead", func(t *testing.T) {
		// Write runtime info
		alternate := DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7374"}
		err := WriteRuntime(
			DaemonEndpoint{Network: "tcp", Address: defaultTestAddr},
			&alternate,
			"test-version",
			nil,
		)
		require.NoError(t, err, "WriteRuntime failed")

		// Read it back
		info, err := ReadRuntime()
		require.NoError(t, err, "ReadRuntime failed")

		assert.Equal(t, defaultTestAddr, info.Address)
		assert.NotEqual(t, 0, info.PID)
		assert.Equal(t, "test-version", info.Version)
		assert.Equal(t, "tcp", info.AlternateNetwork)
		assert.Equal(t, alternate.Address, info.AlternateAddress)
	})

	t.Run("Remove", func(t *testing.T) {
		// Remove it
		RemoveRuntime()

		// Should fail to read now
		_, err := ReadRuntime()
		assert.Error(t, err)
	})
}

func TestRuntimeInfoRoundTripsBrowserMetadata(t *testing.T) {
	testenv.SetDataDir(t)
	browser := &BrowserRuntimeInfo{
		Address:      "127.0.0.1:7400",
		Origin:       "https://reviews.example.com",
		WebBasePath:  "/roborev-ci",
		Capabilities: []string{"web-ui-v1", "web-session-v1"},
	}
	require.NoError(t, WriteRuntime(
		DaemonEndpoint{Network: "tcp", Address: defaultTestAddr}, nil, "test-version", browser,
	))
	info, err := ReadRuntime()
	require.NoError(t, err)
	assert.Equal(t, browser.Address, info.WebAddress)
	assert.Equal(t, browser.Origin, info.WebOrigin)
	assert.Equal(t, browser.WebBasePath, info.WebBasePath)
	assert.Equal(t, browser.Capabilities, info.WebCapabilities)

	raw, err := os.ReadFile(RuntimePath())
	require.NoError(t, err)
	for _, secret := range []string{"auth_token", "cookie", "csrf", "tab_token", "instance_id"} {
		assert.NotContains(t, strings.ToLower(string(raw)), secret)
	}
}

func TestWriteRuntimeRejectsInvalidBrowserBasePath(t *testing.T) {
	testenv.SetDataDir(t)
	err := WriteRuntime(
		DaemonEndpoint{Network: "tcp", Address: defaultTestAddr}, nil, "test-version",
		&BrowserRuntimeInfo{
			Address:     "127.0.0.1:7400",
			Origin:      "https://reviews.example.com",
			WebBasePath: "/roborev-ci/",
		},
	)
	require.ErrorContains(t, err, "trailing slash")
}

func TestWriteRuntimeRejectsInvalidBrowserCapabilities(t *testing.T) {
	testenv.SetDataDir(t)
	for _, capabilities := range [][]string{{""}, {" web-ui-v1"}, {"web-ui-v1", "web-ui-v1"}} {
		err := WriteRuntime(
			DaemonEndpoint{Network: "tcp", Address: defaultTestAddr}, nil, "test-version",
			&BrowserRuntimeInfo{Address: "127.0.0.1:7400", Origin: "http://127.0.0.1:7400", Capabilities: capabilities},
		)
		require.Error(t, err)
	}
}

func TestRuntimeInfoRoundTripsWebDisabledReason(t *testing.T) {
	testenv.SetDataDir(t)
	for _, reason := range []string{WebDisabledReasonConfig, WebDisabledReasonMissingAssets} {
		require.NoError(t, WriteRuntime(
			DaemonEndpoint{Network: "tcp", Address: defaultTestAddr}, nil, "test-version",
			&BrowserRuntimeInfo{DisabledReason: reason},
		))
		info, err := ReadRuntime()
		require.NoError(t, err)
		assert.Empty(t, info.WebOrigin)
		assert.Equal(t, reason, info.WebDisabledReason)
	}
}

func TestWriteRuntimeRejectsDisabledReasonWithListenerFields(t *testing.T) {
	testenv.SetDataDir(t)
	for _, browser := range []*BrowserRuntimeInfo{
		{Origin: "http://127.0.0.1:7400", DisabledReason: WebDisabledReasonMissingAssets},
		{Address: "127.0.0.1:7400", DisabledReason: WebDisabledReasonMissingAssets},
		{WebBasePath: "/roborev-ci", DisabledReason: WebDisabledReasonMissingAssets},
		{Capabilities: []string{"web-ui-v1"}, DisabledReason: WebDisabledReasonMissingAssets},
	} {
		err := WriteRuntime(
			DaemonEndpoint{Network: "tcp", Address: defaultTestAddr}, nil, "test-version", browser,
		)
		require.ErrorContains(t, err, "disabled reason")
	}
}

func TestRuntimeInfoIgnoresDisabledReasonAlongsideOrigin(t *testing.T) {
	rec := kitdaemon.NewRuntimeRecord(
		daemonServiceName, "test-version",
		DaemonEndpoint{Network: "tcp", Address: defaultTestAddr}.kitEndpoint(),
	)
	rec.Metadata = map[string]string{
		runtimeWebOriginKey:         "http://127.0.0.1:7400",
		runtimeWebDisabledReasonKey: WebDisabledReasonMissingAssets,
	}
	info := runtimeInfoFromRecord(rec)
	assert.Equal(t, "http://127.0.0.1:7400", info.WebOrigin)
	assert.Empty(t, info.WebDisabledReason)
}

func TestListAllRuntimesSkipsUnreadableFiles(t *testing.T) {
	// Skip on Windows where chmod 0000 doesn't block reads
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0000 doesn't block reads on Windows")
	}

	_ = testenv.SetDataDir(t)
	runtimeDir := runtimeStore().Dir
	require.NoError(t, os.MkdirAll(runtimeDir, 0o700))

	// Create a valid runtime file
	createRuntimeFile(t, runtimeDir, math.MaxInt32, nil)

	// Create an unreadable runtime file
	unreadablePath := createRuntimeFile(t, runtimeDir, math.MaxInt32-1, &runtimeData{
		PID:     math.MaxInt32 - 1,
		Address: "127.0.0.1:7374",
	})
	os.Chmod(unreadablePath, 0o000)
	t.Cleanup(func() { os.Chmod(unreadablePath, 0o644) })

	// Probe whether chmod 0000 actually blocks reads on this filesystem
	if f, probeErr := os.Open(unreadablePath); probeErr == nil {
		f.Close()
		t.Skip("filesystem does not enforce chmod 0000 read restrictions")
	}

	// ListAllRuntimes should return the readable entry without error
	runtimes, err := ListAllRuntimes()
	require.NoError(t, err, "ListAllRuntimes should not error on unreadable files")

	// Should have found the valid runtime
	require.Len(t, runtimes, 1, "Expected exactly 1 runtime, got %d", len(runtimes))
	assert.Equal(t, math.MaxInt32, runtimes[0].PID)
}

func TestIsLoopbackAddr(t *testing.T) {
	tests := []struct {
		addr string
		want bool
	}{
		// Valid loopback addresses
		{"127.0.0.1:7373", true},
		{"127.0.0.1:80", true},
		{"127.0.1.1:7373", true},
		{"localhost:7373", true},
		{"[::1]:7373", true},

		// Invalid/non-loopback
		{"192.168.1.1:7373", false},
		{"10.0.0.1:7373", false},
		{"8.8.8.8:7373", false},
		{"example.com:7373", false},
		{"", false},

		// Bypass attempts
		{"127.0.0.1.evil.com:80", false},   // Hostname that starts with 127
		{"127.0.0.1@evil.com:80", false},   // Userinfo bypass
		{"localhost.evil.com:7373", false}, // Hostname that starts with localhost
		{"evil.com:7373", false},
	}

	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			got := isLoopbackAddr(tt.addr)
			assert.Equal(t, tt.want, got, "isLoopbackAddr(%q) = %v, want %v", tt.addr, got, tt.want)
		})
	}
}

func TestProbeDaemonPrefersPing(t *testing.T) {
	addr, mux := startMockDaemon(t)
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(PingInfo{
			OK:      true,
			Service: daemonServiceName,
			Version: "v-test",
			PID:     123,
		})
	})

	info, err := ProbeDaemon(DaemonEndpoint{Network: "tcp", Address: addr}, time.Second)
	require.NoError(t, err, "ProbeDaemon failed")
	require.Equal(t, daemonServiceName, info.Service, "ProbeDaemon service = %q, want %q", info.Service, daemonServiceName)
	require.Equal(t, "v-test", info.Version, "ProbeDaemon version = %q, want %q", info.Version, "v-test")
}

func TestCleanupZombieDaemonsPreservesTargetSocket(t *testing.T) {
	// Regression test: when a zombie's socket matches the target
	// (e.g. a systemd-managed socket), cleanup must remove the
	// runtime file but preserve the socket when the recorded process is gone.
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets not supported on Windows")
	}

	_ = testenv.SetDataDir(t)
	assert := assert.New(t)

	// Create a real Unix socket as the "target" (stands in for the
	// systemd-managed socket). Use a short path to stay under the
	// Unix socket name length limit on macOS.
	socketDir, err := os.MkdirTemp("/tmp", "rr-test-*")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(socketDir) })
	socketPath := filepath.Join(socketDir, "d.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socketPath)
	require.NoError(t, err)
	defer ln.Close()
	// Hang up at once: nothing behind this socket answers a ping.
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	target := DaemonEndpoint{Network: "unix", Address: socketPath}

	// Write a stale runtime file that points at the target socket. The PID is
	// dead, so only the target check keeps the socket.
	runtimePath, err := runtimeStore().Write(kitdaemon.RuntimeRecord{
		PID: math.MaxInt32, Network: "unix", Address: socketPath,
	})
	require.NoError(t, err)

	cleaned := CleanupZombieDaemons(target)

	assert.Equal(1, cleaned, "should count stale daemon as cleaned")
	assert.NoFileExists(runtimePath, "runtime file should be removed")
	assert.FileExists(socketPath, "target socket must be preserved")
}

func TestCleanupZombieDaemonsPreservesLiveLegacyDaemon(t *testing.T) {
	mockIdentifyProcess(t, func(int) processIdentity { return processIsRoborev })
	dataDir := testenv.SetDataDir(t)
	addr, mux := startMockDaemon(t)
	shutdownCalled := make(chan struct{}, 1)
	mux.HandleFunc("/api/shutdown", func(w http.ResponseWriter, r *http.Request) {
		shutdownCalled <- struct{}{}
		w.WriteHeader(http.StatusOK)
	})
	legacyPath := writeLegacyRuntimeFile(
		t, dataDir, fmt.Sprintf("daemon.%d.json", os.Getpid()),
		os.Getpid(), addr,
	)
	cleaned := CleanupZombieDaemons(DaemonEndpoint{})

	assert.Zero(t, cleaned)
	assert.FileExists(t, legacyPath)
	assert.Empty(t, shutdownCalled)
}

func TestRuntimeInfo_Endpoint(t *testing.T) {
	assert := assert.New(t)

	// TCP with explicit network
	info := RuntimeInfo{PID: 1, Address: "127.0.0.1:7373", Network: "tcp"}
	ep := info.Endpoint()
	assert.Equal("tcp", ep.Network)
	assert.Equal("127.0.0.1:7373", ep.Address)

	// Unix
	info = RuntimeInfo{PID: 1, Address: "/tmp/test.sock", Network: "unix"}
	ep = info.Endpoint()
	assert.Equal("unix", ep.Network)
	assert.Equal("/tmp/test.sock", ep.Address)

	// Empty network follows the kit runtime default.
	info = RuntimeInfo{PID: 1, Address: "127.0.0.1:7373", Network: ""}
	ep = info.Endpoint()
	assert.Equal("tcp", ep.Network)
}

func TestRuntimeInfoEndpoints(t *testing.T) {
	t.Run("primary only", func(t *testing.T) {
		info := RuntimeInfo{Network: "tcp", Address: defaultTestAddr}
		assert.Equal(t, []DaemonEndpoint{{Network: "tcp", Address: defaultTestAddr}}, info.Endpoints())
	})

	t.Run("valid alternate", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Unix sockets are not supported on Windows")
		}
		alternatePath := "/tmp/rr-runtime-alt.sock"
		info := RuntimeInfo{
			Network:          "tcp",
			Address:          defaultTestAddr,
			AlternateNetwork: "unix",
			AlternateAddress: alternatePath,
		}
		assert.Equal(t, []DaemonEndpoint{
			{Network: "tcp", Address: defaultTestAddr},
			{Network: "unix", Address: alternatePath},
		}, info.Endpoints())
	})

	t.Run("incomplete alternate", func(t *testing.T) {
		info := RuntimeInfo{
			Network:          "tcp",
			Address:          defaultTestAddr,
			AlternateNetwork: "unix",
		}
		assert.Equal(t, []DaemonEndpoint{{Network: "tcp", Address: defaultTestAddr}}, info.Endpoints())
	})

	t.Run("non-loopback alternate", func(t *testing.T) {
		info := RuntimeInfo{
			Network:          "tcp",
			Address:          defaultTestAddr,
			AlternateNetwork: "tcp",
			AlternateAddress: "192.0.2.1:7373",
		}
		assert.Equal(t, []DaemonEndpoint{{Network: "tcp", Address: defaultTestAddr}}, info.Endpoints())
	})

	t.Run("duplicate alternate", func(t *testing.T) {
		info := RuntimeInfo{
			Network:          "tcp",
			Address:          defaultTestAddr,
			AlternateNetwork: "tcp",
			AlternateAddress: defaultTestAddr,
		}
		assert.Equal(t, []DaemonEndpoint{{Network: "tcp", Address: defaultTestAddr}}, info.Endpoints())
	})
}

func TestDiscoverRuntimeRecords(t *testing.T) {
	const alternateAddr = "127.0.0.1:7374"
	record := kitdaemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: "tcp",
		Address: defaultTestAddr,
		Metadata: map[string]string{
			runtimeAlternateNetworkKey: "tcp",
			runtimeAlternateAddressKey: alternateAddr,
		},
	}
	denied := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EPERM}

	t.Run("falls back after primary access denied", func(t *testing.T) {
		got, err := discoverRuntimeRecords(t.Context(), []kitdaemon.RuntimeRecord{record}, func(_ context.Context, ep DaemonEndpoint) (*PingInfo, error) {
			if ep.Address == defaultTestAddr {
				return nil, denied
			}
			return &PingInfo{OK: true, Service: daemonServiceName, PID: record.PID}, nil
		})

		require.NoError(t, err)
		assert.Equal(t, "tcp", got.Network)
		assert.Equal(t, alternateAddr, got.Address)
	})

	t.Run("preserves access denied after every endpoint fails", func(t *testing.T) {
		_, err := discoverRuntimeRecords(t.Context(), []kitdaemon.RuntimeRecord{record}, func(context.Context, DaemonEndpoint) (*PingInfo, error) {
			return nil, denied
		})

		require.ErrorIs(t, err, syscall.EPERM)
		assert.True(t, IsDaemonAccessError(err))
	})

	t.Run("ordinary failures mean not found", func(t *testing.T) {
		_, err := discoverRuntimeRecords(t.Context(), []kitdaemon.RuntimeRecord{record}, func(context.Context, DaemonEndpoint) (*PingInfo, error) {
			return nil, errors.New("connection refused")
		})

		require.ErrorIs(t, err, os.ErrNotExist)
	})

	for name, pingPID := range map[string]int{
		"missing ping PID":    0,
		"mismatched ping PID": record.PID + 1,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := discoverRuntimeRecords(t.Context(), []kitdaemon.RuntimeRecord{record}, func(context.Context, DaemonEndpoint) (*PingInfo, error) {
				return &PingInfo{OK: true, Service: daemonServiceName, PID: pingPID}, nil
			})

			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestCleanupZombieDaemonsPreservesAccessDeniedRuntime(t *testing.T) {
	testenv.SetDataDir(t)
	socketDir := t.TempDir()
	socketPath := filepath.Join(socketDir, "daemon.sock")
	require.NoError(t, os.WriteFile(socketPath, nil, 0o600))

	primary := DaemonEndpoint{Network: "tcp", Address: defaultTestAddr}
	alternate := DaemonEndpoint{Network: "unix", Address: socketPath}
	require.NoError(t, WriteRuntime(primary, &alternate, "test-version", nil))
	runtimePath := RuntimePath()

	origProbe := probeRuntimeEndpoint
	probeRuntimeEndpoint = func(context.Context, DaemonEndpoint) (*PingInfo, error) {
		return nil, &net.OpError{Op: "dial", Net: "local", Err: syscall.EPERM}
	}
	t.Cleanup(func() { probeRuntimeEndpoint = origProbe })

	cleaned := CleanupZombieDaemons(primary)

	assert.Zero(t, cleaned)
	assert.FileExists(t, runtimePath)
	assert.FileExists(t, socketPath)
}

func TestListAllRuntimesWithGlobMetacharacters(t *testing.T) {
	// Create a temp directory with glob metacharacters in the name
	tmpDir := t.TempDir()
	// Create a subdirectory with brackets (glob metacharacter)
	dataDir := filepath.Join(tmpDir, "data[test]")
	require.NoError(t, os.Mkdir(dataDir, 0o755))

	// Set ROBOREV_DATA_DIR to the directory with metacharacters
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	runtimeDir := runtimeStore().Dir
	require.NoError(t, os.MkdirAll(runtimeDir, 0o700))

	// Create a valid runtime file
	createRuntimeFile(t, runtimeDir, math.MaxInt32, nil)

	// ListAllRuntimes should work despite glob metacharacters in path
	runtimes, err := ListAllRuntimes()
	require.NoError(t, err, "ListAllRuntimes failed with glob metacharacters in path")

	require.Len(t, runtimes, 1, "Expected exactly 1 runtime, got %d", len(runtimes))
	assert.Equal(t, math.MaxInt32, runtimes[0].PID)
}

// writeLegacyRuntimeFile writes a pre-v0.57 runtime file (addr/port layout,
// data dir root) and returns its path.
func writeLegacyRuntimeFile(t *testing.T, dataDir, name string, pid int, addr string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"pid":     pid,
		"addr":    addr,
		"port":    defaultTestPort,
		"network": "tcp",
		"version": "0.56.0",
	})
	require.NoError(t, err)
	path := filepath.Join(dataDir, name)
	require.NoError(t, os.WriteFile(path, body, 0o644))
	return path
}

func TestListAllRuntimesIncludesLegacyRecords(t *testing.T) {
	assert := assert.New(t)
	dataDir := testenv.SetDataDir(t)

	// New-style record in runtime/ plus legacy daemon.<pid>.json and
	// daemon.json in the data dir root.
	runtimeDir := runtimeStore().Dir
	require.NoError(t, os.MkdirAll(runtimeDir, 0o700))
	createRuntimeFile(t, runtimeDir, math.MaxInt32, nil)
	legacyPath := writeLegacyRuntimeFile(t, dataDir,
		fmt.Sprintf("daemon.%d.json", math.MaxInt32-1), math.MaxInt32-1, "127.0.0.1:7374")
	writeLegacyRuntimeFile(t, dataDir, "daemon.json", math.MaxInt32-2, "127.0.0.1:7375")

	runtimes, err := ListAllRuntimes()
	require.NoError(t, err)
	require.Len(t, runtimes, 3)

	byPID := make(map[int]*RuntimeInfo, len(runtimes))
	for _, info := range runtimes {
		byPID[info.PID] = info
	}
	require.Contains(t, byPID, math.MaxInt32-1)
	legacy := byPID[math.MaxInt32-1]
	assert.Equal("127.0.0.1:7374", legacy.Address)
	assert.Equal("tcp", legacy.Network)
	assert.Equal("0.56.0", legacy.Version)
	assert.Equal(legacyPath, legacy.SourcePath)
	assert.Equal("127.0.0.1:7374", legacy.Endpoint().Address)
	require.Contains(t, byPID, math.MaxInt32-2)
	assert.Equal("127.0.0.1:7375", byPID[math.MaxInt32-2].Address)
}

func TestListAllRuntimesDeduplicatesLegacyByPID(t *testing.T) {
	dataDir := testenv.SetDataDir(t)

	runtimeDir := runtimeStore().Dir
	require.NoError(t, os.MkdirAll(runtimeDir, 0o700))
	createRuntimeFile(t, runtimeDir, math.MaxInt32, nil)
	// Legacy record for the same PID must not produce a duplicate entry.
	writeLegacyRuntimeFile(t, dataDir,
		fmt.Sprintf("daemon.%d.json", math.MaxInt32), math.MaxInt32, "127.0.0.1:7374")

	runtimes, err := ListAllRuntimes()
	require.NoError(t, err)
	require.Len(t, runtimes, 1)
	// The new-style record wins.
	assert.Equal(t, defaultTestAddr, runtimes[0].Address)
}

func TestListLegacyRuntimesSkipsMalformedFiles(t *testing.T) {
	assert := assert.New(t)
	dataDir := testenv.SetDataDir(t)

	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "daemon.json"), []byte("not json"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "daemon.0.json"), []byte(`{"pid":0,"addr":"x"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "daemon.5.json"), []byte(`{"pid":5}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(""), 0o644))

	assert.Empty(listLegacyRuntimes())

	runtimes, err := ListAllRuntimes()
	require.NoError(t, err)
	assert.Empty(runtimes)
}

func TestKillDaemonCleansDeadLegacyRuntimeWithoutContactingEndpoint(t *testing.T) {
	assert := assert.New(t)
	dataDir := testenv.SetDataDir(t)

	// A legacy (pre-v0.57) daemon answers /api/shutdown but has no /api/ping.
	addr, mux := startMockDaemon(t)
	shutdownCalled := false
	mux.HandleFunc("/api/shutdown", func(w http.ResponseWriter, r *http.Request) {
		shutdownCalled = true
		w.WriteHeader(http.StatusOK)
	})

	// Use a PID that is certainly dead so the post-shutdown liveness check
	// confirms process exit.
	legacyPath := writeLegacyRuntimeFile(t, dataDir,
		fmt.Sprintf("daemon.%d.json", math.MaxInt32), math.MaxInt32, addr)
	runtimes, err := ListAllRuntimes()
	require.NoError(t, err)
	require.Len(t, runtimes, 1)

	require.NoError(t, KillDaemon(runtimes[0]))
	assert.False(shutdownCalled, "a stale runtime must not stop a replacement endpoint")
	assert.NoFileExists(legacyPath, "legacy runtime file must be cleaned up")
}

func TestKillDaemonReturnsWhenKnownProcessExitsAndEndpointIsReused(t *testing.T) {
	testenv.SetDataDir(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/shutdown", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(PingInfo{
			OK:      true,
			Service: daemonServiceName,
			PID:     123,
		})
	})
	server := httptest.NewServer(mux)

	done := make(chan error, 1)
	go func() {
		done <- KillDaemon(&RuntimeInfo{
			PID:     math.MaxInt32,
			Network: "tcp",
			Address: strings.TrimPrefix(server.URL, "http://"),
		})
	}()

	var result error
	// Wall-clock wait: daemon process exit and loopback endpoint reuse.
	completedWhileEndpointAlive := assert.Eventually(t, func() bool {
		select {
		case result = <-done:
			return true
		default:
			return false
		}
	}, time.Second, 10*time.Millisecond)
	server.Close()
	if !completedWhileEndpointAlive {
		// Wall-clock wait: daemon process exit and loopback endpoint reuse.
		require.Eventually(t, func() bool {
			select {
			case result = <-done:
				return true
			default:
				return false
			}
		}, 2*time.Second, 10*time.Millisecond)
	}
	require.NoError(t, result)
}

func TestRequestDaemonShutdownUsesSharedContextForDelayedAcceptance(t *testing.T) {
	var dead atomic.Bool
	received := make(chan struct{}, 1)
	accept := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case received <- struct{}{}:
		default:
		}
		<-accept
		dead.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	acceptShutdown := sync.OnceFunc(func() { close(accept) })
	defer acceptShutdown()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ep := DaemonEndpoint{Network: "tcp", Address: strings.TrimPrefix(server.URL, "http://")}

	done := make(chan error, 1)
	go func() { done <- requestDaemonShutdown(ctx, ep, dead.Load, false) }()
	returnedEarly := false
	var earlyResult error
	select {
	case <-received:
	case earlyResult = <-done:
		returnedEarly = true
	}
	require.False(t, returnedEarly, "shutdown request returned %v before reaching the daemon", earlyResult)
	// The daemon accepts only after the request is already waiting on it.
	acceptShutdown()
	assert.NoError(t, <-done)
}

func TestRequestDaemonShutdownRetriesServerErrors(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			http.Error(w, "temporary drain failure", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ep := DaemonEndpoint{Network: "tcp", Address: strings.TrimPrefix(server.URL, "http://")}

	require.NoError(t, requestDaemonShutdown(ctx, ep, func() bool { return false }, false))
	assert.Equal(t, int32(2), attempts.Load())
}

func TestKillDaemonCleansDeadRuntimeWhenEndpointIsUnavailable(t *testing.T) {
	testenv.SetDataDir(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	runtimePath := filepath.Join(t.TempDir(), "daemon.json")
	require.NoError(t, os.WriteFile(runtimePath, []byte("{}"), 0o600))

	stopped := KillDaemon(&RuntimeInfo{
		PID:        math.MaxInt32,
		Network:    "tcp",
		Address:    address,
		SourcePath: runtimePath,
	})

	require.NoError(t, stopped)
	assert.NoFileExists(t, runtimePath)
}

func TestKillDaemonDoesNotRemoveReusedUnixSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets not supported on Windows")
	}
	testenv.SetDataDir(t)
	socketDir, err := os.MkdirTemp("/tmp", "rr-stop-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socketPath := filepath.Join(socketDir, "daemon.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socketPath)
	require.NoError(t, err)
	defer listener.Close()

	runtimePath := filepath.Join(t.TempDir(), "daemon.json")
	require.NoError(t, os.WriteFile(runtimePath, []byte("{}"), 0o600))

	stopped := KillDaemon(&RuntimeInfo{
		PID:        math.MaxInt32,
		Network:    "unix",
		Address:    socketPath,
		SourcePath: runtimePath,
	})

	require.NoError(t, stopped)
	assert.NoFileExists(t, runtimePath)
	assert.FileExists(t, socketPath)
}

func TestKillDaemonDoesNotShutDownNonRoborevPID(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reused bool
		// A record with no identity is pinged before its command line counts.
		pings int32
	}{
		{name: "saved identity does not match", reused: true},
		{name: "no identity and a non-roborev command line", pings: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testenv.SetDataDir(t)
			writeAuthClientConfig(t, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
			mockIdentifyProcess(t, func(int) processIdentity { return processNotRoborev })
			var pings, shutdowns atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/shutdown" {
					shutdowns.Add(1)
				} else {
					pings.Add(1)
				}
				// Nothing on the recorded port answers as a daemon.
				w.WriteHeader(http.StatusNotFound)
			}))
			defer server.Close()
			rec := kitdaemon.RuntimeRecord{PID: os.Getpid(), Network: "tcp", Address: server.Listener.Addr().String()}
			if tc.reused {
				rec.ProcessIdentityV2 = otherProcessIdentity(t)
			}
			runtimePath, err := runtimeStore().Write(rec)
			require.NoError(t, err)
			rec.SourcePath = runtimePath

			require.NoError(t, KillDaemon(runtimeInfoFromRecord(rec)))
			assert.Equal(t, tc.pings, pings.Load())
			assert.Zero(t, shutdowns.Load())
			assert.NoFileExists(t, runtimePath)
		})
	}
}

func TestKillDaemonDoesNotStopAnotherDaemonOnThePort(t *testing.T) {
	mockIdentifyProcess(t, func(int) processIdentity { return processUnknown })
	testenv.SetDataDir(t)
	var shutdowns atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/shutdown" {
			shutdowns.Add(1)
		}
		fmt.Fprint(w, `{"ok":true,"service":"roborev","pid":1}`)
	}))
	defer server.Close()
	runtimePath := filepath.Join(t.TempDir(), "daemon.json")
	require.NoError(t, os.WriteFile(runtimePath, []byte("{}"), 0o600))

	// The recorded process lives, but a different daemon answers its port.
	require.NoError(t, KillDaemon(&RuntimeInfo{
		PID: os.Getpid(), Network: "tcp", Address: server.Listener.Addr().String(), SourcePath: runtimePath,
	}))
	assert.Zero(t, shutdowns.Load())
	assert.NoFileExists(t, runtimePath)
}

func TestKillDaemonKeepsRecordWhenUnknownProcessDoesNotAnswer(t *testing.T) {
	mockIdentifyProcess(t, func(int) processIdentity { return processUnknown })
	testenv.SetDataDir(t)
	// Reserve a loopback port and close it so nothing answers there.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	runtimePath := filepath.Join(t.TempDir(), "daemon.json")
	require.NoError(t, os.WriteFile(runtimePath, []byte("{}"), 0o600))

	// The recorded process is alive, so a failed probe proves nothing.
	err = KillDaemon(&RuntimeInfo{PID: os.Getpid(), Network: "tcp", Address: address, SourcePath: runtimePath})
	require.Error(t, err)
	assert.FileExists(t, runtimePath)
}
