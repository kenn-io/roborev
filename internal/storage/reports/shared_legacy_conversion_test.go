package reports

import (
	"database/sql"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
)

const (
	legacyFindingsMarkdown = "## Review Findings\n\n" +
		"- **Severity**: High\n" +
		"- **Location**: store/save.go:88\n" +
		"- **Problem**: The write is not atomic.\n" +
		"- **Fix**: Write to a temporary file and rename it.\n" +
		"---\n" +
		"- **Severity**: Low\n" +
		"- **Location**: store/save.go:12\n" +
		"- **Problem**: The comment is stale.\n" +
		"- **Fix**: Update the comment.\n\n" +
		"## Summary\n\nThe change adds a save routine."
	legacyNoIssuesMarkdown = "No issues found.\n\nSummary: The change renames a helper."
	legacyProseMarkdown    = "The save routine looks risky because the write is not atomic. Consider a rename."
)

// legacyFixture is one Markdown-only review as databases held it before
// reviews were stored as JSON.
type legacyFixture struct {
	jobID     int64
	markdown  string
	verdict   any
	closed    bool
	createdAt string
}

// seedLegacyMarkdownReview stores a Markdown-only review on a new job, with an
// old created_at and updated_at so a test can tell what a conversion changed.
func seedLegacyMarkdownReview(t *testing.T, db *storage.DB, repoID int64, name, markdown string, verdict any, closed bool) legacyFixture {
	t.Helper()
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	tx := storagetest.BeginSeedTx(t, db)
	fixture := seedLegacyMarkdownReviewTx(t, db, tx, machineID, repoID, name, markdown, verdict, closed)
	require.NoError(t, tx.Commit())
	return fixture
}

func seedLegacyMarkdownReviewTx(t *testing.T, db *storage.DB, tx *sql.Tx, machineID uuid.UUID, repoID int64, name, markdown string, verdict any, closed bool) legacyFixture {
	t.Helper()
	job, err := db.InsertJobTx(t.Context(), tx, storage.EnqueueOpts{RepoID: repoID, GitRef: name, Agent: "test"}, uuid.New(), machineID, time.Now())
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done' WHERE id = ?`, job.ID)
	require.NoError(t, err)
	fixture := legacyFixture{jobID: job.ID, markdown: markdown, verdict: verdict, closed: closed, createdAt: "2026-01-05 00:00:00"}
	_, err = tx.ExecContext(t.Context(), `INSERT INTO reviews (job_id, agent, output, created_at, updated_at, closed, verdict_bool, uuid, synced_at)
 VALUES (?, 'test', ?, ?, ?, ?, ?, ?, '2026-01-06T00:00:00Z')`,
		job.ID, markdown, fixture.createdAt, "2026-01-05T00:00:00Z", closed, verdict, storagetest.TestUUID("legacy-"+name))
	require.NoError(t, err)
	return fixture
}

type storedLegacyReview struct {
	output, document, createdAt, updatedAt string
	closed                                 bool
	verdict                                *bool
	synced                                 *string
}

func readStoredReview(t *testing.T, db *storage.DB, jobID int64) storedLegacyReview {
	t.Helper()
	var got storedLegacyReview
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT output, COALESCE(structured_output, ''), created_at, updated_at, closed, verdict_bool, synced_at
 FROM reviews WHERE job_id = ?`, jobID).Scan(&got.output, &got.document, &got.createdAt, &got.updatedAt, &got.closed, &got.verdict, &got.synced))
	return got
}
