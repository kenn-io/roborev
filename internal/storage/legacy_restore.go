package storage

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"uuid"

	"go.kenn.io/roborev/pkg/structuredreview"
)

// ErrReviewNotLegacy prevents conversion from replacing an existing structured review.
var ErrReviewNotLegacy = errors.New("review already has a structured document")

// ErrInvalidReviewDocument identifies rejected conversion input.
var ErrInvalidReviewDocument = errors.New("invalid review document")

// restoreLegacyReviews is a forward migration after the original archive migration.
// Unresolved archive records remain optional conversion inputs. Repeated opens
// never replace active reviews.
func (db *DB) restoreLegacyReviews() error {
	return db.restoreLegacyReviewsContext(context.Background())
}

func (db *DB) restoreLegacyReviewsContext(ctx context.Context) error {
	restored, unstructured := 0, 0
	var after int64
	machineID, err := db.GetMachineIDContext(ctx)
	if err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		records, err := db.unresolvedLegacyReviewsContext(ctx, after, legacyReviewBatchSize, true)
		if err != nil {
			return err
		}
		if len(records) == 0 {
			break
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		n, u, err := restoreLegacyPageContext(ctx, tx, records, machineID)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		restored += n
		unstructured += u
		after = records[len(records)-1].ID
		log.Printf("Legacy review restoration: processed %d reviews (through archive %d)", restored, after)
	}
	if restored > 0 {
		log.Printf("Restored %d historical reviews (%d unstructured). Use legacy-reviews export/import for optional agent-driven conversion.", restored, unstructured)
	}
	return nil
}

func restoreLegacyPage(tx *sql.Tx, records []LegacyReview, machineID uuid.UUID) (restored, unstructured int, err error) {
	return restoreLegacyPageContext(context.Background(), tx, records, machineID)
}

func restoreLegacyPageContext(ctx context.Context, tx *sql.Tx, records []LegacyReview, machineID uuid.UUID) (restored, unstructured int, err error) {
	for _, record := range records {
		if record.JobType == "" {
			continue
		}
		// Recheck archive eligibility inside the write transaction so archives
		// retired by a concurrent rerun after the page query stay archived.
		var unresolved bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM legacy_reviews WHERE archive_id = ? AND resolved_at IS NULL)`, record.ID).Scan(&unresolved); err != nil {
			return restored, unstructured, err
		}
		if !unresolved {
			continue
		}
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM reviews WHERE job_id = ? OR uuid = ?)`, record.JobID, record.uuid).Scan(&active); err != nil {
			return restored, unstructured, err
		}
		if active {
			continue
		}
		raw, refusal := convertLegacyRecord(legacyMarkdown{Markdown: record.Output, JobType: record.JobType, MinSeverity: record.minSeverity, StoredVerdict: record.storedVerdict, SourceLabels: legacySourceLabels(record.Sources)}, record.StructuredOutput)
		if refusal == nil {
			if err := resolveLegacyReviewContext(ctx, tx, record.ID, raw, machineID); err != nil {
				return restored, unstructured, err
			}
		} else {
			markdown := record.Output
			if markdown == "" {
				markdown = record.StructuredOutput
			}
			raw, err = json.Marshal(structuredreview.Document{SchemaVersion: structuredreview.LegacySchemaVersion, Legacy: &structuredreview.LegacyDocument{Markdown: markdown, RecordedVerdict: record.storedVerdict}})
			if err != nil {
				return restored, unstructured, err
			}
			// Review IDs may have been reused after archival. Keep them when
			// available; the archived numeric job ID stays unchanged.
			_, err = tx.ExecContext(ctx, `INSERT INTO reviews (id, job_id, agent, output, created_at, closed,
 reviewed_file_count, excluded_file_count, verdict_bool, structured_output, uuid, updated_by_machine_id, updated_at)
 SELECT CASE WHEN EXISTS(SELECT 1 FROM reviews WHERE id = l.id) THEN NULL ELSE l.id END,
 job_id, agent, '', created_at, closed, reviewed_file_count, excluded_file_count,
 verdict_bool, ?, uuid, ?, datetime('now') FROM legacy_reviews l WHERE archive_id = ?`, string(raw), machineID, record.ID)
			if err != nil {
				return restored, unstructured, err
			}
			unstructured++
		}
		restored++
	}
	return restored, unstructured, nil
}

// MigrateReview accepts agent-provided findings only for an existing legacy review.
func (db *DB) MigrateReview(id int64, raw jsontext.Value) error {
	machineID, err := db.GetMachineID()
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := migrateReviewContext(context.Background(), tx, id, raw, machineID); err != nil {
		return err
	}
	return tx.Commit()
}

func migrateReviewContext(ctx context.Context, tx *sql.Tx, id int64, raw jsontext.Value, machineID uuid.UUID) error {
	var current, threshold, jobType string
	var jobID int64
	if err := tx.QueryRowContext(ctx, `SELECT r.structured_output, r.job_id, j.job_type, COALESCE(j.min_severity, '')
 FROM reviews r JOIN review_jobs j ON j.id = r.job_id WHERE r.id = ?`, id).Scan(&current, &jobID, &jobType, &threshold); err != nil {
		return err
	}
	previous, err := structuredreview.Decode(jsontext.Value(current))
	if err != nil {
		return err
	}
	if previous.Legacy == nil {
		return ErrReviewNotLegacy
	}
	doc, err := structuredreview.Decode(raw)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidReviewDocument, err)
	}
	if doc.Legacy != nil {
		return fmt.Errorf("%w: import requires a structured review document", ErrInvalidReviewDocument)
	}
	if jobType == JobTypeSynthesis {
		sources, err := legacySynthesisSourcesContext(ctx, tx, jobID)
		if err != nil {
			return err
		}
		doc.SourceLabels = legacySourceLabels(sources)
		if err := doc.RequireSources(len(doc.SourceLabels)); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidReviewDocument, err)
		}
	}
	raw, err = json.Marshal(doc)
	if err != nil {
		return err
	}
	var verdict any
	if !doc.UnableToReview() {
		verdict = verdictToBool(VerdictFromPassed(doc.Passed(threshold)))
	}
	if _, err := tx.ExecContext(ctx, `UPDATE reviews SET structured_output = ?, output = '', verdict_bool = ?, updated_at = datetime('now'), updated_by_machine_id = ?, synced_at = NULL WHERE id = ?`, string(raw), verdict, machineID, id); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE legacy_reviews SET resolved_at = datetime('now') WHERE uuid = (SELECT uuid FROM reviews WHERE id = ?)`, id)
	return err
}
