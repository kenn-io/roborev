package storage

import (
	"database/sql"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBackfillSourceMachineID(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)

	job := h.createPendingJob("abc123")

	// Verify source_machine_id is initially NULL (simulating legacy data)
	var sourceMachineID sql.Null[uuid.UUID]
	err := h.db.QueryRowContext(t.Context(), `SELECT source_machine_id FROM review_jobs WHERE id = ?`, job.ID).Scan(&sourceMachineID)
	require.NoError(t, err, "Query failed")
	// After migration, backfill runs automatically, so it may already have a value
	// Let's clear it to test the backfill
	h.clearSourceMachineID(job.ID)

	synced := h.createPendingJob("def456")
	_, err = h.db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = NULL, synced_at = datetime('now') WHERE id = ?`, synced.ID)
	require.NoError(t, err)

	// Run backfill
	err = h.db.BackfillSourceMachineID()
	require.NoError(t, err, "BackfillSourceMachineID failed")

	// Verify source_machine_id is now set
	var newSourceMachineID uuid.UUID
	err = h.db.QueryRowContext(t.Context(), `SELECT source_machine_id FROM review_jobs WHERE id = ?`, job.ID).Scan(&newSourceMachineID)
	require.NoError(t, err, "Query after backfill failed")

	var syncedSource sql.Null[uuid.UUID]
	err = h.db.QueryRowContext(t.Context(), `SELECT source_machine_id FROM review_jobs WHERE id = ?`, synced.ID).Scan(&syncedSource)
	require.NoError(t, err)
	assert.False(t, syncedSource.Valid)

	machineID, _ := h.db.GetMachineID()
	require.Equal(t, machineID, newSourceMachineID,
		"Expected source_machine_id %q, got %q", machineID, newSourceMachineID)
}

func TestBackfillRepoIdentities_UpdatesDefaultNames(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	for _, custom := range []bool{false, true} {
		root := filepath.Join(t.TempDir(), "feature-checkout")
		require.NoError(t, exec.CommandContext(t.Context(), "git", "init", root).Run())
		require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", root, "remote", "add", "origin", "https://example.com/team/project-a.git").Run())
		repo, err := db.GetOrCreateRepo(root)
		require.NoError(t, err)
		want := "project-a"
		if custom {
			want = "Custom Project"
			_, err = db.RenameRepo(root, want)
			require.NoError(t, err)
		}
		count, err := db.BackfillRepoIdentities()
		require.NoError(t, err)
		assert.Equal(1, count)
		got, err := db.GetRepoByID(repo.ID)
		require.NoError(t, err)
		assert.Equal(want, got.Name)
		assert.Equal(filepath.ToSlash(root), got.RootPath)
	}
}

func TestRepoIdentitySourceBackfillCursor(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	const cursor = "generation:42"
	_, err := db.ExecContext(t.Context(), `INSERT OR REPLACE INTO sync_state (key, value) VALUES (?, ?)`, jobIdentitySourceBackfill, cursor)
	require.NoError(t, err)

	root := t.TempDir()
	const identity = "https://example.com/team/project.git"
	repo, err := db.GetOrCreateRepo(root, identity, "remote")
	require.NoError(t, err)
	assert.Equal(t, "remote", repo.IdentitySource)
	var got string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT value FROM sync_state WHERE key = ?`, jobIdentitySourceBackfill).Scan(&got))
	assert.Equal(t, cursor, got)

	repo, err = db.GetOrCreateRepo(root, identity, "explicit")
	require.NoError(t, err)
	assert.Equal(t, "explicit", repo.IdentitySource)
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT value FROM sync_state WHERE key = ?`, jobIdentitySourceBackfill).Scan(&got))
	assert.NotEqual(t, cursor, got)

	legacyRoot := t.TempDir()
	_, err = db.GetOrCreateRepo(legacyRoot, identity)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE sync_state SET value = ? WHERE key = ?`, cursor, jobIdentitySourceBackfill)
	require.NoError(t, err)
	repo, err = db.GetOrCreateRepo(legacyRoot, identity, "remote")
	require.NoError(t, err)
	assert.Equal(t, "remote", repo.IdentitySource)
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT value FROM sync_state WHERE key = ?`, jobIdentitySourceBackfill).Scan(&got))
	assert.NotEqual(t, cursor, got)
}

func TestBackfillRepoIdentitiesLocalFallbacks(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	h := &syncTestHelper{t: t, db: db}

	// A git repo without a remote gets a local: identity carrying its name.
	gitDir := t.TempDir()
	require.NoError(t, exec.CommandContext(t.Context(), "git", "init", gitDir).Run())
	gitRepo, err := db.GetOrCreateRepo(gitDir)
	require.NoError(t, err)
	h.clearRepoIdentity(gitRepo.ID)

	// A plain directory that is not a git repository.
	plainRepo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	h.clearRepoIdentity(plainRepo.ID)

	// A stale entry whose path no longer exists still gets an identity: better
	// one than none.
	missingPath := filepath.ToSlash(filepath.Join(t.TempDir(), "this-subdir-does-not-exist", "nested"))
	res, err := db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES (?, ?, NULL)`,
		missingPath, "missing-repo")
	require.NoError(t, err)
	missingID, err := res.LastInsertId()
	require.NoError(t, err)

	// A repo that already has an identity is left alone.
	kept, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, db.SetRepoIdentity(kept.ID, "https://github.com/user/existing.git"))

	count, err := db.BackfillRepoIdentities()
	require.NoError(t, err)
	assert.Equal(3, count)

	identity := func(repoID int64) string {
		var s sql.NullString
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT identity FROM repos WHERE id = ?`, repoID).Scan(&s))
		require.True(t, s.Valid, "repo %d has no identity", repoID)
		return s.String
	}
	gitIdentity := identity(gitRepo.ID)
	assert.True(strings.HasPrefix(gitIdentity, "local:"), gitIdentity)
	assert.Contains(gitIdentity, gitRepo.Name)
	assert.True(strings.HasPrefix(identity(plainRepo.ID), "local://"))
	assert.True(strings.HasPrefix(identity(missingID), "local://"))
	assert.Equal("https://github.com/user/existing.git", identity(kept.ID))
}

// TestUpsertPulledJobMergesMetadata verifies how a pulled job merges into an
// existing row: a model fills a NULL column, an empty model, provider, or
// requested model/provider clears the stored value so synced reruns can
// propagate implicit/default state, and an empty worktree_path or source keeps
// the stored value while the newer update still applies.
func TestUpsertPulledJobMergesMetadata(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	repo, err := db.GetOrCreateRepo("/test/repo")
	require.NoError(t, err)

	jobUUID := testUUID("pulled-metadata")
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO review_jobs (uuid, repo_id, git_ref, agent, status, enqueued_at)
		VALUES (?, ?, 'HEAD', 'test-agent', 'done', datetime('now', '-1 hour'))
	`, jobUUID, repo.ID)
	require.NoError(t, err)

	type stored struct {
		model, provider, requestedModel, requestedProvider sql.NullString
		worktree, source, updatedAt                        string
	}
	read := func() stored {
		var s stored
		require.NoError(t, db.QueryRowContext(t.Context(), `
			SELECT model, provider, requested_model, requested_provider,
				COALESCE(worktree_path, ''), COALESCE(source, ''), COALESCE(updated_at, '')
			FROM review_jobs WHERE uuid = ?`, jobUUID,
		).Scan(&s.model, &s.provider, &s.requestedModel, &s.requestedProvider, &s.worktree, &s.source, &s.updatedAt))
		return s
	}
	require.False(t, read().model.Valid, "the local row starts with a NULL model")

	base := time.Now().UTC().Truncate(time.Second)
	pulled := PulledJob{
		UUID:              jobUUID,
		RepoIdentity:      "/test/repo",
		GitRef:            "HEAD",
		Agent:             "test-agent",
		Model:             "gpt-4",
		Provider:          "openai",
		RequestedModel:    "gpt-4",
		RequestedProvider: "openai",
		Status:            "done",
		WorktreePath:      "/worktrees/my-branch",
		Source:            JobSourceCI,
		SourceMachineID:   testUUID("test-machine"),
		EnqueuedAt:        base,
		UpdatedAt:         base,
	}
	require.NoError(t, db.UpsertPulledJob(pulled, repo.ID, nil))
	got := read()
	assert.Equal("gpt-4", got.model.String, "the pulled model backfills the NULL column")
	assert.Equal("openai", got.provider.String)
	assert.Equal("gpt-4", got.requestedModel.String, "the pulled requested model backfills the NULL column")
	assert.Equal("openai", got.requestedProvider.String)
	assert.Equal("/worktrees/my-branch", got.worktree)
	assert.Equal(JobSourceCI, got.source)
	assert.True(parseSQLiteTime(got.updatedAt).Equal(base))

	newer := base.Add(time.Minute)
	pulled.Model, pulled.Provider, pulled.RequestedModel, pulled.RequestedProvider = "", "", "", ""
	pulled.WorktreePath, pulled.Source = "", ""
	pulled.UpdatedAt = newer
	require.NoError(t, db.UpsertPulledJob(pulled, repo.ID, nil))
	got = read()
	assert.False(got.model.Valid)
	assert.False(got.provider.Valid)
	assert.False(got.requestedModel.Valid)
	assert.False(got.requestedProvider.Valid)
	assert.Equal("/worktrees/my-branch", got.worktree)
	assert.Equal(JobSourceCI, got.source)
	assert.True(parseSQLiteTime(got.updatedAt).Equal(newer), "newer update must be persisted")
}

func TestGetJobsToSync_IncludesMetadataFields(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)

	commit, err := h.db.GetOrCreateCommit(h.repo.ID, "meta-sync-abc", "Author", "Subject", time.Now())
	require.NoError(t, err)

	job, err := h.db.EnqueueJob(EnqueueOpts{
		RepoID:       h.repo.ID,
		CommitID:     commit.ID,
		GitRef:       "meta-sync-abc",
		Agent:        "test",
		WorktreePath: "/worktrees/feature-branch",
		Source:       JobSourceCI,
	})
	require.NoError(t, err)

	claimed, err := h.db.ClaimJob("w-sync-meta")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, completeReviewFixture(h.db, job.ID, "test", "prompt", "PASS"))

	jobs, err := h.db.GetJobsToSync(h.machineID, 10)
	require.NoError(t, err)

	var found *SyncableJob
	for i := range jobs {
		if job.UUID != nil && jobs[i].UUID == *job.UUID {
			found = &jobs[i]
			break
		}
	}
	require.NotNil(t, found, "expected job %s in sync results", job.UUID)
	assert.Equal(t, "/worktrees/feature-branch", found.WorktreePath)
	assert.Equal(t, JobSourceCI, found.Source)
}

func TestGetJobsToSyncRepoIdentitySource(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	repo, err := h.db.GetOrCreateRepo(t.TempDir(), "https://example.com/team/project.git", "remote")
	require.NoError(t, err)
	job, err := h.db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "HEAD", Agent: "test"})
	require.NoError(t, err)
	_, err = h.db.ClaimJob("source-worker")
	require.NoError(t, err)
	require.NoError(t, completeReviewFixture(h.db, job.ID, "test", "prompt", "PASS"))
	jobs, err := h.db.GetJobsToSync(h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, "remote", jobs[0].RepoIdentitySource)
}
