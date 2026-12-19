package storage

import (
	"context"
	"math"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

// Test helper groups the selector arguments for each synthetic destination.
type targetQueue struct {
	db               *DB
	name, databaseID string
	machineID        uuid.UUID
}

func (q targetQueue) jobs(ctx context.Context, after int64, limit int) ([]SyncableJob, error) {
	return q.db.syncJobs(ctx, q.name, q.databaseID, q.machineID, after, limit)
}

func (q targetQueue) reviews(ctx context.Context, after, through int64, limit int) ([]SyncableReview, error) {
	return q.db.syncReviews(ctx, q.name, q.databaseID, q.machineID, after, through, limit)
}

func (q targetQueue) responses(ctx context.Context, after int64, limit int) ([]SyncableResponse, error) {
	return q.db.syncResponses(ctx, q.name, q.databaseID, q.machineID, after, limit)
}

func (q targetQueue) acknowledge(ctx context.Context, kind string, records []targetAck) error {
	return q.db.acknowledgeTarget(ctx, q.name, q.databaseID, kind, records)
}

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
	_, err = db.ExecContext(ctx, "UPDATE review_jobs SET token_usage='{}' WHERE id=?", first.ID)
	require.NoError(t, err)
	filtered, err := one.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, filtered, 1)
	_, err = db.ExecContext(ctx, "UPDATE review_jobs SET source_machine_id=? WHERE id=?", uuid.New(), first.ID)
	require.NoError(t, err)
	filtered, err = one.jobs(ctx, 0, 10)
	require.NoError(t, err)
	a.Empty(filtered)
	_, err = db.ExecContext(ctx, "UPDATE review_jobs SET source_machine_id=? WHERE id=?", h.machineID, first.ID)
	require.NoError(t, err)
	var unbound bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sync_target IS NULL FROM review_jobs WHERE id=?", local.ID).Scan(&unbound))
	a.True(unbound)

	original := cfg.Targets["one"]
	delete(cfg.Targets, "one")
	require.NoError(t, db.EnableSyncTargets(ctx, cfg))
	checkDormant := func() {
		t.Helper()
		jobs, reviews, comments, err := db.PendingSync(ctx, h.machineID, "", -1)
		require.NoError(t, err)
		a.Equal(1, jobs)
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
	// A retry can finish within the same timestamp second while changing its attempt.
	_, err = db.ExecContext(ctx, "UPDATE review_jobs SET status='queued', session_id=NULL WHERE id=?", job.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "UPDATE review_jobs SET status='done', session_id='retry' WHERE id=?", job.ID)
	require.NoError(t, err)
	require.NoError(t, q.acknowledge(ctx, "job", []targetAck{{j.UUID, j.revision}}))
	jobs, err = q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	a.NotEqual(j.revision, jobs[0].revision)
	j = jobs[0]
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
}

func TestNamedSyncInsertPaths(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h, _, _ := targetFixture(t)
	db := h.db
	id, err := db.EnqueueAutoDesignJob(EnqueueOpts{RepoID: h.repo.ID, GitRef: "auto", Agent: "test", ReviewType: "design"})
	require.NoError(t, err)
	require.Positive(t, id)
	require.NoError(t, db.InsertSkippedDesignJob(InsertSkippedDesignJobParams{RepoID: h.repo.ID, GitRef: "skipped"}))
	var bound int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM review_jobs WHERE sync_target='one'").Scan(&bound))
	assert.Equal(t, 2, bound)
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
	assert.Equal(t, 2, count)
	removed, err := db.PruneJobPrompts(ctx, time.Now().Add(time.Hour), false)
	require.NoError(t, err)
	assert.EqualValues(t, 1, removed)
	require.NoError(t, db.EnableSyncTargets(ctx, cfg))
	jobs, err := q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, "pending", jobs[0].Prompt)
}

func TestNamedSyncDeleteRepoRemovesAcks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h, _, q := targetFixture(t)
	job := h.createCompletedJob("deleted")
	_, err := h.db.AddCommentToJob(job.ID, "author", "comment")
	require.NoError(t, err)
	js, err := q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, js, 1)
	require.NoError(t, q.acknowledge(ctx, "job", []targetAck{{js[0].UUID, js[0].revision}}))
	rs, err := q.reviews(ctx, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	require.Len(t, rs, 1)
	require.NoError(t, q.acknowledge(ctx, "review", []targetAck{{rs[0].UUID, rs[0].revision}}))
	cs, err := q.responses(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, cs, 1)
	require.NoError(t, q.acknowledge(ctx, "response", []targetAck{{cs[0].UUID, cs[0].revision}}))
	_, err = h.db.ExecContext(ctx, `INSERT INTO legacy_reviews (job_id, agent, output, created_at, closed, uuid, migration_error)
		VALUES (?, 'test', 'archived', datetime('now'), 0, 'archived-review', '')`, js[0].ID)
	require.NoError(t, err)
	_, err = h.db.ExecContext(ctx, `INSERT INTO sync_target_acks VALUES ('one', 'first', 'job', 'other-repo-job', 'r', 't'),
		('one', 'first', 'review', 'archived-review', 'r', 't')`)
	require.NoError(t, err)

	require.NoError(t, h.db.DeleteRepo(h.repo.ID, true))
	assert.Equal(t, []string{"other-repo-job"}, ackedRecords(t, h.db))
}

func ackedRecords(t *testing.T, db *DB) []string {
	t.Helper()
	var acked []string
	rows, err := db.QueryContext(t.Context(), "SELECT record_uuid FROM sync_target_acks ORDER BY record_type, record_uuid")
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		acked = append(acked, id)
	}
	require.NoError(t, rows.Err())
	return acked
}

// A replaced review's UUID never returns, so its acks go with it. The job
// keeps its UUID, and its ack still records what the target already has.
func TestNamedSyncReplacedReviewDropsAcks(t *testing.T) {
	t.Parallel()
	remote := testUUID("remote-machine")
	attempt := func(job *ReviewJob, current uuid.UUID) PulledJob {
		return PulledJob{
			UUID: *job.UUID, CurrentReviewUUID: &current, SourceMachineID: remote,
			GitRef: job.GitRef, Agent: "test", JobType: job.JobType, Status: "done",
			EnqueuedAt: time.Now().Add(time.Hour).Truncate(time.Microsecond).UTC(), UpdatedAt: time.Now(),
		}
	}
	for _, tc := range []struct {
		name    string
		replace func(t *testing.T, h *syncTestHelper, job *ReviewJob, review uuid.UUID)
	}{
		{"local rerun", func(t *testing.T, h *syncTestHelper, job *ReviewJob, _ uuid.UUID) {
			require.NoError(t, h.db.ReenqueueJob(job.ID, ReenqueueOpts{}))
		}},
		{"pulled attempt", func(t *testing.T, h *syncTestHelper, job *ReviewJob, _ uuid.UUID) {
			changed, err := h.db.upsertPulledJob(attempt(job, testUUID("remote-review")), h.repo.ID, job.CommitID)
			require.NoError(t, err)
			require.True(t, changed)
		}},
		{"pulled review", func(t *testing.T, h *syncTestHelper, job *ReviewJob, review uuid.UUID) {
			// The pulled attempt adopts the local review; a later remote
			// review for that attempt then replaces it.
			pulled := attempt(job, review)
			changed, err := h.db.upsertPulledJob(pulled, h.repo.ID, job.CommitID)
			require.NoError(t, err)
			require.True(t, changed)
			changed, err = h.db.upsertPulledReview(PulledReview{
				UUID: testUUID("remote-review"), JobUUID: pulled.UUID, Agent: "test",
				JobEnqueuedAt: pulled.EnqueuedAt, JobSourceMachineID: remote, UpdatedByMachineID: remote,
				StructuredOutput: reviewFixtureJSON("remote"), CreatedAt: time.Now().Add(time.Hour), UpdatedAt: time.Now().Add(time.Hour),
			})
			require.NoError(t, err)
			require.True(t, changed)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			h, _, _ := targetFixture(t)
			job := h.createCompletedJob("replaced")
			var review uuid.UUID
			require.NoError(t, h.db.QueryRowContext(ctx, "SELECT uuid FROM reviews WHERE job_id = ?", job.ID).Scan(&review))
			_, err := h.db.ExecContext(ctx, `INSERT INTO sync_target_acks VALUES
				('one', 'first', 'job', ?1, 'r', 't'), ('one', 'first', 'review', ?2, 'r', 't')`, *job.UUID, review)
			require.NoError(t, err)
			require.Len(t, ackedRecords(t, h.db), 2)

			tc.replace(t, h, job, review)
			var remaining int
			require.NoError(t, h.db.QueryRowContext(ctx, "SELECT count(*) FROM reviews WHERE uuid = ?", review).Scan(&remaining))
			require.Zero(t, remaining)
			assert.Equal(t, []string{job.UUID.String()}, ackedRecords(t, h.db))
		})
	}
}

func TestNamedSyncDestinationRevision(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h, _, q := targetFixture(t)
	job := h.createCompletedJob("pending")
	_, err := h.db.AddCommentToJob(job.ID, "author", "comment")
	require.NoError(t, err)
	jobs, reviews, comments, err := h.db.PendingSync(ctx, h.machineID, "one", 10)
	require.NoError(t, err)
	assert.Equal(t, []int{1, 1, 1}, []int{jobs, reviews, comments})
	js, err := q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, js, 1)
	require.NoError(t, q.acknowledge(ctx, "job", []targetAck{{js[0].UUID, js[0].revision}}))
	rs, err := q.reviews(ctx, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	require.Len(t, rs, 1)
	require.NoError(t, q.acknowledge(ctx, "review", []targetAck{{rs[0].UUID, rs[0].revision}}))
	cs, err := q.responses(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, cs, 1)
	require.NoError(t, q.acknowledge(ctx, "response", []targetAck{{cs[0].UUID, cs[0].revision}}))
	// A new comment requires its parent even after the prompt is pruned.
	require.NoError(t, h.db.SaveJobPrompt(job.ID, "pending prompt"))
	_, err = h.db.PruneJobPrompts(ctx, time.Now().Add(time.Hour), true)
	require.NoError(t, err)
	q.databaseID = "replacement"
	_, err = h.db.AddCommentToJob(job.ID, "author", "new")
	require.NoError(t, err)
	js, err = q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, js, 1)
	assert.Empty(t, js[0].Prompt)
	require.NoError(t, q.acknowledge(ctx, "job", []targetAck{{js[0].UUID, js[0].revision}}))
	rs, err = q.reviews(ctx, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	assert.Empty(t, rs)
	cs, err = q.responses(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, cs, 1)
	require.NoError(t, q.acknowledge(ctx, "response", []targetAck{{cs[0].UUID, cs[0].revision}}))
	// A new destination does not replay unchanged history.
	q.databaseID = "second"
	js, err = q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, js)
	require.NoError(t, h.db.MarkReviewClosedByJobID(job.ID, true))
	_, err = h.db.ExecContext(ctx, "UPDATE review_jobs SET token_usage = '{}' WHERE id=?", job.ID)
	require.NoError(t, err)
	js, err = q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, js, 1)
	require.NoError(t, q.acknowledge(ctx, "job", []targetAck{{js[0].UUID, js[0].revision}}))
	rs, err = q.reviews(ctx, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	require.Len(t, rs, 1)
	require.NoError(t, q.acknowledge(ctx, "review", []targetAck{{rs[0].UUID, rs[0].revision}}))
	// A response written and acknowledged only on B stays there on return to A.
	_, err = h.db.AddCommentToJob(job.ID, "author", "B-only comment")
	require.NoError(t, err)
	cs, err = q.responses(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, cs, 1)
	require.NoError(t, q.acknowledge(ctx, "response", []targetAck{{cs[0].UUID, cs[0].revision}}))
	// Returning to the first database must deliver its stale review.
	q.databaseID = "first"
	require.NoError(t, h.db.SetSyncState(targetStateKey("one"), "first"))
	jobs, reviews, comments, err = h.db.PendingSync(ctx, h.machineID, "one", 10)
	require.NoError(t, err)
	assert.Equal(t, 1, jobs)
	assert.Equal(t, 1, reviews)
	assert.Zero(t, comments)
	js, err = q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, js, 1)
	require.NoError(t, q.acknowledge(ctx, "job", []targetAck{{js[0].UUID, js[0].revision}}))
	rs, err = q.reviews(ctx, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	require.Len(t, rs, 1)
	assert.False(t, rs[0].MetadataOnly)
	cs, err = q.responses(ctx, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, cs)
}

func TestNamedSyncScheduledPendingCounts(t *testing.T) {
	t.Parallel()
	h, cfg, _ := targetFixture(t)
	job := h.createCompletedJob("scheduled")
	_, err := h.db.ExecContext(t.Context(), "UPDATE review_jobs SET source=? WHERE id=?", JobSourceScheduled, job.ID)
	require.NoError(t, err)
	_, err = h.db.AddCommentToJob(job.ID, "author", "comment")
	require.NoError(t, err)
	for _, target := range []string{"one", ""} {
		if target == "" {
			delete(cfg.Targets, "one")
			require.NoError(t, h.db.EnableSyncTargets(t.Context(), cfg))
		}
		jobs, reviews, comments, err := h.db.PendingSync(t.Context(), h.machineID, target, -1)
		require.NoError(t, err)
		assert.Equal(t, []int{0, 0, 0}, []int{jobs, reviews, comments}, target)
	}
}

func TestNamedSyncIdentitySourceRouting(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h, cfg, q := targetFixture(t)
	cfg.Targets["one"] = config.SyncTarget{PostgresURL: "url", Repos: []string{"git@example.test:org/project.git"}}
	require.NoError(t, h.db.EnableSyncTargets(ctx, cfg))
	setIdentity := func(identity, source string) {
		t.Helper()
		_, err := h.db.ExecContext(ctx, `UPDATE repos SET identity = ?, identity_source = ? WHERE id = ?`, identity, source, h.repo.ID)
		require.NoError(t, err)
	}
	setIdentity("https://example.test/org/project", "explicit")
	unbound := h.createCompletedJob("explicit-equivalent")
	var binding *string
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT sync_target FROM review_jobs WHERE id = ?`, unbound.ID).Scan(&binding))
	assert.Nil(t, binding)
	_, err := h.db.ExecContext(ctx, `UPDATE review_jobs SET sync_target = NULL WHERE id = ?`, unbound.ID)
	require.NoError(t, err)

	setIdentity("git@example.test:org/project.git", "explicit")
	bound := h.createCompletedJob("explicit-exact")
	_, err = h.db.AddCommentToJob(bound.ID, "author", "comment")
	require.NoError(t, err)
	jobs, err := q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.NoError(t, q.acknowledge(ctx, "job", []targetAck{{jobs[0].UUID, jobs[0].revision}}))
	setIdentity("https://example.test/org/project", "explicit")
	reviews, err := q.reviews(ctx, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	assert.Empty(t, reviews)
	responses, err := q.responses(ctx, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, responses)

	setIdentity("https://example.test/org/project", "remote")
	reviews, err = q.reviews(ctx, 0, math.MaxInt64, 10)
	require.NoError(t, err)
	assert.Len(t, reviews, 1)
	responses, err = q.responses(ctx, 0, 10)
	require.NoError(t, err)
	assert.Len(t, responses, 1)
	remote := h.createCompletedJob("remote-equivalent")
	require.NoError(t, h.db.QueryRowContext(ctx, `SELECT sync_target FROM review_jobs WHERE id = ?`, remote.ID).Scan(&binding))
	require.NotNil(t, binding)
	assert.Equal(t, "one", *binding)
	_, err = h.db.ExecContext(ctx, `UPDATE review_jobs SET token_usage = '{}' WHERE id = ?`, bound.ID)
	require.NoError(t, err)
	jobs, err = q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	assert.Len(t, jobs, 2)
	setIdentity("https://example.test/org/project", "explicit")
	jobs, err = q.jobs(ctx, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, jobs)
}
