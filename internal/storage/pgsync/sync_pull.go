package pgsync

import (
	"context"
	"database/sql"
	"time"

	"go.kenn.io/roborev/internal/storage"
)

// A queued foreground write waits at most one budget plus the current row
// and its commit before the pull yields the write gate.
const pullTxBudget = 500 * time.Microsecond

// pullSession reuses one connection across pages.
// All writes in an open transaction, including parent creation, use this conn.
type pullSession struct {
	db      *storage.DB
	conn    *sql.Conn
	started time.Time
	budget  time.Duration
	jobs    bool
	changed bool
	cancels []func()
	notify  func()
}

func newPullSession(ctx context.Context, db *storage.DB) (*pullSession, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	return &pullSession{db: db, conn: conn, budget: pullTxBudget}, nil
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
	if !s.started.IsZero() {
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
	s.started = time.Now()
	return nil
}

func (s *pullSession) reset() {
	if s.jobs {
		s.db.Attempts.Mu.Unlock()
	}
	s.jobs = false
	s.started = time.Time{}
	s.changed = false
	s.cancels = nil
}

func (s *pullSession) rollback() {
	if !s.started.IsZero() {
		// RollbackConn discards the connection if SQLite cannot roll back.
		_ = storage.RollbackConn(s.conn)
		s.reset()
	}
}

func (s *pullSession) commit(ctx context.Context) error {
	if s.started.IsZero() {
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

func (s *pullSession) finishRow(ctx context.Context, changed bool, err error) error {
	if err != nil {
		s.rollback()
		return err
	}
	s.changed = s.changed || changed
	if time.Since(s.started) >= s.budget {
		return s.commit(ctx)
	}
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
