package storage

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const upgradeTestSchema = `
CREATE TABLE repos (id INTEGER PRIMARY KEY, root_path TEXT UNIQUE NOT NULL, name TEXT NOT NULL, created_at TEXT DEFAULT (datetime('now')));
CREATE TABLE commits (id INTEGER PRIMARY KEY, repo_id INTEGER NOT NULL, sha TEXT UNIQUE NOT NULL, author TEXT NOT NULL, subject TEXT NOT NULL, timestamp TEXT NOT NULL, created_at TEXT DEFAULT (datetime('now')));
CREATE TABLE review_jobs (id INTEGER PRIMARY KEY, repo_id INTEGER NOT NULL, commit_id INTEGER, git_ref TEXT NOT NULL, branch TEXT, session_id TEXT, agent TEXT NOT NULL DEFAULT 'codex', model TEXT, requested_model TEXT, requested_provider TEXT, reasoning TEXT NOT NULL DEFAULT 'thorough', status TEXT NOT NULL CHECK(status IN ('queued','running','done','failed','canceled','applied','rebased','skipped')) DEFAULT 'queued', enqueued_at TEXT NOT NULL DEFAULT (datetime('now')), started_at TEXT, finished_at TEXT, worker_id TEXT, error TEXT, prompt TEXT, retry_count INTEGER NOT NULL DEFAULT 0, diff_content TEXT, output_prefix TEXT, job_type TEXT NOT NULL DEFAULT 'review', review_type TEXT NOT NULL DEFAULT '', provider TEXT, skip_reason TEXT, source TEXT, panel_role TEXT);
CREATE TABLE reviews (id INTEGER PRIMARY KEY, job_id INTEGER UNIQUE NOT NULL, agent TEXT NOT NULL, prompt TEXT NOT NULL, output TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (datetime('now')), closed INTEGER NOT NULL DEFAULT 0, verdict_bool INTEGER, structured_output TEXT);
INSERT INTO repos (id, root_path, name) VALUES (1, '/example/project', 'project');
INSERT INTO commits (id, repo_id, sha, author, subject, timestamp) VALUES (2, 1, 'abc123', 'author', 'subject', '2025-01-01T00:00:00Z');
INSERT INTO review_jobs (id, repo_id, commit_id, git_ref, agent, status, prompt) VALUES (3, 1, 2, 'abc123', 'test', 'done', 'Review it');
INSERT INTO reviews (id, job_id, agent, prompt, output, closed, verdict_bool) VALUES (4, 3, 'test', 'Review it', 'No issues found.', 1, 0);`

func TestUpgradeStageKeepsSourceReadableAndPublishes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	raw, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)")
	require.NoError(t, err)
	defer raw.Close()
	_, err = raw.ExecContext(t.Context(), upgradeTestSchema)
	require.NoError(t, err)
	needed, err := NeedsStagedUpgrade(t.Context(), path)
	require.NoError(t, err)
	require.True(t, needed)
	source, err := OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	defer source.Close()
	sourceID, err := source.GetDatabaseID()
	require.NoError(t, err)
	stage, err := StageUpgrade(t.Context(), path, source)
	require.NoError(t, err)
	defer stage.Abort()
	assert.NoError(t, source.QueryRowContext(t.Context(), `SELECT prompt FROM main.review_jobs WHERE id = 3`).Scan(new(string)))
	require.NoError(t, source.Close())
	require.NoError(t, raw.Close())
	require.NoError(t, CheckpointUpgradeSource(t.Context(), path))
	require.NoError(t, stage.Commit())
	upgraded, err := Open(path)
	require.NoError(t, err)
	defer upgraded.Close()
	upgradedID, err := upgraded.GetDatabaseID()
	require.NoError(t, err)
	assert.Equal(t, sourceID, upgradedID)
	job, err := upgraded.GetJobByID(3)
	require.NoError(t, err)
	assert.Equal(t, "Review it", job.Prompt)
	needed, err = NeedsStagedUpgrade(t.Context(), path)
	require.NoError(t, err)
	assert.False(t, needed)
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
	require.NoError(t, os.WriteFile(path+"-wal", []byte("new transaction"), 0o600))
	changed, err := FingerprintUpgradeSource(path)
	require.NoError(t, err)
	assert.False(t, first.Equal(changed))
}

func TestUpgradeSourceReadsOldHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), upgradeTestSchema)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	db, err := OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	defer db.Close()
	jobs, err := db.ListJobs("", "", 10, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.EqualValues(t, 3, jobs[0].ID)
	review, err := db.GetReviewByCommitSHA("abc123")
	require.NoError(t, err)
	assert.Contains(t, review.Output, "No issues found.")
	stats, err := db.CountJobStats("", "")
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Done)
	_, err = db.ExecContext(t.Context(), `DELETE FROM review_jobs`)
	require.Error(t, err)
}

func TestUpgradeSourceReadsOldestSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	setupOldSchemaDB(t, path, legacyReviewJobSchema, legacyReviewJobSeed+`UPDATE reviews SET addressed=1; INSERT INTO responses (commit_id, responder, response) VALUES (1, 'dev', 'comment');`)
	db, err := OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	defer db.Close()
	jobs, err := db.ListJobs("", "", 10, 0, WithClosed(true))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.EqualValues(t, 1, jobs[0].ID)
	review, err := db.GetReviewByCommitSHA("abc123")
	require.NoError(t, err)
	assert.Contains(t, review.Output, "test output")
	assert.True(t, review.Closed)
	comments, err := db.GetAllCommentsForJob(1, 1, "")
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, "comment", comments[0].Response)
}

func TestUpgradeSourcePanelPaging(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.db")
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), upgradeTestSchema+`
 ALTER TABLE review_jobs ADD COLUMN panel_run_uuid TEXT;
 ALTER TABLE review_jobs ADD COLUMN panel_member_index INTEGER;
 UPDATE review_jobs SET panel_run_uuid='00000000-0000-4000-8000-000000000001', panel_role='synthesis' WHERE id=3;
 INSERT INTO review_jobs (id,repo_id,git_ref,agent,status,panel_run_uuid,panel_role,panel_member_index) VALUES
 (5,1,'abc123','test','done','00000000-0000-4000-8000-000000000001','member',0),
 (6,1,'abc123','test','done','00000000-0000-4000-8000-000000000001','member',1);`)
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
	assert.EqualValues(t, 5, members[0].ID)
	assert.EqualValues(t, 6, members[1].ID)
}
