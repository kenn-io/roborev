//go:build !windows

package procutil

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func loginShell() string { return loginShellFrom("/etc/passwd") }

func loginShellFrom(passwd string) string {
	s := os.Getenv("SHELL")
	if filepath.IsAbs(s) {
		if st, err := os.Stat(s); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return s
		}
	}
	if b, err := os.ReadFile(passwd); err == nil {
		uid := strconv.Itoa(os.Getuid())
		for line := range strings.SplitSeq(string(b), "\n") {
			p := strings.Split(line, ":")
			if len(p) >= 7 && p[2] == uid && filepath.IsAbs(p[6]) {
				return p[6]
			}
		}
	}
	if runtime.GOOS == "darwin" {
		return "/bin/zsh"
	}
	return "/bin/sh"
}

// LoginShellPATH reads PATH from the user's interactive login shell.
func LoginShellPATH(ctx context.Context) (string, error) {
	return loginShellPATH(ctx, loginShell(), 5*time.Second)
}

func loginShellPATH(ctx context.Context, shell string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	expression := `printf '\n__ROBOREV_PATH_BEGIN__%s__ROBOREV_PATH_END__\n' "$PATH"`
	if filepath.Base(shell) == "fish" {
		expression = `printf '\n__ROBOREV_PATH_BEGIN__%s__ROBOREV_PATH_END__\n' (string join : -- $PATH)`
	}
	cmd := exec.CommandContext(ctx, shell, "-l", "-i", "-c", expression)
	cmd.WaitDelay = 250 * time.Millisecond
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	_, after, ok := strings.Cut(string(out), "__ROBOREV_PATH_BEGIN__")
	if !ok {
		return "", fmt.Errorf("login shell did not return PATH")
	}
	path, _, ok := strings.Cut(after, "__ROBOREV_PATH_END__")
	if !ok {
		return "", fmt.Errorf("login shell returned incomplete PATH")
	}
	return path, nil
}

// LoginFilesFingerprint identifies changes to common shell startup files.
func LoginFilesFingerprint(home string) string {
	var b strings.Builder
	for _, name := range []string{".profile", ".bash_profile", ".bash_login", ".bashrc", ".zprofile", ".zshenv", ".zshrc", ".config/fish/config.fish"} {
		fmt.Fprintf(&b, "%s:", name)
		if st, err := os.Stat(filepath.Join(home, name)); err == nil {
			fmt.Fprintf(&b, "%d:%d", st.Size(), st.ModTime().UnixNano())
		}
		b.WriteByte('\n')
	}
	return b.String()
}
