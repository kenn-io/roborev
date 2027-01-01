package storage

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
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

var migratedDBs sync.Map // schema version -> func() ([]byte, error)

// openDBAtVersion returns an empty database that already ran the first version
// migrations. They run once per version; each test gets its own copy.
func openDBAtVersion(t *testing.T, version int) *DB {
	t.Helper()
	build, _ := migratedDBs.LoadOrStore(version, sync.OnceValues(func() ([]byte, error) {
		dir, err := os.MkdirTemp("", "roborev-migrated-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "reviews.db")
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			return nil, err
		}
		// Later tests share the result, so this test's end must not cancel it.
		err = (&DB{DB: raw}).RunSchemaMigrations(context.WithoutCancel(t.Context()), SchemaMigrations[:version])
		if err := errors.Join(err, raw.Close()); err != nil {
			return nil, err
		}
		return os.ReadFile(path)
	}))
	data, err := build.(func() ([]byte, error))()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "reviews.db")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	raw, err := sql.Open("sqlite", path)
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
	for i, m := range SchemaMigrations {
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
	require.NoError(t, db.RunSchemaMigrations(t.Context(), first))
	both := append(first, schemaMigration{2, "two", step("two")})
	require.NoError(t, db.RunSchemaMigrations(t.Context(), both))
	require.NoError(t, db.RunSchemaMigrations(t.Context(), both))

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

	require.ErrorContains(t, db.RunSchemaMigrations(t.Context(), migrations), "interrupted")
	assert.Empty(t, appliedVersions(t, db))
	require.NoError(t, db.RunSchemaMigrations(t.Context(), migrations))
	assert.Equal(t, []int{1}, appliedVersions(t, db))
}

func TestRunSchemaMigrationsRefusesNewerDatabase(t *testing.T) {
	t.Parallel()
	db := openUnmigratedDB(t)
	noop := func(context.Context, *DB) error { return nil }
	require.NoError(t, db.RunSchemaMigrations(t.Context(),
		[]schemaMigration{{1, "one", noop}, {2, "two", noop}}))

	err := db.RunSchemaMigrations(t.Context(), []schemaMigration{{1, "one", noop}})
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
	for _, migration := range SchemaMigrations {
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
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations[:21]))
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
	db := openDBAtVersion(t, 2)
	_, err := db.ExecContext(t.Context(), `INSERT INTO ci_pr_panels
		(github_repo, pr_number, head_sha, panel_run_uuid, retired_at)
		VALUES ('acme/api', 7, 'old-head', '00000000-0000-4000-8000-000000000001', '2026-01-01 00:00:00')`)
	require.NoError(t, err)

	for range 2 {
		require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations[:3]))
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
	type indexCase struct {
		name     string
		version  int
		index    string
		fragment string
	}
	cases := []indexCase{
		{"CI panel PR head", 4, "idx_ci_panels_pr_head", "ON ci_pr_panels(github_repo, pr_number, head_sha)"},
		{"token cost started", 5, "idx_review_jobs_source_started", "source_machine_id, " + SqliteNormalizedTimestampExpr("started_at")},
		{"summary repo window", 6, "idx_review_jobs_repo_enqueued", "repo_id, " + SqliteNormalizedTimestampExpr("enqueued_at")},
		{"review export completion", 7, "idx_reviews_export_completed", "ON reviews(" + SqliteNormalizedTimestampExpr("created_at")},
		{"search changes", 8, "idx_review_jobs_commit_id", "ON review_jobs(commit_id)"},
		{"cost aggregate", 9, "idx_review_jobs_cost", "ON review_jobs(repo_id, branch, CASE WHEN"},
		{"open failed reviews", 10, "idx_reviews_open_failed", "ON reviews(job_id) WHERE closed = 0 AND verdict_bool = 0"},
		{"CI panel run", 11, "idx_ci_panels_panel_run", "ON ci_pr_panels(panel_run_uuid)"},
		{"CI metrics export posted", 29, "idx_ci_panels_posted", ", id) WHERE posted_at IS NOT NULL"},
		{"branch list position", 12, "idx_review_jobs_branch_position", "branch, " + SqliteNormalizedTimestampExpr("enqueued_at") + " DESC, id DESC"},
		{"closed list position", 12, "idx_review_jobs_closed_position", "DESC, id DESC) WHERE review_closed = 1"},
		{"queue stats closed state", 13, "idx_review_jobs_queue_stats", "panel_role, review_closed)"},
		{"pending jobs", 14, "idx_review_jobs_sync_pending", "ON review_jobs(source_machine_id, id) WHERE status IN"},
		{"pending reviews", 14, "idx_reviews_sync_pending", "ON reviews(job_id) WHERE uuid IS NOT NULL"},
		{"pending experiment assignments", 28, "idx_experiment_assignments_sync_pending", "WHERE synced_at IS NULL"},
		{"dropped attempt cost", 30, "idx_review_jobs_cost", "attempt_dropped = 1"},
		{"response job", 31, "idx_responses_job_id", "ON responses(job_id)"},
		{"job patch", 31, "idx_review_jobs_patch_id", "ON review_jobs(patch_id)"},
		{"review verdict", 31, "idx_reviews_verdict_bool", "ON reviews(verdict_bool)"},
		{"cross-machine pending jobs", 32, "idx_review_jobs_sync_pending", "ON review_jobs(id)"},
		{"cross-machine pending comments", 32, "idx_responses_sync_pending", "ON responses(id)"},
		{"cross-machine pending assignments", 32, "idx_experiment_assignments_sync_pending", "ON experiment_assignments(assigned_at, review_unit_kind, review_unit_uuid, experiment_id)"},
	}
	slices.SortStableFunc(cases, func(a, b indexCase) int { return a.version - b.version })
	db := openUnmigratedDB(t)
	for len(cases) > 0 {
		version := cases[0].version
		end := 1
		for end < len(cases) && cases[end].version == version {
			end++
		}
		group := cases[:end]
		cases = cases[end:]
		if version == 31 {
			// Simulate a completed baseline with missing indexes.
			for _, tc := range group {
				_, err := db.ExecContext(t.Context(), "DROP INDEX IF EXISTS "+tc.index)
				require.NoError(t, err)
			}
		}
		migrations := SchemaMigrations[:version]
		var versions []int
		for _, migration := range migrations {
			versions = append(versions, migration.version)
		}
		for attempt := range 2 {
			if attempt == 1 {
				// Retry after creating the indexes but before recording the migration.
				_, err := db.ExecContext(t.Context(), `DELETE FROM schema_migrations WHERE version = ?`, version)
				require.NoError(t, err)
			}
			require.NoError(t, db.RunSchemaMigrations(t.Context(), migrations))
			assert.Equal(t, versions, appliedVersions(t, db))
			for _, tc := range group {
				t.Run(tc.name, func(t *testing.T) {
					var indexSQL string
					require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sql FROM sqlite_master
						WHERE type = 'index' AND name = ?`, tc.index).Scan(&indexSQL))
					assert.Contains(t, indexSQL, tc.fragment)
				})
			}
		}
	}
}

func TestQueueListPositionMigrationBackfill(t *testing.T) {
	t.Parallel()
	db := openDBAtVersion(t, 11)
	_, jobs := seedJobsBeforeSessionCLIMigration(t, db, "/tmp/migration-closed", 3)
	for _, job := range jobs {
		setStatus(t, db, job.ID, JobStatusDone)
	}
	_, err := db.ExecContext(t.Context(), `INSERT INTO reviews(job_id, agent, output, closed) VALUES (?, 'test', '', 1), (?, 'test', '', 0)`, jobs[0].ID, jobs[1].ID)
	require.NoError(t, err)
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations))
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
	db := openUnmigratedDB(t)
	migrationIndex := slices.IndexFunc(SchemaMigrations, func(m schemaMigration) bool { return m.version == 14 })
	require.NotEqual(t, -1, migrationIndex)
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations[:migrationIndex]))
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
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations))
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
	db := openDBAtVersion(t, 16)
	repo, existing := seedJobsBeforeSessionCLIMigration(t, db, "/synthetic/panel-upgrade", 1)
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations))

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
	db := openDBAtVersion(t, 24)
	exists, err := hasColumn(t.Context(), db, "review_jobs", "rubric_sha256")
	require.NoError(t, err)
	assert.False(t, exists)
	require.Equal(t, 25, SchemaMigrations[24].version)
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations[:25]))
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations[:25]))
	exists, err = hasColumn(t.Context(), db, "review_jobs", "rubric_sha256")
	require.NoError(t, err)
	assert.True(t, exists)
	assert.Equal(t, 25, appliedVersions(t, db)[24])
}

func TestKataPublicationMigration27(t *testing.T) {
	t.Parallel()
	db := openDBAtVersion(t, 26)
	for _, col := range []string{"kata_policy", "kata_issue_uid"} {
		exists, err := hasColumn(t.Context(), db, "reviews", col)
		require.NoError(t, err)
		assert.False(t, exists)
	}
	require.Equal(t, 27, SchemaMigrations[26].version)
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations[:27]))
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations[:27]))
	for _, col := range []string{"kata_policy", "kata_issue_uid"} {
		exists, err := hasColumn(t.Context(), db, "reviews", col)
		require.NoError(t, err)
		assert.True(t, exists)
	}
	assert.Equal(t, 27, appliedVersions(t, db)[26])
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
	db := openDBAtVersion(t, 20)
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
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations))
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
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations[:22]))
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
		path, err := NormalizeRepoPath(tc.path)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `INSERT INTO repos (root_path, name, identity) VALUES (?, 'repo', ?)`, path, tc.identity)
		require.NoError(t, err)
	}
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations))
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
	db := openDBAtVersion(t, 23)
	_, jobs := seedJobsBeforeSessionCLIMigration(t, db, "/synthetic/lookup-upgrade", 2)
	now := time.Now().UTC()
	for i, job := range jobs {
		var next any
		if i > 0 {
			next = FormatSQLiteTimestamp(now.Add(time.Duration(i) * 24 * time.Hour))
		}
		_, err := db.ExecContext(t.Context(), `INSERT INTO token_cost_lookups (job_id, started_at, session_id, misses, no_usage_session_id, next_check_at) VALUES (?, ?, ?, ?, ?, ?)`, job.ID, "start", "session", i+7, "session", next)
		require.NoError(t, err)
	}
	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations))
	for i, job := range jobs {
		var misses int
		var next string
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT misses, next_check_at FROM token_cost_lookups WHERE job_id = ?`, job.ID).Scan(&misses, &next))
		assert.Equal(t, i+7, misses)
		assert.False(t, ParseSQLiteTime(next).Before(now.Truncate(time.Second)))
		assert.False(t, ParseSQLiteTime(next).After(time.Now()))
	}
}

func TestSyncStateAndIndexesMigrationBackfill(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openDBAtVersion(t, 31)
	_, jobs := seedJobsBeforeSessionCLIMigration(t, db, "/synthetic/sync-v32", 4)
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	peerID := testUUID("v32-peer")

	// Mark jobs[2] and jobs[3] as already synced so jobs[2] models a pending
	// offline reopen and jobs[3] models a synced cross-machine reopen.
	_, err = db.ExecContext(t.Context(), `
		UPDATE review_jobs SET source_machine_id = ?, synced_at = '2026-06-01T10:01:00Z' WHERE id IN (?, ?)
	`, machineID, jobs[2].ID, jobs[3].ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		UPDATE review_jobs SET source_machine_id = ? WHERE id IN (?, ?)
	`, machineID, jobs[0].ID, jobs[1].ID)
	require.NoError(t, err)

	// Seed:
	// - jobs[0]: closed review -> must backfill
	// - jobs[1]: untouched open review (same machine, unsynced job) -> stays NULL
	// - jobs[2]: pending offline reopen (synced job, unsynced open review) -> must backfill
	// - jobs[3]: cross-machine reopen (updated_by_machine_id != source_machine_id) -> must backfill
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO reviews (job_id, agent, output, closed, uuid, updated_at, updated_by_machine_id, created_at, synced_at)
		VALUES
			(?, 'test', 'closed output', 1, ?, '2026-06-01T10:05:00.123456Z', ?, '2026-06-01 10:00:00', NULL),
			(?, 'test', 'open output', 0, ?, '2026-06-01T10:00:00.123456Z', ?, '2026-06-01 10:00:00', NULL),
			(?, 'test', 'reopened offline', 0, ?, '2026-06-01T10:06:00.123456Z', ?, '2026-06-01 10:00:00', NULL),
			(?, 'test', 'reopened by peer', 0, ?, '2026-06-01T10:07:00.123456Z', ?, '2026-06-01 10:00:00', '2026-06-01T10:07:01Z')
	`, jobs[0].ID, testUUID("v32-closed"), machineID,
		jobs[1].ID, testUUID("v32-open"), machineID,
		jobs[2].ID, testUUID("v32-pending-reopen"), machineID,
		jobs[3].ID, testUUID("v32-peer-reopen"), peerID)
	require.NoError(t, err)

	// Seed pre-upgrade pull cursors; v32 must clear them once so existing
	// databases replay and recover any previously skipped own-machine rows.
	for _, key := range []string{"last_job_cursor", "last_review_cursor", "last_response_id", "last_experiment_assignment_cursor"} {
		require.NoError(t, db.SetSyncState(key, "2026-06-01T10:00:00Z 42"))
	}

	// Seed a pre-upgrade locally-rebased foreign job (updated_at > synced_at
	// with a patch_id) and verify v32 backfills remapped_locally = 1 so the
	// one-time cursor reset replay does not revert the rebase.
	_, err = db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET source_machine_id = ?, patch_id = 'patch-pre-v32',
		    synced_at = '2026-06-01T10:00:00Z', updated_at = '2026-06-01T10:05:00Z'
		WHERE id = ?
	`, peerID, jobs[0].ID)
	require.NoError(t, err)

	require.NoError(t, db.RunSchemaMigrations(t.Context(), SchemaMigrations))
	// Rerunning the migration function must be safe and idempotent.
	require.NoError(t, migrateSyncStateAndIndexes(t.Context(), db))

	checkClose := func(jobID int64, wantAt string, wantBy *uuid.UUID, msg string) {
		t.Helper()
		var gotAt, gotBy sql.NullString
		require.NoError(t, db.QueryRowContext(t.Context(),
			`SELECT closed_updated_at, closed_updated_by_machine_id FROM reviews WHERE job_id = ?`, jobID,
		).Scan(&gotAt, &gotBy))
		if wantAt == "" {
			assert.False(gotAt.Valid, msg)
			assert.False(gotBy.Valid, msg)
			return
		}
		assert.True(gotAt.Valid, msg)
		assert.Equal(wantAt, gotAt.String, msg)
		assert.True(gotBy.Valid, msg)
		assert.Equal(wantBy.String(), gotBy.String, msg)
	}
	checkClose(jobs[0].ID, "2026-06-01T10:05:00.123456Z", &machineID, "closed review backfilled")
	checkClose(jobs[1].ID, "", nil, "untouched open review must not receive a synthetic close timestamp")
	checkClose(jobs[2].ID, "2026-06-01T10:06:00.123456Z", &machineID, "pending offline reopen backfilled")
	checkClose(jobs[3].ID, "2026-06-01T10:07:00.123456Z", &peerID, "cross-machine reopen backfilled")

	for _, key := range []string{"last_job_cursor", "last_review_cursor", "last_response_id", "last_experiment_assignment_cursor"} {
		val, err := db.GetSyncState(key)
		require.NoError(t, err)
		assert.Empty(val, "v32 must clear pull cursor %s for one-time replay", key)
	}

	var remappedForeign, remappedLocal int
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT remapped_locally FROM review_jobs WHERE id = ?`, jobs[0].ID,
	).Scan(&remappedForeign))
	assert.Equal(1, remappedForeign, "pre-upgrade rebased foreign job must preserve remapped_locally")
	require.NoError(t, db.QueryRowContext(t.Context(),
		`SELECT remapped_locally FROM review_jobs WHERE id = ?`, jobs[1].ID,
	).Scan(&remappedLocal))
	assert.Equal(0, remappedLocal)
}
