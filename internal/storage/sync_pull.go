package storage

import (
	"context"
	"database/sql"
	"time"
)

// A queued foreground write waits at most one budget plus the current row
// and its commit before the pull yields the write gate.
const pullTxBudget = 500 * time.Microsecond

type pullLockMode uint8

const (
	pullLockNone pullLockMode = iota
	pullLockReview
	pullLockJob
)

// pullSession reuses one connection and its compiled statements across pages.
// All writes in an open transaction, including parent creation, use this conn.
type pullSession struct {
	db      *DB
	conn    *sql.Conn
	stmts   statementCache
	started time.Time
	budget  time.Duration
	lock    pullLockMode
	changed bool
	cancels []func()
	notify  func()
}

func (db *DB) newPullSession(ctx context.Context) (*pullSession, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	return &pullSession{db: db, conn: conn, budget: pullTxBudget}, nil
}

// pullOne runs one row in its own transaction for callers outside the sync worker.
func pullOne[T any](db *DB, mode pullLockMode, row func(context.Context, *pullSession) (T, error)) (T, error) {
	// This API predates caller contexts; workers pass their context directly.
	ctx := context.Background()
	var zero T
	s, err := db.newPullSession(ctx)
	if err != nil {
		return zero, err
	}
	defer s.close()
	if err := s.begin(ctx, mode); err != nil {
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
	_ = s.stmts.close()
	_ = s.conn.Close()
}

func (s *pullSession) begin(ctx context.Context, mode pullLockMode) error {
	if !s.started.IsZero() {
		if s.lock >= mode {
			return nil
		}
		// Commit the lower-level batch before acquiring locks outside SQLite.
		if err := s.commit(ctx); err != nil {
			return err
		}
	}
	// Source gate, then attempt lock, then SQLite write transaction.
	if mode >= pullLockReview {
		if err := s.db.sourceGate.LockContext(ctx); err != nil {
			return err
		}
	}
	if mode >= pullLockJob {
		if err := s.db.attempts.mu.LockContext(ctx); err != nil {
			s.db.sourceGate.Unlock()
			return err
		}
	}
	if _, err := s.conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		// Finalize statements while their driver connection is still alive.
		_ = s.stmts.close()
		discardConn(s.conn)
		if mode >= pullLockJob {
			s.db.attempts.mu.Unlock()
		}
		if mode >= pullLockReview {
			s.db.sourceGate.Unlock()
		}
		return err
	}
	s.lock = mode
	s.started = time.Now()
	return nil
}

func (s *pullSession) reset() {
	if s.lock >= pullLockJob {
		s.db.attempts.mu.Unlock()
	}
	if s.lock >= pullLockReview {
		s.db.sourceGate.Unlock()
	}
	s.lock = pullLockNone
	s.started = time.Time{}
	s.changed = false
	s.cancels = nil
}

func (s *pullSession) rollback() {
	if !s.started.IsZero() {
		// rollbackConn discards the connection if SQLite cannot roll back.
		_ = s.stmts.close()
		_ = rollbackConn(s.conn)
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
	stmt, err := s.stmts.stmt(ctx, s.conn.PrepareContext, query)
	if err != nil {
		return nil, err
	}
	return stmt.ExecContext(ctx, args...)
}

func (s *pullSession) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	stmt, err := s.stmts.stmt(ctx, s.conn.PrepareContext, query)
	if err != nil {
		return nil, err
	}
	return stmt.QueryContext(ctx, args...)
}

func (s *pullSession) queryRow(ctx context.Context, query string, args ...any) *sql.Row {
	if stmt, err := s.stmts.stmt(ctx, s.conn.PrepareContext, query); err == nil {
		return stmt.QueryRowContext(ctx, args...)
	}
	// Unprepared, the same query reports its failure from Scan.
	return s.conn.QueryRowContext(ctx, query, args...)
}
