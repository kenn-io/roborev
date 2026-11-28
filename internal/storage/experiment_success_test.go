package storage

import (
	"encoding/json/v2"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func successBar() *config.ExperimentSuccess {
	return &config.ExperimentSuccess{Metric: "cost_per_review", Direction: "lower", MinEffect: "20%", Guards: []string{"job_failure_rate <= +1"}}
}

func successAssignment(t *testing.T, bar *config.ExperimentSuccess, arm, subject string) *ExperimentAssignmentInput {
	t.Helper()
	selection, err := config.SelectReviewExperiment(config.ExperimentSelectionInput{
		Workflow: config.ExperimentWorkflowReview, Subject: config.ExperimentSubject{Repository: "example/project", Branch: subject},
		Global: &config.Config{Experiments: map[string]config.ExperimentDefinition{"success-v1": {Enabled: new(true), Ratio: new(0.5), Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowReview}, Config: map[string]any{"reuse_review_session": true}, Success: bar}}},
	})
	require.NoError(t, err)
	require.NotNil(t, selection.Assignment)
	return &ExperimentAssignmentInput{ExperimentID: "success-v1", DefinitionHash: selection.Assignment.DefinitionHash, DefinitionJSON: selection.Assignment.DefinitionJSON, Arm: arm, SubjectHash: subject, EffectiveConfigHash: "frozen", EffectiveConfigJSON: `{"Agent":"test"}`}
}

func successReportFixture(t *testing.T, bar *config.ExperimentSuccess, n int, defaultCost, experimentalCost float64) (*DB, int64) {
	t.Helper()
	db, repo := setupDBAndRepo(t, "success-report")
	for _, arm := range []string{"default", "experiment"} {
		for i := range n {
			subject := fmt.Sprintf("%s-%d", arm, i)
			job, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: subject, Agent: "test", Experiment: successAssignment(t, bar, arm, subject)})
			require.NoError(t, err)
			cost := defaultCost
			if arm == "experiment" {
				cost = experimentalCost
			}
			reportFinish(t, db, job.ID, "done", &cost, `{"schema_version":2,"summary":"clean","verdict":"pass","findings":[]}`)
		}
	}
	return db, repo.ID
}

func TestExperimentReportSuccess(t *testing.T) {
	t.Parallel()
	db, _ := successReportFixture(t, successBar(), 4, 10, 5)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	encoded, err := json.Marshal(r)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(encoded, &wire))
	require.Contains(t, wire, "success")
	assert.Equal(t, "bar met", wire["success"].(map[string]any)["state"])
}

func TestExperimentReportSuccessMinimumNotEstablished(t *testing.T) {
	t.Parallel()
	bar := successBar()
	bar.MinEffect = "60%"
	db, _ := successReportFixture(t, bar, 4, 10, 5)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	require.NotNil(t, r.Success)
	assert.Equal(t, "bar not met", r.Success.State)
	assert.Contains(t, r.Success.Reason, "minimum improvement")
}

func TestExperimentReportSuccessZeroMinimumRequiresImprovement(t *testing.T) {
	t.Parallel()
	bar := successBar()
	bar.MinEffect = "0"
	db, _ := successReportFixture(t, bar, 4, 10, 10)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "bar not met", r.Success.State)
	assert.Contains(t, r.Success.Reason, "no statistically detectable improvement")
}

func TestExperimentReportSuccessTinyExactPermutation(t *testing.T) {
	t.Parallel()
	bar := successBar()
	bar.MinEffect = "0"
	db, _ := successReportFixture(t, bar, 3, 10, 5)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{MinSubjects: 1})
	require.NoError(t, err)
	m := reportMetric(t, r, "cost_per_review")
	assert.InDelta(t, 0.1, *m.PValue, 1e-12)
	assert.Less(t, m.Interval.High, 0.0)
	assert.Equal(t, "bar not met", r.Success.State)
}

func TestExperimentReportSuccessDeclaredDirection(t *testing.T) {
	t.Parallel()
	bar := successBar()
	bar.Direction = "higher"
	bar.MinEffect = "0"
	db, _ := successReportFixture(t, bar, 4, 5, 10)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "worse", reportMetric(t, r, "cost_per_review").State)
	assert.Equal(t, "bar met", r.Success.State)
}

func TestExperimentReportSuccessInsufficientSubjects(t *testing.T) {
	t.Parallel()
	db, _ := successReportFixture(t, successBar(), 3, 10, 5)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "not enough data", r.Success.State)
}

func TestExperimentReportSuccessIncompleteCost(t *testing.T) {
	t.Parallel()
	db, _ := successReportFixture(t, successBar(), 4, 10, 5)
	_, err := db.Exec(`UPDATE review_jobs SET token_usage='' WHERE git_ref='experiment-0'`)
	require.NoError(t, err)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "not enough data", r.Success.State)
	assert.Contains(t, r.Success.Reason, "cost_per_review")
}

func TestExperimentReportSuccessUnavailableLabelGuard(t *testing.T) {
	t.Parallel()
	bar := successBar()
	bar.Guards = []string{"refuted_per_100 <= +0"}
	db, _ := successReportFixture(t, bar, 4, 10, 5)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "not enough data", r.Success.State)
	require.Len(t, r.Success.Guards, 1)
	assert.Equal(t, "not enough data", r.Success.Guards[0].State)
	assert.Contains(t, r.Success.Guards[0].Reason, "stable finding identity")
}

func TestExperimentReportSuccessUnavailableLabelPrimary(t *testing.T) {
	t.Parallel()
	bar := &config.ExperimentSuccess{Metric: "confirmed_per_review", Direction: "higher", MinEffect: "0"}
	db, _ := successReportFixture(t, bar, 4, 10, 5)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "not enough data", r.Success.State)
	assert.Contains(t, r.Success.Reason, "stable finding identity")
}

func TestExperimentReportSuccessZeroRelativeBaseline(t *testing.T) {
	t.Parallel()
	bar := successBar()
	bar.Direction = "higher"
	db, _ := successReportFixture(t, bar, 4, 0, 5)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "not enough data", r.Success.State)
	assert.Contains(t, r.Success.Reason, "zero or undefined")
}

func TestExperimentReportSuccessBothZeroRelativeGuard(t *testing.T) {
	t.Parallel()
	bar := successBar()
	bar.Guards = []string{"job_failure_rate <= +1%"}
	db, _ := successReportFixture(t, bar, 4, 10, 5)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "not enough data", r.Success.State)
	assert.Contains(t, r.Success.Guards[0].Reason, "zero or undefined")
}

func TestExperimentReportSuccessReliabilityRegression(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		bar         *config.ExperimentSuccess
		failDefault bool
	}{
		{name: "cost primary", bar: successBar()},
		{name: "reliability primary", bar: &config.ExperimentSuccess{Metric: "job_failure_rate", Direction: "lower", MinEffect: "0"}, failDefault: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := successReportFixture(t, tc.bar, 4, 10, 5)
			if tc.failDefault {
				_, err := db.Exec(`UPDATE review_jobs SET status='failed' WHERE git_ref LIKE 'default-%'`)
				require.NoError(t, err)
			}
			_, err := db.Exec(`UPDATE reviews SET agent='other' WHERE job_id IN (SELECT id FROM review_jobs WHERE git_ref LIKE 'experiment-%')`)
			require.NoError(t, err)
			r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
			require.NoError(t, err)
			if tc.failDefault {
				assert.Equal(t, "better", reportMetric(t, r, "job_failure_rate").State)
			}
			assert.Equal(t, "worse", reportMetric(t, r, "off_plan_rate").State)
			assert.Equal(t, "bar not met", r.Success.State)
			assert.Contains(t, r.Success.Reason, "job failure or off-plan")
		})
	}
}

func TestExperimentReportSuccessStoredDefinitionImmutable(t *testing.T) {
	t.Parallel()
	bar := successBar()
	db, repoID := successReportFixture(t, bar, 4, 10, 5)
	bar.MinEffect = "90%" // Editing today's config cannot rewrite the enrolled bar.
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "20%", r.Success.MinEffect)
	assert.Equal(t, "bar met", r.Success.State)
	_, err = db.EnqueueJob(EnqueueOpts{RepoID: repoID, GitRef: "new", Agent: "test", Experiment: successAssignment(t, bar, "experiment", "new")})
	require.ErrorContains(t, err, "experiment definition conflict")
}

func TestExperimentReportSuccessGuardConservativeEndpoints(t *testing.T) {
	t.Parallel()
	db, _ := successReportFixture(t, successBar(), 4, 10, 5)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	for i := range r.Metrics {
		if r.Metrics[i].Metric == "cost_per_review" {
			r.Metrics[i].Interval = &ExperimentInterval{Low: -6, High: -4}
		}
	}
	// The point estimate -5 satisfies these bounds. The CI does not.
	r.definitionJSON = `{"success":{"metric":"cost_per_review","direction":"lower","min_effect":"0","guards":["cost_per_review <= -45%","cost_per_review >= -55%"]}}`
	result := evaluateExperimentSuccess(r)
	assert.Equal(t, "bar not met", result.State)
	require.Len(t, result.Guards, 2)
	assert.Equal(t, "bar not met", result.Guards[0].State)
	assert.Equal(t, "bar not met", result.Guards[1].State)
}

func TestExperimentReportSuccessUnconfiguredOmitted(t *testing.T) {
	t.Parallel()
	db, _ := successReportFixture(t, nil, 4, 10, 5)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Nil(t, r.Success)
	encoded, err := json.Marshal(r)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), `"success"`)
}

func TestExperimentSuccessRejectsUnknownStoredFields(t *testing.T) {
	t.Parallel()
	r := &ExperimentReport{definitionJSON: `{"future_definition_field":true,"success":{"metric":"cost_per_review","direction":"lower","min_effect":"0","future_success_field":true}}`}
	result := evaluateExperimentSuccess(r)
	require.NotNil(t, result)
	assert.Equal(t, "not enough data", result.State)
	assert.Contains(t, result.Reason, "invalid")
	r.definitionJSON = `{"future_definition_field":true}`
	assert.Nil(t, evaluateExperimentSuccess(r))
}

func TestExperimentGuardZeroEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, guard, metric, state, reason string
		n                                  int
		def, exp, low, high                float64
	}{
		{"small", "job_failure_rate <= +0.05", "job_failure_rate", "not enough data", "4", 4, 0, 0, 0, 0},
		{"zero margin", "job_failure_rate <= +0", "job_failure_rate", "not enough data", "positive tolerance", 100, 0, 0, 0, 0},
		{"boundary below", "job_failure_rate <= +0.05", "job_failure_rate", "not enough data", "71", 71, 0, 0, 0, 0},
		{"boundary met", "job_failure_rate <= +0.05", "job_failure_rate", "bar met", "", 72, 0, 0, 0, 0},
		{"detected decrease", "job_failure_rate <= +0", "job_failure_rate", "bar met", "", 40, .5, 0, -.5, -.5},
		{"raw failure", "job_failure_rate <= -0.1", "job_failure_rate", "bar not met", "", 4, 0, 0, 0, 0},
		{"unbounded", "findings_critical_per_review <= +0", "findings_critical_per_review", "not enough data", "Zero observations", 4, 0, 0, 0, 0},
		{"symmetric", "job_failure_rate >= -0.05", "job_failure_rate", "not enough data", "4", 4, 0, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := func(v float64) *float64 { return &v }
			metric := func(name string, def, exp float64, n int, low, high float64) ExperimentMetricComparison {
				return ExperimentMetricComparison{Metric: name, State: "no detectable difference", Default: ExperimentMetricValue{Value: value(def), Subjects: n, Complete: true}, Experiment: ExperimentMetricValue{Value: value(exp), Subjects: n, Complete: true}, Interval: &ExperimentInterval{Low: low, High: high}, PValue: value(.01)}
			}
			r := &ExperimentReport{definitionJSON: fmt.Sprintf(`{"success":{"metric":"cost_per_review","direction":"lower","min_effect":"0","guards":[%q]}}`, tc.guard), Ratio: value(.5), Integrity: ExperimentIntegrity{Complete: true}, Method: ExperimentReportMethod{Confidence: .95}, Metrics: []ExperimentMetricComparison{metric("cost_per_review", 10, 5, 4, -5, -5), metric("job_failure_rate", 0, 0, 4, 0, 0), metric("off_plan_rate", 0, 0, 4, 0, 0)}}
			m := metric(tc.metric, tc.def, tc.exp, tc.n, tc.low, tc.high)
			if tc.metric == "job_failure_rate" {
				r.Metrics[1] = m
			} else {
				r.Metrics = append(r.Metrics, m)
			}
			result := evaluateExperimentSuccess(r)
			require.Len(t, result.Guards, 1)
			assert.Equal(t, tc.state, result.Guards[0].State)
			assert.Equal(t, tc.state, result.State)
			if tc.reason != "" {
				assert.Contains(t, result.Guards[0].Reason, tc.reason)
			}
			if tc.name == "small" {
				assert.Contains(t, result.Guards[0].Reason, "60.2%")
			}
		})
	}
}

func TestExperimentGuardRequiresOwnCoverage(t *testing.T) {
	t.Parallel()
	db, _ := successReportFixture(t, &config.ExperimentSuccess{Metric: "cost_per_review", Direction: "lower", MinEffect: "0", Guards: []string{"fail_verdict_rate <= +1"}}, 4, 10, 5)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	for i := range r.Metrics {
		if r.Metrics[i].Metric == "fail_verdict_rate" {
			r.Metrics[i].Experiment.Complete = false
		}
	}
	r.Success = evaluateExperimentSuccess(r)
	assert.Equal(t, "not enough data", r.Success.State)
	assert.Equal(t, "not enough data", r.Success.Guards[0].State)
}

func TestExperimentZeroEventBound(t *testing.T) {
	t.Parallel()
	assert.InDelta(t, 0.602, experimentZeroEventBound(4, .95), .001)
	assert.Greater(t, experimentZeroEventBound(71, .95), .05)
	assert.LessOrEqual(t, experimentZeroEventBound(72, .95), .05)
}

func FuzzExperimentZeroEventBound(f *testing.F) {
	f.Add(4)
	f.Add(71)
	f.Fuzz(func(t *testing.T, n int) {
		if n <= 0 {
			return
		}
		bound := experimentZeroEventBound(n, .95)
		assert.GreaterOrEqual(t, bound, 0.0)
		assert.LessOrEqual(t, bound, 1.0)
		if n > 1 {
			assert.GreaterOrEqual(t, experimentZeroEventBound(n/2, .95), bound)
		}
	})
}
