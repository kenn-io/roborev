package pgsync

import (
	"encoding/json/jsontext"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

const goalReviewDocument = `{"schema_version":2,"summary":"Goal review complete.","verdict":"fail","findings":[{"severity":"medium","problem":"The plan omits a required outcome.","fix":"Add the missing outcome.","location":"plan.md:4"}]}`

const goalReviewMarkdown = "## Summary\n\nGoal review complete.\n\n## Findings\n\n### 1. Medium\n\n**Location:** plan.md:4\n\n**Problem:** The plan omits a required outcome.\n\n**Fix:** Add the missing outcome.\n"

func TestGoalReviewDocumentStorage(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"complete", "pull"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			db := testutil.OpenTestDB(t)
			repo, err := db.GetOrCreateRepo(t.TempDir())
			require.NoError(t, err)
			job, err := db.EnqueueJob(storage.EnqueueOpts{
				RepoID: repo.ID, Agent: "test", GitRef: "snapshot-digest", JobType: storage.JobTypeGoalReview,
			})
			require.NoError(t, err)
			switch operation {
			case "complete":
				_, err := db.ClaimJob("worker")
				require.NoError(t, err)
				require.NoError(t, db.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{
					Output: "stale prose", StructuredOutput: jsontext.Value(goalReviewDocument),
				}))
			case "pull":
				storagetest.SetStatus(t, db, job.ID, storage.JobStatusDone)
				require.NoError(t, UpsertPulledReview(db, PulledReview{
					JobEnqueuedAt: storedJobEnqueuedAt(t, db, job.ID), JobSourceMachineID: storedJobSourceMachineID(t, db, job.ID),
					UUID: uuid.New(), JobUUID: *job.UUID, Agent: "test",
					StructuredOutput: jsontext.Value(goalReviewDocument), VerdictBool: new(false),
					UpdatedByMachineID: uuid.New(), CreatedAt: time.Now(), UpdatedAt: time.Now(),
				}))
			}
			review, err := db.GetReviewByJobID(job.ID)
			require.NoError(t, err)
			assert.Equal(goalReviewMarkdown, review.Output)
			assert.Equal(storage.VerdictFail, review.Verdict())
			assert.Equal([]any{map[string]any{
				"severity": "medium", "problem": "The plan omits a required outcome.",
				"fix": "Add the missing outcome.", "location": "plan.md:4",
			}}, review.StructuredOutput["findings"])
			var storedOutput string
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT output FROM reviews WHERE job_id = ?`, job.ID).Scan(&storedOutput))
			assert.Empty(storedOutput)
		})
	}
}
