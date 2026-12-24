package service

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/telemetry"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/version"
)

func TestDaemonTelemetryScreenViewedUsesDatabaseClaimsPath(t *testing.T) {
	// Process-wide telemetry opt-out requires a separate test process.
	if os.Getenv("ROBOREV_TEST_DAEMON_TELEMETRY") != "1" {
		executable, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestDaemonTelemetryScreenViewedUsesDatabaseClaimsPath$")
		cmd.Env = append(os.Environ(), "ROBOREV_TEST_DAEMON_TELEMETRY=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	originalVersion := version.Version
	version.Version = testutil.SetTelemetryReleaseEnv(t)
	t.Cleanup(func() { version.Version = originalVersion })
	t.Setenv(telemetry.EnabledEnv, "1")
	t.Setenv(telemetry.GenericEnabledEnv, "1")
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	db, dir := testutil.OpenTestDBWithDir(t)
	alias := filepath.Join(t.TempDir(), "alias.db")
	if err := os.Symlink(filepath.Join(dir, "test.db"), alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	owner, err := lifecycle.LockDaemonDatabase(alias)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	endpoint, _ := testutil.NewPostHogStub(t)
	reporter := newDaemonTelemetry(owner, telemetry.Options{
		Database: db,
		APIKey:   testutil.PostHogTestAPIKey,
		Endpoint: endpoint,
	})
	t.Cleanup(func() { require.NoError(t, reporter.Close()) })
	require.True(t, reporter.Enabled())
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	server.SetTelemetry(reporter)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, daemonapi.TelemetryEventsPath, strings.NewReader(`{"event":"screen_viewed","properties":{"screen":"queue","surface":"tui"}}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	assert.Equal(t, http.StatusAccepted, response.Code)
	assert.JSONEq(t, `{"status":"queued"}`, response.Body.String())
	assert.FileExists(t, telemetry.DailyClaimsPath(filepath.Join(dir, "test.db")))
	assert.NoFileExists(t, telemetry.DailyClaimsPath(alias))
}

func TestDaemonRunRejectsOtherOwnerBeforeMigration(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	path := storage.DefaultDBPath()
	db, err := storage.Open(path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "DELETE FROM sync_state WHERE key = 'repo_names_from_identity'")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	owner, err := lifecycle.LockDaemonDatabase(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	cmd := daemonRunCmd()
	cmd.SetArgs([]string{"--db", path})
	require.ErrorContains(t, cmd.Execute(), "already owned by a daemon")
	read, err := storage.OpenReadOnly(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, read.Close()) })
	marker, err := read.GetSyncState("repo_names_from_identity")
	require.NoError(t, err)
	require.Empty(t, marker, "rejected startup must not run the pending migration")
}
