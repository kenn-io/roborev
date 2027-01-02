package storage

import (
	"database/sql/driver"
	"fmt"
	"strings"
	"time"

	"modernc.org/sqlite"
)

// JobSortColumn names a column the job listing can be ordered by. The columns
// match the sortable columns of the web Reviews table.
type JobSortColumn string

const (
	JobSortID         JobSortColumn = "id"
	JobSortRepo       JobSortColumn = "repo"
	JobSortAgent      JobSortColumn = "agent"
	JobSortReviewType JobSortColumn = "review_type"
	JobSortStatus     JobSortColumn = "status"
	JobSortVerdict    JobSortColumn = "verdict"
	JobSortClosed     JobSortColumn = "closed"
	JobSortElapsed    JobSortColumn = "elapsed"
	JobSortCost       JobSortColumn = "cost"
	JobSortFindings   JobSortColumn = "findings"
	JobSortEnqueuedAt JobSortColumn = "enqueued_at"
)

// ParseJobSortColumn returns the sort column with the given name. An empty
// name selects the default enqueue-time order.
func ParseJobSortColumn(name string) (JobSortColumn, error) {
	switch column := JobSortColumn(name); column {
	case "":
		return JobSortEnqueuedAt, nil
	case JobSortID, JobSortRepo, JobSortAgent, JobSortReviewType, JobSortStatus,
		JobSortVerdict, JobSortClosed, JobSortElapsed, JobSortCost, JobSortFindings, JobSortEnqueuedAt:
		return column, nil
	default:
		return "", fmt.Errorf("unknown sort column %q", name)
	}
}

// JobSort orders a job listing by one column, breaking ties by job ID in the
// same direction. The zero value is the default order: newest enqueue time
// first.
type JobSort struct {
	Column    JobSortColumn
	Ascending bool
	// AsOf is the time an unfinished job's elapsed time runs to. Every page of
	// one elapsed-time listing must use the same AsOf, or running jobs move
	// between pages as their elapsed time grows.
	AsOf time.Time
}

// JobSortPosition is where a sorted listing resumes: the sort key values and
// ID of the last job on the previous page, as ListJobs reported them in
// ReviewJob.SortKey and ReviewJob.ID.
type JobSortPosition struct {
	Keys  []any
	JobID int64
}

// WithSort orders the listing. Without it, jobs are listed newest first.
func WithSort(sort JobSort) ListJobsOption {
	return func(o *ListJobsOptions) { o.Sort = sort }
}

// WithSortAfter resumes the listing strictly after the given position in its
// sort order.
func WithSortAfter(position JobSortPosition) ListJobsOption {
	return func(o *ListJobsOptions) { o.SortAfter = &position }
}

func sqlParseVerdict(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	switch v := args[0].(type) {
	case nil:
		return "", nil
	case string:
		return string(ParseVerdict(v)), nil
	case []byte:
		return string(ParseVerdict(string(v))), nil
	default:
		return nil, fmt.Errorf("roborev_parse_verdict: unsupported argument type %T", v)
	}
}

// sqlV26NormalizeFinding freezes migration 26's Unicode normalization.
func sqlV26NormalizeFinding(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	switch value := args[0].(type) {
	case nil:
		return nil, nil
	case string:
		return strings.ToLower(strings.TrimSpace(value)), nil
	case []byte:
		return strings.ToLower(strings.TrimSpace(string(value))), nil
	default:
		return nil, fmt.Errorf("roborev_v26_normalize_finding: unsupported argument type %T", value)
	}
}
