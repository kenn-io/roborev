package storage

import (
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"uuid"

	"go.kenn.io/roborev/pkg/structuredreview"
)

type sqlScanner interface {
	Scan(dest ...any) error
}

type reviewJobScanFields struct {
	EnqueuedAt        string
	StartedAt         sql.NullString
	FinishedAt        sql.NullString
	WorkerID          sql.NullString
	Error             sql.NullString
	Prompt            sql.NullString
	SourceMachineID   sql.Null[uuid.UUID]
	UUID              sql.Null[uuid.UUID]
	Model             sql.NullString
	Provider          sql.NullString
	RequestedModel    sql.NullString
	RequestedProvider sql.NullString
	Branch            sql.NullString
	CIBaseBranch      sql.NullString
	SessionID         sql.NullString
	ResumeSourceUUID  sql.Null[uuid.UUID]
	CommitID          sql.NullInt64
	CommitSubject     sql.NullString
	JobType           sql.NullString
	ReviewType        sql.NullString
	PatchID           sql.NullString
	ParentJobID       sql.NullInt64
	Patch             sql.NullString
	DiffContent       sql.NullString
	DirtyFiles        sql.NullString
	AnalysisType      sql.NullString
	AnalysisFiles     sql.NullString
	AnalysisCommitSHA sql.NullString
	OutputPrefix      sql.NullString
	CommandLine       sql.NullString
	TokenUsage        sql.NullString
	Agentic           int
	PromptPrebuilt    int
	Closed            sql.NullInt64
	WorktreePath      string
	MinSeverity       string
	BackupAgent       string
	BackupModel       string
	PanelRunUUID      sql.Null[uuid.UUID]
	PanelRole         sql.NullString
	PanelName         sql.NullString
	PanelMemberName   sql.NullString
	PanelMemberIndex  sql.NullInt64
	PanelMemberConfig sql.NullString
	ClaimBlocked      int
	NonVoting         int
	SkipReason        sql.NullString
	Source            sql.NullString
}

func applyReviewJobScan(job *ReviewJob, fields reviewJobScanFields) {
	if fields.CommitID.Valid {
		job.CommitID = &fields.CommitID.Int64
	}
	if fields.CommitSubject.Valid {
		job.CommitSubject = fields.CommitSubject.String
	}
	if fields.Branch.Valid {
		job.Branch = fields.Branch.String
	}
	if fields.CIBaseBranch.Valid {
		job.CIBaseBranch = fields.CIBaseBranch.String
	}
	if fields.SessionID.Valid {
		job.SessionID = fields.SessionID.String
	}
	if fields.ResumeSourceUUID.Valid {
		job.ResumeSourceJobUUID = &fields.ResumeSourceUUID.V
	}
	if fields.Model.Valid {
		job.Model = fields.Model.String
	}
	if fields.Provider.Valid {
		job.Provider = fields.Provider.String
	}
	if fields.RequestedModel.Valid {
		job.RequestedModel = fields.RequestedModel.String
	}
	if fields.RequestedProvider.Valid {
		job.RequestedProvider = fields.RequestedProvider.String
	}
	if fields.JobType.Valid {
		job.JobType = fields.JobType.String
	}
	if fields.ReviewType.Valid {
		job.ReviewType = fields.ReviewType.String
	}
	if fields.PatchID.Valid {
		job.PatchID = fields.PatchID.String
	}
	if fields.ParentJobID.Valid {
		job.ParentJobID = &fields.ParentJobID.Int64
	}
	if fields.Patch.Valid {
		job.Patch = &fields.Patch.String
	}
	if fields.DiffContent.Valid {
		job.DiffContent = &fields.DiffContent.String
	}
	if fields.DirtyFiles.Valid {
		job.DirtyFiles = decodeFileList(fields.DirtyFiles.String)
	}
	if fields.AnalysisType.Valid {
		job.AnalysisType = fields.AnalysisType.String
	}
	if fields.AnalysisFiles.Valid {
		job.AnalysisFiles = decodeFileList(fields.AnalysisFiles.String)
	}
	if fields.AnalysisCommitSHA.Valid {
		job.AnalysisCommitSHA = fields.AnalysisCommitSHA.String
	}
	if fields.OutputPrefix.Valid {
		job.OutputPrefix = fields.OutputPrefix.String
	}
	if fields.Prompt.Valid {
		job.Prompt = fields.Prompt.String
	}
	if fields.WorkerID.Valid {
		job.WorkerID = fields.WorkerID.String
	}
	if fields.Error.Valid {
		job.Error = fields.Error.String
	}
	if fields.SourceMachineID.Valid {
		job.SourceMachineID = &fields.SourceMachineID.V
	}
	if fields.UUID.Valid {
		job.UUID = &fields.UUID.V
	}
	if fields.CommandLine.Valid {
		job.CommandLine = fields.CommandLine.String
	}
	if fields.TokenUsage.Valid {
		job.TokenUsage = fields.TokenUsage.String
	}
	job.Agentic = fields.Agentic != 0
	job.PromptPrebuilt = fields.PromptPrebuilt != 0
	if fields.EnqueuedAt != "" {
		job.EnqueuedAt = parseSQLiteTime(fields.EnqueuedAt)
	}
	if fields.StartedAt.Valid {
		t := parseSQLiteTime(fields.StartedAt.String)
		job.StartedAt = &t
		job.StartedAtRaw = fields.StartedAt.String
	}
	if fields.FinishedAt.Valid {
		t := parseSQLiteTime(fields.FinishedAt.String)
		job.FinishedAt = &t
	}
	if fields.Closed.Valid {
		closed := fields.Closed.Int64 != 0
		job.Closed = &closed
	}
	job.WorktreePath = fields.WorktreePath
	job.MinSeverity = fields.MinSeverity
	job.BackupAgent = fields.BackupAgent
	job.BackupModel = fields.BackupModel
	if fields.PanelRunUUID.Valid {
		job.PanelRunUUID = &fields.PanelRunUUID.V
	}
	if fields.PanelRole.Valid {
		job.PanelRole = fields.PanelRole.String
	}
	if fields.PanelName.Valid {
		job.PanelName = fields.PanelName.String
	}
	if fields.PanelMemberName.Valid {
		job.PanelMemberName = fields.PanelMemberName.String
	}
	if fields.PanelMemberIndex.Valid {
		job.PanelMemberIndex = int(fields.PanelMemberIndex.Int64)
	}
	if fields.PanelMemberConfig.Valid {
		job.PanelMemberConfigJSON = fields.PanelMemberConfig.String
	}
	job.ClaimBlocked = fields.ClaimBlocked != 0
	job.NonVoting = fields.NonVoting != 0
	if fields.SkipReason.Valid {
		job.SkipReason = fields.SkipReason.String
	}
	if fields.Source.Valid {
		job.Source = fields.Source.String
	}
}

type reviewScanFields struct {
	JobType           string
	MinSeverity       string
	OutputPrefix      string
	NonVoting         int
	CreatedAt         string
	Closed            int
	UUID              sql.Null[uuid.UUID]
	VerdictBool       sql.NullInt64
	StructuredOutput  sql.NullString
	ReviewedFileCount sql.NullInt64
	ExcludedFileCount sql.NullInt64
}

const reviewSelectColumns = `
	rv.id, rv.job_id, rv.agent,
	COALESCE((SELECT zstd_decompress(prompt) FROM job_content WHERE job_id = rv.job_id), ''),
	rv.output, rv.created_at,
	rv.closed, rv.uuid, rv.verdict_bool, rv.structured_output,
	rv.reviewed_file_count, rv.excluded_file_count,
 (SELECT job_type FROM review_jobs WHERE id = rv.job_id),
 (SELECT COALESCE(min_severity, '') FROM review_jobs WHERE id = rv.job_id),
 (SELECT COALESCE(output_prefix, '') FROM review_jobs WHERE id = rv.job_id),
 (SELECT COALESCE(non_voting, 0) FROM review_jobs WHERE id = rv.job_id)`

func reviewScanDestinations(
	review *Review,
	fields *reviewScanFields,
) []any {
	return []any{
		&review.ID,
		&review.JobID,
		&review.Agent,
		&review.Prompt,
		&review.Output,
		&fields.CreatedAt,
		&fields.Closed,
		&fields.UUID,
		&fields.VerdictBool,
		&fields.StructuredOutput,
		&fields.ReviewedFileCount,
		&fields.ExcludedFileCount,
		&fields.JobType, &fields.MinSeverity, &fields.OutputPrefix, &fields.NonVoting,
	}
}

func (db *DB) scanReviewFields(
	scanner sqlScanner,
) (Review, reviewScanFields, error) {
	var review Review
	var fields reviewScanFields
	if err := scanner.Scan(reviewScanDestinations(&review, &fields)...); err != nil {
		return Review{}, reviewScanFields{}, err
	}
	err := db.applyReviewScan(&review, fields)
	return review, fields, err
}

func (db *DB) scanReview(scanner sqlScanner) (Review, error) {
	review, _, err := db.scanReviewFields(scanner)
	return review, err
}

func (db *DB) applyReviewScan(review *Review, fields reviewScanFields) error {
	return applyReviewScanWithPending(review, fields, db.allowPendingLegacyReviews)
}

// legacyWrapperDocument wraps historical prose that has no usable review JSON.
// An empty markdown falls back to fallback, the unusable stored JSON text.
func legacyWrapperDocument(markdown, fallback string, verdict *bool) structuredreview.Document {
	if markdown == "" {
		markdown = fallback
	}
	return structuredreview.Document{
		SchemaVersion: structuredreview.LegacySchemaVersion,
		Legacy: &structuredreview.LegacyDocument{
			Markdown:        markdown,
			RecordedVerdict: verdict,
		},
	}
}

// storedVerdict converts a verdict_bool column to a recorded verdict.
func storedVerdict(v sql.NullInt64) *bool {
	if !v.Valid {
		return nil
	}
	return new(v.Int64 != 0)
}

func applyReviewScanWithPending(review *Review, fields reviewScanFields, allowPendingLegacy bool) error {
	if requiresReviewDocument(fields.JobType) {
		if allowPendingLegacy && strings.TrimSpace(fields.StructuredOutput.String) == "" && review.Output != "" {
			// Historical prose-only reviews can still exist briefly while
			// deferred startup maintenance converts them in the background.
			raw, err := json.Marshal(legacyWrapperDocument(review.Output, "", storedVerdict(fields.VerdictBool)))
			if err != nil {
				return fmt.Errorf("wrap pending legacy review: %w", err)
			}
			fields.StructuredOutput = sql.NullString{String: string(raw), Valid: true}
		}
		doc, err := structuredreview.Decode(jsontext.Value(fields.StructuredOutput.String))
		if err != nil {
			return fmt.Errorf("review requires JSON migration: %w", err)
		}
		review.Output = fields.OutputPrefix + doc.Markdown(fields.MinSeverity)
	}
	if fields.NonVoting != 0 {
		review.Output = NonVotingBanner + review.Output
	}
	review.CreatedAt = parseSQLiteTime(fields.CreatedAt)
	review.Closed = fields.Closed != 0
	if fields.UUID.Valid {
		review.UUID = &fields.UUID.V
	}
	if fields.StructuredOutput.Valid && strings.TrimSpace(fields.StructuredOutput.String) != "" {
		_ = json.Unmarshal(
			[]byte(fields.StructuredOutput.String),
			&review.StructuredOutput,
		)
	}
	var coverage ReviewFileCoverage
	if fields.ReviewedFileCount.Valid {
		value := int(fields.ReviewedFileCount.Int64)
		coverage.Reviewed = &value
	}
	if fields.ExcludedFileCount.Valid {
		value := int(fields.ExcludedFileCount.Int64)
		coverage.Excluded = &value
	}
	review.FileCoverage = NormalizeReviewFileCoverage(&coverage)
	applyReviewVerdict(review, fields.VerdictBool)
	return nil
}

func scanCommit(scanner sqlScanner) (*Commit, error) {
	var commit Commit
	var timestamp, createdAt string
	if err := scanner.Scan(
		&commit.ID,
		&commit.RepoID,
		&commit.SHA,
		&commit.Author,
		&commit.Subject,
		&timestamp,
		&createdAt,
	); err != nil {
		return nil, err
	}
	commit.Timestamp = parseSQLiteTime(timestamp)
	commit.CreatedAt = parseSQLiteTime(createdAt)
	return &commit, nil
}
