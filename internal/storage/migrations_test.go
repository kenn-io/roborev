package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func openUnmigratedDB(t *testing.T) *DB {
	t.Helper()
	raw, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "reviews.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	return &DB{DB: raw}
}

// forgetSchemaVersion makes a database look like one written before numbered
// migrations existed, so the next Open runs the baseline migration again.
func forgetSchemaVersion(t *testing.T, db *DB) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `DROP TABLE schema_migrations`)
	require.NoError(t, err)
}

func appliedVersions(t *testing.T, db *DB) []int {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `SELECT version FROM schema_migrations ORDER BY version`)
	require.NoError(t, err)
	defer rows.Close()
	var versions []int
	for rows.Next() {
		var v int
		require.NoError(t, rows.Scan(&v))
		versions = append(versions, v)
	}
	require.NoError(t, rows.Err())
	return versions
}

func TestSchemaMigrationVersionsAreContiguous(t *testing.T) {
	t.Parallel()
	for i, m := range schemaMigrations {
		assert.Equal(t, i+1, m.version, m.name)
	}
}

func TestRunSchemaMigrationsAppliesEachVersionOnce(t *testing.T) {
	t.Parallel()
	db := openUnmigratedDB(t)
	var ran []string
	step := func(name string) func(context.Context, *DB) error {
		return func(context.Context, *DB) error {
			ran = append(ran, name)
			return nil
		}
	}
	first := []schemaMigration{{1, "one", step("one")}}
	require.NoError(t, db.runSchemaMigrations(t.Context(), first))
	both := append(first, schemaMigration{2, "two", step("two")})
	require.NoError(t, db.runSchemaMigrations(t.Context(), both))
	require.NoError(t, db.runSchemaMigrations(t.Context(), both))

	assert.Equal(t, []string{"one", "two"}, ran)
	assert.Equal(t, []int{1, 2}, appliedVersions(t, db))
}

func TestRunSchemaMigrationsRetriesAFailedMigration(t *testing.T) {
	t.Parallel()
	db := openUnmigratedDB(t)
	attempts := 0
	migrations := []schemaMigration{{1, "flaky", func(context.Context, *DB) error {
		attempts++
		if attempts == 1 {
			return errors.New("interrupted")
		}
		return nil
	}}}

	require.ErrorContains(t, db.runSchemaMigrations(t.Context(), migrations), "interrupted")
	assert.Empty(t, appliedVersions(t, db))
	require.NoError(t, db.runSchemaMigrations(t.Context(), migrations))
	assert.Equal(t, []int{1}, appliedVersions(t, db))
}

func TestRunSchemaMigrationsRefusesNewerDatabase(t *testing.T) {
	t.Parallel()
	db := openUnmigratedDB(t)
	noop := func(context.Context, *DB) error { return nil }
	require.NoError(t, db.runSchemaMigrations(t.Context(),
		[]schemaMigration{{1, "one", noop}, {2, "two", noop}}))

	err := db.runSchemaMigrations(t.Context(), []schemaMigration{{1, "one", noop}})
	require.ErrorIs(t, err, ErrSchemaTooNew)
}

func TestOpenBaselinesDatabaseFromBeforeNumberedMigrations(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	previous := &DB{DB: raw}
	_, err = previous.ExecContext(t.Context(), schema)
	require.NoError(t, err)
	require.NoError(t, previous.migrate())
	_, err = previous.ExecContext(t.Context(), `INSERT INTO repos (root_path, name) VALUES ('/synthetic/repo', 'repo')`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	db, err := Open(path)
	require.NoError(t, err)
	defer db.Close()
	var versions []int
	for _, migration := range schemaMigrations {
		versions = append(versions, migration.version)
	}
	assert.Equal(t, versions, appliedVersions(t, db))
	var name string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT name FROM repos WHERE root_path = '/synthetic/repo'`).Scan(&name))
	assert.Equal(t, "repo", name)
}

func TestAutoDesignIndexUpgrade(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	db := &DB{DB: raw}
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:21]))
	repoID := createLegacyRepo(t, db, "/synthetic/repo").ID
	commitID := createCommit(t, db, repoID, "beef").ID
	// A version 21 database could retain the narrow index after an earlier upgrade.
	_, err = db.ExecContext(t.Context(), `DROP INDEX idx_review_jobs_auto_design_dedup_ref;
		CREATE UNIQUE INDEX idx_review_jobs_auto_design_dedup_ref ON review_jobs(repo_id, git_ref, review_type) WHERE source = 'auto_design' AND commit_id IS NULL`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO review_jobs (repo_id, git_ref, status, review_type, source) VALUES (?, 'beef', 'queued', 'design', 'auto_design')`, repoID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO review_jobs (repo_id, commit_id, git_ref, status, review_type, source) VALUES (?, ?, 'beef', 'queued', 'design', 'auto_design')`, repoID, commitID)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	db, err = Open(path)
	require.NoError(t, err)
	defer db.Close()
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM review_jobs WHERE repo_id = ?`, repoID).Scan(&count))
	assert.Equal(t, 2, count)
	_, err = db.ExecContext(t.Context(), `INSERT INTO review_jobs (repo_id, commit_id, git_ref, status, review_type, source) VALUES (?, ?, 'beef', 'queued', 'design', 'auto_design')`, repoID, commitID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO review_jobs (repo_id, git_ref, status, review_type, source) VALUES (?, 'beef', 'queued', 'design', 'auto_design')`, repoID)
	require.NoError(t, err)
}

func TestCIPanelRetireReasonMigration(t *testing.T) {
	t.Parallel()
	db := openUnmigratedDB(t)
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:2]))
	_, err := db.ExecContext(t.Context(), `INSERT INTO ci_pr_panels
		(github_repo, pr_number, head_sha, panel_run_uuid, retired_at)
		VALUES ('acme/api', 7, 'old-head', '00000000-0000-4000-8000-000000000001', '2026-01-01 00:00:00')`)
	require.NoError(t, err)

	for range 2 {
		require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:3]))
		var reason sql.NullString
		var retiredAt string
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT CAST(retired_at AS TEXT), retire_reason FROM ci_pr_panels WHERE id = 1`).Scan(&retiredAt, &reason))
		assert.Equal(t, "2026-01-01 00:00:00", retiredAt)
		assert.False(t, reason.Valid, "historical retirement has no inferred cause")
		assert.Equal(t, []int{1, 2, 3}, appliedVersions(t, db))
		// Simulate interruption after the column was added, before recording it.
		_, err = db.ExecContext(t.Context(), `DELETE FROM schema_migrations WHERE version = 3`)
		require.NoError(t, err)
	}
}

func TestIndexMigrations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		version  int
		index    string
		fragment string
	}{
		{"CI panel PR head", 4, "idx_ci_panels_pr_head", "ON ci_pr_panels(github_repo, pr_number, head_sha)"},
		{"token cost started", 5, "idx_review_jobs_source_started", "source_machine_id, " + sqliteNormalizedTimestampExpr("started_at")},
		{"summary repo window", 6, "idx_review_jobs_repo_enqueued", "repo_id, " + sqliteNormalizedTimestampExpr("enqueued_at")},
		{"review export completion", 7, "idx_reviews_export_completed", "ON reviews(" + sqliteNormalizedTimestampExpr("created_at")},
		{"search changes", 8, "idx_review_jobs_commit_id", "ON review_jobs(commit_id)"},
		{"cost aggregate", 9, "idx_review_jobs_cost", "ON review_jobs(repo_id, branch, CASE WHEN"},
		{"open failed reviews", 10, "idx_reviews_open_failed", "ON reviews(job_id) WHERE closed = 0 AND verdict_bool = 0"},
		{"CI panel run", 11, "idx_ci_panels_panel_run", "ON ci_pr_panels(panel_run_uuid)"},
		{"branch list position", 12, "idx_review_jobs_branch_position", "branch, " + sqliteNormalizedTimestampExpr("enqueued_at") + " DESC, id DESC"},
		{"queue stats closed state", 13, "idx_review_jobs_queue_stats", "panel_role, review_closed)"},
		{"closed list position", 12, "idx_review_jobs_closed_position", "DESC, id DESC) WHERE review_closed = 1"},
		{"pending jobs", 14, "idx_review_jobs_sync_pending", "ON review_jobs(source_machine_id, id) WHERE status IN"},
		{"pending reviews", 14, "idx_reviews_sync_pending", "ON reviews(job_id) WHERE uuid IS NOT NULL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openUnmigratedDB(t)
			migrations := schemaMigrations[:tc.version]
			require.NoError(t, db.runSchemaMigrations(t.Context(), migrations[:len(migrations)-1]))
			var versions []int
			for _, migration := range migrations {
				versions = append(versions, migration.version)
			}
			for range 2 {
				require.NoError(t, db.runSchemaMigrations(t.Context(), migrations))
				var indexSQL string
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sql FROM sqlite_master
					WHERE type = 'index' AND name = ?`, tc.index).Scan(&indexSQL))
				assert.Contains(t, indexSQL, tc.fragment)
				assert.Equal(t, versions, appliedVersions(t, db))
				// Retry after creating the index but before recording the migration.
				_, err := db.ExecContext(t.Context(), `DELETE FROM schema_migrations WHERE version = ?`, tc.version)
				require.NoError(t, err)
			}
		})
	}
}

func TestQueueListPositionMigrationBackfill(t *testing.T) {
	t.Parallel()
	db := openUnmigratedDB(t)
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:11]))
	_, jobs := seedJobsBeforeSessionCLIMigration(t, db, "/tmp/migration-closed", 3)
	for _, job := range jobs {
		setStatus(t, db, job.ID, JobStatusDone)
	}
	_, err := db.ExecContext(t.Context(), `INSERT INTO reviews(job_id, agent, output, closed) VALUES (?, 'test', '', 1), (?, 'test', '', 0)`, jobs[0].ID, jobs[1].ID)
	require.NoError(t, err)
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations))
	for range 2 {
		var flags string
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT group_concat(review_closed) FROM (SELECT review_closed FROM review_jobs ORDER BY id)`).Scan(&flags))
		assert.Equal(t, "1,0,0", flags)
		require.NoError(t, migrateQueueListPositionIndexes(t.Context(), db))
	}
}

func TestSyncPendingMigrationBackfill(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require.NoError(t, registerContentFunctions())
	db := openUnmigratedDB(t)
	migrationIndex := slices.IndexFunc(schemaMigrations, func(m schemaMigration) bool { return m.version == 14 })
	require.NotEqual(t, -1, migrationIndex)
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:migrationIndex]))
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	_, jobs := seedJobsBeforeSessionCLIMigration(t, db, t.TempDir(), 4)
	cases := []struct {
		name            string
		sourceMachineID uuid.UUID
		jobSyncedAt     any
		reviewSyncedAt  any
		wantMirror      sql.NullString
	}{
		{"local review synced after job", machineID, "2024-01-02 00:00:00", "2024-01-03 00:00:00", sql.NullString{String: "2024-01-02 00:00:00", Valid: true}},
		{"local review synced before job", machineID, "2024-01-02 00:00:00", "2024-01-01 00:00:00", sql.NullString{String: "2024-01-02 00:00:00", Valid: true}},
		{"unsynced local job and review", machineID, nil, nil, sql.NullString{}},
		{"remote job and review", testUUID("remote-machine"), "2024-01-02 00:00:00", "2024-01-01 00:00:00", sql.NullString{}},
	}
	for i, tc := range cases {
		job := jobs[i]
		_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done', uuid = ?, source_machine_id = ?,
			updated_at = '2024-01-01 00:00:00', synced_at = ? WHERE id = ?`, testUUID(job.GitRef), tc.sourceMachineID, tc.jobSyncedAt, job.ID)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `INSERT INTO reviews(job_id, agent, output, structured_output, uuid, updated_by_machine_id, updated_at, synced_at)
			VALUES (?, 'test', '', ?, ?, ?, '2024-01-01 00:00:00', ?)`, job.ID, reviewFixtureJSON("output"), testUUID("review-"+job.GitRef), machineID, tc.reviewSyncedAt)
		require.NoError(t, err)
	}
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations))
	for range 2 {
		for i, tc := range cases {
			var mirror sql.NullString
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT job_synced_at FROM reviews WHERE job_id = ?`, jobs[i].ID).Scan(&mirror))
			assert.Equal(tc.wantMirror, mirror, tc.name)
		}
		require.NoError(t, migrateSyncPendingIndexes(t.Context(), db))
	}
}

func TestPanelEnqueueRequestMigrationPreservesQueuedReviews(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openUnmigratedDB(t)
	require.NoError(t, registerContentFunctions())
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:16]))
	repo, existing := seedJobsBeforeSessionCLIMigration(t, db, "/synthetic/panel-upgrade", 1)
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations))

	run := uuid.New()
	members := []EnqueueOpts{{
		RepoID: repo.ID, GitRef: "head", Agent: "test",
		JobType: JobTypeReview, PanelRunUUID: &run, PanelRole: "member",
	}}
	synthesis := EnqueueOpts{
		RepoID: repo.ID, GitRef: "head", Agent: "test",
		JobType: JobTypeSynthesis, PanelRunUUID: &run, PanelRole: "synthesis",
	}
	request := PanelEnqueueRequest{ID: uuid.New(), Hash: "submitted-input"}
	_, panel, replayed, err := db.EnqueuePanelRunRequest(t.Context(), members, synthesis, request)
	require.NoError(t, err)
	assert.False(replayed)
	_, replay, replayed, err := db.EnqueuePanelRunRequest(t.Context(), members, synthesis, request)
	require.NoError(t, err)
	assert.True(replayed)
	assert.Equal(panel.ID, replay.ID)
	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(existing[0].ID, claimed.ID, "the upgrade must preserve queued work")
}

func TestRubricDigestMigration25(t *testing.T) {
	t.Parallel()
	db := openUnmigratedDB(t)
	require.NoError(t, registerContentFunctions())
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:24]))
	exists, err := hasColumn(t.Context(), db, "review_jobs", "rubric_sha256")
	require.NoError(t, err)
	assert.False(t, exists)
	require.Equal(t, 25, schemaMigrations[24].version)
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:25]))
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:25]))
	exists, err = hasColumn(t.Context(), db, "review_jobs", "rubric_sha256")
	require.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, 25, appliedVersions(t, db)[24])
}

func TestOpenPreservesUnknownSyncedJobOrigin(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	db, err := Open(path)
	require.NoError(t, err)
	machine, err := db.GetMachineID()
	require.NoError(t, err)
	_, jobs := seedJobsBeforeSessionCLIMigration(t, db, "/synthetic/origin", 2)
	for i, synced := range []any{"2024-01-01 00:00:00", nil} {
		_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = NULL, synced_at = ?, session_id = ?, uuid = ?, started_at = '2024-01-01 00:00:00' WHERE id = ?`, synced, jobs[i].GitRef, testUUID(jobs[i].GitRef), jobs[i].ID)
		require.NoError(t, err)
	}
	_, err = db.ExecContext(t.Context(), `DELETE FROM review_job_session_history`)
	require.NoError(t, err)
	forgetSchemaVersion(t, db)
	require.NoError(t, db.Close())

	db, err = Open(path)
	require.NoError(t, err)
	defer db.Close()
	wantOrigin := []string{uuid.Nil().String(), machine.String()}
	for i, job := range jobs {
		var origin string
		var history int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT source_machine_id, (SELECT count(*) FROM review_job_session_history WHERE job_uuid = review_jobs.uuid) FROM review_jobs WHERE id = ?`, job.ID).Scan(&origin, &history))
		assert.Equal(t, wantOrigin[i], origin)
		assert.Equal(t, i, history, "only the local job enters session history")
	}
}

func TestUnknownSyncedOriginMigrationFromVersion20(t *testing.T) {
	t.Parallel()
	db := openUnmigratedDB(t)
	require.NoError(t, registerContentFunctions())
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:20]))
	_, jobs := seedJobsBeforeSessionCLIMigration(t, db, "/synthetic/origins", 3)
	machine, err := db.GetMachineID()
	require.NoError(t, err)
	remote := testUUID("remote-machine")
	origins := []any{"", "", remote}
	synced := []any{nil, "2024-01-01 00:00:00", "2024-01-01 00:00:00"}
	for i, job := range jobs {
		_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = ?, synced_at = ? WHERE id = ?`, origins[i], synced[i], job.ID)
		require.NoError(t, err)
	}
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations))
	want := []string{machine.String(), uuid.Nil().String(), remote.String()}
	for i, job := range jobs {
		var origin string
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT source_machine_id FROM review_jobs WHERE id = ?`, job.ID).Scan(&origin))
		assert.Equal(t, want[i], origin)
	}
}

func TestRepoIdentitySourceMigration(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	db := &DB{DB: raw}
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:22]))
	remote, explicit, switched, changed := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	for _, path := range []string{remote, explicit, switched, changed} {
		require.NoError(t, exec.CommandContext(t.Context(), "git", "init", path).Run())
	}
	require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", remote, "remote", "add", "origin", "git@example.com:team/project.git").Run())
	require.NoError(t, os.WriteFile(filepath.Join(explicit, ".roborev-id"), []byte("git@example.com:team/explicit.git"), 0o644))
	require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", switched, "remote", "add", "origin", "https://example.com/team/project.git").Run())
	require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", changed, "remote", "add", "origin", "https://example.com/team/other.git").Run())
	for _, tc := range []struct{ path, identity string }{
		{remote, "git@example.com:team/project.git"},
		{explicit, "git@example.com:team/explicit.git"},
		{switched, "git@example.com:team/project.git"},
		{changed, "git@example.com:team/project.git"},
	} {
		path, err := normalizeRepoPath(tc.path)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES (?, 'repo', ?)`, path, tc.identity)
		require.NoError(t, err)
	}
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations))
	for _, tc := range []struct{ path, source string }{
		{remote, "remote"}, {explicit, "explicit"}, {switched, "remote"}, {changed, ""},
	} {
		repo, err := db.GetRepoByPath(tc.path)
		require.NoError(t, err)
		assert.Equal(t, tc.source, repo.IdentitySource)
	}
	require.NoError(t, migrateRepoIdentitySource(t.Context(), db))
	require.NoError(t, db.Close())
}

func TestTokenCostLookupRecheckResetMigration(t *testing.T) {
	t.Parallel()
	db := openUnmigratedDB(t)
	require.NoError(t, registerContentFunctions())
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:23]))
	_, jobs := seedJobsBeforeSessionCLIMigration(t, db, "/synthetic/lookup-upgrade", 2)
	now := time.Now().UTC()
	for i, job := range jobs {
		var next any
		if i > 0 {
			next = formatSQLiteTimestamp(now.Add(time.Duration(i) * 24 * time.Hour))
		}
		_, err := db.ExecContext(t.Context(), `INSERT INTO token_cost_lookups (job_id, started_at, session_id, misses, no_usage_session_id, next_check_at) VALUES (?, ?, ?, ?, ?, ?)`, job.ID, "start", "session", i+7, "session", next)
		require.NoError(t, err)
	}
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations))
	for i, job := range jobs {
		var misses int
		var next string
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT misses, next_check_at FROM token_cost_lookups WHERE job_id = ?`, job.ID).Scan(&misses, &next))
		assert.Equal(t, i+7, misses)
		assert.False(t, parseSQLiteTime(next).Before(now.Truncate(time.Second)))
		assert.False(t, parseSQLiteTime(next).After(time.Now()))
	}
}

func TestJobSortKeysMigrationBackfill(t *testing.T) {
	t.Parallel()
	require.NoError(t, registerContentFunctions())
	db := openUnmigratedDB(t)
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:25]))
	_, jobs := seedJobsBeforeSessionCLIMigration(t, db, "/tmp/migration-sort", 2)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done', started_at = '2026-01-01 00:00:00', finished_at = '2026-01-01 00:01:00', token_usage = '{"has_cost":true,"cost_usd":1.5}' WHERE id = ?`, jobs[0].ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO reviews(job_id, agent, output, closed, verdict_bool, structured_output) VALUES (?, 'test', 'review', 1, 0, ?)`, jobs[0].ID, sortDoc("\u00a0high\u2003"))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status='done' WHERE id=?`, jobs[1].ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO reviews(job_id, agent, output, structured_output) VALUES (?, 'test', 'review', ?)`, jobs[1].ID, `{"findings":["legacy"]}`)
	require.NoError(t, err)
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations))
	var invalid int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_findings FROM review_jobs WHERE id=?`, jobs[1].ID).Scan(&invalid))
	assert.Equal(t, -1, invalid)
	for range 2 {
		var verdict string
		var closed, findings, elapsed int
		var cost float64
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_verdict, sort_closed, sort_cost, sort_findings, sort_elapsed FROM review_jobs WHERE id = ?`, jobs[0].ID).Scan(&verdict, &closed, &cost, &findings, &elapsed))
		assert.Equal(t, "F", verdict)
		assert.Equal(t, 1, closed)
		assert.InDelta(t, 1.5, cost, 0.00001)
		assert.Equal(t, 100_000_000, findings)
		assert.Equal(t, 60, elapsed)
		require.NoError(t, migrateJobSortKeys(t.Context(), db))
	}
}

func TestJobSortKeysMigrationRepairsCopiedSchema(t *testing.T) {
	t.Parallel()
	require.NoError(t, registerContentFunctions())
	db := openUnmigratedDB(t)
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:25]))
	_, jobs := seedJobsBeforeSessionCLIMigration(t, db, "/tmp/migration-sort-copy", 3)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status='done', started_at='2026-01-01 00:00:00', finished_at='2026-01-01 00:01:00', token_usage='{"has_cost":true,"cost_usd":1.5}'`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO reviews(job_id, agent, output, closed, verdict_bool, structured_output) VALUES (?, 'test', 'review', 1, 0, ?), (?, 'test', 'review', 0, 1, ?), (?, 'test', 'No issues found.', 0, NULL, ?)`, jobs[0].ID, sortDoc("high"), jobs[1].ID, `{"findings":["legacy"]}`, jobs[2].ID, sortDoc())
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET job_type='fix' WHERE id=?`, jobs[2].ID)
	require.NoError(t, err)
	// Simulate a copied schema with columns and indexes, but no data or triggers.
	for _, column := range []string{"sort_verdict TEXT NOT NULL DEFAULT ''", "sort_closed INTEGER NOT NULL DEFAULT -1", "sort_cost REAL NOT NULL DEFAULT -1", "sort_findings INTEGER NOT NULL DEFAULT -1", "sort_elapsed INTEGER NOT NULL DEFAULT -1", "sort_elapsed_from REAL"} {
		_, err = db.ExecContext(t.Context(), "ALTER TABLE review_jobs ADD COLUMN "+column)
		require.NoError(t, err)
	}
	for _, column := range []string{"verdict", "closed", "cost", "findings", "elapsed", "elapsed_from"} {
		_, err = db.ExecContext(t.Context(), "CREATE INDEX idx_review_jobs_sort_"+column+" ON review_jobs(sort_"+column+")")
		require.NoError(t, err)
	}
	// A copied database has neither trigger definitions nor migration records.
	rows, err := db.QueryContext(t.Context(), `SELECT name FROM sqlite_schema WHERE type='trigger'`)
	require.NoError(t, err)
	var triggers []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		triggers = append(triggers, name)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	for _, name := range triggers {
		_, err = db.ExecContext(t.Context(), `DROP TRIGGER "`+strings.ReplaceAll(name, `"`, `""`)+`"`)
		require.NoError(t, err)
	}
	_, err = db.ExecContext(t.Context(), `DELETE FROM schema_migrations`)
	require.NoError(t, err)
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations))
	var verdict string
	var closed, findings, elapsed int
	var cost, from float64
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_verdict, sort_closed, sort_cost, sort_findings, sort_elapsed, sort_elapsed_from FROM review_jobs WHERE id=?`, jobs[0].ID).Scan(&verdict, &closed, &cost, &findings, &elapsed, &from))
	assert.Equal(t, "F", verdict)
	assert.Equal(t, 1, closed)
	assert.InDelta(t, 1.5, cost, 0.00001)
	assert.Equal(t, 100000000, findings)
	assert.Equal(t, 60, elapsed)
	assert.InDelta(t, 2461041.5006944444, from, 0.00000001)
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_findings FROM review_jobs WHERE id=?`, jobs[1].ID).Scan(&findings))
	assert.Equal(t, -1, findings)
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_verdict FROM review_jobs WHERE id=?`, jobs[2].ID).Scan(&verdict))
	assert.Equal(t, "P", verdict)
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET structured_output=? WHERE job_id=?`, sortDoc("low"), jobs[1].ID)
	require.NoError(t, err)
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_findings FROM review_jobs WHERE id=?`, jobs[1].ID).Scan(&findings))
	assert.Equal(t, 1, findings)
}

func TestJobSortKeysMigrationPartialColumns(t *testing.T) {
	t.Parallel()
	require.NoError(t, registerContentFunctions())
	db := openUnmigratedDB(t)
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations[:25]))
	_, jobs := seedJobsBeforeSessionCLIMigration(t, db, "/tmp/migration-sort-partial", 1)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE review_jobs ADD COLUMN sort_closed INTEGER NOT NULL DEFAULT -1; CREATE INDEX idx_review_jobs_sort_closed ON review_jobs(sort_closed)`)
	require.NoError(t, err)
	require.NoError(t, db.runSchemaMigrations(t.Context(), schemaMigrations))
	_, err = db.ExecContext(t.Context(), `INSERT INTO reviews(job_id, agent, output, closed) VALUES (?, 'test', 'review', 1)`, jobs[0].ID)
	require.NoError(t, err)
	var closed int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_closed FROM review_jobs WHERE id=?`, jobs[0].ID).Scan(&closed))
	assert.Equal(t, 1, closed)
}
