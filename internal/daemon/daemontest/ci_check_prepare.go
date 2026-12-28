package daemontest

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// The inherited shims fail under a disposable HOME; discovery must select the real tools.
func CICheckMiseFixture(t *testing.T) (string, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires shell fixtures")
	}
	tools, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	shims := t.TempDir()
	data, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	bin := filepath.Join(tools, "bin")
	require.NoError(t, os.Mkdir(bin, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(tools, "runtime.txt"), []byte("runtime ready\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(shims, "node"), []byte("#!/bin/sh\nexit 126\n"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "node"), []byte("#!/bin/sh\ncat \"${0%/*}/../runtime.txt\"\n"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "codex"), []byte("\x7fELFnative fixture"), 0o700))
	selected := filepath.Join(data, "installs", "node", "1.2.3")
	require.NoError(t, os.MkdirAll(filepath.Dir(selected), 0o700))
	require.NoError(t, os.Symlink(tools, selected))
	inventory := fmt.Sprintf(`{"node":[{"install_path":%q}]}`, selected)
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in\n'which codex') [ \"$(pwd -P)\" = '/' ] || exit 4; printf '%%s\\n' '%s';;\n'ls --current --installed --json') printf '%%s' '%s';;\n'bin-paths') printf '%%s\\n' '%s';;\n'doctor --json') printf '%%s' '{\"dirs\":{\"data\":%q}}';;\n*) exit 3;;\nesac\n", filepath.Join(bin, "codex"), inventory, filepath.Join(selected, "bin"), data)
	mise := filepath.Join(t.TempDir(), "mise")
	require.NoError(t, os.WriteFile(mise, []byte(script), 0o700))
	require.NoError(t, os.Symlink(mise, filepath.Join(shims, "mise")))
	t.Setenv("PATH", shims+string(os.PathListSeparator)+os.Getenv("PATH"))
	return tools, shims, data
}

func CICheckPackagePythonFixture(t *testing.T) (string, string) {
	t.Helper()
	tools := t.TempDir()
	script := `#!/bin/sh
[ ! -e .npmrc ] && [ ! -e sitecustomize.py ] || exit 7
[ -z "$GIT_CONFIG_COUNT" ] || exit 10
case "$2:$3:$5" in
-c:*)
 shift 4
 printf '['
 separator=''
 for arg do
  escaped=$(printf '%s' "$arg" | /usr/bin/sed 's/\\/\\\\/g; s/"/\\"/g')
  printf '%s"%s"' "$separator" "$escaped"
  separator=','
 done
 printf ']'
 ;;
-m:pip:download)
 printf 'download\n' >> download-calls
 for arg do [ "$arg" != source-only ] || exit 2; done
 exit 0;;
-m:venv:*)
 for arg do dest="$arg"; done
 /bin/mkdir -p "$dest/bin"
 /bin/cp "$0" "$dest/bin/python"
 ;;
-m:pip:install)
 /bin/mkdir -p "${0%/bin/python}/lib"
 printf '%s\n' "$@" > "${0%/bin/python}/lib/installed"
 ;;
*) exit 9;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(tools, "python3"), []byte(script), 0o700))
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	return tools, script
}
