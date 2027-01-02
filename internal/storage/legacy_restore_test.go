package storage

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestRestoreLegacyHistoryAndImport(t *testing.T) {
	t.Parallel()
	for _, archived := range []bool{false, true} {
		t.Run(map[bool]string{false: "direct upgrade", true: "already archived"}[archived], func(t *testing.T) {
			env := setupJobEnv(t, t.TempDir(), "legacy-head")
			_, err := env.db.ExecContext(t.Context(), `DELETE FROM sync_state WHERE key = ?`, SyncStateHistoricalReviewsMigrated)
			require.NoError(t, err)
			legacy := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "prose", "  The write loses data.\nKeep the old file until rename.\n", 0, true)
			unknown := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "unknown", "Cannot infer a verdict from this historical text.", nil, false)
			convertible := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "convertible", legacyFindingsMarkdown, 0, false)
			if archived {
				archiveAsOlderRelease(t, env.db)
			}
			var seq int
			var name, path string
			require.NoError(t, env.db.QueryRowContext(t.Context(), "PRAGMA database_list").Scan(&seq, &name, &path))
			require.NoError(t, env.db.Close())
			db, err := Open(path)
			require.NoError(t, err)
			defer db.Close()
			review, err := db.GetReviewByJobIDWithFindingCounts(legacy.jobID)
			require.NoError(t, err)
			assert.True(t, review.Closed)
			assert.Equal(t, VerdictFail, review.Verdict())
			assert.Contains(t, review.Output, "Unstructured historical review")
			assert.Contains(t, review.Output, "  The write loses data.\nKeep the old file until rename.\n")
			assert.NotContains(t, review.Output, "No issues found")
			assert.Nil(t, review.Job.FindingCounts)
			u, err := db.GetReviewByJobID(unknown.jobID)
			require.NoError(t, err)
			assert.Equal(t, VerdictUnknown, u.Verdict())
			c, err := db.GetReviewByJobID(convertible.jobID)
			require.NoError(t, err)
			assert.NotContains(t, c.Output, "Unstructured historical review")
			require.NoError(t, db.RestoreLegacyReviews())
			records, err := db.UnresolvedLegacyReviews()
			require.NoError(t, err)
			var archiveID int64
			for _, record := range records {
				if record.JobID == legacy.jobID {
					archiveID = record.ID
				}
			}
			require.NotZero(t, archiveID)
			require.Error(t, db.ResolveLegacyReview(archiveID, jsontext.Value(`{"summary":"invalid"}`)))
			unchanged, err := db.GetReviewByJobID(legacy.jobID)
			require.NoError(t, err)
			assert.Equal(t, review.Output, unchanged.Output)
			raw := jsontext.Value(`{"schema_version":1,"summary":"Converted.","findings":[{"severity":"high","problem":"The write loses data.","fix":"Keep the old file until rename.","location":null}]}`)
			require.NoError(t, db.ResolveLegacyReview(archiveID, raw))
			converted, err := db.GetReviewByJobID(legacy.jobID)
			require.NoError(t, err)
			assert.Equal(t, review.ID, converted.ID)
			assert.Equal(t, review.UUID, converted.UUID)
			assert.True(t, converted.Closed)
			assert.Contains(t, converted.Output, "The write loses data.")
			require.ErrorIs(t, db.ResolveLegacyReview(archiveID, raw), ErrReviewNotLegacy)
			require.ErrorIs(t, db.MigrateReview(converted.ID, raw), ErrReviewNotLegacy)
		})
	}
}

func TestMigrateLegacySynthesisValidatesSources(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, t.TempDir(), "synthesis-head")
	jobID := seedLegacyPanel(t, env, "legacy-source-check")
	_, err := env.db.ExecContext(t.Context(), `INSERT INTO reviews (job_id, agent, output, verdict_bool, uuid) VALUES (?, 'test', ?, 0, ?)`, jobID, legacyFindingsMarkdown, testUUID("legacy-source-check"))
	require.NoError(t, err)
	require.NoError(t, env.db.MigrateLegacyReviews())
	require.NoError(t, env.db.RestoreLegacyReviews())
	review, err := env.db.GetReviewByJobID(jobID)
	require.NoError(t, err)
	invalid := jsontext.Value(`{"schema_version":1,"summary":"Converted.","findings":[{"severity":"high","problem":"The write loses data.","fix":"Keep the old file.","location":null,"sources":[3]}]}`)
	require.ErrorContains(t, env.db.MigrateReview(review.ID, invalid), "only 2 reviews")
	unchanged, err := env.db.GetReviewByJobID(jobID)
	require.NoError(t, err)
	assert.Equal(t, review.Output, unchanged.Output)
	valid := jsontext.Value(`{"schema_version":1,"summary":"Converted.","findings":[{"severity":"high","problem":"The write loses data.","fix":"Keep the old file.","location":null,"sources":[2]}]}`)
	require.NoError(t, env.db.MigrateReview(review.ID, valid))
	converted, err := env.db.GetReviewByJobID(jobID)
	require.NoError(t, err)
	assert.Contains(t, converted.Output, "Reported by:** test (design)")
}

func TestRestoreSynthesisKeepsExistingFindings(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, t.TempDir(), "synthesis-existing-json")
	jobID := seedLegacyPanel(t, env, "existing-json")
	raw := `{"schema_version":2,"summary":"Existing assessment.","verdict":"fail","findings":[{"severity":"high","problem":"The write loses data.","fix":"Keep the old file.","location":null,"sources":[2]}]}`
	_, err := env.db.ExecContext(t.Context(), `INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool, uuid) VALUES (?, 'test', 'Older rendered text without machine-readable attribution.', ?, 0, ?)`, jobID, raw, testUUID("existing-json-review"))
	require.NoError(t, err)
	require.NoError(t, env.db.MigrateLegacyReviews())
	require.NoError(t, env.db.RestoreLegacyReviews())
	review, err := env.db.GetReviewByJobID(jobID)
	require.NoError(t, err)
	assert.NotContains(t, review.Output, "Unstructured historical review")
	assert.Contains(t, review.Output, "The write loses data.")
	assert.Contains(t, review.Output, "Reported by:** test (design)")
	var stored string
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT structured_output FROM reviews WHERE job_id = ?`, jobID).Scan(&stored))
	// Adding source labels rewrites the document, so it is stored in the
	// current version; the finding itself is unchanged.
	assert.JSONEq(t, `{"schema_version":4,"summary":"Existing assessment.","verdict":"fail","findings":[{"severity":"high","kind":null,"topic":null,"confidence":null,"problem":"The write loses data.","fix":"Keep the old file.","file":null,"start_line":null,"end_line":null,"location":null,"sources":[2]}],"source_labels":["test (security)","test (design)"]}`, stored)
	assert.Equal(t, "Existing assessment.", review.StructuredOutput["summary"])
	assert.Equal(t, VerdictFail, review.Verdict())
}

func TestRestoreLegacyPageRollsBackAndResumes(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, t.TempDir(), "restore-rollback")
	first := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "first", "Historical prose.", nil, false)
	second := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "second", "Other historical prose.", nil, false)
	require.NoError(t, env.db.MigrateLegacyReviews())
	_, err := env.db.ExecContext(t.Context(), `CREATE TRIGGER fail_restore BEFORE INSERT ON reviews WHEN NEW.job_id = `+fmt.Sprint(second.jobID)+` BEGIN SELECT RAISE(ABORT, 'restore failed'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, env.db.RestoreLegacyReviews(), "restore failed")
	var count int
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT count(*) FROM reviews WHERE job_id IN (?, ?)`, first.jobID, second.jobID).Scan(&count))
	assert.Zero(t, count)
	_, err = env.db.ExecContext(t.Context(), `DROP TRIGGER fail_restore`)
	require.NoError(t, err)
	require.NoError(t, env.db.RestoreLegacyReviews())
	for _, jobID := range []int64{first.jobID, second.jobID} {
		_, err := env.db.GetReviewByJobID(jobID)
		require.NoError(t, err)
	}
}

func TestRestoreLegacyDirectUpgrade(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "reviews.db")
	schema, err := os.ReadFile("testdata/v0.56.0-schema.sql")
	require.NoError(t, err)
	setupOldSchemaDB(t, path, string(schema), `INSERT INTO repos (id, root_path, name) VALUES (1, '/example/repo', 'repo')`)
	rawDB, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	tx, err := rawDB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	const count = 205
	for i := 1; i <= count; i++ {
		output := fmt.Sprintf("Historical prose for review %d.", i)
		if i%2 == 0 {
			output = legacyFindingsMarkdown
		}
		_, err = tx.ExecContext(t.Context(), `INSERT INTO review_jobs (id, repo_id, git_ref, status, uuid) VALUES (?, 1, ?, 'done', ?)`, i, fmt.Sprintf("ref-%d", i), testUUID(fmt.Sprintf("job-%d", i)))
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), `INSERT INTO reviews (id, job_id, agent, prompt, output, closed, verdict_bool, uuid) VALUES (?, ?, 'test', '', ?, ?, 0, ?)`, i, i, output, i%2 == 1, testUUID(fmt.Sprintf("review-%d", i)))
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
	require.NoError(t, rawDB.Close())

	db, err := Open(path)
	require.NoError(t, err)
	defer db.Close()
	for i := 1; i <= count; i++ {
		review, err := db.GetReviewByJobID(int64(i))
		require.NoError(t, err)
		assert.Equal(t, i%2 == 1, review.Closed)
		assert.Equal(t, VerdictFail, review.Verdict())
		var raw string
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT structured_output FROM reviews WHERE job_id = ?`, i).Scan(&raw))
		doc, err := structuredreview.Decode(jsontext.Value(raw))
		require.NoError(t, err)
		if i%2 == 1 {
			require.NotNil(t, doc.Legacy)
			assert.Equal(t, fmt.Sprintf("Historical prose for review %d.", i), doc.Legacy.Markdown)
		} else {
			assert.Nil(t, doc.Legacy)
			assert.Contains(t, review.Output, "The write is not atomic.")
		}
	}
}

func TestRestoreAndResolveLegacyReviewsPreserveCloseMetadata(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, t.TempDir(), "legacy-close-meta")
	closerID := testUUID("legacy-closer-machine")
	editorID := testUUID("legacy-editor-machine")
	const (
		createdAt       = "2026-01-01 10:00:00"
		updatedAt       = "2026-01-01 11:00:00"
		closedUpdatedAt = "2026-01-01 12:34:56.789000+00:00"
	)

	// Case 1: Unstructured review restored by RestoreLegacyReviews retains
	// explicit close timestamp and writer from legacy_reviews.
	unstructured := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "unstructured-explicit", "Unstructured historical prose.", 0, true)
	_, err := env.db.ExecContext(t.Context(), `
		UPDATE reviews
		SET created_at = ?, updated_at = ?, updated_by_machine_id = ?,
		    closed_updated_at = ?, closed_updated_by_machine_id = ?
		WHERE job_id = ?`,
		createdAt, updatedAt, editorID, closedUpdatedAt, closerID, unstructured.jobID)
	require.NoError(t, err)

	// Case 2: Archived review with NULL close metadata (as from a pre-v32
	// archive) falls back to updated_at/updated_by_machine_id when closed and
	// created_at when open, both on RestoreLegacyReviews and ResolveLegacyReview.
	fallbackClosed := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "fallback-closed", "Another unstructured prose.", 0, true)
	_, err = env.db.ExecContext(t.Context(), `
		UPDATE reviews
		SET created_at = ?, updated_at = ?, updated_by_machine_id = ?,
		    closed_updated_at = NULL, closed_updated_by_machine_id = NULL
		WHERE job_id = ?`,
		createdAt, updatedAt, editorID, fallbackClosed.jobID)
	require.NoError(t, err)

	resolvedExplicit := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "resolve-explicit", "Needs manual conversion.", 0, true)
	_, err = env.db.ExecContext(t.Context(), `
		UPDATE reviews
		SET created_at = ?, updated_at = ?, updated_by_machine_id = ?,
		    closed_updated_at = ?, closed_updated_by_machine_id = ?
		WHERE job_id = ?`,
		createdAt, updatedAt, editorID, closedUpdatedAt, closerID, resolvedExplicit.jobID)
	require.NoError(t, err)

	resolvedOpenFallback := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "resolve-open-fallback", "Open manual conversion.", 0, false)
	_, err = env.db.ExecContext(t.Context(), `
		UPDATE reviews
		SET created_at = ?, updated_at = ?, updated_by_machine_id = ?,
		    closed_updated_at = NULL, closed_updated_by_machine_id = NULL
		WHERE job_id = ?`,
		createdAt, updatedAt, editorID, resolvedOpenFallback.jobID)
	require.NoError(t, err)

	require.NoError(t, env.db.MigrateLegacyReviews())

	// Import resolvedExplicit and resolvedOpenFallback directly through
	// ResolveLegacyReview while their active review rows are absent.
	var explicitArchiveID, openArchiveID int64
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT archive_id FROM legacy_reviews WHERE job_id = ?`, resolvedExplicit.jobID).Scan(&explicitArchiveID))
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT archive_id FROM legacy_reviews WHERE job_id = ?`, resolvedOpenFallback.jobID).Scan(&openArchiveID))
	convertedDoc := jsontext.Value(`{"schema_version":1,"summary":"Converted.","findings":[{"severity":"high","problem":"Bug.","fix":"Fix.","location":null}]}`)
	require.NoError(t, env.db.ResolveLegacyReview(explicitArchiveID, convertedDoc))
	require.NoError(t, env.db.ResolveLegacyReview(openArchiveID, convertedDoc))

	// Restore the remaining archived rows via RestoreLegacyReviews.
	require.NoError(t, env.db.RestoreLegacyReviews())

	assertCloseMeta := func(jobID int64, wantAt, wantBy string) {
		t.Helper()
		var gotAt, gotBy sql.NullString
		require.NoError(t, env.db.QueryRowContext(t.Context(),
			`SELECT closed_updated_at, closed_updated_by_machine_id FROM reviews WHERE job_id = ?`, jobID).
			Scan(&gotAt, &gotBy))
		assert.True(t, gotAt.Valid, "job %d closed_updated_at should be non-null", jobID)
		assert.Equal(t, wantAt, gotAt.String, "job %d closed_updated_at", jobID)
		assert.True(t, gotBy.Valid, "job %d closed_updated_by_machine_id should be non-null", jobID)
		assert.Equal(t, wantBy, gotBy.String, "job %d closed_updated_by_machine_id", jobID)
	}

	assertCloseMeta(unstructured.jobID, closedUpdatedAt, closerID.String())
	assertCloseMeta(fallbackClosed.jobID, updatedAt, editorID.String())
	assertCloseMeta(resolvedExplicit.jobID, closedUpdatedAt, closerID.String())
	assertCloseMeta(resolvedOpenFallback.jobID, createdAt, editorID.String())
}
