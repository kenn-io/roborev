//go:build postgres

package storage

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

// Use another database on the same disposable server, so even unqualified
// queries and independent worker connections see a genuinely separate hub.
func additionalSyncHub(t *testing.T, env *integrationEnv) *integrationEnv {
	t.Helper()
	ctx := t.Context()
	u, err := url.Parse(env.pgURL)
	require.NoError(t, err)
	name := fmt.Sprintf("hub_%s", uuid.New())
	quoted := pgx.Identifier{name}.Sanitize()
	_, err = env.Pool.pool.Exec(ctx, "CREATE DATABASE "+quoted)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42501" {
		t.Skip("multi-hub integration requires PostgreSQL CREATEDB privilege")
	}
	require.NoError(t, err)
	t.Cleanup(func() {
		// Cleanup runs after the test context is canceled and workers stop.
		_, err := env.Pool.pool.Exec(context.WithoutCancel(ctx), "DROP DATABASE "+quoted)
		require.NoError(t, err)
	})
	u.Path = "/" + name
	pool, err := NewPgPool(ctx, u.String(), DefaultPgPoolConfig())
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, pool.EnsureSchema(ctx))
	return &integrationEnv{T: t, Pool: pool, pgURL: u.String()}
}

func TestIntegrationNamedSyncTargets(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL test schema
	ctx := t.Context()
	a := assert.New(t)
	first := newIntegrationEnv(t)
	second := additionalSyncHub(t, first)
	replacement := additionalSyncHub(t, first)
	h, cfg, _ := targetFixture(t)
	db := h.db
	one, two := cfg.Targets["one"], cfg.Targets["two"]
	one.PostgresURL, two.PostgresURL = first.pgURL, second.pgURL
	cfg.Targets["one"], cfg.Targets["two"] = one, two
	start := func(w *SyncWorker) *SyncWorker {
		t.Helper()
		require.NoError(t, w.SetSkipInitialSync(true))
		require.NoError(t, w.Start())
		t.Cleanup(w.Stop)
		return w
	}
	publish := func(w *SyncWorker, jobs, reviews, comments int) {
		t.Helper()
		stats, err := w.SyncNow()
		require.NoError(t, err)
		a.Equal(&SyncStats{PushedJobs: jobs, PushedReviews: reviews, PushedResponses: comments}, stats)
	}
	require.NoError(t, db.SetSyncState(SyncStateLastJobCursor, "preserve"))
	job := h.createCompletedJob("first")
	_, err := db.AddCommentToJob(job.ID, "author", "first")
	require.NoError(t, err)
	h.createCompletedJob("unchanged")
	original := h.repo
	h.repo, err = db.GetOrCreateRepo(t.TempDir(), "repo-two")
	require.NoError(t, err)
	other := h.createCompletedJob("second")
	_, err = db.AddCommentToJob(other.ID, "author", "second")
	require.NoError(t, err)
	h.repo, err = db.GetOrCreateRepo(t.TempDir(), "unlisted")
	require.NoError(t, err)
	h.createCompletedJob("private")
	h.repo = original

	// One connection is retrying while the other makes progress.
	t.Setenv("TEST_NAMED_SYNC_URL", "postgres://127.0.0.1:0/test?sslmode=disable")
	two.PostgresURL = "${TEST_NAMED_SYNC_URL}"
	cfg.Targets["two"] = two
	right := NewTargetSyncWorker(db, cfg, "two")
	require.NoError(t, right.Start())
	t.Cleanup(right.Stop)
	_, err = right.SyncNow()
	require.Error(t, err)
	a.False(right.Paused())
	left := start(NewTargetSyncWorker(db, cfg, "one"))
	publish(left, 2, 2, 1)
	t.Setenv("TEST_NAMED_SYNC_URL", second.pgURL)
	// Wait for the background retry and committed PostgreSQL child row.
	waitCondition(t, 10*time.Second, "second target retries", func() (bool, error) {
		var count int
		err := second.Pool.pool.QueryRow(ctx, "SELECT count(*) FROM responses").Scan(&count)
		return count == 1, err
	})
	right.Stop()
	require.NoError(t, right.Start())
	publish(right, 0, 0, 0)
	for i, env := range []*integrationEnv{first, second} {
		env.assertPgCount("repos", 1)
		env.assertPgCount("commits", 2-i)
		env.assertPgCount("review_jobs", 2-i)
		env.assertPgCount("reviews", 2-i)
		env.assertPgCount("responses", 1)
		var identity, ref, response string
		require.NoError(t, env.Pool.pool.QueryRow(ctx, `SELECT r.identity, c.sha, s.response FROM repos r
			JOIN review_jobs j ON j.repo_id=r.id JOIN commits c ON c.id=j.commit_id
			JOIN responses s ON s.job_uuid=j.uuid`).Scan(&identity, &ref, &response))
		a.Equal([]string{"repo-one", "repo-two"}[i], identity)
		a.Equal([]string{"first", "second"}[i], ref)
		a.Equal(ref, response)
	}
	// Replacing the database behind a still-running pool also fails closed.
	changedID := uuid.New()
	_, err = second.Pool.pool.Exec(ctx, "UPDATE sync_metadata SET value=$1 WHERE key='database_id'", changedID)
	require.NoError(t, err)
	_, err = db.AddCommentToJob(other.ID, "author", "withheld")
	require.NoError(t, err)
	_, err = right.SyncNow()
	require.ErrorContains(t, err, fmt.Sprint(changedID))
	a.True(right.Paused())
	second.assertPgCount("responses", 1)
	right.Stop()
	require.NoError(t, db.SetRepoIdentity(original.ID, "not-listed"))
	h.createCompletedJob("local")
	require.NoError(t, db.MarkReviewClosedByJobID(job.ID, true))
	_, err = db.AddCommentToJob(job.ID, "author", "pending")
	require.NoError(t, err)
	publish(left, 0, 0, 0)
	first.assertPgCount("responses", 1)
	first.assertPgCount("commits", 2)
	left.Stop()
	require.NoError(t, db.SetRepoIdentity(original.ID, "repo-one"))
	oldID, err := first.Pool.GetDatabaseID(ctx)
	require.NoError(t, err)
	id, err := replacement.Pool.GetDatabaseID(ctx)
	require.NoError(t, err)
	fullID := fmt.Sprint(id)
	one.PostgresURL, one.ConfirmDatabaseID = replacement.pgURL, fullID[:8]
	cfg.Targets["one"] = one
	paused := start(NewTargetSyncWorker(db, cfg, "one"))
	_, err = paused.SyncNow()
	require.ErrorContains(t, err, fmt.Sprint(oldID))
	require.ErrorContains(t, err, `confirm_database_id = "`+fullID+`"`)
	healthy, msg := paused.HealthCheck()
	a.False(healthy)
	a.True(paused.Paused())
	a.Equal(err.Error(), msg)
	require.EqualError(t, paused.FinalPush(), msg)
	// A permanent pause exits the retry loop without waiting for Stop.
	<-paused.doneCh
	paused.Stop()
	require.NoError(t, paused.Start())
	<-paused.doneCh
	paused.Stop()
	replacement.assertPgCount("machines", 0)
	replacement.assertPgCount("repos", 0)
	one.ConfirmDatabaseID = " " + strings.ToUpper(fullID) + " "
	cfg.Targets["one"] = one
	resumed := start(NewTargetSyncWorker(db, cfg, "one"))
	publish(resumed, 1, 1, 1)
	publish(resumed, 0, 0, 0)
	replacement.assertPgCount("review_jobs", 1)
	replacement.assertPgCount("reviews", 1)
	replacement.assertPgCount("responses", 1)
	// A response first published to B stays there after returning to A, while
	// edits to A's acknowledged review are delivered to A.
	_, err = db.AddCommentToJob(job.ID, "author", "replacement-only")
	require.NoError(t, err)
	require.NoError(t, db.MarkReviewClosedByJobID(job.ID, false))
	publish(resumed, 0, 1, 1)
	resumed.Stop()
	returnToFirst := one
	returnToFirst.PostgresURL = first.pgURL
	returnToFirst.ConfirmDatabaseID = fmt.Sprint(oldID)
	cfg.Targets["one"] = returnToFirst
	back := start(NewTargetSyncWorker(db, cfg, "one"))
	_, err = back.SyncNow()
	require.NoError(t, err)
	first.assertPgCount("responses", 1)
	replacement.assertPgCount("responses", 2)
	var closed bool
	require.NoError(t, first.Pool.pool.QueryRow(ctx, "SELECT closed FROM reviews WHERE job_uuid = $1", job.UUID).Scan(&closed))
	a.False(closed)
	back.Stop()
	cfg.Targets["one"] = one
	cursor, err := db.GetSyncState(SyncStateLastJobCursor)
	require.NoError(t, err)
	a.Equal("preserve", cursor)
}

func TestIntegrationNamedSyncLegacyGuard(t *testing.T) { //nolint:paralleltest // shares the PostgreSQL test schema
	ctx := t.Context()
	replacement := newIntegrationEnv(t)
	h, cfg, _ := targetFixture(t)
	db := h.db
	h.createCompletedJob("first")
	h.createCompletedJob("second")
	id, err := replacement.Pool.GetDatabaseID(ctx)
	require.NoError(t, err)
	fullID := fmt.Sprint(id)
	start := func(w *SyncWorker) *SyncWorker {
		t.Helper()
		require.NoError(t, w.SetSkipInitialSync(true))
		require.NoError(t, w.Start())
		t.Cleanup(w.Stop)
		return w
	}

	one := cfg.Targets["one"]
	one.PostgresURL = replacement.pgURL
	cfg.Targets["one"] = one
	named := start(NewTargetSyncWorker(db, cfg, "one"))
	_, err = named.SyncNow()
	require.NoError(t, err)
	named.Stop()
	require.NoError(t, db.SetRepoIdentity(h.repo.ID, "local"))
	h.createCompletedJob("local")
	require.NoError(t, db.SetRepoIdentity(h.repo.ID, "repo-one"))

	// A fresh daemon using a single URL cannot implicitly upload local work.
	db.syncTargets = ""
	legacy := config.SyncConfig{Enabled: true, PostgresURL: replacement.pgURL}
	guard := start(NewSyncWorker(db, legacy))
	_, err = guard.SyncNow()
	require.ErrorContains(t, err, "uploads all local history")
	require.ErrorContains(t, err, fullID)
	guard.Stop()
	replacement.assertPgCount("review_jobs", 2)
	legacy.ConfirmDatabaseID = fullID
	confirmed := start(NewSyncWorker(db, legacy))
	_, err = confirmed.SyncNow()
	require.NoError(t, err)
	confirmed.Stop()
	replacement.assertPgCount("review_jobs", 3)
	require.NoError(t, db.EnableSyncTargets(ctx, cfg))
	again := start(NewTargetSyncWorker(db, cfg, "one"))
	stats, err := again.SyncNow()
	require.NoError(t, err)
	assert.Equal(t, 0, stats.PushedJobs)
	assert.Equal(t, 0, stats.PushedReviews)
}
