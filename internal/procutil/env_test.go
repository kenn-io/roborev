package procutil

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilterGitEnv(t *testing.T) {
	env := []string{
		"PATH=/usr/bin",
		"GIT_DIR=/some/repo/.git",
		"HOME=/home/user",
		"GIT_WORK_TREE=/some/repo",
		"GIT_INDEX_FILE=/some/repo/.git/index",
		"ROBOREV_DATA_DIR=/tmp/roborev",
		"GIT_CEILING_DIRECTORIES=/home",
		"Git_Dir=/mixed/case",                        // Windows-style mixed case
		"git_work_tree=/lowercase",                   // all lowercase
		"GIT_SSH_COMMAND=ssh -i ~/.ssh/deploy_key",   // auth/transport: keep
		"GIT_ASKPASS=/usr/lib/ssh/askpass",           // auth/transport: keep
		"GIT_CONFIG_PARAMETERS='core.autocrlf=true'", // config propagation: strip
		"GIT_CONFIG_COUNT=1",                         // config propagation: strip
		"GIT_CONFIG_KEY_0=core.autocrlf",             // numbered config: strip
		"GIT_CONFIG_VALUE_0=true",                    // numbered config: strip
		"GIT_AUTHOR_NAME=Hook Author",                // commit identity: strip
		"GIT_AUTHOR_EMAIL=hook@example.com",          // commit identity: strip
		"GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",       // commit identity: strip
		"GIT_COMMITTER_NAME=Hook Committer",          // commit identity: strip
		"GIT_COMMITTER_EMAIL=committer@example.com",  // commit identity: strip
		"GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",    // commit identity: strip
		"GIT_EDITOR=vim",                             // hook editor: strip
		"GIT_SEQUENCE_EDITOR=nano",                   // rebase editor: strip
	}

	filtered := FilterGitEnv(env)

	want := []string{
		"PATH=/usr/bin",
		"HOME=/home/user",
		"ROBOREV_DATA_DIR=/tmp/roborev",
		"GIT_SSH_COMMAND=ssh -i ~/.ssh/deploy_key",
		"GIT_ASKPASS=/usr/lib/ssh/askpass",
	}

	assert.Len(t, filtered, len(want))
	for i, got := range filtered {
		assert.Equal(t, got, want[i])
	}
}

func TestIsGoTestBinaryPath(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{path: "/tmp/roborev.test", want: true},
		{path: "/tmp/roborev.test.exe", want: true},
		{path: "/tmp/ROBOREV.TEST", want: true},
		{path: "/tmp/roborev", want: false},
		{path: "/tmp/roborev.exe", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got := IsGoTestBinaryPath(tt.path)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestShouldRefuseAutoStartDaemon(t *testing.T) {
	t.Run("refuses test binary by default", func(t *testing.T) {
		t.Setenv("ROBOREV_TEST_ALLOW_AUTOSTART", "")
		p := filepath.FromSlash("/tmp/roborev.test")
		require.True(t, ShouldRefuseAutoStartDaemon(p), "expected refusal for test binary without opt-in")
	})

	t.Run("allows explicit opt in for test binary", func(t *testing.T) {
		t.Setenv("ROBOREV_TEST_ALLOW_AUTOSTART", "1")
		p := filepath.FromSlash("/tmp/roborev.test")
		require.False(t, ShouldRefuseAutoStartDaemon(p), "expected no refusal for test binary when opt-in is set")
	})

	t.Run("does not refuse normal binary", func(t *testing.T) {
		t.Setenv("ROBOREV_TEST_ALLOW_AUTOSTART", "")
		p := filepath.FromSlash("/usr/local/bin/roborev")
		require.False(t, ShouldRefuseAutoStartDaemon(p), "expected no refusal for non-test binary")
	})

	t.Run("refuses go run binary from build cache", func(t *testing.T) {
		p := filepath.FromSlash(
			"/Users/x/Library/Caches/go-build/72/abc-d/roborev",
		)
		require.True(t, ShouldRefuseAutoStartDaemon(p), "expected refusal for go-build cache binary")
	})

	t.Run("refuses go run binary from tmp", func(t *testing.T) {
		p := filepath.FromSlash(
			"/var/folders/y4/abc/T/go-build123/b001/exe/roborev",
		)
		require.True(t, ShouldRefuseAutoStartDaemon(p), "expected refusal for go-build tmp binary")
	})

	t.Run("allows binary under go-builder username", func(t *testing.T) {
		t.Setenv("ROBOREV_TEST_ALLOW_AUTOSTART", "")
		p := filepath.FromSlash("/home/go-builder/bin/roborev")
		require.False(t, ShouldRefuseAutoStartDaemon(p), "should not refuse binary under go-builder")
	})

	t.Run("allows binary under go-build1user dir", func(t *testing.T) {
		t.Setenv("ROBOREV_TEST_ALLOW_AUTOSTART", "")
		p := filepath.FromSlash("/opt/go-build1user/bin/roborev")
		require.False(t, ShouldRefuseAutoStartDaemon(p), "should not refuse binary under go-build1user")
	})
}
