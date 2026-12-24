package reports

import (
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestUpgradeConvertsMarkdownReviewsRoborevWroteAndArchivesTheRest(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, "/tmp/legacy-upgrade", "upgrade-head")
	findings := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "findings", legacyFindingsMarkdown, 0, true)
	clean := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "clean", legacyNoIssuesMarkdown, 1, false)
	marker := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "marker", "SEVERITY_THRESHOLD_MET", 1, false)
	rendered := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "rendered",
		"## Summary\n\nThe change adds a cache.\n\n**Agent assessment:** Fail\n\n## Findings\n\n### 1. Medium\n\n**Problem:** The cache is never invalidated.\n\n**Fix:** Invalidate on write.\n",
		0, false)
	prose := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "prose", legacyProseMarkdown, 0, false)

	require.NoError(t, env.db.MigrateLegacyReviews())

	t.Run("findings list becomes a document with every stated field", func(t *testing.T) {
		assert := assert.New(t)
		got := readStoredReview(t, env.db, findings.jobID)
		assert.Empty(got.output)
		assert.JSONEq(`{"schema_version":4,"summary":"The change adds a save routine.","findings":[
			{"severity":"high","kind":null,"topic":null,"confidence":null,"problem":"The write is not atomic.","fix":"Write to a temporary file and rename it.","file":null,"start_line":null,"end_line":null,"location":"store/save.go:88"},
			{"severity":"low","kind":null,"topic":null,"confidence":null,"problem":"The comment is stale.","fix":"Update the comment.","file":null,"start_line":null,"end_line":null,"location":"store/save.go:12"}]}`, got.document)
		assert.True(got.closed, "closed state is unchanged")
		assert.Equal(findings.createdAt, got.createdAt, "completion time is unchanged")
		require.NotNil(t, got.verdict)
		assert.False(*got.verdict, "verdict is unchanged")
		assert.Nil(got.synced, "the converted review is sent to the PostgreSQL mirror again")
		assert.NotEqual("2026-01-05T00:00:00Z", got.updatedAt, "updated_at records that the review changed")

		review, err := env.db.GetReviewByJobID(findings.jobID)
		require.NoError(t, err)
		assert.Equal(storagetest.TestUUID("legacy-findings"), *review.UUID, "review identity is unchanged")
		assert.Contains(review.Output, "The write is not atomic.")
	})

	t.Run("reviews without findings keep their pass verdict", func(t *testing.T) {
		for _, fixture := range []legacyFixture{clean, marker} {
			got := readStoredReview(t, env.db, fixture.jobID)
			doc, err := structuredreview.Decode(jsontext.Value(got.document))
			require.NoError(t, err)
			assert.Empty(t, doc.Findings)
			require.NotNil(t, got.verdict)
			assert.True(t, *got.verdict)
		}
		got := readStoredReview(t, env.db, clean.jobID)
		assert.JSONEq(t, `{"schema_version":4,"summary":"The change renames a helper.","findings":[]}`, got.document)
	})

	t.Run("rendered Markdown keeps the stated agent verdict", func(t *testing.T) {
		got := readStoredReview(t, env.db, rendered.jobID)
		assert.JSONEq(t, `{"schema_version":4,"summary":"The change adds a cache.","verdict":"fail","findings":[
			{"severity":"medium","kind":null,"topic":null,"confidence":null,"problem":"The cache is never invalidated.","fix":"Invalidate on write.","file":null,"start_line":null,"end_line":null,"location":null}]}`, got.document)
	})

	t.Run("prose stays archived with the refusal reason", func(t *testing.T) {
		_, err := env.db.GetReviewByJobID(prose.jobID)
		require.ErrorIs(t, err, storage.ErrLegacyReviewMigration)
		records, err := env.db.UnresolvedLegacyReviews()
		require.NoError(t, err)
		require.Len(t, records, 1)
		assert.Equal(t, prose.jobID, records[0].JobID)
		assert.Equal(t, legacyProseMarkdown, records[0].Output)
		assert.Contains(t, records[0].Reason, "automatic conversion refused (unrecognized_format)")
	})

	t.Run("originals stay archived and a second upgrade changes nothing", func(t *testing.T) {
		var archived int
		require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT count(*) FROM legacy_reviews WHERE resolved_at IS NOT NULL AND output != ''`).Scan(&archived))
		assert.Equal(t, 4, archived)
		before := readStoredReview(t, env.db, findings.jobID)
		require.NoError(t, env.db.MigrateLegacyReviews())
		assert.Equal(t, before, readStoredReview(t, env.db, findings.jobID))
		var rows int
		require.NoError(t, env.db.QueryRowContext(t.Context(), `SELECT count(*) FROM legacy_reviews`).Scan(&rows))
		assert.Equal(t, 5, rows)
	})

	t.Run("converted reviews are exported again", func(t *testing.T) {
		page, err := ExportReviews(env.db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
		require.NoError(t, err)
		require.Len(t, page.Reviews, 4, "the prose review stays out of the export")
		var contents []string
		for _, review := range page.Reviews {
			assert.Equal(t, "2026-01-05T00:00:00Z", review.CompletedAt)
			contents = append(contents, derefString(review.Content))
		}
		assert.Contains(t, strings.Join(contents, "\n"), "**Problem:** The write is not atomic.")
	})
}
