package storage

import (
	"database/sql"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/pkg/structuredreview"
)

type ExportProfile string

const (
	ExportProfileContent  ExportProfile = "content"
	ExportProfileMetadata ExportProfile = "metadata"

	exportCursorVersion        = 1
	exportDefaultPageLimit     = 500
	exportMaxPageLimit         = 5000
	exportReviewStatusDone     = "done"
	exportReviewVerdictPass    = "pass"
	exportReviewVerdictFail    = "fail"
	exportReviewVerdictUnknown = "unknown"
)

// Legacy documents preserve historical reviews even without a recorded verdict.
// Other results without a verdict keep their existing export exclusion.
const exportReviewHasVerdictExpr = "(rv.verdict_bool IS NOT NULL OR json_extract(rv.structured_output, '$.schema_version') = 0)"

// Pending historical prose reviews awaiting background conversion have no
// structured JSON yet; include them with unknown verdicts while excluding
// non-legacy structured reviews (such as unable_to_review) that omit verdicts.
const exportReviewHasVerdictOrPendingLegacyExpr = "(rv.verdict_bool IS NOT NULL OR json_extract(rv.structured_output, '$.schema_version') = 0 OR (NULLIF(TRIM(COALESCE(rv.structured_output, '')), '') IS NULL AND rv.output != ''))"

// exportableReviewExpr defines the review rows included in exports and counts.
const exportableReviewExpr = `j.status = 'done'
 AND COALESCE(j.job_type, 'review') IN ('review','range','dirty','synthesis')
 AND COALESCE(j.panel_role, '') != 'member'
 AND ` + exportReviewHasVerdictExpr

func exportReviewHasVerdictExprFor(allowPendingLegacy bool) string {
	if allowPendingLegacy {
		return exportReviewHasVerdictOrPendingLegacyExpr
	}
	return exportReviewHasVerdictExpr
}

func exportableReviewExprFor(allowPendingLegacy bool) string {
	if !allowPendingLegacy {
		return exportableReviewExpr
	}
	return `j.status = 'done'
 AND COALESCE(j.job_type, 'review') IN ('review','range','dirty','synthesis')
 AND COALESCE(j.panel_role, '') != 'member'
 AND ` + exportReviewHasVerdictOrPendingLegacyExpr
}

// exportReviewUpdatedAtExpr is the review's update time with the created_at
// fallback for rows that predate updated_at or carry an empty value.
const exportReviewUpdatedAtExpr = "COALESCE(NULLIF(TRIM(rv.updated_at), ''), rv.created_at)"

var (
	ErrExportCursorDatabaseMismatch       = errors.New("export cursor database reset")
	ErrExportCursorNotFound               = errors.New("export cursor no longer resolvable")
	ErrHistoricalReviewRestorationPending = errors.New("historical review restoration in progress; retry shortly")
)

type ExportReviewsOptions struct {
	Profile    ExportProfile
	Since      time.Time
	Until      time.Time
	Cursor     string
	ClosedOnly bool
	// UpdatedSince is an inclusive lower bound on the review's updated_at. It
	// is a filter, not a window: ordering and the cursor stay on completed_at.
	UpdatedSince time.Time
	Repo         string
	Project      string
	Limit        int
}

type ExportReviewsPage struct {
	Reviews    []ExportReview `json:"reviews"`
	Truncated  bool           `json:"truncated"`
	NextCursor *string        `json:"next_cursor"`
}

type ExportReview struct {
	ReviewID            uuid.UUID              `json:"review_id"`
	SourceMachineID     uuid.UUID              `json:"source_machine_id,omitzero" doc:"The roborev machine that ran the review. Omitted when unknown."`
	ExportedByMachineID uuid.UUID              `json:"exported_by_machine_id,omitzero" doc:"The machine running this export."`
	Status              string                 `json:"status"`
	Verdict             string                 `json:"verdict" doc:"pass, fail, or unknown when a legacy review has no recorded verdict."`
	CreatedAt           string                 `json:"created_at"`
	CompletedAt         string                 `json:"completed_at"`
	DurationMS          *int64                 `json:"duration_ms"`
	Project             string                 `json:"project"`
	Repo                string                 `json:"repo"`
	Branch              *string                `json:"branch"`
	CommitSHA           *string                `json:"commit_sha"`
	PRNumber            *int64                 `json:"pr_number"`
	PRURL               *string                `json:"pr_url"`
	Agent               string                 `json:"agent"`
	Model               *string                `json:"model"`
	Cost                ExportReviewCost       `json:"cost"`
	Content             *string                `json:"content"`
	Document            *ExportDocument        `json:"document"`
	Closed              bool                   `json:"closed" doc:"True when the review is marked closed."`
	UpdatedAt           string                 `json:"updated_at" doc:"RFC3339 UTC time the review row last changed, including close and reopen. Falls back to completed_at when the row has no recorded update time."`
	Subagents           []ExportSubagent       `json:"subagents"`
	Experiments         []ExperimentAssignment `json:"experiments"`
	ResumeSourceJobUUID *uuid.UUID             `json:"resume_source_job_uuid"`
}

type ExportSubagent struct {
	ReviewID            uuid.UUID        `json:"review_id"`
	Name                string           `json:"name"`
	NonVoting           bool             `json:"non_voting" doc:"True when the panel member is advisory and does not affect the panel verdict."`
	Agent               string           `json:"agent"`
	Model               *string          `json:"model"`
	ReviewType          *string          `json:"review_type"`
	Verdict             string           `json:"verdict" doc:"pass, fail, or unknown when a legacy review has no recorded verdict."`
	CompletedAt         string           `json:"completed_at"`
	DurationMS          *int64           `json:"duration_ms"`
	Cost                ExportReviewCost `json:"cost"`
	Content             *string          `json:"content"`
	Document            *ExportDocument  `json:"document"`
	ResumeSourceJobUUID *uuid.UUID       `json:"resume_source_job_uuid"`
}

// ExportDocument is a stored structured review document as the export emits
// it. It always holds a document that passed structuredreview.Decode, and it
// encodes it in the document version used by export schema 2.
type ExportDocument struct {
	structuredreview.Document
}

func (d ExportDocument) MarshalJSON() ([]byte, error) {
	return d.MarshalVersion3()
}

// UnmarshalJSON decodes and validates an exported document. The embedded
// Document has its own MarshalJSON, so JSON cannot inline its fields.
func (d *ExportDocument) UnmarshalJSON(raw []byte) error {
	doc, err := structuredreview.Decode(raw)
	if err != nil {
		return err
	}
	d.Document = doc
	return nil
}

const (
	exportDocumentSchemaName       = "StructuredReviewDocument"
	exportFindingSchemaName        = "StructuredReviewFinding"
	exportCheckSchemaName          = "StructuredReviewCheck"
	exportCheckedFindingSchemaName = "StructuredReviewCheckedFinding"
	exportCheckVerdictSchemaName   = "StructuredReviewCheckVerdict"
)

// Schema describes the document as it appears on the wire. Reflection cannot
// derive it: a finding's location is always present and null when empty, and
// the export field itself is null when a review has no stored document.
//
// Severity and verdict are described in prose rather than as enums. The Go
// client generator names enum constants by value alone, so a second "pass"
// or "fail" enum renames the constants of the existing one and breaks callers.
func (ExportDocument) Schema(r huma.Registry) *huma.Schema {
	const refPrefix = "#/components/schemas/"
	schemas := r.Map()
	schemas[exportFindingSchemaName] = &huma.Schema{
		Type:        huma.TypeObject,
		Description: "One finding in a structured review document.",
		Properties: map[string]*huma.Schema{
			"severity":   {Type: huma.TypeString, Description: "One of critical, high, medium, or low."},
			"kind":       {Type: huma.TypeString, Nullable: true, Description: "defect when the code behaves wrongly, or improvement when it works but should still change. Null when the producer did not classify the finding, as in goal reviews and converted historical reviews. Present on version 3 documents."},
			"topic":      {Type: huma.TypeString, Nullable: true, Description: "One of tests, documentation, security, performance, or design, or null when no topic applies. Present on version 3 documents."},
			"confidence": {Type: huma.TypeNumber, Format: "double", Nullable: true, Minimum: new(float64(0)), Maximum: new(float64(1)), Description: "The reviewer's estimate, from 0 to 1, that the problem is real. Null exactly when kind is null. Present on version 3 documents."},
			"problem":    {Type: huma.TypeString},
			"fix":        {Type: huma.TypeString},
			"file":       {Type: huma.TypeString, Nullable: true, Description: "Path relative to the repository root, or null. Present on version 3 documents."},
			"start_line": {Type: huma.TypeInteger, Format: "int64", Nullable: true, Description: "First line of the problem in the reviewed file, or null. Present on version 3 documents."},
			"end_line":   {Type: huma.TypeInteger, Format: "int64", Nullable: true, Description: "Last line of the problem in the reviewed file, or null. Present on version 3 documents."},
			"location":   {Type: huma.TypeString, Nullable: true, Description: "Where the problem is, or null when the finding has no location. Derived from file, start_line, and end_line when file is set; otherwise free text."},
			"sources": {
				Type:        huma.TypeArray,
				Items:       &huma.Schema{Type: huma.TypeInteger, Format: "int64"},
				Description: "1-based numbers of the input reviews that reported this finding. Present on synthesized documents.",
			},
		},
		Required: []string{"severity", "problem", "fix", "location"},
	}
	schemas[exportCheckVerdictSchemaName] = &huma.Schema{
		Type:        huma.TypeObject,
		Description: "One verdict as the CI checker returned it. A member the checker left blank is omitted.",
		Properties: map[string]*huma.Schema{
			"keep":     {Type: huma.TypeBoolean, Description: "The checker's decision to keep the finding."},
			"evidence": {Type: huma.TypeString, Description: "The command the checker ran and its output, or what refutes the finding."},
			"reason":   {Type: huma.TypeString, Description: "The checker's one-sentence explanation."},
		},
	}
	schemas[exportCheckedFindingSchemaName] = &huma.Schema{
		Type:        huma.TypeObject,
		Description: "One finding the CI checker tried and what became of it.",
		Properties: map[string]*huma.Schema{
			"outcome": {Type: huma.TypeString, Description: "kept when the finding stayed in the review, or dropped when the checker refuted it and roborev removed it."},
			"finding": {Ref: refPrefix + exportFindingSchemaName, Description: "The finding as the checker received it, before any rewrite."},
			"verdicts": {
				Type:        huma.TypeArray,
				Items:       &huma.Schema{Ref: refPrefix + exportCheckVerdictSchemaName},
				Description: "Every verdict the checker returned for this finding. A finding drops only with exactly one verdict whose keep is false and whose evidence and reason are both set; otherwise it is kept, including when this list is empty.",
			},
		},
		Required: []string{"outcome", "finding", "verdicts"},
	}
	schemas[exportCheckSchemaName] = &huma.Schema{
		Type:        huma.TypeObject,
		Description: "How the CI checker judged the review's findings before roborev stored and posted it.",
		Properties: map[string]*huma.Schema{
			"status": {Type: huma.TypeString, Description: "completed when the checker returned verdicts, or failed when it ran but the review was stored unchecked."},
			"findings": {
				Type:        huma.TypeArray,
				Items:       &huma.Schema{Ref: refPrefix + exportCheckedFindingSchemaName},
				Description: "One entry per finding the checker received, in that order. Kept entries keep their order in the document's findings. Empty when status is failed.",
			},
		},
		Required: []string{"status", "findings"},
	}
	schemas[exportDocumentSchemaName] = &huma.Schema{
		Type:        huma.TypeObject,
		Description: "The canonical JSON review document. The Go package go.kenn.io/roborev/pkg/structuredreview decodes and renders it.",
		Properties: map[string]*huma.Schema{
			"schema_version": {Type: huma.TypeInteger, Format: "int64", Minimum: new(float64(1)), Maximum: new(float64(3)), Description: "Version of the document format, separate from the export schema_version. Export schema_version 2 writes structured documents in version 3."},
			"summary":        {Type: huma.TypeString},
			"verdict": {
				Type:        huma.TypeString,
				Description: "The agent's own assessment: pass, fail, or unable_to_review. Omitted when the review stated none, as in converted version 1 reviews.",
			},
			"findings": {
				Type:  huma.TypeArray,
				Items: &huma.Schema{Ref: refPrefix + exportFindingSchemaName},
			},
			"source_labels": {
				Type:        huma.TypeArray,
				Items:       &huma.Schema{Type: huma.TypeString},
				Description: "Names of the input reviews that findings cite in sources, indexed by review number minus one.",
			},
			"check": {
				Ref:         refPrefix + exportCheckSchemaName,
				Description: "The CI checker's record for this review. Omitted when no checker ran.",
			},
		},
		Required: []string{"schema_version", "summary", "findings"},
	}
	schemas["LegacyReviewDocument"] = &huma.Schema{
		Type:        huma.TypeObject,
		Description: "Historical Markdown without extracted findings.",
		Properties: map[string]*huma.Schema{
			"schema_version": {Type: huma.TypeInteger, Format: "int64", Minimum: new(float64(0)), Maximum: new(float64(0))},
			"summary":        {Type: huma.TypeString, MaxLength: new(0)},
			"findings":       {Type: huma.TypeArray, Nullable: true, MaxItems: new(0), Items: &huma.Schema{Ref: refPrefix + exportFindingSchemaName}},
			"legacy": {Type: huma.TypeObject, Description: "Historical Markdown without extracted findings. Only present in storage-only schema version 0.", Properties: map[string]*huma.Schema{
				"markdown":         {Type: huma.TypeString},
				"recorded_verdict": {Type: huma.TypeBoolean, Nullable: true},
			}, Required: []string{"markdown", "recorded_verdict"}},
		},
		Required: []string{"schema_version", "legacy"},
	}

	return &huma.Schema{
		Description: "The stored review document in canonical JSON. Null in the metadata profile and for reviews stored without a document. content is the Markdown rendering of this document.",
		OneOf: []*huma.Schema{
			{Ref: refPrefix + exportDocumentSchemaName},
			{Ref: refPrefix + "LegacyReviewDocument"},
			{Type: "null"},
		},
	}
}

type ExportReviewCost struct {
	TokensIn  *int64   `json:"tokens_in"`
	TokensOut *int64   `json:"tokens_out"`
	USD       *float64 `json:"usd"`
}

type exportCursor struct {
	Version     int       `json:"version"`
	DatabaseID  uuid.UUID `json:"database_id"`
	CompletedAt string    `json:"completed_at"`
	ReviewID    uuid.UUID `json:"review_id"`
}

type exportReviewRow struct {
	reviewID            uuid.UUID
	sourceMachineID     sql.Null[uuid.UUID]
	jobUUID             uuid.UUID
	verdictBool         sql.NullInt64
	reviewCreated       string
	closed              bool
	reviewUpdated       sql.NullString
	document            *ExportDocument
	output              sql.NullString
	legacyOutput        sql.NullString
	status              string
	enqueuedAt          string
	startedAt           sql.NullString
	finishedAt          sql.NullString
	agent               string
	model               sql.NullString
	gitRef              string
	jobType             string
	branch              sql.NullString
	ciBaseBranch        sql.NullString
	panelRunUUID        sql.Null[uuid.UUID]
	panelRole           sql.NullString
	tokenUsage          sql.NullString
	project             string
	repoIdentity        sql.NullString
	commitSHA           sql.NullString
	ciGitHubRepo        sql.NullString
	ciPRNumber          sql.NullInt64
	ciHeadSHA           sql.NullString
	resumeSourceJobUUID sql.Null[uuid.UUID]
}

// ExportReviews returns one bounded page of completed review export rows.
func (db *DB) ExportReviews(opts ExportReviewsOptions) (ExportReviewsPage, error) {
	if opts.Profile == "" {
		opts.Profile = ExportProfileContent
	}
	if opts.Profile != ExportProfileContent && opts.Profile != ExportProfileMetadata {
		return ExportReviewsPage{}, fmt.Errorf("unsupported export profile %q", opts.Profile)
	}
	switch {
	case opts.Limit <= 0:
		opts.Limit = exportDefaultPageLimit
	case opts.Limit > exportMaxPageLimit:
		opts.Limit = exportMaxPageLimit
	}

	if db.allowPendingLegacyReviews && !db.historicalMaintenanceComplete.Load() {
		pendingMaintenance, err := db.hasPendingHistoricalExportMaintenance()
		if err != nil {
			return ExportReviewsPage{}, err
		}
		if pendingMaintenance {
			return ExportReviewsPage{}, ErrHistoricalReviewRestorationPending
		}
	}

	cursor, err := db.resolveExportCursor(opts.Cursor)
	if err != nil {
		return ExportReviewsPage{}, err
	}
	machineID, err := db.GetMachineID()
	if err != nil {
		return ExportReviewsPage{}, err
	}

	rows, err := db.queryExportReviewRows(opts, cursor)
	if err != nil {
		return ExportReviewsPage{}, err
	}
	defer rows.Close()

	pageLimit := opts.Limit
	page := ExportReviewsPage{Reviews: []ExportReview{}}
	for rows.Next() {
		row, err := scanExportReviewRow(rows, db.allowPendingLegacyReviews)
		if err != nil {
			return ExportReviewsPage{}, err
		}
		if pageLimit > 0 && len(page.Reviews) == pageLimit {
			page.Truncated = true
			break
		}
		review := row.toExportReview(opts.Profile, machineID)
		review.Experiments, err = db.GetExperimentAssignmentsForJobUUID(row.jobUUID)
		if err != nil {
			return ExportReviewsPage{}, err
		}
		if row.panelRole.String == PanelRoleSynthesis && row.panelRunUUID.Valid {
			review.Subagents, err = db.exportSubagents(row.panelRunUUID.V, opts.Profile)
			if err != nil {
				return ExportReviewsPage{}, err
			}
		}
		page.Reviews = append(page.Reviews, review)
	}
	if err := rows.Err(); err != nil {
		return ExportReviewsPage{}, err
	}
	if len(page.Reviews) > 0 {
		last := page.Reviews[len(page.Reviews)-1]
		databaseID, err := db.GetDatabaseID()
		if err != nil {
			return ExportReviewsPage{}, err
		}
		nextCursor := encodeExportCursor(databaseID, last.CompletedAt, last.ReviewID)
		if nextCursor != "" {
			page.NextCursor = &nextCursor
		}
	}
	return page, nil
}

func (db *DB) hasPendingHistoricalExportMaintenance() (bool, error) {
	var pending bool
	err := db.QueryRow(`
		SELECT EXISTS(
			SELECT 1
			FROM legacy_reviews l
			JOIN review_jobs j ON j.id = l.job_id
			WHERE l.resolved_at IS NULL
			  AND NOT EXISTS (
			      SELECT 1 FROM reviews active
			      WHERE active.job_id = l.job_id OR active.uuid = l.uuid
			  )
		) OR EXISTS(
			SELECT 1
			FROM reviews rv
			JOIN review_jobs j ON j.id = rv.job_id
			WHERE j.status = 'done'
			  AND COALESCE(j.job_type, 'review') IN ('review','range','dirty','synthesis')
			  AND rv.structured_output IS NOT NULL
			  AND TRIM(rv.structured_output) != ''
			  AND COALESCE(json_extract(rv.structured_output, '$.schema_version'), -1) != 0
			  AND (
			      (rv.verdict_bool IS NULL AND COALESCE(json_extract(rv.structured_output, '$.verdict'), '') != 'unable_to_review')
			      OR (rv.verdict_bool IS NOT NULL AND COALESCE(j.job_type, 'review') != 'synthesis' AND json_extract(rv.structured_output, '$.verdict') = 'unable_to_review')
			  )
		)
	`).Scan(&pending)
	if err != nil {
		return false, fmt.Errorf("check pending historical export maintenance: %w", err)
	}
	return pending, nil
}

func (db *DB) queryExportReviewRows(opts ExportReviewsOptions, cursor *exportCursor) (*sql.Rows, error) {
	query, args := exportReviewRowsQueryWithPending(opts, cursor, db.allowPendingLegacyReviews)
	return db.Query(query, args...)
}

func exportReviewRowsQuery(opts ExportReviewsOptions, cursor *exportCursor) (string, []any) {
	return exportReviewRowsQueryWithPending(opts, cursor, false)
}

func exportReviewRowsQueryWithPending(opts ExportReviewsOptions, cursor *exportCursor, allowPendingLegacy bool) (string, []any) {
	outputExpr := "NULL"
	legacyOutputExpr := "NULL"
	if opts.Profile == ExportProfileContent {
		outputExpr = "rv.structured_output"
		legacyOutputExpr = "rv.output"
	}
	completedExpr := sqliteNormalizedTimestampExpr("rv.created_at")
	var conditions []string
	args := make([]any, 0)
	// Unary + keeps status and closed indexes from displacing the completion
	// index, which supplies export order without sorting before LIMIT.
	conditions = append(conditions,
		"+"+exportableReviewExprFor(allowPendingLegacy),
	)
	if !opts.Since.IsZero() {
		conditions = append(conditions, completedExpr+" >= datetime(?)")
		args = append(args, opts.Since.UTC().Format(time.RFC3339))
	}
	if !opts.Until.IsZero() {
		conditions = append(conditions, completedExpr+" < datetime(?)")
		args = append(args, opts.Until.UTC().Format(time.RFC3339))
	}
	if opts.ClosedOnly {
		conditions = append(conditions, "+rv.closed = 1")
	}
	if !opts.UpdatedSince.IsZero() {
		conditions = append(conditions, sqliteNormalizedTimestampExpr(exportReviewUpdatedAtExpr)+" >= datetime(?)")
		args = append(args, opts.UpdatedSince.UTC().Format(time.RFC3339))
	}
	if opts.Repo != "" {
		conditions = append(conditions, "COALESCE(NULLIF(TRIM(rp.identity), ''), rp.name) = ?")
		args = append(args, opts.Repo)
	}
	if opts.Project != "" {
		conditions = append(conditions, "rp.name = ?")
		args = append(args, opts.Project)
	}
	if cursor != nil {
		// This superset bound lets SQLite seek idx_reviews_export_completed;
		// the OR tie-break alone cannot seek the expression index.
		conditions = append(conditions, completedExpr+" >= datetime(?)")
		args = append(args, cursor.CompletedAt)
		conditions = append(conditions, "("+completedExpr+" > datetime(?) OR ("+completedExpr+" = datetime(?) AND rv.uuid > ?))")
		args = append(args, cursor.CompletedAt, cursor.CompletedAt, cursor.ReviewID)
	}

	limitClause := ""
	if opts.Limit > 0 {
		limitClause = " LIMIT ?"
		args = append(args, opts.Limit+1)
	}

	query := `
		SELECT rv.uuid, NULLIF(j.source_machine_id, ''), j.uuid, rv.verdict_bool, rv.created_at,
		       COALESCE(rv.closed, 0), rv.updated_at, ` + outputExpr + `, ` + legacyOutputExpr + `,
		       j.status, j.enqueued_at, j.started_at, j.finished_at, j.agent, j.model,
		       j.git_ref, COALESCE(j.job_type, 'review'), j.branch, j.ci_base_branch,
		       j.panel_run_uuid, j.panel_role, j.token_usage,
		       rp.name, rp.identity, c.sha,
		       cp.github_repo, cp.pr_number, cp.head_sha, j.resume_source_job_uuid
		FROM reviews rv
		JOIN review_jobs j ON j.id = rv.job_id
		JOIN repos rp ON rp.id = j.repo_id
		LEFT JOIN commits c ON c.id = j.commit_id
		LEFT JOIN ci_pr_panels cp ON cp.panel_run_uuid = j.panel_run_uuid
		WHERE ` + strings.Join(conditions, " AND ") + `
		ORDER BY ` + completedExpr + ` ASC, rv.uuid ASC` + limitClause
	return query, args
}

func scanExportReviewRow(rows *sql.Rows, allowPendingLegacy bool) (exportReviewRow, error) {
	var row exportReviewRow
	err := rows.Scan(
		&row.reviewID,
		&row.sourceMachineID,
		&row.jobUUID,
		&row.verdictBool,
		&row.reviewCreated,
		&row.closed,
		&row.reviewUpdated,
		&row.output,
		&row.legacyOutput,
		&row.status,
		&row.enqueuedAt,
		&row.startedAt,
		&row.finishedAt,
		&row.agent,
		&row.model,
		&row.gitRef,
		&row.jobType,
		&row.branch,
		&row.ciBaseBranch,
		&row.panelRunUUID,
		&row.panelRole,
		&row.tokenUsage,
		&row.project,
		&row.repoIdentity,
		&row.commitSHA,
		&row.ciGitHubRepo,
		&row.ciPRNumber,
		&row.ciHeadSHA,
		&row.resumeSourceJobUUID,
	)
	if err == nil {
		if row.output.Valid && strings.TrimSpace(row.output.String) != "" {
			doc, decodeErr := structuredreview.Decode(jsontext.Value(row.output.String))
			if decodeErr != nil {
				return row, decodeErr
			}
			row.output.String = doc.Markdown("")
			row.document = &ExportDocument{Document: doc}
		} else if allowPendingLegacy && row.legacyOutput.Valid && row.legacyOutput.String != "" {
			doc := pendingLegacyDocument(row.legacyOutput.String, row.verdictBool)
			row.output = sql.NullString{String: doc.Markdown(""), Valid: true}
			row.document = &ExportDocument{Document: doc}
		} else if row.output.Valid {
			doc, decodeErr := structuredreview.Decode(jsontext.Value(row.output.String))
			if decodeErr != nil {
				return row, decodeErr
			}
			row.output.String = doc.Markdown("")
			row.document = &ExportDocument{Document: doc}
		}
	}

	return row, err
}

func (row exportReviewRow) toExportReview(profile ExportProfile, machineID uuid.UUID) ExportReview {
	completed := parseSQLiteTime(row.reviewCreated)
	repo := row.project
	if row.repoIdentity.Valid && strings.TrimSpace(row.repoIdentity.String) != "" {
		repo = row.repoIdentity.String
	}
	review := ExportReview{
		ReviewID:            row.reviewID,
		ExportedByMachineID: machineID,
		Status:              row.status,
		Verdict:             exportVerdict(row.verdictBool),
		CreatedAt:           formatExportTime(parseSQLiteTime(row.enqueuedAt)),
		CompletedAt:         formatExportTime(completed),
		Closed:              row.closed,
		UpdatedAt:           formatExportTime(row.exportUpdatedAt(completed)),
		DurationMS:          exportDurationMS(row.startedAt, row.finishedAt),
		Project:             row.project,
		Repo:                repo,
		Branch:              stringPtrNonEmpty(firstNonEmpty(row.branch, row.ciBaseBranch)),
		CommitSHA:           stringPtrNonEmpty(row.exportCommitSHA()),
		PRNumber:            int64PtrValid(row.ciPRNumber),
		Agent:               row.agent,
		Model:               stringPtrNonEmpty(nullStringValue(row.model)),
		Cost:                parseExportCost(row.tokenUsage),
		Subagents:           []ExportSubagent{},
		Experiments:         []ExperimentAssignment{},
		ResumeSourceJobUUID: nil,
	}
	if row.sourceMachineID.Valid && row.sourceMachineID.V != uuid.Nil() {
		review.SourceMachineID = row.sourceMachineID.V
	}
	if row.resumeSourceJobUUID.Valid {
		review.ResumeSourceJobUUID = &row.resumeSourceJobUUID.V
	}
	if review.PRNumber != nil && row.ciGitHubRepo.Valid && row.ciGitHubRepo.String != "" {
		review.PRURL = stringPtrNonEmpty("https://github.com/" + row.ciGitHubRepo.String + "/pull/" + fmt.Sprint(*review.PRNumber))
	}
	if profile == ExportProfileContent && row.output.Valid {
		review.Content = new(row.output.String)
		review.Document = row.document
	}
	return review
}

// exportUpdatedAt returns the review's updated_at, falling back to its
// completion time when the row has no usable update time. The SQL filter in
// exportReviewUpdatedAtExpr applies the same fallback.
func (row exportReviewRow) exportUpdatedAt(completed time.Time) time.Time {
	if row.reviewUpdated.Valid {
		if updated := parseSQLiteTime(strings.TrimSpace(row.reviewUpdated.String)); !updated.IsZero() {
			return updated
		}
	}
	return completed
}

func (row exportReviewRow) exportCommitSHA() string {
	if row.ciHeadSHA.Valid && isSHALike(row.ciHeadSHA.String) {
		rangeEnd := rangeEndSHA(row.gitRef)
		if rangeEnd != "" && rangeEnd != row.ciHeadSHA.String {
			log.Printf("storage: export synthesis head_sha mismatch for review %s: range end %s, ci head %s",
				row.reviewID, rangeEnd, row.ciHeadSHA.String)
		}
		return row.ciHeadSHA.String
	}
	switch row.jobType {
	case JobTypeReview:
		return nullStringValue(row.commitSHA)
	case JobTypeRange, JobTypeSynthesis:
		return rangeEndSHA(row.gitRef)
	default:
		return ""
	}
}

func (db *DB) exportSubagents(panelRunUUID uuid.UUID, profile ExportProfile) ([]ExportSubagent, error) {
	outputExpr := "NULL"
	legacyOutputExpr := "NULL"
	if profile == ExportProfileContent {
		outputExpr = "rv.structured_output"
		legacyOutputExpr = "rv.output"
	}
	rows, err := db.Query(`
		SELECT rv.uuid, rv.verdict_bool, rv.created_at, `+outputExpr+`, `+legacyOutputExpr+`,
		       j.agent, j.model, j.review_type, j.panel_member_name, j.started_at, j.finished_at,
		       j.token_usage, j.resume_source_job_uuid, j.non_voting
		FROM review_jobs j
		JOIN reviews rv ON rv.job_id = j.id
		WHERE j.panel_run_uuid = ?
		  AND j.panel_role = 'member'
		  AND j.status = 'done'
		  AND `+exportReviewHasVerdictExprFor(db.allowPendingLegacyReviews)+`
		ORDER BY j.panel_member_index ASC, j.id ASC
	`, panelRunUUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []ExportSubagent{}
	for rows.Next() {
		var reviewID uuid.UUID
		var verdictBool sql.NullInt64
		var completedAt string
		var output sql.NullString
		var legacyOutput sql.NullString
		var agentName string
		var model sql.NullString
		var reviewType sql.NullString
		var memberName sql.NullString
		var startedAt sql.NullString
		var finishedAt sql.NullString
		var tokenUsage sql.NullString
		var resumeSource sql.Null[uuid.UUID]
		var nonVoting bool
		if err := rows.Scan(&reviewID, &verdictBool, &completedAt, &output, &legacyOutput,
			&agentName, &model, &reviewType, &memberName, &startedAt,
			&finishedAt, &tokenUsage, &resumeSource, &nonVoting); err != nil {
			return nil, err
		}
		name := nullStringValue(memberName)
		if name == "" {
			name = agentName
		}
		sub := ExportSubagent{
			ReviewID:    reviewID,
			Name:        name,
			NonVoting:   nonVoting,
			Agent:       agentName,
			Model:       stringPtrNonEmpty(nullStringValue(model)),
			ReviewType:  stringPtrNonEmpty(nullStringValue(reviewType)),
			Verdict:     exportVerdict(verdictBool),
			CompletedAt: formatExportTime(parseSQLiteTime(completedAt)),
			DurationMS:  exportDurationMS(startedAt, finishedAt),
			Cost:        parseExportCost(tokenUsage),
		}
		if resumeSource.Valid {
			sub.ResumeSourceJobUUID = &resumeSource.V
		}
		if profile == ExportProfileContent {
			if output.Valid && strings.TrimSpace(output.String) != "" {
				doc, err := structuredreview.Decode(jsontext.Value(output.String))
				if err != nil {
					return nil, err
				}
				sub.Content = new(doc.Markdown(""))
				sub.Document = &ExportDocument{Document: doc}
			} else if db.allowPendingLegacyReviews && legacyOutput.Valid && legacyOutput.String != "" {
				doc := pendingLegacyDocument(legacyOutput.String, verdictBool)
				sub.Content = new(doc.Markdown(""))
				sub.Document = &ExportDocument{Document: doc}
			} else if output.Valid {
				doc, err := structuredreview.Decode(jsontext.Value(output.String))
				if err != nil {
					return nil, err
				}
				sub.Content = new(doc.Markdown(""))
				sub.Document = &ExportDocument{Document: doc}
			}
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

func parseExportCost(tokenUsage sql.NullString) ExportReviewCost {
	if !tokenUsage.Valid || tokenUsage.String == "" {
		return ExportReviewCost{}
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(tokenUsage.String), &raw); err != nil {
		return ExportReviewCost{}
	}
	return ExportReviewCost{
		TokensIn:  int64PtrPositive(jsonInt64(raw, "input_tokens")),
		TokensOut: int64PtrPositive(jsonInt64(raw, "total_output_tokens")),
		USD:       float64PtrCost(raw),
	}
}

func jsonInt64(raw map[string]any, key string) int64 {
	switch v := raw[key].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	default:
		return 0
	}
}

func float64PtrCost(raw map[string]any) *float64 {
	hasCost, ok := raw["has_cost"].(bool)
	if !ok || !hasCost {
		return nil
	}
	v, ok := raw["cost_usd"].(float64)
	if !ok {
		return nil
	}
	return &v
}

func int64PtrPositive(v int64) *int64 {
	if v <= 0 {
		return nil
	}
	return &v
}

func int64PtrValid(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	out := v.Int64
	return &out
}

func stringPtrNonEmpty(v string) *string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	return &v
}

func exportDurationMS(startedAt, finishedAt sql.NullString) *int64 {
	if !startedAt.Valid || !finishedAt.Valid {
		return nil
	}
	start := parseSQLiteTime(startedAt.String)
	finished := parseSQLiteTime(finishedAt.String)
	if start.IsZero() || finished.IsZero() {
		return nil
	}
	ms := finished.Sub(start).Milliseconds()
	return &ms
}

func formatExportTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func exportVerdict(verdictBool sql.NullInt64) string {
	if !verdictBool.Valid {
		return exportReviewVerdictUnknown
	}
	if verdictBool.Int64 == 1 {
		return exportReviewVerdictPass
	}
	return exportReviewVerdictFail
}

func firstNonEmpty(values ...sql.NullString) string {
	for _, v := range values {
		if v.Valid && strings.TrimSpace(v.String) != "" {
			return v.String
		}
	}
	return ""
}

func nullStringValue(v sql.NullString) string {
	if !v.Valid {
		return ""
	}
	return v.String
}

func rangeEndSHA(ref string) string {
	parts := strings.Split(ref, "...")
	if len(parts) == 2 && isSHALike(parts[1]) {
		return parts[1]
	}
	parts = strings.Split(ref, "..")
	if len(parts) == 2 && isSHALike(parts[1]) {
		return parts[1]
	}
	return ""
}

func isSHALike(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 7 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			continue
		}
		return false
	}
	return true
}

func encodeExportCursor(databaseID uuid.UUID, completedAt string, reviewID uuid.UUID) string {
	if databaseID == uuid.Nil() || completedAt == "" || reviewID == uuid.Nil() {
		return ""
	}
	data, err := json.Marshal(exportCursor{
		Version:     exportCursorVersion,
		DatabaseID:  databaseID,
		CompletedAt: completedAt,
		ReviewID:    reviewID,
	})
	if err != nil {
		log.Printf("storage: warning: encode export cursor: %v", err)
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(data)
}

func (db *DB) resolveExportCursor(cursor string) (*exportCursor, error) {
	decoded, err := decodeExportCursor(cursor)
	if err != nil || decoded == nil {
		return decoded, err
	}
	databaseID, err := db.GetDatabaseID()
	if err != nil {
		return nil, err
	}
	if decoded.DatabaseID != databaseID {
		return nil, fmt.Errorf(
			"%w: cursor database_id %q does not match current database_id %q",
			ErrExportCursorDatabaseMismatch, decoded.DatabaseID, databaseID,
		)
	}
	found, err := db.exportCursorReviewExists(decoded)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf(
			"%w: completed_at %q review_id %q",
			ErrExportCursorNotFound, decoded.CompletedAt, decoded.ReviewID,
		)
	}
	return decoded, nil
}

func decodeExportCursor(cursor string) (*exportCursor, error) {
	if cursor == "" {
		return nil, nil
	}
	data, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, fmt.Errorf("invalid export cursor: %w", err)
	}
	var decoded exportCursor
	if err := json.Unmarshal(data, &decoded); err != nil {
		return nil, fmt.Errorf("invalid export cursor: %w", err)
	}
	if decoded.Version != exportCursorVersion {
		return nil, fmt.Errorf("invalid export cursor: unsupported version %d", decoded.Version)
	}
	if decoded.DatabaseID == uuid.Nil() || decoded.CompletedAt == "" || decoded.ReviewID == uuid.Nil() {
		return nil, errors.New("invalid export cursor: missing fields")
	}
	t, err := time.Parse(time.RFC3339Nano, decoded.CompletedAt)
	if err != nil {
		return nil, fmt.Errorf("invalid export cursor timestamp: %w", err)
	}
	decoded.CompletedAt = t.UTC().Format(time.RFC3339)
	return &decoded, nil
}

func (db *DB) exportCursorReviewExists(cursor *exportCursor) (bool, error) {
	completedExpr := sqliteNormalizedTimestampExpr("rv.created_at")
	var count int
	err := db.QueryRow(`
		SELECT COUNT(1)
		FROM reviews rv
		JOIN review_jobs j ON j.id = rv.job_id
		WHERE rv.uuid = ?
		  AND `+completedExpr+` = datetime(?)
		  AND `+exportableReviewExprFor(db.allowPendingLegacyReviews)+`
	`, cursor.ReviewID, cursor.CompletedAt).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("validate export cursor: %w", err)
	}
	return count > 0, nil
}
