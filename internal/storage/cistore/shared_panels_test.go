package cistore

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/roborev/internal/storage"
)

// failingExecer wraps a real execer and returns an error on the failAt-th
// (1-based) ExecContext call, so a panel-run transaction can be forced to fail
// mid-flight against a real SQLite transaction.
type failingExecer struct {
	inner  storage.Execer
	calls  int
	failAt int
}

func (f *failingExecer) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	f.calls++
	if f.calls == f.failAt {
		return nil, errors.New("injected insert failure")
	}
	return f.inner.ExecContext(ctx, query, args...)
}
