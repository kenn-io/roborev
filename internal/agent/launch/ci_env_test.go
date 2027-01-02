package launch_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
	"go.kenn.io/roborev/internal/agent/launch"
	"go.kenn.io/roborev/internal/testutil"
)

func TestCIReviewGitCapabilities(t *testing.T) {
	agenttest.SkipIfWindows(t)
	repo := testutil.NewTestRepoWithCommit(t)
	remote := testutil.NewTestRepoWithCommit(t)
	repo.RunGit("push", remote.Path(), "HEAD:refs/heads/local-probe")
	helper := agenttest.WriteTempCommand(t, "#!/bin/sh\nprintf 'username=fixture\\npassword=helper-sentinel\\n'\n")
	// Both environment configuration and repository configuration must lose
	// their helper. Local foreground commands still use the fixture helper.
	repo.RunGit("config", "credential.helper", helper)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "credential.helper")
	t.Setenv("GIT_CONFIG_VALUE_0", helper)
	t.Setenv("GIT_AUTHOR_NAME", "Inherited author")
	t.Setenv("GIT_AUTHOR_EMAIL", "author@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Inherited committer")
	t.Setenv("GIT_COMMITTER_EMAIL", "committer@example.com")
	t.Setenv("GIT_ASKPASS", helper)
	t.Setenv("SSH_ASKPASS", helper)
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "agent.sock"))
	ciCtx, cleanup, err := launch.WithCIReview(t.Context())
	require.NoError(t, err)
	t.Cleanup(cleanup)
	credentialInput := "protocol=https\nhost=example.com\n\n"
	for _, ci := range []bool{false, true} {
		name := "local"
		ctx := t.Context()
		if ci {
			name = "ci"
			ctx = ciCtx
		}
		t.Run(name, func(t *testing.T) {
			cmd := exec.CommandContext(ctx, "git", "credential", "fill")
			cmd.Dir = repo.Path()
			cmd.Stdin = strings.NewReader(credentialInput)
			launch.ConfigureSubprocess(ctx, cmd)
			out, err := cmd.CombinedOutput()
			if ci {
				require.Error(t, err)
				assert.NotContains(t, string(out), "helper-sentinel")
			} else {
				require.NoError(t, err, "%s", out)
				assert.Contains(t, string(out), "password=helper-sentinel")
			}
		})
	}
	ctx := ciCtx
	cmd := exec.CommandContext(ctx, "git", "config", "--get-all", "safe.directory")
	cmd.Dir = repo.Path()
	launch.ConfigureSubprocess(ctx, cmd)
	out, err := cmd.Output()
	require.NoError(t, err)
	assert.Equal(t, repo.Path()+"\n", string(out))
	for _, args := range [][]string{{"log", "-1", "--oneline"}, {"diff", "HEAD"}, {"status", "--porcelain"}} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = repo.Path()
		launch.ConfigureSubprocess(ctx, cmd)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%v: %s", args, out)
	}
	for _, args := range [][]string{
		{"commit", "--allow-empty", "-m", "should fail"},
		{"push", remote.Path(), "HEAD:refs/heads/ci-probe"},
	} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = repo.Path()
		launch.ConfigureSubprocess(ctx, cmd)
		out, err := cmd.CombinedOutput()
		require.Error(t, err, "%v unexpectedly succeeded: %s", args, out)
	}
}
