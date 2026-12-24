package katatest

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsolatedKataEnv(t *testing.T) {
	home, kataHome := t.TempDir(), t.TempDir()
	parent := []string{
		"PATH=/usr/bin:/bin", "path=/ignored", "TMPDIR=/scratch", "TEMP=a=b", "temp=ignored", "LANG=C", "HOME=/real/home", "KATA_HOME=/real/kata",
		"KATA_SERVER=http://127.0.0.1:1", "KATA_AUTH_TOKEN=inherited-token", "KATA_AUTH_TOKEN_FILE=/real/token", "KATA_AUTHOR=someone", "KATA_TEAMMATE=helper", "KATA_DAEMON=unix:///real.sock", "KATA_INBOX_USER=someone", "SSH_AUTH_SOCK=/real/agent", "OP_SERVICE_ACCOUNT_TOKEN=secret", "XDG_CONFIG_HOME=/real/config", "KATA_SERVER", "kata_server=http://x", "Kata_Auth_Token=t", "=x", "",
	}
	want := []string{
		"PATH=/usr/bin:/bin", "TMPDIR=/scratch", "TEMP=a=b", "LANG=C", "HOME=" + home, "USERPROFILE=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"), "XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"), "XDG_CACHE_HOME=" + filepath.Join(home, ".cache"), "KATA_HOME=" + kataHome,
	}
	assert.Equal(t, want, IsolatedEnv(parent, home, kataHome))
}
