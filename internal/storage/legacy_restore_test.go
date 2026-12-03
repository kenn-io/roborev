package storage

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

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
			require.NoError(t, db.restoreLegacyReviews())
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

func TestLegacySyncCannotReplaceConvertedReview(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, t.TempDir(), "sync-head")
	setStatus(t, env.db, env.job.ID, JobStatusDone)
	incoming := PulledReview{
		JobEnqueuedAt: storedJobEnqueuedAt(t, env.db, env.job.ID), JobSourceMachineID: storedJobSourceMachineID(t, env.db, env.job.ID),
		UUID: testUUID("legacy-sync-document"), JobUUID: *env.job.UUID, Agent: "test", CreatedAt: time.Now(), UpdatedAt: time.Now(),
		StructuredOutput: jsontext.Value(`{"schema_version":0,"legacy":{"markdown":"The write loses data.","recorded_verdict":null}}`),
	}
	require.NoError(t, env.db.UpsertPulledReview(incoming))
	review, err := env.db.GetReviewByJobID(env.job.ID)
	require.NoError(t, err)
	assert.Equal(t, VerdictUnknown, review.Verdict())
	records, err := env.db.UnresolvedLegacyReviews()
	require.NoError(t, err)
	require.Len(t, records, 1)
	raw := jsontext.Value(`{"schema_version":1,"summary":"Converted.","findings":[]}`)
	require.NoError(t, env.db.ResolveLegacyReview(records[0].ID, raw))
	require.NoError(t, env.db.MarkReviewSynced(review.ID))
	incoming.UpdatedAt = incoming.UpdatedAt.Add(time.Hour)
	require.NoError(t, env.db.UpsertPulledReview(incoming))
	converted, err := env.db.GetReviewByJobID(env.job.ID)
	require.NoError(t, err)
	assert.Equal(t, "Converted.", converted.StructuredOutput["summary"])
	assert.Equal(t, review.ID, converted.ID)
}

func TestMigrateLegacySynthesisValidatesSources(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, t.TempDir(), "synthesis-head")
	jobID := seedLegacyPanel(t, env, "legacy-source-check")
	_, err := env.db.ExecContext(t.Context(), `INSERT INTO reviews (job_id, agent, output, verdict_bool, uuid) VALUES (?, 'test', ?, 0, ?)`, jobID, legacyFindingsMarkdown, testUUID("legacy-source-check"))
	require.NoError(t, err)
	require.NoError(t, env.db.migrateLegacyReviews())
	require.NoError(t, env.db.restoreLegacyReviews())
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
	require.NoError(t, env.db.migrateLegacyReviews())
	require.NoError(t, env.db.restoreLegacyReviews())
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
	require.NoError(t, env.db.migrateLegacyReviews())
	_, err := env.db.ExecContext(t.Context(), `CREATE TRIGGER fail_restore BEFORE INSERT ON reviews WHEN NEW.job_id = `+fmt.Sprint(second.jobID)+` BEGIN SELECT RAISE(ABORT, 'restore failed'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, env.db.restoreLegacyReviews(), "restore failed")
	var count int
	require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT count(*) FROM reviews WHERE job_id IN (?, ?)`, first.jobID, second.jobID).Scan(&count))
	assert.Zero(t, count)
	_, err = env.db.ExecContext(t.Context(), `DROP TRIGGER fail_restore`)
	require.NoError(t, err)
	require.NoError(t, env.db.restoreLegacyReviews())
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
