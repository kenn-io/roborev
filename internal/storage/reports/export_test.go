package reports

import (
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/pgsync"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/client/generated"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestExportReviewsReportsSourceMachine(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	legacy := seedCompletedExportReview(t, db, repo.ID, "2222222222222222222222222222222222222222", "2026-06-29 00:00:01", false)
	// Older enqueue code could store an empty ID when machine ID lookup failed.
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = '' WHERE id = ?`, legacy.JobID)
	require.NoError(t, err)
	zeroSource := seedCompletedExportReview(t, db, repo.ID, "3333333333333333333333333333333333333333", "2026-06-29 00:00:02", false)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = ? WHERE id = ?`, uuid.Nil(), zeroSource.JobID)
	require.NoError(t, err)
	local := seedCompletedExportReview(t, db, repo.ID, "1111111111111111111111111111111111111111", "2026-06-29 00:00:03", false)
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	remoteID := storagetest.TestUUID("machine-a")
	now := time.Now().UTC().Truncate(time.Second)
	job := pgsync.PulledJob{UUID: storagetest.TestUUID("pulled-job"), RepoIdentity: repo.RootPath, GitRef: "HEAD", Agent: "test", JobType: storage.JobTypeReview, Status: string(storage.JobStatusDone), SourceMachineID: remoteID, EnqueuedAt: now, UpdatedAt: now}
	require.NoError(t, pgsync.UpsertPulledJob(db, job, repo.ID, nil))
	pulledID := storagetest.TestUUID("pulled-review")
	require.NoError(t, pgsync.UpsertPulledReview(db, pgsync.PulledReview{
		UUID: pulledID, JobUUID: job.UUID, JobEnqueuedAt: now, JobSourceMachineID: remoteID,
		Agent: "test", StructuredOutput: testutil.ReviewFixtureJSON("No issues found."), VerdictBool: new(true),
		UpdatedByMachineID: machineID, CreatedAt: now, UpdatedAt: now,
	}))
	for _, profile := range []ExportProfile{ExportProfileContent, ExportProfileMetadata} {
		t.Run(string(profile), func(t *testing.T) {
			page, err := ExportReviews(db, ExportReviewsOptions{Profile: profile})
			require.NoError(t, err)
			require.Len(t, page.Reviews, 4)
			byID := make(map[uuid.UUID]ExportReview)
			for _, review := range page.Reviews {
				byID[review.ReviewID] = review
				assert.Equal(t, machineID, review.ExportedByMachineID)
			}
			assert.Equal(t, uuid.Nil(), byID[*legacy.UUID].SourceMachineID)
			assert.Equal(t, uuid.Nil(), byID[*zeroSource.UUID].SourceMachineID)
			assert.Equal(t, machineID, byID[*local.UUID].SourceMachineID)
			assert.Equal(t, remoteID, byID[pulledID].SourceMachineID)
		})
	}
}

func TestExportReviewsOmitsUnknownOrigin(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	review := seedCompletedExportReview(t, db, repo.ID, "4444444444444444444444444444444444444444", "2026-06-29 00:00:01", false)
	for _, source := range []any{nil, "", uuid.Nil()} {
		_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET source_machine_id = ? WHERE id = ?`, source, review.JobID)
		require.NoError(t, err)
		page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileMetadata})
		require.NoError(t, err)
		require.Len(t, page.Reviews, 1)
		assert.Equal(t, uuid.Nil(), page.Reviews[0].SourceMachineID)
		raw, err := jsonv2.Marshal(page.Reviews[0])
		require.NoError(t, err)
		assert.NotContains(t, string(raw), `"source_machine_id"`)
		assert.Contains(t, string(raw), `"exported_by_machine_id"`)
	}
}

func TestExportReviewsPagesUseCompletedIndex(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	cursor := &exportCursor{CompletedAt: "2026-06-29 00:00:00", ReviewID: uuid.MustParse("00000000-0000-4000-8000-000000000001")}
	for _, tc := range []struct {
		name       string
		cursor     *exportCursor
		closedOnly bool
		repo       string
		access     string
	}{
		{"first", nil, false, "", "SCAN rv USING INDEX idx_reviews_export_completed"},
		{"cursor", cursor, false, "", "SEARCH rv USING INDEX idx_reviews_export_completed (<expr>>?)"},
		{"repo", cursor, false, "github.com/acme/widgets", "SEARCH rv USING INDEX idx_reviews_export_completed (<expr>>?)"},
		{"closed first", nil, true, "", "SCAN rv USING INDEX idx_reviews_export_completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, args := exportReviewRowsQuery(ExportReviewsOptions{Profile: ExportProfileMetadata, Limit: 500, ClosedOnly: tc.closedOnly, Repo: tc.repo}, tc.cursor, []int64{1, 2})
			plan := storagetest.QueryPlan(t, db, query, args...)
			assert := assert.New(t)
			assert.Contains(plan, tc.access)
			assert.Contains(plan, "SEARCH cp USING INDEX idx_ci_panels_panel_run (panel_run_uuid=?) LEFT-JOIN")
			assert.NotContains(plan, "USE TEMP B-TREE FOR ORDER BY")
		})
	}
}

func TestExportReviewsContentProfile(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	assert := assert.New(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	require.NoError(t, pgsync.SetRepoIdentity(db, repo.ID, "github.com/acme/widgets"))
	commit := storagetest.CreateCommit(t, db, repo.ID, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, commit.SHA)
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "codex", "SYSTEM PROMPT MUST NOT EXPORT", "No issues found."))
	_, err := db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET branch = 'main',
		    model = 'gpt-test',
		    enqueued_at = '2026-06-28T19:00:00-05:00',
		    token_usage = '{"input_tokens":123,"total_output_tokens":45,"cost_usd":0.67,"has_cost":true}',
		    started_at = '2026-06-29T00:00:00Z',
		    finished_at = '2026-06-29T00:00:02Z',
		    command_line = 'TOKEN MUST NOT EXPORT'
		WHERE id = ?`, job.ID)
	require.NoError(t, err)
	require.NoError(t, storage.SetJobContent(t.Context(), db, job.ID, storage.JobContentDiff, "RAW DIFF MUST NOT EXPORT"))
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET created_at = '2026-06-29 00:00:03' WHERE job_id = ?`, job.ID)
	require.NoError(t, err)

	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)

	got := page.Reviews[0]
	assert.Equal("done", got.Status)
	assert.Equal("pass", got.Verdict)
	assert.Equal("repo", got.Project)
	assert.Equal("github.com/acme/widgets", got.Repo)
	assert.Equal("main", derefString(got.Branch))
	assert.Equal(commit.SHA, derefString(got.CommitSHA))
	assert.Equal("codex", got.Agent)
	assert.Equal("gpt-test", derefString(got.Model))
	assert.Equal("2026-06-29T00:00:00Z", got.CreatedAt)
	assert.Equal(int64(123), derefInt64(got.Cost.TokensIn))
	assert.Equal(int64(45), derefInt64(got.Cost.TokensOut))
	assert.InDelta(0.67, derefFloat64(got.Cost.USD), 1e-9)
	assert.Contains(derefString(got.Content), "No issues found.")
	assert.Equal(int64(2000), derefInt64(got.DurationMS))
	assert.Equal("2026-06-29T00:00:03Z", got.CompletedAt)
	assert.Empty(got.Subagents)

	encoded, err := json.Marshal(page)
	require.NoError(t, err)
	body := string(encoded)
	assert.NotContains(body, "SYSTEM PROMPT MUST NOT EXPORT")
	assert.NotContains(body, "RAW DIFF MUST NOT EXPORT")
	assert.NotContains(body, "TOKEN MUST NOT EXPORT")
	assert.NotContains(body, "diff_content")
	assert.NotContains(body, "command_line")
	assert.NotContains(body, "prompt")
	assert.NotContains(body, "token_usage")
	assert.NotContains(body, "input_tokens")
	assert.NotContains(body, "total_output_tokens")
	assert.NotContains(body, "cost_usd")
	assert.NotContains(body, "has_cost")
}

func TestExportReviewsMetadataProfileOmitsContent(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	commit := storagetest.CreateCommit(t, db, repo.ID, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, commit.SHA)
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "codex", "prompt", "No issues found. SECRET_OUTPUT"))

	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileMetadata, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	assert.Nil(t, page.Reviews[0].Content)
	assert.Equal(t, "repo", page.Reviews[0].Repo)

	encoded, err := json.Marshal(page)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "SECRET_OUTPUT")
	assert.NotContains(t, string(encoded), filepath.Dir(repo.RootPath))
}

// exportTestStoredDocument is deliberately not in canonical form: keys are out
// of order, text is padded, and severity and verdict are upper case.
const exportTestStoredDocument = `{
  "findings": [
    {"location": "auth/login.go:42", "fix": " Redact the token. ", "problem": " The token is logged. ", "severity": "HIGH"},
    {"severity": "low", "problem": "Typo in a comment.", "fix": "Fix the spelling.", "location": null}
  ],
  "verdict": "FAIL",
  "summary": "  Two problems.  ",
  "schema_version": 2
}`

// exportTestCanonicalDocument is the stored version 2 document as export
// writes it: normalized and in the current version, with null for the version
// 3 fields a version 2 finding does not have.
const exportTestCanonicalDocument = `{"schema_version":3,"summary":"Two problems.","verdict":"fail","findings":[` +
	`{"severity":"high","kind":null,"topic":null,"confidence":null,"problem":"The token is logged.","fix":"Redact the token.","file":null,"start_line":null,"end_line":null,"location":"auth/login.go:42"},` +
	`{"severity":"low","kind":null,"topic":null,"confidence":null,"problem":"Typo in a comment.","fix":"Fix the spelling.","file":null,"start_line":null,"end_line":null,"location":null}]}`

func TestExportReviewsContentProfileExportsCanonicalDocument(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	assert := assert.New(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	review := seedCompletedExportReview(t, db, repo.ID, "1111111111111111111111111111111111111111", "2026-06-29 00:00:00", false)
	setExportReviewStructuredOutput(t, db, review.JobID, exportTestStoredDocument)

	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	got := page.Reviews[0]

	require.NotNil(t, got.Document)
	assert.Equal("Two problems.", got.Document.Summary)
	assert.Equal("fail", got.Document.Verdict)
	require.Len(t, got.Document.Findings, 2)
	assert.Equal(structuredreview.Finding{
		Severity: "high",
		Problem:  "The token is logged.",
		Fix:      "Redact the token.",
		Location: "auth/login.go:42",
	}, got.Document.Findings[0])

	encoded, err := json.Marshal(got.Document)
	require.NoError(t, err)
	assert.JSONEq(exportTestCanonicalDocument, string(encoded),
		"document is the normalized document, not the stored bytes, and an empty location stays null")

	wantDoc, err := structuredreview.Decode([]byte(exportTestStoredDocument))
	require.NoError(t, err)
	assert.Equal(wantDoc.Markdown(""), derefString(got.Content), "content stays the Markdown rendering of the same document")
}

func TestExportReviewsDocumentIsNullWithoutStoredDocumentOrInMetadataProfile(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	withDocument := seedCompletedExportReview(t, db, repo.ID, "1111111111111111111111111111111111111111", "2026-06-29 00:00:00", false)
	setExportReviewStructuredOutput(t, db, withDocument.JobID, exportTestStoredDocument)
	withoutDocument := seedCompletedExportReview(t, db, repo.ID, "2222222222222222222222222222222222222222", "2026-06-29 00:00:01", false)
	setExportReviewStructuredOutput(t, db, withoutDocument.JobID, nil)

	exportedDocuments := func(profile ExportProfile) []any {
		page, err := ExportReviews(db, ExportReviewsOptions{Profile: profile, Limit: 10})
		require.NoError(t, err)
		encoded, err := json.Marshal(page)
		require.NoError(t, err)
		var wire struct {
			Reviews []map[string]any `json:"reviews"`
		}
		require.NoError(t, json.Unmarshal(encoded, &wire))
		require.Len(t, wire.Reviews, 2)
		documents := make([]any, 0, len(wire.Reviews))
		for _, review := range wire.Reviews {
			require.Contains(t, review, "document", "the key is always present")
			documents = append(documents, review["document"])
		}
		return documents
	}

	content := exportedDocuments(ExportProfileContent)
	assert.IsType(t, map[string]any{}, content[0], "a stored document exports as a JSON object")
	assert.Nil(t, content[1], "a review without structured_output exports document: null")

	assert.Equal(t, []any{nil, nil}, exportedDocuments(ExportProfileMetadata),
		"the metadata profile never exports the document")
}

func TestExportReviewsExportsSubagentDocuments(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	assert := assert.New(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	panelRun := storagetest.TestUUID("panel-run-documents")
	member := seedPanelExportJob(t, db, repo.ID, panelRun, "member", "security", 0, "codex", "security", "2026-06-29 00:00:01", "- High — issue")
	setExportReviewStructuredOutput(t, db, member.JobID, exportTestStoredDocument)
	seedPanelExportJob(t, db, repo.ID, panelRun, "synthesis", "", 0, "codex", "", "2026-06-29 00:00:03", "- Medium — synthesized")

	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	synthesis := page.Reviews[0]
	require.Len(t, synthesis.Subagents, 1)

	subagent := synthesis.Subagents[0]
	require.NotNil(t, subagent.Document)
	encoded, err := json.Marshal(subagent.Document)
	require.NoError(t, err)
	assert.JSONEq(exportTestCanonicalDocument, string(encoded))
	assert.Equal(subagent.Document.Markdown(""), derefString(subagent.Content))

	// The synthesis review carries its own document, with the provenance the
	// member documents do not have.
	require.NotNil(t, synthesis.Document)
	assert.NotEqual(subagent.Document.Summary, synthesis.Document.Summary)
	assert.Equal([]string{"codex"}, synthesis.Document.SourceLabels)
	require.Len(t, synthesis.Document.Findings, 1)
	assert.Equal([]int{1}, synthesis.Document.Findings[0].Sources)

	metadata, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileMetadata, Limit: 10})
	require.NoError(t, err)
	require.Len(t, metadata.Reviews, 1)
	require.Len(t, metadata.Reviews[0].Subagents, 1)
	assert.Nil(metadata.Reviews[0].Document)
	assert.Nil(metadata.Reviews[0].Subagents[0].Document)
}

func TestExportReviewsRepoMatchesAcrossRemoteForms(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	const (
		name      = "github.com/acme/widgets"
		https     = "https://github.com/acme/widgets.git"
		ssh       = "git@github.com:acme/widgets.git"
		explicit  = "https://example.org/acme/widgets.git"
		otherUser = "alice@example.com:acme/widgets"
	)
	local := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "local"))
	localReview := seedCompletedExportReview(t, db, local.ID, fmt.Sprintf("%040x", 0), "2026-06-29 00:00:00", false)
	var ids []uuid.UUID
	for i, repo := range []struct{ identity, source string }{
		{ssh, "remote"},
		{https, ""},
		{explicit, "explicit"},
		{otherUser, "remote"},
	} {
		r, err := db.GetOrCreateRepo(t.TempDir(), repo.identity, repo.source)
		require.NoError(t, err)
		review := seedCompletedExportReview(t, db, r.ID, fmt.Sprintf("%040x", i+1), "2026-06-29 00:00:00", false)
		ids = append(ids, *review.UUID)
	}

	for _, tc := range []struct {
		filter, label string
		want          []uuid.UUID
	}{
		{local.Name, local.Name, []uuid.UUID{*localReview.UUID}},
		{local.RootPath, "", nil},
		{"widgets", "", nil},
		{name, name, ids[:2]},
		{ssh, name, ids[:2]},
		{explicit, explicit, ids[2:3]},
		{otherUser, otherUser, ids[3:4]},
		{"example.org/acme/widgets", "", nil},
	} {
		t.Run(tc.filter, func(t *testing.T) {
			page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileMetadata, Repo: tc.filter})
			require.NoError(t, err)
			var got []uuid.UUID
			for _, review := range page.Reviews {
				assert.Equal(t, tc.label, review.Repo)
				got = append(got, review.ReviewID)
			}
			assert.ElementsMatch(t, tc.want, got)
		})
	}
}

func TestExportReviewsFiltersAndOrdering(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	assert := assert.New(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	older := seedCompletedExportReview(t, db, repo.ID, "1111111111111111111111111111111111111111", "2026-06-28 23:59:59", false)
	includedA := seedCompletedExportReview(t, db, repo.ID, "2222222222222222222222222222222222222222", "2026-06-29 00:00:00", false)
	includedB := seedCompletedExportReview(t, db, repo.ID, "3333333333333333333333333333333333333333", "2026-06-29T00:00:00Z", true)
	dirty, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "dirty", DiffContent: "diff", Agent: "codex"})
	require.NoError(t, err)
	storagetest.ClaimJob(t, db, "w-dirty")
	require.NoError(t, testutil.CompleteReviewFixture(db, dirty.ID, "codex", "prompt", "No issues found."))
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET created_at = '2026-06-29 00:00:00' WHERE job_id = ?`, dirty.ID)
	require.NoError(t, err)
	dirtyReview, err := db.GetReviewByJobID(dirty.ID)
	require.NoError(t, err)
	unfinished := storagetest.EnqueueJob(t, db, repo.ID, storagetest.CreateCommit(t, db, repo.ID, "4444444444444444444444444444444444444444").ID, "4444444444444444444444444444444444444444")
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done', job_type = 'task' WHERE id = ?`, older.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'queued' WHERE id = ?`, unfinished.ID)
	require.NoError(t, err)
	for i, jobType := range []string{storage.JobTypeTask, storage.JobTypeInsights, storage.JobTypeFix, storage.JobTypeClassify} {
		excluded := seedCompletedExportReview(t, db, repo.ID, fmt.Sprintf("%040x", 50+i), "2026-06-29 00:00:00", false)
		_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET job_type = ? WHERE id = ?`, jobType, excluded.JobID)
		require.NoError(t, err)
	}
	empty := storagetest.EnqueueJob(t, db, repo.ID, storagetest.CreateCommit(t, db, repo.ID, "5555555555555555555555555555555555555555").ID, "5555555555555555555555555555555555555555")
	storagetest.ClaimJob(t, db, "w-empty")
	require.NoError(t, testutil.CompleteReviewFixture(db, empty.ID, "codex", "prompt", ""))
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET created_at = '2026-06-29 00:00:00' WHERE job_id = ?`, empty.ID)
	require.NoError(t, err)

	since := time.Date(2026, 6, 29, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
	page, err := ExportReviews(db, ExportReviewsOptions{
		Profile: ExportProfileContent,
		Since:   since,
		Until:   until,
		Limit:   10,
	})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 3)
	wantIDs := []uuid.UUID{*includedA.UUID, *includedB.UUID, *dirtyReview.UUID}
	slices.SortFunc(wantIDs, uuid.UUID.Compare)
	assert.Equal(wantIDs, []uuid.UUID{page.Reviews[0].ReviewID, page.Reviews[1].ReviewID, page.Reviews[2].ReviewID})

	closedOnly, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, ClosedOnly: true, Limit: 10})
	require.NoError(t, err)
	require.Len(t, closedOnly.Reviews, 1)
	assert.Equal(*includedB.UUID, closedOnly.Reviews[0].ReviewID)
}

func TestExportReviewsReportsClosedStateAndUpdatedAt(t *testing.T) {
	t.Parallel()
	for _, profile := range []ExportProfile{ExportProfileContent, ExportProfileMetadata} {
		t.Run(string(profile), func(t *testing.T) {
			db := testutil.OpenTestDB(t)
			assert := assert.New(t)

			repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
			review := seedCompletedExportReview(t, db, repo.ID, "1111111111111111111111111111111111111111", "2026-01-05 00:00:00", false)
			setExportReviewUpdatedAt(t, db, review.JobID, "2026-01-05T00:00:07-05:00")
			exportOne := func() ExportReview {
				page, err := ExportReviews(db, ExportReviewsOptions{Profile: profile, Limit: 10})
				require.NoError(t, err)
				require.Len(t, page.Reviews, 1)
				return page.Reviews[0]
			}

			open := exportOne()
			assert.False(open.Closed)
			assert.Equal("2026-01-05T05:00:07Z", open.UpdatedAt)

			require.NoError(t, db.MarkReviewClosedByJobID(review.JobID, true))
			closed := exportOne()
			assert.True(closed.Closed)
			assert.Equal(open.CompletedAt, closed.CompletedAt)
			openUpdated, err := time.Parse(time.RFC3339, open.UpdatedAt)
			require.NoError(t, err)
			closedUpdated, err := time.Parse(time.RFC3339, closed.UpdatedAt)
			require.NoError(t, err)
			assert.Greater(closedUpdated, openUpdated, "closing must advance updated_at")
			assert.Equal(time.UTC, closedUpdated.Location())

			require.NoError(t, db.MarkReviewClosedByJobID(review.JobID, false))
			assert.False(exportOne().Closed)
		})
	}
}

func TestExportReviewsUpdatedAtFallsBackToCompletedAt(t *testing.T) {
	t.Parallel()
	for name, updatedAt := range map[string]any{"null": nil, "empty": "", "blank": "  "} {
		t.Run(name, func(t *testing.T) {
			db := testutil.OpenTestDB(t)

			repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
			review := seedCompletedExportReview(t, db, repo.ID, "1111111111111111111111111111111111111111", "2026-01-05 00:00:00", false)
			setExportReviewUpdatedAt(t, db, review.JobID, updatedAt)

			matching, err := ExportReviews(db, ExportReviewsOptions{
				Profile:      ExportProfileMetadata,
				UpdatedSince: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
				Limit:        10,
			})
			require.NoError(t, err)
			require.Len(t, matching.Reviews, 1)
			assert.Equal(t, "2026-01-05T00:00:00Z", matching.Reviews[0].CompletedAt)
			assert.Equal(t, "2026-01-05T00:00:00Z", matching.Reviews[0].UpdatedAt)

			later, err := ExportReviews(db, ExportReviewsOptions{
				Profile:      ExportProfileMetadata,
				UpdatedSince: time.Date(2026, 1, 5, 0, 0, 1, 0, time.UTC),
				Limit:        10,
			})
			require.NoError(t, err)
			assert.Empty(t, later.Reviews)
		})
	}
}

func TestExportReviewsUpdatedSinceReturnsReviewClosedAfterBound(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	untouched := seedCompletedExportReview(t, db, repo.ID, "1111111111111111111111111111111111111111", "2026-01-05 00:00:00", false)
	setExportReviewUpdatedAt(t, db, untouched.JobID, "2026-01-05T00:00:00Z")
	closedLater := seedCompletedExportReview(t, db, repo.ID, "2222222222222222222222222222222222222222", "2026-01-06 00:00:00", false)
	setExportReviewUpdatedAt(t, db, closedLater.JobID, "2026-01-06T00:00:00Z")

	// Both reviews completed long before the bound. Only the close happens
	// after it.
	bound := time.Now().UTC().Add(-time.Minute)
	require.NoError(t, db.MarkReviewClosed(closedLater.ID, true))

	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileMetadata, UpdatedSince: bound, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	assert.Equal(t, *closedLater.UUID, page.Reviews[0].ReviewID)
	assert.True(t, page.Reviews[0].Closed)
	assert.Equal(t, "2026-01-06T00:00:00Z", page.Reviews[0].CompletedAt)
}

func TestExportReviewsUpdatedSinceIsInclusiveAndCombinesWithOtherFilters(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	assert := assert.New(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	bound := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	seed := func(sha, completedAt, updatedAt string, closed bool) uuid.UUID {
		review := seedCompletedExportReview(t, db, repo.ID, sha, completedAt, closed)
		setExportReviewUpdatedAt(t, db, review.JobID, updatedAt)
		return *review.UUID
	}
	seed("1111111111111111111111111111111111111111", "2026-01-05 00:00:00", "2026-03-01T11:59:59Z", true)
	atBound := seed("2222222222222222222222222222222222222222", "2026-01-06 00:00:00", "2026-03-01 12:00:00", true)
	// A local-offset timestamp that is before the bound only as text.
	offsetAfter := seed("3333333333333333333333333333333333333333", "2026-01-07 00:00:00", "2026-03-01T08:00:00-05:00", false)
	lateCompletion := seed("4444444444444444444444444444444444444444", "2026-02-10 00:00:00", "2026-03-02T00:00:00Z", true)

	exportIDs := func(opts ExportReviewsOptions) []uuid.UUID {
		opts.Profile = ExportProfileMetadata
		opts.UpdatedSince = bound
		opts.Limit = 10
		page, err := ExportReviews(db, opts)
		require.NoError(t, err)
		ids := make([]uuid.UUID, 0, len(page.Reviews))
		for _, review := range page.Reviews {
			ids = append(ids, review.ReviewID)
		}
		return ids
	}

	assert.Equal([]uuid.UUID{atBound, offsetAfter, lateCompletion}, exportIDs(ExportReviewsOptions{}),
		"filtered rows stay ordered by completed_at")
	assert.Equal([]uuid.UUID{atBound, lateCompletion}, exportIDs(ExportReviewsOptions{ClosedOnly: true}))
	assert.Equal([]uuid.UUID{offsetAfter, lateCompletion}, exportIDs(ExportReviewsOptions{
		Since: time.Date(2026, 1, 7, 0, 0, 0, 0, time.UTC),
	}))
	assert.Equal([]uuid.UUID{atBound, offsetAfter}, exportIDs(ExportReviewsOptions{
		Until: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}))
}

func TestExportReviewsCursorPaginationWithUpdatedSinceReturnsEachMatchOnce(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	bound := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	var want []uuid.UUID
	for i := range 9 {
		// Pairs share a completed_at second so the cursor tie-break on
		// review_id is exercised with the filter applied.
		completedAt := fmt.Sprintf("2026-01-05 00:00:%02d", i/2)
		review := seedCompletedExportReview(t, db, repo.ID, fmt.Sprintf("%040x", i+1), completedAt, false)
		updatedAt := "2026-01-05T00:00:00Z"
		if i%3 != 1 {
			updatedAt = fmt.Sprintf("2026-03-%02dT00:00:00Z", 28-i)
			want = append(want, *review.UUID)
		}
		setExportReviewUpdatedAt(t, db, review.JobID, updatedAt)
	}

	full, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileMetadata, UpdatedSince: bound, Limit: 100})
	require.NoError(t, err)
	fullIDs := make([]uuid.UUID, 0, len(full.Reviews))
	for _, review := range full.Reviews {
		fullIDs = append(fullIDs, review.ReviewID)
	}
	assert.ElementsMatch(t, want, fullIDs)

	var cursor string
	var pagedIDs []uuid.UUID
	for {
		page, err := ExportReviews(db, ExportReviewsOptions{
			Profile:      ExportProfileMetadata,
			UpdatedSince: bound,
			Cursor:       cursor,
			Limit:        2,
		})
		require.NoError(t, err)
		for _, review := range page.Reviews {
			pagedIDs = append(pagedIDs, review.ReviewID)
		}
		if page.NextCursor == nil || len(page.Reviews) == 0 {
			break
		}
		cursor = *page.NextCursor
	}
	assert.Equal(t, fullIDs, pagedIDs)
	assert.Len(t, uniqueValues(pagedIDs), len(want), "paged export must return every match exactly once")
}

func TestExportReviewsPagination(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	assert := assert.New(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	first := seedCompletedExportReview(t, db, repo.ID, "1111111111111111111111111111111111111111", "2026-06-29 00:00:00", false)
	second := seedCompletedExportReview(t, db, repo.ID, "2222222222222222222222222222222222222222", "2026-06-29 00:00:01", false)
	third := seedCompletedExportReview(t, db, repo.ID, "3333333333333333333333333333333333333333", "2026-06-29 00:00:02", false)

	page1, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 2})
	require.NoError(t, err)
	require.Len(t, page1.Reviews, 2)
	assert.True(page1.Truncated)
	require.NotNil(t, page1.NextCursor)
	assert.Equal([]uuid.UUID{*first.UUID, *second.UUID}, []uuid.UUID{page1.Reviews[0].ReviewID, page1.Reviews[1].ReviewID})

	page2, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Cursor: *page1.NextCursor, Limit: 2})
	require.NoError(t, err)
	require.Len(t, page2.Reviews, 1)
	assert.False(page2.Truncated)
	require.NotNil(t, page2.NextCursor)
	assert.Equal(*third.UUID, page2.Reviews[0].ReviewID)

	page3, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Cursor: *page2.NextCursor, Limit: 2})
	require.NoError(t, err)
	assert.Empty(page3.Reviews)
	assert.False(page3.Truncated)
	assert.Nil(page3.NextCursor)
}

func TestExportReviewsCursorPaginatesSameCompletedTimestampPileup(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	wantIDs := make([]uuid.UUID, 0, 5)
	for i := range 5 {
		review := seedCompletedExportReview(
			t, db, repo.ID, fmt.Sprintf("%040x", i+1),
			"2026-06-29 00:00:00", false,
		)
		wantIDs = append(wantIDs, *review.UUID)
	}
	slices.SortFunc(wantIDs, uuid.UUID.Compare)

	var cursor string
	var gotIDs []uuid.UUID
	for {
		page, err := ExportReviews(db, ExportReviewsOptions{
			Profile: ExportProfileContent,
			Cursor:  cursor,
			Limit:   2,
		})
		require.NoError(t, err)
		for _, review := range page.Reviews {
			gotIDs = append(gotIDs, review.ReviewID)
		}
		if page.NextCursor == nil || len(page.Reviews) == 0 {
			break
		}
		cursor = *page.NextCursor
	}

	assert.Equal(t, wantIDs, gotIDs)
	assert.Len(t, uniqueValues(gotIDs), len(gotIDs), "same-timestamp pagination must not duplicate reviews")
}

func TestExportReviewsDefaultLimitIsBounded(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	const timestamp = "2026-06-29 00:00:00"
	document := string(testutil.ReviewFixtureJSON("No issues found."))
	_, err := db.ExecContext(t.Context(), `
		WITH RECURSIVE sequence(n) AS (
			SELECT 1 UNION ALL SELECT n + 1 FROM sequence WHERE n < ?
		)
		INSERT INTO commits (repo_id, sha, author, subject, timestamp)
		SELECT ?, printf('%040x', n), 'Author', 'Subject', ? FROM sequence`, exportDefaultPageLimit+1, repo.ID, timestamp)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO review_jobs (repo_id, commit_id, git_ref, agent, status, job_type,
		                         uuid, enqueued_at, started_at, finished_at, updated_at)
		SELECT repo_id, id, sha, 'codex', 'done', 'review',
		       printf('00000000-0000-4000-8000-%012x', id), ?, ?, ?, ?
		FROM commits WHERE repo_id = ?`, timestamp, timestamp, timestamp, timestamp, repo.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool,
		                     uuid, created_at, updated_at, closed)
		SELECT j.id, 'codex', '', ?, 1,
		       printf('00000000-0000-4000-9000-%012x', j.id), ?, ?, 0
		FROM review_jobs j
		WHERE j.repo_id = ?`, document, timestamp, timestamp, repo.ID)
	require.NoError(t, err)

	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent})
	require.NoError(t, err)
	assert.Len(t, page.Reviews, exportDefaultPageLimit)
	assert.True(t, page.Truncated)
}

func TestExportReviewsEmptyPageUsesEmptyReviewsArray(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
	require.NoError(t, err)
	assert.NotNil(t, page.Reviews)

	encoded, err := json.Marshal(page)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"reviews":[]`)
	assert.NotContains(t, string(encoded), `"reviews":null`)
}

func TestExportReviewsRejectsInvalidCursorTimestamp(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	databaseID, err := db.GetDatabaseID()
	require.NoError(t, err)
	cursor := encodeExportCursorForTest(t, databaseID, "not-a-time", storagetest.TestUUID("r1"))

	_, err = ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Cursor: cursor, Limit: 10})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid export cursor timestamp")
}

func TestExportReviewsRejectsCorruptCursor(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	_, err := ExportReviews(db, ExportReviewsOptions{
		Profile: ExportProfileContent,
		Cursor:  "not base64",
		Limit:   10,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid export cursor")
}

func TestExportReviewsRejectsCursorFromDifferentDatabaseID(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	first := seedCompletedExportReview(t, db, repo.ID, "1111111111111111111111111111111111111111", "2026-06-29 00:00:00", false)
	cursor := encodeExportCursorForTest(t, storagetest.TestUUID("other-database"), formatExportTime(first.CreatedAt), *first.UUID)

	_, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileMetadata, Cursor: cursor, Limit: 10})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrExportCursorDatabaseMismatch)
	assert.Contains(t, err.Error(), "database reset")
}

func TestExportReviewsRejectsNoLongerResolvableCursor(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	databaseID, err := db.GetDatabaseID()
	require.NoError(t, err)
	cursor := encodeExportCursorForTest(t, databaseID, "2026-06-29T00:00:00Z", storagetest.TestUUID("missing-review"))

	_, err = ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileMetadata, Cursor: cursor, Limit: 10})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrExportCursorNotFound)
	assert.Contains(t, err.Error(), "no longer resolvable")
}

func TestExportReviewsPanelSubagents(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	check := assert.New(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	panelRun := storagetest.TestUUID("panel-run-1")
	memberA := seedPanelExportJob(t, db, repo.ID, panelRun, "member", "security", 0, "codex", "security", "2026-06-29 00:00:01", "- High — issue")
	memberB := seedPanelExportJob(t, db, repo.ID, panelRun, "member", "style", 1, "claude", "style", "2026-06-29 00:00:02", "No issues found.")
	synthesis := seedPanelExportJob(t, db, repo.ID, panelRun, "synthesis", "", 0, "codex", "", "2026-06-29 00:00:03", "- Medium — synthesized")
	_, err := db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET token_usage = '{"input_tokens":7,"total_output_tokens":9,"cost_usd":0.12,"has_cost":true}'
		WHERE id = ?`, memberA.JobID)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE review_jobs SET non_voting = 1 WHERE id = ?`, memberB.JobID)
	require.NoError(t, err)
	queuedMember, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:           repo.ID,
		GitRef:           "aaaa..dddd",
		Agent:            "codex",
		PanelRunUUID:     &panelRun,
		PanelRole:        storage.PanelRoleMember,
		PanelMemberName:  "queued",
		PanelMemberIndex: 2,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET job_type = 'range' WHERE id = ?`, queuedMember.ID)
	require.NoError(t, err)
	seedPanelMemberWithoutExportableReview(t, db, repo.ID, panelRun, "failed", 3, storage.JobStatusFailed)
	seedPanelMemberWithoutExportableReview(t, db, repo.ID, panelRun, "skipped", 4, storage.JobStatusSkipped)
	seedPanelMemberWithoutExportableReview(t, db, repo.ID, panelRun, "running", 5, storage.JobStatusRunning)
	emptyMember := seedPanelExportJob(t, db, repo.ID, panelRun, "member", "empty", 6, "codex", "", "2026-06-29 00:00:04", "")
	require.Nil(t, emptyMember.VerdictBool)

	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	got := page.Reviews[0]
	check.Equal(*synthesis.UUID, got.ReviewID)
	check.Equal("dddddddddddddddddddddddddddddddddddddddd", derefString(got.CommitSHA))
	check.Nil(got.PRNumber)
	check.Nil(got.PRURL)
	require.Len(t, got.Subagents, 2)
	check.Equal(*memberA.UUID, got.Subagents[0].ReviewID)
	check.Equal("security", got.Subagents[0].Name)
	check.Equal("fail", got.Subagents[0].Verdict)
	check.Equal("security", derefString(got.Subagents[0].ReviewType))
	check.Contains(derefString(got.Subagents[0].Content), "- High — issue")
	check.Equal(int64(7), derefInt64(got.Subagents[0].Cost.TokensIn))
	check.Equal(int64(9), derefInt64(got.Subagents[0].Cost.TokensOut))
	check.InDelta(0.12, derefFloat64(got.Subagents[0].Cost.USD), 1e-9)
	check.Equal(*memberB.UUID, got.Subagents[1].ReviewID)
	check.Equal("style", got.Subagents[1].Name)
	check.Equal("pass", got.Subagents[1].Verdict)

	metadata, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileMetadata, Limit: 10})
	require.NoError(t, err)
	require.Len(t, metadata.Reviews, 1)
	require.Len(t, metadata.Reviews[0].Subagents, 2)
	check.Nil(metadata.Reviews[0].Content)
	check.Nil(metadata.Reviews[0].Subagents[0].Content)
	for _, profile := range []struct {
		name string
		page ExportReviewsPage
	}{
		{"content", page},
		{"metadata", metadata},
	} {
		t.Run(profile.name, func(t *testing.T) {
			encoded, err := jsonv2.Marshal(profile.page.Reviews[0].Subagents)
			require.NoError(t, err)
			var members []map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(encoded, &members))
			require.Len(t, members, 2)
			require.Contains(t, members[0], "non_voting")
			assert.JSONEq(t, `false`, string(members[0]["non_voting"]))
			require.Contains(t, members[1], "non_voting")
			assert.JSONEq(t, `true`, string(members[1]["non_voting"]))
		})
	}
}

// assignExperiment enrolls one review unit in the named experiment.
func assignExperiment(t *testing.T, db *storage.DB, kind string, unit uuid.UUID, id string) {
	t.Helper()
	require.NoError(t, storage.InsertExperimentAssignmentTx(t.Context(), db, kind, unit, &storage.ExperimentAssignmentInput{
		ExperimentID: id, DefinitionHash: "hash", DefinitionJSON: "{}", Arm: "experiment",
		SubjectHash: "subject", EffectiveConfigHash: "config", EffectiveConfigJSON: "{}",
	}, storagetest.TestUUID("machine"), time.Now()))
}

func experimentIDs(assignments []storage.ExperimentAssignment) []string {
	ids := []string{}
	for _, assignment := range assignments {
		ids = append(ids, assignment.ID)
	}
	return ids
}

func TestExportReviewsMatchesSubagentsAndExperimentsToEachReview(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	first, second, empty := storagetest.TestUUID("run-first"), storagetest.TestUUID("run-second"), storagetest.TestUUID("run-empty")
	seedPanelExportJob(t, db, repo.ID, first, "member", "first-b", 1, "codex", "", "2026-06-29 00:00:01", "No issues found.")
	seedPanelExportJob(t, db, repo.ID, second, "member", "second-a", 0, "codex", "", "2026-06-29 00:00:01", "No issues found.")
	seedPanelExportJob(t, db, repo.ID, first, "member", "first-a", 0, "codex", "", "2026-06-29 00:00:01", "No issues found.")
	seedPanelExportJob(t, db, repo.ID, first, "synthesis", "", 0, "codex", "", "2026-06-29 00:00:02", "No issues found.")
	seedPanelExportJob(t, db, repo.ID, second, "synthesis", "", 0, "codex", "", "2026-06-29 00:00:03", "No issues found.")
	seedPanelExportJob(t, db, repo.ID, empty, "synthesis", "", 0, "codex", "", "2026-06-29 00:00:04", "No issues found.")
	single := seedCompletedExportReview(t, db, repo.ID, "abcdef1", "2026-06-29 00:00:05", false)
	seedCompletedExportReview(t, db, repo.ID, "abcdef2", "2026-06-29 00:00:06", false)
	job, err := db.GetJobByID(single.JobID)
	require.NoError(t, err)
	assignExperiment(t, db, storage.ReviewUnitPanel, first, "first-exp")
	assignExperiment(t, db, storage.ReviewUnitPanel, second, "second-exp")
	assignExperiment(t, db, storage.ReviewUnitJob, *job.UUID, "single-exp")

	// Every page, truncated or not, must release its connection before it
	// reads anything else.
	db.SetMaxOpenConns(1)
	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 3})
	require.NoError(t, err)
	require.True(t, page.Truncated)
	rest, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 3, Cursor: *page.NextCursor})
	require.NoError(t, err)
	require.False(t, rest.Truncated)
	members, ids := [][]string{}, [][]string{}
	for _, review := range slices.Concat(page.Reviews, rest.Reviews) {
		require.NotNil(t, review.Subagents)
		names := []string{}
		for _, subagent := range review.Subagents {
			names = append(names, subagent.Name)
		}
		members = append(members, names)
		ids = append(ids, experimentIDs(review.Experiments))
	}
	assert.Equal(t, [][]string{{"first-a", "first-b"}, {"second-a"}, {}, {}, {}}, members)
	assert.Equal(t, [][]string{{"first-exp"}, {"second-exp"}, {}, {"single-exp"}, {}}, ids)
}

func FuzzExportSubagentNonVoting(f *testing.F) {
	f.Add("security", false)
	f.Add("advisory", true)
	f.Add("", false)
	f.Add("quote\"\\\n世界", true)
	f.Fuzz(func(t *testing.T, name string, nonVoting bool) {
		// JSON v2 rejects invalid UTF-8; member names must be valid JSON strings.
		if !utf8.ValidString(name) {
			t.Skip()
		}
		db := testutil.OpenTestDB(t)
		repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
		panelRun := storagetest.TestUUID("fuzz-panel")
		member := seedPanelExportJob(t, db, repo.ID, panelRun, "member", name, 0, "codex", "", "2026-06-29 00:00:01", "No issues found.")
		_, err := db.Exec(`UPDATE review_jobs SET non_voting = ? WHERE id = ?`, nonVoting, member.JobID)
		require.NoError(t, err)
		subagents, err := exportSubagents(t.Context(), db, []uuid.UUID{panelRun}, ExportProfileMetadata)
		require.NoError(t, err)
		require.Len(t, subagents[panelRun], 1)
		encoded, err := jsonv2.Marshal(subagents[panelRun][0])
		require.NoError(t, err)
		var wire struct {
			Name      string `json:"name"`
			NonVoting *bool  `json:"non_voting"`
		}
		require.NoError(t, jsonv2.Unmarshal(encoded, &wire))
		require.NotNil(t, wire.NonVoting, "non_voting must be explicit, including false")
		assert.Equal(t, nonVoting, *wire.NonVoting)
		if name == "" {
			name = "codex"
		}
		assert.Equal(t, name, wire.Name)
	})
}

func TestExportReviewsSingleCommitPanelCommitSHA(t *testing.T) {
	t.Parallel()
	sha := "cccccccccccccccccccccccccccccccccccccccc"
	for _, tc := range []struct{ name, gitRef, want string }{
		{"single commit", sha, sha},
		{"uncommitted changes", "dirty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testutil.OpenTestDB(t)
			repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
			commit := storagetest.CreateCommit(t, db, repo.ID, sha)
			_, synthesis, err := db.EnqueuePanelRun(
				[]storage.EnqueueOpts{{RepoID: repo.ID, CommitID: commit.ID, GitRef: tc.gitRef, Agent: "test"}},
				storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: tc.gitRef, Agent: "test", PanelRunUUID: new(storagetest.TestUUID("single-commit-panel"))},
			)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET claim_blocked = 0 WHERE id = ?`, synthesis.ID)
			require.NoError(t, err)
			markExportJobRunning(t, db, synthesis.ID)
			require.NoError(t, testutil.CompleteReviewFixture(db, synthesis.ID, "test", "prompt", "No issues found."))

			for _, profile := range []ExportProfile{ExportProfileContent, ExportProfileMetadata} {
				page, err := ExportReviews(db, ExportReviewsOptions{Profile: profile, Limit: 10})
				require.NoError(t, err)
				require.Len(t, page.Reviews, 1)
				assert.Equal(t, tc.want, derefString(page.Reviews[0].CommitSHA), profile)
			}
		})
	}
}

func TestExportReviewsSynthesisWithoutMembersUsesEmptySubagentsArray(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	synthesis := seedPanelExportJob(t, db, repo.ID, storagetest.TestUUID("panel-run-empty"), "synthesis", "", 0, "codex", "", "2026-06-29 00:00:03", "No issues found.")

	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	assert.Equal(t, *synthesis.UUID, page.Reviews[0].ReviewID)
	assert.NotNil(t, page.Reviews[0].Subagents)

	encoded, err := json.Marshal(page)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"subagents":[]`)
	assert.NotContains(t, string(encoded), `"subagents":null`)
}

func TestExportReviewsCISynthesisFields(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	panelRun := storagetest.TestUUID("ci-panel-run")
	synthesis := seedPanelExportJob(t, db, repo.ID, panelRun, "synthesis", "", 0, "codex", "", "2026-06-29 00:00:03", "- Medium — synthesized")
	_, err := db.ExecContext(t.Context(), `
		UPDATE review_jobs
		SET ci_base_branch = 'main',
		    git_ref = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa..bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'
		WHERE id = ?`, synthesis.JobID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO ci_pr_panels (github_repo, pr_number, head_sha, panel_run_uuid, synthesis_job_id)
		VALUES ('acme/widgets', 42, 'cccccccccccccccccccccccccccccccccccccccc', ?, ?)`,
		panelRun, synthesis.JobID)
	require.NoError(t, err)

	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	got := page.Reviews[0]
	assert.Equal(t, "main", derefString(got.Branch))
	assert.Equal(t, "cccccccccccccccccccccccccccccccccccccccc", derefString(got.CommitSHA))
	assert.Equal(t, int64(42), derefInt64(got.PRNumber))
	assert.Equal(t, "https://github.com/acme/widgets/pull/42", derefString(got.PRURL))
}

func TestExportReviewsLinksPullRequestToItsServer(t *testing.T) {
	t.Parallel()
	const public = "https://github.com/acme/widgets/pull/42"
	for _, tt := range []struct{ name, identity, want string }{
		{"public HTTPS", "https://github.com/acme/widgets.git", public},
		{"enterprise HTTPS", "https://github.example.com/acme/widgets.git", "https://github.example.com/acme/widgets/pull/42"},
		{"enterprise HTTPS port", "https://github.example.com:8443/Acme/Widgets.git", "https://github.example.com:8443/acme/widgets/pull/42"},
		{"enterprise HTTPS without a domain", "https://github/acme/widgets.git", "https://github/acme/widgets/pull/42"},
		{"enterprise SSH", "git@github.example.com:acme/widgets.git", "https://github.example.com/acme/widgets/pull/42"},
		{"enterprise SSH without a user", "github.example.com:acme/widgets.git", "https://github.example.com/acme/widgets/pull/42"},
		{"enterprise SSH port", "ssh://git@github.example.com:2222/acme/widgets.git", "https://github.example.com/acme/widgets/pull/42"},
		{"SSH alias", "git@github-work:acme/widgets.git", public},
		{"GitHub SSH over HTTPS port", "ssh://git@ssh.github.com:443/acme/widgets.git", public},
		{"another repository", "https://gitlab.example.com/mirror/widgets.git", public},
		{"no remote", "local:///widgets", public},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			db := testutil.OpenTestDB(t)
			repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
			require.NoError(t, pgsync.SetRepoIdentity(db, repo.ID, tt.identity))
			panelRun := storagetest.TestUUID("pr-url-run")
			synthesis := seedPanelExportJob(t, db, repo.ID, panelRun, "synthesis", "", 0, "codex", "", "2026-06-29 00:00:03", "- Medium — synthesized")
			_, err := db.ExecContext(t.Context(), `
				INSERT INTO ci_pr_panels (github_repo, pr_number, head_sha, panel_run_uuid, synthesis_job_id)
				VALUES ('acme/widgets', 42, 'cccccccccccccccccccccccccccccccccccccccc', ?, ?)`,
				panelRun, synthesis.JobID)
			require.NoError(t, err)

			page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})

			require.NoError(t, err)
			require.Len(t, page.Reviews, 1)
			assert.Equal(t, tt.want, derefString(page.Reviews[0].PRURL))

			_, err = db.ExecContext(t.Context(), `UPDATE repos SET identity_source = 'explicit' WHERE id = ?`, repo.ID)
			require.NoError(t, err)
			page, err = ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
			require.NoError(t, err)
			require.Len(t, page.Reviews, 1)
			assert.Equal(t, public, derefString(page.Reviews[0].PRURL), "a hand-written identity names no server")
		})
	}
}

func TestExportReviewsPreservesLargeContent(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	commit := storagetest.CreateCommit(t, db, repo.ID, "cccccccccccccccccccccccccccccccccccccccc")
	job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, commit.SHA)
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, db.CompleteJobResult(
		job.ID, "codex", storage.ReviewCompletion{
			StructuredOutput: testutil.ReviewFixtureJSON(strings.Repeat("x", (1<<20)+100)),
			Output:           strings.Repeat("x", (1<<20)+100),
			Verdict:          storage.VerdictFail,
		}))

	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	require.NotNil(t, page.Reviews[0].Content)
	assert.Contains(t, *page.Reviews[0].Content, strings.Repeat("x", (1<<20)+100))
}

func TestOpenBackfillsVerdictBoolForExport(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	db, err := storage.Open(dbPath)
	require.NoError(t, err)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	commit := storagetest.CreateCommit(t, db, repo.ID, "dddddddddddddddddddddddddddddddddddddddd")
	job := storagetest.EnqueueJob(t, db, repo.ID, commit.ID, commit.SHA)
	storagetest.ClaimJob(t, db, "w1")
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "codex", "prompt", "No issues found."))
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET verdict_bool = NULL WHERE job_id = ?`, job.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM sync_state WHERE key = ?`, storage.SyncStateHistoricalReviewsMigrated)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	reopened, err := storage.Open(dbPath)
	require.NoError(t, err)
	defer reopened.Close()

	page, err := ExportReviews(reopened, ExportReviewsOptions{Profile: ExportProfileMetadata, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	assert.Equal(t, "pass", page.Reviews[0].Verdict)
}

func seedCompletedExportReview(t *testing.T, db *storage.DB, repoID int64, sha, completedAt string, closed bool) *storage.Review {
	t.Helper()
	commit := storagetest.CreateCommit(t, db, repoID, sha)
	job := storagetest.EnqueueJob(t, db, repoID, commit.ID, sha)
	markExportJobRunning(t, db, job.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "codex", "prompt", "No issues found."))
	_, err := db.ExecContext(t.Context(), `UPDATE reviews SET uuid = ?, created_at = ?, closed = ? WHERE job_id = ?`, storagetest.TestUUID("review-"+sha), completedAt, boolInt(closed), job.ID)
	require.NoError(t, err)
	review, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	return review
}

// setExportReviewStructuredOutput overwrites the stored document bytes so a
// test controls exactly what is in the column. A nil value stores NULL.
func setExportReviewStructuredOutput(t *testing.T, db *storage.DB, jobID int64, document any) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE reviews SET structured_output = ? WHERE job_id = ?`, document, jobID)
	require.NoError(t, err)
}

// setExportReviewUpdatedAt overwrites a review's updated_at. A nil value
// stores NULL, matching rows written before the column existed.
func setExportReviewUpdatedAt(t *testing.T, db *storage.DB, jobID int64, updatedAt any) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE reviews SET updated_at = ? WHERE job_id = ?`, updatedAt, jobID)
	require.NoError(t, err)
}

func seedPanelMemberWithoutExportableReview(t *testing.T, db *storage.DB, repoID int64, panelRun uuid.UUID, memberName string, memberIndex int, status storage.JobStatus) {
	t.Helper()
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:           repoID,
		GitRef:           "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa..dddddddddddddddddddddddddddddddddddddddd",
		Agent:            "codex",
		PanelRunUUID:     &panelRun,
		PanelRole:        storage.PanelRoleMember,
		PanelMemberName:  memberName,
		PanelMemberIndex: memberIndex,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET job_type = 'range', status = ? WHERE id = ?`, status, job.ID)
	require.NoError(t, err)
}

func seedPanelExportJob(
	t *testing.T,
	db *storage.DB,
	repoID int64,
	panelRun uuid.UUID,
	role string,
	memberName string,
	memberIndex int,
	agentName string,
	reviewType string,
	completedAt string,
	output string,
) *storage.Review {
	t.Helper()
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:           repoID,
		GitRef:           "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa..dddddddddddddddddddddddddddddddddddddddd",
		Agent:            agentName,
		ReviewType:       reviewType,
		PanelRunUUID:     &panelRun,
		PanelRole:        role,
		PanelMemberName:  memberName,
		PanelMemberIndex: memberIndex,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET job_type = ?, started_at = '2026-06-29T00:00:00Z' WHERE id = ?`, panelJobType(role), job.ID)
	require.NoError(t, err)
	markExportJobRunning(t, db, job.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, agentName, "prompt", output))
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET created_at = ? WHERE job_id = ?`, completedAt, job.ID)
	require.NoError(t, err)
	review, err := db.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	return review
}

func markExportJobRunning(t *testing.T, db *storage.DB, jobID int64) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running', worker_id = 'export-test', started_at = '2026-06-29T00:00:00Z' WHERE id = ?`, jobID)
	require.NoError(t, err)
}

func panelJobType(role string) string {
	if role == storage.PanelRoleSynthesis {
		return storage.JobTypeSynthesis
	}
	return storage.JobTypeRange
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func derefInt64(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func derefFloat64(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

func encodeExportCursorForTest(t *testing.T, databaseID uuid.UUID, completedAt string, reviewID uuid.UUID) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"version":      1,
		"database_id":  databaseID,
		"completed_at": completedAt,
		"review_id":    reviewID,
	})
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(data)
}

func uniqueValues[T comparable](values []T) map[T]struct{} {
	out := make(map[T]struct{}, len(values))
	for _, value := range values {
		out[value] = struct{}{}
	}
	return out
}

func TestExportLegacyDocumentSchema(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, t.TempDir(), "legacy-export")
	fixture := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "prose-export", "Keep the original historical text.", 0, false)
	require.NoError(t, env.db.MigrateLegacyReviews())
	require.NoError(t, env.db.RestoreLegacyReviews())
	page, err := ExportReviews(env.db, ExportReviewsOptions{Profile: ExportProfileContent})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	require.NotNil(t, page.Reviews[0].Document)
	assert.Equal(t, "Keep the original historical text.", page.Reviews[0].Document.Legacy.Markdown)
	review, err := env.db.GetReviewByJobID(fixture.jobID)
	require.NoError(t, err)
	assert.Equal(t, *review.UUID, page.Reviews[0].ReviewID)
	raw, err := json.Marshal(page.Reviews[0].Document)
	require.NoError(t, err)
	validator := exportDocumentValidator(t)

	for _, wire := range []string{string(raw), `{"schema_version":0,"legacy":{"markdown":"Original text.","recorded_verdict":null}}`} {
		var value any
		require.NoError(t, json.Unmarshal([]byte(wire), &value))
		assert.NoError(t, validator.Validate(value))
		var decoded generated.ExportReview_Document
		require.NoError(t, json.Unmarshal([]byte(wire), &decoded))
		require.NotNil(t, decoded.ExportReview_Document_OneOf)
		assert.True(t, decoded.ExportReview_Document_OneOf.IsB())
		require.NoError(t, decoded.Validate())
		remarshaled, err := json.Marshal(decoded)
		require.NoError(t, err)
		var roundTrip any
		require.NoError(t, json.Unmarshal(remarshaled, &roundTrip))
		assert.NoError(t, validator.Validate(roundTrip))
	}
	var mixed any
	require.NoError(t, json.Unmarshal([]byte(`{"schema_version":0,"summary":"Invented structured summary","findings":[],"legacy":{"markdown":"Original text.","recorded_verdict":null}}`), &mixed))
	assert.Error(t, validator.Validate(mixed))
}

// exportDocumentValidator resolves the published export document schema.
func exportDocumentValidator(t *testing.T) *jsonschema.Resolved {
	t.Helper()
	registry := huma.NewMapRegistry("#/components/schemas/", huma.DefaultSchemaNamer)
	schema := (ExportDocument{}).Schema(registry)
	schemaJSON, err := json.Marshal(schema)
	require.NoError(t, err)
	var spec jsonschema.Schema
	require.NoError(t, json.Unmarshal([]byte(strings.ReplaceAll(string(schemaJSON), "#/components/schemas/", "#/$defs/")), &spec))
	definitions, err := json.Marshal(registry.Map())
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(strings.ReplaceAll(string(definitions), "#/components/schemas/", "#/$defs/")), &spec.Defs))
	validator, err := spec.Resolve(nil)
	require.NoError(t, err)
	return validator
}

// exportTestCheckedDocument is a combined review after the CI checker kept
// one finding and dropped another. One verdict has no reason, and the dropped
// finding has no location.
const exportTestCheckedDocument = `{"schema_version":4,"summary":"1 finding.","verdict":"fail","source_labels":["codex"],"findings":[` +
	`{"severity":"high","kind":"defect","topic":null,"confidence":0.9,"unlikely":true,"problem":"Saves lose data.","fix":"Flush before rename.","file":"save.go","start_line":10,"end_line":12,"location":"save.go:10-12","sources":[1]}],` +
	`"check":{"status":"completed","findings":[` +
	`{"outcome":"kept","finding":{"severity":"high","kind":"defect","topic":null,"confidence":0.9,"unlikely":true,"problem":"Saves lose data.","fix":"Flush before rename.","file":"save.go","start_line":10,"end_line":12,"location":"save.go:10-12","sources":[1]},"verdicts":[{"keep":true,"evidence":"go test ./save: FAIL"}]},` +
	`{"outcome":"dropped","finding":{"severity":"medium","kind":"defect","topic":null,"confidence":0.6,"nit":true,"problem":"Build breaks.","fix":"Add the import.","file":null,"start_line":null,"end_line":null,"location":null,"sources":[1]},"verdicts":[{"keep":false,"evidence":"go build ./...: ok","reason":"The import exists."}]}]}}`

func TestExportReviewsCheckedDocumentMatchesSchema(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	assert := assert.New(t)

	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	review := seedCompletedExportReview(t, db, repo.ID, "2222222222222222222222222222222222222222", "2026-06-29 00:00:00", false)
	setExportReviewStructuredOutput(t, db, review.JobID, exportTestCheckedDocument)

	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	got := page.Reviews[0].Document
	require.NotNil(t, got)
	require.NotNil(t, got.Check, "export keeps the checker record")
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(strings.Replace(exportTestCheckedDocument, `"schema_version":4`, `"schema_version":3`, 1), string(raw))
	assert.NotContains(derefString(page.Reviews[0].Content), "go build", "content stays the review Markdown")

	var value any
	require.NoError(t, json.Unmarshal(raw, &value))
	assert.NoError(exportDocumentValidator(t).Validate(value))

	var decoded generated.ExportReview_Document
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.NotNil(t, decoded.ExportReview_Document_OneOf)
	require.True(t, decoded.ExportReview_Document_OneOf.IsA())
	require.NoError(t, decoded.Validate())
	check := decoded.ExportReview_Document_OneOf.A.Check
	require.NotNil(t, check, "the generated client reads the checker record")
	require.Len(t, check.Findings, 2)
	dropped := check.Findings[1]
	assert.Equal(new(true), check.Findings[0].Finding.Unlikely)
	assert.Equal(new(true), dropped.Finding.Nit)
	assert.Equal(structuredreview.CheckDropped, dropped.Outcome)
	assert.Equal("Build breaks.", dropped.Finding.Problem)
	require.Len(t, dropped.Verdicts, 1)
	assert.Equal(new(false), dropped.Verdicts[0].Keep)
	assert.Equal(new("go build ./...: ok"), dropped.Verdicts[0].Evidence)
	assert.Equal(new("The import exists."), dropped.Verdicts[0].Reason)
	assert.Nil(check.Findings[0].Verdicts[0].Reason, "a blank verdict member is omitted")
}

func TestExportReviewsUnknownLegacyVerdict(t *testing.T) {
	t.Parallel()
	env := setupJobEnv(t, t.TempDir(), "unknown-legacy-export")
	fixture := seedLegacyMarkdownReview(t, env.db, env.repo.ID, "unknown-review", "Historical prose without a verdict.", nil, false)
	panelRun := storagetest.TestUUID("legacy-export-panel")
	member := seedPanelExportJob(t, env.db, env.repo.ID, panelRun, "member", "historical", 0, "codex", "", "2026-06-29 00:00:01", "No issues found.")
	synthesis := seedPanelExportJob(t, env.db, env.repo.ID, panelRun, "synthesis", "", 0, "codex", "", "2026-06-29 00:00:03", "No issues found.")
	_, err := env.db.ExecContext(t.Context(), `UPDATE reviews SET structured_output = NULL, output = 'Historical panel prose.', verdict_bool = NULL WHERE job_id = ?`, member.JobID)
	require.NoError(t, err)
	require.NoError(t, env.db.MigrateLegacyReviews())
	require.NoError(t, env.db.RestoreLegacyReviews())
	_, err = env.db.ExecContext(t.Context(), `UPDATE reviews SET created_at = '2026-06-29 00:00:00' WHERE job_id = ?`, fixture.jobID)
	require.NoError(t, err)

	for _, profile := range []ExportProfile{ExportProfileContent, ExportProfileMetadata} {
		t.Run(string(profile), func(t *testing.T) {
			assert := assert.New(t)
			page, err := ExportReviews(env.db, ExportReviewsOptions{Profile: profile, Limit: 1})
			require.NoError(t, err)
			require.Len(t, page.Reviews, 1)
			assert.Equal("unknown", page.Reviews[0].Verdict)
			if profile == ExportProfileContent {
				assert.Equal("**Unstructured historical review.** Finding counts are unavailable.\n\nHistorical prose without a verdict.", derefString(page.Reviews[0].Content))
				require.NotNil(t, page.Reviews[0].Document)
				assert.Nil(page.Reviews[0].Document.Legacy.RecordedVerdict)
			} else {
				assert.Nil(page.Reviews[0].Content)
				assert.Nil(page.Reviews[0].Document)
			}
			require.NotNil(t, page.NextCursor)
			next, err := ExportReviews(env.db, ExportReviewsOptions{Profile: profile, Limit: 1, Cursor: *page.NextCursor})
			require.NoError(t, err)
			require.Len(t, next.Reviews, 1)
			assert.Equal(*synthesis.UUID, next.Reviews[0].ReviewID)
			require.Len(t, next.Reviews[0].Subagents, 1)
			sub := next.Reviews[0].Subagents[0]
			assert.Equal(*member.UUID, sub.ReviewID)
			assert.Equal("unknown", sub.Verdict)
			if profile == ExportProfileContent {
				assert.Equal("**Unstructured historical review.** Finding counts are unavailable.\n\nHistorical panel prose.", derefString(sub.Content))
			}
		})
	}
}

func TestExportReviewsIncompletePanel(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	panel := seedPanelExportJob(t, db, repo.ID, storagetest.TestUUID("incomplete"), "synthesis", "", 0, "codex", "", "2026-06-29 00:00:03", "No issues found.")
	_, err := db.ExecContext(t.Context(), `UPDATE reviews SET verdict_bool = 0, structured_output = '{"schema_version":4,"summary":"No issues found.\n\n**Reviewers:** m0 completed; m1 failed. A required reviewer failed.","verdict":"pass","findings":[]}' WHERE job_id = ?`, panel.JobID)
	require.NoError(t, err)
	page, err := ExportReviews(db, ExportReviewsOptions{Profile: ExportProfileContent, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	content := derefString(page.Reviews[0].Content)
	assert.Contains(t, content, "A required reviewer failed.")
	assert.NotContains(t, content, "No issues found.")
}

func TestExportReviewsGoalReview(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, t.TempDir())
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, Agent: "test", GitRef: "snapshot-digest", JobType: storage.JobTypeGoalReview})
	require.NoError(t, err)
	markExportJobRunning(t, db, job.ID)
	require.NoError(t, db.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{StructuredOutput: []byte(goalReviewDocument)}))

	opts := ExportReviewsOptions{Profile: ExportProfileContent}
	page, err := ExportReviews(db, opts)
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	review := page.Reviews[0]
	assert.Nil(t, review.CommitSHA)
	assert.Equal(t, "fail", review.Verdict)
	require.NotNil(t, review.Document)
	assert.Equal(t, "Goal review complete.", review.Document.Summary)
	require.NotNil(t, page.NextCursor)
	opts.Cursor = *page.NextCursor
	next, err := ExportReviews(db, opts)
	require.NoError(t, err)
	assert.Empty(t, next.Reviews)
}

func TestExportReviewsCompactReview(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, t.TempDir())
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:  repo.ID,
		Agent:   "test",
		GitRef:  "compact",
		JobType: storage.JobTypeCompact,
		Prompt:  "Verify consolidated findings",
	})
	require.NoError(t, err)
	markExportJobRunning(t, db, job.ID)
	compactDoc := `{
		"schema_version": 4,
		"summary": "Consolidated findings.",
		"verdict": "fail",
		"source_labels": ["job 1"],
		"findings": [{
			"severity": "high",
			"kind": "defect",
			"confidence": 0.9,
			"problem": "Missing nil guard.",
			"fix": "Return early when input is nil.",
			"file": "app.go",
			"start_line": 10,
			"end_line": 12,
			"location": "app.go:10-12",
			"sources": [1]
		}],
		"check": {
			"status": "completed",
			"findings": [{
				"outcome": "kept",
				"finding": {
					"severity": "high",
					"kind": "defect",
					"confidence": 0.9,
					"problem": "Missing nil guard.",
					"fix": "Return early when input is nil.",
					"file": "app.go",
					"start_line": 10,
					"end_line": 12,
					"location": "app.go:10-12"
				},
				"verdicts": [{"keep": true, "evidence": "app.go:10-12: dereference", "reason": "Still reproducible."}]
			}]
		}
	}`
	require.NoError(t, db.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{
		StructuredOutput: []byte(compactDoc),
	}))

	for _, profile := range []ExportProfile{ExportProfileContent, ExportProfileMetadata} {
		t.Run(string(profile), func(t *testing.T) {
			opts := ExportReviewsOptions{Profile: profile}
			page, err := ExportReviews(db, opts)
			require.NoError(t, err)
			require.Len(t, page.Reviews, 1)
			review := page.Reviews[0]
			assert.Nil(t, review.CommitSHA)
			assert.Equal(t, "fail", review.Verdict)
			assert.False(t, review.Closed)
			if profile == ExportProfileContent {
				require.NotNil(t, review.Document)
				assert.Equal(t, "Consolidated findings.", review.Document.Summary)
				assert.Equal(t, []string{"job 1"}, review.Document.SourceLabels)
				require.NotNil(t, review.Document.Check)
				assert.Equal(t, "completed", review.Document.Check.Status)
			} else {
				assert.Nil(t, review.Document)
				assert.Nil(t, review.Content)
			}
			require.NotNil(t, page.NextCursor)
			opts.Cursor = *page.NextCursor
			next, err := ExportReviews(db, opts)
			require.NoError(t, err)
			assert.Empty(t, next.Reviews)
		})
	}
}
