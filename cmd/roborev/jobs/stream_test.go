package jobs

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
)

func TestStreamReconnectWaitUsesContextAndTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		require.NoError(t, waitForStreamReconnect(t.Context(), time.Second))
		assert.Equal(t, time.Second, time.Since(start))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- waitForStreamReconnect(ctx, time.Hour) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		require.ErrorIs(t, <-done, context.Canceled)
		assert.Equal(t, time.Second, time.Since(start))
	})
}

func TestStreamTermination(t *testing.T) {
	t.Run("local key refused", func(t *testing.T) {
		clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		cmd := StreamCmd()
		cmd.SetOut(io.Discard)
		require.ErrorContains(t, cmd.Execute(), "auth_key")
	})
	t.Run("daemon closed after large findings event", func(t *testing.T) {
		event := `{"type":"review.completed","findings":"` + strings.Repeat("x", 2*1024*1024) + `"}` + "\n"
		clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/stream/events", r.URL.Path)
			_, _ = w.Write([]byte(event))
		}))
		var output bytes.Buffer
		cmd := StreamCmd()
		cmd.SetOut(&output)
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		err := cmd.Execute()
		require.ErrorContains(t, err, "daemon closed the event stream")
		assert.Contains(t, err.Error(), "same command")
		var stderr bytes.Buffer
		cmd.SetErr(&stderr)
		cli.RenderError(cmd, nil, err)
		assert.NotContains(t, stderr.String(), "--help")
		assert.Equal(t, event, output.String())
	})
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			cancel()
		}))
		cmd := StreamCmd()
		cmd.SetOut(io.Discard)
		require.NoError(t, cmd.ExecuteContext(ctx))
	})
}
