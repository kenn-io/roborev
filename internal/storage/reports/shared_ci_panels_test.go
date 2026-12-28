package reports

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
)

// seedPanelRunForRepo creates a real panel run (one member + synthesis) for
// (githubRepo, pr, headSHA) via CreateCIPanelRun and returns the panel row plus
// its synthesis job, so recovery-set tests can drive the synthesis status and
// posted_at independently.
func seedPanelRunForRepo(t *testing.T, db *storage.DB, repoID int64, githubRepo string, pr int, headSHA string) (*cistore.CIPanel, *storage.ReviewJob) {
	t.Helper()
	members := []storage.EnqueueOpts{{
		RepoID: repoID, GitRef: "b..h", Agent: "test", PanelMemberIndex: 0,
	}}
	synthesis := storage.EnqueueOpts{RepoID: repoID, GitRef: "b..h", Agent: "test"}
	created, _, synth, err := cistore.CreateCIPanelRun(db, githubRepo, pr, headSHA, members, synthesis)
	require.NoError(t, err)
	require.True(t, created, "panel run should be created")
	panel, err := cistore.GetCIPanelByPRSHA(db, githubRepo, pr, headSHA)
	require.NoError(t, err)
	return panel, synth
}
