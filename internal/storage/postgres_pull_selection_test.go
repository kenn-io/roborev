//go:build postgres

package storage

import (
	"testing"
	"time"
	"uuid"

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
	_, err = env.Pool.pool.Exec(t.Context(), `UPDATE review_jobs SET repo_id = $1, prompt = 'selected', repo_identity_source = 'remote' WHERE id % 2 = 0`, id)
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

func TestIntegration_PullSelectionRemoteSource(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := newIntegrationEnv(t)
	ctx := t.Context()
	var keys []SearchVectorKey
	known := make(map[uuid.UUID]struct{})
	chunks := []SearchVectorChunk{{Vector: []float32{1}}}
	for _, source := range []string{"remote", "explicit", ""} {
		db := env.openDB("push-" + source + ".db")
		repo, err := db.GetOrCreateRepo(env.TmpDir+"/"+source, serviceRepo, source)
		require.NoError(t, err)
		job, err := tryCreateCompletedReviewWithoutCommit(ctx, db, repo.ID)
		require.NoError(t, err)
		known[*job.UUID] = struct{}{}
		_, err = db.AddCommentToJob(job.ID, "test", "comment")
		require.NoError(t, err)
		w := env.pullWorker(db, nil)
		cursor := &pushCursor{}
		stats, err := w.pushChangesWithStats(ctx, w.pgPool, cursor)
		require.NoError(t, err)
		assert.Equal(t, pushPullStats{Jobs: 1, Reviews: 1}, stats)
		stats, err = w.pushChangesWithStats(ctx, w.pgPool, cursor)
		require.NoError(t, err)
		assert.Equal(t, pushPullStats{Responses: 1}, stats)
		var identity, storedSource, reviewUUID string
		require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT r.identity, COALESCE(j.repo_identity_source, ''), rv.uuid::text FROM review_jobs j JOIN repos r ON r.id = j.repo_id JOIN reviews rv ON rv.job_uuid = j.uuid WHERE j.uuid = $1`, *job.UUID).Scan(&identity, &storedSource, &reviewUUID))
		assert.Equal(t, serviceRepo, identity)
		assert.Equal(t, source, storedSource)
		key := SearchVectorKey{ReviewUUID: reviewUUID, ContentSHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}
		ok, err := w.PublishSearchVectors(ctx, "space", key, chunks)
		require.NoError(t, err)
		require.True(t, ok)
		keys = append(keys, key)
	}
	pullDB := env.openDB("selected.db")
	w := env.pullWorker(pullDB, []string{"https://example.test/team/service"})
	machineID, err := pullDB.GetMachineID()
	require.NoError(t, err)
	jobs, jobCursor, err := w.pgPool.PullJobs(ctx, machineID, "", 1)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, "remote", jobs[0].RepoIdentitySource)
	jobs, _, err = w.pgPool.PullJobs(ctx, machineID, jobCursor, 1)
	require.NoError(t, err)
	assert.Empty(t, jobs)
	reviews, reviewCursor, err := w.pgPool.PullReviews(ctx, machineID, known, "", 1)
	require.NoError(t, err)
	require.Len(t, reviews, 1)
	reviews, _, err = w.pgPool.PullReviews(ctx, machineID, known, reviewCursor, 1)
	require.NoError(t, err)
	assert.Empty(t, reviews)
	responses, responseCursor, err := w.pgPool.PullResponses(ctx, machineID, "", 1)
	require.NoError(t, err)
	require.Len(t, responses, 1)
	responses, _, err = w.pgPool.PullResponses(ctx, machineID, responseCursor, 1)
	require.NoError(t, err)
	assert.Empty(t, responses)
	stats, err := w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 1, Reviews: 1, Responses: 1}, stats)
	found, err := w.LookupSearchVectors(ctx, "space", keys)
	require.NoError(t, err)
	assert.Equal(t, map[SearchVectorKey][]SearchVectorChunk{keys[0]: chunks}, found)

	// Exact selection includes all sources, even when the identity looks remote.
	exactDB := env.openDB("exact.db")
	exact := env.pullWorker(exactDB, []string{serviceRepo})
	stats, err = exact.pullChangesWithStats(ctx, exact.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 3, Reviews: 3, Responses: 3}, stats)
}

func TestIntegration_PullSelectionAliasClassificationSwap(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := seedPullSelection(t, 2)
	ctx := t.Context()
	_, err := env.Pool.pool.Exec(ctx, `UPDATE review_jobs SET
		repo_id = (SELECT id FROM repos WHERE identity = 'https://example.test/team/service'),
		repo_identity_source = CASE WHEN id IN (1, 4) THEN 'remote' ELSE NULL END`)
	require.NoError(t, err)
	db := env.openDB("alias-swap.db")
	w := env.pullWorker(db, []string{serviceRepo})
	stats, err := w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 2, Reviews: 2, Responses: 2}, stats)
	_, err = env.Pool.pool.Exec(ctx, `UPDATE review_jobs SET
		repo_identity_source = CASE WHEN id IN (2, 3) THEN 'remote' ELSE NULL END`)
	require.NoError(t, err)
	stats, err = w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 2, Reviews: 2, Responses: 2}, stats)
	var jobs int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM review_jobs`).Scan(&jobs))
	assert.Equal(t, 4, jobs)
}

func TestIntegration_PullSelectionAliasUnclassifiedHigh(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := seedPullSelection(t, 1)
	ctx := t.Context()
	_, err := env.Pool.pool.Exec(ctx, `UPDATE review_jobs SET
		repo_id = (SELECT id FROM repos WHERE identity = 'https://example.test/team/service'),
		repo_identity_source = CASE WHEN id = 1 THEN 'remote' ELSE NULL END`)
	require.NoError(t, err)
	db := env.openDB("alias-high.db")
	w := env.pullWorker(db, []string{serviceRepo})
	stats, err := w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 1, Reviews: 1, Responses: 1}, stats)
	_, err = env.Pool.pool.Exec(ctx, `UPDATE review_jobs SET repo_identity_source = 'remote' WHERE id = 2`)
	require.NoError(t, err)
	stats, err = w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 2, Reviews: 2, Responses: 2}, stats)
}

func TestIntegration_PullSelectionLateAliasClassification(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := seedPullSelection(t, 2)
	ctx := t.Context()
	_, err := env.Pool.pool.Exec(ctx, `UPDATE review_jobs SET repo_identity_source = NULL WHERE id = 2`)
	require.NoError(t, err)
	db := env.openDB("late-alias.db")
	w := env.pullWorker(db, []string{serviceRepo})
	stats, err := w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 1, Reviews: 1, Responses: 1}, stats)
	stats, err = w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{}, stats)

	// An ordinary new unknown job must not replay the old selected history.
	_, err = env.Pool.pool.Exec(ctx, `INSERT INTO review_jobs (uuid, repo_id, git_ref, agent, status, enqueued_at, updated_at, source_machine_id)
		SELECT gen_random_uuid(), repo_id, git_ref, agent, status, now(), now(), source_machine_id FROM review_jobs WHERE id = 2`)
	require.NoError(t, err)
	stats, err = w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{}, stats)

	// A simultaneous new unknown cannot mask an old row becoming remote.
	_, err = env.Pool.pool.Exec(ctx, `UPDATE review_jobs SET repo_identity_source = 'remote' WHERE id = 2`)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(ctx, `INSERT INTO review_jobs (uuid, repo_id, git_ref, agent, status, enqueued_at, updated_at, source_machine_id)
		SELECT gen_random_uuid(), repo_id, git_ref, agent, status, now(), now(), source_machine_id FROM review_jobs WHERE id = 2`)
	require.NoError(t, err)
	stats, err = w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 2, Reviews: 2, Responses: 2}, stats)
	stats, err = w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{}, stats)

	// An upgrade with existing cursors and no marker must replay once.
	require.NoError(t, setSyncState(ctx, db, selectedAliasMarker, ""))
	stats, err = w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 2, Reviews: 2, Responses: 2}, stats)

	// Changes from explicit to remote also make old alias history eligible.
	_, err = env.Pool.pool.Exec(ctx, `UPDATE review_jobs SET repo_identity_source = 'explicit' WHERE id = 2`)
	require.NoError(t, err)
	_, err = w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(ctx, `UPDATE review_jobs SET repo_identity_source = 'remote' WHERE id = 2`)
	require.NoError(t, err)
	stats, err = w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 2, Reviews: 2, Responses: 2}, stats)

	require.NoError(t, w.clearPullCursors(ctx))
	marker, err := getSyncState(ctx, db, selectedAliasMarker)
	require.NoError(t, err)
	assert.Empty(t, marker)
}

func TestIntegration_PullSelectionAliasMarkerAndPause(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL schema
	env := seedPullSelection(t, 2)
	ctx := t.Context()
	db := env.openDB("marker.db")
	exact := env.pullWorker(db, []string{"https://example.test/team/service"})
	_, err := exact.pullChangesWithStats(ctx, exact.pgPool)
	require.NoError(t, err)
	marker, err := getSyncState(ctx, db, selectedAliasMarker)
	require.NoError(t, err)
	assert.Empty(t, marker)

	_, err = env.Pool.pool.Exec(ctx, `UPDATE review_jobs SET repo_identity_source = NULL WHERE id = 2`)
	require.NoError(t, err)
	w := env.pullWorker(db, []string{serviceRepo})
	stats, err := w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 1, Reviews: 1, Responses: 1}, stats)
	cursor, err := getSyncState(ctx, db, selectedPullCursor(SyncStateLastJobCursor))
	require.NoError(t, err)

	pause := env.pullWorker(db, []string{})
	_, err = pause.pullChangesWithStats(ctx, pause.pgPool)
	require.NoError(t, err)
	after, err := getSyncState(ctx, db, selectedPullCursor(SyncStateLastJobCursor))
	require.NoError(t, err)
	assert.Equal(t, cursor, after)
	_, err = env.Pool.pool.Exec(ctx, `UPDATE review_jobs SET repo_identity_source = 'remote' WHERE id = 2`)
	require.NoError(t, err)
	_, err = env.Pool.pool.Exec(ctx, `INSERT INTO review_jobs (uuid, repo_id, git_ref, agent, status, enqueued_at, updated_at, source_machine_id, repo_identity_source)
		SELECT gen_random_uuid(), repo_id, git_ref, agent, status, now(), now(), source_machine_id, 'remote' FROM review_jobs WHERE id = 2`)
	require.NoError(t, err)
	stats, err = w.pullChangesWithStats(ctx, w.pgPool)
	require.NoError(t, err)
	assert.Equal(t, pushPullStats{Jobs: 3, Reviews: 2, Responses: 2}, stats)

	for _, invalid := range []string{`{"V":99}`, `{broken`} {
		require.NoError(t, setSyncState(ctx, db, selectedAliasMarker, invalid))
		stats, err = w.pullChangesWithStats(ctx, w.pgPool)
		require.NoError(t, err)
		assert.Equal(t, pushPullStats{Jobs: 3, Reviews: 2, Responses: 2}, stats)
	}
}
