package browser

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenBrowserUsesPlatformCommandWithoutShell(t *testing.T) {
	tests := []struct {
		goos     string
		wantName string
		wantArgs []string
	}{
		{goos: "darwin", wantName: "open", wantArgs: []string{"https://example.com/reviews"}},
		{goos: "windows", wantName: "rundll32", wantArgs: []string{"url.dll,FileProtocolHandler", "https://example.com/reviews"}},
		{goos: "linux", wantName: "xdg-open", wantArgs: []string{"https://example.com/reviews"}},
	}
	for _, tt := range tests {
		t.Run(tt.goos, func(t *testing.T) {
			originalGOOS := goos
			originalStart := startCommand
			goos = tt.goos
			var gotName string
			var gotArgs []string
			startCommand = func(name string, args ...string) (func() error, error) {
				gotName = name
				gotArgs = append([]string(nil), args...)
				return func() error { return nil }, nil
			}
			t.Cleanup(func() {
				goos = originalGOOS
				startCommand = originalStart
			})

			require.NoError(t, platformOpen("https://example.com/reviews"))
			assert.Equal(t, tt.wantName, gotName)
			assert.Equal(t, tt.wantArgs, gotArgs)
			assert.NotEqual(t, "sh", gotName)
			assert.NotEqual(t, "cmd", gotName)
		})
	}
}

func TestOpenBrowserDoesNotWaitForLongRunningOpener(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		originalGOOS := goos
		originalStart := startCommand
		goos = "linux"
		release := make(chan struct{})
		startCommand = func(string, ...string) (func() error, error) {
			return func() error {
				<-release
				return nil
			}, nil
		}
		t.Cleanup(func() {
			close(release)
			goos = originalGOOS
			startCommand = originalStart
		})

		start := time.Now()
		require.NoError(t, platformOpen("https://example.com/reviews"))
		assert.Equal(t, openerFailureWindow, time.Since(start))
	})
}

func TestOpenBrowserReturnsStartFailure(t *testing.T) {
	originalGOOS := goos
	originalStart := startCommand
	goos = "linux"
	want := errors.New("opener unavailable")
	startCommand = func(string, ...string) (func() error, error) {
		return nil, want
	}
	t.Cleanup(func() {
		goos = originalGOOS
		startCommand = originalStart
	})

	require.ErrorIs(t, platformOpen("https://example.com/reviews"), want)
}
