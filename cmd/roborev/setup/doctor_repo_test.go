package setup

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestDoctorExplicitRepo(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	outside := t.TempDir()
	for _, path := range []string{outside, filepath.Join(repo.Root, "missing")} {
		root := clitest.NewRoot(DoctorCmd())
		var stderr, stdout bytes.Buffer
		root.SetErr(&stderr)
		root.SetOut(&stdout)
		require.Equal(t, 4, cli.Execute(root, []string{"doctor", "--json", "--repo", path}), stderr.String())
		assert.Empty(t, stdout.String())
		var failure struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(stderr.Bytes(), &failure))
		assert.Contains(t, failure.Error.Message, path)
	}
	t.Run("symlinks", func(t *testing.T) {
		sub := filepath.Join(repo.Root, "sub")
		require.NoError(t, os.Mkdir(sub, 0o755))
		alias := filepath.Join(outside, "alias")
		escape := filepath.Join(repo.Root, "escape")
		if err := os.Symlink(sub, alias); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		require.NoError(t, os.Symlink(outside, escape))
		cmd := DoctorCmd()
		require.NoError(t, cmd.Flags().Set("repo", escape))
		_, err := doctorRepoRoot(cmd)
		require.Error(t, err)
		require.NoError(t, cmd.Flags().Set("repo", alias))
		want, err := filepath.EvalSymlinks(repo.Root)
		require.NoError(t, err)
		got, err := doctorRepoRoot(cmd)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})
}
