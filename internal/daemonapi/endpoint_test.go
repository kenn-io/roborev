package daemonapi

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseEndpoint(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		network string
		wantErr string
	}{
		{"empty defaults to TCP", "", "tcp", ""},
		{"bare host:port", "127.0.0.1:7373", "tcp", ""},
		{"ipv6 loopback", "[::1]:7373", "tcp", ""},
		{"localhost", "localhost:7373", "tcp", ""},
		{"http prefix stripped", "http://127.0.0.1:7373", "tcp", ""},
		{"unix auto", "unix://", "unix", ""},                        // skipped on Windows (no os.Getuid)
		{"unix explicit path", "unix:///tmp/test.sock", "unix", ""}, // skipped on Windows (not absolute)
		{"non-loopback rejected", "192.168.1.1:7373", "", "loopback"},
		{"relative unix rejected", "unix://relative.sock", "", "absolute"},
		{"http non-loopback rejected", "http://192.168.1.1:7373", "", "loopback"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.HasPrefix(tt.input, "unix://") {
				t.Skip("Unix sockets not supported on Windows")
			}
			ep, err := ParseEndpoint(tt.input)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.network, ep.Network)
			if tt.network == "tcp" {
				assert.NotEmpty(t, ep.Address)
			}
		})
	}
}

func TestParseEndpoint_UnixPathTooLong(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets not supported on Windows")
	}
	long := "unix:///" + strings.Repeat("a", MaxUnixPathLen)
	_, err := ParseEndpoint(long)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds")
}

func TestParseEndpoint_UnixNullByte(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets not supported on Windows")
	}
	_, err := ParseEndpoint("unix:///tmp/bad\x00.sock")
	require.Error(t, err)
}

func TestDefaultSocketPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets not supported on Windows")
	}
	tempFallback := fmt.Sprintf("roborev-%d", os.Getuid())

	t.Run("UsesXDGRuntimeDirWhenSet", func(t *testing.T) {
		// t.TempDir() paths are too long for MaxUnixPathLen (104) on macOS.
		dir, err := os.MkdirTemp("/tmp", "rr-xdg-*")
		require.NoError(t, err)
		t.Cleanup(func() { os.RemoveAll(dir) })
		t.Setenv("XDG_RUNTIME_DIR", dir)
		assert.Equal(t, filepath.Join(dir, "roborev", "daemon.sock"), DefaultSocketPath())
	})

	for _, tc := range []struct {
		name string
		xdg  func(t *testing.T) string
	}{
		{"FallsBackWhenXDGIsRelative", func(*testing.T) string { return "relative/path" }},
		{"FallsBackWhenXDGDoesNotExist", func(*testing.T) string { return "/nonexistent-roborev-test-dir" }},
		{"FallsBackWhenXDGIsAFile", func(t *testing.T) string {
			f := filepath.Join(t.TempDir(), "not-a-dir")
			require.NoError(t, os.WriteFile(f, nil, 0o600))
			return f
		}},
		{"FallsBackWhenXDGPathTooLong", func(t *testing.T) string {
			// A real directory, so the length check decides and not os.Stat.
			deep := t.TempDir()
			for len(filepath.Join(deep, "roborev", "daemon.sock")) < MaxUnixPathLen {
				deep = filepath.Join(deep, "d")
			}
			require.NoError(t, os.MkdirAll(deep, 0o700))
			return deep
		}},
		{"UsesTempdirOtherwise", func(*testing.T) string { return "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xdg := tc.xdg(t)
			t.Setenv("XDG_RUNTIME_DIR", xdg)
			path := DefaultSocketPath()
			assert.Less(t, len(path), MaxUnixPathLen, "socket path %q", path)
			if xdg != "" {
				assert.NotContains(t, path, xdg)
			}
			assert.Contains(t, path, tempFallback)
			assert.True(t, strings.HasSuffix(path, "daemon.sock"))
		})
	}
}

func TestDaemonEndpoint_BaseURL(t *testing.T) {
	assert := assert.New(t)

	tcp := DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7373"}
	assert.Equal("http://127.0.0.1:7373", tcp.BaseURL())

	unix := DaemonEndpoint{Network: "unix", Address: "/tmp/test.sock"}
	assert.Equal("http://localhost", unix.BaseURL())
}

func TestDaemonEndpoint_ConfigAddrRoundTrips(t *testing.T) {
	assert := assert.New(t)

	tcp := DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7373"}
	parsed, err := ParseEndpoint(tcp.ConfigAddr())
	require.NoError(t, err)
	assert.Equal(tcp, parsed)

	if runtime.GOOS != "windows" {
		unix := DaemonEndpoint{Network: "unix", Address: "/tmp/test.sock"}
		parsed, err = ParseEndpoint(unix.ConfigAddr())
		require.NoError(t, err)
		assert.Equal(unix, parsed)
	}
}

func TestDaemonEndpoint_Listener_TCP(t *testing.T) {
	ep := DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:0"}
	ln, err := ep.Listener()
	require.NoError(t, err)
	defer ln.Close()
	assert.Contains(t, ln.Addr().String(), "127.0.0.1:")
}

func TestDaemonEndpoint_Listener_Unix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets not supported on Windows")
	}
	sockPath := filepath.Join("/tmp", fmt.Sprintf("roborev-test-%d.sock", os.Getpid()))
	t.Cleanup(func() { os.Remove(sockPath) })

	ep := DaemonEndpoint{Network: "unix", Address: sockPath}
	ln, err := ep.Listener()
	require.NoError(t, err)
	defer ln.Close()
	assert.Equal(t, sockPath, ln.Addr().String())
}

func TestDaemonEndpoint_HTTPClient_UnixIgnoresProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets not supported on Windows")
	}
	// Keep the socket in a private folder and its path short enough for macOS.
	socketDir, err := os.MkdirTemp("/tmp", "rr-proxy-*")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(socketDir) })
	sockPath := filepath.Join(socketDir, "d.sock")

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sockPath)
	require.NoError(t, err)
	defer ln.Close()

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	})}
	go srv.Serve(ln)
	defer srv.Close()

	// Set proxy env vars that would break the request if honored
	t.Setenv("HTTP_PROXY", "http://nonexistent-proxy.invalid:9999")
	t.Setenv("HTTPS_PROXY", "http://nonexistent-proxy.invalid:9999")

	ep := DaemonEndpoint{Network: "unix", Address: sockPath}
	client := ep.HTTPClient(2 * time.Second)
	getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/test", nil)
	require.NoError(t, err)
	resp, err := client.Do(getRequest)
	require.NoError(t, err, "Unix socket client should bypass HTTP_PROXY")
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}
