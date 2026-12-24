package storage

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/hashicorp/golang-lru/v2/simplelru"
	"golang.org/x/sync/semaphore"
)

const sqliteWriteWait = 30 * time.Second

var errWriteGateTimeout = errors.New("sqlite write queue timed out")

// writeGate queues this database's writers in arrival order. Its wait budget
// matches busy_timeout; SQLite still handles contention from other processes.
type writeGate struct {
	queue   *semaphore.Weighted
	waiting atomic.Int64
}

func (g *writeGate) acquire(ctx context.Context) error {
	wait, cancel := context.WithTimeout(ctx, sqliteWriteWait)
	defer cancel()
	g.waiting.Add(1)
	defer g.waiting.Add(-1)
	if err := g.queue.Acquire(wait, 1); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errWriteGateTimeout
	}
	return nil
}

type writeGateConnector struct {
	driver.Connector
	gate *writeGate
	// stmtCacheSize caps each connection's statement cache. Tests lower it.
	stmtCacheSize int
}

func newWriteGateConnector(base driver.Connector) *writeGateConnector {
	return &writeGateConnector{
		Connector:     base,
		gate:          &writeGate{queue: semaphore.NewWeighted(1)},
		stmtCacheSize: stmtCacheSize,
	}
}

// sqliteGateConn lists the interfaces provided by modernc's connections.
type sqliteGateConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

func (c *writeGateConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	stmts, err := simplelru.NewLRU[string, sqliteStmt](c.stmtCacheSize, nil)
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return &writeGateConn{sqliteGateConn: conn.(sqliteGateConn), gate: c.gate, stmts: stmts, stmtCacheSize: c.stmtCacheSize}, nil
}

// stmtCacheSize bounds each connection's statement cache. It is the default
// statement_cache_capacity of pgx v5.13.0 (conn.go:172), the PostgreSQL
// driver this package also uses.
const stmtCacheSize = 512

// sqliteStmt lists the interfaces provided by modernc's statements.
type sqliteStmt interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
}

// writeGateConn gates writes and reuses compiled statements. modernc compiles
// every connection-level Exec and Query from scratch, and SQL parsing took
// about a sixth of an idle daemon's CPU. database/sql never uses a connection
// from two goroutines at once, so the cache needs no lock.
type writeGateConn struct {
	sqliteGateConn
	gate    *writeGate
	holding bool
	// stmts holds idle statements. A statement leaves the cache while it
	// runs, so a nested use of the same query prepares its own.
	stmts         *simplelru.LRU[string, sqliteStmt]
	stmtCacheSize int
}

// takeStmt removes query's statement from the cache, preparing it on a miss.
func (c *writeGateConn) takeStmt(ctx context.Context, query string) (sqliteStmt, error) {
	if stmt, ok := c.stmts.Peek(query); ok {
		c.stmts.Remove(query)
		return stmt, nil
	}
	stmt, err := c.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return stmt.(sqliteStmt), nil
}

// putStmt returns an idle statement to the cache, closing whichever statement
// the cache no longer keeps.
func (c *writeGateConn) putStmt(query string, stmt sqliteStmt) {
	if _, ok := c.stmts.Peek(query); ok {
		_ = stmt.Close()
		return
	}
	if c.stmts.Len() == c.stmtCacheSize {
		if _, oldest, ok := c.stmts.RemoveOldest(); ok {
			_ = oldest.Close()
		}
	}
	c.stmts.Add(query, stmt)
}

func (c *writeGateConn) release() {
	if c.holding {
		c.holding = false
		c.gate.queue.Release(1)
	}
}

// start uses the leading keyword, leaving reads and unrecognized statements
// alone. Writable transactions already hold the gate from BeginTx.
func (c *writeGateConn) start(ctx context.Context, query string) (func(error), error) {
	word, rest := leadingSQLKeyword(query)
	keyword := strings.ToUpper(word)
	write := false
	switch keyword {
	case "ROLLBACK":
		// A savepoint rollback keeps the transaction and its write lock.
		if next, _ := leadingSQLKeyword(rest); strings.EqualFold(next, "TO") {
			return nil, nil
		}
	case "BEGIN":
		mode, _ := leadingSQLKeyword(rest)
		write = strings.EqualFold(mode, "IMMEDIATE")
	case "INSERT", "UPDATE", "DELETE", "REPLACE", "CREATE", "DROP", "ALTER", "VACUUM":
		write = true
	}
	acquired := write && !c.holding
	if acquired {
		if err := c.gate.acquire(ctx); err != nil {
			return nil, err
		}
		c.holding = true
	}
	if !acquired && keyword != "BEGIN" && keyword != "COMMIT" && keyword != "ROLLBACK" {
		return nil, nil
	}
	return func(err error) {
		switch keyword {
		case "BEGIN":
			if err != nil && acquired {
				c.release()
			}
		case "COMMIT", "ROLLBACK":
			if err == nil {
				c.release()
			}
		default:
			if acquired {
				c.release()
			}
		}
	}, nil
}

func leadingSQLKeyword(query string) (string, string) {
	query = strings.TrimLeftFunc(query, unicode.IsSpace)
	if end := strings.IndexFunc(query, unicode.IsSpace); end >= 0 {
		return query[:end], query[end:]
	}
	return query, ""
}

func (c *writeGateConn) gatedExec(ctx context.Context, query string, exec func() (driver.Result, error)) (driver.Result, error) {
	finish, err := c.start(ctx, query)
	if err != nil {
		return nil, err
	}
	result, err := exec()
	if finish != nil {
		finish(err)
	}
	return result, err
}

func (c *writeGateConn) gatedQuery(ctx context.Context, query string, run func() (driver.Rows, error)) (driver.Rows, error) {
	finish, err := c.start(ctx, query)
	if err != nil {
		return nil, err
	}
	if finish == nil {
		return run()
	}
	rows, err := run()
	if err != nil {
		finish(err)
		return nil, err
	}
	return &writeGateRows{Rows: rows, finish: finish}, nil
}

func (c *writeGateConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.gatedExec(ctx, query, func() (driver.Result, error) {
		stmt, err := c.takeStmt(ctx, query)
		if err != nil {
			return nil, err
		}
		defer c.putStmt(query, stmt)
		return stmt.ExecContext(ctx, args)
	})
}

func (c *writeGateConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.gatedQuery(ctx, query, func() (driver.Rows, error) {
		stmt, err := c.takeStmt(ctx, query)
		if err != nil {
			return nil, err
		}
		rows, err := stmt.QueryContext(ctx, args)
		if err != nil {
			c.putStmt(query, stmt)
			return nil, err
		}
		return &cachedStmtRows{RowsColumnScanner: rows.(driver.RowsColumnScanner), done: func() { c.putStmt(query, stmt) }}, nil
	})
}

func (c *writeGateConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	// Queue before the first read so a pull cannot invalidate the snapshot
	// while this transaction waits to write. Read-only snapshots stay concurrent.
	if !opts.ReadOnly {
		if err := c.gate.acquire(ctx); err != nil {
			return nil, err
		}
		c.holding = true
	}
	tx, err := c.sqliteGateConn.BeginTx(ctx, opts)
	if err != nil {
		c.release()
		return nil, err
	}
	return &writeGateTx{Tx: tx, conn: c}, nil
}

func (c *writeGateConn) Close() error {
	var errs []error
	for _, stmt := range c.stmts.Values() {
		errs = append(errs, stmt.Close())
	}
	c.stmts.Purge()
	errs = append(errs, c.sqliteGateConn.Close())
	c.release()
	return errors.Join(errs...)
}

func (c *writeGateConn) endTx(err error) error {
	c.release()
	return err
}

type writeGateTx struct {
	driver.Tx
	conn *writeGateConn
}

func (t *writeGateTx) Commit() error   { return t.conn.endTx(t.Tx.Commit()) }
func (t *writeGateTx) Rollback() error { return t.conn.endTx(t.Tx.Rollback()) }

// cachedStmtRows returns its statement to the cache once the rows close, and
// keeps the RowsColumnScanner path database/sql prefers.
type cachedStmtRows struct {
	driver.RowsColumnScanner
	done func()
}

func (r *cachedStmtRows) Close() error {
	err := r.RowsColumnScanner.Close()
	r.done()
	return err
}

// database/sql closes driver rows once.
type writeGateRows struct {
	driver.Rows
	finish func(error)
}

func (r *writeGateRows) Close() error {
	err := r.Rows.Close()
	r.finish(err)
	return err
}
