package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
)

func TestSyncNowFailsWithoutCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, progress, output string
	}{
		{"push", `{"type":"progress","phase":"push","batch":1}` + "\n", "\rPushing: batch 1 (total: 0 jobs, 0 reviews, 0 comments)     \n"},
		{"pull", `{"type":"progress","phase":"pull","total_jobs":1}` + "\n", "\rPulled: 1 jobs, 0 reviews, 0 comments     \n"},
		{"empty", "", ""},
		{"truncated completion", `{"type":"complete","pushed":`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/sync/now", r.URL.Path)
				assert.Equal(t, "1", r.URL.Query().Get("stream"))
				_, err := fmt.Fprint(w, tc.progress)
				assert.NoError(t, err)
			}))
			var err error
			out := captureStdout(t, func() { err = syncNowCmd().Execute() })
			require.Error(t, err)
			require.ErrorContains(t, err, "before the daemon reported completion")
			require.ErrorContains(t, err, "roborev sync status")
			assert.Equal(t, tc.output, out)
		})
	}
}

func TestSyncNowReportsInterruptedStream(t *testing.T) {
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, err := fmt.Fprintln(w, `{"type":"progress","phase":"push","batch":1}`)
		assert.NoError(t, err)
	}))
	var err error
	out := captureStdout(t, func() { err = syncNowCmd().Execute() })
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.ErrorContains(t, err, "before the daemon reported completion")
	require.ErrorContains(t, err, "roborev sync status")
	assert.Equal(t, "\rPushing: batch 1 (total: 0 jobs, 0 reviews, 0 comments)     \n", out)
}

func TestSyncNowPrintsTotalsOnCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, progress, message, expectedMessage, output string
	}{
		{"push", `{"type":"progress","phase":"push","batch":1}`, "", "Sync completed", "\rPushing: batch 1 (total: 0 jobs, 0 reviews, 0 comments)     \n"},
		{"pull", `{"type":"progress","phase":"pull","total_jobs":1}`, "Sync completed", "Sync completed", "\rPulled: 1 jobs, 0 reviews, 0 comments     \n"},
		{"incomplete", `{"type":"progress","phase":"push","batch":1}`, "Sync incomplete: more work is waiting", "Sync incomplete: more work is waiting", "\rPushing: batch 1 (total: 0 jobs, 0 reviews, 0 comments)     \n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := fmt.Fprintln(w, tc.progress)
				assert.NoError(t, err)
				message := ""
				if tc.message != "" {
					message = fmt.Sprintf(`,"message":%q`, tc.message)
				}
				_, err = fmt.Fprintf(w, `{"type":"complete"%s,"pushed":{"jobs":2,"reviews":3,"responses":4},"pulled":{"jobs":1,"reviews":0,"responses":0}}`+"\n", message)
				assert.NoError(t, err)
			}))
			var err error
			out := captureStdout(t, func() { err = syncNowCmd().Execute() })
			require.NoError(t, err)
			assert.Equal(t, tc.output+tc.expectedMessage+"\nPushed: 2 jobs, 3 reviews, 4 comments\nPulled: 1 jobs, 0 reviews, 0 comments\n", out)
		})
	}
}

func TestSyncStatusUsesDaemon(t *testing.T) {
	machineID := uuid.New()
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/sync/status", r.URL.Path)
		assert.Equal(t, http.MethodGet, r.Method)
		w.Header().Set("Content-Type", "application/json")
		response := daemon.SyncStatusOutput{}
		response.Body.Enabled = true
		response.Body.Message = "waiting for connection"
		response.Body.Interval = "7m"
		response.Body.MachineName = "test-machine"
		response.Body.MachineID = &machineID
		response.Body.Warnings = []string{"configuration warning"}
		response.Body.PendingPush = daemon.SyncPendingCounts{Jobs: 1000, Reviews: 2, Comments: 3}
		response.Body.PendingLimit = 1000
		response.Body.PendingIncomplete = true
		assert.NoError(t, json.MarshalWrite(w, response.Body))
	}))
	var out bytes.Buffer
	command := syncStatusCmd()
	command.SetOut(&out)
	command.SetArgs([]string{})
	require.NoError(t, command.Execute())
	assert.Equal(t, "Sync: enabled\nInterval: 7m\nMachine name: test-machine\nWarning: configuration warning\nMachine ID: "+machineID.String()+"\n\nWarning: some pending jobs, reviews, or comments may be missing from the counts\nPending push: >=1000 jobs, 2 reviews, 3 comments\n\nPostgreSQL: disconnected\nwaiting for connection\n", out.String())
}

func TestSyncStatusDisabled(t *testing.T) {
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		response := daemon.SyncStatusOutput{}
		response.Body.Message = "sync not enabled"
		assert.NoError(t, json.MarshalWrite(w, response.Body))
	}))
	var out bytes.Buffer
	command := syncStatusCmd()
	command.SetOut(&out)
	command.SetArgs([]string{})
	require.NoError(t, command.Execute())
	assert.Equal(t, "Sync: disabled\n\nEnable in ~/.roborev/config.toml: set enabled = true under [sync], then use either postgres_url or [sync.targets.NAME] tables, not both. Restart the daemon.\n", out.String())
}

func TestSyncStatusReportsDaemonProblemDetail(t *testing.T) {
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusInternalServerError)
		_, err := w.Write([]byte(`{"status":500,"title":"Internal Server Error","detail":"could not read pending sync work"}`))
		assert.NoError(t, err)
	}))
	command := syncStatusCmd()
	command.SetArgs([]string{})
	err := command.Execute()
	require.Error(t, err)
	assert.ErrorContains(t, err, "could not read pending sync work")
}

func TestNamedSyncStatus(t *testing.T) {
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		response := daemon.SyncStatusOutput{}
		response.Body.Enabled = true
		response.Body.Interval = "1h"
		response.Body.PendingLimit = 1000
		response.Body.DormantPending = 3
		response.Body.Targets = []daemon.SyncTargetStatus{
			{Name: "one", Connected: true, Message: "connected", PendingPush: daemon.SyncPendingCounts{Jobs: 1000}},
			{Name: "two", Paused: true, Message: "confirm database", PendingIncomplete: true},
		}
		assert.NoError(t, json.MarshalWrite(w, response.Body))
	}))
	var out bytes.Buffer
	cmd := syncStatusCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "Sync: enabled\nInterval: 1h\n\nDormant pending: 3\n\nTarget one\n  Pending push: >=1000 jobs, 0 reviews, 0 comments\n  PostgreSQL: connected\n\nTarget two\n  Warning: pending counts may be incomplete\n  Pending push: 0 jobs, 0 reviews, 0 comments\n  PostgreSQL: paused\n  confirm database\n", out.String())
}

func TestNamedSyncNow(t *testing.T) {
	for _, tc := range []struct{ name, end, wantError string }{
		{"failure", `{"type":"error","error":"one: offline; incomplete: two (run sync now again or wait for background sync)"}`, "one: offline; incomplete: two (run sync now again or wait for background sync)"},
		{"success", `{"type":"complete","targets":[{"name":"one","message":"Sync completed","pushed":{"jobs":2}},{"name":"two","message":"Sync completed","pushed":{"reviews":1}}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, name := range []string{"one", "two"} {
					_, err := fmt.Fprintf(w, "{\"type\":\"progress\",\"phase\":\"push\",\"target\":%q,\"batch\":1}\n", name)
					assert.NoError(t, err)
				}
				_, err := fmt.Fprintln(w, tc.end)
				assert.NoError(t, err)
			}))
			var err error
			out := captureStdout(t, func() { err = syncNowCmd().Execute() })
			a := assert.New(t)
			a.Contains(out, "[one] Pushing: batch 1")
			a.Contains(out, "[two] Pushing: batch 1")
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
				a.NotContains(out, "Pulled")
				a.Contains(out, "Target one\nSync completed\nPushed: 2 jobs")
				a.Contains(out, "Target two\nSync completed\nPushed: 0 jobs, 1 reviews")
			}
		})
	}
}

func TestSyncNowTimeoutAndCancellation(t *testing.T) {
	observed := make(chan bool, 1)
	daemon.SetClientResponseObserver(func(_ daemon.DaemonEndpoint, req *http.Request, _ *http.Response) {
		if req.URL.Path == "/api/sync/now" {
			_, hasDeadline := req.Context().Deadline()
			observed <- hasDeadline
		}
	})
	t.Cleanup(func() { daemon.SetClientResponseObserver(nil) })
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	cmd := syncNowCmd()
	cmd.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()
	hasDeadline := <-observed
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	assert.False(t, hasDeadline, "sync request must not impose a total deadline")
}
