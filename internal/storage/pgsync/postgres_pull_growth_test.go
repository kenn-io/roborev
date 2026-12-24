//go:build postgres

package pgsync

import (
	"context"
	"fmt"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/growthtest"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/testutil"
)

func BenchmarkIntegration_FirstPull(b *testing.B) {
	for _, size := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("reviews=%d", size), func(b *testing.B) {
			env := newIntegrationEnv(b)
			seedPullHistory(b, env.Pool, size)
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				db := testutil.OpenTestDB(b)
				worker := NewSyncWorker(db, config.SyncConfig{})
				b.StartTimer()
				_, err := worker.pullChangesWithStats(b.Context(), env.Pool)
				b.StopTimer()
				require.NoError(b, err)
				require.NoError(b, db.Close())
			}
		})
	}
}

// Count executed PostgreSQL work across every page of a first pull. This
// isolates repeated cursor scans from the SQLite writes in the full pull.
func TestIntegration_FirstPullQueryGrowth(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	var cost float64
	growthtest.Run(t, growthtest.Check{
		Small: 1000, Large: 10000,
		MaxRatio: 20,
		Floor:    1000,
		Measure: func(run, _ func()) float64 {
			run()
			return cost
		},
		Build: func(_ testing.TB, size int) (func(), func()) {
			pool := newIntegrationEnv(t).Pool
			seedPullHistory(t, pool, size)
			ctx := t.Context()
			tx, probes := preparePullPlans(t, pool)
			// Use fixture page boundaries to explain every first-pull page.
			cursors := make([][]string, len(probes))
			for i, probe := range probes {
				cursors[i] = []string{"'1970-01-01T00:00:00Z', 0"}
				rows, err := tx.Query(ctx, fmt.Sprintf("SELECT %s, id FROM %s ORDER BY %s, id", probe.column, probe.table, probe.column))
				require.NoError(t, err)
				count := 0
				for rows.Next() {
					var updated time.Time
					var id int64
					require.NoError(t, rows.Scan(&updated, &id))
					count++
					if count%100 == 0 && count < size {
						cursors[i] = append(cursors[i], fmt.Sprintf("'%s', %d", updated.Format(time.RFC3339Nano), id))
					}
				}
				rows.Close()
				require.NoError(t, rows.Err())
				require.Equal(t, size, count, probe.name)
			}
			machineID := uuid.New()
			return func() {
				defer func() { require.NoError(t, tx.Rollback(context.WithoutCancel(ctx))) }()
				var totalWork float64
				for i, probe := range probes {
					var returned float64
					for _, cursor := range cursors[i] {
						raw := probe.explain(t, tx, machineID, cursor)
						rows, work := pullPlanWork(t, raw)
						require.InDelta(t, 100, rows, 0, probe.name)
						returned += rows
						totalWork += work
					}
					require.InDelta(t, size, returned, 0, probe.name)
				}
				cost = totalWork
			}, nil
		},
	})
}
