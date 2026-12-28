package main

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
)

func TestBackfillTokensUsesDaemon(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(map[bool]string{false: "update", true: "dry run"}[dryRun], func(t *testing.T) {
			clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/maintenance/tokens/backfill", r.URL.Path)
				assert.Equal(t, http.MethodPost, r.Method)
				var request struct {
					DryRun bool `json:"dry_run"`
				}
				assert.NoError(t, json.UnmarshalRead(r.Body, &request))
				assert.Equal(t, dryRun, request.DryRun)
				w.Header().Set("Content-Type", "application/json")
				_, err := w.Write([]byte(`{"total":2,"updated":1,"skipped":1,"failed":0,"jobs":[{"job_id":7,"agent":"codex","summary":"1,000 tokens"}]}`))
				assert.NoError(t, err)
			}))
			var out bytes.Buffer
			command := backfillTokensCmd()
			command.SetOut(&out)
			command.SetArgs([]string{})
			if dryRun {
				command.SetArgs([]string{"--dry-run"})
			}
			require.NoError(t, command.Execute())
			action := "Updated"
			if dryRun {
				action = "Would update"
			}
			assert.Equal(t, "job 7 (codex): 1,000 tokens\n\n"+action+" 1/2 jobs (1 skipped, 0 failed)\n", out.String())
		})
	}
}

func TestBackfillVerdictsUsesDaemon(t *testing.T) {
	clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/maintenance/verdicts/backfill", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"count":3}`))
		assert.NoError(t, err)
	}))
	var out bytes.Buffer
	command := backfillVerdictsCmd()
	command.SetOut(&out)
	command.SetArgs([]string{})
	require.NoError(t, command.Execute())
	assert.Equal(t, "Backfilled verdict_bool for 3 reviews.\n", out.String())
}

func TestMaintenanceCommandsReportDaemonFailureDetail(t *testing.T) {
	const problemJSON = "application/problem+json"
	for _, tc := range []struct {
		name        string
		cmd         func() *cobra.Command
		args        []string
		contentType string
		status      int
		body, want  string
	}{
		{
			"backfill verdicts", backfillVerdictsCmd,
			[]string{},
			problemJSON, http.StatusInternalServerError,
			`{"status":500,"title":"Internal Server Error","detail":"could not repair review verdicts"}`, "could not repair review verdicts",
		},
		{
			"sync status", syncStatusCmd,
			[]string{},
			problemJSON, http.StatusInternalServerError,
			`{"status":500,"title":"Internal Server Error","detail":"could not read pending sync work"}`, "could not read pending sync work",
		},
		{
			"legacy reviews", legacyReviewsCmd,
			[]string{"--db", filepath.Join(t.TempDir(), "other.db"), "convert"},
			"", http.StatusBadRequest,
			`{"detail":"use --server to select the daemon that owns the database"}`, "use --server",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.contentType != "" {
					w.Header().Set("Content-Type", tc.contentType)
				}
				w.WriteHeader(tc.status)
				_, err := w.Write([]byte(tc.body))
				assert.NoError(t, err)
			}))
			command := tc.cmd()
			command.SetArgs(tc.args)
			err := command.Execute()
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}
