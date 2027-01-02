package lifecycle

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/fslink"

	"go.kenn.io/roborev/internal/storage"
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
			err := CheckDaemonDatabasePath(tc.path)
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
	require.ErrorContains(t, CheckDaemonDatabasePath(path), "not writable")
	assert.NoDirExists(t, filepath.Join(dir, "missing"))
}

func TestDaemonDatabaseHasOneOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	owner, err := LockDaemonDatabase(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	_, err = LockDaemonDatabase(path)
	require.ErrorContains(t, err, "already owned by a daemon")
	require.NoError(t, owner.Close())
	next, err := LockDaemonDatabase(path)
	require.NoError(t, err)
	require.NoError(t, next.Close())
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
			owner, err := LockDaemonDatabase(alias)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, owner.Close()) })
			for _, created := range []bool{false, true} {
				if created {
					db, err := storage.Open(alias)
					require.NoError(t, err)
					require.NoError(t, db.Close())
				}
				other, err := LockDaemonDatabase(target)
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

	owner, err := LockDaemonDatabase(filepath.Join(alias, "reviews.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })

	other, err := LockDaemonDatabase(filepath.Join(dir, "reviews.db"))
	if other != nil {
		require.NoError(t, other.Close())
	}
	require.ErrorContains(t, err, "already owned by a daemon")
}
