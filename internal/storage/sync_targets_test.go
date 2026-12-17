package storage

import (
	"math"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func targetFixture(t *testing.T) (*syncTestHelper, config.SyncConfig, targetQueue) {
	t.Helper()
	h := newSyncTestHelper(t)
	cfg := config.SyncConfig{Enabled: true, Targets: map[string]config.SyncTarget{
		"one": {PostgresURL: "postgres://example.test/one", Repos: []string{"repo-one"}},
		"two": {PostgresURL: "postgres://example.test/two", Repos: []string{"repo-two"}},
	}}
	require.NoError(t, h.db.SetRepoIdentity(h.repo.ID, "repo-one"))
	require.NoError(t, h.db.EnableSyncTargets(t.Context(), cfg))
	return h, cfg, targetQueue{h.db, "one", "first", h.machineID}
}

func TestNamedSyncRouting(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h, cfg, one := targetFixture(t)
	db := h.db
	require.NoError(t, migrateSyncTargets(ctx, db))
	first := h.createCompletedJob("first")
	other, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, db.SetRepoIdentity(other.ID, "repo-two"))
	h.repo = other
	second := h.createCompletedJob("second")
	require.NoError(t, db.SetRepoIdentity(other.ID, "local-only"))
	local := h.createCompletedJob("local")
	require.NoError(t, db.SetRepoIdentity(other.ID, "repo-two"))
	_, err = db.ExecContext(ctx, "UPDATE review_jobs SET resume_source_job_uuid = ? WHERE id = ?", first.UUID, second.ID)
	require.NoError(t, err)
	two := targetQueue{db, "two", "second", h.machineID}
	a := assert.New(t)
	for _, tc := range []struct {
		q   targetQueue
		job *ReviewJob
	}{{one, first}, {two, second}} {
		q := tc.q
		jobs, err := q.jobs(ctx, 0, 10)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		j := jobs[0]
		a.Equal(tc.job.ID, j.ID)
		a.Nil(j.ResumeSourceJobUUID)
		_, err = db.AddCommentToJob(j.ID, "author", "comment")
		require.NoError(t, err)
		require.NoError(t, q.acknowledge(ctx, "job", []targetAck{{j.UUID, j.revision}}))
		reviews, err := q.reviews(ctx, 0, math.MaxInt64, 10)
		require.NoError(t, err)
		require.Len(t, reviews, 1)
		a.Equal(j.ID, reviews[0].JobID)
		comments, err := q.responses(ctx, 0, 10)
		require.NoError(t, err)
		require.Len(t, comments, 1)
		a.Equal(j.ID, comments[0].JobID)
	}
	var unbound bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sync_target IS NULL FROM review_jobs WHERE id=?", local.ID).Scan(&unbound))
	a.True(unbound)

	original := cfg.Targets["one"]
	delete(cfg.Targets, "one")
	require.NoError(t, db.EnableSyncTargets(ctx, cfg))
	checkDormant := func() {
		t.Helper()
		_, reviews, comments, err := db.PendingSync(ctx, h.machineID, "", -1)
		require.NoError(t, err)
		a.Equal(1, reviews)
		a.Equal(1, comments)
		rr, err := one.reviews(ctx, 0, math.MaxInt64, 10)
		require.NoError(t, err)
		a.Empty(rr)
		cc, err := one.responses(ctx, 0, 10)
		require.NoError(t, err)
		a.Empty(cc)
	}
	checkDormant()
	cfg.Targets["two"] = config.SyncTarget{PostgresURL: "url", Repos: []string{"repo-two", "repo-one"}}
	require.NoError(t, db.EnableSyncTargets(ctx, cfg))
	checkDormant()
	_, reviews, comments, err := db.PendingSync(ctx, h.machineID, "two", 10)
	require.NoError(t, err)
	a.Equal(1, reviews)
	a.Equal(1, comments)
	cfg.Targets["two"] = config.SyncTarget{PostgresURL: "url", Repos: []string{"repo-two"}}
	cfg.Targets["one"] = original
	require.NoError(t, db.EnableSyncTargets(ctx, cfg))
	require.NoError(t, db.SetRepoIdentity(first.RepoID, "changed"))
	checkDormant()
	require.NoError(t, db.SetRepoIdentity(first.RepoID, "repo-one"))
	_, reviews, comments, err = db.PendingSync(ctx, h.machineID, "one", 10)
	require.NoError(t, err)
	a.Equal(1, reviews)
	a.Equal(1, comments)
}

func TestNamedSyncRevisionAndRetention(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h, _, q := targetFixture(t)
	db := h.db
	job := h.createCompletedJob("first")
	require.NoError(t, db.SaveJobPrompt(job.ID, "pending prompt"))
	jobs, err := q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	j := jobs[0]
	a := assert.New(t)
	for _, edit := range []string{"token_usage = '{}'", "status = 'failed'", "session_id = 'changed'", "rubric_sha256 = 'digest'"} {
		_, err = db.ExecContext(ctx, "UPDATE review_jobs SET "+edit+" WHERE id=?", job.ID)
		require.NoError(t, err)
		require.NoError(t, q.acknowledge(ctx, "job", []targetAck{{j.UUID, j.revision}}))
		jobs, err = q.jobs(ctx, 0, 10)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		a.NotEqual(j.revision, jobs[0].revision)
		j = jobs[0]
	}
	require.NoError(t, db.MarkJobsSynced([]JobSyncMark{NewJobSyncMark(j)}))
	cutoff := time.Now().Add(time.Hour)
	removed, err := db.PruneJobPrompts(ctx, cutoff, true)
	require.NoError(t, err)
	a.Zero(removed)
	require.NoError(t, db.ClearAllSyncedAt())
	require.NoError(t, q.acknowledge(ctx, "job", []targetAck{{j.UUID, j.revision}}))
	removed, err = db.PruneJobPrompts(ctx, cutoff, true)
	require.NoError(t, err)
	a.EqualValues(1, removed)
	var synced bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT synced_at IS NOT NULL FROM review_jobs WHERE id=?", job.ID).Scan(&synced))
	a.False(synced)
	rr, err := q.reviews(ctx, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	require.Len(t, rr, 1)
	r := rr[0]
	_, err = db.ExecContext(ctx, "UPDATE reviews SET closed = NOT closed WHERE id=?", r.ID)
	require.NoError(t, err)
	require.NoError(t, q.acknowledge(ctx, "review", []targetAck{{r.UUID, r.revision}}))
	rr, err = q.reviews(ctx, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	require.Len(t, rr, 1)
	a.False(rr[0].MetadataOnly)
	require.NoError(t, q.acknowledge(ctx, "review", []targetAck{{r.UUID, rr[0].revision}}))
	q.databaseID = "replacement"
	jobs, err = q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	a.Empty(jobs)
	_, err = db.AddCommentToJob(j.ID, "author", "new")
	require.NoError(t, err)
	jobs, err = q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	a.Empty(jobs[0].Prompt)
	require.NoError(t, q.acknowledge(ctx, "job", []targetAck{{j.UUID, j.revision}}))
	rr, err = q.reviews(ctx, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	a.Empty(rr)
}

func TestNamedSyncInsertPaths(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h, _, q := targetFixture(t)
	db := h.db
	id, err := db.EnqueueAutoDesignJob(EnqueueOpts{RepoID: h.repo.ID, GitRef: "auto", Agent: "test", ReviewType: "design"})
	require.NoError(t, err)
	require.Positive(t, id)
	require.NoError(t, db.InsertSkippedDesignJob(InsertSkippedDesignJobParams{RepoID: h.repo.ID, GitRef: "skipped"}))
	var bound int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM review_jobs WHERE sync_target='one'").Scan(&bound))
	assert.Equal(t, 2, bound)
	_, err = db.ExecContext(ctx, "UPDATE review_jobs SET status='done', source_machine_id=? WHERE id=?", uuid.New(), id)
	require.NoError(t, err)
	jobs, err := q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, "skipped", jobs[0].GitRef)
}

func TestNamedSyncDormantAfterLastRemoval(t *testing.T) {
	t.Parallel()
	h, cfg, q := targetFixture(t)
	db := h.db
	ctx := t.Context()
	pending := h.createCompletedJob("pending")
	require.NoError(t, db.SaveJobPrompt(pending.ID, "pending"))
	db.syncTargets = "" // next daemon starts without any routes
	local := h.createCompletedJob("local")
	require.NoError(t, db.SaveJobPrompt(local.ID, "local"))
	count, err := db.DormantSyncCount(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	removed, err := db.PruneJobPrompts(ctx, time.Now().Add(time.Hour), false)
	require.NoError(t, err)
	assert.EqualValues(t, 1, removed)
	require.NoError(t, db.EnableSyncTargets(ctx, cfg))
	jobs, err := q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, "pending", jobs[0].Prompt)
}
