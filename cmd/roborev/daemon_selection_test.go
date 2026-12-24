package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/version"
)

func isolateDaemonSelection(t *testing.T) {
	t.Helper()
	testenv.SetDataDir(t)
	oldAddr, oldParsed := serverAddr, parsedServerEndpoint
	oldDiscover, oldProbe := getAnyRunningDaemon, probeDaemonForEnsure
	oldCleanup, oldStart := cleanupZombieDaemons, startDaemonForEnsure
	oldService, oldCgroup := findDaemonService, daemonCgroupUnit
	serverAddr, parsedServerEndpoint = "", nil
	findDaemonService = func(context.Context, int) (*daemonService, error) { return nil, nil }
	daemonCgroupUnit = func(int) (string, error) { return "", nil }
	t.Cleanup(func() {
		serverAddr, parsedServerEndpoint = oldAddr, oldParsed
		getAnyRunningDaemon, probeDaemonForEnsure = oldDiscover, oldProbe
		cleanupZombieDaemons, startDaemonForEnsure = oldCleanup, oldStart
		findDaemonService, daemonCgroupUnit = oldService, oldCgroup
	})
}

func TestEnsureDaemonDoesNotAdoptUnpublishedDefaultDaemon(t *testing.T) {
	for _, skip := range []string{"", "1"} {
		t.Run("skip-version="+skip, func(t *testing.T) {
			isolateDaemonSelection(t)
			t.Setenv("ROBOREV_SKIP_VERSION_CHECK", skip)
			getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return nil, os.ErrNotExist }
			var probes, starts int
			var events []string
			probeDaemonForEnsure = func(daemon.DaemonEndpoint, time.Duration) (*daemon.PingInfo, error) {
				probes++
				return &daemon.PingInfo{OK: true, Service: "roborev", Version: version.Version}, nil
			}
			cleanupZombieDaemons = func(ep daemon.DaemonEndpoint) int { events = append(events, "cleanup:"+ep.Address); return 1 }
			startDaemonForEnsure = func() error { starts++; events = append(events, "start"); return nil }
			require.NoError(t, ensureDaemon())
			assert.Zero(t, probes)
			assert.Equal(t, 1, starts)
			assert.Equal(t, []string{"cleanup:127.0.0.1:1", "start"}, events)
		})
	}
}

func TestEnsureDaemonPropagatesDiscoveryIOError(t *testing.T) {
	discoveryErr := errors.New("runtime directory read failed")
	isolateDaemonSelection(t)
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return nil, discoveryErr }
	var starts, probes, cleanups, services int
	probeDaemonForEnsure = func(daemon.DaemonEndpoint, time.Duration) (*daemon.PingInfo, error) {
		probes++
		return nil, os.ErrNotExist
	}
	startDaemonForEnsure = func() error { starts++; return nil }
	cleanupZombieDaemons = func(daemon.DaemonEndpoint) int { cleanups++; return 0 }
	findDaemonService = func(context.Context, int) (*daemonService, error) { services++; return nil, nil }
	require.ErrorIs(t, ensureDaemon(), discoveryErr)
	assert.Zero(t, starts)
	assert.Zero(t, probes)
	assert.Zero(t, cleanups)
	assert.Zero(t, services)
}

func TestEnsureDaemonPreservesLiveManagedRuntime(t *testing.T) {
	for _, ownership := range []string{"managed", "unmanaged", "vanished outside service", "unrelated wrapper child"} {
		t.Run(ownership, func(t *testing.T) {
			isolateDaemonSelection(t)
			stubServiceRecovery(t)
			getAnyRunningDaemon = daemon.GetAnyRunningDaemon
			unitRunsRoborev = func(unit string) bool { return unit == "roborev.service" }
			require.NoError(t, daemon.WriteRuntime(daemon.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}, nil, version.Version, nil))
			info, err := daemon.ReadRuntime()
			require.NoError(t, err)
			require.False(t, info.Stale())
			oldList := listAllRuntimes
			t.Cleanup(func() { listAllRuntimes = oldList })
			listAllRuntimes = func() ([]*daemon.RuntimeInfo, error) { return []*daemon.RuntimeInfo{info}, nil }
			service := ownedDaemonService(t)
			getAnyRunningDaemonForStart = daemon.GetAnyRunningDaemonContext
			lookups := 0
			findDaemonService = func(_ context.Context, pid int) (*daemonService, error) {
				assert.Equal(t, info.PID, pid)
				lookups++
				if ownership == "vanished outside service" {
					return nil, os.ErrNotExist
				}
				if ownership == "unmanaged" {
					return nil, nil
				}
				if ownership == "unrelated wrapper child" {
					service.unit, service.mainPID = "foot-server.service", pid+1
					return service, nil
				}
				service.mainPID = pid
				return service, nil
			}
			var mutations []string
			cleanupZombieDaemons = func(daemon.DaemonEndpoint) int { mutations = append(mutations, "cleanup"); return 0 }
			startDaemonForEnsure = func() error { mutations = append(mutations, "detached start"); return nil }
			drainManagedDaemon = func(*daemon.RuntimeInfo) error { mutations = append(mutations, "drain"); return nil }
			startDaemonService = func(context.Context, string) error { mutations = append(mutations, "service start"); return nil }
			err = ensureDaemon()
			if ownership == "unmanaged" || ownership == "vanished outside service" || ownership == "unrelated wrapper child" {
				require.NoError(t, err)
				assert.Equal(t, 1, lookups)
				assert.Equal(t, []string{"cleanup", "detached start"}, mutations)
				return
			}
			assert.Equal(t, []string{"cleanup"}, mutations)
			var managed *managedRecoveryError
			require.ErrorAs(t, err, &managed)
			require.EqualError(t, err, fmt.Sprintf("%s %s: daemon is unreachable; run %s %s", serviceDescription, service.unit, serviceRestartCommand, service.unit))
		})
	}
}

func setupBadGlobalConfig(t *testing.T, body string) string {
	t.Helper()
	isolateDaemonSelection(t)
	path := config.GlobalConfigPath()
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	startDaemonForEnsure = func() error { return errors.New("unexpected daemon start") }
	return path
}

func TestInitBadGlobalConfigHint(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		args       []string
	}{
		{"default", "[broken", []string{}},
		{"no daemon", "[broken", []string{"--no-daemon"}},
		{"missing key", fmt.Sprintf("auth_key_file = %q", filepath.Join(t.TempDir(), "missing")), []string{"--no-daemon"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initNoDaemonSetup(t)
			path := setupBadGlobalConfig(t, tc.body)
			output := captureStdout(t, func() {
				require.NoError(t, runInit(tc.args...))
			})
			assert.Contains(t, output, "Hint: fix "+path)
			assert.Contains(t, output, "Fix the problem above, then run the same 'roborev init' command again.")
			assert.NotContains(t, output, "roborev daemon start")
		})
	}
}

func TestEnsureDaemonBadGlobalConfigHint(t *testing.T) {
	path := setupBadGlobalConfig(t, "[broken")
	err := ensureDaemon()
	require.ErrorIs(t, err, daemon.ErrClientConfig)
	var exit *cli.ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, "fix "+path+", or the auth key, TLS file, or environment variable named in the error, and try again", exit.Hint)
}

func TestEnsureDaemonPropagatesDiscoveryTLSConfigError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.pem")
	configBody := fmt.Sprintf(
		"[daemon_tls]\n"+
			"ca_file = %q\n"+
			"client_cert_file = %q\n"+
			"client_key_file = %q\n",
		missing, missing, missing,
	)
	setupBadGlobalConfig(t, configBody)
	endpoint := daemon.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7373"}
	require.NoError(t, daemon.WriteRuntime(endpoint, nil, version.Version, nil))

	var starts, cleanups int
	startDaemonForEnsure = func() error { starts++; return nil }
	cleanupZombieDaemons = func(daemon.DaemonEndpoint) int { cleanups++; return 0 }

	_, resolveErr := resolveDaemonEndpoint()
	require.ErrorIs(t, resolveErr, daemon.ErrClientConfig)
	require.ErrorIs(t, resolveErr, os.ErrNotExist)

	err := ensureDaemon()
	require.ErrorIs(t, err, daemon.ErrClientConfig)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Zero(t, starts)
	assert.Zero(t, cleanups)
}

func TestDaemonSelectionMissingRuntimeRejectsRequests(t *testing.T) {
	isolateDaemonSelection(t)
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return nil, os.ErrNotExist }
	ep := getDaemonEndpoint()
	getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/api/jobs", nil)
	require.NoError(t, err)
	resp, err := ep.HTTPClient(time.Second).Do(getRequest)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, ErrDaemonNotRunning)
	require.ErrorContains(t, err, "no responsive daemon found")
}

func TestDaemonSelectionDiscoveryIOErrorRejectsRequests(t *testing.T) {
	isolateDaemonSelection(t)
	wantErr := errors.New("runtime directory read failed")
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return nil, wantErr }
	ep := getDaemonEndpoint()
	getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/api/jobs", nil)
	require.NoError(t, err)
	resp, err := ep.HTTPClient(time.Second).Do(getRequest)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, wantErr)
}

func TestDaemonURLHelperDoesNotPromoteMissingRuntimeAddress(t *testing.T) {
	isolateDaemonSelection(t)
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return nil, os.ErrNotExist }
	baseURL := getDaemonEndpoint().BaseURL()
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
		return &daemon.RuntimeInfo{Network: "tcp", Address: "127.0.0.1:2"}, nil
	}
	client := getDaemonHTTPClientForURL(baseURL, time.Second)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/jobs", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, errDaemonEndpointChanged)
}

func TestDaemonURLHelperPreservesDiscoveryErrorForPreviousAddress(t *testing.T) {
	isolateDaemonSelection(t)
	wantErr := errors.New("runtime directory read failed")
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return nil, wantErr }
	baseURL := "http://127.0.0.1:2"
	getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/jobs", nil)
	require.NoError(t, err)
	resp, err := getDaemonHTTPClientForURL(baseURL, time.Second).Do(getRequest)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, wantErr)
}

func TestDaemonURLHelperDoesNotDialUnselectedURL(t *testing.T) {
	discoveries := []struct {
		name     string
		discover func() (*daemon.RuntimeInfo, error)
		wantErr  error
	}{
		{
			name:     "no runtime",
			discover: func() (*daemon.RuntimeInfo, error) { return nil, os.ErrNotExist },
			wantErr:  ErrDaemonNotRunning,
		},
		{
			name: "daemon moved",
			discover: func() (*daemon.RuntimeInfo, error) {
				return &daemon.RuntimeInfo{Network: "tcp", Address: "127.0.0.1:2"}, nil
			},
			wantErr: errDaemonEndpointChanged,
		},
	}
	// Each URL may now belong to another local account: the shared default
	// port, its loopback aliases, or a port a stopped daemon published.
	urls := []string{"http://127.0.0.1:7373", "http://localhost:7373", "http://[::1]:7373", "http://127.0.0.1:7374"}
	for _, discovery := range discoveries {
		for _, baseURL := range urls {
			t.Run(discovery.name+"/"+baseURL, func(t *testing.T) {
				isolateDaemonSelection(t)
				getAnyRunningDaemon = discovery.discover
				oldTransport := http.DefaultTransport
				transport := &http.Transport{}
				dials := 0
				transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
					dials++
					return nil, errors.New("test intercepted network access")
				}
				http.DefaultTransport = transport
				t.Cleanup(func() { http.DefaultTransport = oldTransport; transport.CloseIdleConnections() })
				getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/jobs", nil)
				require.NoError(t, err)
				resp, err := getDaemonHTTPClientForURL(baseURL, time.Second).Do(getRequest)
				if resp != nil {
					_ = resp.Body.Close()
				}
				require.ErrorIs(t, err, discovery.wantErr)
				assert.Zero(t, dials)
			})
		}
	}
}

func TestDaemonURLHelperAcceptsOtherEndpointOfSelectedDaemon(t *testing.T) {
	isolateDaemonSelection(t)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	// The daemon publishes TCP and a Unix socket. A command saved the TCP URL
	// while the socket probe failed; discovery now answers on the socket.
	getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
		return &daemon.RuntimeInfo{
			Network:          "unix",
			Address:          filepath.Join(t.TempDir(), "daemon.sock"),
			AlternateNetwork: "tcp",
			AlternateAddress: strings.TrimPrefix(server.URL, "http://"),
		}, nil
	}
	getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/jobs", nil)
	require.NoError(t, err)
	resp, err := getDaemonHTTPClientForURL(server.URL, time.Second).Do(getRequest)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 1, requests)
}
