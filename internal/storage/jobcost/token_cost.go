package jobcost

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"uuid"

	"go.kenn.io/roborev/internal/storage"
)

// TokenCostCandidate is the minimal persisted state needed to recover a late
// cost from the configured usage provider.
type TokenCostCandidate struct {
	JobID        int64
	SessionID    string
	Agent        string
	TokenUsage   string
	StartedAtRaw string
}

// TokenUsageLogCandidate is the persisted state needed to recover a missing
// session from a terminal job's JSONL log.
type TokenUsageLogCandidate struct {
	JobID        int64
	Agent        string
	TokenUsage   string
	StartedAt    time.Time
	StartedAtRaw string
}

const tokenCostCandidatePredicate = storage.CostEligible + `
	AND NOT (` + storage.HasCost + `)
	AND ` + reconciliationAttemptReleased + `
	AND COALESCE(j.session_resumed, 0) = 0
	AND COALESCE(j.session_id, '') != ''`

const tokenUsageLogCandidatePredicate = storage.CostTerminal + `
	AND NOT (` + storage.HasCost + `)
	AND ` + reconciliationAttemptReleased + `
	AND COALESCE(j.session_id, '') = ''`

const reconciliationAttemptReleased = `(
	j.status != 'canceled' OR COALESCE(j.worker_id, '') = ''
)`

const uniqueStartedSessionPredicate = `NOT EXISTS (
		SELECT 1
		FROM review_jobs other
		WHERE other.id != j.id
		  AND other.source_machine_id = j.source_machine_id
		  AND other.started_at IS NOT NULL
		  AND other.session_id IS NOT NULL
		  AND other.session_id != ''
		  AND other.session_id = j.session_id
	) AND NOT EXISTS (
		SELECT 1
		FROM review_job_session_history history
		WHERE history.source_machine_id = j.source_machine_id
		  AND history.session_id = j.session_id
		  AND (history.job_uuid != j.uuid OR history.started_at != j.started_at)
	)`

// DueTokenCostCandidate is a token cost candidate whose periodic lookup is
// due, with the lookup state recorded for its current attempt.
type DueTokenCostCandidate struct {
	TokenCostCandidate
	StartedAt time.Time
	// LookupMisses counts earlier periodic lookups of this attempt that did
	// not price it.
	LookupMisses int
}

// TokenCostLookup is the periodic reconciler's state for one job attempt.
// StartedAt and SessionID identify the attempt; a rerun starts a new one.
type TokenCostLookup struct {
	JobID     int64
	StartedAt string
	SessionID string
	Misses    int
	// NextCheckAt is when the next lookup is due.
	NextCheckAt time.Time
}

const tokenCostCandidateColumns = `j.id, j.session_id, j.agent, COALESCE(j.token_usage, ''), j.started_at`

// tokenCostLookupJoin matches a lookup row only to the attempt it recorded.
const tokenCostLookupJoin = `
		LEFT JOIN token_cost_lookups l
		  ON l.job_id = j.id
		 AND l.started_at = j.started_at
		 AND l.session_id = j.session_id`

func listTokenCostCandidatesQuery(afterJobID int64, limit int, startedAfter time.Time, machineID uuid.UUID) (string, []any) {
	return listTokenCandidatesQuery(
		tokenCostCandidateColumns, "",
		tokenCostCandidatePredicate+` AND `+uniqueStartedSessionPredicate, nil,
		afterJobID, limit, startedAfter, machineID,
	)
}

func listTokenCandidatesQuery(projection, join, predicate string, predicateArgs []any, afterJobID int64, limit int, startedAfter time.Time, machineID uuid.UUID) (string, []any) {
	startedPredicate := ""
	args := []any{afterJobID, machineID}
	if !startedAfter.IsZero() {
		startedPredicate = " AND " + storage.SqliteNormalizedTimestampExpr("j.started_at") + " >= ?"
		args = append(args, storage.FormatSQLiteTimestamp(startedAfter))
	}
	args = append(args, predicateArgs...)
	return `
		SELECT ` + projection + `
		FROM review_jobs j` + join + `
		WHERE j.id > ?
		  AND j.source_machine_id = ?` + startedPredicate + `
		  AND ` + predicate + `
		ORDER BY j.id
		LIMIT ?`, append(args, limit)
}

// ListTokenCostCandidates returns a bounded page ordered by job ID. afterJobID
// is exclusive, so callers can retain a cursor while successfully priced rows
// disappear from the candidate set. A non-zero startedAfter excludes attempts
// that started earlier: the daemon's periodic reconciliation passes one so
// permanently unpriceable history (deleted sessions) does not stay in the scan
// forever, while the manual backfill passes zero to reach every job.
func ListTokenCostCandidates(db *storage.DB,
	afterJobID int64, limit int, startedAfter time.Time,
) ([]TokenCostCandidate, error) {
	if limit <= 0 {
		return nil, nil
	}
	machineID, err := db.GetMachineID()
	if err != nil {
		return nil, fmt.Errorf("get machine ID: %w", err)
	}
	query, args := listTokenCostCandidatesQuery(afterJobID, limit, startedAfter, machineID)
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list token cost candidates: %w", err)
	}
	defer rows.Close()

	var candidates []TokenCostCandidate
	for rows.Next() {
		var candidate TokenCostCandidate
		if err := rows.Scan(
			&candidate.JobID,
			&candidate.SessionID,
			&candidate.Agent,
			&candidate.TokenUsage,
			&candidate.StartedAtRaw,
		); err != nil {
			return nil, fmt.Errorf("scan token cost candidate: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate token cost candidates: %w", err)
	}
	return candidates, nil
}

func listDueTokenCostCandidatesQuery(afterJobID int64, limit int, startedAfter, now time.Time, machineID uuid.UUID) (string, []any) {
	return listTokenCandidatesQuery(
		tokenCostCandidateColumns+`, COALESCE(l.misses, 0)`,
		tokenCostLookupJoin,
		tokenCostCandidatePredicate+` AND `+uniqueStartedSessionPredicate+`
		  AND (l.job_id IS NULL OR l.next_check_at <= ?)`,
		[]any{storage.FormatSQLiteTimestamp(now)},
		afterJobID, limit, startedAfter, machineID,
	)
}

// ListDueTokenCostCandidates is ListTokenCostCandidates for the daemon's
// periodic reconciler. It leaves out attempts whose next lookup comes after now.
func ListDueTokenCostCandidates(
	ctx context.Context, db *storage.DB, afterJobID int64, limit int, startedAfter, now time.Time,
) ([]DueTokenCostCandidate, error) {
	if limit <= 0 {
		return nil, nil
	}
	machineID, err := db.GetMachineID()
	if err != nil {
		return nil, fmt.Errorf("get machine ID: %w", err)
	}
	query, args := listDueTokenCostCandidatesQuery(afterJobID, limit, startedAfter, now, machineID)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list due token cost candidates: %w", err)
	}
	defer rows.Close()

	var candidates []DueTokenCostCandidate
	for rows.Next() {
		var candidate DueTokenCostCandidate
		if err := rows.Scan(
			&candidate.JobID,
			&candidate.SessionID,
			&candidate.Agent,
			&candidate.TokenUsage,
			&candidate.StartedAtRaw,
			&candidate.LookupMisses,
		); err != nil {
			return nil, fmt.Errorf("scan due token cost candidate: %w", err)
		}
		candidate.StartedAt = storage.ParseSQLiteTime(candidate.StartedAtRaw)
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate due token cost candidates: %w", err)
	}
	return candidates, nil
}

// RecentPricing counts finished reviews whose price should have arrived.
type RecentPricing struct {
	Reviews  int
	Unpriced int
}

func recentPricingQuery(limit int, startedAfter, finishedBefore, pricedSince time.Time, machineID uuid.UUID) (string, []any) {
	started := storage.SqliteNormalizedTimestampExpr("j.started_at")
	return `
		WITH recent AS (
			SELECT j.agent, COALESCE(j.model, '') AS model, COALESCE(` + storage.HasCost + `, 0) AS priced
			FROM review_jobs j
			WHERE j.source_machine_id = ?
			  AND ` + started + ` >= ?
			  AND ` + storage.SqliteNormalizedTimestampExpr("j.finished_at") + ` <= ?
			  AND j.status = 'done'
			  AND ` + storage.CostEligible + `
			  AND COALESCE(j.session_resumed, 0) = 0
			  AND COALESCE(j.session_id, '') != ''
			  AND ` + uniqueStartedSessionPredicate + `
			ORDER BY ` + started + ` DESC
			LIMIT ?
		), totals AS (
			SELECT agent, model, COUNT(*) AS reviews, SUM(priced) AS priced
			FROM recent
			GROUP BY agent, model
		)
		SELECT COALESCE(SUM(t.reviews), 0), COALESCE(SUM(t.reviews - t.priced), 0)
		FROM totals t
		WHERE t.priced > 0 OR EXISTS (
			SELECT 1
			FROM review_jobs j
			WHERE j.source_machine_id = ?
			  AND ` + started + ` >= ?
			  AND j.agent = t.agent
			  AND COALESCE(j.model, '') = t.model
			  AND ` + storage.HasCost + `
		)`, []any{
		machineID, storage.FormatSQLiteTimestamp(startedAfter), storage.FormatSQLiteTimestamp(finishedBefore), limit,
		machineID, storage.FormatSQLiteTimestamp(pricedSince),
	}
}

// GetRecentPricing looks at up to limit of this machine's latest reviews that
// started after startedAfter and finished by finishedBefore. It leaves out an
// agent and model with no priced job since pricedSince, because the usage
// source may have no price for them at all.
func GetRecentPricing(
	ctx context.Context, db *storage.DB, limit int, startedAfter, finishedBefore, pricedSince time.Time,
) (RecentPricing, error) {
	machineID, err := db.GetMachineID()
	if err != nil {
		return RecentPricing{}, fmt.Errorf("get machine ID: %w", err)
	}
	query, args := recentPricingQuery(limit, startedAfter, finishedBefore, pricedSince, machineID)
	var pricing RecentPricing
	if err := db.QueryRowContext(ctx, query, args...).Scan(&pricing.Reviews, &pricing.Unpriced); err != nil {
		return RecentPricing{}, fmt.Errorf("count recent unpriced reviews: %w", err)
	}
	return pricing, nil
}

// SaveTokenCostLookup records the periodic reconciler's state for a job
// attempt, replacing any earlier state for the job.
func SaveTokenCostLookup(ctx context.Context, db *storage.DB, lookup TokenCostLookup) error {
	var nextCheckAt any
	if !lookup.NextCheckAt.IsZero() {
		nextCheckAt = storage.FormatSQLiteTimestamp(lookup.NextCheckAt)
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO token_cost_lookups
		  (job_id, started_at, session_id, misses, no_usage_session_id, next_check_at)
		VALUES (?, ?, ?, ?, '', ?)
		ON CONFLICT(job_id) DO UPDATE SET
		  started_at = excluded.started_at,
		  session_id = excluded.session_id,
		  misses = excluded.misses,
		  no_usage_session_id = excluded.no_usage_session_id,
		  next_check_at = excluded.next_check_at`,
		lookup.JobID, lookup.StartedAt, lookup.SessionID,
		lookup.Misses, nextCheckAt,
	)
	if err != nil {
		return fmt.Errorf("save token cost lookup: %w", err)
	}
	return nil
}

// PruneTokenCostLookups deletes lookup state that no longer gates a lookup:
// the job was priced or started a new attempt, or its attempt started
// before startedAfter and has left the periodic scan.
func PruneTokenCostLookups(ctx context.Context, db *storage.DB, startedAfter time.Time) error {
	_, err := db.ExecContext(ctx, `
		DELETE FROM token_cost_lookups
		WHERE NOT EXISTS (
			SELECT 1
			FROM review_jobs j
			WHERE j.id = token_cost_lookups.job_id
			  AND j.started_at = token_cost_lookups.started_at
			  AND j.session_id = token_cost_lookups.session_id
			  AND NOT (`+storage.HasCost+`)
			  AND `+storage.SqliteNormalizedTimestampExpr("j.started_at")+` >= ?
		)`, storage.FormatSQLiteTimestamp(startedAfter))
	if err != nil {
		return fmt.Errorf("prune token cost lookups: %w", err)
	}
	return nil
}

// GetTokenCostCandidate returns jobID only while it remains eligible for a
// late-price lookup. A nil result means the job is no longer a candidate.
func GetTokenCostCandidate(db *storage.DB, jobID int64) (*TokenCostCandidate, error) {
	machineID, err := db.GetMachineID()
	if err != nil {
		return nil, fmt.Errorf("get machine ID: %w", err)
	}
	var candidate TokenCostCandidate
	err = db.QueryRow(`
		SELECT j.id, j.session_id, j.agent, COALESCE(j.token_usage, ''),
		       j.started_at
		FROM review_jobs j
		WHERE j.id = ?
		  AND j.source_machine_id = ?
		  AND `+tokenCostCandidatePredicate+`
		  AND `+uniqueStartedSessionPredicate,
		jobID, machineID,
	).Scan(
		&candidate.JobID,
		&candidate.SessionID,
		&candidate.Agent,
		&candidate.TokenUsage,
		&candidate.StartedAtRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get token cost candidate: %w", err)
	}
	return &candidate, nil
}

func listTokenUsageLogCandidatesQuery(afterJobID int64, limit int, startedAfter time.Time, machineID uuid.UUID) (string, []any) {
	return listTokenCandidatesQuery(
		`j.id, j.agent, COALESCE(j.token_usage, ''), j.started_at`, "",
		tokenUsageLogCandidatePredicate, nil,
		afterJobID, limit, startedAfter, machineID,
	)
}

// ListTokenUsageLogCandidates returns terminal missing-cost jobs whose session
// ID was not persisted. Their per-job JSONL log may still recover the session
// and make them eligible for normal provider reconciliation. A non-zero
// startedAfter excludes attempts that started earlier, bounding the daemon's
// periodic scan the same way ListTokenCostCandidates is bounded; pass zero to
// reach every job.
func ListTokenUsageLogCandidates(db *storage.DB,
	afterJobID int64, limit int, startedAfter time.Time,
) ([]TokenUsageLogCandidate, error) {
	if limit <= 0 {
		return nil, nil
	}
	machineID, err := db.GetMachineID()
	if err != nil {
		return nil, fmt.Errorf("get machine ID: %w", err)
	}
	query, args := listTokenUsageLogCandidatesQuery(afterJobID, limit, startedAfter, machineID)
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list token usage log candidates: %w", err)
	}
	defer rows.Close()

	var candidates []TokenUsageLogCandidate
	for rows.Next() {
		var candidate TokenUsageLogCandidate
		var startedAt string
		if err := rows.Scan(
			&candidate.JobID,
			&candidate.Agent,
			&candidate.TokenUsage,
			&startedAt,
		); err != nil {
			return nil, fmt.Errorf("scan token usage log candidate: %w", err)
		}
		candidate.StartedAt = storage.ParseSQLiteTime(startedAt)
		candidate.StartedAtRaw = startedAt
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate token usage log candidates: %w", err)
	}
	return candidates, nil
}
