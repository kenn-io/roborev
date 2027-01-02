package data

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/session"
)

func TestRunSyncPushAllConfirmationFlows(t *testing.T) {
	origTerminal := syncInputIsTerminal
	t.Cleanup(func() { syncInputIsTerminal = origTerminal })

	newTestServer := func(t *testing.T, preview map[string]any, pushCalls *atomic.Int32, gotTarget *string) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/sync/push-all/preview":
				w.Header().Set("Content-Type", "application/json")
				_ = json.MarshalWrite(w, preview)
			case r.Method == http.MethodPost && r.URL.Path == "/api/sync/push-all":
				pushCalls.Add(1)
				if gotTarget != nil {
					*gotTarget = r.URL.Query().Get("target_database_id")
				}
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = io.WriteString(w, `{"type":"complete","message":"Sync completed","pushed":{"jobs":3,"reviews":2,"responses":1},"pulled":{"jobs":0,"reviews":0,"responses":0}}`+"\n")
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	const previewTargetID = "11111111-2222-3333-4444-555555555555"
	previewWithRows := map[string]any{
		"enabled":                true,
		"target_database_id":     previewTargetID,
		"other_machines":         2,
		"jobs":                   3,
		"reviews":                2,
		"comments":               1,
		"experiment_definitions": 0,
		"experiment_assignments": 0,
		"total_rows":             6,
	}

	t.Run("no cached rows from other machines", func(t *testing.T) {
		var pushCalls atomic.Int32
		srv := newTestServer(t, map[string]any{"enabled": true, "target_database_id": previewTargetID, "total_rows": 0}, &pushCalls, nil)
		api := session.NewDaemonAPI(srv.URL, srv.Client())

		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		cmd.SetIn(strings.NewReader(""))
		cmd.SetContext(t.Context())

		require.NoError(t, runSyncPushAll(cmd, api, api, false))
		assert.Contains(t, out.String(), "No cached history from other machines to push.")
		assert.Zero(t, pushCalls.Load())
	})

	t.Run("non-interactive without --yes refuses", func(t *testing.T) {
		syncInputIsTerminal = func(io.Reader) bool { return false }
		var pushCalls atomic.Int32
		srv := newTestServer(t, previewWithRows, &pushCalls, nil)
		api := session.NewDaemonAPI(srv.URL, srv.Client())

		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		cmd.SetIn(strings.NewReader(""))
		cmd.SetContext(t.Context())

		err := runSyncPushAll(cmd, api, api, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "6 cached rows from 2 other machines")
		assert.Contains(t, err.Error(), "--yes")
		assert.Contains(t, out.String(), "Cached history from 2 other machines ready to push: 6 rows (3 jobs, 2 reviews, 1 comments).")
		assert.Zero(t, pushCalls.Load())
	})

	t.Run("non-interactive with --yes uploads and binds target database ID", func(t *testing.T) {
		syncInputIsTerminal = func(io.Reader) bool { return false }
		var pushCalls atomic.Int32
		var gotTarget string
		srv := newTestServer(t, previewWithRows, &pushCalls, &gotTarget)
		api := session.NewDaemonAPI(srv.URL, srv.Client())

		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		cmd.SetIn(strings.NewReader(""))
		cmd.SetContext(t.Context())

		require.NoError(t, runSyncPushAll(cmd, api, api, true))
		assert.Equal(t, int32(1), pushCalls.Load())
		assert.Equal(t, previewTargetID, gotTarget)
		assert.Contains(t, out.String(), "Pushed: 3 jobs, 2 reviews, 1 comments")
	})

	t.Run("interactive cancel skips upload", func(t *testing.T) {
		syncInputIsTerminal = func(io.Reader) bool { return true }
		var pushCalls atomic.Int32
		srv := newTestServer(t, previewWithRows, &pushCalls, nil)
		api := session.NewDaemonAPI(srv.URL, srv.Client())

		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		cmd.SetIn(strings.NewReader("n\n"))
		cmd.SetContext(t.Context())

		require.NoError(t, runSyncPushAll(cmd, api, api, false))
		assert.Contains(t, out.String(), "server 11111111")
		assert.Contains(t, out.String(), "Canceled.")
		assert.Zero(t, pushCalls.Load())
	})

	t.Run("interactive yes uploads and binds target database ID", func(t *testing.T) {
		syncInputIsTerminal = func(io.Reader) bool { return true }
		var pushCalls atomic.Int32
		var gotTarget string
		srv := newTestServer(t, previewWithRows, &pushCalls, &gotTarget)
		api := session.NewDaemonAPI(srv.URL, srv.Client())

		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		cmd.SetIn(strings.NewReader("y\n"))
		cmd.SetContext(t.Context())

		require.NoError(t, runSyncPushAll(cmd, api, api, false))
		assert.Equal(t, int32(1), pushCalls.Load())
		assert.Equal(t, previewTargetID, gotTarget)
		assert.Contains(t, out.String(), "Pushed: 3 jobs, 2 reviews, 1 comments")
	})
}
