package workerpool

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestAutoDesignLinkedWorktreeBackup(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "--detach", linked)
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"), []byte(`design_backup_agent = "test"
design_backup_model = "linked-backup"
`), 0o644))
	pool := NewWorkerPool(nil, daemontest.NewStaticConfig(config.DefaultConfig()), 1, events.NewBroadcaster(), nil, nil)
	job := &storage.ReviewJob{RepoPath: repo.Path(), WorktreePath: linked, Source: "auto_design", ReviewType: "design", Agent: "codex"}
	assert.Equal(t, "test", pool.ResolveBackupAgent(job))
	assert.Equal(t, "linked-backup", pool.ResolveBackupModel(job))
}

func TestAutoDesignLinkedWorktreeACPAgent(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "--detach", linked)
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"), []byte(`[acp.reviewer]
command = "git"
`), 0o644))
	job := &storage.ReviewJob{RepoPath: repo.Path(), WorktreePath: linked, Source: "auto_design", ReviewType: "design", Agent: "acp.reviewer"}
	configured, err := ResolveReviewJobAgent(job, config.DefaultConfig())
	require.NoError(t, err)
	assert.Equal(t, "acp.reviewer", configured.Name())
}
