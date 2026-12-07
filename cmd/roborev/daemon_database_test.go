package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/fslink"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/telemetry"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/version"
)

func TestCheckDaemonDatabasePath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	for _, tc := range []struct {
		name    string
		path    string
		wantErr bool
	}{
		{name: "file", path: file},
		{name: "missing nested path", path: filepath.Join(dir, "missing", "nested", "reviews.db")},
		{name: "file parent", path: filepath.Join(file, "reviews.db"), wantErr: true},
		{name: "directory", path: dir, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkDaemonDatabasePath(tc.path)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tc.name == "missing nested path" {
				entries, err := os.ReadDir(dir)
				require.NoError(t, err)
				assert.Len(t, entries, 1, "the permission check must remove its temporary probe")
			}
		})
	}
	_, err := os.Stat(filepath.Join(dir, "missing"))
	assert.True(t, os.IsNotExist(err))
}

func TestCheckDaemonDatabasePathRejectsUnwritableAncestor(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission check requires a non-root POSIX user")
	}
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	path := filepath.Join(dir, "missing", "nested", "reviews.db")
	require.ErrorContains(t, checkDaemonDatabasePath(path), "not writable")
	assert.NoDirExists(t, filepath.Join(dir, "missing"))
}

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
	owner, err := lockDaemonDatabase(alias)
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
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, daemon.TelemetryEventsPath, strings.NewReader(`{"event":"screen_viewed","properties":{"screen":"queue","surface":"tui"}}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	assert.Equal(t, http.StatusAccepted, response.Code)
	assert.JSONEq(t, `{"status":"queued"}`, response.Body.String())
	assert.FileExists(t, telemetry.DailyClaimsPath(filepath.Join(dir, "test.db")))
	assert.NoFileExists(t, telemetry.DailyClaimsPath(alias))
}

func TestDaemonDatabaseHasOneOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	owner, err := lockDaemonDatabase(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	_, err = lockDaemonDatabase(path)
	require.ErrorContains(t, err, "already owned by a daemon")
	require.NoError(t, owner.Close())
	next, err := lockDaemonDatabase(path)
	require.NoError(t, err)
	require.NoError(t, next.Close())
}

func TestDaemonRunRejectsOtherOwnerBeforeMigration(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	path := storage.DefaultDBPath()
	db, err := storage.Open(path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "DELETE FROM sync_state WHERE key = 'repo_names_from_identity'")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	owner, err := lockDaemonDatabase(path)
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

func TestDaemonDatabaseAliasesHaveOneOwner(t *testing.T) {
	for _, relative := range []bool{false, true} {
		t.Run(fmt.Sprint(relative), func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "reviews.db")
			alias := filepath.Join(t.TempDir(), "alias.db")
			destination := target
			if relative {
				var err error
				destination, err = filepath.Rel(filepath.Dir(alias), target)
				require.NoError(t, err)
			}
			if err := os.Symlink(destination, alias); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			owner, err := lockDaemonDatabase(alias)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, owner.Close()) })
			for _, created := range []bool{false, true} {
				if created {
					db, err := storage.Open(alias)
					require.NoError(t, err)
					require.NoError(t, db.Close())
				}
				other, err := lockDaemonDatabase(target)
				if other != nil {
					require.NoError(t, other.Close())
				}
				require.ErrorContains(t, err, "already owned by a daemon")
			}
		})
	}
}

func TestDaemonDatabaseDirectoryAliasesHaveOneOwner(t *testing.T) {
	dir := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	_, err := fslink.LinkDir(dir, alias)
	require.NoError(t, err)

	owner, err := lockDaemonDatabase(filepath.Join(alias, "reviews.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })

	other, err := lockDaemonDatabase(filepath.Join(dir, "reviews.db"))
	if other != nil {
		require.NoError(t, other.Close())
	}
	require.ErrorContains(t, err, "already owned by a daemon")
}
