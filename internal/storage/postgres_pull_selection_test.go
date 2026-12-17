//go:build postgres

package storage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

const (
	serviceRepo = "git@example.test:team/service.git"
	toolsRepo   = "https://example.test/team/tools"
)

// Interleave both repositories, leaving tools behind the last service cursor.
func seedPullSelection(t *testing.T, pairs int) *integrationEnv {
	t.Helper()
	t.Setenv(syncCursorLookbackEnv, "0s")
	env := newIntegrationEnv(t)
	seedPullHistory(t, env.Pool, 2*pairs)
	_, err := env.Pool.pool.Exec(t.Context(), `UPDATE repos SET identity = $1`, toolsRepo)
	require.NoError(t, err)
	id := createTestRepo(t, env.Pool.Pool(), TestRepoOpts{Identity: "https://example.test/team/service"})
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE review_jobs SET repo_id = $1, prompt = 'selected' WHERE id % 2 = 0`, id)
	require.NoError(t, err)
	return env
}

func (e *integrationEnv) pullWorker(db *DB, repos []string) *SyncWorker {
	e.T.Helper()
	w := NewSyncWorker(db, config.SyncConfig{PostgresURL: e.pgURL, PullRepos: repos})
	_, err := w.connect(5 * time.Second)
	require.NoError(e.T, err)
	e.T.Cleanup(w.pgPool.Close)
	return w
}

func TestIntegration_PullSelection(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := seedPullSelection(t, 101)
	db := env.openDB("pull.db")
	w := env.pullWorker(db, []string{serviceRepo})
	stats, err := w.pullChangesWithStats(t.Context(), w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 101, Reviews: 101, Responses: 101}, stats)
	var prompts, definitions, assignments int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT
		(SELECT count(*) FROM job_content WHERE zstd_decompress(prompt) = 'selected'),
		(SELECT count(*) FROM experiment_definitions),
		(SELECT count(*) FROM experiment_assignments)`).Scan(&prompts, &definitions, &assignments))
	assert.Equal(t, []int{101, 0, 0}, []int{prompts, definitions, assignments})
}

func TestIntegration_PullSelectionChanges(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := seedPullSelection(t, 1)
	ctx := t.Context()
	db := env.openDB("changes.db")
	assert := assert.New(t)
	pull := func(repos []string, want int) {
		t.Helper()
		w := env.pullWorker(db, repos)
		stats, err := w.pullChangesWithStats(ctx, w.pgPool)
		require.NoError(t, err)
		assert.Equal(pushPullStats{Jobs: want, Reviews: want, Responses: want}, stats)
	}
	state := func() map[string]string {
		t.Helper()
		values := make(map[string]string)
		for _, key := range []string{
			SyncStatePullSelection, SyncStateLastJobCursor, SyncStateLastReviewCursor,
			SyncStateLastResponseID, SyncStateLastExperimentAssignmentCursor,
			selectedPullCursor(SyncStateLastJobCursor), selectedPullCursor(SyncStateLastReviewCursor), selectedPullCursor(SyncStateLastResponseID),
		} {
			value, err := db.GetSyncState(key)
			require.NoError(t, err)
			values[key] = value
		}
		return values
	}

	pull([]string{"missing"}, 0)
	pull([]string{serviceRepo}, 1)
	before := state()
	for _, key := range []string{SyncStateLastJobCursor, SyncStateLastReviewCursor, SyncStateLastResponseID} {
		assert.Empty(before[key])
		assert.NotEmpty(before[selectedPullCursor(key)])
	}
	pull([]string{serviceRepo, toolsRepo, "other"}, 2)
	pull([]string{serviceRepo}, 1) // The tools job is now known but still excluded.
	var jobs int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM review_jobs").Scan(&jobs))
	assert.Equal(2, jobs, "narrowing retains local history")

	pull(nil, 2)
	after := state()
	assert.Empty(after[SyncStatePullSelection])
	assert.NotEmpty(after[SyncStateLastExperimentAssignmentCursor])
}

func TestIntegration_PullSelectionVectors(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := seedPullSelection(t, 1)
	ctx := t.Context()
	db := env.openDB("vectors.db")
	w := env.pullWorker(db, []string{serviceRepo})
	keys := make([]SearchVectorKey, 2)
	chunks := []SearchVectorChunk{{Vector: []float32{1}}}
	for i := range keys {
		require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT r.uuid::text FROM reviews r JOIN review_jobs j ON r.job_uuid = j.uuid WHERE j.id = $1`, i+1).Scan(&keys[i].ReviewUUID))
		keys[i].ContentSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		ok, err := w.PublishSearchVectors(ctx, "space", keys[i], chunks)
		require.NoError(t, err)
		require.True(t, ok)
	}
	found, err := w.LookupSearchVectors(ctx, "space", keys)
	require.NoError(t, err)
	assert.Equal(t, map[SearchVectorKey][]SearchVectorChunk{keys[1]: chunks}, found)
}
