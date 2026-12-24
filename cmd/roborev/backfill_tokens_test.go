package main

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/data"
)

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
			"backfill verdicts", data.BackfillVerdictsCmd,
			[]string{},
			problemJSON, http.StatusInternalServerError,
			`{"status":500,"title":"Internal Server Error","detail":"could not repair review verdicts"}`, "could not repair review verdicts",
		},
		{
			"sync status", data.SyncStatusCmd,
			[]string{},
			problemJSON, http.StatusInternalServerError,
			`{"status":500,"title":"Internal Server Error","detail":"could not read pending sync work"}`, "could not read pending sync work",
		},
		{
			"legacy reviews", data.LegacyReviewsCmd,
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
