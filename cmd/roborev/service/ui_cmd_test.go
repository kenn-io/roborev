package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
)

func TestUICmdOpensReviewRoutes(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "reviews", want: "https://reviews.example.com/reviews"},
		{name: "job", args: []string{"42"}, want: "https://reviews.example.com/reviews/42"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opened string
			withUICommandDependencies(t,
				func() error { return nil },
				func() (*daemonapi.RuntimeInfo, error) {
					return &daemonapi.RuntimeInfo{WebOrigin: "https://reviews.example.com"}, nil
				},
				func(target string) error { opened = target; return nil },
			)
			cmd := UICmd()
			cmd.SetArgs(tt.args)

			require.NoError(t, cmd.Execute())
			assert.Equal(t, tt.want, opened)
		})
	}
}

func TestUICmdOpensPrefixedReviewRoutes(t *testing.T) {
	var opened string
	withUICommandDependencies(t,
		func() error { return nil },
		func() (*daemonapi.RuntimeInfo, error) {
			return &daemonapi.RuntimeInfo{
				WebOrigin:   "https://reviews.example.com",
				WebBasePath: "/roborev-ci",
			}, nil
		},
		func(target string) error { opened = target; return nil },
	)

	cmd := UICmd()
	cmd.SetArgs([]string{"42"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "https://reviews.example.com/roborev-ci/reviews/42", opened)
}

func TestUICmdPrintsURLBeforeBlockedOpener(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		withUICommandDependencies(t,
			func() error { return nil },
			func() (*daemonapi.RuntimeInfo, error) {
				return &daemonapi.RuntimeInfo{WebOrigin: "https://reviews.example.com"}, nil
			},
			func(string) error { <-release; return nil },
		)
		cmd := UICmd()
		var output bytes.Buffer
		cmd.SetOut(&output)
		done := make(chan error, 1)
		go func() { done <- cmd.Execute() }()
		synctest.Wait()
		assert.Equal(t, "Opening https://reviews.example.com/reviews\n", output.String())
		close(release)
		require.NoError(t, <-done)
	})
}

func TestUICmdRejectsInvalidJobIDs(t *testing.T) {
	for _, args := range [][]string{{"0"}, {"-1"}, {"nope"}, {"1", "2"}} {
		cmd := UICmd()
		cmd.SetArgs(args)
		require.Error(t, cmd.Execute())
	}
}

func TestUICmdRequiresBrowserMetadata(t *testing.T) {
	withUICommandDependencies(t,
		func() error { return nil },
		func() (*daemonapi.RuntimeInfo, error) { return &daemonapi.RuntimeInfo{}, nil },
		func(string) error { return nil },
	)
	cmd := UICmd()
	err := cmd.Execute()
	require.EqualError(t, err, "the daemon browser listener is disabled")
}

func TestUICmdExplainsPublishedDisabledReasons(t *testing.T) {
	cases := []struct {
		reason  string
		message string
	}{
		{
			reason: daemonapi.WebDisabledReasonMissingAssets,
			message: "this roborev build has no embedded web assets; " +
				"reinstall from an official release (or build with 'make build'), then run 'roborev daemon restart'",
		},
		{
			reason: daemonapi.WebDisabledReasonConfig,
			message: "the browser UI is disabled in config; " +
				"set enabled = true under [web] and run 'roborev daemon restart'",
		},
	}
	for _, testCase := range cases {
		withUICommandDependencies(t,
			func() error { return nil },
			func() (*daemonapi.RuntimeInfo, error) {
				return &daemonapi.RuntimeInfo{WebDisabledReason: testCase.reason}, nil
			},
			func(string) error { return nil },
		)
		cmd := UICmd()
		require.EqualError(t, cmd.Execute(), testCase.message)
	}
}

func TestUICmdPreservesDiscoveryAccessDenial(t *testing.T) {
	want := daemonapi.ErrDaemonAccessDenied
	withUICommandDependencies(t,
		func() error { return want },
		func() (*daemonapi.RuntimeInfo, error) { return nil, errors.New("unexpected discovery") },
		func(string) error { return nil },
	)
	cmd := UICmd()
	err := cmd.Execute()
	require.ErrorIs(t, err, want)
}

func TestUICmdOpenerErrorIncludesManualURL(t *testing.T) {
	withUICommandDependencies(t,
		func() error { return nil },
		func() (*daemonapi.RuntimeInfo, error) {
			return &daemonapi.RuntimeInfo{WebOrigin: "https://reviews.example.com"}, nil
		},
		func(string) error { return errors.New("no opener") },
	)
	cmd := UICmd()
	cmd.SetArgs([]string{"7"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "https://reviews.example.com/reviews/7")
	assert.Contains(t, err.Error(), "open this URL manually")
}

func TestUICmdMatchesExplicitServerToItsRuntime(t *testing.T) {
	originalServerAddr := lifecycle.ServerAddr
	originalParsed := lifecycle.ParsedServerEndpoint
	originalList := uiListAllRuntimes
	originalDiscover := uiGetAnyRunningDaemon
	originalProbe := uiProbeDaemon
	lifecycle.ServerAddr = "127.0.0.1:7474"
	lifecycle.ParsedServerEndpoint = nil
	uiListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
		return []*daemonapi.RuntimeInfo{
			{Address: "127.0.0.1:7373", WebOrigin: "https://other.example.com"},
			{Address: "127.0.0.1:7474", WebOrigin: "https://selected.example.com"},
		}, nil
	}
	uiGetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
		return nil, errors.New("must not use arbitrary discovery with --server")
	}
	uiProbeDaemon = func(daemonapi.DaemonEndpoint, time.Duration) (*daemonapi.PingInfo, error) {
		return &daemonapi.PingInfo{OK: true, Service: "roborev", Version: "test"}, nil
	}
	t.Cleanup(func() {
		lifecycle.ServerAddr = originalServerAddr
		lifecycle.ParsedServerEndpoint = originalParsed
		uiListAllRuntimes = originalList
		uiGetAnyRunningDaemon = originalDiscover
		uiProbeDaemon = originalProbe
	})

	var opened string
	originalEnsure := uiEnsureDaemon
	originalOpen := openBrowserURL
	uiEnsureDaemon = func() error { return nil }
	openBrowserURL = func(target string) error { opened = target; return nil }
	t.Cleanup(func() {
		uiEnsureDaemon = originalEnsure
		openBrowserURL = originalOpen
	})

	require.NoError(t, UICmd().Execute())
	assert.Equal(t, "https://selected.example.com/reviews", opened)
}

func TestUICmdMatchesEquivalentLoopbackServerToProbedDaemonPID(t *testing.T) {
	const livePID = 222
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(daemonapi.PingInfo{
			OK: true, Service: "roborev", Version: "test", PID: livePID,
		}))
	}))
	t.Cleanup(probe.Close)

	originalServerAddr := lifecycle.ServerAddr
	originalParsed := lifecycle.ParsedServerEndpoint
	originalList := uiListAllRuntimes
	originalOpen := openBrowserURL
	runtimeAddress := strings.TrimPrefix(probe.URL, "http://")
	lifecycle.ServerAddr = strings.Replace(runtimeAddress, "127.0.0.1", "localhost", 1)
	lifecycle.ParsedServerEndpoint = nil
	uiListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
		return []*daemonapi.RuntimeInfo{
			{PID: 111, Address: lifecycle.ServerAddr, WebOrigin: "https://stale.example.com"},
			{PID: livePID, Address: runtimeAddress, WebOrigin: "https://live.example.com"},
		}, nil
	}
	var opened string
	openBrowserURL = func(target string) error { opened = target; return nil }
	t.Cleanup(func() {
		lifecycle.ServerAddr = originalServerAddr
		lifecycle.ParsedServerEndpoint = originalParsed
		uiListAllRuntimes = originalList
		openBrowserURL = originalOpen
	})

	require.NoError(t, UICmd().Execute())
	assert.Equal(t, "https://live.example.com/reviews", opened)
}

func TestUICmdRejectsInvalidPublishedOrigin(t *testing.T) {
	for _, origin := range []string{
		"file:///tmp/reviews",
		"https://user@example.com",
		"https://reviews.example.com/path",
		"https://reviews.example.com?token=secret",
	} {
		withUICommandDependencies(t,
			func() error { return nil },
			func() (*daemonapi.RuntimeInfo, error) {
				return &daemonapi.RuntimeInfo{WebOrigin: origin}, nil
			},
			func(string) error { return nil },
		)
		cmd := UICmd()
		require.Error(t, cmd.Execute(), origin)
	}
}

func withUICommandDependencies(
	t *testing.T,
	ensure func() error,
	discover func() (*daemonapi.RuntimeInfo, error),
	open func(string) error,
) {
	t.Helper()
	originalEnsure := uiEnsureDaemon
	originalDiscover := uiGetAnyRunningDaemon
	originalOpen := openBrowserURL
	originalServerAddr := lifecycle.ServerAddr
	originalParsed := lifecycle.ParsedServerEndpoint
	lifecycle.ServerAddr = ""
	lifecycle.ParsedServerEndpoint = nil
	uiEnsureDaemon = ensure
	uiGetAnyRunningDaemon = discover
	openBrowserURL = open
	t.Cleanup(func() {
		uiEnsureDaemon = originalEnsure
		uiGetAnyRunningDaemon = originalDiscover
		openBrowserURL = originalOpen
		lifecycle.ServerAddr = originalServerAddr
		lifecycle.ParsedServerEndpoint = originalParsed
	})
}
