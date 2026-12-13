package requestsigning

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signing-init requires POSIX permissions")
	}
	path := filepath.Join(t.TempDir(), "reader.key")
	require.NoError(t, GenerateKey(path))
	_, err := ReadKey("reader", path, "")
	require.NoError(t, err)
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	require.ErrorContains(t, GenerateKey(path), "requires a new secret file")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after, "an existing signing key must be left unchanged")

	_, err = ReadKey("reader", path+" ", "")
	require.ErrorContains(t, err, "leading or trailing whitespace")
	assert.NotContains(t, err.Error(), path)

	fresh := filepath.Join(t.TempDir(), "reader.key")
	err = GenerateKey(fresh + " ")
	require.ErrorContains(t, err, "leading or trailing whitespace")
	assert.NotContains(t, err.Error(), fresh)
	assert.NoFileExists(t, fresh)
	assert.NoFileExists(t, fresh+" ")

	shared := t.TempDir()
	require.NoError(t, os.Chmod(shared, 0o770))
	require.ErrorContains(t, GenerateKey(filepath.Join(shared, "reader.key")), "writable by group or others")
	assert.NoFileExists(t, filepath.Join(shared, "reader.key"))
}

func TestNativeSecretInput(t *testing.T) {
	k := testKey(t)
	t.Setenv("TEST_SIGNING_SECRET", hex.EncodeToString(k.Secret))
	got, err := ReadKey(k.ID, "", "TEST_SIGNING_SECRET")
	require.NoError(t, err)
	assert.Equal(t, k.Secret, got.Secret)
	_, err = ReadKey(k.ID, "file", "TEST_SIGNING_SECRET")
	require.Error(t, err)
	t.Setenv("TEST_SIGNING_SECRET", "invalid")
	_, err = ReadKey(k.ID, "", "TEST_SIGNING_SECRET")
	require.Error(t, err)
	t.Run("private file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file mode assertions")
		}
		p := filepath.Join(t.TempDir(), "key")
		require.NoError(t, os.WriteFile(p, []byte(hex.EncodeToString(k.Secret)+"\n"), 0o600))
		_, err := ReadKey(k.ID, p, "")
		require.NoError(t, err)
		require.NoError(t, os.Chmod(p, 0o644))
		_, err = ReadKey(k.ID, p, "")
		require.Error(t, err)
		require.NoError(t, os.Chmod(p, 0o600))
		t.Setenv("HOME", filepath.Dir(p))
		_, err = ReadKey(k.ID, "~/key", "")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(p, []byte(strings.Repeat("0", 130)), 0o600))
		_, err = ReadKey(k.ID, p, "")
		require.Error(t, err)
	})
}

func TestReadKeyRefusesRootOwnedWorldReadableFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode assertions")
	}
	const path = "/etc/hosts"
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Skip("needs a root-owned 0644 file")
	}
	_, err = ReadKey("reader", path, "")
	require.ErrorContains(t, err, "accessible to its owner only")
	assert.NotContains(t, err.Error(), path)
}
