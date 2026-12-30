package hooks

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
)

func TestPostCommitManagedDaemonDownWarnsAndSucceeds(t *testing.T) {
	starts, _ := clitest.ManagedNoRuntime(t, "")
	lifecycle.ManagedDaemonWait = 5 * time.Second
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial")
	polls := clitest.CountDiscoveryPolls(t)
	_, stderr, err := executePostCommitCmd("--repo", repo.Dir)
	require.NoError(t, err, "post-commit must exit 0 so the commit is unaffected")
	assert.LessOrEqual(t, *polls, 2, "post-commit waited for the managed daemon")
	assert.Contains(t, stderr, "commit not queued for review")
	assert.Contains(t, stderr, "managed externally")
	assert.Zero(t, *starts)
}
