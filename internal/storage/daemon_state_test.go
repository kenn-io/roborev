package storage

import (
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaimJobReturnsNilWhenQueuePaused(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repo := createRepo(t, db, t.TempDir())
	commit := createCommit(t, db, repo.ID, "abc123")
	_, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: commit.SHA, Agent: "test"})
	require.NoError(t, err)
	require.NoError(t, db.SetQueuePaused(true))

	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	assert.Nil(t, claimed)
}

func TestClaimJobReturnsNilWhileShutdownDrainIsActive(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repo := createRepo(t, db, t.TempDir())
	commit := createCommit(t, db, repo.ID, "abc123")
	_, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: commit.SHA, Agent: "test"})
	require.NoError(t, err)
	require.NoError(t, db.SetShutdownDraining(true))

	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	assert.Nil(t, claimed)
}

func TestClearShutdownDrainingPreservesQueuePause(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	require.NoError(t, db.SetQueuePaused(true))
	require.NoError(t, db.SetShutdownDraining(true))
	require.NoError(t, db.SetShutdownDraining(false))

	paused, err := db.IsQueuePaused()
	require.NoError(t, err)
	assert.True(t, paused)
	draining, err := db.IsShutdownDraining()
	require.NoError(t, err)
	assert.False(t, draining)
}

func TestQueuePauseStateDefaultsAndPersists(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "test.db")

	db, err := Open(dbPath)
	require.NoError(t, err)

	paused, err := db.IsQueuePaused()
	require.NoError(t, err)
	assert.False(t, paused)

	require.NoError(t, db.SetQueuePaused(true))
	paused, err = db.IsQueuePaused()
	require.NoError(t, err)
	assert.True(t, paused)
	require.NoError(t, db.Close())

	reopened, err := Open(dbPath)
	require.NoError(t, err)
	defer reopened.Close()

	paused, err = reopened.IsQueuePaused()
	require.NoError(t, err)
	assert.True(t, paused)

	require.NoError(t, reopened.SetQueuePaused(false))
	paused, err = reopened.IsQueuePaused()
	require.NoError(t, err)
	assert.False(t, paused)
}

func TestSyncRecoveryHoldBlocksJobClaimsWithoutTouchingQueuePaused(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "recovery-hold.db")

	db, err := Open(dbPath)
	require.NoError(t, err)
	repo, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/org/recovery-hold.git")
	require.NoError(t, err)
	job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "aaa111", Agent: "test"})
	require.NoError(t, err)

	held, err := db.IsSyncRecoveryHold()
	require.NoError(t, err)
	assert.False(t, held)

	require.NoError(t, db.SetSyncRecoveryHold(ctx, true))
	require.NoError(t, db.Close())

	// Hold persists across reopen and blocks job claiming without changing queue_paused.
	reopened, err := Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { reopened.Close() })

	held, err = reopened.IsSyncRecoveryHold()
	require.NoError(t, err)
	assert.True(t, held)
	paused, err := reopened.IsQueuePaused()
	require.NoError(t, err)
	assert.False(t, paused)

	claimable, err := reopened.HasClaimableJob(ctx)
	require.NoError(t, err)
	assert.False(t, claimable)
	fgCount, err := reopened.ClaimableForegroundReviews(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, fgCount)
	claimed, err := reopened.ClaimJob("worker-1")
	require.NoError(t, err)
	assert.Nil(t, claimed)

	// Clearing recovery hold resumes claiming.
	require.NoError(t, reopened.SetSyncRecoveryHold(ctx, false))
	claimable, err = reopened.HasClaimableJob(ctx)
	require.NoError(t, err)
	assert.True(t, claimable)
	claimed, err = reopened.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, job.ID, claimed.ID)
}

func TestReviewOriginLocalRemotes(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	remote := filepath.Join(base, "my app.git")
	fileURL := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(remote), "/")}).String()
	origin := func(path, identity string) string {
		return Repo{RootPath: filepath.Join(base, path), Identity: identity, IdentitySource: "remote"}.ReviewOrigin()
	}
	assert.Equal(t, origin("a", remote), origin("b", fileURL))
	assert.Equal(t, origin("a", remote), origin("c", "../my app.git"))
	assert.NotEqual(t, origin("a", remote), origin("other/c", "../my app.git"))
}

func TestReviewOriginSSHUsers(t *testing.T) {
	t.Parallel()
	origin := func(identity string) string {
		return Repo{Identity: identity, IdentitySource: "remote"}.ReviewOrigin()
	}
	assert.NotEqual(t, origin("alice@example.com:app.git"), origin("bob@example.com:app.git"))
	assert.NotEqual(t, origin("git@example.com:app.git"), origin("git@example.com:/app.git"))
	assert.Equal(t, origin("git@example.com:app.git"), origin("https://example.com/app"))
}

func TestRepoReviewStateResumeClearsLegacyPaths(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	origin := "https://example.com/team/app.git"
	first, err := db.GetOrCreateRepo(t.TempDir(), origin, "remote")
	require.NoError(t, err)
	clone, err := db.GetOrCreateRepo(t.TempDir(), "git@example.com:team/app.git", "remote")
	require.NoError(t, err)
	explicit, err := db.GetOrCreateRepo(t.TempDir(), origin, "explicit")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO daemon_state(key, value, updated_at)
		VALUES (?, 'paused', datetime('now'))`, repoReviewStatePrefix+first.RootPath)
	require.NoError(t, err)
	state, err := db.RepoReviewState(ctx, first.RootPath)
	require.NoError(t, err)
	assert.Equal(RepoReviewsPaused, state)
	require.NoError(t, db.SetRepoReviewState(ctx, clone.RootPath, RepoReviewsRemoved))
	state, err = db.RepoReviewState(ctx, first.RootPath)
	require.NoError(t, err)
	assert.Equal(RepoReviewsRemoved, state)
	state, err = db.RepoReviewState(ctx, explicit.RootPath)
	require.NoError(t, err)
	assert.Empty(state)
	require.NoError(t, db.SetRepoReviewState(ctx, clone.RootPath, ""))
	state, err = db.RepoReviewState(ctx, first.RootPath)
	require.NoError(t, err)
	assert.Empty(state)
}

func TestReviewOriginDistinctExplicitIDs(t *testing.T) {
	t.Parallel()
	first := Repo{Identity: "https://alice@example.com/app", IdentitySource: "explicit"}
	second := Repo{Identity: "https://bob@example.com/app", IdentitySource: "explicit"}
	assert.NotEqual(t, first.ReviewOrigin(), second.ReviewOrigin())
	assert.NotContains(t, first.ReviewOrigin(), "alice")
}

func TestRepoReviewStateMoveOrigin(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	for _, origin := range []string{"https://example.com/team/app", "../app.git"} {
		repo, err := db.GetOrCreateRepo(t.TempDir(), origin, "remote")
		require.NoError(t, err)
		require.NoError(t, db.SetRepoReviewState(ctx, repo.RootPath, RepoReviewsPaused))
		path := filepath.Join(t.TempDir(), "clone")
		if origin != "../app.git" {
			origin = "https://example.com/team/renamed"
		}
		require.NoError(t, db.MoveRepo(repo.ID, path, origin, "remote"))
		state, err := db.RepoReviewState(ctx, path)
		require.NoError(t, err)
		assert.Equal(t, RepoReviewsPaused, state)
	}
}

func TestRepoReviewStateFirstRemote(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	for _, state := range []string{RepoReviewsPaused, RepoReviewsRemoved} {
		path := t.TempDir()
		repo, err := db.GetOrCreateRepo(path, "local://"+path)
		require.NoError(t, err)
		require.NoError(t, db.SetRepoReviewState(ctx, path, state))
		if state == RepoReviewsRemoved {
			path = t.TempDir()
		}
		remote := "https://example.com/team/" + state
		require.NoError(t, db.MoveRepo(repo.ID, path, remote, "remote"))
		clone, err := db.GetOrCreateRepo(t.TempDir(), remote, "remote")
		require.NoError(t, err)
		got, err := db.RepoReviewState(ctx, clone.RootPath)
		require.NoError(t, err)
		assert.Equal(t, state, got)
	}
}

func TestRepoReviewStateRejectsUnknown(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	path := t.TempDir()
	_, err := db.ExecContext(t.Context(), `INSERT INTO daemon_state (key, value, updated_at) VALUES (?, ?, datetime('now'))`, repoReviewStatePrefix+NormalizeRepoPathBestEffort(path), "unknown")
	require.NoError(t, err)
	_, err = db.RepoReviewState(t.Context(), path)
	require.ErrorContains(t, err, "unknown repo review state")
	_, err = db.RepoReviewStates(t.Context())
	require.ErrorContains(t, err, "unknown repo review state")
}

func TestAnalysisScheduleRetryRoundTrip(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo := createRepo(t, db, t.TempDir())
	entries := []AnalysisScheduleEntry{{Type: "complexity", Files: []string{"invalid\xff.go"}, Job: 7}}
	require.NoError(t, db.SetAnalysisScheduleRetry(t.Context(), repo.ID, entries))
	retry, err := db.AnalysisScheduleRetry(t.Context(), repo.ID)
	require.NoError(t, err)
	assert.Equal(t, entries, retry)
}
