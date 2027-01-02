package storage

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"
	"uuid"
)

const (
	ReviewUnitJob   = "job"
	ReviewUnitPanel = "panel"
)

// ExperimentAssignmentInput contains the immutable definition and assignment
// selected before a review unit is enqueued.
type ExperimentAssignmentInput struct {
	ExperimentID        string
	DefinitionHash      string
	DefinitionJSON      string
	Arm                 string
	SubjectHash         string
	EffectiveConfigHash string
	EffectiveConfigJSON string
}

// ExperimentAssignment is the structured attribution projected with reviews
// and exports. DefinitionJSON is intentionally not exposed.
type ExperimentAssignment struct {
	ID                  string `json:"id"`
	Arm                 string `json:"arm"`
	SubjectHash         string `json:"subject_hash"`
	DefinitionHash      string `json:"definition_hash"`
	EffectiveConfigHash string `json:"effective_config_hash"`
}

type SyncableExperimentDefinition struct {
	ExperimentID    string
	DefinitionHash  string
	DefinitionJSON  string
	FirstSeenAt     time.Time
	SourceMachineID uuid.UUID
}

type SyncableExperimentAssignment struct {
	ReviewUnitKind      string
	ReviewUnitUUID      uuid.UUID
	ExperimentID        string
	Arm                 string
	SubjectHash         string
	EffectiveConfigHash string
	EffectiveConfigJSON string
	AssignedAt          time.Time
	SourceMachineID     uuid.UUID
}

type experimentStore interface {
	Execer
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func ValidateExperimentAssignment(
	kind string, unitUUID uuid.UUID, experimentID, arm, subjectHash,
	effectiveConfigHash, effectiveConfigJSON string,
) error {
	if kind != ReviewUnitJob && kind != ReviewUnitPanel {
		return fmt.Errorf("invalid experiment review unit kind %q", kind)
	}
	if unitUUID == uuid.Nil() || experimentID == "" || subjectHash == "" ||
		effectiveConfigHash == "" || effectiveConfigJSON == "" {
		return errors.New("incomplete experiment assignment")
	}
	if arm != "default" && arm != "experiment" {
		return fmt.Errorf("invalid experiment arm %q", arm)
	}
	return nil
}

// ErrExperimentDefinitionConflict reports that a synced experiment definition
// differs from the definition already stored under the same experiment ID.
var ErrExperimentDefinitionConflict = errors.New("experiment definition conflict")

// ExperimentDefinitionConflict reports a change to an experiment already in use.
func ExperimentDefinitionConflict(id string) error {
	return fmt.Errorf("%w for %q: its settings changed after it was first used; restore them or use a new experiment ID", ErrExperimentDefinitionConflict, id)
}

func InsertExperimentAssignmentTx(
	ctx context.Context,
	exec experimentStore,
	kind string,
	unitUUID uuid.UUID,
	assignment *ExperimentAssignmentInput,
	machineID uuid.UUID,
	now time.Time,
) error {
	if assignment == nil {
		return nil
	}
	if assignment.DefinitionHash == "" || assignment.DefinitionJSON == "" {
		return errors.New("incomplete experiment assignment")
	}
	if err := ValidateExperimentAssignment(
		kind, unitUUID, assignment.ExperimentID, assignment.Arm,
		assignment.SubjectHash, assignment.EffectiveConfigHash,
		assignment.EffectiveConfigJSON,
	); err != nil {
		return err
	}
	nowText := now.Format(time.RFC3339)
	if _, err := exec.ExecContext(ctx, `
		INSERT INTO experiment_definitions (
			experiment_id, definition_hash, definition_json, first_seen_at, source_machine_id
		) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(experiment_id) DO NOTHING`,
		assignment.ExperimentID, assignment.DefinitionHash, assignment.DefinitionJSON, nowText, machineID,
	); err != nil {
		return fmt.Errorf("store experiment definition: %w", err)
	}
	var storedHash string
	if err := exec.QueryRowContext(ctx,
		`SELECT definition_hash FROM experiment_definitions WHERE experiment_id = ?`,
		assignment.ExperimentID,
	).Scan(&storedHash); err != nil {
		return fmt.Errorf("read experiment definition: %w", err)
	}
	if storedHash != assignment.DefinitionHash {
		return ExperimentDefinitionConflict(assignment.ExperimentID)
	}

	var existingID, existingArm, existingSubject, existingConfig, existingConfigJSON string
	err := exec.QueryRowContext(ctx, `
		SELECT experiment_id, arm, subject_hash, effective_config_hash,
		       effective_config_json
		FROM experiment_assignments
		WHERE review_unit_kind = ? AND review_unit_uuid = ?
		LIMIT 1`, kind, unitUUID).Scan(
		&existingID, &existingArm, &existingSubject, &existingConfig,
		&existingConfigJSON)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read experiment assignment: %w", err)
	}
	if err == nil && (existingID != assignment.ExperimentID ||
		existingArm != assignment.Arm || existingSubject != assignment.SubjectHash ||
		existingConfig != assignment.EffectiveConfigHash ||
		existingConfigJSON != assignment.EffectiveConfigJSON) {
		return fmt.Errorf("conflicting experiment assignment for %s/%s", kind, unitUUID)
	}
	if _, err := exec.ExecContext(ctx, `
		INSERT INTO experiment_assignments (
			review_unit_kind, review_unit_uuid, experiment_id, arm, subject_hash,
			effective_config_hash, effective_config_json, assigned_at, source_machine_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(review_unit_kind, review_unit_uuid, experiment_id) DO NOTHING`,
		kind, unitUUID, assignment.ExperimentID, assignment.Arm, assignment.SubjectHash,
		assignment.EffectiveConfigHash, assignment.EffectiveConfigJSON, nowText, machineID,
	); err != nil {
		return fmt.Errorf("store experiment assignment: %w", err)
	}
	return nil
}

// GetExperimentAssignments returns immutable attribution for one review unit.
func (db *DB) GetExperimentAssignments(kind string, unitUUID uuid.UUID) ([]ExperimentAssignment, error) {
	return db.getExperimentAssignmentsContext(context.Background(), kind, unitUUID)
}

func (db *DB) getExperimentAssignmentsContext(ctx context.Context, kind string, unitUUID uuid.UUID) ([]ExperimentAssignment, error) {
	if unitUUID == uuid.Nil() {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, `
		SELECT a.experiment_id, a.arm, a.subject_hash, d.definition_hash,
		       a.effective_config_hash
		FROM experiment_assignments a
		JOIN experiment_definitions d ON d.experiment_id = a.experiment_id
		WHERE a.review_unit_kind = ? AND a.review_unit_uuid = ?
		ORDER BY a.experiment_id`, kind, unitUUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var assignments []ExperimentAssignment
	for rows.Next() {
		var assignment ExperimentAssignment
		if err := rows.Scan(
			&assignment.ID, &assignment.Arm, &assignment.SubjectHash,
			&assignment.DefinitionHash, &assignment.EffectiveConfigHash,
		); err != nil {
			return nil, err
		}
		assignments = append(assignments, assignment)
	}
	return assignments, rows.Err()
}

// ExperimentUnit identifies one review unit that can hold assignments.
type ExperimentUnit struct {
	Kind string
	UUID string
}

// JobExperimentUnit returns the unit that carries a job's assignments: the
// panel run when the job belongs to one, and the job itself otherwise.
func JobExperimentUnit(jobUUID uuid.UUID, panelRunUUID sql.Null[uuid.UUID]) ExperimentUnit {
	if panelRunUUID.Valid && panelRunUUID.V != uuid.Nil() {
		return ExperimentUnit{ReviewUnitPanel, panelRunUUID.V.String()}
	}
	return ExperimentUnit{ReviewUnitJob, jobUUID.String()}
}

// ExperimentAssignmentsByUnit reads the assignments of many review units in
// one query, ordered by experiment ID within each unit. Units without an
// assignment have no entry.
func ExperimentAssignmentsByUnit(ctx context.Context, q Querier, units []ExperimentUnit) (map[ExperimentUnit][]ExperimentAssignment, error) {
	if len(units) == 0 {
		return nil, nil
	}
	uuids := make([]string, len(units))
	for i, unit := range units {
		uuids[i] = unit.UUID
	}
	list, err := json.Marshal(uuids)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `
		SELECT a.review_unit_kind, a.review_unit_uuid, a.experiment_id, a.arm,
		       a.subject_hash, d.definition_hash, a.effective_config_hash
		FROM experiment_assignments a
		JOIN experiment_definitions d ON d.experiment_id = a.experiment_id
		WHERE a.review_unit_kind IN ('`+ReviewUnitJob+`', '`+ReviewUnitPanel+`')
		  AND a.review_unit_uuid IN (SELECT value FROM json_each(?))
		ORDER BY a.review_unit_kind, a.review_unit_uuid, a.experiment_id`, string(list))
	if err != nil {
		return nil, fmt.Errorf("query experiment assignments: %w", err)
	}
	defer rows.Close()
	assignments := make(map[ExperimentUnit][]ExperimentAssignment)
	for rows.Next() {
		var unit ExperimentUnit
		var assignment ExperimentAssignment
		if err := rows.Scan(&unit.Kind, &unit.UUID,
			&assignment.ID, &assignment.Arm, &assignment.SubjectHash,
			&assignment.DefinitionHash, &assignment.EffectiveConfigHash,
		); err != nil {
			return nil, fmt.Errorf("scan experiment assignment: %w", err)
		}
		assignments[unit] = append(assignments[unit], assignment)
	}
	return assignments, rows.Err()
}

// GetExperimentAssignmentInputForJobUUID returns the persisted assignment and
// immutable definition needed when the same review is re-enqueued. Nil means
// the review was not enrolled.
func (db *DB) GetExperimentAssignmentInputForJobUUID(jobUUID uuid.UUID) (*ExperimentAssignmentInput, error) {
	if jobUUID == uuid.Nil() {
		return nil, nil
	}
	var panelRunUUID sql.Null[uuid.UUID]
	if err := db.QueryRow(`SELECT NULLIF(panel_run_uuid, '') FROM review_jobs WHERE uuid = ?`,
		jobUUID).Scan(&panelRunUUID); err != nil {
		return nil, err
	}
	kind, unitUUID := ReviewUnitJob, jobUUID
	if panelRunUUID.Valid {
		kind, unitUUID = ReviewUnitPanel, panelRunUUID.V
	}
	var assignment ExperimentAssignmentInput
	err := db.QueryRow(`
		SELECT a.experiment_id, d.definition_hash, d.definition_json, a.arm,
		       a.subject_hash, a.effective_config_hash, a.effective_config_json
		FROM experiment_assignments a
		JOIN experiment_definitions d ON d.experiment_id = a.experiment_id
		WHERE a.review_unit_kind = ? AND a.review_unit_uuid = ?
		ORDER BY a.experiment_id
		LIMIT 1`, kind, unitUUID).Scan(
		&assignment.ExperimentID, &assignment.DefinitionHash,
		&assignment.DefinitionJSON, &assignment.Arm, &assignment.SubjectHash,
		&assignment.EffectiveConfigHash, &assignment.EffectiveConfigJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &assignment, nil
}

func (db *DB) attachExperimentAssignments(job *ReviewJob) error {
	return db.attachExperimentAssignmentsContext(context.Background(), job)
}

func (db *DB) attachExperimentAssignmentsContext(ctx context.Context, job *ReviewJob) error {
	if job == nil {
		return nil
	}
	if job.UUID == nil {
		return nil
	}
	kind, unitUUID := ReviewUnitJob, *job.UUID
	if job.PanelRunUUID != nil {
		kind, unitUUID = ReviewUnitPanel, *job.PanelRunUUID
	}
	assignments, err := db.getExperimentAssignmentsContext(ctx, kind, unitUUID)
	if err != nil {
		return err
	}
	job.Experiments = assignments
	return nil
}

func (db *DB) AttachPanelExperimentAssignments(members []*ReviewJob, synthesis *ReviewJob) error {
	if synthesis == nil || synthesis.PanelRunUUID == nil {
		return nil
	}
	assignments, err := db.GetExperimentAssignments(ReviewUnitPanel, *synthesis.PanelRunUUID)
	if err != nil {
		return err
	}
	synthesis.Experiments = assignments
	for _, member := range members {
		member.Experiments = append([]ExperimentAssignment(nil), assignments...)
	}
	return nil
}

func (db *DB) AttachExperimentAssignmentsToJobs(jobs []ReviewJob) error {
	type cacheKey struct {
		kind string
		uuid uuid.UUID
	}
	cache := make(map[cacheKey][]ExperimentAssignment)
	for i := range jobs {
		if jobs[i].UUID == nil {
			continue
		}
		kind, unitUUID := ReviewUnitJob, *jobs[i].UUID
		if jobs[i].PanelRunUUID != nil {
			kind, unitUUID = ReviewUnitPanel, *jobs[i].PanelRunUUID
		}
		key := cacheKey{kind: kind, uuid: unitUUID}
		assignments, ok := cache[key]
		if !ok {
			var err error
			assignments, err = db.GetExperimentAssignments(kind, unitUUID)
			if err != nil {
				return err
			}
			cache[key] = assignments
		}
		jobs[i].Experiments = append([]ExperimentAssignment(nil), assignments...)
	}
	return nil
}

func (db *DB) GetExperimentDefinitionsToSync(machineID uuid.UUID) ([]SyncableExperimentDefinition, error) {
	rows, err := db.Query(`
		SELECT d.experiment_id, d.definition_hash, d.definition_json,
		       d.first_seen_at, d.source_machine_id
		FROM experiment_definitions d
		WHERE d.synced_at IS NULL
		  AND (d.source_machine_id = ? OR EXISTS (
		      SELECT 1
		      FROM experiment_assignments a
		      WHERE a.experiment_id = d.experiment_id
		        AND a.source_machine_id = ?
		        AND a.synced_at IS NULL
		  ))
		ORDER BY d.experiment_id`, machineID, machineID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var definitions []SyncableExperimentDefinition
	for rows.Next() {
		var definition SyncableExperimentDefinition
		var firstSeen string
		if err := rows.Scan(&definition.ExperimentID, &definition.DefinitionHash,
			&definition.DefinitionJSON, &firstSeen, &definition.SourceMachineID); err != nil {
			return nil, err
		}
		definition.FirstSeenAt = ParseSQLiteTime(firstSeen)
		definitions = append(definitions, definition)
	}
	return definitions, rows.Err()
}

// ExperimentAssignmentCursor identifies the last scanned row in
// GetExperimentAssignmentsToSyncAfter and GetAllExperimentAssignmentsToSyncAfter.
type ExperimentAssignmentCursor struct {
	AssignedAt     string
	ReviewUnitKind string
	ReviewUnitUUID uuid.UUID
	ExperimentID   string
}

// GetAllExperimentDefinitionsToSync returns all unsynced experiment definitions
// across all machines, used only by an explicit cross-machine push.
func (db *DB) GetAllExperimentDefinitionsToSync() ([]SyncableExperimentDefinition, error) {
	rows, err := db.Query(`
		SELECT experiment_id, definition_hash, definition_json,
		       first_seen_at, source_machine_id
		FROM experiment_definitions
		WHERE synced_at IS NULL
		ORDER BY experiment_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var definitions []SyncableExperimentDefinition
	for rows.Next() {
		var definition SyncableExperimentDefinition
		var firstSeen string
		if err := rows.Scan(&definition.ExperimentID, &definition.DefinitionHash,
			&definition.DefinitionJSON, &firstSeen, &definition.SourceMachineID); err != nil {
			return nil, err
		}
		definition.FirstSeenAt = ParseSQLiteTime(firstSeen)
		definitions = append(definitions, definition)
	}
	return definitions, rows.Err()
}

// GetExperimentAssignmentsToSync returns this machine's oldest unsynced
// assignments, at most limit of them.
func (db *DB) GetExperimentAssignmentsToSync(ctx context.Context, machineID uuid.UUID, limit int) ([]SyncableExperimentAssignment, error) {
	assignments, _, err := db.GetExperimentAssignmentsToSyncAfter(ctx, machineID, nil, limit)
	return assignments, err
}

// GetExperimentAssignmentsToSyncAfter returns this machine's oldest unsynced
// assignments strictly after cursor, at most limit of them, along with the
// cursor for the last returned row.
func (db *DB) GetExperimentAssignmentsToSyncAfter(
	ctx context.Context, machineID uuid.UUID, after *ExperimentAssignmentCursor, limit int,
) ([]SyncableExperimentAssignment, *ExperimentAssignmentCursor, error) {
	var rows *sql.Rows
	var err error
	if after == nil {
		rows, err = db.QueryContext(ctx, `
			SELECT review_unit_kind, review_unit_uuid, experiment_id, arm, subject_hash,
			       effective_config_hash, effective_config_json, assigned_at, source_machine_id
			FROM experiment_assignments
			WHERE source_machine_id = ? AND synced_at IS NULL
			ORDER BY assigned_at, review_unit_kind, review_unit_uuid, experiment_id
			LIMIT ?`, machineID, limit)
	} else {
		rows, err = db.QueryContext(ctx, `
			SELECT review_unit_kind, review_unit_uuid, experiment_id, arm, subject_hash,
			       effective_config_hash, effective_config_json, assigned_at, source_machine_id
			FROM experiment_assignments
			WHERE source_machine_id = ? AND synced_at IS NULL
			  AND (assigned_at, review_unit_kind, review_unit_uuid, experiment_id) > (?, ?, ?, ?)
			ORDER BY assigned_at, review_unit_kind, review_unit_uuid, experiment_id
			LIMIT ?`, machineID, after.AssignedAt, after.ReviewUnitKind, after.ReviewUnitUUID, after.ExperimentID, limit)
	}
	if err != nil {
		return nil, after, err
	}
	defer rows.Close()
	var assignments []SyncableExperimentAssignment
	next := after
	for rows.Next() {
		var assignment SyncableExperimentAssignment
		var assignedAt string
		if err := rows.Scan(&assignment.ReviewUnitKind, &assignment.ReviewUnitUUID,
			&assignment.ExperimentID, &assignment.Arm, &assignment.SubjectHash,
			&assignment.EffectiveConfigHash, &assignment.EffectiveConfigJSON,
			&assignedAt, &assignment.SourceMachineID); err != nil {
			return nil, after, err
		}
		assignment.AssignedAt = ParseSQLiteTime(assignedAt)
		assignments = append(assignments, assignment)
		next = &ExperimentAssignmentCursor{
			AssignedAt:     assignedAt,
			ReviewUnitKind: assignment.ReviewUnitKind,
			ReviewUnitUUID: assignment.ReviewUnitUUID,
			ExperimentID:   assignment.ExperimentID,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, after, err
	}
	return assignments, next, nil
}

// GetAllExperimentAssignmentsToSyncAfter returns the oldest unsynced experiment
// assignments across all machines strictly after cursor, at most limit of them,
// along with the cursor for the last returned row. Used only by an explicit
// cross-machine push.
func (db *DB) GetAllExperimentAssignmentsToSyncAfter(
	ctx context.Context, after *ExperimentAssignmentCursor, limit int,
) ([]SyncableExperimentAssignment, *ExperimentAssignmentCursor, error) {
	var rows *sql.Rows
	var err error
	if after == nil {
		rows, err = db.QueryContext(ctx, `
			SELECT review_unit_kind, review_unit_uuid, experiment_id, arm, subject_hash,
			       effective_config_hash, effective_config_json, assigned_at, source_machine_id
			FROM experiment_assignments
			WHERE synced_at IS NULL
			ORDER BY assigned_at, review_unit_kind, review_unit_uuid, experiment_id
			LIMIT ?`, limit)
	} else {
		rows, err = db.QueryContext(ctx, `
			SELECT review_unit_kind, review_unit_uuid, experiment_id, arm, subject_hash,
			       effective_config_hash, effective_config_json, assigned_at, source_machine_id
			FROM experiment_assignments
			WHERE synced_at IS NULL
			  AND (assigned_at, review_unit_kind, review_unit_uuid, experiment_id) > (?, ?, ?, ?)
			ORDER BY assigned_at, review_unit_kind, review_unit_uuid, experiment_id
			LIMIT ?`, after.AssignedAt, after.ReviewUnitKind, after.ReviewUnitUUID, after.ExperimentID, limit)
	}
	if err != nil {
		return nil, after, err
	}
	defer rows.Close()
	var assignments []SyncableExperimentAssignment
	next := after
	for rows.Next() {
		var assignment SyncableExperimentAssignment
		var assignedAt string
		if err := rows.Scan(&assignment.ReviewUnitKind, &assignment.ReviewUnitUUID,
			&assignment.ExperimentID, &assignment.Arm, &assignment.SubjectHash,
			&assignment.EffectiveConfigHash, &assignment.EffectiveConfigJSON,
			&assignedAt, &assignment.SourceMachineID); err != nil {
			return nil, after, err
		}
		assignment.AssignedAt = ParseSQLiteTime(assignedAt)
		assignments = append(assignments, assignment)
		next = &ExperimentAssignmentCursor{
			AssignedAt:     assignedAt,
			ReviewUnitKind: assignment.ReviewUnitKind,
			ReviewUnitUUID: assignment.ReviewUnitUUID,
			ExperimentID:   assignment.ExperimentID,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, after, err
	}
	return assignments, next, nil
}

func (db *DB) MarkExperimentDefinitionSynced(id string) error {
	_, err := db.Exec(`UPDATE experiment_definitions SET synced_at = ? WHERE experiment_id = ?`,
		time.Now().UTC().Format(time.RFC3339), id)
	return err
}

// MarkExperimentAssignmentsSynced records that PostgreSQL holds assignments and
// returns how many rows it marked.
func (db *DB) MarkExperimentAssignmentsSynced(ctx context.Context, assignments []SyncableExperimentAssignment) (int64, error) {
	if len(assignments) == 0 {
		return 0, nil
	}
	keys := make([][3]any, len(assignments))
	for i, a := range assignments {
		keys[i] = [3]any{a.ReviewUnitKind, a.ReviewUnitUUID, a.ExperimentID}
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return 0, err
	}
	result, err := db.ExecContext(ctx, `
		UPDATE experiment_assignments SET synced_at = ?
		WHERE (review_unit_kind, review_unit_uuid, experiment_id) IN (
			SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]'), json_extract(value, '$[2]')
			FROM json_each(?))`,
		time.Now().UTC().Format(time.RFC3339), string(encoded))
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (db *DB) UpsertPulledExperimentDefinition(ctx context.Context, definition SyncableExperimentDefinition) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO experiment_definitions (
			experiment_id, definition_hash, definition_json, first_seen_at,
			source_machine_id, synced_at
		) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(experiment_id) DO NOTHING`,
		definition.ExperimentID, definition.DefinitionHash, definition.DefinitionJSON,
		definition.FirstSeenAt.Format(time.RFC3339), definition.SourceMachineID,
		time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	var storedHash string
	if err := db.QueryRowContext(ctx, `SELECT definition_hash FROM experiment_definitions WHERE experiment_id = ?`,
		definition.ExperimentID).Scan(&storedHash); err != nil {
		return err
	}
	if storedHash != definition.DefinitionHash {
		return fmt.Errorf("%w for %q", ErrExperimentDefinitionConflict, definition.ExperimentID)
	}
	return nil
}
