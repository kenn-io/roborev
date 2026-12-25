package scripts

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

func TestInstallReleaseChecks(t *testing.T) {
	script := string(readShellScript(t, "install.sh"))
	const (
		archive = "roborev_1.0.0_linux_amd64.tar.gz"
		working = "#!/bin/sh\nexit 0\n"
		broken  = "#!/bin/sh\nexit 1\n"
		old     = "old program"
	)
	sums := func(data []byte) string { return fmt.Sprintf("%x  %s\n", sha256.Sum256(data), archive) }
	for _, tc := range []struct {
		name, program, skip, wantError string
		sums                           func([]byte) string
	}{
		{name: "verified", program: working, sums: sums},
		{
			name: "checksum mismatch", program: working, wantError: "Checksum mismatch",
			sums: func([]byte) string { return sums([]byte("other")) },
		},
		{name: "no published checksums", program: working, wantError: "Could not download SHA256SUMS"},
		{
			name: "no checksum entry", program: working, wantError: "SHA256SUMS has no entry",
			sums: func([]byte) string { return "" },
		},
		{name: "program does not start", program: broken, sums: sums, wantError: "cannot run on this computer"},
		{name: "checksum skipped", program: working, skip: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			dir := t.TempDir()

			var data bytes.Buffer
			compressed := gzip.NewWriter(&data)
			files := tar.NewWriter(compressed)
			require.NoError(files.WriteHeader(&tar.Header{Name: "roborev", Mode: 0o755, Size: int64(len(tc.program))}))
			_, err := files.Write([]byte(tc.program))
			require.NoError(err)
			require.NoError(files.Close())
			require.NoError(compressed.Close())
			require.NoError(os.WriteFile(filepath.Join(dir, archive), data.Bytes(), 0o600))
			if tc.sums != nil {
				require.NoError(os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(tc.sums(data.Bytes())), 0o600))
			}
			installed := filepath.Join(dir, "roborev")
			require.NoError(os.WriteFile(installed, []byte(old), 0o700))

			home := bashPath(t, dir)
			cmd := exec.CommandContext(t.Context(), "bash")
			cmd.Stdin = strings.NewReader(`
export HOME=` + shellQuote(home) + ` ROBOREV_INSTALL_DIR=` + shellQuote(home) + `
export ROBOREV_NO_MODIFY_PATH=1 ROBOREV_SKIP_CHECKSUM=` + shellQuote(tc.skip) + `
uname() { if [[ $1 == -s ]]; then echo Linux; else echo x86_64; fi; }
curl() {
    if [[ "$*" == *url_effective* ]]; then echo https://example.org/releases/tag/v1.0.0; return; fi
    local arg previous= output=
    for arg; do
        if [[ $previous == -o ]]; then output=$arg; fi
        previous=$arg
    done
    cp "$HOME/${arg##*/}" "$output"
}
sleep() { :; }
go() { echo "go was called"; return 1; }
` + script)
			out, err := cmd.CombinedOutput()
			want := tc.program
			if tc.wantError == "" {
				require.NoError(err, string(out))
			} else {
				require.Error(err, string(out))
				require.Contains(string(out), tc.wantError)
				want = old
			}
			require.NotContains(string(out), "go was called")
			got, err := os.ReadFile(installed)
			require.NoError(err)
			require.Equal(want, string(got))
		})
	}
}
