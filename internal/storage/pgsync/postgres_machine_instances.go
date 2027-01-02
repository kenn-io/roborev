package pgsync

import (
	"context"
	"fmt"
	"log"
	"uuid"
)

// Machine instance tracking lets syncing daemons detect when two active
// daemons share the same machine_id (for example after copying reviews.db to
// another host).
//
// The table is created outside pgSchemaVersion on purpose: bumping the version
// would make older daemons refuse the database, while they ignore an extra
// table. Each row references machines(machine_id) so deleting a machine cleans
// up its tracking row automatically.
const machineInstancesDDL = `CREATE TABLE IF NOT EXISTS machine_instances (
	machine_id UUID PRIMARY KEY REFERENCES machines(machine_id) ON DELETE CASCADE,
	active_instance_id UUID NOT NULL,
	last_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	duplicate_detected_at TIMESTAMPTZ
)`

// ensureMachineInstancesSchema creates the machine instance tracking table.
// A role without CREATE privilege only loses duplicate-ID warnings, so failure
// is logged, not fatal.
func (p *PgPool) ensureMachineInstancesSchema(ctx context.Context) {
	if _, err := p.pool.Exec(ctx, machineInstancesDDL); err != nil {
		log.Printf("Sync: duplicate machine ID detection unavailable: %v", err)
	}
}

// machineInstancesOptionalError reports whether err means this database user
// cannot access the optional machine_instances table (missing table or
// insufficient privilege). Sync continues without duplicate-ID warnings in
// either case.
func machineInstancesOptionalError(err error) bool {
	code, ok := isPgError(err)
	return ok && (code == "42P01" || code == "42501")
}

// RegisterMachineInstance registers the machine and claims active_instance_id
// on daemon connect without tripping duplicate detection (so normal restarts
// stay quiet), and reports whether a duplicate machine ID was recently seen.
func (p *PgPool) RegisterMachineInstance(ctx context.Context, machineID uuid.UUID, name string, instanceID uuid.UUID) (bool, error) {
	if err := p.RegisterMachine(ctx, machineID, name); err != nil {
		return false, err
	}
	var duplicate bool
	err := p.pool.QueryRow(ctx, `
		INSERT INTO machine_instances (machine_id, active_instance_id, last_seen_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (machine_id) DO UPDATE SET
			active_instance_id = EXCLUDED.active_instance_id,
			last_seen_at = NOW()
		RETURNING duplicate_detected_at IS NOT NULL
			AND duplicate_detected_at >= NOW() - INTERVAL '24 hours'
	`, machineID, instanceID).Scan(&duplicate)
	if err != nil {
		if machineInstancesOptionalError(err) {
			return false, nil
		}
		return false, fmt.Errorf("register machine instance: %w", err)
	}
	return duplicate, nil
}

// TouchMachineInstance verifies this running daemon still owns
// active_instance_id for machineID. If another active daemon with the same
// machine_id replaced it within the last 24 hours, duplicate_detected_at is
// recorded so both machines warn in sync status for 24h.
func (p *PgPool) TouchMachineInstance(ctx context.Context, machineID uuid.UUID, name string, instanceID uuid.UUID) (bool, error) {
	if err := p.RegisterMachine(ctx, machineID, name); err != nil {
		return false, err
	}
	var duplicate bool
	err := p.pool.QueryRow(ctx, `
		INSERT INTO machine_instances (machine_id, active_instance_id, last_seen_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (machine_id) DO UPDATE SET
			duplicate_detected_at = CASE
				WHEN machine_instances.active_instance_id <> EXCLUDED.active_instance_id
				 AND machine_instances.last_seen_at >= NOW() - INTERVAL '24 hours'
				THEN NOW()
				ELSE machine_instances.duplicate_detected_at
			END,
			active_instance_id = EXCLUDED.active_instance_id,
			last_seen_at = NOW()
		RETURNING duplicate_detected_at IS NOT NULL
			AND duplicate_detected_at >= NOW() - INTERVAL '24 hours'
	`, machineID, instanceID).Scan(&duplicate)
	if err != nil {
		if machineInstancesOptionalError(err) {
			return false, nil
		}
		return false, fmt.Errorf("touch machine instance: %w", err)
	}
	return duplicate, nil
}
