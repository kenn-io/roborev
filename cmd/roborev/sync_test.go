package main

import (
	"bytes"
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
		{"truncated completion", `{"type":"complete","message":"Sync completed","pushed":`, ""},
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
		name, progress, output string
	}{
		{"push", `{"type":"progress","phase":"push","batch":1}`, "\rPushing: batch 1 (total: 0 jobs, 0 reviews, 0 comments)     \n"},
		{"pull", `{"type":"progress","phase":"pull","total_jobs":1}`, "\rPulled: 1 jobs, 0 reviews, 0 comments     \n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := fmt.Fprintln(w, tc.progress)
				assert.NoError(t, err)
				_, err = fmt.Fprintln(w, `{"type":"complete","message":"Sync completed","pushed":{"jobs":2,"reviews":3,"responses":4},"pulled":{"jobs":1,"reviews":0,"responses":0}}`)
				assert.NoError(t, err)
			}))
			var err error
			out := captureStdout(t, func() { err = syncNowCmd().Execute() })
			require.NoError(t, err)
			assert.Equal(t, tc.output+"Sync completed\nPushed: 2 jobs, 3 reviews, 4 comments\nPulled: 1 jobs, 0 reviews, 0 comments\n", out)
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
	assert.Equal(t, "Sync: disabled\n\nEnable in ~/.roborev/config.toml:\n  [sync]\n  enabled = true\n  postgres_url = \"postgres://...\"\n", out.String())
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

func TestSyncNowPrintsIncompleteAndError(t *testing.T) {
	for _, tc := range []struct{ name, record, output, err string }{
		{"incomplete", `{"type":"complete","message":"Sync incomplete: more work is waiting"}`, "Sync incomplete: more work is waiting", ""},
		{"error", `{"type":"error","error":"upload denied"}`, "", "sync failed: upload denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := fmt.Fprintln(w, tc.record)
				assert.NoError(t, err)
			}))
			var err error
			out := captureStdout(t, func() { err = syncNowCmd().Execute() })
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				assert.NotContains(t, out, "Sync completed")
			} else {
				require.NoError(t, err)
				assert.Contains(t, out, tc.output)
			}
		})
	}
}
