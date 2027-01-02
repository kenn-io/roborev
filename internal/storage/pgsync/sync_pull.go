package pgsync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/roborev/internal/storage"
)

// pullSession reuses one connection across pages.
// All writes in an open transaction, including parent creation, use this conn.
type pullSession struct {
	db       *storage.DB
	conn     *sql.Conn
	active   bool
	jobs     bool
	changed  bool
	recovery bool
	cancels  []func()
	notify   func()
}

func newPullSession(ctx context.Context, db *storage.DB) (*pullSession, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	return &pullSession{db: db, conn: conn}, nil
}

// pullOne runs one row in its own transaction for callers outside the sync worker.
func pullOne[T any](db *storage.DB, jobs bool, row func(context.Context, *pullSession) (T, error)) (T, error) {
	// This API predates caller contexts; workers pass their context directly.
	ctx := context.Background()
	var zero T
	s, err := newPullSession(ctx, db)
	if err != nil {
		return zero, err
	}
	defer s.close()
	if err := s.begin(ctx, jobs); err != nil {
		return zero, err
	}
	v, err := row(ctx, s)
	if err != nil {
		return zero, err
	}
	return v, s.commit(ctx)
}

func (s *pullSession) close() {
	s.rollback()
	_ = s.conn.Close()
}

func (s *pullSession) begin(ctx context.Context, jobs bool) error {
	if s.active {
		return nil
	}
	// Attempt changes always lock attempts before entering the write gate.
	if jobs {
		if err := s.db.Attempts.Mu.LockContext(ctx); err != nil {
			return err
		}
	}
	if _, err := s.conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		storage.DiscardConn(s.conn)
		if jobs {
			s.db.Attempts.Mu.Unlock()
		}
		return err
	}
	s.jobs = jobs
	s.active = true
	return nil
}

func (s *pullSession) reset() {
	if s.jobs {
		s.db.Attempts.Mu.Unlock()
	}
	s.jobs = false
	s.active = false
	s.changed = false
	s.cancels = nil
}

func (s *pullSession) rollback() {
	if s.active {
		// RollbackConn discards the connection if SQLite cannot roll back.
		_ = storage.RollbackConn(s.conn)
		s.reset()
	}
}

func (s *pullSession) commit(ctx context.Context) error {
	if !s.active {
		return nil
	}
	if err := ctx.Err(); err != nil {
		s.rollback()
		return err
	}
	// Once COMMIT starts, finish it and its effects despite caller cancellation.
	if _, err := s.conn.ExecContext(context.WithoutCancel(ctx), "COMMIT"); err != nil {
		s.rollback()
		return err
	}
	for _, cancel := range s.cancels {
		cancel()
	}
	changed := s.changed
	s.reset()
	if changed && s.notify != nil {
		s.notify()
	}
	return nil
}

func (s *pullSession) finishRow(changed bool, err error) error {
	if err != nil {
		s.rollback()
		return err
	}
	s.changed = s.changed || changed
	return nil
}

func (s *pullSession) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return s.conn.ExecContext(ctx, query, args...)
}

func (s *pullSession) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return s.conn.QueryContext(ctx, query, args...)
}

func (s *pullSession) queryRow(ctx context.Context, query string, args ...any) *sql.Row {
	return s.conn.QueryRowContext(ctx, query, args...)
}

func (s *pullSession) upsertPulledExperimentAssignment(ctx context.Context, assignment storage.SyncableExperimentAssignment) error {
	if err := storage.ValidateExperimentAssignment(
		assignment.ReviewUnitKind, assignment.ReviewUnitUUID,
		assignment.ExperimentID, assignment.Arm, assignment.SubjectHash,
		assignment.EffectiveConfigHash, assignment.EffectiveConfigJSON,
	); err != nil {
		return fmt.Errorf("%w: %w", errSyncRowRejected, err)
	}
	var existingID, existingArm, existingSubject, existingConfig, existingConfigJSON string
	err := s.queryRow(ctx, `
		SELECT experiment_id, arm, subject_hash, effective_config_hash,
		       effective_config_json
		FROM experiment_assignments
		WHERE review_unit_kind = ? AND review_unit_uuid = ?
		LIMIT 1`, assignment.ReviewUnitKind, assignment.ReviewUnitUUID).Scan(
		&existingID, &existingArm, &existingSubject, &existingConfig,
		&existingConfigJSON)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && (existingID != assignment.ExperimentID ||
		existingArm != assignment.Arm || existingSubject != assignment.SubjectHash ||
		existingConfig != assignment.EffectiveConfigHash ||
		existingConfigJSON != assignment.EffectiveConfigJSON) {
		if !s.recovery {
			return fmt.Errorf("%w: conflicting experiment assignment for %s/%s",
				errSyncRowRejected, assignment.ReviewUnitKind, assignment.ReviewUnitUUID)
		}
		if _, err := s.exec(ctx, `
			DELETE FROM experiment_assignments
			WHERE review_unit_kind = ? AND review_unit_uuid = ?`,
			assignment.ReviewUnitKind, assignment.ReviewUnitUUID); err != nil {
			return err
		}
	}
	onConflict := "ON CONFLICT(review_unit_kind, review_unit_uuid, experiment_id) DO NOTHING"
	if s.recovery {
		onConflict = `ON CONFLICT(review_unit_kind, review_unit_uuid, experiment_id) DO UPDATE SET
			arm = excluded.arm,
			subject_hash = excluded.subject_hash,
			effective_config_hash = excluded.effective_config_hash,
			effective_config_json = excluded.effective_config_json,
			assigned_at = excluded.assigned_at,
			source_machine_id = excluded.source_machine_id,
			synced_at = excluded.synced_at`
	}
	_, err = s.exec(ctx, `
		INSERT INTO experiment_assignments (
			review_unit_kind, review_unit_uuid, experiment_id, arm, subject_hash,
			effective_config_hash, effective_config_json, assigned_at, source_machine_id, synced_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`+onConflict,
		assignment.ReviewUnitKind, assignment.ReviewUnitUUID, assignment.ExperimentID,
		assignment.Arm, assignment.SubjectHash, assignment.EffectiveConfigHash,
		assignment.EffectiveConfigJSON, assignment.AssignedAt.Format(time.RFC3339), assignment.SourceMachineID,
		time.Now().UTC().Format(time.RFC3339))
	return err
}
