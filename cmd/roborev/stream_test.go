package main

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

func TestStreamPreservesLargeFindingsEvent(t *testing.T) {
	event := `{"type":"review.completed","findings":"` + strings.Repeat("x", 2*1024*1024) + `"}` + "\n"
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/stream/events", r.URL.Path)
		_, _ = w.Write([]byte(event))
	}))
	var output bytes.Buffer
	cmd := streamCmd()
	cmd.SetOut(&output)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	require.ErrorContains(t, cmd.Execute(), "daemon closed the event stream")
	assert.Equal(t, event, output.String())
}

type brokenStreamOutput struct{}

func (brokenStreamOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestStreamDisconnect(t *testing.T) {
	for _, mode := range []string{"read", "write", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "cancel" {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					cancel()
					return
				}
				if mode == "read" {
					w.Header().Set("Content-Length", "100")
				}
				_, _ = io.WriteString(w, "{}")
			}))
			cmd := streamCmd()
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			cmd.SetOut(io.Discard)
			if mode == "write" {
				cmd.SetOut(brokenStreamOutput{})
			}
			err := cmd.ExecuteContext(ctx)
			switch mode {
			case "cancel":
				require.NoError(t, err)
			case "write":
				require.ErrorIs(t, err, io.ErrClosedPipe)
				require.ErrorContains(t, err, "write")
			case "read":
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.ErrorContains(t, err, "daemon closed the event stream")
			}
		})
	}
}
