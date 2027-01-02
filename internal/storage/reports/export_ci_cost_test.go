package reports

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
)

type ciCostJobSeed struct {
	gitRef       string
	status       storage.JobStatus
	source       string
	role         string
	agentInvoked bool
	tokenUsage   string
	finishedAt   string
	model        string
	provider     string
}

func seedExportCICostJob(t *testing.T, db *storage.DB, repoID int64, seed ciCostJobSeed) *storage.ReviewJob {
	t.Helper()
	runUUID := storagetest.TestUUID("run-" + seed.gitRef)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repoID, GitRef: seed.gitRef, Agent: "test-agent",
		Model: seed.model, Provider: seed.provider, Source: seed.source,
		PanelRunUUID: &runUUID, PanelRole: seed.role,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs
		SET status = ?, started_at = '2026-08-01 00:00:00', finished_at = ?,
		    updated_at = ?, agent_invoked = ?, token_usage = ?
		WHERE id = ?`, seed.status, seed.finishedAt, seed.finishedAt, seed.agentInvoked,
		seed.tokenUsage, job.ID)
	require.NoError(t, err)
	return job
}

func TestExportCICostsIncludesMappedPanelJobWithoutSource(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	job := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "mapped-panel", status: storage.JobStatusDone, role: storage.PanelRoleMember,
		agentInvoked: true, tokenUsage: `{"has_cost":true,"cost_usd":0.5}`,
		finishedAt: "2026-08-01 01:00:00",
	})
	_, err := db.ExecContext(t.Context(), `INSERT INTO ci_pr_panels
		(github_repo, pr_number, head_sha, panel_run_uuid, created_at)
		VALUES ('owner/project', 1, 'head', ?, '2026-08-01 00:00:00')`, storagetest.TestUUID("run-mapped-panel"))
	require.NoError(t, err)
	require.NoError(t, storage.InsertExperimentAssignmentTx(
		t.Context(), db, storage.ReviewUnitPanel, storagetest.TestUUID("run-mapped-panel"),
		&storage.ExperimentAssignmentInput{
			ExperimentID: "ci-v1", DefinitionHash: "definition-hash",
			DefinitionJSON: `{"ratio":1}`, Arm: "experiment",
			SubjectHash: "subject-hash", EffectiveConfigHash: "config-hash",
			EffectiveConfigJSON: `{"members":[]}`,
		},
		storagetest.TestUUID("test-machine"), time.Now(),
	))
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET resume_source_job_uuid = ? WHERE id = ?`,
		storagetest.TestUUID("source-job-uuid"), job.ID)
	require.NoError(t, err)

	page, err := ExportCICosts(db, ExportCICostOptions{})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(job), costJobUUIDs(page.Jobs))
	require.Len(t, page.Jobs[0].Experiments, 1)
	assert.Equal(t, "ci-v1", page.Jobs[0].Experiments[0].ID)
	require.NotNil(t, page.Jobs[0].ResumeSourceJobUUID)
	assert.Equal(t, storagetest.TestUUID("source-job-uuid"), *page.Jobs[0].ResumeSourceJobUUID)

	panel, err := cistore.GetCIPanelByRunUUID(db, storagetest.TestUUID("run-mapped-panel"))
	require.NoError(t, err)
	require.NoError(t, cistore.MarkPanelRetired(db, panel.ID, cistore.PanelRetireReasonCanceled))
	page, err = ExportCICosts(db, ExportCICostOptions{})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(job), costJobUUIDs(page.Jobs))
}

func TestExportCICostsMatchesExperimentsToEachJob(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	var jobs []*storage.ReviewJob
	for i, ref := range []string{"panel", "single", "unassigned"} {
		jobs = append(jobs, seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
			gitRef: ref, status: storage.JobStatusDone, source: storage.JobSourceCI, role: storage.PanelRoleMember,
			agentInvoked: true, tokenUsage: `{}`, finishedAt: fmt.Sprintf("2026-08-01 0%d:00:00", i+1),
		}))
	}
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET panel_run_uuid = NULL WHERE id = ?`, jobs[1].ID)
	require.NoError(t, err)
	assignExperiment(t, db, storage.ReviewUnitPanel, storagetest.TestUUID("run-panel"), "panel-exp")
	assignExperiment(t, db, storage.ReviewUnitJob, *jobs[1].UUID, "single-exp")

	// Every page, truncated or not, must release its connection before it
	// reads anything else.
	db.SetMaxOpenConns(1)
	first, err := ExportCICosts(db, ExportCICostOptions{Limit: 2})
	require.NoError(t, err)
	require.True(t, first.Truncated)
	rest, err := ExportCICosts(db, ExportCICostOptions{Limit: 2, Cursor: *first.NextCursor})
	require.NoError(t, err)
	require.False(t, rest.Truncated)
	exported := slices.Concat(first.Jobs, rest.Jobs)
	assert.Equal(t, reviewJobUUIDs(jobs...), costJobUUIDs(exported))
	experiments := [][]string{}
	for _, job := range exported {
		experiments = append(experiments, experimentIDs(job.Experiments))
	}
	assert.Equal(t, [][]string{{"panel-exp"}, {"single-exp"}, {}}, experiments)
}

func TestExportCICostsLatePricingAppearsOnFreshRescan(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	firstJob := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "first-unpriced", status: storage.JobStatusDone, source: storage.JobSourceCI,
		role: storage.PanelRoleMember, agentInvoked: true, tokenUsage: `{}`,
		finishedAt: "2026-08-01 01:00:00",
	})
	secondJob := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "second", status: storage.JobStatusDone, source: storage.JobSourceCI,
		role: storage.PanelRoleMember, agentInvoked: true, tokenUsage: `{}`,
		finishedAt: "2026-08-01 02:00:00",
	})

	first, err := ExportCICosts(db, ExportCICostOptions{Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(firstJob), costJobUUIDs(first.Jobs))
	require.NotNil(t, first.NextCursor)

	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs
		SET token_usage = '{"has_cost":true,"cost_usd":0.75}',
		    updated_at = '2026-08-01 01:00:00'
		WHERE id = ?`, firstJob.ID)
	require.NoError(t, err)

	resumed, err := ExportCICosts(db, ExportCICostOptions{Cursor: *first.NextCursor, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(secondJob), costJobUUIDs(resumed.Jobs))

	rescanned, err := ExportCICosts(db, ExportCICostOptions{})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(firstJob, secondJob), costJobUUIDs(rescanned.Jobs))
	require.NotNil(t, rescanned.Jobs[0].CostUSD)
	assert.InDelta(t, 0.75, *rescanned.Jobs[0].CostUSD, 1e-12)
}

func TestExportCICostsCursorPreservesWindow(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	oldJob := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "old", status: storage.JobStatusDone, source: storage.JobSourceCI,
		role: storage.PanelRoleMember, agentInvoked: true, tokenUsage: `{}`,
		finishedAt: "2026-07-01 01:00:00",
	})
	firstJob := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "first-in-window", status: storage.JobStatusDone, source: storage.JobSourceCI,
		role: storage.PanelRoleMember, agentInvoked: true, tokenUsage: `{}`,
		finishedAt: "2026-08-01 01:00:00",
	})
	secondJob := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "second-in-window", status: storage.JobStatusDone, source: storage.JobSourceCI,
		role: storage.PanelRoleMember, agentInvoked: true, tokenUsage: `{}`,
		finishedAt: "2026-08-01 02:00:00",
	})
	afterWindow := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "after-window", status: storage.JobStatusDone, source: storage.JobSourceCI,
		role: storage.PanelRoleMember, agentInvoked: true, tokenUsage: `{}`,
		finishedAt: "2026-08-02 00:00:00",
	})
	since := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)

	first, err := ExportCICosts(db, ExportCICostOptions{Since: since, Until: until, Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(firstJob), costJobUUIDs(first.Jobs))
	require.NotNil(t, first.NextCursor)

	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs
		SET token_usage = '{"has_cost":true,"cost_usd":0.75}'
		WHERE id = ?`, oldJob.ID)
	require.NoError(t, err)

	second, err := ExportCICosts(db, ExportCICostOptions{
		Cursor: *first.NextCursor, Limit: 10,
	})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(secondJob), costJobUUIDs(second.Jobs))
	assert.NotContains(t, costJobUUIDs(second.Jobs), oldJob.UUID)
	assert.NotContains(t, costJobUUIDs(second.Jobs), afterWindow.UUID)
	assert.Equal(t, since, second.EffectiveSince)
	assert.Equal(t, until, second.EffectiveUntil)
}

func costJobsByUUID(jobs []ExportCICostJob) map[uuid.UUID]ExportCICostJob {
	out := make(map[uuid.UUID]ExportCICostJob, len(jobs))
	for _, job := range jobs {
		out[job.JobUUID] = job
	}
	return out
}

func costJobUUIDs(jobs []ExportCICostJob) []uuid.UUID {
	out := make([]uuid.UUID, len(jobs))
	for i, job := range jobs {
		out[i] = job.JobUUID
	}
	return out
}

func reviewJobUUIDs(jobs ...*storage.ReviewJob) []uuid.UUID {
	out := make([]uuid.UUID, len(jobs))
	for i, job := range jobs {
		out[i] = *job.UUID
	}
	return out
}

func TestExportCICostsRegularEligibilityAndPricing(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))

	priced := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "priced", status: storage.JobStatusDone, source: storage.JobSourceCI,
		role: storage.PanelRoleMember, agentInvoked: true,
		tokenUsage: `{"has_cost":true,"cost_usd":0.125}`,
		finishedAt: "2026-08-01 01:00:00", model: "model-a", provider: "provider-a",
	})
	unpriced := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "unpriced", status: storage.JobStatusFailed, source: storage.JobSourceCI,
		role: storage.PanelRoleSynthesis, agentInvoked: true, tokenUsage: `{}`,
		finishedAt: "2026-08-01T02:00:00Z",
	})
	zero := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "zero", status: storage.JobStatusCanceled, source: storage.JobSourceCI,
		role: storage.PanelRoleMember, agentInvoked: true,
		tokenUsage: `{"has_cost":true,"cost_usd":0}`,
		finishedAt: "2026-08-01 03:00:00", model: "model-b", provider: "provider-b",
	})
	usageProof := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "usage-proof", status: storage.JobStatusFailed, source: storage.JobSourceCI,
		role: storage.PanelRoleMember, tokenUsage: `{"total_output_tokens":7}`,
		finishedAt: "2026-08-01 04:00:00",
	})
	malformedCost := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "malformed-cost", status: storage.JobStatusDone, source: storage.JobSourceCI,
		role: storage.PanelRoleMember, agentInvoked: true,
		tokenUsage: `{"has_cost":true,"cost_usd":"unknown"}`,
		finishedAt: "2026-08-01 05:00:00",
	})
	skipped := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{
		gitRef: "skipped", status: storage.JobStatusSkipped, source: storage.JobSourceCI,
		role: storage.PanelRoleMember, agentInvoked: true,
		tokenUsage: `{"has_cost":true,"cost_usd":1}`,
		finishedAt: "2026-08-01 06:00:00",
	})

	for _, seed := range []ciCostJobSeed{
		{gitRef: "passthrough", status: storage.JobStatusDone, source: storage.JobSourceCI, role: storage.PanelRoleSynthesis, finishedAt: "2026-08-01 07:00:00"},
		{gitRef: "pre-agent", status: storage.JobStatusFailed, source: storage.JobSourceCI, role: storage.PanelRoleMember, finishedAt: "2026-08-01 08:00:00"},
		{gitRef: "manual", status: storage.JobStatusDone, role: storage.PanelRoleMember, agentInvoked: true, tokenUsage: `{"has_cost":true,"cost_usd":1}`, finishedAt: "2026-08-01 09:00:00"},
	} {
		seedExportCICostJob(t, db, repo.ID, seed)
	}

	page, err := ExportCICosts(db, ExportCICostOptions{})
	require.NoError(t, err)
	require.Len(t, page.Jobs, 6)
	assert.False(t, page.Truncated)
	require.NotNil(t, page.NextCursor)

	byUUID := costJobsByUUID(page.Jobs)
	assert.Equal(t, reviewJobUUIDs(priced, unpriced, zero, usageProof, malformedCost, skipped), costJobUUIDs(page.Jobs))

	got := byUUID[*priced.UUID]
	assert.Equal(t, "2026-08-01T01:00:00Z", got.FinishedAt)
	assert.Equal(t, "test-agent", got.Agent)
	assert.Equal(t, storage.PanelRoleMember, got.Role)
	assert.Equal(t, string(storage.JobStatusDone), got.Status)
	require.NotNil(t, got.Model)
	assert.Equal(t, "model-a", *got.Model)
	require.NotNil(t, got.Provider)
	assert.Equal(t, "provider-a", *got.Provider)
	require.NotNil(t, got.CostUSD)
	assert.InDelta(t, 0.125, *got.CostUSD, 1e-12)

	assert.Equal(t, storage.PanelRoleSynthesis, byUUID[*unpriced.UUID].Role)
	assert.Nil(t, byUUID[*unpriced.UUID].Model)
	assert.Nil(t, byUUID[*unpriced.UUID].Provider)
	assert.Nil(t, byUUID[*unpriced.UUID].CostUSD)
	require.NotNil(t, byUUID[*zero.UUID].CostUSD)
	assert.Zero(t, *byUUID[*zero.UUID].CostUSD)
	assert.Nil(t, byUUID[*usageProof.UUID].CostUSD)
	assert.Nil(t, byUUID[*malformedCost.UUID].CostUSD)
	require.NotNil(t, byUUID[*skipped.UUID].CostUSD)
	assert.InDelta(t, 1, *byUUID[*skipped.UUID].CostUSD, 1e-12)
}

func TestExportCICostsOrderingAndBounds(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))

	before := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{gitRef: "before", status: storage.JobStatusDone, source: storage.JobSourceCI, role: storage.PanelRoleMember, agentInvoked: true, finishedAt: "2026-07-31 23:59:59"})
	atSince := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{gitRef: "at-since", status: storage.JobStatusDone, source: storage.JobSourceCI, role: storage.PanelRoleMember, agentInvoked: true, finishedAt: "2026-08-01T00:00:00Z"})
	sameTimeA := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{gitRef: "same-a", status: storage.JobStatusDone, source: storage.JobSourceCI, role: storage.PanelRoleMember, agentInvoked: true, finishedAt: "2026-08-01 12:00:00"})
	sameTimeB := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{gitRef: "same-b", status: storage.JobStatusDone, source: storage.JobSourceCI, role: storage.PanelRoleMember, agentInvoked: true, finishedAt: "2026-08-01T12:00:00Z"})
	beforeUntil := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{gitRef: "before-until", status: storage.JobStatusDone, source: storage.JobSourceCI, role: storage.PanelRoleMember, agentInvoked: true, finishedAt: "2026-08-01 23:59:59"})
	atUntil := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{gitRef: "at-until", status: storage.JobStatusDone, source: storage.JobSourceCI, role: storage.PanelRoleMember, agentInvoked: true, finishedAt: "2026-08-02 00:00:00"})

	page, err := ExportCICosts(db, ExportCICostOptions{
		Since: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
		Until: time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(atSince, sameTimeA, sameTimeB, beforeUntil), costJobUUIDs(page.Jobs))
	assert.NotContains(t, costJobUUIDs(page.Jobs), before.UUID)
	assert.NotContains(t, costJobUUIDs(page.Jobs), atUntil.UUID)
}

func TestExportCICostsPaginationAndCursorSafety(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	firstJob := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{gitRef: "first", status: storage.JobStatusDone, source: storage.JobSourceCI, role: storage.PanelRoleMember, agentInvoked: true, finishedAt: "2026-08-01 01:00:00"})
	secondJob := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{gitRef: "second", status: storage.JobStatusDone, source: storage.JobSourceCI, role: storage.PanelRoleMember, agentInvoked: true, finishedAt: "2026-08-01 02:00:00"})
	thirdJob := seedExportCICostJob(t, db, repo.ID, ciCostJobSeed{gitRef: "third", status: storage.JobStatusDone, source: storage.JobSourceCI, role: storage.PanelRoleMember, agentInvoked: true, finishedAt: "2026-08-01 03:00:00"})

	first, err := ExportCICosts(db, ExportCICostOptions{Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(firstJob, secondJob), costJobUUIDs(first.Jobs))
	assert.True(t, first.Truncated)
	require.NotNil(t, first.NextCursor)
	assert.Regexp(t, `^[A-Za-z0-9_-]+$`, *first.NextCursor)

	second, err := ExportCICosts(db, ExportCICostOptions{Cursor: *first.NextCursor, Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(thirdJob), costJobUUIDs(second.Jobs))
	assert.False(t, second.Truncated)
	require.NotNil(t, second.NextCursor)

	_, err = ExportCICosts(db, ExportCICostOptions{Cursor: *first.NextCursor, Legacy: true})
	require.ErrorIs(t, err, ErrExportCICostCursorModeMismatch)

	foreign, err := json.Marshal(ciCostCursor{
		Version: ciCostCursorVersion, DatabaseID: storagetest.TestUUID("foreign-database"),
		FinishedAt: "2026-08-01T02:00:00Z", JobID: secondJob.ID,
	})
	require.NoError(t, err)
	_, err = ExportCICosts(db, ExportCICostOptions{
		Cursor: base64.RawURLEncoding.EncodeToString(foreign),
	})
	require.ErrorIs(t, err, ErrExportCursorDatabaseMismatch)

	_, err = db.ExecContext(t.Context(), `DELETE FROM review_jobs WHERE id = ?`, secondJob.ID)
	require.NoError(t, err)
	_, err = ExportCICosts(db, ExportCICostOptions{Cursor: *first.NextCursor})
	require.ErrorIs(t, err, ErrExportCursorNotFound)
}

func TestExportCICostsIncludesRetiredRetryJobs(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	members := []storage.EnqueueOpts{{RepoID: repo.ID, GitRef: "base..head", Agent: "agent-a"}}
	synthesis := storage.EnqueueOpts{RepoID: repo.ID, GitRef: "base..head", Agent: "synthesis-agent"}

	created, firstMembers, _, err := cistore.CreateCIPanelRun(db, "owner/project", 1, "head", members, synthesis)
	require.NoError(t, err)
	require.True(t, created)
	require.Len(t, firstMembers, 1)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'failed', started_at = '2026-08-01 01:00:00',
		finished_at = '2026-08-01 01:01:00', agent_invoked = 1,
		token_usage = '{"has_cost":true,"cost_usd":0.5}', source = NULL WHERE id = ?`, firstMembers[0].ID)
	require.NoError(t, err)
	firstPanel, err := cistore.GetCIPanelByPRSHA(db, "owner/project", 1, "head")
	require.NoError(t, err)
	require.NoError(t, cistore.MarkPanelRetired(db, firstPanel.ID, cistore.PanelRetireReasonCanceled))

	created, replacementMembers, _, err := cistore.CreateCIPanelRun(db, "owner/project", 1, "head", members, synthesis)
	require.NoError(t, err)
	require.True(t, created)
	require.Len(t, replacementMembers, 1)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done', started_at = '2026-08-01 02:00:00',
		finished_at = '2026-08-01 02:01:00', agent_invoked = 1,
		token_usage = '{"has_cost":true,"cost_usd":0.25}' WHERE id = ?`, replacementMembers[0].ID)
	require.NoError(t, err)

	page, err := ExportCICosts(db, ExportCICostOptions{})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(firstMembers[0], replacementMembers[0]), costJobUUIDs(page.Jobs))
}

func seedLegacyCICostJob(t *testing.T, db *storage.DB, repoID int64, gitRef, agent, enqueued, finished, usage string) *storage.ReviewJob {
	t.Helper()
	job := seedLegacyCIJob(t, db, repoID, gitRef, agent, enqueued, finished)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET agent_invoked = 1, token_usage = ? WHERE id = ?`, usage, job.ID)
	require.NoError(t, err)
	return job
}

func TestExportCICostsLegacyInfersDoneJobInvocation(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	seedPanelEraMarker(t, db, "2026-06-01 00:00:00")

	doneA := seedLegacyCIJob(t, db, repo.ID, "base..legacy", "agent-a",
		"2026-03-01 10:00:00", "2026-03-01 10:05:00")
	doneB := seedLegacyCIJob(t, db, repo.ID, "base..legacy", "agent-b",
		"2026-03-01 10:00:10", "2026-03-01 10:06:00")
	failed := seedLegacyCIJob(t, db, repo.ID, "base..legacy", "agent-c",
		"2026-03-01 10:00:20", "2026-03-01 10:07:00")
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'failed' WHERE id = ?`, failed.ID)
	require.NoError(t, err)

	page, err := ExportCICosts(db, ExportCICostOptions{Legacy: true})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(doneA, doneB), costJobUUIDs(page.Jobs))
	require.Len(t, page.Jobs, 2)
	assert.Nil(t, page.Jobs[0].CostUSD)
	assert.Nil(t, page.Jobs[1].CostUSD)
}

func TestExportCICostsLegacyReconstructionAndPagination(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, filepath.Join(t.TempDir(), "repo"))
	seedPanelEraMarker(t, db, "2026-06-01 00:00:00")

	jobA := seedLegacyCICostJob(t, db, repo.ID, "base..head-a", "agent-a", "2026-03-01 10:00:00", "2026-03-01 10:05:00", `{"has_cost":true,"cost_usd":0.4}`)
	jobB := seedLegacyCICostJob(t, db, repo.ID, "base..head-a", "agent-b", "2026-03-01 10:00:10", "2026-03-01 10:06:00", `{}`)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'failed' WHERE id = ?`, jobB.ID)
	require.NoError(t, err)
	jobC := seedLegacyCICostJob(t, db, repo.ID, "base..head-b", "agent-a", "2026-03-02 10:00:00", "2026-03-02 10:05:00", `{"has_cost":true,"cost_usd":0}`)
	jobD := seedLegacyCICostJob(t, db, repo.ID, "base..head-b", "agent-b", "2026-03-02 10:00:10", "2026-03-02 10:06:00", `{"total_output_tokens":3}`)
	seedLegacyCICostJob(t, db, repo.ID, "base..singleton", "agent-a", "2026-03-03 10:00:00", "2026-03-03 10:05:00", `{"has_cost":true,"cost_usd":2}`)
	seedLegacyCICostJob(t, db, repo.ID, "base..head-a", "agent-a", "2026-03-13 10:00:00", "2026-03-13 10:05:00", `{"has_cost":true,"cost_usd":3}`)
	seedLegacyCICostJob(t, db, repo.ID, "base..after-era", "agent-a", "2026-07-01 10:00:00", "2026-07-01 10:05:00", `{"has_cost":true,"cost_usd":4}`)
	seedLegacyCICostJob(t, db, repo.ID, "base..after-era", "agent-b", "2026-07-01 10:00:10", "2026-07-01 10:06:00", `{"has_cost":true,"cost_usd":4}`)

	first, err := ExportCICosts(db, ExportCICostOptions{Legacy: true, Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(jobA, jobB), costJobUUIDs(first.Jobs))
	assert.True(t, first.Truncated)
	require.NotNil(t, first.NextCursor)
	assert.Regexp(t, `^[A-Za-z0-9_-]+$`, *first.NextCursor)
	for _, job := range first.Jobs {
		assert.Equal(t, "review", job.Role)
	}
	require.NotNil(t, first.Jobs[0].CostUSD)
	assert.InDelta(t, 0.4, *first.Jobs[0].CostUSD, 1e-12)
	assert.Nil(t, first.Jobs[1].CostUSD)

	second, err := ExportCICosts(db, ExportCICostOptions{Legacy: true, Cursor: *first.NextCursor, Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, reviewJobUUIDs(jobC, jobD), costJobUUIDs(second.Jobs))
	assert.False(t, second.Truncated)
	require.NotNil(t, second.Jobs[0].CostUSD)
	assert.Zero(t, *second.Jobs[0].CostUSD)
	assert.Nil(t, second.Jobs[1].CostUSD)

	regular, err := ExportCICosts(db, ExportCICostOptions{})
	require.NoError(t, err)
	assert.Empty(t, regular.Jobs)
}
