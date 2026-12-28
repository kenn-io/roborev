package reports

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/rebuttal"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/storage/pgsync"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestFindingStatsSyncedRebuttal(t *testing.T) {
	t.Parallel()
	checks := assert.New(t)
	source, target := testutil.OpenTestDB(t), testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, source, "/tmp/outcome-repo")
	peerRepo := storagetest.CreateRepo(t, target, "/tmp/outcome-repo")
	// Local numeric IDs differ, and sync intentionally omits parent_job_id.
	unrelated := findingStatsReview(t, target, peerRepo.ID, storage.JobTypeTask, nil)
	parent := findingStatsReview(t, source, repo.ID, storage.JobTypeReview, []structuredreview.Finding{{Severity: "high", Problem: "unique bug", Fix: "repair"}})
	review, err := source.GetReviewByJobID(parent)
	require.NoError(t, err)
	const assessmentFinished = "2026-10-20T12:00:00.123456789Z"
	statsLabel(t, source, parent, findingVersionText(review), "unique bug", "confirmed", assessmentFinished)
	machine, err := source.GetMachineID()
	require.NoError(t, err)
	jobs, err := pgsync.GetJobsToSync(source, machine, 10)
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	for _, j := range jobs {
		require.NoError(t, pgsync.UpsertPulledJob(target, pgsync.PulledJob{
			UUID: j.UUID, GitRef: j.GitRef, Branch: j.Branch, Agent: j.Agent,
			JobType: j.JobType, Source: j.Source, Status: j.Status,
			EnqueuedAt: j.EnqueuedAt, StartedAt: j.StartedAt, FinishedAt: j.FinishedAt,
			Prompt: j.Prompt, SourceMachineID: j.SourceMachineID, UpdatedAt: j.UpdatedAt,
		}, peerRepo.ID, nil))
		require.NoError(t, pgsync.MarkJobsSynced(source, []pgsync.JobSyncMark{pgsync.NewJobSyncMark(j)}))
	}
	reviews, err := pgsync.GetReviewsToSync(source, machine, 10)
	require.NoError(t, err)
	require.Len(t, reviews, 2)
	for _, r := range reviews {
		require.NoError(t, pgsync.UpsertPulledReview(target, pgsync.PulledReview{
			UUID: r.UUID, JobUUID: r.JobUUID, JobEnqueuedAt: r.JobEnqueuedAt,
			JobSourceMachineID: r.JobSourceMachineID, Agent: r.Agent, Output: r.Output,
			StructuredOutput: r.StructuredOutput, VerdictBool: r.VerdictBool,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, UpdatedByMachineID: r.UpdatedByMachineID,
		}))
	}
	var localParent sql.NullInt64
	require.NoError(t, target.QueryRow("SELECT parent_job_id FROM review_jobs WHERE source='rebuttal'").Scan(&localParent))
	checks.False(localParent.Valid)
	var finished string
	require.NoError(t, target.QueryRow("SELECT finished_at FROM review_jobs WHERE source='rebuttal'").Scan(&finished))
	checks.Equal(assessmentFinished, finished, "sync preserves assessment completion precision")
	stats, err := GetFindingStats(t.Context(), target, SummaryOptions{RepoPath: peerRepo.RootPath, Branch: "topic"}, "severity")
	require.NoError(t, err)
	checks.Equal(1, stats.Total.Confirmed)
	checks.Equal(1, stats.Rebuttals.Valid)
	require.Len(t, stats.Evidence, 1)
	checks.Equal(findingVersionText(review), stats.Evidence[0].ReviewUUID)
	checks.Equal("confirmed", stats.Evidence[0].Outcome)

	const identity = "example/selected"
	require.NoError(t, pgsync.SetRepoIdentity(target, peerRepo.ID, identity))
	clone := storagetest.CreateRepo(t, target, "/tmp/another-clone")
	require.NoError(t, pgsync.SetRepoIdentity(target, clone.ID, identity))
	placeholderID, err := pgsync.GetOrCreateRepoByIdentity(target, identity, "")
	require.NoError(t, err)
	otherRepo := storagetest.CreateRepo(t, target, "/tmp/other-repo")
	require.NoError(t, pgsync.SetRepoIdentity(target, otherRepo.ID, "example/other"))
	for _, tc := range []struct {
		name    string
		parent  *int64
		repoID  int64
		invalid int
	}{
		{"explicit unrelated parent", &unrelated, peerRepo.ID, 0},
		{"same identity placeholder", nil, placeholderID, 1},
		{"different identity", nil, otherRepo.ID, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			_, err := target.Exec("UPDATE review_jobs SET parent_job_id=?,repo_id=? WHERE source='rebuttal'", tc.parent, tc.repoID)
			require.NoError(t, err)
			stats, err := GetFindingStats(t.Context(), target, SummaryOptions{RepoPath: peerRepo.RootPath, Branch: "topic"}, "severity")
			require.NoError(t, err)
			assert.Equal(0, stats.Total.Confirmed)
			assert.Equal(1, stats.Total.Unlabeled)
			assert.Equal(tc.invalid, stats.Rebuttals.Invalid)
		})
	}
}

type findingQueryCounter struct {
	storage.Querier
	assessments int
	total       int
}

func (q *findingQueryCounter) Query(query string, args ...any) (*sql.Rows, error) {
	q.total++
	if strings.Contains(query, "'rebuttal'") {
		q.assessments++
	}
	return q.Querier.Query(query, args...)
}

func (q *findingQueryCounter) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q.total++
	return q.Querier.QueryContext(ctx, query, args...)
}

func TestFindingStatsQueryCountDoesNotGrowWithReviews(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	seed := func(experiment, member string) {
		run := storagetest.TestUUID("run-" + experiment)
		parent := findingStatsReview(t, db, repo.ID, storage.JobTypeSynthesis, []structuredreview.Finding{})
		_, err := db.Exec("UPDATE review_jobs SET panel_run_uuid=?,panel_role='synthesis',panel_name='panel' WHERE id=?", run, parent)
		require.NoError(t, err)
		execution := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{})
		_, err = db.Exec("UPDATE review_jobs SET panel_run_uuid=?,panel_role='member',panel_member_name=? WHERE id=?", run, member, execution)
		require.NoError(t, err)
		assignExperiment(t, db, storage.ReviewUnitPanel, run, experiment)
	}
	collect := func(group string) (*FindingStats, int) {
		tx, err := db.Begin()
		require.NoError(t, err)
		defer tx.Rollback()
		q := &findingQueryCounter{Querier: tx}
		stats, err := findingStats(t.Context(), q, SummaryOptions{AsOf: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)}, group)
		require.NoError(t, err)
		return stats, q.total
	}
	seed("one", "alpha")
	_, armQueries := collect("arm")
	_, memberQueries := collect("member")
	seed("two", "beta")
	seed("three", "beta")
	findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{})

	stats, queries := collect("arm")
	assert.Equal(t, armQueries, queries)
	reviewsByArm := map[string]int{}
	costByArm := map[string]float64{}
	for _, row := range stats.Rows {
		reviewsByArm[row.Key] = row.Reviews
		costByArm[row.Key] = row.Cost.TotalUSD
	}
	assert.Equal(t, map[string]int{"one@hash/experiment": 1, "two@hash/experiment": 1, "three@hash/experiment": 1, "unassigned": 1}, reviewsByArm)
	assert.Equal(t, map[string]float64{"one@hash/experiment": 4, "two@hash/experiment": 4, "three@hash/experiment": 4, "unassigned": 2}, costByArm)

	stats, queries = collect("member")
	assert.Equal(t, memberQueries, queries)
	runsByMember := map[string]int{}
	for _, row := range stats.Members.Rows {
		runsByMember[row.MemberName] = row.Runs
	}
	assert.Equal(t, map[string]int{"alpha": 1, "beta": 2}, runsByMember)
}

func TestFindingStatsScansAssessmentsOnce(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	for range 3 {
		parent := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{{Severity: "high", Problem: "unique bug", Fix: "repair"}})
		review, err := db.GetReviewByJobID(parent)
		require.NoError(t, err)
		statsLabel(t, db, parent, findingVersionText(review), "unique bug", "confirmed", "2026-10-20 12:00:00")
	}
	tx, err := db.Begin()
	require.NoError(t, err)
	defer tx.Rollback()
	q := &findingQueryCounter{Querier: tx}
	stats, err := findingStats(t.Context(), q, SummaryOptions{AsOf: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)}, "severity")
	require.NoError(t, err)
	assert.Equal(t, 3, stats.Total.Confirmed)
	assert.Equal(t, 1, q.assessments, "selected reviews share one assessment scan")
}

func findingStatsReview(t *testing.T, db *storage.DB, repoID int64, typ string, fs []structuredreview.Finding) int64 {
	t.Helper()
	j, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repoID, GitRef: "a..b", JobType: typ, Agent: "logical-agent", Model: "logical-model", Branch: "topic"})
	require.NoError(t, err)
	_, err = db.Exec("UPDATE review_jobs SET status='running', started_at='2026-10-20 09:00:00', enqueued_at='2026-10-01 09:00:00' WHERE id=?", j.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, j.ID, "display-agent", "prompt", "- High — Bug"))
	raw, err := json.Marshal(structuredreview.Document{SchemaVersion: 2, Summary: "review", Verdict: "fail", Findings: fs})
	require.NoError(t, err)
	_, err = db.Exec("UPDATE reviews SET structured_output=? WHERE job_id=?", string(raw), j.ID)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE review_jobs SET finished_at='2026-10-20 10:00:00',agent_invoked=1,token_usage=? WHERE id=?", `{"has_cost":true,"cost_usd":2}`, j.ID)
	require.NoError(t, err)
	return j.ID
}

func findingVersionText(review *storage.Review) string {
	return review.UUID.String() //nolint:forbidigo // The stored selection prompt is a text boundary.
}

func statsLabel(t *testing.T, db *storage.DB, parent int64, version, excerpt, outcome, finished string) int64 {
	t.Helper()
	prompt, err := rebuttal.EncodeSelection(rebuttal.Selection{ReviewUUID: version, Finding: excerpt}, "instructions")
	require.NoError(t, err)
	j, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: storagetest.CreateRepo(t, db, "/tmp/outcome-repo").ID, GitRef: "a..b", JobType: storage.JobTypeTask, Agent: "test", ParentJobID: parent, Source: storage.JobSourceRebuttal, Prompt: prompt})
	require.NoError(t, err)
	_, err = db.Exec("UPDATE review_jobs SET status='running',enqueued_at='2026-10-20 11:00:00',started_at='2026-10-20 11:00:00' WHERE id=?", j.ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, j.ID, "test", prompt, `{"outcome":"`+outcome+`","explanation":"verified evidence"}`))
	_, err = db.Exec("UPDATE review_jobs SET finished_at=? WHERE id=?", finished, j.ID)
	require.NoError(t, err)
	return j.ID
}

func TestFindingStatsOutcomes(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	fs := []structuredreview.Finding{{Severity: "high", Problem: "unique bug", Fix: "repair"}, {Severity: "low", Problem: "second bug", Fix: "repair"}}
	id := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, fs)
	rv, err := db.GetReviewByJobID(id)
	require.NoError(t, err)
	statsLabel(t, db, id, findingVersionText(rv), "unique\n bug", "confirmed", "2026-10-20 12:00:00")
	statsLabel(t, db, id, "stale-version", "unique bug", "refuted", "2026-10-20 13:00:00")
	statsLabel(t, db, id, findingVersionText(rv), "second bug", "superseded", "2026-10-20 14:00:00")
	require.NoError(t, db.MarkReviewClosedByJobID(id, true))
	opts := SummaryOptions{Since: time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC), AsOf: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC), Findings: true, MinSamples: 5}
	s, err := GetSummary(db, opts)
	require.NoError(t, err)
	assert.Equal(t, 3, s.Overview.Total, "only rebuttal tasks were enqueued in the old summary window")
	f := s.Findings
	require.NotNil(t, f)
	assert.Equal(t, 1, f.LogicalReviews)
	assert.Equal(t, 1, f.StructuredReviews)
	assert.Equal(t, 2, f.Total.Findings)
	assert.Equal(t, 1, f.Total.Confirmed)
	assert.Equal(t, 1, f.Total.Superseded)
	assert.Equal(t, 1, f.Total.Labeled)
	assert.Equal(t, 0, f.Total.Unlabeled)
	assert.Nil(t, f.Total.ConfirmedRate)
	assert.Equal(t, "below_minimum", f.Total.RateState)
	assert.Equal(t, 1, f.Total.FailingReviews)
	assert.Equal(t, 1, f.Total.ClosedReviews)
	require.Len(t, f.Rows, 2)
	assert.Equal(t, "high", f.Rows[0].Key)
	assert.Equal(t, 1, f.Rows[0].Cost.JobsTotal)
	assert.InDelta(t, 2.0, f.Rows[0].Cost.TotalUSD, 0.0001)
	assert.Equal(t, 1, f.Rows[1].Cost.JobsTotal)
	assert.InDelta(t, 2.0, f.Rows[1].Cost.TotalUSD, 0.0001)
	assert.Equal(t, 1, f.Cost.JobsTotal)
	assert.InDelta(t, 2.0, f.Cost.TotalUSD, 0.0001)
	require.Len(t, f.Evidence, 2)
	assert.Equal(t, "confirmed", f.Evidence[0].Outcome)
	for by, key := range map[string]string{"agent": "logical-agent", "model": "logical-model", "arm": "unassigned"} {
		grouped, err := GetFindingStats(t.Context(), db, opts, by)
		require.NoError(t, err)
		require.Len(t, grouped.Rows, 1)
		assert.Equal(t, key, grouped.Rows[0].Key)
		assert.Equal(t, 2, grouped.Rows[0].Findings)
		assert.InDelta(t, 2.0, grouped.Rows[0].Cost.TotalUSD, 0.0001)
	}
}

func TestFindingStatsPopulationAndCoverage(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	fs := []structuredreview.Finding{{Severity: "low", Problem: "bug", Fix: "repair"}}
	for _, typ := range []string{storage.JobTypeReview, storage.JobTypeRange, storage.JobTypeDirty, storage.JobTypeSynthesis, storage.JobTypeTask, storage.JobTypeFix, storage.JobTypeInsights, storage.JobTypeCompact, storage.JobTypeGoalReview} {
		findingStatsReview(t, db, repo.ID, typ, fs)
	}
	empty := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{})
	legacy := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, fs)
	_, err := db.Exec("UPDATE reviews SET structured_output=NULL WHERE job_id=?", legacy)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE review_jobs SET panel_role='member' WHERE id=?", empty)
	require.NoError(t, err)
	f, err := GetFindingStats(t.Context(), db, SummaryOptions{}, "severity")
	require.NoError(t, err)
	assert.Equal(t, 5, f.LogicalReviews)
	assert.Equal(t, 4, f.StructuredReviews)
	assert.Equal(t, 4, f.Total.Findings)
	f, err = GetFindingStats(t.Context(), db, SummaryOptions{Branch: "absent"}, "agent")
	require.NoError(t, err)
	assert.Zero(t, f.LogicalReviews)
	_, err = GetFindingStats(t.Context(), db, SummaryOptions{}, "bad")
	require.Error(t, err)
}

func TestFindingStatsReviewTypeAliasesShareCell(t *testing.T) {
	t.Parallel()
	checks := assert.New(t)
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	// Storage and sync retain the legacy names for the default review type.
	for _, reviewType := range []string{"", "default", "general", "review"} {
		parent := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{
			{Severity: "high", Problem: "lost result", Fix: "persist before return"},
		})
		_, err := db.Exec("UPDATE review_jobs SET review_type=? WHERE id=?", reviewType, parent)
		require.NoError(t, err)
		review, err := db.GetReviewByJobID(parent)
		require.NoError(t, err)
		statsLabel(t, db, parent, findingVersionText(review), "lost result", "confirmed", "2026-10-20 12:00:00")
	}
	stats, err := GetFindingStats(t.Context(), db, SummaryOptions{MinSamples: 3}, "review-type")
	require.NoError(t, err)
	require.Len(t, stats.Rows, 1, "default review aliases share one outcome denominator")
	checks.Equal("default", stats.Rows[0].Key)
	checks.Equal(4, stats.Rows[0].Labeled)
	checks.Equal("available", stats.Rows[0].RateState)
	require.NotNil(t, stats.Rows[0].ConfirmedRate)
	checks.InDelta(1.0, *stats.Rows[0].ConfirmedRate, 0.0001)
}

func TestFindingStatsLatestValidAndIneligibleLabels(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	fs := []structuredreview.Finding{{Severity: "high", Problem: "unique bug", Fix: "shared repair"}, {Severity: "low", Problem: "other bug", Fix: "shared repair"}}
	id := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, fs)
	rv, err := db.GetReviewByJobID(id)
	require.NoError(t, err)
	latest := statsLabel(t, db, id, findingVersionText(rv), "unique bug", "refuted", "2026-10-20 12:00:00")
	first := statsLabel(t, db, id, findingVersionText(rv), "unique bug", "confirmed", "2026-10-20 12:00:00")
	_, err = db.Exec("UPDATE review_jobs SET uuid=? WHERE id=?", "00000000-0000-4000-8000-000000000001", first)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE review_jobs SET uuid=? WHERE id=?", "00000000-0000-4000-8000-000000000002", latest)
	require.NoError(t, err)
	bad := statsLabel(t, db, id, findingVersionText(rv), "unique bug", "confirmed", "2026-10-20 13:00:00")
	_, err = db.Exec("UPDATE reviews SET output='invalid assessment' WHERE job_id=?", bad)
	require.NoError(t, err)
	statsLabel(t, db, id, findingVersionText(rv), "shared repair", "confirmed", "2026-10-20 13:00:00")
	unbound := statsLabel(t, db, id, findingVersionText(rv), "unique bug", "confirmed", "2026-10-20 14:00:00")
	require.NoError(t, db.SaveJobPrompt(unbound, "instructions\nOriginal finding: counterfeit marker"))
	statsLabel(t, db, id, findingVersionText(rv), "unique bug", "confirmed", "2026-10-22 16:00:00")
	ci := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, fs)
	ciRV, err := db.GetReviewByJobID(ci)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE review_jobs SET source='ci' WHERE id=?", ci)
	require.NoError(t, err)
	statsLabel(t, db, ci, findingVersionText(ciRV), "unique bug", "confirmed", "2026-10-20 12:00:00")
	panel := findingStatsReview(t, db, repo.ID, storage.JobTypeSynthesis, fs)
	panelRV, err := db.GetReviewByJobID(panel)
	require.NoError(t, err)
	statsLabel(t, db, panel, findingVersionText(panelRV), "unique bug", "confirmed", "2026-10-20 12:00:00")
	f, err := GetFindingStats(t.Context(), db, SummaryOptions{AsOf: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC), MinSamples: 1}, "severity")
	require.NoError(t, err)
	assert.Equal(t, 1, f.Total.Refuted)
	assert.Zero(t, f.Total.Confirmed)
	assert.Equal(t, 5, f.Total.Unlabeled)
	require.NotNil(t, f.Total.ConfirmedRate)
	assert.Zero(t, *f.Total.ConfirmedRate)
	assert.Equal(t, 2, f.Rebuttals.Valid)
	assert.Equal(t, 1, f.Rebuttals.Ambiguous)
	assert.Equal(t, 1, f.Rebuttals.Unbound)
	assert.Equal(t, 1, f.Rebuttals.Invalid)
	assert.Equal(t, 2, f.Rebuttals.Ineligible)
	assert.Equal(t, latest, f.Evidence[0].AssessmentJobID)
	assert.Equal(t, 2, f.EligibleFindings)
	statsLabel(t, db, id, findingVersionText(rv), "unique bug", "superseded", "2026-10-20 16:00:00")
	f, err = GetFindingStats(t.Context(), db, SummaryOptions{AsOf: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)}, "severity")
	require.NoError(t, err)
	assert.Zero(t, f.Total.Labeled)
	assert.Zero(t, f.Total.Refuted)
	assert.Equal(t, 1, f.Total.Superseded)
}

func TestFindingStatsDocumentCoverageAndFilters(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	docs := []*string{nil, new(`{`), new(`{"schema_version":0,"legacy":{"markdown":"historical","recorded_verdict":null}}`), new(`{"schema_version":2,"summary":"cannot assess","verdict":"unable_to_review","findings":[]}`), new(`{"schema_version":2,"summary":"clean","verdict":"pass","findings":[]}`)}
	for _, doc := range docs {
		id := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{})
		_, err := db.Exec("UPDATE reviews SET structured_output=? WHERE job_id=?", doc, id)
		require.NoError(t, err)
	}
	f, err := GetFindingStats(t.Context(), db, SummaryOptions{RepoPath: repo.RootPath, Branch: "topic"}, "agent")
	require.NoError(t, err)
	assert.Equal(t, 5, f.LogicalReviews)
	assert.Equal(t, 1, f.StructuredReviews)
	assert.Equal(t, 1, f.MissingDocuments)
	assert.Equal(t, 1, f.InvalidDocuments)
	assert.Equal(t, 1, f.LegacyDocuments)
	assert.Equal(t, 1, f.UnableDocuments)
	require.Len(t, f.Rows, 1)
	assert.Equal(t, 5, f.Rows[0].Reviews)
	assert.Zero(t, f.Total.Findings)
	assert.Nil(t, f.Total.ConfirmedRate)
	f, err = GetFindingStats(t.Context(), db, SummaryOptions{RepoPath: "/tmp/other-repo"}, "agent")
	require.NoError(t, err)
	assert.Zero(t, f.LogicalReviews)
	f, err = GetFindingStats(t.Context(), db, SummaryOptions{AsOf: time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)}, "agent")
	require.NoError(t, err)
	assert.Zero(t, f.LogicalReviews)
	f, err = GetFindingStats(t.Context(), db, SummaryOptions{Since: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)}, "agent")
	require.NoError(t, err)
	assert.Zero(t, f.LogicalReviews)
}

func TestFindingStatsWholePanelRetainedCost(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	parent := findingStatsReview(t, db, repo.ID, storage.JobTypeSynthesis, []structuredreview.Finding{})
	run := "00000000-0000-4000-8000-000000000011"
	_, err := db.Exec("UPDATE review_jobs SET panel_run_uuid=?,panel_role='synthesis',agent_invoked=0,token_usage=NULL WHERE id=?", run, parent)
	require.NoError(t, err)
	for i := range 3 {
		member := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{})
		_, err = db.Exec("UPDATE review_jobs SET panel_run_uuid=?,panel_role='member',non_voting=?,status='failed',token_usage=NULL WHERE id=?", run, i == 1, member)
		require.NoError(t, err)
		switch i {
		case 0:
			_, err = db.Exec("UPDATE review_jobs SET attempt_dropped=1,token_usage=? WHERE id=?", `{"has_cost":true,"cost_usd":0}`, member)
		case 2:
			_, err = db.Exec("UPDATE review_jobs SET agent_invoked=0 WHERE id=?", member)
		}
		require.NoError(t, err)
	}
	f, err := GetFindingStats(t.Context(), db, SummaryOptions{}, "agent")
	require.NoError(t, err)
	assert.Equal(t, 1, f.LogicalReviews)
	require.Len(t, f.Rows, 1)
	assert.Equal(t, "logical-agent", f.Rows[0].Key, "passthrough review display-agent cannot replace parent configuration")
	assert.Equal(t, 2, f.Rows[0].Cost.JobsTotal)
	assert.Equal(t, 1, f.Rows[0].Cost.JobsWithCost)
	assert.Zero(t, f.Rows[0].Cost.TotalUSD)
	assert.False(t, f.Rows[0].Cost.Complete)
	assert.Nil(t, f.Rows[0].CostPerConfirmed)
	f, err = GetFindingStats(t.Context(), db, SummaryOptions{}, "severity")
	require.NoError(t, err)
	assert.Empty(t, f.Rows)
	assert.Equal(t, 2, f.Cost.JobsTotal)
}

func TestFindingStatsRetainsPartiallyPricedSpend(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	id := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{
		{Severity: "high", Problem: "unique bug", Fix: "repair"},
	})
	review, err := db.GetReviewByJobID(id)
	require.NoError(t, err)
	statsLabel(t, db, id, findingVersionText(review), "unique bug", "confirmed", "2026-10-20 12:00:00")
	_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET token_usage=? WHERE id=?",
		`{"has_cost":true,"cost_usd":2.5,"expected_provider_sessions":2,"provider_session_ids":["review-session"]}`, id)
	require.NoError(t, err)

	stats, err := GetFindingStats(t.Context(), db, SummaryOptions{}, "severity")
	require.NoError(t, err)
	require.Len(t, stats.Rows, 1)
	row := stats.Rows[0]
	want := jobcost.CostAggregate{JobsTotal: 1, TotalUSD: 2.5}
	assert.Equal(t, want, stats.Cost)
	assert.Equal(t, want, row.Cost)
	assert.Equal(t, 1, row.Confirmed)
	require.NotNil(t, row.CostPerConfirmed)
	assert.InDelta(t, 2.5, *row.CostPerConfirmed, 0.0001)
}

func TestFindingStatsCompletionOrderKeepsSubsecondPrecision(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		db := testutil.OpenTestDB(t)
		repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
		id := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{{Severity: "high", Problem: "bug", Fix: "repair"}})
		_, err := db.Exec("UPDATE review_jobs SET enqueued_at=?,started_at=?,finished_at=? WHERE id=?",
			storage.PreciseTimestampAt(time.Now().Add(-2*time.Second)), storage.PreciseTimestampAt(time.Now().Add(-2*time.Second)), storage.PreciseTimestampAt(time.Now().Add(-time.Second)), id)
		require.NoError(t, err)
		rv, err := db.GetReviewByJobID(id)
		require.NoError(t, err)
		prompt, err := rebuttal.EncodeSelection(rebuttal.Selection{ReviewUUID: findingVersionText(rv), Finding: "bug"}, "instructions")
		require.NoError(t, err)
		var jobs []int64
		var completed []time.Time
		for _, tc := range []struct{ outcome, uuid string }{
			{"confirmed", "00000000-0000-4000-8000-000000000099"},
			{"refuted", "00000000-0000-4000-8000-000000000001"},
		} {
			job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "a..b", JobType: storage.JobTypeTask, Agent: "test", ParentJobID: id, Source: storage.JobSourceRebuttal, Prompt: prompt})
			require.NoError(t, err)
			// SQLite's enqueue default uses its real clock outside synctest.
			_, err = db.Exec("UPDATE review_jobs SET uuid=?,enqueued_at=? WHERE id=?", tc.uuid, storage.PreciseTimestampAt(time.Now()), job.ID)
			require.NoError(t, err)
			claimed, err := db.ClaimJob("worker")
			require.NoError(t, err)
			require.NotNil(t, claimed)
			require.Equal(t, job.ID, claimed.ID)
			time.Sleep(100*time.Microsecond + time.Nanosecond)
			finished := time.Now()
			require.NoError(t, db.CompleteJob(job.ID, "test", `{"outcome":"`+tc.outcome+`","explanation":"verified evidence"}`))
			stored, err := db.GetJobByID(job.ID)
			require.NoError(t, err)
			require.NotNil(t, stored.FinishedAt)
			assert.Equal(finished.UnixNano(), stored.FinishedAt.UnixNano(), "CompleteJob must retain assessment precision")
			jobs = append(jobs, job.ID)
			completed = append(completed, finished)
		}
		assert.Equal(completed[0].Truncate(time.Second), completed[1].Truncate(time.Second))
		first, err := GetFindingStats(t.Context(), db, SummaryOptions{AsOf: completed[0]}, "severity")
		require.NoError(t, err)
		require.Len(t, first.Evidence, 1)
		assert.Equal(1, first.Total.Confirmed)
		assert.Equal(jobs[0], first.Evidence[0].AssessmentJobID)
		latest, err := GetFindingStats(t.Context(), db, SummaryOptions{AsOf: completed[1]}, "severity")
		require.NoError(t, err)
		require.Len(t, latest.Evidence, 1)
		assert.Equal(2, latest.Rebuttals.Valid)
		assert.Equal(1, latest.Total.Refuted)
		assert.Equal(jobs[1], latest.Evidence[0].AssessmentJobID)
	})
}

func TestFindingStatsExactAsOfAndDistinctExecutionRows(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	asOf := time.Date(2026, 10, 20, 10, 0, 0, 1, time.UTC)
	parent := findingStatsReview(t, db, repo.ID, storage.JobTypeSynthesis, []structuredreview.Finding{
		{Severity: "high", Problem: "bug", Fix: "repair"},
		{Severity: "high", Problem: "another bug", Fix: "repair"},
	})
	run := "00000000-0000-4000-8000-000000000011"
	_, err := db.Exec("UPDATE review_jobs SET panel_run_uuid=?,panel_role='synthesis',agent_invoked=0,token_usage=NULL WHERE id=?", run, parent)
	require.NoError(t, err)
	member := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{})
	_, err = db.Exec("UPDATE review_jobs SET panel_run_uuid=?,panel_role='member' WHERE id=?", run, member)
	require.NoError(t, err)
	future := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{})
	_, err = db.Exec("UPDATE review_jobs SET finished_at='2026-10-20T10:00:00.000000002Z' WHERE id=?", future)
	require.NoError(t, err)
	f, err := GetFindingStats(t.Context(), db, SummaryOptions{AsOf: asOf}, "severity")
	require.NoError(t, err)
	assert.Equal(t, 1, f.LogicalReviews)
	assert.Equal(t, 2, f.Total.Findings)
	assert.Equal(t, 1, f.Cost.JobsTotal)
	assert.InDelta(t, 2.0, f.Cost.TotalUSD, 0.0001)
	require.Len(t, f.Rows, 1)
	assert.Equal(t, 1, f.Rows[0].Cost.JobsTotal)
	_, err = db.Exec("UPDATE review_jobs SET finished_at='2026-10-20T10:00:00.000000002Z' WHERE id=?", member)
	require.NoError(t, err)
	f, err = GetFindingStats(t.Context(), db, SummaryOptions{AsOf: asOf}, "severity")
	require.NoError(t, err)
	assert.Zero(t, f.Cost.JobsTotal)
}

func TestFindingStatsQualifiedArmGroups(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	machineID, err := db.GetMachineID()
	require.NoError(t, err)
	for _, definition := range []struct{ id, hash string }{{"alpha", "hash-one"}, {"beta", "hash-two"}} {
		id := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{{Severity: "low", Problem: "below threshold", Fix: "repair"}})
		_, err := db.Exec("UPDATE reviews SET verdict_bool=1,closed=1 WHERE job_id=?", id)
		require.NoError(t, err)
		job, err := db.GetJobByID(id)
		require.NoError(t, err)
		require.NotNil(t, job.UUID)
		require.NoError(t, storage.InsertExperimentAssignmentTx(t.Context(), db, storage.ReviewUnitJob, *job.UUID, &storage.ExperimentAssignmentInput{
			ExperimentID: definition.id, DefinitionHash: definition.hash, DefinitionJSON: "{}",
			Arm: "experiment", SubjectHash: "subject", EffectiveConfigHash: "config", EffectiveConfigJSON: "{}",
		}, machineID, time.Now()))
		err = storage.InsertExperimentAssignmentTx(t.Context(), db, storage.ReviewUnitJob, *job.UUID, &storage.ExperimentAssignmentInput{
			ExperimentID: definition.id + "-other", DefinitionHash: "other-hash", DefinitionJSON: "{}",
			Arm: "default", SubjectHash: "subject", EffectiveConfigHash: "config", EffectiveConfigJSON: "{}",
		}, machineID, time.Now())
		require.ErrorContains(t, err, "conflicting experiment assignment")
	}
	f, err := GetFindingStats(t.Context(), db, SummaryOptions{}, "arm")
	require.NoError(t, err)
	assert.Equal(t, 2, f.LogicalReviews)
	assert.Equal(t, 2, f.Total.Findings)
	assert.Equal(t, 2, f.Cost.JobsTotal)
	assert.Zero(t, f.Total.Confirmed)
	assert.Equal(t, 2, f.Total.Unlabeled)
	assert.Zero(t, f.Total.FailingReviews)
	require.Len(t, f.Rows, 2)
	assert.Equal(t, "alpha@hash-one/experiment", f.Rows[0].Key)
	assert.Equal(t, "beta@hash-two/experiment", f.Rows[1].Key)
	for _, row := range f.Rows {
		assert.Equal(t, 1, row.Findings)
		assert.Equal(t, 1, row.Cost.JobsTotal)
	}
}

func FuzzFindingCostConservation(f *testing.F) {
	f.Add(uint16(2), uint16(3), true)
	f.Fuzz(func(t *testing.T, first, second uint16, priced bool) {
		costs := []findingExecutionCost{{id: 1, cost: jobcost.CostAggregate{JobsTotal: 1, JobsWithCost: 1, TotalUSD: float64(first)}}}
		other := jobcost.CostAggregate{JobsTotal: 1}
		if priced {
			other.JobsWithCost = 1
			other.TotalUSD = float64(second)
		}
		costs = append(costs, findingExecutionCost{id: 2, cost: other})
		var total jobcost.CostAggregate
		seen := map[int64]bool{}
		addDistinctFindingCost(&total, costs, seen)
		firstTotal := total
		addDistinctFindingCost(&total, costs, seen)
		assert.Equal(t, firstTotal, total, "repeated retained execution rows cannot multiply spend")
		assert.Equal(t, 2, total.JobsTotal)
		assert.LessOrEqual(t, total.JobsWithCost, total.JobsTotal)
		finishFindingCost(&total)
		assert.Equal(t, priced, total.Complete)
	})
}

func TestFindingRateDenominators(t *testing.T) {
	t.Parallel()
	counts := FindingOutcomeCounts{Findings: 10, Confirmed: 3, Refuted: 2, Superseded: 4, Unlabeled: 1, FailingReviews: 3, ClosedReviews: 1}
	finishFindingCounts(&counts, 5)
	assert.Equal(t, 5, counts.Labeled)
	require.NotNil(t, counts.ConfirmedRate)
	assert.InDelta(t, 0.6, *counts.ConfirmedRate, 0.0001)
	require.NotNil(t, counts.ResolutionRate)
	assert.InDelta(t, 1.0/3, *counts.ResolutionRate, 0.0001)
	assert.Equal(t, "available", counts.RateState)
}

func TestFindingStatsLegacyJobSignals(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	commit := storagetest.CreateCommit(t, db, repo.ID, "legacy-sha")
	for _, kind := range []string{"commit", "range", "diff", "task"} {
		id := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{})
		_, err := db.Exec("UPDATE review_jobs SET job_type='',git_ref=? WHERE id=?", kind, id)
		require.NoError(t, err)
		switch kind {
		case "commit":
			_, err = db.Exec("UPDATE review_jobs SET commit_id=? WHERE id=?", commit.ID, id)
		case "range":
			_, err = db.Exec("UPDATE review_jobs SET git_ref='base..head' WHERE id=?", id)
		case "diff":
			_, err = db.Exec("UPDATE job_content SET diff_content=zstd_compress('snapshot diff') WHERE job_id=?", id)
		}
		require.NoError(t, err)
	}
	f, err := GetFindingStats(t.Context(), db, SummaryOptions{}, "agent")
	require.NoError(t, err)
	assert.Equal(t, 3, f.LogicalReviews)
	assert.Equal(t, 3, f.StructuredReviews)
}

func TestFindingStatsLargeStoredSelection(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	finding := strings.Repeat("synthetic finding context ", 2048) + "unique ending"
	id := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{{Severity: "high", Problem: finding, Fix: "repair"}})
	rv, err := db.GetReviewByJobID(id)
	require.NoError(t, err)
	prompt, err := rebuttal.EncodeSelection(rebuttal.Selection{ReviewUUID: findingVersionText(rv), Finding: finding}, strings.Repeat("quoted synthetic explanation\n", 4096))
	require.NoError(t, err)
	task, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "a..b", JobType: storage.JobTypeTask, Agent: "test", ParentJobID: id, Source: storage.JobSourceRebuttal, Prompt: prompt})
	require.NoError(t, err)
	_, err = db.Exec("UPDATE review_jobs SET status='running',enqueued_at='2026-10-20 11:00:00',started_at='2026-10-20 11:00:00' WHERE id=?", task.ID)
	require.NoError(t, err)
	require.NoError(t, db.CompleteJob(task.ID, "test", `{"outcome":"confirmed","explanation":"verified synthetic evidence"}`))
	_, err = db.Exec("UPDATE review_jobs SET finished_at='2026-10-20 12:00:00' WHERE id=?", task.ID)
	require.NoError(t, err)
	stats, err := GetFindingStats(t.Context(), db, SummaryOptions{}, "severity")
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Total.Confirmed)
	require.Len(t, stats.Evidence, 1)
	assert.Equal(t, finding, stats.Evidence[0].Finding.Problem)
	assert.Equal(t, task.ID, stats.Evidence[0].AssessmentJobID)
	assert.Equal(t, "verified synthetic evidence", stats.Evidence[0].Explanation)
}

func TestFindingStatsChronologyStoredPrecision(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	parent := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{{Severity: "high", Problem: "unique bug", Fix: "repair"}})
	review, err := db.GetReviewByJobID(parent)
	require.NoError(t, err)
	task := statsLabel(t, db, parent, findingVersionText(review), "unique bug", "confirmed", "2026-10-20T12:00:00Z")
	const parentQueued = "2026-10-20T09:00:00Z"
	const parentFinished = "2026-10-20T10:00:00Z"
	const taskQueued = "2026-10-20T11:00:00Z"
	const taskStarted = "2026-10-20T11:00:00.250000000Z"
	const taskFinished = "2026-10-20T11:00:00Z"
	for _, tc := range []struct {
		name                                                    string
		parentQueued, parentFinished, queued, started, finished string
		positive                                                int
	}{
		{"rounded task completion", parentQueued, parentFinished, taskQueued, taskStarted, taskFinished, 1},
		{"rounded rerun parent completion", "2026-10-20T10:00:00.250000000Z", parentFinished, taskQueued, taskStarted, taskFinished, 1},
		{"rounded task enqueue after precise parent", parentQueued, "2026-10-20T11:00:00.250000000Z", taskQueued, "2026-10-20T11:00:00.500000000Z", taskFinished, 1},
		{"rounded claim in precise enqueue second", parentQueued, parentFinished, "2026-10-20T11:00:00.250000000Z", "2026-10-20T11:00:00Z", taskFinished, 1},
		{"task completion earlier second", parentQueued, parentFinished, taskQueued, taskStarted, "2026-10-20T10:59:59Z", 0},
		{"parent completion earlier second", "2026-10-20T10:00:01.250000000Z", parentFinished, taskQueued, taskStarted, taskFinished, 0},
		{"task enqueue earlier second", parentQueued, parentFinished, "2026-10-20T09:59:59Z", taskStarted, taskFinished, 0},
		{"claim earlier second", parentQueued, parentFinished, taskQueued, "2026-10-20T10:59:59.250000000Z", taskFinished, 0},
		{"precise task completion reversed", parentQueued, parentFinished, taskQueued, taskStarted, "2026-10-20T11:00:00.100000000Z", 0},
		{"precise zero task completion reversed", parentQueued, parentFinished, taskQueued, taskStarted, "2026-10-20T11:00:00.000000000Z", 0},
		{"precise zero parent completion reversed", "2026-10-20T10:00:00.250000000Z", "2026-10-20T10:00:00.000000000Z", taskQueued, taskStarted, taskFinished, 0},
		{"precise task enqueue reversed", parentQueued, "2026-10-20T11:00:00.500000000Z", "2026-10-20T11:00:00.250000000Z", taskStarted, taskFinished, 0},
		{"precise zero claim reversed", parentQueued, parentFinished, "2026-10-20T11:00:00.250000000Z", "2026-10-20T11:00:00.000000000Z", taskFinished, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			_, err := db.Exec("UPDATE review_jobs SET enqueued_at=?,started_at=?,finished_at=? WHERE id=?", tc.parentQueued, tc.parentQueued, tc.parentFinished, parent)
			require.NoError(t, err)
			_, err = db.Exec("UPDATE review_jobs SET enqueued_at=?,started_at=?,finished_at=? WHERE id=?", tc.queued, tc.started, tc.finished, task)
			require.NoError(t, err)
			stats, err := GetFindingStats(t.Context(), db, SummaryOptions{AsOf: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)}, "severity")
			require.NoError(t, err)
			assert.Equal(1, stats.LogicalReviews, "parent remains in the completion-window population")
			assert.Equal(tc.positive, stats.Total.Confirmed)
			assert.Equal(tc.positive, stats.Rebuttals.Valid)
			assert.Equal(1-tc.positive, stats.Rebuttals.Invalid)
		})
	}
}

func TestFindingStatsRerunClassifiesStaleAssessment(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	parent := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{{Severity: "high", Problem: "unique bug", Fix: "repair"}})
	review, err := db.GetReviewByJobID(parent)
	require.NoError(t, err)
	statsLabel(t, db, parent, findingVersionText(review), "unique bug", "confirmed", "2026-10-20 12:00:00")
	_, err = db.Exec("UPDATE reviews SET uuid=? WHERE job_id=?", "00000000-0000-4000-8000-000000000099", parent)
	require.NoError(t, err)
	_, err = db.Exec("UPDATE review_jobs SET finished_at='2026-10-20 13:00:00' WHERE id=?", parent)
	require.NoError(t, err)
	stats, err := GetFindingStats(t.Context(), db, SummaryOptions{AsOf: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)}, "severity")
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Rebuttals.Stale)
	assert.Zero(t, stats.Rebuttals.Invalid)
	assert.Equal(t, 1, stats.Total.Unlabeled)
}

func TestFindingStatsSkipsUnrelatedParentPrompt(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	parent := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{{Severity: "high", Problem: "unique bug", Fix: "repair"}})
	other := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, nil)
	_, err := db.Exec("UPDATE review_jobs SET branch='other' WHERE id=?", other)
	require.NoError(t, err)
	task := statsLabel(t, db, other, "other-version", "bug", "confirmed", "2026-10-20 12:00:00")
	_, err = db.Exec("UPDATE job_content SET prompt=? WHERE job_id=?", []byte{0x28, 0xb5, 0x2f, 0xfd, 0xff}, task)
	require.NoError(t, err)
	stats, err := GetFindingStats(t.Context(), db, SummaryOptions{Branch: "topic", AsOf: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)}, "severity")
	require.NoError(t, err)
	assert.Equal(t, 1, stats.LogicalReviews)
	assert.Equal(t, parent, stats.Evidence[0].JobID)
}

func TestFindingStatsIgnoresIrrelevantCorruptCandidates(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	sibling := storagetest.CreateRepo(t, db, "/tmp/outcome-sibling")
	other := storagetest.CreateRepo(t, db, "/tmp/outcome-other")
	require.NoError(t, pgsync.SetRepoIdentity(db, repo.ID, "example/selected"))
	require.NoError(t, pgsync.SetRepoIdentity(db, sibling.ID, "example/selected"))
	require.NoError(t, pgsync.SetRepoIdentity(db, other.ID, "example/other"))
	parent := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{{Severity: "high", Problem: "unique bug", Fix: "repair"}})
	review, err := db.GetReviewByJobID(parent)
	require.NoError(t, err)
	prompt, err := rebuttal.EncodeSelection(rebuttal.Selection{ReviewUUID: findingVersionText(review), Finding: "unique bug"}, "instructions")
	require.NoError(t, err)
	task := statsLabel(t, db, parent, findingVersionText(review), "unique bug", "confirmed", "2026-10-20T12:00:00.000000000Z")
	opts := SummaryOptions{RepoPath: repo.RootPath, Branch: "topic", AsOf: time.Date(2026, 10, 20, 12, 0, 0, 1, time.UTC)}
	for _, tc := range []struct {
		name, status, enqueued, finished                        string
		sibling, other, otherBranch, linked, corrupt, wantError bool
		valid, invalid                                          int
	}{
		{name: "queued", status: "queued", enqueued: "2026-10-20T11:00:00Z", corrupt: true},
		{name: "running sibling", status: "running", enqueued: "2026-10-20T11:00:00Z", sibling: true, corrupt: true},
		{name: "future enqueue nanosecond", status: "done", enqueued: "2026-10-20T12:00:00.000000002Z", finished: "2026-10-20T12:00:00Z", corrupt: true},
		{name: "future finish nanosecond sibling", status: "done", enqueued: "2026-10-20T11:00:00Z", finished: "2026-10-20T12:00:00.000000002Z", sibling: true, corrupt: true},
		{name: "at as-of", status: "done", enqueued: "2026-10-20T11:00:00Z", finished: "2026-10-20T12:00:00.000000001Z", valid: 1},
		{name: "malformed finish", status: "done", enqueued: "2026-10-20T11:00:00Z", finished: "invalid", invalid: 1},
		{name: "failed", status: "failed", enqueued: "2026-10-20T11:00:00Z", finished: "2026-10-20T12:00:00Z", invalid: 1},
		{name: "canceled", status: "canceled", enqueued: "2026-10-20T11:00:00Z", finished: "2026-10-20T12:00:00Z", invalid: 1},
		{name: "eligible sibling drift", status: "done", enqueued: "2026-10-20T11:00:00Z", finished: "2026-10-20T12:00:00Z", sibling: true, otherBranch: true, invalid: 1},
		{name: "different identity corrupt", status: "done", enqueued: "2026-10-20T11:00:00Z", finished: "2026-10-20T12:00:00Z", other: true, corrupt: true},
		{name: "different branch corrupt", status: "done", enqueued: "2026-10-20T11:00:00Z", finished: "2026-10-20T12:00:00Z", otherBranch: true, corrupt: true},
		{name: "linked corrupt despite different branch", status: "done", enqueued: "2026-10-20T11:00:00Z", finished: "2026-10-20T12:00:00Z", otherBranch: true, linked: true, corrupt: true, wantError: true},
		{name: "eligible corrupt", status: "done", enqueued: "2026-10-20T11:00:00Z", finished: "2026-10-20T12:00:00Z", corrupt: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoID := repo.ID
			if tc.sibling {
				repoID = sibling.ID
			} else if tc.other {
				repoID = other.ID
			}
			branch := "topic"
			if tc.otherBranch {
				branch = "other"
			}
			var parentID *int64
			if tc.linked {
				parentID = &parent
			}
			_, err := db.Exec("UPDATE review_jobs SET parent_job_id=?,repo_id=?,branch=?,status=?,enqueued_at=?,finished_at=? WHERE id=?", parentID, repoID, branch, tc.status, tc.enqueued, tc.finished, task)
			require.NoError(t, err)
			_, err = db.Exec("UPDATE job_content SET prompt=zstd_compress(?) WHERE job_id=?", prompt, task)
			require.NoError(t, err)
			if tc.corrupt {
				_, err = db.Exec("UPDATE job_content SET prompt=? WHERE job_id=?", []byte{0x28, 0xb5, 0x2f, 0xfd, 0xff}, task)
				require.NoError(t, err)
			}
			stats, err := GetFindingStats(t.Context(), db, opts, "severity")
			if tc.wantError {
				require.ErrorContains(t, err, "zstd_decompress")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 1, stats.LogicalReviews)
			assert.Equal(t, tc.valid, stats.Rebuttals.Valid)
			assert.Equal(t, tc.invalid, stats.Rebuttals.Invalid)
		})
	}
}

func TestFindingStatsCleanReviewRetainsPartialSpend(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	parent := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, nil)
	_, err := db.Exec("UPDATE review_jobs SET token_usage=? WHERE id=?", `{"has_cost":true,"cost_usd":2,"expected_provider_sessions":2,"provider_session_ids":["synthetic"]}`, parent)
	require.NoError(t, err)
	stats, err := GetFindingStats(t.Context(), db, SummaryOptions{AsOf: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)}, "severity")
	require.NoError(t, err)
	assert.Empty(t, stats.Rows)
	assert.InDelta(t, 2, stats.Cost.TotalUSD, 0.0001)
	assert.Equal(t, 1, stats.Cost.JobsTotal)
	assert.Zero(t, stats.Cost.JobsWithCost)
	assert.False(t, stats.Cost.Complete)
}

func TestFindingStatsSeverityOrder(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{
		{Severity: "low", Problem: "low bug", Fix: "repair"},
		{Severity: "critical", Problem: "critical bug", Fix: "repair"},
		{Severity: "medium", Problem: "medium bug", Fix: "repair"},
		{Severity: "high", Problem: "high bug", Fix: "repair"},
	})
	stats, err := GetFindingStats(t.Context(), db, SummaryOptions{AsOf: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)}, "severity")
	require.NoError(t, err)
	keys := make([]string, len(stats.Rows))
	for i, row := range stats.Rows {
		keys[i] = row.Key
	}
	assert.Equal(t, []string{"critical", "high", "medium", "low"}, keys)
}

func TestFindingStatsMalformedSelectionHeader(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	parent := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{
		{Severity: "high", Problem: "unique bug", Fix: "repair"},
	})
	review, err := db.GetReviewByJobID(parent)
	require.NoError(t, err)

	badParented := statsLabel(t, db, parent, findingVersionText(review), "unique bug", "confirmed", "2026-10-20 12:00:00")
	require.NoError(t, db.SaveJobPrompt(badParented, "roborev-rebuttal-selection-v1:!\nbody"))

	unknownMemberPayload := `{"review_uuid":"` + findingVersionText(review) + `","finding":"unique bug","extra":1}`
	badSyncedPrompt := "roborev-rebuttal-selection-v1:" + base64.RawStdEncoding.EncodeToString([]byte(unknownMemberPayload)) + "\nbody"
	badSynced := statsLabel(t, db, parent, findingVersionText(review), "unique bug", "confirmed", "2026-10-20 12:01:00")
	_, err = db.Exec("UPDATE review_jobs SET parent_job_id=NULL WHERE id=?", badSynced)
	require.NoError(t, err)
	require.NoError(t, db.SaveJobPrompt(badSynced, badSyncedPrompt))

	stats, err := GetFindingStats(t.Context(), db, SummaryOptions{AsOf: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)}, "severity")
	require.NoError(t, err)
	assert.Equal(1, stats.Rebuttals.Invalid, "malformed prefixed header on parented rebuttal counts as invalid")
	assert.Zero(stats.Rebuttals.Unbound, "malformed header must not count as unbound")
	assert.Zero(stats.Rebuttals.Valid)
	assert.Equal(1, stats.Total.Unlabeled)
}

func TestFindingStatsRejectsNegativeMinSamples(t *testing.T) {
	t.Parallel()
	require.Error(t, ValidateFindingOptions(true, "severity", -1))
	db := testutil.OpenTestDB(t)
	_, err := GetFindingStats(t.Context(), db, SummaryOptions{MinSamples: -1}, "severity")
	require.Error(t, err)
}

func TestFindingStatsCIBranchIneligible(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	repo := storagetest.CreateRepo(t, db, "/tmp/outcome-repo")
	parent := findingStatsReview(t, db, repo.ID, storage.JobTypeReview, []structuredreview.Finding{
		{Severity: "high", Problem: "unique bug", Fix: "repair"},
	})
	_, err := db.Exec("UPDATE review_jobs SET source=? WHERE id=?", storage.JobSourceCIBranch, parent)
	require.NoError(t, err)
	review, err := db.GetReviewByJobID(parent)
	require.NoError(t, err)
	statsLabel(t, db, parent, findingVersionText(review), "unique bug", "confirmed", "2026-10-20 12:00:00")

	stats, err := GetFindingStats(t.Context(), db, SummaryOptions{AsOf: time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)}, "severity")
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Rebuttals.Ineligible)
	assert.Zero(t, stats.EligibleFindings)
}

func TestFindingReviewsQueryUsesAnalyticsIndex(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	for _, tc := range []struct {
		name string
		opts SummaryOptions
	}{
		{
			name: "unscoped",
			opts: SummaryOptions{
				Since: time.Date(2026, 10, 14, 0, 0, 0, 0, time.UTC),
				AsOf:  time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC),
			},
		},
		{
			name: "repo and branch",
			opts: SummaryOptions{
				RepoPath: "/tmp/outcome-repo",
				Branch:   "topic",
				Since:    time.Date(2026, 10, 14, 0, 0, 0, 0, time.UTC),
				AsOf:     time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, args := findingReviewsQuery(tc.opts)
			rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
			require.NoError(t, err)
			defer rows.Close()
			var details []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
				details = append(details, detail)
			}
			require.NoError(t, rows.Err())
			plan := strings.Join(details, "\n")
			assert.Contains(t, plan, "SEARCH j USING INDEX idx_review_jobs_analytics")
		})
	}
}

func TestSyncedRepoSummary(t *testing.T) {
	t.Parallel()
	db := testutil.OpenTestDB(t)
	const identity = "github.com/org/synced"
	id, err := pgsync.GetOrCreateRepoByIdentity(db, identity, "")
	require.NoError(t, err)
	findingStatsReview(t, db, id, storage.JobTypeReview, []structuredreview.Finding{{Severity: "high", Problem: "bug", Fix: "repair"}})
	other := storagetest.CreateRepo(t, db, t.TempDir())
	findingStatsReview(t, db, other.ID, storage.JobTypeReview, []structuredreview.Finding{{Severity: "low", Problem: "other", Fix: "repair"}})
	paths := []string{identity}
	if !storage.IsWindowsAbsPath(other.RootPath) {
		paths = append(paths, other.RootPath+"/.")
	}
	for _, path := range paths {
		opts := SummaryOptions{RepoPath: path}
		summary, err := GetSummary(db, opts)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Overview.Total)
		stats, err := GetFindingStats(t.Context(), db, opts, "severity")
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Total.Findings)
	}
}
