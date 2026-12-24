package cistore

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestFindCompatibleReusableSessionCandidatesMatchesCIPRNumber(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "compatible-session-ci-pr")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)

	const prNumber = 42
	created, members, _, err := CreateCIPanelRun(db,
		"owner/repo", prNumber, "abc123",
		[]storage.EnqueueOpts{{
			RepoID: repo.ID, GitRef: "abc123", Branch: "feature/session",
			Agent: "test", PanelName: "ci", PanelMemberName: "reviewer",
		}},
		storage.EnqueueOpts{RepoID: repo.ID, GitRef: "abc123", Branch: "feature/session", Agent: "test"},
	)
	require.NoError(t, err)
	require.True(t, created)
	require.Len(t, members, 1)

	claimed, err := db.ClaimJob("session-worker")
	require.NoError(t, err)
	require.Equal(t, members[0].ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, claimed.ID, "test", "prompt", "No issues found."))
	storagetest.SetJobSession(t, db, claimed.ID, "ci-session")

	query := storage.ReusableSessionQuery{
		RepoID: repo.ID, Branch: "feature/session", Source: storage.JobSourceCI,
		Agent: "test", Reasoning: "thorough", PanelName: "ci",
		PanelMemberName: "reviewer", SourceMachineID: machineID,
		CIPRNumber: prNumber,
	}
	candidates, err := db.FindCompatibleReusableSessionCandidates(query)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, claimed.ID, candidates[0].ID)

	query.CIPRNumber = prNumber + 1
	candidates, err = db.FindCompatibleReusableSessionCandidates(query)
	require.NoError(t, err)
	assert.Empty(t, candidates)
}
