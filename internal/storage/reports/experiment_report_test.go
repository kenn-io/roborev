package reports

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
)

func reportAssignment(arm, subject, plan string) *storage.ExperimentAssignmentInput {
	return &storage.ExperimentAssignmentInput{ExperimentID: "report-v1", DefinitionHash: "definition", DefinitionJSON: `{"ratio":0.5}`, Arm: arm, SubjectHash: subject, EffectiveConfigHash: "frozen", EffectiveConfigJSON: plan}
}

func reportJob(t *testing.T, db *storage.DB, repoID int64, arm, subject string, cost *float64) *storage.ReviewJob {
	t.Helper()
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repoID, GitRef: subject, Agent: "test", Experiment: reportAssignment(arm, subject, `{"Agent":"test"}`)})
	require.NoError(t, err)
	reportFinish(t, db, job.ID, "done", cost, `{"schema_version":2,"summary":"clean","verdict":"pass","findings":[]}`)
	return job
}

func reportFinish(t *testing.T, db *storage.DB, id int64, status string, cost *float64, output string) {
	t.Helper()
	usage := ""
	if cost != nil {
		b, err := json.Marshal(map[string]any{"has_cost": true, "cost_usd": *cost})
		require.NoError(t, err)
		usage = string(b)
	}
	_, err := db.Exec(`UPDATE review_jobs SET status=?, started_at='2026-01-01T00:00:00Z', finished_at='2026-01-01T00:00:10Z', agent_invoked=1, token_usage=? WHERE id=?`, status, usage, id)
	require.NoError(t, err)
	if output != "" {
		_, err = db.Exec(`INSERT INTO reviews(job_id,agent,output,structured_output,verdict_bool) VALUES(?,'test','',?,1)`, id, output)
		require.NoError(t, err)
	}
}

func reportMetric(t *testing.T, r *ExperimentReport, name string) ExperimentMetricComparison {
	t.Helper()
	for _, m := range r.Metrics {
		if m.Metric == name {
			return m
		}
	}
	require.Contains(t, r.Metrics, ExperimentMetricComparison{Metric: name})
	return ExperimentMetricComparison{}
}

// Current claim and completion writers store precise timestamps.
func TestExperimentReportSubsecondCompletion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		db, repo := storagetest.SetupDBAndRepo(t, "subsecond-duration")
		_, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "topic", Agent: "test", Experiment: reportAssignment("default", "topic", `{"Agent":"test"}`)})
		require.NoError(t, err)
		time.Sleep(250 * time.Millisecond)
		job, err := db.ClaimJob("worker")
		require.NoError(t, err)
		require.NotNil(t, job)
		time.Sleep(250 * time.Millisecond)
		require.NoError(t, db.CompleteJob(job.ID, "test", `{"schema_version":2,"summary":"clean","verdict":"pass","findings":[]}`))
		r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
		require.NoError(t, err)
		for _, name := range []string{"duration_p50_seconds", "duration_p90_seconds"} {
			metric := reportMetric(t, r, name)
			require.NotNil(t, metric.Default.Value)
			assert.InDelta(t, .25, *metric.Default.Value, 1e-12)
			assert.True(t, metric.Default.Complete)
		}
	})
}

func TestExperimentReportSubjectWeighting(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "report-weight")
	for _, tc := range []struct {
		subject string
		cost    float64
		seconds int
	}{
		{"a", 1, 10}, {"a", 3, 30}, {"b", 8, 80},
	} {
		job := reportJob(t, db, repo.ID, "default", tc.subject, new(tc.cost))
		_, err := db.Exec(`UPDATE review_jobs SET finished_at=? WHERE id=?`, time.Date(2026, 1, 1, 0, 0, tc.seconds, 0, time.UTC).Format(time.RFC3339), job.ID)
		require.NoError(t, err)
	}
	r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert := assert.New(t)
	assert.Equal(2, r.Default.Subjects)
	assert.Equal(3, r.Default.ReviewUnits)
	m := reportMetric(t, r, "cost_per_review")
	require.NotNil(t, m.Default.Value)
	assert.InDelta(5.0, *m.Default.Value, 1e-12)
	assert.Equal(2, m.Default.Subjects)
	assert.Equal(3, m.Default.Units)
	assert.Nil(m.Experiment.Value)
	assert.Equal("not enough data", m.State)
	assert.InDelta(50.0, *reportMetric(t, r, "duration_p50_seconds").Default.Value, 1e-12)
	assert.InDelta(54.0, *reportMetric(t, r, "duration_p90_seconds").Default.Value, 1e-12)
}

func TestExperimentReportPanelCompleteness(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"complete", "pending advisory", "missing advisory", "execution rates", "missing synthesis", "retained backup", "passthrough", "alias"} {
		t.Run(mode, func(t *testing.T) {
			db, repo := storagetest.SetupDBAndRepo(t, "report-panel")
			enqueue := func(subject, synthesisAgent string, advisory bool) ([]*storage.ReviewJob, *storage.ReviewJob) {
				run := storagetest.TestUUID(subject)
				planMembers := `{"Agent":"test","PanelMemberName":"voter","PanelMemberIndex":0}`
				opts := []storage.EnqueueOpts{{RepoID: repo.ID, GitRef: "topic", Agent: "test", PanelRunUUID: &run, PanelMemberName: "voter"}}
				if advisory {
					planMembers += `,{"Agent":"test","PanelMemberName":"observer","PanelMemberIndex":1}`
					opts = append(opts, storage.EnqueueOpts{RepoID: repo.ID, GitRef: "topic", Agent: "test", PanelRunUUID: &run, PanelMemberName: "observer", PanelMemberIndex: 1, NonVoting: true})
				}
				plan := `{"Members":[` + planMembers + `],"Synthesis":{"Agent":"` + synthesisAgent + `"}}`
				members, synth, err := db.EnqueuePanelRun(opts, storage.EnqueueOpts{RepoID: repo.ID, GitRef: "topic", Agent: synthesisAgent, PanelRunUUID: &run, Experiment: reportAssignment("default", subject, plan)})
				require.NoError(t, err)
				return members, synth
			}
			const clean = `{"schema_version":2,"summary":"clean","verdict":"pass","findings":[]}`
			const finding = `{"schema_version":2,"summary":"issue","verdict":"fail","findings":[{"severity":"high","problem":"p","fix":"f","location":null}]}`
			if mode == "retained backup" || mode == "passthrough" || mode == "alias" {
				planned, executor := "codex", "claude-code"
				if mode == "passthrough" {
					executor = "test"
				}
				if mode == "alias" {
					planned = "claude"
				}
				members, synth := enqueue(mode, planned, false)
				member, err := db.ClaimJob("member-worker")
				require.NoError(t, err)
				require.NotNil(t, member)
				require.Equal(t, members[0].ID, member.ID)
				require.NoError(t, db.MarkJobAgentInvoked(member.ID, "member-worker", "test"))
				require.NoError(t, db.SaveJobSessionID(member.ID, "member-worker", "voter-session"))
				memberOutput := finding
				if mode == "passthrough" {
					memberOutput = clean
				}
				require.NoError(t, db.CompleteJob(member.ID, "test", memberOutput))
				require.NoError(t, db.SaveJobTokenUsage(member.ID, "voter-session", `{"has_cost":true,"cost_usd":1}`))
				require.NoError(t, db.MaybeReleasePanelSynthesis(*synth.PanelRunUUID))
				claimed, err := db.ClaimJob("synthesis-worker")
				require.NoError(t, err)
				require.NotNil(t, claimed)
				require.Equal(t, synth.ID, claimed.ID)
				// Retained results use the old invocation/completion writer sequence.
				if mode != "passthrough" {
					require.NoError(t, db.MarkJobAgentInvoked(synth.ID, "synthesis-worker", executor))
				}
				require.NoError(t, db.CompleteJob(synth.ID, executor, clean))
				stored, err := db.GetJobByID(synth.ID)
				require.NoError(t, err)
				require.Equal(t, planned, stored.Agent)
				review, err := db.GetReviewByJobID(synth.ID)
				require.NoError(t, err)
				require.Equal(t, executor, review.Agent)
				r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
				require.NoError(t, err)
				offPlan := reportMetric(t, r, "off_plan_rate")
				require.NotNil(t, offPlan.Default.Value)
				want := 0.0
				if mode == "retained backup" {
					want = .5
				}
				assert.InDelta(t, want, *offPlan.Default.Value, 1e-12)
				assert.True(t, offPlan.Default.Complete)
				require.Len(t, r.Default.CostliestUnits, 1)
				require.Len(t, r.Default.CostliestUnits[0].Components, 2)
				component := r.Default.CostliestUnits[0].Components[1]
				wantAgent := executor
				if mode == "passthrough" {
					wantAgent = planned
				}
				assert.Equal(t, wantAgent, component.Agent)
				return
			}
			members, synth := enqueue(mode, "test", true)
			voterStatus, voterOutput := "done", finding
			if mode == "execution rates" {
				voterStatus, voterOutput = "failed", ""
			}
			reportFinish(t, db, members[0].ID, voterStatus, new(1.0), voterOutput)
			if voterStatus == "done" {
				_, err := db.Exec(`UPDATE reviews SET verdict_bool=0 WHERE job_id=?`, members[0].ID)
				require.NoError(t, err)
			}
			if mode != "missing synthesis" {
				reportFinish(t, db, synth.ID, "done", new(3.0), clean)
			}
			switch mode {
			case "complete", "missing synthesis":
				reportFinish(t, db, members[1].ID, "done", new(2.0), "")
			case "execution rates":
				reportFinish(t, db, members[1].ID, "canceled", new(2.0), "")
				_, err := db.Exec(`UPDATE review_jobs SET agent='fallback', started_at='2025-12-31T23:00:00Z', token_usage='{"has_cost":true,"cost_usd":2,"provider_session_ids":["advisory-session"]}' WHERE id=?`, members[1].ID)
				require.NoError(t, err)
			case "missing advisory":
				_, err := db.Exec(`DELETE FROM review_jobs WHERE id=?`, members[1].ID)
				require.NoError(t, err)
			}
			if mode == "missing synthesis" {
				_, err := db.Exec(`DELETE FROM review_jobs WHERE id=?`, synth.ID)
				require.NoError(t, err)
				control, canonical := enqueue("complete-control", "test", true)
				reportFinish(t, db, control[0].ID, "done", new(1.0), finding)
				_, err = db.Exec(`UPDATE reviews SET verdict_bool=0 WHERE job_id=?`, control[0].ID)
				require.NoError(t, err)
				reportFinish(t, db, control[1].ID, "done", new(2.0), "")
				reportFinish(t, db, canonical.ID, "done", new(3.0), clean)
			}
			r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
			require.NoError(t, err)
			assert := assert.New(t)
			if mode == "missing synthesis" {
				assert.Equal(2, r.Default.ReviewUnits)
				assert.Equal(1, r.Default.CanonicalStatuses.Missing)
				for _, name := range []string{"duration_p50_seconds", "duration_p90_seconds", "fail_verdict_rate", "findings_critical_per_review", "findings_high_per_review", "findings_medium_per_review", "findings_low_per_review"} {
					metric := reportMetric(t, r, name)
					assert.Equal(1, metric.Default.Units)
					assert.Equal(2, metric.Default.ExpectedUnits)
					require.NotNil(t, metric.Default.Coverage)
					assert.InDelta(.5, *metric.Default.Coverage, 1e-12)
					assert.False(metric.Default.Complete)
					assert.Equal("not enough data", metric.State)
				}
				return
			}
			assert.Equal(1, r.Default.ReviewUnits)
			assert.Zero(*reportMetric(t, r, "findings_high_per_review").Default.Value)
			assert.Zero(*reportMetric(t, r, "fail_verdict_rate").Default.Value)
			assert.InDelta(10.0, *reportMetric(t, r, "duration_p50_seconds").Default.Value, 1e-12)
			cost := reportMetric(t, r, "cost_per_review")
			if mode == "complete" || mode == "execution rates" {
				require.NotNil(t, cost.Default.Value)
				assert.InDelta(6.0, *cost.Default.Value, 1e-12)
				assert.Equal(3, r.Default.Cost.PricedComponents)
				assert.Equal(1, r.Default.TerminalUnits)
			} else {
				assert.Nil(cost.Default.Value)
				assert.Zero(r.Default.Cost.CompleteUnits)
				assert.Equal(1, r.Default.PendingUnits)
			}
			switch mode {
			case "execution rates":
				assert.InDelta(2.0/3, *reportMetric(t, r, "job_failure_rate").Default.Value, 1e-12)
				assert.InDelta(1.0/3, *reportMetric(t, r, "off_plan_rate").Default.Value, 1e-12)
				assert.Equal(1, r.Default.FailedUnits)
				assert.Equal(1, r.Default.CanceledUnits)
				encoded, err := json.Marshal(r.Default.CostliestUnits)
				require.NoError(t, err)
				assert.Contains(string(encoded), `"provider_session_ids":["advisory-session"]`)
			case "pending advisory":
				assert.Nil(reportMetric(t, r, "off_plan_rate").Default.Value)
				assert.Nil(reportMetric(t, r, "job_failure_rate").Default.Value)
			}
		})
	}
}

func TestExperimentReportMissingData(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "report-missing")
	reportJob(t, db, repo.ID, "default", "free", new(0.0))
	unknown := reportJob(t, db, repo.ID, "default", "unknown", nil)
	_, err := db.Exec(`UPDATE experiment_assignments SET effective_config_json='{}' WHERE review_unit_uuid=?`, unknown.UUID)
	require.NoError(t, err)
	for _, status := range []string{"failed", "canceled", "skipped", "queued"} {
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: status, Agent: "test", Experiment: reportAssignment("default", status, `{"Agent":"test"}`)})
		require.NoError(t, err)
		if status == "skipped" {
			_, err = db.Exec(`UPDATE review_jobs SET status=?, finished_at='2026-01-01T00:00:10Z' WHERE id=?`, status, job.ID)
			require.NoError(t, err)
		} else if status != "queued" {
			reportFinish(t, db, job.ID, status, nil, "")
		}
	}
	r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert := assert.New(t)
	assert.Equal(6, r.Default.ReviewUnits)
	assert.Equal(1, r.Default.PendingUnits)
	assert.Equal(1, r.Default.FailedUnits)
	assert.Equal(1, r.Default.CanceledUnits)
	assert.Equal(1, r.Default.SkippedUnits)
	duration := reportMetric(t, r, "duration_p50_seconds")
	require.NotNil(t, duration.Default.Value)
	assert.InDelta(10.0, *duration.Default.Value, 1e-12)
	assert.Equal(4, duration.Default.Units)
	cost := reportMetric(t, r, "cost_per_review")
	require.NotNil(t, cost.Default.Value)
	assert.InDelta(0.0, *cost.Default.Value, 1e-12)
	assert.Equal(1, cost.Default.Units)
	assert.Equal("not enough data", cost.State)
	assert.Equal(2, reportMetric(t, r, "findings_high_per_review").Default.Units)
	assert.Equal(2, reportMetric(t, r, "fail_verdict_rate").Default.Units)
	assert.False(r.Integrity.Complete)
}

func TestExperimentReportCohortBounds(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "report-bounds")
	a := reportJob(t, db, repo.ID, "default", "a", new(1.0))
	b := reportJob(t, db, repo.ID, "experiment", "b", new(2.0))
	_, err := db.Exec(`UPDATE experiment_assignments SET assigned_at='2026-01-02T00:00:00+02:00' WHERE review_unit_uuid=?`, a.UUID)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE experiment_assignments SET assigned_at='2026-01-02T00:00:00Z' WHERE review_unit_uuid=?`, b.UUID)
	require.NoError(t, err)
	since := time.Date(2026, 1, 1, 22, 0, 0, 0, time.UTC)
	until := since.Add(2 * time.Hour)
	for _, tc := range []struct {
		name, id                        string
		opts                            ExperimentReportOptions
		defaultUnits, experimentalUnits int
		since, until                    *time.Time
		wantError                       error
	}{
		{name: "omitted bounds", defaultUnits: 1, experimentalUnits: 1},
		{name: "inclusive since exclusive until", opts: ExperimentReportOptions{Since: new(since), Until: new(until)}, defaultUnits: 1, since: new(since), until: new(until)},
		{name: "after enrollment", opts: ExperimentReportOptions{Since: new(until.Add(time.Hour))}, since: new(until.Add(time.Hour))},
		{name: "unknown experiment", id: "absent", wantError: sql.ErrNoRows},
		{name: "negative minimum", opts: ExperimentReportOptions{MinSubjects: -1}, wantError: ErrInvalidExperimentReportOptions},
		{name: "reversed bounds", opts: ExperimentReportOptions{Since: new(until), Until: new(since)}, wantError: ErrInvalidExperimentReportOptions},
		{name: "explicit zero until", opts: ExperimentReportOptions{Until: new(time.Time{})}, until: new(time.Time{})},
		{name: "explicit zero since", opts: ExperimentReportOptions{Since: new(time.Time{})}, defaultUnits: 1, experimentalUnits: 1, since: new(time.Time{})},
		{name: "reversed zero until", opts: ExperimentReportOptions{Since: new(until), Until: new(time.Time{})}, wantError: ErrInvalidExperimentReportOptions},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.id
			if id == "" {
				id = "report-v1"
			}
			r, err := GetExperimentReport(t.Context(), db, id, tc.opts)
			if tc.wantError != nil {
				require.ErrorIs(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			assert := assert.New(t)
			assert.Equal(tc.defaultUnits, r.Default.ReviewUnits)
			assert.Equal(tc.defaultUnits, r.Default.Subjects)
			assert.Equal(tc.experimentalUnits, r.Experiment.ReviewUnits)
			assert.Equal(tc.since, r.Since)
			assert.Equal(tc.until, r.Until)
		})
	}
}

func TestExperimentReportUnreadableOutput(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "output-coverage")
	reportJob(t, db, repo.ID, "default", "a", new(1.0))
	job := reportJob(t, db, repo.ID, "default", "unreadable", new(1.0))
	_, err := db.Exec(`UPDATE review_jobs SET error='unreadable result' WHERE id=?`, job.ID)
	require.NoError(t, err)
	r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	m := reportMetric(t, r, "findings_high_per_review")
	assert.Equal(t, 2, m.Default.ExpectedUnits)
	assert.Equal(t, 1, m.Default.Units)
	assert.False(t, m.Default.Complete)
}

func TestExperimentReportMixedPendingCoverage(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "mixed-pending")
	for i := range 4 {
		reportJob(t, db, repo.ID, "default", string(rune('a'+i)), new(1.0))
		reportJob(t, db, repo.ID, "experiment", string(rune('k'+i)), new(2.0))
	}
	_, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "pending", Agent: "test", Experiment: reportAssignment("experiment", "pending", `{"Agent":"test"}`)})
	require.NoError(t, err)
	r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, r.Experiment.PendingUnits)
	for _, name := range []string{"cost_per_review", "job_failure_rate", "off_plan_rate"} {
		m := reportMetric(t, r, name)
		assert.Equal(t, "not enough data", m.State, name)
		assert.False(t, m.Experiment.Complete, name)
		assert.Nil(t, m.PValue, name)
	}
	for _, name := range []string{"fail_verdict_rate", "findings_high_per_review"} {
		m := reportMetric(t, r, name)
		assert.Equal(t, "no detectable difference", m.State, name)
		assert.False(t, m.Experiment.Complete, name)
		assert.Equal(t, 4, m.Experiment.Units, name)
		assert.Equal(t, 5, m.Experiment.ExpectedUnits, name)
		assert.NotNil(t, m.PValue, name)
	}
}

func TestExperimentReportReliabilityGate(t *testing.T) {
	t.Parallel()
	for _, failures := range []int{1, 4} {
		t.Run(string(rune('0'+failures)), func(t *testing.T) {
			db, repo := storagetest.SetupDBAndRepo(t, "reliability")
			for i := range 4 {
				reportJob(t, db, repo.ID, "default", string(rune('a'+i)), new(1.0))
				subject := string(rune('k' + i))
				if i < failures {
					job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: subject, Agent: "test", Experiment: reportAssignment("experiment", subject, `{"Agent":"test"}`)})
					require.NoError(t, err)
					reportFinish(t, db, job.ID, "failed", new(2.0), "")
				} else {
					reportJob(t, db, repo.ID, "experiment", subject, new(2.0))
				}
			}
			r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
			require.NoError(t, err)
			failure := reportMetric(t, r, "job_failure_rate")
			cost := reportMetric(t, r, "cost_per_review")
			if failures == 4 {
				assert.Equal(t, "worse", failure.State)
				assert.Equal(t, "reliability worse", cost.State)
				// Failed units leave no verdicts; unavailable data is not relabeled.
				assert.Equal(t, "not enough data", reportMetric(t, r, "fail_verdict_rate").State)
			} else {
				assert.Equal(t, "no detectable difference", failure.State)
				assert.Equal(t, "worse", cost.State)
			}
		})
	}
}

func TestExperimentReportConflictingSubjects(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "conflict")
	reportJob(t, db, repo.ID, "default", "same", new(1.0))
	reportJob(t, db, repo.ID, "experiment", "same", new(2.0))
	r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{MinSubjects: 1})
	require.NoError(t, err)
	assert.False(t, r.Integrity.Complete)
	assert.Equal(t, 1, r.Integrity.ConflictingSubjects)
	cost := reportMetric(t, r, "cost_per_review")
	assert.Equal(t, "not enough data", cost.State)
	assert.Nil(t, cost.PValue)
}

func TestExperimentReportUnknownStoredVerdict(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "unknown-verdict")
	for _, arm := range []string{"default", "experiment"} {
		for i := range 4 {
			subject := fmt.Sprintf("%s-%d", arm, i)
			job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: subject, Agent: "test", Experiment: reportAssignment(arm, subject, `{"Agent":"test"}`)})
			require.NoError(t, err)
			reportFinish(t, db, job.ID, "done", new(1.0), `{"schema_version":1,"summary":"issue","findings":[{"severity":"high","problem":"p","fix":"f","location":null}]}`)
			_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET min_severity='critical' WHERE id=?`, job.ID)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `UPDATE reviews SET verdict_bool=NULL WHERE job_id=?`, job.ID)
			require.NoError(t, err)
		}
	}
	r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	verdict := reportMetric(t, r, "fail_verdict_rate")
	assert.Nil(t, verdict.Default.Value)
	assert.Nil(t, verdict.Experiment.Value)
	assert.Equal(t, "not enough data", verdict.State)
	assert.Nil(t, verdict.PValue)
	findings := reportMetric(t, r, "findings_high_per_review")
	require.NotNil(t, findings.Default.Value)
	require.NotNil(t, findings.Experiment.Value)
	assert.InDelta(t, 1.0, *findings.Default.Value, 1e-12)
	assert.InDelta(t, 1.0, *findings.Experiment.Value, 1e-12)

	// The stored verdict is authoritative even when the findings suggest a
	// different result, as with a different severity threshold.
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET verdict_bool=1`)
	require.NoError(t, err)
	r, err = GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	verdict = reportMetric(t, r, "fail_verdict_rate")
	require.NotNil(t, verdict.Default.Value)
	assert.Zero(t, *verdict.Default.Value)
}

func TestExperimentReportHistoricalVerdicts(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "historical-verdict")
	for _, arm := range []string{"default", "experiment"} {
		for i := range 4 {
			job := reportJob(t, db, repo.ID, arm, fmt.Sprintf("%s-%d", arm, i), new(1.0))
			if i < 2 {
				_, err := db.ExecContext(t.Context(), `UPDATE reviews SET output='historical review', structured_output='{"schema_version":0,"legacy":{"markdown":"historical review","recorded_verdict":null}}', verdict_bool=? WHERE job_id=?`, i, job.ID)
				require.NoError(t, err)
			}
		}
	}
	r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	verdict := reportMetric(t, r, "fail_verdict_rate")
	require.NotNil(t, verdict.Default.Value)
	assert.InDelta(t, .25, *verdict.Default.Value, 1e-12)
	assert.Equal(t, 4, verdict.Default.Units)
	assert.NotNil(t, verdict.PValue)
	findings := reportMetric(t, r, "findings_high_per_review")
	assert.Equal(t, 2, findings.Default.Units)
	require.NotNil(t, findings.Default.Value)
	assert.Zero(t, *findings.Default.Value)
}

func TestExperimentReportFailedReviewDoesNotBlankVerdictAndFindings(t *testing.T) {
	t.Parallel()
	for _, version := range []struct{ name, pass, fail string }{
		{"v1", `{"schema_version":1,"summary":"clean","findings":[]}`, `{"schema_version":1,"summary":"issue","findings":[{"severity":"high","problem":"p","fix":"f","location":null}]}`},
		{"v2", `{"schema_version":2,"summary":"clean","verdict":"pass","findings":[]}`, `{"schema_version":2,"summary":"issue","verdict":"fail","findings":[{"severity":"high","problem":"p","fix":"f","location":null}]}`},
	} {
		t.Run(version.name, func(t *testing.T) {
			db, repo := storagetest.SetupDBAndRepo(t, "partial-output")
			for _, arm := range []string{"default", "experiment"} {
				for i := range 5 {
					subject := fmt.Sprintf("%s-%d", arm, i)
					job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: subject, Agent: "test", Experiment: reportAssignment(arm, subject, `{"Agent":"test"}`)})
					require.NoError(t, err)
					if arm == "default" && i == 4 {
						reportFinish(t, db, job.ID, "failed", nil, "")
						continue
					}
					claimed, err := db.ClaimJob("report-worker")
					require.NoError(t, err)
					require.Equal(t, job.ID, claimed.ID)
					output := version.pass
					if arm == "experiment" {
						output = version.fail
					}
					require.NoError(t, db.CompleteJob(job.ID, "test", output))
				}
			}
			r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
			require.NoError(t, err)
			for _, name := range []string{"fail_verdict_rate", "findings_critical_per_review", "findings_high_per_review", "findings_medium_per_review", "findings_low_per_review"} {
				m := reportMetric(t, r, name)
				assert.Equal(t, 4, m.Default.Subjects)
				assert.Equal(t, 4, m.Default.Units)
				assert.Equal(t, 5, m.Default.ExpectedUnits)
				require.NotNil(t, m.Default.Coverage)
				assert.InDelta(t, .8, *m.Default.Coverage, 1e-12)
				assert.False(t, m.Default.Complete)
				assert.NotEqual(t, "not enough data", m.State, name)
				assert.NotNil(t, m.PValue, name)
			}
			m := reportMetric(t, r, "fail_verdict_rate")
			assert.Equal(t, "higher", m.State)
			require.NotNil(t, m.Default.Value)
			require.NotNil(t, m.Experiment.Value)
			assert.Zero(t, *m.Default.Value)
			assert.InDelta(t, 1.0, *m.Experiment.Value, 1e-12)
			failure := reportMetric(t, r, "job_failure_rate")
			require.NotNil(t, failure.Default.Value)
			assert.InDelta(t, .2, *failure.Default.Value, 1e-12)
			limited, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{MinSubjects: 5})
			require.NoError(t, err)
			assert.Equal(t, "not enough data", reportMetric(t, limited, "fail_verdict_rate").State)
			assert.Equal(t, "not enough data", reportMetric(t, limited, "findings_high_per_review").State)
		})
	}
}

func TestExperimentReportPartialFindingAverage(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "partial-findings")
	for _, arm := range []string{"default", "experiment"} {
		for i := range 5 {
			subject := fmt.Sprintf("%s-%d", arm, i)
			job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: subject, Agent: "test", Experiment: reportAssignment(arm, subject, `{"Agent":"test"}`)})
			require.NoError(t, err)
			if i == 4 {
				reportFinish(t, db, job.ID, "failed", nil, "")
				continue
			}
			_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET min_severity='critical' WHERE id=?`, job.ID)
			require.NoError(t, err)
			claimed, err := db.ClaimJob("report-worker")
			require.NoError(t, err)
			require.Equal(t, job.ID, claimed.ID)
			require.NoError(t, db.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{MinSeverity: "critical", Output: `{"schema_version":2,"summary":"issues","verdict":"fail","findings":[{"severity":"high","problem":"p","fix":"f","location":null},{"severity":"high","problem":"q","fix":"f","location":null}]}`}))
			stored, err := db.GetReviewByJobID(job.ID)
			require.NoError(t, err)
			require.Equal(t, storage.VerdictPass, stored.Verdict())
		}
	}
	r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	m := reportMetric(t, r, "findings_high_per_review")
	require.NotNil(t, m.Default.Value)
	assert.InDelta(t, 2.0, *m.Default.Value, 1e-12)
	assert.Equal(t, 4, m.Default.Units)
	assert.Equal(t, 5, m.Default.ExpectedUnits)
	assert.NotNil(t, m.PValue)
}

func TestExperimentReportCostliestUnitTies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, panel           string
		maximum, lower, total float64
	}{
		{"zero", "a", 0, 0, 0},
		{"positive", "b", 2, 1, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, repo := storagetest.SetupDBAndRepo(t, "costliest-ties")
			reportJob(t, db, repo.ID, "default", "z", new(tc.maximum))
			run := storagetest.TestUUID("costliest-panel")
			members, synth, err := db.EnqueuePanelRun(
				[]storage.EnqueueOpts{{RepoID: repo.ID, GitRef: "topic", Agent: "test", PanelRunUUID: &run, PanelMemberName: "voter"}},
				storage.EnqueueOpts{RepoID: repo.ID, GitRef: "topic", Agent: "test", PanelRunUUID: &run, Experiment: reportAssignment("default", tc.panel, `{"Members":[{"Agent":"test","PanelMemberName":"voter"}],"Synthesis":{"Agent":"test"}}`)},
			)
			require.NoError(t, err)
			clean := `{"schema_version":2,"summary":"clean","verdict":"pass","findings":[]}`
			reportFinish(t, db, members[0].ID, "done", new(tc.maximum/2), clean)
			reportFinish(t, db, synth.ID, "done", new(tc.maximum/2), clean)
			for _, subject := range []string{"a", "b", "c"} {
				if subject != tc.panel {
					reportJob(t, db, repo.ID, "default", subject, new(tc.lower))
				}
			}
			r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
			require.NoError(t, err)
			require.Len(t, r.Default.CostliestUnits, 1)
			unit := r.Default.CostliestUnits[0]
			assert.Equal(t, run.String(), unit.UUID)
			assert.InDelta(t, tc.maximum, unit.RecordedUSD, 1e-12)
			require.Len(t, unit.Components, 2)
			assert.Equal(t, members[0].ID, unit.Components[0].JobID)
			assert.Equal(t, synth.ID, unit.Components[1].JobID)
			require.NotNil(t, r.Default.Cost.RecordedUSD)
			assert.InDelta(t, tc.total, *r.Default.Cost.RecordedUSD, 1e-12)
		})
	}
}

func TestExperimentReportRetainedAttemptCost(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "retained-attempt")
	job := reportJob(t, db, repo.ID, "default", "default-subject", new(2.5))
	reportJob(t, db, repo.ID, "experiment", "experiment-subject", new(1.0))
	_, err := db.ExecContext(t.Context(), "UPDATE review_jobs SET attempt_dropped=1 WHERE id=?", job.ID)
	require.NoError(t, err)
	r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{MinSubjects: 1})
	require.NoError(t, err)
	assert.Equal(t, new(2.5), reportMetric(t, r, "cost_per_review").Default.Value)
}

func TestExperimentReportPartialSessionCost(t *testing.T) {
	t.Parallel()
	for _, cost := range []float64{0, 2.5} {
		t.Run(fmt.Sprint(cost), func(t *testing.T) {
			db, repo := storagetest.SetupDBAndRepo(t, "partial-session-cost")
			job := reportJob(t, db, repo.ID, "default", "default-subject", new(cost))
			reportJob(t, db, repo.ID, "experiment", "experiment-subject", new(1.0))
			usage, err := json.Marshal(map[string]any{"has_cost": true, "cost_usd": cost, "expected_provider_sessions": 2, "provider_session_ids": []string{"one"}})
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET token_usage=? WHERE id=?`, string(usage), job.ID)
			require.NoError(t, err)
			r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{MinSubjects: 1})
			require.NoError(t, err)
			assert.Equal(t, 1, r.Default.Cost.EligibleComponents)
			assert.Zero(t, r.Default.Cost.PricedComponents)
			assert.False(t, r.Default.Cost.Complete)
			require.NotNil(t, r.Default.Cost.RecordedUSD)
			assert.InDelta(t, cost, *r.Default.Cost.RecordedUSD, 1e-12)
			require.Len(t, r.Default.CostliestUnits, 1)
			assert.InDelta(t, cost, r.Default.CostliestUnits[0].RecordedUSD, 1e-12)
			assert.False(t, r.Default.CostliestUnits[0].Complete)
			metric := reportMetric(t, r, "cost_per_review")
			assert.Nil(t, metric.Default.Value)
			assert.Equal(t, "not enough data", metric.State)
			assert.Nil(t, metric.Delta)
		})
	}
}

func TestExperimentReportCheckedSynthesisAttribution(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, config, labels, executor, storedAgent string
		want                                        *float64
	}{
		{"checked passthrough", `{"check":{}}`, `["voter"]`, "test", "planned", new(0.0)},
		{"passthrough with rerouted agent", `{"check":{}}`, `["voter"]`, "test", "backup", new(0.0)},
		{"one source with instructions", `{"check":{},"instructions":"combine"}`, `["voter"]`, "backup", "planned", new(.5)},
		{"multiple sources", `{"check":{}}`, `["voter","other"]`, "backup", "planned", new(.5)},
		{"historical unknown", `{"check":{}}`, `[]`, "backup", "backup", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, repo := storagetest.SetupDBAndRepo(t, "checked-synthesis")
			run := storagetest.TestUUID(tc.name)
			members, synth, err := db.EnqueuePanelRun(
				[]storage.EnqueueOpts{{RepoID: repo.ID, GitRef: "topic", Agent: "test", PanelRunUUID: &run, PanelMemberName: "voter"}},
				storage.EnqueueOpts{RepoID: repo.ID, GitRef: "topic", Agent: "planned", PanelRunUUID: &run, PanelMemberConfigJSON: tc.config, Experiment: reportAssignment("default", "subject", `{"Members":[{"Agent":"test","PanelMemberName":"voter"}],"Synthesis":{"Agent":"planned"}}`)},
			)
			require.NoError(t, err)
			clean := `{"schema_version":3,"summary":"No issues found.","verdict":"pass","findings":[],"source_labels":` + tc.labels + `}`
			reportFinish(t, db, members[0].ID, "done", new(1.0), clean)
			reportFinish(t, db, synth.ID, "done", new(2.0), clean)
			_, err = db.ExecContext(t.Context(), `UPDATE reviews SET agent=? WHERE job_id=?`, tc.executor, synth.ID)
			require.NoError(t, err)
			compare, known := synthesisExecutorEvidence(experimentReportJob{status: "done", reviewAgent: tc.executor, structured: clean, synthesisConfig: tc.config})
			var copied bool
			err = db.QueryRowContext(t.Context(), `
				SELECT `+storage.PanelPassthroughExpr+`
				FROM (SELECT id, job_type, ? AS panel_member_config_json FROM review_jobs WHERE id = ?) j
				JOIN reviews rv ON rv.job_id = j.id`, tc.config, synth.ID).Scan(&copied)
			require.NoError(t, err)
			assert.Equal(t, known && !compare, copied)
			_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET agent=? WHERE id=?`, tc.storedAgent, synth.ID)
			require.NoError(t, err)
			r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
			require.NoError(t, err)
			metric := reportMetric(t, r, "off_plan_rate")
			if tc.want == nil {
				assert.Nil(t, metric.Default.Value)
				assert.False(t, metric.Default.Complete)
			} else {
				require.NotNil(t, metric.Default.Value)
				assert.InDelta(t, *tc.want, *metric.Default.Value, 1e-12)
			}
			require.NotNil(t, r.Default.Cost.RecordedUSD)
			assert.InDelta(t, 3, *r.Default.Cost.RecordedUSD, 1e-12)
		})
	}
}

func TestExperimentReportFailedSynthesisExecutorUnavailable(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "failed-synthesis")
	run := storagetest.TestUUID("failed-synthesis")
	members, synth, err := db.EnqueuePanelRun(
		[]storage.EnqueueOpts{{RepoID: repo.ID, GitRef: "topic", Agent: "test", PanelRunUUID: &run, PanelMemberName: "voter"}},
		storage.EnqueueOpts{RepoID: repo.ID, GitRef: "topic", Agent: "planned", PanelRunUUID: &run, Experiment: reportAssignment("default", "subject", `{"Members":[{"Agent":"test","PanelMemberName":"voter"}],"Synthesis":{"Agent":"planned"}}`)},
	)
	require.NoError(t, err)
	reportFinish(t, db, members[0].ID, "done", new(1.0), `{"schema_version":3,"summary":"clean","verdict":"pass","findings":[]}`)
	reportFinish(t, db, synth.ID, "failed", new(2.0), "")
	r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	metric := reportMetric(t, r, "off_plan_rate")
	assert.Nil(t, metric.Default.Value)
	assert.False(t, metric.Default.Complete)
	require.NotNil(t, r.Default.Cost.RecordedUSD)
	assert.InDelta(t, 3, *r.Default.Cost.RecordedUSD, 1e-12)
}

func TestExperimentReportNeverInvokedUnitCost(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"failed", "skipped", "missing plan", "unpriced", "invoked without timestamps", "only no spend"} {
		t.Run(mode, func(t *testing.T) {
			db, repo := storagetest.SetupDBAndRepo(t, "cost-eligibility")
			for _, arm := range []string{"default", "experiment"} {
				for i := range 5 {
					if mode != "only no spend" || arm != "default" {
						reportJob(t, db, repo.ID, arm, fmt.Sprintf("%s-%d", arm, i), new(2.0))
					}
				}
			}
			job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "extra", Agent: "test", Experiment: reportAssignment("default", "extra", `{"Agent":"test"}`)})
			require.NoError(t, err)
			switch mode {
			case "failed", "skipped", "only no spend":
				status := mode
				if mode == "only no spend" {
					status = "failed"
				}
				_, err = db.Exec(`UPDATE review_jobs SET status=?, finished_at='2026-01-01T00:00:10Z' WHERE id=?`, status, job.ID)
			case "missing plan":
				_, err = db.Exec(`UPDATE experiment_assignments SET effective_config_json='{}' WHERE review_unit_uuid=?`, job.UUID)
			case "unpriced":
				reportFinish(t, db, job.ID, "failed", nil, "")
			case "invoked without timestamps":
				_, err = db.Exec(`UPDATE review_jobs SET status='failed', agent_invoked=1 WHERE id=?`, job.ID)
			}
			require.NoError(t, err)
			r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
			require.NoError(t, err)
			m := reportMetric(t, r, "cost_per_review")
			if mode == "failed" || mode == "skipped" {
				require.NotNil(t, m.Default.Value)
				assert.InDelta(t, 2, *m.Default.Value, 1e-12)
				assert.Equal(t, 5, m.Default.Subjects)
				assert.Equal(t, 5, m.Default.Units)
				assert.Equal(t, 5, m.Default.ExpectedUnits)
				assert.True(t, m.Default.Complete)
				assert.NotEqual(t, "not enough data", m.State)
				assert.Equal(t, r.Default.ReviewUnits, r.Default.Cost.CompleteUnits)
				assert.True(t, r.Default.Cost.Complete)
				if mode == "failed" {
					assert.Equal(t, 1, r.Default.FailedUnits)
				} else {
					assert.Equal(t, 1, r.Default.SkippedUnits)
				}
			} else {
				assert.Equal(t, "not enough data", m.State)
				assert.False(t, r.Default.Cost.Complete)
				if mode == "only no spend" {
					assert.Nil(t, m.Default.Value)
					assert.Nil(t, r.Default.Cost.RecordedUSD)
				}
			}
		})
	}
}

func TestExperimentReportPanelCostEligibility(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"no spend", "mixed no spend", "mixed invoked ineligible", "duplicate role"} {
		t.Run(mode, func(t *testing.T) {
			db, repo := storagetest.SetupDBAndRepo(t, "panel-cost-eligibility")
			run := storagetest.TestUUID(mode)
			plan := `{"Members":[{"Agent":"test","PanelMemberName":"voter"}],"Synthesis":{"Agent":"test"}}`
			members, synth, err := db.EnqueuePanelRun([]storage.EnqueueOpts{{RepoID: repo.ID, GitRef: "topic", Agent: "test", PanelRunUUID: &run, PanelMemberName: "voter"}}, storage.EnqueueOpts{RepoID: repo.ID, GitRef: "topic", Agent: "test", PanelRunUUID: &run, Experiment: reportAssignment("default", "panel", plan)})
			require.NoError(t, err)
			reportFinish(t, db, members[0].ID, "failed", new(1.0), "")
			reportFinish(t, db, synth.ID, "failed", nil, "")
			_, err = db.Exec(`UPDATE review_jobs SET agent_invoked=0, started_at=NULL, token_usage='' WHERE id=?`, synth.ID)
			require.NoError(t, err)
			switch mode {
			case "no spend":
				_, err = db.Exec(`UPDATE review_jobs SET agent_invoked=0, started_at=NULL, token_usage='' WHERE id=?`, members[0].ID)
			case "mixed invoked ineligible":
				_, err = db.Exec(`UPDATE review_jobs SET agent_invoked=1 WHERE id=?`, synth.ID)
			case "duplicate role":
				_, err = db.Exec(`UPDATE experiment_assignments SET effective_config_json=? WHERE review_unit_uuid=?`, `{"Members":[{"Agent":"test","PanelMemberName":"voter"},{"Agent":"test","PanelMemberName":"voter"}],"Synthesis":{"Agent":"test"}}`, run)
			}
			require.NoError(t, err)
			r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
			require.NoError(t, err)
			m := reportMetric(t, r, "cost_per_review")
			if mode == "mixed no spend" {
				require.NotNil(t, m.Default.Value)
				assert.InDelta(t, 1, *m.Default.Value, 1e-12)
				assert.True(t, r.Default.Cost.Complete)
				assert.Equal(t, 1, r.Default.Cost.CompleteUnits)
				return
			}
			assert.Nil(t, m.Default.Value)
			assert.False(t, r.Default.Cost.Complete)
			if mode == "no spend" {
				assert.Equal(t, 1, r.Default.Cost.CompleteUnits)
				assert.Zero(t, m.Default.ExpectedUnits)
				assert.Nil(t, r.Default.Cost.RecordedUSD)
			} else {
				assert.Zero(t, r.Default.Cost.CompleteUnits)
				assert.Equal(t, 1, m.Default.ExpectedUnits)
			}
		})
	}
}

func TestExperimentReportNeverStartedUnitDuration(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"canceled queued", "skipped", "canceled panel", "invoked without timestamps"} {
		t.Run(mode, func(t *testing.T) {
			db, repo := storagetest.SetupDBAndRepo(t, "duration-eligibility")
			for _, arm := range []string{"default", "experiment"} {
				for i := range 4 {
					reportJob(t, db, repo.ID, arm, fmt.Sprintf("%s-%d", arm, i), new(1.0))
				}
			}
			switch mode {
			case "canceled queued":
				job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "extra", Agent: "test", Experiment: reportAssignment("default", "extra", `{"Agent":"test"}`)})
				require.NoError(t, err)
				require.NoError(t, db.CancelJob(job.ID))
			case "skipped":
				job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "extra", Agent: "test", Experiment: reportAssignment("default", "extra", `{"Agent":"test"}`)})
				require.NoError(t, err)
				_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status='skipped', finished_at='2026-01-01T00:00:10Z' WHERE id=?`, job.ID)
				require.NoError(t, err)
			case "canceled panel":
				run := storagetest.TestUUID("canceled-panel")
				plan := `{"Members":[{"Agent":"test","PanelMemberName":"voter"}],"Synthesis":{"Agent":"test"}}`
				members, synth, err := db.EnqueuePanelRun(
					[]storage.EnqueueOpts{{RepoID: repo.ID, GitRef: "extra", Agent: "test", PanelRunUUID: &run, PanelMemberName: "voter"}},
					storage.EnqueueOpts{RepoID: repo.ID, GitRef: "extra", Agent: "test", PanelRunUUID: &run, Experiment: reportAssignment("default", "extra", plan)},
				)
				require.NoError(t, err)
				require.NoError(t, db.CancelJob(members[0].ID))
				require.NoError(t, db.CancelJob(synth.ID))
			case "invoked without timestamps":
				job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "extra", Agent: "test", Experiment: reportAssignment("default", "extra", `{"Agent":"test"}`)})
				require.NoError(t, err)
				_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status='failed', agent_invoked=1 WHERE id=?`, job.ID)
				require.NoError(t, err)
			}
			r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
			require.NoError(t, err)
			for _, name := range []string{"duration_p50_seconds", "duration_p90_seconds"} {
				m := reportMetric(t, r, name)
				if mode == "invoked without timestamps" {
					assert.False(t, m.Default.Complete, name)
					assert.Equal(t, "not enough data", m.State, name)
				} else {
					assert.True(t, m.Default.Complete, name)
					assert.Equal(t, 4, m.Default.Units, name)
					assert.Equal(t, 4, m.Default.ExpectedUnits, name)
					assert.NotEqual(t, "not enough data", m.State, name)
				}
			}
		})
	}
}

func TestExperimentReportUnsyncedRemoteUnitPending(t *testing.T) {
	t.Parallel()
	db, repo := storagetest.SetupDBAndRepo(t, "unsynced-remote")
	for _, arm := range []string{"default", "experiment"} {
		for i := range 4 {
			reportJob(t, db, repo.ID, arm, fmt.Sprintf("%s-%d", arm, i), new(1.0))
		}
	}
	remote := storagetest.TestUUID("remote-inflight")
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO experiment_assignments(
			review_unit_kind, review_unit_uuid, experiment_id, arm, subject_hash,
			effective_config_hash, effective_config_json, assigned_at, source_machine_id
		) VALUES ('job', ?, 'report-v1', 'experiment', 'remote-subject', 'frozen', '{"Agent":"test"}', '2026-01-01T00:00:00Z', 'remote-machine')`,
		remote.String(),
	)
	require.NoError(t, err)
	r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert := assert.New(t)
	assert.True(r.Integrity.Complete)
	assert.Zero(r.Integrity.IncompleteUnits)
	assert.Equal(1, r.Experiment.PendingUnits)
	assert.Equal(1, r.Experiment.CanonicalStatuses.Missing)
	assert.Equal("not enough data", reportMetric(t, r, "cost_per_review").State)
	assert.Equal("not enough data", reportMetric(t, r, "job_failure_rate").State)
	assert.Equal("not enough data", reportMetric(t, r, "duration_p50_seconds").State)
}

func TestExperimentReportDeleteRepoCascadeRemovesAssignments(t *testing.T) {
	t.Parallel()
	db, keepRepo := storagetest.SetupDBAndRepo(t, "keep-repo")
	dropRepo, err := db.GetOrCreateRepo("/tmp/drop-repo")
	require.NoError(t, err)
	for _, arm := range []string{"default", "experiment"} {
		for i := range 4 {
			reportJob(t, db, keepRepo.ID, arm, fmt.Sprintf("%s-%d", arm, i), new(1.0))
		}
	}
	reportJob(t, db, dropRepo.ID, "default", "drop-standalone", new(2.0))
	run := storagetest.TestUUID("drop-panel")
	plan := `{"Members":[{"Agent":"test","PanelMemberName":"voter"}],"Synthesis":{"Agent":"test"}}`
	members, synth, err := db.EnqueuePanelRun(
		[]storage.EnqueueOpts{{RepoID: dropRepo.ID, GitRef: "drop-panel", Agent: "test", PanelRunUUID: &run, PanelMemberName: "voter"}},
		storage.EnqueueOpts{RepoID: dropRepo.ID, GitRef: "drop-panel", Agent: "test", PanelRunUUID: &run, Experiment: reportAssignment("experiment", "drop-panel", plan)},
	)
	require.NoError(t, err)
	clean := `{"schema_version":2,"summary":"clean","verdict":"pass","findings":[]}`
	reportFinish(t, db, members[0].ID, "done", new(1.0), clean)
	reportFinish(t, db, synth.ID, "done", new(1.0), clean)

	require.NoError(t, db.DeleteRepo(dropRepo.ID, true))

	r, err := GetExperimentReport(t.Context(), db, "report-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert := assert.New(t)
	assert.True(r.Integrity.Complete)
	assert.Zero(r.Default.PendingUnits)
	assert.Zero(r.Experiment.PendingUnits)
	assert.Equal(4, r.Default.ReviewUnits)
	assert.Equal(4, r.Experiment.ReviewUnits)
	for _, name := range []string{"cost_per_review", "duration_p50_seconds", "job_failure_rate", "off_plan_rate"} {
		m := reportMetric(t, r, name)
		assert.True(m.Default.Complete, name)
		assert.True(m.Experiment.Complete, name)
		assert.NotEqual("not enough data", m.State, name)
	}
}
