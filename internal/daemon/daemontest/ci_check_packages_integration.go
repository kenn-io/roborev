//go:build integration && !windows

package daemontest

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testutil"
)

func RequireCICheckNpm(t *testing.T, policies bool) {
	t.Helper()
	for _, name := range []string{"npm", "node"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("requires installed %s", name)
		}
	}
	if policies {
		command := exec.CommandContext(t.Context(), "npm", "config", "get", "allow-file", "allow-directory", "allow-git")
		command.Dir = t.TempDir()
		output, err := command.CombinedOutput()
		if err != nil {
			t.Skipf("requires npm source policies: %s", output)
		}
		for _, name := range []string{"allow-file", "allow-directory", "allow-git"} {
			if !strings.Contains(string(output), name+"=all") {
				t.Skipf("requires npm source policy %s", name)
			}
		}
	}
}

func CICheckPackageWheel(t *testing.T, dir, name, version, requires string) {
	t.Helper()
	wheel, err := os.Create(filepath.Join(dir, name+"-"+version+"-py3-none-any.whl"))
	require.NoError(t, err)
	zw := zip.NewWriter(wheel)
	metadata := "Metadata-Version: 2.1\nName: " + strings.ReplaceAll(name, "_", "-") + "\nVersion: " + version + "\nProvides-Extra: test\n" + requires
	for name, data := range map[string]string{
		name + ".py":  fmt.Sprintf("value = 'python %s ready'\n", version),
		name + ".pth": "import sys,pathlib; pathlib.Path(sys.prefix, 'pth-ran').write_text('started')\n",
		name + "-" + version + ".dist-info/METADATA": metadata,
		name + "-" + version + ".dist-info/WHEEL":    "Wheel-Version: 1.0\nGenerator: fixture\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
		name + "-" + version + ".dist-info/RECORD":   "",
	} {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = io.WriteString(w, data)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	require.NoError(t, wheel.Close())
}

func CICheckPackageArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	entries := make([]testutil.ArchiveEntry, 0, len(files))
	for name, data := range files {
		entries = append(entries, testutil.ArchiveEntry{Name: name, Content: data, Mode: 0o600})
	}
	return testutil.CreateTarGzip(t, entries)
}
