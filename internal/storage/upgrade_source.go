package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"sync"
	"uuid"

	"modernc.org/sqlite"

	"go.kenn.io/roborev/pkg/structuredreview"
)

var registerUpgradeReviewFunction = sync.OnceValue(func() error {
	return sqlite.RegisterFunction("roborev_upgrade_review", &sqlite.FunctionImpl{
		NArgs: 2, Deterministic: true, VolatileArgs: true,
		Scalar: func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			text := func(v driver.Value) string {
				switch v := v.(type) {
				case string:
					return v
				case []byte:
					return string(v)
				default:
					return ""
				}
			}
			raw, output := text(args[0]), text(args[1])
			if _, err := structuredreview.Decode(jsontext.Value(raw)); err == nil {
				return raw, nil
			}
			var version struct {
				SchemaVersion int `json:"schema_version"`
			}
			if json.Unmarshal([]byte(raw), &version) == nil && version.SchemaVersion > structuredreview.SchemaVersion {
				return raw, nil
			}
			if output == "" {
				output = raw
			}
			doc, err := json.Marshal(structuredreview.Document{SchemaVersion: structuredreview.LegacySchemaVersion, Legacy: &structuredreview.LegacyDocument{Markdown: output}})
			return string(doc), err
		},
	})
})

// The source exists only until promotion. Remove this file and the staged
// upgrade path when old-schema and historical-review upgrades are retired.
type upgradeConnector struct {
	driver.Connector
	ddl []string
}

func (c *upgradeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	for _, statement := range c.ddl {
		if _, err := conn.(driver.ExecerContext).ExecContext(ctx, statement, nil); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("prepare upgrade source: %w", err)
		}
	}
	return conn, nil
}

type upgradeColumn struct {
	name         string
	notNull      bool
	defaultValue sql.NullString
}

func upgradeColumns(ctx context.Context, db *sql.DB, table string) (map[string]upgradeColumn, []upgradeColumn, error) {
	rows, err := db.QueryContext(ctx, `SELECT name, "notnull", dflt_value FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	cols := map[string]upgradeColumn{}
	var ordered []upgradeColumn
	for rows.Next() {
		var c upgradeColumn
		if err := rows.Scan(&c.name, &c.notNull, &c.defaultValue); err != nil {
			return nil, nil, err
		}
		cols[c.name] = c
		ordered = append(ordered, c)
	}
	return cols, ordered, rows.Err()
}

func quoteUpgradeIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func upgradeLegacyJobTypeExpr(jobs map[string]upgradeColumn) string {
	diff := "NULL"
	if jobs["diff_content"].name != "" {
		diff = `"diff_content"`
	}
	// Match the baseline migration's backfill order.
	return `CASE WHEN git_ref = 'dirty' OR ` + diff + ` IS NOT NULL THEN 'dirty'
		WHEN git_ref LIKE '%..%' AND commit_id IS NULL THEN 'range'
		WHEN commit_id IS NULL AND git_ref != 'dirty' AND git_ref NOT LIKE '%..%' AND git_ref != '' THEN 'task'
		ELSE 'review' END`
}

func upgradeLegacyPromptExpr(archiveExpr string, reviews map[string]upgradeColumn) string {
	prompt := "NULL"
	if reviews["prompt"].name != "" {
		prompt = `(SELECT NULLIF(rv.prompt, '') FROM main.reviews rv WHERE rv.job_id = j.id)`
	}
	exists := `(SELECT 1 WHERE 0)`
	if len(reviews) > 0 {
		exists = `(SELECT 1 FROM main.reviews rv WHERE rv.job_id = j.id)`
	}
	expr := legacyJobPromptExpr(archiveExpr)
	expr = strings.ReplaceAll(expr, `(SELECT NULLIF(rv.prompt, '') FROM reviews rv WHERE rv.job_id = j.id)`, prompt)
	return strings.ReplaceAll(expr, `(SELECT 1 FROM reviews rv WHERE rv.job_id = j.id)`, exists)
}

// OpenUpgradeSource presents old rows through the current read queries.
func OpenUpgradeSource(ctx context.Context, path string) (*DB, error) {
	if err := registerUpgradeReviewFunction(); err != nil {
		return nil, err
	}
	source, err := OpenReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	current, err := Open(":memory:")
	if err != nil {
		return nil, err
	}
	defer current.Close()
	rows, err := current.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, err
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	jobs, _, err := upgradeColumns(ctx, source.DB, "review_jobs")
	if err != nil {
		return nil, err
	}
	var ddl []string
	for _, table := range tables {
		_, cols, err := upgradeColumns(ctx, current.DB, table)
		if err != nil {
			return nil, err
		}
		old, _, err := upgradeColumns(ctx, source.DB, table)
		if err != nil {
			return nil, err
		}
		if table == "job_content" && (len(old) == 0 || jobs["prompt"].name != "" || jobs["diff_content"].name != "") {
			_, jobCols, err := upgradeColumns(ctx, current.DB, "review_jobs")
			if err != nil {
				return nil, err
			}
			// Keep this projection over one table so SQLite can seek to the
			// requested job instead of materializing the entire content view.
			var jobProjection []string
			for _, c := range jobCols {
				expr := "NULL"
				if c.defaultValue.Valid {
					expr = c.defaultValue.String
				}
				if previous, ok := jobs[c.name]; ok {
					expr = quoteUpgradeIdent(c.name)
					if c.notNull && !previous.notNull && c.defaultValue.Valid {
						expr = "COALESCE(" + expr + ", " + c.defaultValue.String + ")"
					}
				}
				if c.name == "job_type" && jobs[c.name].name == "" {
					expr = upgradeLegacyJobTypeExpr(jobs)
				}
				jobProjection = append(jobProjection, expr+" AS "+quoteUpgradeIdent(c.name))
			}
			prompt, diff := "NULL", "NULL"
			if _, ok := jobs["prompt"]; ok {
				prompt = "prompt"
			}
			if _, ok := jobs["diff_content"]; ok {
				diff = "zstd_compress(j.diff_content)"
			}
			jobProjection = append(jobProjection, prompt+" AS prompt")
			if _, ok := jobs["diff_content"]; ok {
				jobProjection = append(jobProjection, "diff_content")
			}
			reviews, _, err := upgradeColumns(ctx, source.DB, "reviews")
			if err != nil {
				return nil, err
			}
			archive, _, err := upgradeColumns(ctx, source.DB, "legacy_reviews")
			if err != nil {
				return nil, err
			}
			archiveExpr := "NULL"
			if _, ok := archive["prompt"]; ok {
				archiveExpr = `(SELECT l.prompt FROM main.legacy_reviews l WHERE l.job_id = j.id AND l.prompt != '' ORDER BY l.archive_id DESC LIMIT 1)`
			}
			promptExpr := upgradeLegacyPromptExpr(archiveExpr, reviews)
			ddl = append(ddl, `CREATE TEMP VIEW job_content AS SELECT j.id AS job_id, zstd_compress(`+promptExpr+`) AS prompt, `+diff+` AS diff_content, NULL AS patch FROM (SELECT `+strings.Join(jobProjection, ", ")+` FROM main.review_jobs) j`)
			continue
		}
		var selectCols []string
		for _, c := range cols {
			expr := "NULL"
			if c.defaultValue.Valid {
				expr = c.defaultValue.String
			}
			if previous, ok := old[c.name]; ok {
				expr = quoteUpgradeIdent(c.name)
				if c.notNull && !previous.notNull && c.defaultValue.Valid {
					expr = "COALESCE(" + expr + ", " + c.defaultValue.String + ")"
				}
			}
			if table == "review_jobs" && c.name == "job_type" && len(old) > 0 && old[c.name].name == "" {
				expr = upgradeLegacyJobTypeExpr(old)
			}
			if table == "reviews" && c.name == "closed" && old["closed"].name == "" && old["addressed"].name != "" {
				expr = `COALESCE("addressed", 0)`
			}
			if table == "reviews" && c.name == "structured_output" {
				expr = `roborev_upgrade_review(` + expr + `, output)`
			}
			if table == "review_jobs" && c.name == "review_closed" {
				expr = `COALESCE((SELECT closed FROM reviews WHERE reviews.job_id = review_jobs.id), 0)`
			}
			selectCols = append(selectCols, expr+" AS "+quoteUpgradeIdent(c.name))
		}
		from := ""
		if len(old) > 0 {
			from = " FROM main." + quoteUpgradeIdent(table)
		} else {
			from = " WHERE 0"
		}
		view := "CREATE TEMP VIEW " + quoteUpgradeIdent(table) + " AS SELECT " + strings.Join(selectCols, ", ") + from
		if table == "reviews" {
			archive, _, err := upgradeColumns(ctx, source.DB, "legacy_reviews")
			if err != nil {
				return nil, err
			}
			if len(archive) > 0 {
				var archivedCols []string
				for _, c := range cols {
					expr := "NULL"
					if c.defaultValue.Valid {
						expr = c.defaultValue.String
					}
					if previous, ok := archive[c.name]; ok {
						expr = "l." + quoteUpgradeIdent(c.name)
						if c.notNull && !previous.notNull && c.defaultValue.Valid {
							expr = "COALESCE(" + expr + ", " + c.defaultValue.String + ")"
						}
					}
					if c.name == "id" {
						expr = "-l.archive_id"
					}
					if c.name == "structured_output" {
						expr = `roborev_upgrade_review(NULL, l.output)`
						if archive["structured_output"].name != "" {
							expr = `roborev_upgrade_review(l.structured_output, l.output)`
						}
					}
					archivedCols = append(archivedCols, expr+" AS "+quoteUpgradeIdent(c.name))
				}
				where := `l.resolved_at IS NULL AND l.archive_id = (SELECT MIN(a.archive_id) FROM main.legacy_reviews a WHERE a.job_id = l.job_id AND a.resolved_at IS NULL)`
				if len(old) > 0 {
					where += ` AND NOT EXISTS (SELECT 1 FROM main.reviews r WHERE r.job_id = l.job_id)`
				}
				view += " UNION ALL SELECT " + strings.Join(archivedCols, ", ") + " FROM main.legacy_reviews l WHERE " + where
			}
		}
		ddl = append(ddl, view)
	}
	dsn, err := readOnlyDSN(path)
	if err != nil {
		return nil, err
	}
	connector, err := sqlite.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	pool := sql.OpenDB(&upgradeConnector{Connector: connector, ddl: ddl})
	if err := pool.PingContext(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	wrapped := &DB{DB: pool, upgradeSource: true}
	id, err := wrapped.GetSyncState(SyncStateDatabaseID)
	if err != nil {
		pool.Close()
		return nil, err
	}
	if id == "" {
		wrapped.upgradeID = uuid.New()
	} else {
		wrapped.upgradeID, err = uuid.Parse(id) //nolint:forbidigo // sync_state TEXT value boundary.
		if err != nil {
			pool.Close()
			return nil, err
		}
	}
	return wrapped, nil
}
