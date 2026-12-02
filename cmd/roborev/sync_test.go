package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
)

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

func TestSyncStatusHeldItems(t *testing.T) {
	for _, connected := range []bool{true, false} {
		t.Run(fmt.Sprint(connected), func(t *testing.T) {
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				response := daemon.SyncStatusOutput{}
				response.Body.Enabled = true
				response.Body.Connected = connected
				response.Body.PendingLimit = 1000
				for i := range 2 {
					attempts := 1
					if i == 1 {
						attempts = 3
					}
					response.Body.HeldBack = append(response.Body.HeldBack, storage.HeldSyncItem{Kind: "job", Attempts: attempts, Exhausted: i == 1, ID: int64(i + 1), Label: "commit abc", Reason: "invalid data", Since: time.Date(2026, 1, 2, 15, 4, 0, 0, time.Local)})
				}
				response.Body.HeldBack = append(response.Body.HeldBack, storage.HeldSyncItem{
					Kind: "experiment", Label: "prompt-v2",
					Reason: storage.ExperimentDefinitionConflictReason + "; local pending assignments: job 42",
					Since:  time.Date(2026, 1, 2, 15, 4, 0, 0, time.Local),
				})
				response.Body.HeldBack = append(response.Body.HeldBack,
					storage.HeldSyncItem{Kind: "review", ID: 8, Label: "commit def456", Reason: "unknown member risk_score", Since: time.Date(2026, 1, 2, 15, 4, 0, 0, time.Local)},
					storage.HeldSyncItem{Kind: "review", ID: 9, Reason: "schema_version 5", Since: time.Date(2026, 1, 2, 15, 4, 0, 0, time.Local)},
				)
				assert.NoError(t, json.MarshalWrite(w, response.Body))
			}))
			var out bytes.Buffer
			command := syncStatusCmd()
			command.SetOut(&out)
			require.NoError(t, command.Execute())
			assert.Contains(t, out.String(), "Held back: job 1 (commit abc: invalid data), failing since Jan 2 15:04, 1 upload attempt, retry pending")
			assert.Contains(t, out.String(), "Held back: job 2 (commit abc: invalid data), failing since Jan 2 15:04, 3 upload attempts, retry stopped; run 'roborev sync now' after fixing")
			detail := storage.ExperimentDefinitionConflictReason + "; local pending assignments: job 42"
			assert.Contains(t, out.String(), "Held back: experiment prompt-v2 ("+detail+"), since Jan 2 15:04")
			assert.Contains(t, out.String(), "2 reviews need a newer RoboRev")
			assert.Contains(t, out.String(), "Held back: review job 8 (commit def456: unknown member risk_score), since Jan 2 15:04")
			assert.Contains(t, out.String(), "Held back: review job 9 (schema_version 5), since Jan 2 15:04")
			if connected {
				assert.Contains(t, out.String(), "PostgreSQL: connected (5 held back)")
			} else {
				assert.Contains(t, out.String(), "PostgreSQL: disconnected")
				assert.NotContains(t, out.String(), "held back)")
			}
		})
	}
	t.Run("single held review", func(t *testing.T) {
		daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			response := daemon.SyncStatusOutput{}
			response.Body.Enabled = true
			response.Body.HeldBack = []storage.HeldSyncItem{{
				Kind: "review", ID: 5, Reason: "schema_version 5", Since: time.Date(2026, 1, 2, 15, 4, 0, 0, time.Local),
			}}
			assert.NoError(t, json.MarshalWrite(w, response.Body))
		}))
		var out bytes.Buffer
		command := syncStatusCmd()
		command.SetOut(&out)
		command.SetArgs([]string{})
		require.NoError(t, command.Execute())
		assert.Contains(t, out.String(), "1 review needs a newer RoboRev")
		assert.Contains(t, out.String(), "Held back: review job 5 (schema_version 5), since Jan 2 15:04")
	})
}
