//go:build !windows

package procutil

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoginShellPATH(t *testing.T) {
	dir := t.TempDir()
	shell := filepath.Join(dir, "shell")
	require.NoError(t, os.WriteFile(shell, []byte("#!/bin/sh\nprintf 'profile noise\\n'\nprintf '__ROBOREV_PATH_BEGIN__/example/bin__ROBOREV_PATH_END__\\n'\n"), 0o755))
	t.Setenv("SHELL", shell)
	path, err := LoginShellPATH(t.Context())
	require.NoError(t, err)
	require.Equal(t, "/example/bin", path)
	fish := filepath.Join(dir, "fish")
	require.NoError(t, os.WriteFile(fish, []byte("#!/bin/sh\ncase \"$4\" in *'string join : -- $PATH'*) printf '__ROBOREV_PATH_BEGIN__/fish/bin__ROBOREV_PATH_END__';; *) exit 1;; esac\n"), 0o755))
	path, err = loginShellPATH(t.Context(), fish, time.Second)
	require.NoError(t, err)
	require.Equal(t, "/fish/bin", path)
}

func TestLoginShellAccountAndFallback(t *testing.T) {
	t.Setenv("SHELL", "")
	passwd := filepath.Join(t.TempDir(), "passwd")
	require.NoError(t, os.WriteFile(passwd, []byte(fmt.Sprintf("fixture:x:%d:100::/home/fixture:/bin/bash\n", os.Getuid())), 0o600))
	require.Equal(t, "/bin/bash", loginShellFrom(passwd))
	if runtime.GOOS != "darwin" {
		require.Equal(t, "/bin/sh", loginShellFrom(filepath.Join(t.TempDir(), "missing")))
	}
}

func TestLoginShellDarwinAccountService(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin account service")
	}
	account, err := user.Current()
	require.NoError(t, err)
	out, err := exec.CommandContext(t.Context(), "/usr/bin/dscl", ".", "-read", "/Users/"+account.Username, "UserShell").Output()
	require.NoError(t, err)
	_, shell, ok := strings.Cut(string(out), "UserShell:")
	require.True(t, ok)
	want := strings.TrimSpace(shell)
	require.True(t, filepath.IsAbs(want))
	t.Setenv("SHELL", "")
	dir := t.TempDir()
	t.Setenv("PATH", "")
	assert.Equal(t, want, darwinLoginShell())
	service := filepath.Join(dir, "dscl")
	require.NoError(t, os.WriteFile(service, []byte("#!/bin/sh\nprintf 'UserShell: /not-the-account-shell\\n'\n"), 0o755))
	t.Setenv("PATH", dir)
	assert.Equal(t, want, darwinLoginShell())
}

func TestLoginShellTimeout(t *testing.T) {
	dir := t.TempDir()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is unavailable")
	}
	sleeper := filepath.Join(dir, "sleeper")
	require.NoError(t, os.WriteFile(sleeper, []byte(fmt.Sprintf("#!%s\nIFS= read -r -t 2 < /dev/zero\nprintf '__ROBOREV_PATH_BEGIN__/bin__ROBOREV_PATH_END__'\n", bash)), 0o755))
	_, err = loginShellPATH(t.Context(), sleeper, 100*time.Millisecond) //nolint:kennlint // deadlinetest: an external shell must be stopped by its real deadline
	require.Error(t, err)
}

func TestLoginShellPATHWithBackgroundChild(t *testing.T) {
	dir := t.TempDir()
	shell := filepath.Join(dir, "shell")
	pidFile := filepath.Join(dir, "child.pid")
	script := fmt.Sprintf("#!/bin/sh\n/bin/sleep 30 &\nprintf '%%s\\n' \"$!\" > %q\nprintf '__ROBOREV_PATH_BEGIN__/example/bin__ROBOREV_PATH_END__'\n", pidFile)
	require.NoError(t, os.WriteFile(shell, []byte(script), 0o755))
	defer func() {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				if child, err := os.FindProcess(pid); err == nil {
					_ = child.Kill()
				}
			}
		}
	}()
	path, err := loginShellPATH(t.Context(), shell, 5*time.Second)
	require.NoError(t, err)
	require.Equal(t, "/example/bin", path)
}

func TestLoginShellBashProfile(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is unavailable")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	profile := filepath.Join(home, ".bash_profile")
	require.NoError(t, os.WriteFile(profile, []byte("export PATH=\"$HOME/bash-bin:$PATH\"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".profile"), []byte("export PATH=\"$HOME/profile-bin:$PATH\"\n"), 0o600))
	path, err := loginShellPATH(t.Context(), bash, 5*time.Second)
	require.NoError(t, err)
	require.Contains(t, filepath.SplitList(path), filepath.Join(home, "bash-bin"))
	require.NotContains(t, filepath.SplitList(path), filepath.Join(home, "profile-bin"))
}
