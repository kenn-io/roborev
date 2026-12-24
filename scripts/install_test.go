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
		name, system, gobin, wantDir string
	}{
		{"GOBIN overrides GOPATH", "Linux", "/my $tools/bin", "/my $tools/bin"},
		{"colon in GOBIN", "Linux", "/bad:dir/bin", ""},
		{"first GOPATH entry", "Linux", "", "/first/bin"},
		{"Windows GOPATH", "MINGW64_NT", "", "/first/bin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := bashPath(t, t.TempDir())
			gopath := home + "/first:" + home + "/second"
			binary := "roborev"
			if tc.system == "MINGW64_NT" {
				gopath = `C:\first;D:\second`
				binary += ".exe"
			}
			gobin := tc.gobin
			if gobin != "" {
				gobin = home + gobin
			}
			want := home + tc.wantDir
			cmd := exec.CommandContext(t.Context(), "bash")
			cmd.Stdin = strings.NewReader(`
export HOME=` + shellQuote(home) + ` SHELL=/bin/bash
unset ROBOREV_INSTALL_DIR ROBOREV_NO_MODIFY_PATH
uname() { if [[ $1 == -s ]]; then echo ` + tc.system + `; else echo x86_64; fi; }
cygpath() { [[ $1 == -u && $2 == 'C:\first/bin' ]] && echo "$HOME/first/bin"; }
curl() { return 1; }
sleep() { :; }
go() {
    case "$*" in
        install\ *)
            local dir=` + shellQuote(want) + `
            local program="$dir/` + binary + `"
            mkdir -p "$dir" && printf '#!/bin/sh\n' > "$program" && chmod +x "$program" ;;
        "env GOBIN") echo ` + shellQuote(gobin) + ` ;;
        "env GOPATH") echo ` + shellQuote(gopath) + ` ;;
        *) return 1 ;;
    esac
}
` + script)
			out, err := cmd.CombinedOutput()
			if tc.wantDir == "" {
				require.Error(t, err)
				require.Contains(t, string(out), "Install directory cannot contain ':': "+gobin)
				require.NoFileExists(t, home+"/.bashrc")
				return
			}
			require.NoError(t, err, string(out))

			cmd = exec.CommandContext(t.Context(), "bash", "-c", `PATH=/usr/bin:/bin; source "$HOME/.bashrc" && command -v `+binary)
			cmd.Env = append(cmd.Environ(), "HOME="+home)
			out, err = cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			require.Equal(t, want+"/"+binary, strings.TrimSpace(string(out)))
		})
	}
}
