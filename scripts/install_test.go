package scripts

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInstallGoDirectory(t *testing.T) {
	script := string(readShellScript(t, "install.sh"))
	for _, tc := range []struct {
		name, gobin, path, wantDir string
		wantHint                   string
	}{
		{"GOBIN overrides GOPATH", "/my $tools/bin", "/other", "/my $tools/bin", `/my\ \$tools/bin`},
		{"first GOPATH entry", "", "/first/bin-tools", "/first/bin", "/first/bin"},
		{"exact PATH entry", "", "/first/bin", "/first/bin", ""},
		{"trailing slash", "", "/first/bin/", "/first/bin", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "bash")
			cmd.Stdin = strings.NewReader(`
uname() { if [[ $1 == -s ]]; then echo Linux; else echo x86_64; fi; }
mkdir() { :; }
curl() { return 1; }
go() {
    case "$*" in
        install\ *) return 0 ;;
        "env GOBIN") echo ` + shellQuote(tc.gobin) + ` ;;
        "env GOPATH") echo /first:/second ;;
        *) return 1 ;;
    esac
}
PATH=/before:` + shellQuote(tc.path) + `:/after:/usr/bin:/bin
` + script)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			require.Contains(t, string(out), "Install directory: "+tc.wantDir)
			if tc.wantHint != "" {
				require.Contains(t, string(out), `  export PATH="$PATH":`+tc.wantHint+"\n")
			} else {
				require.NotContains(t, string(out), "export PATH=")
			}
		})
	}
}

func TestInstallReleasePathHint(t *testing.T) {
	script := string(readShellScript(t, "install.sh"))
	cmd := exec.CommandContext(t.Context(), "bash")
	cmd.Stdin = strings.NewReader(strings.TrimSuffix(strings.TrimSpace(script), `main "$@"`) + `
find_install_dir() { echo /home/test/.local/bin; }
install_from_release() { return 0; }
PATH=/home/test/.local/bin-tools:/usr/bin:/bin
main
`)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), `  export PATH="$PATH":/home/test/.local/bin`+"\n")
}
