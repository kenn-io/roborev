package storage

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testenv"
)

func TestUpgradeStageKeepsSourceReadableAndPublishes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	testenv.CreateV071Database(t, path)
	needed, err := NeedsStagedUpgrade(t.Context(), path)
	require.NoError(t, err)
	require.True(t, needed)
	source, err := OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	defer source.Close()
	jobBefore, err := source.GetJobByID(7)
	require.NoError(t, err)
	assert.Equal(t, "Review it", jobBefore.Prompt)
	sourceID, err := source.GetDatabaseID()
	require.NoError(t, err)
	stage, err := StageUpgrade(t.Context(), path, source)
	require.NoError(t, err)
	defer stage.Abort()
	assert.NoError(t, source.QueryRowContext(t.Context(), `SELECT prompt FROM main.review_jobs WHERE id = 7`).Scan(new(string)))
	require.NoError(t, source.Close())
	require.NoError(t, CheckpointUpgradeSource(t.Context(), path))
	require.NoError(t, stage.Commit())
	upgraded, err := OpenReadOnly(path)
	require.NoError(t, err)
	defer upgraded.Close()
	upgradedID, err := upgraded.GetDatabaseID()
	require.NoError(t, err)
	assert.Equal(t, sourceID, upgradedID)
	job, err := upgraded.GetJobByID(7)
	require.NoError(t, err)
	assert.Equal(t, "Review it", job.Prompt)
	needed, err = NeedsStagedUpgrade(t.Context(), path)
	require.NoError(t, err)
	assert.False(t, needed)
}

func TestNeedsStagedUpgradeForPendingHistoricalReviews(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	testenv.CreateV071Database(t, path)
	db, err := Open(path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	needed, err := NeedsStagedUpgrade(t.Context(), path)
	require.NoError(t, err)
	assert.True(t, needed)
}

func TestNeedsStagedUpgradeForFutureSchema(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	testenv.CreateV071Database(t, path)
	db, err := Open(path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM sync_state WHERE key = ?; INSERT INTO schema_migrations (version, name, applied_at) VALUES (999, 'future', datetime('now'))`, SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	needed, err := NeedsStagedUpgrade(t.Context(), path)
	require.NoError(t, err)
	assert.False(t, needed)
	_, err = Open(path)
	assert.ErrorIs(t, err, ErrSchemaTooNew)
}

func TestUpgradeSourcePreservesFutureReview(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	testenv.CreateV071Database(t, path)
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `INSERT INTO legacy_reviews (id, job_id, agent, prompt, output, created_at, closed, structured_output, migration_error) VALUES (9, 9, 'test', 'prompt', 'archived output', datetime('now'), 0, '{"schema_version":999,"new_field":true}', 'pending')`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	source, err := OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	defer source.Close()
	var document string
	require.NoError(t, source.QueryRowContext(t.Context(), `SELECT structured_output FROM reviews WHERE job_id = 9`).Scan(&document))
	assert.JSONEq(t, `{"schema_version":999,"new_field":true}`, document)
	_, err = source.GetReviewByJobID(9)
	assert.Error(t, err)
}

func TestRemoveAbandonedUpgrades(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "reviews.db")
	for _, name := range []string{".reviews.db.tmp-123", ".reviews.db.tmp-123-wal", ".reviews.db.tmp-123-shm", "reviews.db", ".other.db.tmp-123"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}
	require.NoError(t, RemoveAbandonedUpgrades(path))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.Equal(t, ".other.db.tmp-123", entries[0].Name())
	assert.Equal(t, "reviews.db", entries[1].Name())
}

func TestUpgradeFingerprintDetectsSourceChanges(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o600))
	first, err := FingerprintUpgradeSource(path)
	require.NoError(t, err)
	unchanged, err := FingerprintUpgradeSource(path)
	require.NoError(t, err)
	assert.True(t, first.Equal(unchanged))
	require.NoError(t, os.WriteFile(path, []byte("changed original"), 0o600))
	changedMain, err := FingerprintUpgradeSource(path)
	require.NoError(t, err)
	assert.False(t, first.Equal(changedMain))
	require.NoError(t, os.WriteFile(path+"-wal", []byte("new transaction"), 0o600))
	changed, err := FingerprintUpgradeSource(path)
	require.NoError(t, err)
	assert.False(t, changedMain.Equal(changed))
}

func TestUpgradeSourceReadsLegacyHistory(t *testing.T) {
	t.Parallel()
	t.Run("v0.71", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "reviews.db")
		testenv.CreateV071Database(t, path)
		raw, err := sql.Open("sqlite", path)
		require.NoError(t, err)
		_, err = raw.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'queued' WHERE id = 9;
INSERT INTO legacy_reviews (id, job_id, agent, prompt, output, created_at, closed, verdict_bool, structured_output, migration_error) VALUES (9, 9, 'test', 'prompt', 'archived uniqueword', datetime('now'), 1, 0, '{"schema_version":4}', 'pending')`)
		require.NoError(t, err)
		require.NoError(t, raw.Close())
		db, err := OpenUpgradeSource(t.Context(), path)
		require.NoError(t, err)
		defer db.Close()
		jobs, err := db.ListJobs("", "", 10, 0)
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		queued, err := db.ListJobs("queued", "", 10, 0)
		require.NoError(t, err)
		require.Len(t, queued, 1)
		assert.EqualValues(t, 9, queued[0].ID)
		review, err := db.GetReviewByCommitSHA("abc123")
		require.NoError(t, err)
		assert.Contains(t, review.Output, "No issues found.")
		archived, err := db.GetReviewByJobID(9)
		require.NoError(t, err)
		assert.Contains(t, archived.Output, "archived uniqueword")
		assert.True(t, archived.Closed)
		require.NotNil(t, archived.VerdictBool)
		assert.Equal(t, 0, *archived.VerdictBool)
		stats, err := db.CountJobStats("", "")
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Done)
		repos, total, err := db.ListReposWithReviewCounts()
		require.NoError(t, err)
		assert.Len(t, repos, 2)
		assert.Equal(t, 2, total)
		branches, err := db.ListBranchesWithCounts([]string{"/example/project", "/other/project"})
		require.NoError(t, err)
		require.Len(t, branches.Branches, 1)
		assert.Equal(t, "(none)", branches.Branches[0].Name)
		assert.Equal(t, 2, branches.Branches[0].Count)
		t.Run("paging", func(t *testing.T) {
			for _, column := range []JobSortColumn{JobSortID, JobSortEnqueuedAt, JobSortRepo, JobSortVerdict, JobSortClosed, JobSortFindings} {
				for _, ascending := range []bool{false, true} {
					sort := WithSort(JobSort{Column: column, Ascending: ascending})
					all, err := db.ListJobs("", "", 0, 0, sort, WithFindingCounts())
					require.NoError(t, err)
					require.Len(t, all, 2)
					first, err := db.ListJobs("", "", 1, 0, sort, WithFindingCounts())
					require.NoError(t, err)
					require.Len(t, first, 1)
					last := first[0]
					second, err := db.ListJobs("", "", 1, 0, sort, WithFindingCounts(), WithSortAfter(JobSortPosition{Keys: last.SortKey, JobID: last.ID}))
					require.NoError(t, err)
					require.Len(t, second, 1)
					assert.Equal(t, all, append(first, second...), "sort %s ascending %t", column, ascending)
					offset, err := db.ListJobs("", "", 1, 1, sort, WithFindingCounts())
					require.NoError(t, err)
					assert.Equal(t, second, offset)
				}
			}
		})
	})
	t.Run("oldest", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "reviews.db")
		setupOldSchemaDB(t, path, legacyReviewJobSchema, legacyReviewJobSeed+`UPDATE reviews SET addressed=1; INSERT INTO responses (commit_id, responder, response) VALUES (1, 'dev', 'comment');`)
		db, err := OpenUpgradeSource(t.Context(), path)
		require.NoError(t, err)
		defer db.Close()
		jobs, err := db.ListJobs("", "", 10, 0, WithClosed(true))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		review, err := db.GetReviewByCommitSHA("abc123")
		require.NoError(t, err)
		assert.Contains(t, review.Output, "test output")
		assert.True(t, review.Closed)
		comments, err := db.GetAllCommentsForJob(1, 1, "")
		require.NoError(t, err)
		require.Len(t, comments, 1)
		assert.Equal(t, "comment", comments[0].Response)
	})
	t.Run("panel", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "reviews.db")
		testenv.CreateV071Database(t, path)
		raw, err := sql.Open("sqlite", path)
		require.NoError(t, err)
		_, err = raw.ExecContext(t.Context(), `UPDATE review_jobs SET panel_run_uuid='00000000-0000-4000-8000-000000000001', panel_role='synthesis' WHERE id=7;
INSERT INTO review_jobs (id,repo_id,git_ref,agent,status,panel_run_uuid,panel_role,panel_member_index) VALUES
(10,1,'abc123','test','done','00000000-0000-4000-8000-000000000001','member',0),
(11,1,'abc123','test','done','00000000-0000-4000-8000-000000000001','member',1);`)
		require.NoError(t, err)
		require.NoError(t, raw.Close())
		db, err := OpenUpgradeSource(t.Context(), path)
		require.NoError(t, err)
		defer db.Close()
		run := uuid.MustParse("00000000-0000-4000-8000-000000000001")
		jobs, err := db.ListJobs("", "", 10, 0, WithPanelRun(run))
		require.NoError(t, err)
		require.Len(t, jobs, 3)
		members, err := db.GetPanelMembers(run)
		require.NoError(t, err)
		require.Len(t, members, 2)
		assert.EqualValues(t, 10, members[0].ID)
		assert.EqualValues(t, 11, members[1].ID)
	})
}

func TestUpgradeSourceInfersLegacyJobTypes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	setupOldSchemaDB(t, path, legacyReviewJobSchema, legacyReviewJobSeed+`
		ALTER TABLE review_jobs ADD COLUMN diff_content TEXT;
		ALTER TABLE review_jobs ADD COLUMN source_machine_id TEXT;
		CREATE TABLE sync_state (key TEXT PRIMARY KEY, value TEXT);
		INSERT INTO sync_state VALUES ('machine_id', '00000000-0000-4000-8000-000000000001');
		INSERT INTO review_jobs (id, repo_id, commit_id, git_ref, status, prompt, diff_content, source_machine_id) VALUES
			(2, 1, NULL, 'dirty', 'done', 'dirty prompt', NULL, NULL),
			(3, 1, NULL, 'a..b', 'done', 'range prompt', NULL, NULL),
			(4, 1, NULL, 'task', 'done', 'task prompt', NULL, '00000000-0000-4000-8000-000000000002'),
			(5, 1, 1, 'abc123', 'done', 'diff prompt', '', NULL);
		INSERT INTO reviews (job_id, agent, prompt, output) VALUES (4, 'test', 'review prompt', 'output');`)
	source, err := OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	defer source.Close()
	for jobType, ids := range map[string][]int64{"review": {1}, "dirty": {5, 2}, "range": {3}, "task": {4}} {
		jobs, err := source.ListJobs("", "", 10, 0, WithJobType(jobType))
		require.NoError(t, err)
		var got []int64
		for _, job := range jobs {
			got = append(got, job.ID)
		}
		assert.Equal(t, ids, got, jobType)
	}
	job, err := source.GetJobByID(4)
	require.NoError(t, err)
	assert.Equal(t, "task prompt", job.Prompt)
	require.NoError(t, source.Close())
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `ALTER TABLE review_jobs ADD COLUMN job_type TEXT NOT NULL DEFAULT 'review'; UPDATE review_jobs SET job_type = 'range' WHERE id = 5`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	source, err = OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	defer source.Close()
	jobs, err := source.ListJobs("", "", 10, 0, WithJobType(JobTypeRange))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.EqualValues(t, 5, jobs[0].ID)
	assert.Equal(t, JobTypeRange, jobs[0].JobType)
}

func TestUpgradeSourcePreservesLegacyPrompts(t *testing.T) {
	t.Parallel()
	path, raw := openLegacyContentDB(t)
	repo := createRepo(t, raw, t.TempDir())
	_, err := raw.ExecContext(t.Context(), `INSERT OR REPLACE INTO sync_state (key, value) VALUES ('machine_id', '00000000-0000-4000-8000-000000000001')`)
	require.NoError(t, err)
	cases := []struct {
		id                                                         int
		status, jobPrompt, reviewPrompt, archivePrompt, want, diff string
	}{
		{1, "done", "", "review prompt", "", "review prompt", ""},
		{2, "done", "", "", "archive prompt", "archive prompt", ""},
		{3, "queued", "queued prompt", "", "old prompt", "queued prompt", "first diff"},
		{5, "done", "old prompt", "", "new prompt", "new prompt", ""},
	}
	for _, tc := range cases {
		_, err := raw.ExecContext(t.Context(), `INSERT INTO review_jobs (id, repo_id, git_ref, agent, status, prompt, diff_content) VALUES (?, ?, 'abc', 'test', ?, ?, ?)`, tc.id, repo.ID, tc.status, tc.jobPrompt, tc.diff)
		require.NoError(t, err)
		if tc.reviewPrompt != "" {
			_, err = raw.ExecContext(t.Context(), `INSERT INTO reviews (job_id, agent, prompt, output) VALUES (?, 'test', ?, 'output')`, tc.id, tc.reviewPrompt)
			require.NoError(t, err)
		}
		if tc.archivePrompt != "" {
			_, err = raw.ExecContext(t.Context(), `INSERT INTO legacy_reviews (job_id, agent, prompt, output, created_at, closed, migration_error) VALUES (?, 'test', ?, 'output', datetime('now'), 0, 'pending')`, tc.id, tc.archivePrompt)
			require.NoError(t, err)
		}
	}
	_, err = raw.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = '00000000-0000-4000-8000-000000000002' WHERE id = 5`)
	require.NoError(t, err)
	// A failed migration may leave stale and missing rows in this table.
	_, err = raw.ExecContext(t.Context(), `CREATE TABLE job_content (job_id INTEGER PRIMARY KEY, prompt BLOB, diff_content BLOB, patch BLOB)`)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `INSERT INTO job_content (job_id, prompt, diff_content) VALUES (3, zstd_compress('stale prompt'), zstd_compress('stale diff'))`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	source, err := OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	defer source.Close()
	for _, tc := range cases {
		job, err := source.GetJobByID(int64(tc.id))
		require.NoError(t, err)
		assert.Equal(t, tc.want, job.Prompt)
		diff, err := source.GetJobDiffContent(int64(tc.id))
		require.NoError(t, err)
		assert.Equal(t, tc.diff, diff)
	}
}
