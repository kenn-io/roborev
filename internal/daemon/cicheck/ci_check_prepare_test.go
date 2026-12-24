package cicheck

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/testutil"
)

// Package preparation routes each installer through its trusted tools and environment.
func TestCICheckPackagesPreparation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires shell fixtures")
	}
	selected, shims, _ := daemontest.CICheckMiseFixture(t)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tools, _ := daemontest.CICheckPackagePythonFixture(t)
	t.Setenv("PATH", strings.Join([]string{tools, shims, "/usr/bin", "/bin"}, string(os.PathListSeparator)))
	bunScript := `#!/bin/sh
[ "$GIT_CONFIG_VALUE_0" = "AUTHORIZATION: synthetic" ] || exit 10
[ ! -e .npmrc ] || exit 7
case "$*" in
*--eval*) /bin/cat;;
*) [ "$npm_config_ignore_scripts" = true ] || exit 8
 /bin/mkdir -p node_modules/test-package
 printf 'package ready' > node_modules/test-package/index.js;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(tools, "bun"), []byte(strings.ReplaceAll(bunScript, "package ready", "system package")), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(selected, "bin", "bun"), []byte(bunScript), 0o700))
	require.NoError(t, os.Rename(filepath.Join(tools, "python3"), filepath.Join(selected, "bin", "python3")))
	require.NoError(t, os.WriteFile(filepath.Join(selected, "bin", "npm"), []byte("#!/bin/sh\n[ -z \"$GIT_CONFIG_COUNT\" ] || exit 10\n/bin/mkdir -p node_modules/test-package\nprintf 'package ready' > node_modules/test-package/index.js\n"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(selected, "bin", "node"), []byte("#!/bin/sh\nprintf false\n"), 0o700))
	repo := testutil.NewTestRepoWithCommit(t)
	repo.CommitFile("web/package.json", `{"dependencies":{"test-package":"1"}}`, "javascript dependencies")
	repo.CommitFile("web/bun.lock", `{"packages":{"test-package":["test-package@1"]}}`, "bun lock")
	repo.CommitFile("npm-project/package.json", `{"dependencies":{"test-package":"1"}}`, "npm dependencies")
	repo.CommitFile("web/.npmrc", "onload-script=./untrusted.js", "repository settings")
	repo.CommitFile("sitecustomize.py", "raise RuntimeError('untrusted')", "repository module")
	repo.CommitFile("pyproject.toml", "[project]\ndependencies = ['test-package']\n", "python dependencies")
	var log bytes.Buffer
	PrepareCICheckPackages(t.Context(), repo.Root, t.TempDir(), filepath.Join(selected, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"), []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.https://github.com/.extraheader", "GIT_CONFIG_VALUE_0=AUTHORIZATION: synthetic"}, &log)
	installed, err := os.ReadFile(filepath.Join(repo.Root, "web", "node_modules", "test-package", "index.js"))
	require.NoError(t, err, log.String())
	assert.Equal(t, "package ready", string(installed))
	assert.FileExists(t, filepath.Join(repo.Root, "npm-project", "node_modules", "test-package", "index.js"), log.String())
	assert.FileExists(t, filepath.Join(repo.Root, ".venv", "lib", "installed"), log.String())
}

func TestCICheckPackagesPythonPreparation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires shell fixtures")
	}
	tools, script := daemontest.CICheckPackagePythonFixture(t)
	t.Run("source-only fallback", func(t *testing.T) {
		project, stage := t.TempDir(), t.TempDir()
		var log bytes.Buffer
		data := []byte("[project]\ndependencies = ['test-package>=1', 'source-only']\n")
		prepared := prepareCICheckPython(t.Context(), project, stage, data, ciCheckPackageEnv(stage, os.Getenv("PATH"), nil), &log)
		require.True(t, prepared, log.String())
		requirements, err := os.ReadFile(filepath.Join(project, ".venv", "lib", "installed"))
		require.NoError(t, err, log.String())
		assert.Contains(t, string(requirements), "test-package>=1")
		assert.NotContains(t, strings.Split(string(requirements), "\n"), "source-only")
	})
	t.Run("compatible batch", func(t *testing.T) {
		project, stage := t.TempDir(), t.TempDir()
		var preparationLog bytes.Buffer
		prepared := prepareCICheckPython(t.Context(), project, stage, []byte("[project]\ndependencies = ['test-package>=1']\n[project.optional-dependencies]\ntest = ['optional-fixture==2']\n[dependency-groups]\ndev = ['group-fixture; python_version >= \"3.10\"']\n"), ciCheckPackageEnv(stage, os.Getenv("PATH"), nil), &preparationLog)
		require.True(t, prepared, preparationLog.String())
		requirements, err := os.ReadFile(filepath.Join(project, ".venv", "lib", "installed"))
		require.NoError(t, err)
		assert.Contains(t, string(requirements), "test-package>=1")
		assert.Contains(t, string(requirements), "optional-fixture==2")
		assert.Contains(t, string(requirements), `group-fixture; python_version >= "3.10"`)
		calls, err := os.ReadFile(filepath.Join(stage, "download-calls"))
		require.NoError(t, err)
		assert.Equal(t, "download\n", string(calls))
	})

	for _, tc := range []struct{ name, line string }{
		{"venv creation fails", ` /bin/cp "$0" "$dest/bin/python"`},
		{"package install fails", ` printf '%s\n' "$@" > "${0%/bin/python}/lib/installed"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failingScript := strings.Replace(script, tc.line, tc.line+"\n exit 1", 1)
			require.NoError(t, os.WriteFile(filepath.Join(tools, "python3"), []byte(failingScript), 0o700))
			project, stage := t.TempDir(), t.TempDir()
			var failureLog bytes.Buffer
			prepared := prepareCICheckPython(t.Context(), project, stage, []byte("[project]\ndependencies = ['test-package']\n"), ciCheckPackageEnv(stage, os.Getenv("PATH"), nil), &failureLog)
			assert.False(t, prepared)
			assert.NoDirExists(t, filepath.Join(project, ".venv"), failureLog.String())
		})
	}
}

func TestCICheckPackagesSkipped(t *testing.T) {
	t.Run("existing venv", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("requires shell fixtures")
		}
		project := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(project, ".venv"), 0o700))
		tools := t.TempDir()
		marker := filepath.Join(tools, "python-ran")
		require.NoError(t, os.WriteFile(filepath.Join(tools, "python3"), []byte(fmt.Sprintf("#!/bin/sh\nprintf 'ran' > '%s'\n", marker)), 0o700))
		t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
		var log bytes.Buffer
		prepared := prepareCICheckPython(t.Context(), project, t.TempDir(), []byte("[project]\ndependencies=['fixture']\n"), ciCheckPackageEnv(tools, os.Getenv("PATH"), nil), &log)
		assert.False(t, prepared, log.String())
		assert.Contains(t, log.String(), "skips existing .venv")
		assert.NoFileExists(t, marker)
	})
	t.Run("unavailable", func(t *testing.T) {
		commands := t.TempDir()
		var log bytes.Buffer
		prepareCICheckJS(t.Context(), t.TempDir(), t.TempDir(), map[string][]byte{"package.json": []byte(`{}`)}, nil, ciCheckPackageEnv(commands, commands, nil), &log)
		assert.Contains(t, log.String(), "package tool unavailable: npm")
	})
}

func TestCICheckPackagesGitAuthentication(t *testing.T) {
	t.Setenv("CHECKER_SECRET", "synthetic")
	t.Setenv("NODE_OPTIONS", "--require=/untrusted/module")
	env := ciCheckPackageEnv(t.TempDir(), "/trusted/bin", []string{"CHECKER_SECRET=secret", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.https://github.com/.extraheader", "GIT_CONFIG_VALUE_0=AUTHORIZATION: synthetic"})
	command := exec.CommandContext(t.Context(), "git", "config", "--get", "http.https://github.com/.extraheader")
	command.Env = env
	output, err := command.Output()
	require.NoError(t, err)
	assert.Equal(t, "AUTHORIZATION: synthetic\n", string(output))
	assert.NotContains(t, env, "CHECKER_SECRET=secret")
	assert.NotContains(t, env, "CHECKER_SECRET=synthetic")
	assert.NotContains(t, env, "NODE_OPTIONS=--require=/untrusted/module")
}
