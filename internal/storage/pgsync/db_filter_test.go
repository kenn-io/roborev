package pgsync

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestListReposWithReviewCountsByBranch(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)

	repo1 := storagetest.CreateRepo(t, db, "/tmp/repo1")
	repo2 := storagetest.CreateRepo(t, db, "/tmp/repo2")
	repo1Identity := "https://github.com/test/repo1.git"
	repo2Identity := "https://github.com/test/repo2.git"
	require.NoError(t, SetRepoIdentity(db, repo1.ID, repo1Identity))
	require.NoError(t, SetRepoIdentity(db, repo2.ID, repo2Identity))

	commit1 := storagetest.CreateCommit(t, db, repo1.ID, "abc123")
	commit2 := storagetest.CreateCommit(t, db, repo1.ID, "def456")
	commit3 := storagetest.CreateCommit(t, db, repo2.ID, "ghi789")

	job1 := storagetest.EnqueueJob(t, db, repo1.ID, commit1.ID, "abc123")
	job2 := storagetest.EnqueueJob(t, db, repo1.ID, commit2.ID, "def456")
	job3 := storagetest.EnqueueJob(t, db, repo2.ID, commit3.ID, "ghi789")

	storagetest.SetJobBranch(t, db, job1.ID, "main")
	storagetest.SetJobBranch(t, db, job3.ID, "main")
	storagetest.SetJobBranch(t, db, job2.ID, "feature")

	t.Run("filter by main branch", func(t *testing.T) {
		repos, totalCount, err := listing.ListReposWithReviewCounts(db, storage.WithRepoBranch("main"))
		require.NoError(t, err, "ListReposWithReviewCounts(branch=main) failed: %v")

		assert.Len(t, repos, 2)
		assert.Equal(t, 2, totalCount)
		identities := map[string]string{}
		for _, repo := range repos {
			identities[repo.Name] = repo.Identity
		}
		assert.Equal(t, repo1Identity, identities["repo1"])
		assert.Equal(t, repo2Identity, identities["repo2"])
	})

	t.Run("filter by feature branch", func(t *testing.T) {
		repos, totalCount, err := listing.ListReposWithReviewCounts(db, storage.WithRepoBranch("feature"))
		require.NoError(t, err, "ListReposWithReviewCounts(branch=feature) failed: %v")

		assert.Len(t, repos, 1)
		assert.Equal(t, 1, totalCount)
		assert.Equal(t, repo1Identity, repos[0].Identity)
	})

	t.Run("filter by (none) branch", func(t *testing.T) {
		commit4 := storagetest.CreateCommit(t, db, repo1.ID, "jkl012")
		storagetest.EnqueueJob(t, db, repo1.ID, commit4.ID, "jkl012")

		repos, totalCount, err := listing.ListReposWithReviewCounts(db, storage.WithRepoBranch("(none)"))
		require.NoError(t, err, "ListReposWithReviewCounts(branch=(none)) failed: %v")

		assert.Len(t, repos, 1)
		assert.Equal(t, 1, totalCount)
	})

	t.Run("empty filter returns all", func(t *testing.T) {
		repos, _, err := listing.ListReposWithReviewCounts(db)
		require.NoError(t, err, "ListReposWithReviewCounts() failed: %v")

		assert.Len(t, repos, 2)
	})
}

func TestListJobsClosedFlagUpkeep(t *testing.T) {
	t.Parallel()
	for _, schema := range []struct {
		name string
		open func(*testing.T) *storage.DB
	}{
		{"fresh schema", func(t *testing.T) *storage.DB {
			db := testutil.OpenTestDB(t)
			return db
		}},
		{"migrated legacy schema", func(t *testing.T) *storage.DB {
			return storagetest.PrepareMigratedDB(t, "closed-upkeep-legacy.db", legacyReviewJobSchema, legacyReviewJobSeed)
		}},
	} {
		t.Run(schema.name, func(t *testing.T) {
			db := schema.open(t)
			_, jobs := storagetest.SeedJobs(t, db, "/tmp/closed-upkeep", 1)
			job := jobs[0]
			storagetest.SetStatus(t, db, job.ID, storage.JobStatusDone)
			for _, operation := range []struct {
				name  string
				apply func() error
				want  int
			}{
				{"sync closed review", func() error {
					return UpsertPulledReview(db, PulledReview{
						UUID: uuid.New(), JobUUID: *job.UUID, Agent: "test", Closed: true, StructuredOutput: testutil.ReviewFixtureJSON("PASS"),
						JobEnqueuedAt: storedJobEnqueuedAt(t, db, job.ID), JobSourceMachineID: storedJobSourceMachineID(t, db, job.ID),
						CreatedAt: time.Now(), UpdatedAt: time.Now(), UpdatedByMachineID: uuid.New(),
					})
				}, 1},
				{"reopen", func() error { return db.MarkReviewClosedByJobID(job.ID, false) }, 0},
				{"close", func() error { return db.MarkReviewClosedByJobID(job.ID, true) }, 1},
				{"legacy in-place rerun", func() error { simulateLegacyInPlaceRerun(t, db, job.ID, ""); return nil }, 0},
			} {
				t.Run(operation.name, func(t *testing.T) {
					require.NoError(t, operation.apply())
					var flag int
					require.NoError(t, db.QueryRowContext(t.Context(), `SELECT review_closed FROM review_jobs WHERE id = ?`, job.ID).Scan(&flag))
					assert.Equal(t, operation.want, flag)
				})
			}
		})
	}
}
