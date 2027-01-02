package reports

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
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

// exportReviewUpdatedAtExpr is the review's update time with the created_at
// fallback for rows that predate updated_at or carry an empty value.
const exportReviewUpdatedAtExpr = "COALESCE(NULLIF(TRIM(rv.updated_at), ''), rv.created_at)"

// exportEffectiveUpdatedAtExpr returns the later of the review's update time
// and its job's update time (normalized to UTC), so remapping a job after a
// rebase brings the review into --updated-since exports.
func exportEffectiveUpdatedAtExpr() string {
	reviewUpdated := storage.SqliteNormalizedTimestampExpr(exportReviewUpdatedAtExpr)
	jobUpdated := storage.SqliteNormalizedTimestampExpr("NULLIF(TRIM(j.updated_at), '')")
	return "MAX(" + reviewUpdated + ", COALESCE(" + jobUpdated + ", " + reviewUpdated + "))"
}

var (
	ErrExportCursorDatabaseMismatch = errors.New("export cursor database reset")
	ErrExportCursorNotFound         = errors.New("export cursor no longer resolvable")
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
	ReviewID            uuid.UUID                      `json:"review_id"`
	SourceMachineID     uuid.UUID                      `json:"source_machine_id,omitzero" doc:"The roborev machine that ran the review. Omitted when unknown."`
	ExportedByMachineID uuid.UUID                      `json:"exported_by_machine_id,omitzero" doc:"The machine running this export."`
	Status              string                         `json:"status"`
	Verdict             string                         `json:"verdict" doc:"pass, fail, or unknown when a legacy review has no recorded verdict."`
	CreatedAt           string                         `json:"created_at"`
	CompletedAt         string                         `json:"completed_at"`
	DurationMS          *int64                         `json:"duration_ms"`
	Project             string                         `json:"project"`
	Repo                string                         `json:"repo"`
	Branch              *string                        `json:"branch"`
	CommitSHA           *string                        `json:"commit_sha"`
	PRNumber            *int64                         `json:"pr_number"`
	PRURL               *string                        `json:"pr_url"`
	Agent               string                         `json:"agent"`
	Model               *string                        `json:"model"`
	Cost                ExportReviewCost               `json:"cost"`
	Content             *string                        `json:"content"`
	Document            *ExportDocument                `json:"document"`
	Closed              bool                           `json:"closed" doc:"True when the review is marked closed."`
	UpdatedAt           string                         `json:"updated_at" doc:"RFC3339 UTC time the review row last changed, including close and reopen. Falls back to completed_at when the row has no recorded update time."`
	Subagents           []ExportSubagent               `json:"subagents"`
	Experiments         []storage.ExperimentAssignment `json:"experiments"`
	ResumeSourceJobUUID *uuid.UUID                     `json:"resume_source_job_uuid"`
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
			"nit":        {Type: huma.TypeBoolean, Description: "True for a minor style or naming suggestion. Omitted when false."},
			"unlikely":   {Type: huma.TypeBoolean, Description: "True when the reviewer considers the triggering conditions unlikely. Omitted when false."},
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
			"labels": {
				Type: huma.TypeArray, Description: "Independent classifications of a kept finding.",
				Items: &huma.Schema{Type: huma.TypeObject, Properties: map[string]*huma.Schema{
					"label": {Type: huma.TypeString}, "reason": {Type: huma.TypeString},
				}, Required: []string{"label", "reason"}},
			},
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
	jobUpdated          sql.NullString
	document            *ExportDocument
	output              sql.NullString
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
	repo                storage.Repo
	commitSHA           sql.NullString
	ciGitHubRepo        sql.NullString
	ciPRNumber          sql.NullInt64
	ciHeadSHA           sql.NullString
	resumeSourceJobUUID sql.Null[uuid.UUID]
}

// ExportReviews returns one bounded page of completed review export rows.
func ExportReviews(db *storage.DB, opts ExportReviewsOptions) (ExportReviewsPage, error) {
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

	cursor, err := resolveExportCursor(db, opts.Cursor)
	if err != nil {
		return ExportReviewsPage{}, err
	}
	machineID, err := db.GetMachineID()
	if err != nil {
		return ExportReviewsPage{}, err
	}

	rows, err := queryExportReviewRows(db, opts, cursor)
	if err != nil {
		return ExportReviewsPage{}, err
	}
	defer rows.Close()

	pageLimit := opts.Limit
	page := ExportReviewsPage{Reviews: []ExportReview{}}
	var units []storage.ExperimentUnit
	// Synthesis reviews by panel run, as indexes into page.Reviews.
	syntheses := make(map[uuid.UUID][]int)
	for rows.Next() {
		row, err := scanExportReviewRow(rows)
		if err != nil {
			return ExportReviewsPage{}, err
		}
		if pageLimit > 0 && len(page.Reviews) == pageLimit {
			page.Truncated = true
			break
		}
		if row.panelRole.String == storage.PanelRoleSynthesis && row.panelRunUUID.Valid {
			syntheses[row.panelRunUUID.V] = append(syntheses[row.panelRunUUID.V], len(page.Reviews))
		}
		units = append(units, storage.JobExperimentUnit(row.jobUUID, row.panelRunUUID))
		page.Reviews = append(page.Reviews, row.toExportReview(opts.Profile, machineID))
	}
	if err := rows.Err(); err != nil {
		return ExportReviewsPage{}, err
	}
	// Release the page's connection and WAL snapshot before the next queries.
	if err := rows.Close(); err != nil {
		return ExportReviewsPage{}, err
	}

	// ExportReviews takes no caller context yet.
	ctx := context.Background()
	assignments, err := storage.ExperimentAssignmentsByUnit(ctx, db, units)
	if err != nil {
		return ExportReviewsPage{}, err
	}
	for i, unit := range units {
		page.Reviews[i].Experiments = assignments[unit]
	}
	subagents, err := exportSubagents(ctx, db, slices.Collect(maps.Keys(syntheses)), opts.Profile)
	if err != nil {
		return ExportReviewsPage{}, err
	}
	for run, members := range subagents {
		for _, i := range syntheses[run] {
			page.Reviews[i].Subagents = members
		}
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

// githubWebHost returns the web server of githubRepo (owner/name). It is the
// host of r's remote when that remote names githubRepo, so pull requests on a
// GitHub Enterprise server link there, and github.com otherwise.
func githubWebHost(r storage.Repo, githubRepo string) string {
	const public = "github.com"
	if r.IdentitySource == "explicit" {
		return public // written by hand in .roborev-id, not a remote
	}
	host, path, _ := strings.Cut(config.RemoteIdentity(r.Identity), "/")
	if !strings.EqualFold(path, githubRepo) {
		return public
	}
	if strings.HasPrefix(r.Identity, "https://") {
		return host
	}
	// An SSH port says nothing about the web server. A name without a dot is an
	// alias from the SSH config, and ssh.github.com serves SSH over port 443.
	host, _, _ = strings.Cut(host, ":")
	if !strings.Contains(host, ".") || host == "ssh.github.com" {
		return public
	}
	return host
}

func exportRepoName(r storage.Repo) string {
	if strings.TrimSpace(r.Identity) == "" {
		return r.Name
	}
	if r.IdentitySource != "explicit" {
		if name := config.HistoryRemoteIdentity(r.Identity); name != "" {
			return name
		}
	}
	return r.Identity
}

func queryExportReviewRows(db *storage.DB, opts ExportReviewsOptions, cursor *exportCursor) (*sql.Rows, error) {
	var ids []int64
	if opts.Repo != "" {
		repos, err := db.ListRepos()
		if err != nil {
			return nil, err
		}
		remote := config.HistoryRemoteIdentity(opts.Repo)
		for _, repo := range repos {
			name := exportRepoName(repo)
			if name == opts.Repo || name == remote {
				ids = append(ids, repo.ID)
			}
		}
	}
	query, args := exportReviewRowsQuery(opts, cursor, ids)
	return db.Query(query, args...)
}

func exportReviewRowsQuery(opts ExportReviewsOptions, cursor *exportCursor, ids []int64) (string, []any) {
	outputExpr := "NULL"
	if opts.Profile == ExportProfileContent {
		outputExpr = "rv.structured_output"
	}
	completedExpr := storage.SqliteNormalizedTimestampExpr("rv.created_at")
	var conditions []string
	args := make([]any, 0)
	// Unary + keeps status and closed indexes from displacing the completion
	// index, which supplies export order without sorting before LIMIT.
	conditions = append(conditions,
		"+"+storage.ExportableReviewExpr,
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
		conditions = append(conditions, exportEffectiveUpdatedAtExpr()+" >= datetime(?)")
		args = append(args, opts.UpdatedSince.UTC().Format(time.RFC3339))
	}
	if opts.Repo != "" {
		clause, values := storage.RepoIDFilter(ids)
		conditions = append(conditions, "+"+clause)
		args = append(args, values...)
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
		       COALESCE(rv.closed, 0), rv.updated_at, j.updated_at, ` + outputExpr + `,
		       j.status, j.enqueued_at, j.started_at, j.finished_at, ` + storage.ResultAgentExpr + `, ` + storage.ResultModelExpr + `,
		       j.git_ref, COALESCE(j.job_type, 'review'), j.branch, j.ci_base_branch,
		       j.panel_run_uuid, j.panel_role, j.token_usage,
		       rp.name, COALESCE(rp.identity, ''), rp.identity_source, c.sha,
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

func scanExportReviewRow(rows *sql.Rows) (exportReviewRow, error) {
	var row exportReviewRow
	err := rows.Scan(
		&row.reviewID,
		&row.sourceMachineID,
		&row.jobUUID,
		&row.verdictBool,
		&row.reviewCreated,
		&row.closed,
		&row.reviewUpdated,
		&row.jobUpdated,
		&row.output,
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
		&row.repo.Name,
		&row.repo.Identity,
		&row.repo.IdentitySource,
		&row.commitSHA,
		&row.ciGitHubRepo,
		&row.ciPRNumber,
		&row.ciHeadSHA,
		&row.resumeSourceJobUUID,
	)
	if err == nil && row.output.Valid {
		doc, decodeErr := structuredreview.Decode(jsontext.Value(row.output.String))
		if decodeErr != nil {
			return row, decodeErr
		}
		row.output.String = doc.Markdown("")
		if row.jobType == storage.JobTypeSynthesis && row.verdictBool.Valid && row.verdictBool.Int64 == 0 && len(doc.Findings) == 0 && doc.Legacy == nil {
			row.output.String = storage.IncompletePanelOutput(row.output.String)
		}
		row.document = &ExportDocument{Document: doc}
	}

	return row, err
}

func (row exportReviewRow) toExportReview(profile ExportProfile, machineID uuid.UUID) ExportReview {
	completed := storage.ParseSQLiteTime(row.reviewCreated)
	review := ExportReview{
		ReviewID:            row.reviewID,
		ExportedByMachineID: machineID,
		Status:              row.status,
		Verdict:             exportVerdict(row.verdictBool),
		CreatedAt:           formatExportTime(storage.ParseSQLiteTime(row.enqueuedAt)),
		CompletedAt:         formatExportTime(completed),
		Closed:              row.closed,
		UpdatedAt:           formatExportTime(row.exportUpdatedAt(completed)),
		DurationMS:          exportDurationMS(row.startedAt, row.finishedAt),
		Project:             row.repo.Name,
		Repo:                exportRepoName(row.repo),
		Branch:              stringPtrNonEmpty(firstNonEmpty(row.branch, row.ciBaseBranch)),
		CommitSHA:           stringPtrNonEmpty(row.exportCommitSHA()),
		PRNumber:            int64PtrValid(row.ciPRNumber),
		Agent:               row.agent,
		Model:               stringPtrNonEmpty(row.model.String),
		Cost:                parseExportCost(row.tokenUsage),
		Subagents:           []ExportSubagent{},
		Experiments:         []storage.ExperimentAssignment{},
		ResumeSourceJobUUID: nil,
	}
	if row.sourceMachineID.Valid && row.sourceMachineID.V != uuid.Nil() {
		review.SourceMachineID = row.sourceMachineID.V
	}
	if row.resumeSourceJobUUID.Valid {
		review.ResumeSourceJobUUID = &row.resumeSourceJobUUID.V
	}
	if review.PRNumber != nil && row.ciGitHubRepo.Valid && row.ciGitHubRepo.String != "" {
		review.PRURL = stringPtrNonEmpty("https://" + githubWebHost(row.repo, row.ciGitHubRepo.String) + "/" + row.ciGitHubRepo.String + "/pull/" + fmt.Sprint(*review.PRNumber))
	}
	if profile == ExportProfileContent && row.output.Valid {
		review.Content = new(row.output.String)
		review.Document = row.document
	}
	return review
}

// exportUpdatedAt returns the later of the review's updated_at (falling back
// to completion time) and its job's updated_at. The SQL filter in
// exportEffectiveUpdatedAtExpr applies the same rule.
func (row exportReviewRow) exportUpdatedAt(completed time.Time) time.Time {
	updated := completed
	if row.reviewUpdated.Valid {
		if parsed := storage.ParseSQLiteTime(strings.TrimSpace(row.reviewUpdated.String)); !parsed.IsZero() {
			updated = parsed
		}
	}
	if row.jobUpdated.Valid {
		if parsed := storage.ParseSQLiteTime(strings.TrimSpace(row.jobUpdated.String)); !parsed.IsZero() && parsed.After(updated) {
			updated = parsed
		}
	}
	return updated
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
	case storage.JobTypeReview:
		return row.commitSHA.String
	case storage.JobTypeRange:
		return rangeEndSHA(row.gitRef)
	case storage.JobTypeSynthesis:
		// A panel reviews either a range or a single commit.
		if isSHALike(row.gitRef) {
			return row.gitRef
		}
		return rangeEndSHA(row.gitRef)
	default:
		return ""
	}
}

// exportSubagents returns the completed members of each panel run in member
// order. Runs without one have no entry.
func exportSubagents(ctx context.Context, db *storage.DB, panelRuns []uuid.UUID, profile ExportProfile) (map[uuid.UUID][]ExportSubagent, error) {
	if len(panelRuns) == 0 {
		return nil, nil
	}
	list, err := json.Marshal(panelRuns)
	if err != nil {
		return nil, err
	}
	outputExpr := "NULL"
	if profile == ExportProfileContent {
		outputExpr = "rv.structured_output"
	}
	// Unary + keeps the status index, which holds every finished job, from
	// displacing the panel index.
	rows, err := db.QueryContext(ctx, `
		SELECT j.panel_run_uuid, rv.uuid, rv.verdict_bool, rv.created_at, `+outputExpr+`,
		       j.agent, j.model, j.review_type, j.panel_member_name, j.started_at, j.finished_at,
		       j.token_usage, j.resume_source_job_uuid, j.non_voting
		FROM review_jobs j
		JOIN reviews rv ON rv.job_id = j.id
		WHERE j.panel_run_uuid IN (SELECT value FROM json_each(?))
		  AND j.panel_role = 'member'
		  AND +j.status = 'done'
		  AND `+storage.ExportReviewHasVerdictExpr+`
		ORDER BY j.panel_run_uuid ASC, j.panel_member_index ASC, j.id ASC
	`, string(list))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[uuid.UUID][]ExportSubagent)
	for rows.Next() {
		var panelRun, reviewID uuid.UUID
		var verdictBool sql.NullInt64
		var completedAt string
		var output sql.NullString
		var agentName string
		var model sql.NullString
		var reviewType sql.NullString
		var memberName sql.NullString
		var startedAt sql.NullString
		var finishedAt sql.NullString
		var tokenUsage sql.NullString
		var resumeSource sql.Null[uuid.UUID]
		var nonVoting bool
		if err := rows.Scan(&panelRun, &reviewID, &verdictBool, &completedAt, &output,
			&agentName, &model, &reviewType, &memberName, &startedAt,
			&finishedAt, &tokenUsage, &resumeSource, &nonVoting); err != nil {
			return nil, err
		}
		name := memberName.String
		if name == "" {
			name = agentName
		}
		sub := ExportSubagent{
			ReviewID:    reviewID,
			Name:        name,
			NonVoting:   nonVoting,
			Agent:       agentName,
			Model:       stringPtrNonEmpty(model.String),
			ReviewType:  stringPtrNonEmpty(reviewType.String),
			Verdict:     exportVerdict(verdictBool),
			CompletedAt: formatExportTime(storage.ParseSQLiteTime(completedAt)),
			DurationMS:  exportDurationMS(startedAt, finishedAt),
			Cost:        parseExportCost(tokenUsage),
		}
		if resumeSource.Valid {
			sub.ResumeSourceJobUUID = &resumeSource.V
		}
		if profile == ExportProfileContent && output.Valid {
			doc, err := structuredreview.Decode(jsontext.Value(output.String))
			if err != nil {
				return nil, err
			}
			sub.Content = new(doc.Markdown(""))
			sub.Document = &ExportDocument{Document: doc}
		}
		out[panelRun] = append(out[panelRun], sub)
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
	start := storage.ParseSQLiteTime(startedAt.String)
	finished := storage.ParseSQLiteTime(finishedAt.String)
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

func resolveExportCursor(db *storage.DB, cursor string) (*exportCursor, error) {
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
	found, err := exportCursorReviewExists(db, decoded)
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

func exportCursorReviewExists(db *storage.DB, cursor *exportCursor) (bool, error) {
	completedExpr := storage.SqliteNormalizedTimestampExpr("rv.created_at")
	var count int
	err := db.QueryRow(`
		SELECT COUNT(1)
		FROM reviews rv
		JOIN review_jobs j ON j.id = rv.job_id
		WHERE rv.uuid = ?
		  AND `+completedExpr+` = datetime(?)
		  AND `+storage.ExportableReviewExpr+`
	`, cursor.ReviewID, cursor.CompletedAt).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("validate export cursor: %w", err)
	}
	return count > 0, nil
}
