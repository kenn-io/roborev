package lifecycle_test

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
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/version"
)

func TestEnsureDaemonDoesNotAdoptUnpublishedDefaultDaemon(t *testing.T) {
	for _, skip := range []string{"", "1"} {
		t.Run("skip-version="+skip, func(t *testing.T) {
			clitest.IsolateDaemonSelection(t)
			t.Setenv("ROBOREV_SKIP_VERSION_CHECK", skip)
			lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist }
			var probes, starts int
			var events []string
			lifecycle.ProbeDaemonForEnsure = func(daemonapi.DaemonEndpoint, time.Duration) (*daemonapi.PingInfo, error) {
				probes++
				return &daemonapi.PingInfo{OK: true, Service: "roborev", Version: version.Version}, nil
			}
			lifecycle.CleanupZombieDaemons = func() int { events = append(events, "cleanup"); return 1 }
			lifecycle.StartDaemonForEnsure = func() error { starts++; events = append(events, "start"); return nil }
			require.NoError(t, lifecycle.EnsureDaemon())
			assert.Zero(t, probes)
			assert.Equal(t, 1, starts)
			assert.Equal(t, []string{"cleanup", "start"}, events)
		})
	}
}

func TestEnsureDaemonPropagatesDiscoveryIOError(t *testing.T) {
	discoveryErr := errors.New("runtime directory read failed")
	clitest.IsolateDaemonSelection(t)
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, discoveryErr }
	var starts, probes, cleanups, services int
	lifecycle.ProbeDaemonForEnsure = func(daemonapi.DaemonEndpoint, time.Duration) (*daemonapi.PingInfo, error) {
		probes++
		return nil, os.ErrNotExist
	}
	lifecycle.StartDaemonForEnsure = func() error { starts++; return nil }
	lifecycle.CleanupZombieDaemons = func() int { cleanups++; return 0 }
	lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) { services++; return nil, nil }
	require.ErrorIs(t, lifecycle.EnsureDaemon(), discoveryErr)
	assert.Zero(t, starts)
	assert.Zero(t, probes)
	assert.Zero(t, cleanups)
	assert.Zero(t, services)
}

func TestEnsureDaemonPreservesLiveManagedRuntime(t *testing.T) {
	for _, ownership := range []string{"managed", "unmanaged", "vanished outside service", "unrelated wrapper child"} {
		t.Run(ownership, func(t *testing.T) {
			clitest.IsolateDaemonSelection(t)
			clitest.StubServiceRecovery(t)
			lifecycle.GetAnyRunningDaemon = daemonapi.GetAnyRunningDaemon
			lifecycle.UnitRunsRoborev = func(unit string) bool { return unit == "roborev.service" }
			require.NoError(t, daemonapi.WriteRuntime(daemonapi.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}, nil, version.Version, nil))
			info, err := daemonapi.ReadRuntime()
			require.NoError(t, err)
			require.False(t, info.Stale())
			oldList := lifecycle.ListAllRuntimes
			t.Cleanup(func() { lifecycle.ListAllRuntimes = oldList })
			lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) { return []*daemonapi.RuntimeInfo{info}, nil }
			service := clitest.OwnedDaemonService(t)
			lifecycle.GetAnyRunningDaemonForStart = daemonapi.GetAnyRunningDaemonContext
			lookups := 0
			lifecycle.FindDaemonService = func(_ context.Context, pid int) (*lifecycle.DaemonService, error) {
				assert.Equal(t, info.PID, pid)
				lookups++
				if ownership == "vanished outside service" {
					return nil, os.ErrNotExist
				}
				if ownership == "unmanaged" {
					return nil, nil
				}
				if ownership == "unrelated wrapper child" {
					service.Unit, service.MainPID = "foot-server.service", pid+1
					return service, nil
				}
				service.MainPID = pid
				return service, nil
			}
			var mutations []string
			lifecycle.CleanupZombieDaemons = func() int { mutations = append(mutations, "cleanup"); return 0 }
			lifecycle.StartDaemonForEnsure = func() error { mutations = append(mutations, "detached start"); return nil }
			lifecycle.DrainManagedDaemon = func(*daemonapi.RuntimeInfo) error { mutations = append(mutations, "drain"); return nil }
			lifecycle.StartDaemonService = func(context.Context, string) error { mutations = append(mutations, "service start"); return nil }
			err = lifecycle.EnsureDaemon()
			if ownership == "unmanaged" || ownership == "vanished outside service" || ownership == "unrelated wrapper child" {
				require.NoError(t, err)
				assert.Equal(t, 1, lookups)
				assert.Equal(t, []string{"cleanup", "detached start"}, mutations)
				return
			}
			assert.Equal(t, []string{"cleanup"}, mutations)
			var managed *lifecycle.ManagedRecoveryError
			require.ErrorAs(t, err, &managed)
			require.EqualError(t, err, fmt.Sprintf("%s %s: daemon is unreachable; run %s %s", lifecycle.ServiceDescription, service.Unit, lifecycle.ServiceRestartCommand, service.Unit))
		})
	}
}

func TestEnsureDaemonBadGlobalConfigHint(t *testing.T) {
	path := clitest.SetupBadGlobalConfig(t, "[broken")
	err := lifecycle.EnsureDaemon()
	require.ErrorIs(t, err, daemonapi.ErrClientConfig)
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
	clitest.SetupBadGlobalConfig(t, configBody)
	endpoint := daemonapi.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7373"}
	require.NoError(t, daemonapi.WriteRuntime(endpoint, nil, version.Version, nil))

	var starts, cleanups int
	lifecycle.StartDaemonForEnsure = func() error { starts++; return nil }
	lifecycle.CleanupZombieDaemons = func() int { cleanups++; return 0 }

	_, resolveErr := lifecycle.ResolveDaemonEndpoint()
	require.ErrorIs(t, resolveErr, daemonapi.ErrClientConfig)
	require.ErrorIs(t, resolveErr, os.ErrNotExist)

	err := lifecycle.EnsureDaemon()
	require.ErrorIs(t, err, daemonapi.ErrClientConfig)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Zero(t, starts)
	assert.Zero(t, cleanups)
}

func TestDaemonSelectionMissingRuntimeRejectsRequests(t *testing.T) {
	clitest.IsolateDaemonSelection(t)
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist }
	ep := lifecycle.GetDaemonEndpoint()
	getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/api/jobs", nil)
	require.NoError(t, err)
	resp, err := ep.HTTPClient(time.Second).Do(getRequest)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, lifecycle.ErrDaemonNotRunning)
	require.ErrorContains(t, err, "no responsive daemon found")
}

func TestDaemonSelectionDiscoveryIOErrorRejectsRequests(t *testing.T) {
	clitest.IsolateDaemonSelection(t)
	wantErr := errors.New("runtime directory read failed")
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, wantErr }
	ep := lifecycle.GetDaemonEndpoint()
	getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ep.BaseURL()+"/api/jobs", nil)
	require.NoError(t, err)
	resp, err := ep.HTTPClient(time.Second).Do(getRequest)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, wantErr)
}

func TestDaemonURLHelperDoesNotPromoteMissingRuntimeAddress(t *testing.T) {
	clitest.IsolateDaemonSelection(t)
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist }
	baseURL := lifecycle.GetDaemonEndpoint().BaseURL()
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
		return &daemonapi.RuntimeInfo{Network: "tcp", Address: "127.0.0.1:2"}, nil
	}
	client := lifecycle.GetDaemonHTTPClientForURL(baseURL, time.Second)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/jobs", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, lifecycle.ErrDaemonEndpointChanged)
}

func TestDaemonURLHelperPreservesDiscoveryErrorForPreviousAddress(t *testing.T) {
	clitest.IsolateDaemonSelection(t)
	wantErr := errors.New("runtime directory read failed")
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, wantErr }
	baseURL := "http://127.0.0.1:2"
	getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/jobs", nil)
	require.NoError(t, err)
	resp, err := lifecycle.GetDaemonHTTPClientForURL(baseURL, time.Second).Do(getRequest)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorIs(t, err, wantErr)
}

func TestDaemonURLHelperDoesNotDialUnselectedURL(t *testing.T) {
	discoveries := []struct {
		name     string
		discover func() (*daemonapi.RuntimeInfo, error)
		wantErr  error
	}{
		{
			name:     "no runtime",
			discover: func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist },
			wantErr:  lifecycle.ErrDaemonNotRunning,
		},
		{
			name: "daemon moved",
			discover: func() (*daemonapi.RuntimeInfo, error) {
				return &daemonapi.RuntimeInfo{Network: "tcp", Address: "127.0.0.1:2"}, nil
			},
			wantErr: lifecycle.ErrDaemonEndpointChanged,
		},
	}
	// Each URL may now belong to another local account: the shared default
	// port, its loopback aliases, or a port a stopped daemon published.
	urls := []string{"http://127.0.0.1:7373", "http://localhost:7373", "http://[::1]:7373", "http://127.0.0.1:7374"}
	for _, discovery := range discoveries {
		for _, baseURL := range urls {
			t.Run(discovery.name+"/"+baseURL, func(t *testing.T) {
				clitest.IsolateDaemonSelection(t)
				lifecycle.GetAnyRunningDaemon = discovery.discover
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
				resp, err := lifecycle.GetDaemonHTTPClientForURL(baseURL, time.Second).Do(getRequest)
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
	clitest.IsolateDaemonSelection(t)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	// The daemon publishes TCP and a Unix socket. A command saved the TCP URL
	// while the socket probe failed; discovery now answers on the socket.
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
		return &daemonapi.RuntimeInfo{
			Network:          "unix",
			Address:          filepath.Join(t.TempDir(), "daemon.sock"),
			AlternateNetwork: "tcp",
			AlternateAddress: strings.TrimPrefix(server.URL, "http://"),
		}, nil
	}
	getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/jobs", nil)
	require.NoError(t, err)
	resp, err := lifecycle.GetDaemonHTTPClientForURL(server.URL, time.Second).Do(getRequest)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 1, requests)
}

func TestEnsureDaemonForHookLeavesSilentDaemon(t *testing.T) {
	clitest.IsolateDaemonSelection(t)
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist }
	lifecycle.CleanupZombieDaemons = func() int { return 0 }
	require.NoError(t, daemonapi.WriteRuntime(daemonapi.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}, nil, version.Version, nil))
	starts := 0
	lifecycle.StartDaemonForEnsure = func() error { starts++; return nil }

	err := lifecycle.EnsureDaemonForHook()

	require.EqualError(t, err, fmt.Sprintf("daemon (pid %d) is running but not answering; stop that process", os.Getpid()))
	assert.Zero(t, starts)
}
