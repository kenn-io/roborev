package storage

import (
	"context"
	"database/sql"
)

// pullSession reuses one connection across pages.
// All writes in an open transaction, including parent creation, use this conn.
type pullSession struct {
	db         *DB
	conn       *sql.Conn
	active     bool
	backlogged bool
	jobs       bool
	changed    bool
	cancels    []func()
	notify     func()
}

func (db *DB) newPullSession(ctx context.Context) (*pullSession, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	return &pullSession{db: db, conn: conn}, nil
}

// pullOne runs one row in its own transaction for callers outside the sync worker.
func pullOne[T any](db *DB, jobs bool, row func(context.Context, *pullSession) (T, error)) (T, error) {
	// This API predates caller contexts; workers pass their context directly.
	ctx := context.Background()
	var zero T
	s, err := db.newPullSession(ctx)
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
		if err := s.db.attempts.mu.LockContext(ctx); err != nil {
			return err
		}
	}
	if _, err := s.conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		discardConn(s.conn)
		if jobs {
			s.db.attempts.mu.Unlock()
		}
		return err
	}
	s.jobs = jobs
	s.active = true
	// If writers were already lined up behind us when we got the gate,
	// yielding after every row would turn each page into 100 disk syncs
	// and 100 trips through the same queue. Keep this batch together.
	s.backlogged = s.db.writeGate.waiting.Load() > 0
	return nil
}

func (s *pullSession) reset() {
	if s.jobs {
		s.db.attempts.mu.Unlock()
	}
	s.jobs = false
	s.active = false
	s.changed = false
	s.cancels = nil
}

func (s *pullSession) rollback() {
	if s.active {
		// rollbackConn discards the connection if SQLite cannot roll back.
		_ = rollbackConn(s.conn)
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

func (s *pullSession) finishRow(ctx context.Context, changed bool, err error) error {
	if err != nil {
		s.rollback()
		return err
	}
	s.changed = s.changed || changed
	if !s.backlogged && s.db.writeGate.waiting.Load() > 0 {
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
