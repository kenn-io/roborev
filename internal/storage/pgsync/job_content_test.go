package pgsync

import (
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

func TestPulledJobContentFollowsJobChanges(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, t.TempDir())
	updated := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	pulled := PulledJob{
		UUID: storagetest.TestUUID("pulled-job"), GitRef: "a..b", Agent: "codex", Status: "failed",
		Prompt: "first attempt", JobType: storage.JobTypeRange, EnqueuedAt: updated,
		UpdatedAt: updated, SourceMachineID: storagetest.TestUUID("remote"),
	}
	promptAfterPull := func() string {
		t.Helper()
		_, err := upsertPulledJob(db, pulled, repo.ID, nil)
		require.NoError(t, err)
		var id int64
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, pulled.UUID).Scan(&id))
		job, err := db.GetJobByID(id)
		require.NoError(t, err)
		return job.Prompt
	}

	assert.Equal(t, "first attempt", promptAfterPull())

	pulled.Status, pulled.Prompt, pulled.UpdatedAt = "done", "rerun attempt", updated.Add(time.Hour)
	assert.Equal(t, "rerun attempt", promptAfterPull())

	// A fast rerun can finish within the same second as the version pulled
	// before it, so only the prompt and the fraction of a second differ.
	pulled.Prompt, pulled.UpdatedAt = "same-second rerun", pulled.UpdatedAt.Add(300*time.Millisecond)
	assert.Equal(t, "same-second rerun", promptAfterPull())

	var id int64
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, pulled.UUID).Scan(&id))
	require.NoError(t, db.SaveJobPrompt(id, ""))
	assert.Empty(t, promptAfterPull(), "replaying an unchanged job must not restore a removed prompt")
}

func TestPulledReviewRefreshesRemoteJobPrompt(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, t.TempDir())
	local, err := db.GetMachineID()
	require.NoError(t, err)
	updated := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	pullJob := func(label string, machine uuid.UUID) int64 {
		t.Helper()
		pulled := PulledJob{
			UUID: storagetest.TestUUID(label), GitRef: "a..b", Agent: "codex", Status: "done",
			Prompt: "earlier attempt prompt", JobType: storage.JobTypeRange, EnqueuedAt: updated,
			UpdatedAt: updated, SourceMachineID: machine,
		}
		_, err := upsertPulledJob(db, pulled, repo.ID, nil)
		require.NoError(t, err)
		var id int64
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs WHERE uuid = ?`, pulled.UUID).Scan(&id))
		return id
	}
	remoteJob := pullJob("remote-job", storagetest.TestUUID("remote-machine"))
	localJob := pullJob("local-job", local)
	pullReview := func(label string, jobLabel string) {
		t.Helper()
		_, err := upsertPulledReview(db, PulledReview{
			UUID: storagetest.TestUUID(label), JobUUID: storagetest.TestUUID(jobLabel), Agent: "codex",
			JobPrompt: "rerun prompt", JobEnqueuedAt: updated, JobSourceMachineID: storedJobSourceMachineID(t, db, map[string]int64{"remote-job": remoteJob, "local-job": localJob}[jobLabel]), StructuredOutput: testutil.ReviewFixtureJSON("No issues found."),
			CreatedAt: updated, UpdatedAt: updated.Add(time.Minute), UpdatedByMachineID: storagetest.TestUUID("remote-machine"),
		})
		require.NoError(t, err)
	}
	prompt := func(id int64) string {
		t.Helper()
		job, err := db.GetJobByID(id)
		require.NoError(t, err)
		return job.Prompt
	}

	// The review of the rerun arrives after the job was pulled.
	pullReview("remote-review", "remote-job")
	assert.Equal(t, "rerun prompt", prompt(remoteJob))

	require.NoError(t, db.SaveJobPrompt(remoteJob, ""))
	pullReview("remote-review", "remote-job")
	assert.Empty(t, prompt(remoteJob), "replaying an unchanged review must not restore a removed prompt")

	pullReview("local-review", "local-job")
	assert.Equal(t, "earlier attempt prompt", prompt(localJob), "this machine's jobs keep their own prompt")
}

func TestMigrateJobContentMarksLocalPromptsForSync(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	path, db := storagetest.OpenLegacyContentDB(t)
	repo := storagetest.CreateLegacyRepo(t, db, t.TempDir())
	tx := storagetest.BeginSeedTx(t, db)
	machine := storagetest.TestUUID("local-machine")
	_, err := tx.ExecContext(t.Context(), `INSERT OR REPLACE INTO sync_state (key, value) VALUES ('machine_id', ?)`, machine)
	require.NoError(t, err)
	synced := "2026-09-01T12:00:00Z"
	insertSyncedJob := func(label string, owner uuid.UUID, jobPrompt, reviewPrompt string) int64 {
		result, err := tx.ExecContext(t.Context(), `INSERT INTO review_jobs (uuid, repo_id, git_ref, agent, status, job_type, prompt,
				source_machine_id, updated_at, synced_at, finished_at)
			VALUES (?, ?, 'a..b', 'codex', 'done', 'range', ?, ?, ?, ?, ?)`,
			storagetest.TestUUID(label), repo.ID, jobPrompt, owner, synced, synced, synced)
		require.NoError(t, err)
		id, err := result.LastInsertId()
		require.NoError(t, err)
		// This machine changed each review after the last sync, for example
		// by closing it.
		_, err = tx.ExecContext(t.Context(), `INSERT INTO reviews (uuid, job_id, agent, prompt, output, structured_output,
				closed, updated_by_machine_id, updated_at, synced_at)
			VALUES (?, ?, 'codex', ?, '', ?, 1, ?, ?, ?)`, storagetest.TestUUID(label+"-review"), id, reviewPrompt,
			string(testutil.ReviewFixtureJSON("No issues found.")), machine, "2026-09-02T12:00:00Z", synced)
		require.NoError(t, err)
		return id
	}
	// An older client pushed this job without a prompt and stopped before
	// pushing the review, which held the only copy.
	recovered := insertSyncedJob("recovered", machine, "", "only the review kept this prompt")
	unchanged := insertSyncedJob("unchanged", machine, "job prompt", "job prompt with preamble")
	// Older clients leave the first attempt's prompt in PostgreSQL. For an
	// oversized rerun, only SQLite has the complete current prompt, and the
	// review contains a file handoff whose snapshot no longer exists.
	oversized := insertSyncedJob("oversized", machine, "complete rerun prompt",
		"Read the complete task prompt from \"/tmp/snapshot/prompt.md\" and carry out its instructions. "+
			"Read the file in full before starting.\n")
	empty := insertSyncedJob("empty", machine, "", "")
	var localFixes []int64
	for _, status := range []string{"applied", "rebased"} {
		id := insertSyncedJob(status, machine, "fix prompt", "fix result prompt")
		_, err := tx.ExecContext(t.Context(), `UPDATE review_jobs SET job_type = 'fix', status = ? WHERE id = ?`, status, id)
		require.NoError(t, err)
		localFixes = append(localFixes, id)
	}
	// A job pulled from another machine takes its review's prompt, but this
	// machine never pushes it, so its sync marker must stay.
	pulled := insertSyncedJob("pulled", storagetest.TestUUID("remote-machine"), "failed attempt prompt", "rerun prompt")
	require.NoError(t, tx.Commit())
	require.NoError(t, db.Close())

	db, err = storage.Open(path)
	require.NoError(t, err)
	defer db.Close()
	jobs, err := GetJobsToSync(db, machine, 100)
	require.NoError(t, err)
	prompts := map[int64]string{}
	for _, job := range jobs {
		prompts[job.ID] = job.Prompt
	}
	wantPrompts := map[int64]string{
		recovered: "only the review kept this prompt",
		unchanged: "job prompt",
		oversized: "complete rerun prompt",
		empty:     "",
	}
	for _, id := range localFixes {
		wantPrompts[id] = "fix prompt"
	}
	assert.Equal(wantPrompts, prompts)

	cutoff := time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)
	_, err = db.PruneJobPrompts(t.Context(), cutoff, true)
	require.NoError(t, err)
	for id, want := range wantPrompts {
		job, err := db.GetJobByID(id)
		require.NoError(t, err)
		assert.Equal(want, job.Prompt, "keep the complete prompt until it is pushed")
	}

	// A review is pushed only after its job, so the reviews of jobs with a
	// sync marker go out now; locally owned prompts are pushed first.
	reviews, err := GetReviewsToSync(db, machine, 100)
	require.NoError(t, err)
	var reviewJobs []int64
	for _, review := range reviews {
		reviewJobs = append(reviewJobs, review.JobID)
		assert.False(review.MetadataOnly, "the old client's pending edit must upload its content")
	}
	assert.Equal([]int64{pulled}, reviewJobs)

	// Applied/rebased fixes republish their completed attempt first.
	// Their notes and review closures become eligible after that upload.
	for _, id := range localFixes {
		_, err := db.AddCommentToJob(id, "reviewer", "follow-up note")
		require.NoError(t, err)
	}
	comments, err := GetCommentsToSync(db, machine, 100)
	require.NoError(t, err)
	assert.Empty(comments)

	marks := make([]JobSyncMark, len(jobs))
	for i, job := range jobs {
		marks[i] = NewJobSyncMark(job)
	}
	require.NoError(t, MarkJobsSynced(db, marks))
	reviews, err = GetReviewsToSync(db, machine, 100)
	require.NoError(t, err)
	assert.Len(reviews, len(wantPrompts)+1)
	for _, review := range reviews {
		assert.False(review.MetadataOnly, "both local and imported jobs retain pending edits")
	}
	comments, err = GetCommentsToSync(db, machine, 100)
	require.NoError(t, err)
	assert.Len(comments, len(localFixes))
	removed, err := db.PruneJobPrompts(t.Context(), cutoff, true)
	require.NoError(t, err)
	assert.EqualValues(3, removed, "retention resumes after the complete prompts are pushed")
}
