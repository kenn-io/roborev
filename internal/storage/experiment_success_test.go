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
	r.definitionJSON = `{"future_definition_field":true,"success":{"metric":"cost_per_review","direction":"lower","min_effect":"0"}}`
	result = evaluateExperimentSuccess(r)
	require.NotNil(t, result)
	assert.Equal(t, "not enough data", result.State)
	assert.Contains(t, result.Reason, "invalid")
	r.definitionJSON = `{"future_definition_field":true}`
	assert.Nil(t, evaluateExperimentSuccess(r))
}

func craftedSuccessMetric(name string, def, exp float64, n int, low, high float64) ExperimentMetricComparison {
	value := func(v float64) *float64 { return &v }
	state, p := "no detectable difference", 1.0
	if def != exp {
		p = 2.0 / 70
		if exp > def {
			state = "worse"
		} else {
			state = "better"
		}
	}
	return ExperimentMetricComparison{Metric: name, State: state, Default: ExperimentMetricValue{Value: value(def), Subjects: n, Complete: true}, Experiment: ExperimentMetricValue{Value: value(exp), Subjects: n, Complete: true}, Interval: &ExperimentInterval{Low: low, High: high}, PValue: value(p)}
}

func TestExperimentSuccessPrimaryZeroArmMinEffect(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, metric, direction, minimum, guard, want string
		reasons                                       []string
		n                                             int
		def, exp, low, high                           float64
	}{
		{"lower zero experiment", "job_failure_rate", "lower", "0.3", "", "not enough data", []string{"experiment", "20 subjects", "16.8%"}, 20, .6, 0, -.8, -.4},
		{"higher zero default", "fail_verdict_rate", "higher", "0.3", "", "not enough data", []string{"default", "20 subjects", "16.8%"}, 20, 0, .6, .4, .8},
		{"lower all 100 percent default", "fail_verdict_rate", "lower", "0.3", "", "not enough data", []string{"default", "all 100% observations"}, 20, 1, .4, -.8, -.4},
		{"unbounded zero experiment", "findings_critical_per_review", "lower", "0.3", "", "not enough data", []string{"Zero observations", "experiment"}, 20, 1, 0, -.8, -.4},
		{"zero minimum", "job_failure_rate", "lower", "0", "", "bar met", nil, 20, .6, 0, -.8, -.4},
		{"raw minimum failure", "job_failure_rate", "lower", "0.5", "", "bar not met", []string{"minimum improvement"}, 20, .6, 0, -.8, -.4},
		{"supported minimum", "job_failure_rate", "lower", "0.3", "", "bar met", nil, 72, .5, 0, -.6, -.4},
		{"failed guard before widened primary", "job_failure_rate", "lower", "0.3", "off_plan_rate <= -0.1", "bar not met", []string{ExperimentSuccessGuardsFailedReason}, 20, .6, 0, -.8, -.4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := func(v float64) *float64 { return &v }
			guards := ""
			if tc.guard != "" {
				guards = fmt.Sprintf(",\"guards\":[%q]", tc.guard)
			}
			r := &ExperimentReport{
				definitionJSON: fmt.Sprintf(`{"success":{"metric":%q,"direction":%q,"min_effect":%q%s}}`, tc.metric, tc.direction, tc.minimum, guards),
				Ratio:          value(.5), Integrity: ExperimentIntegrity{Complete: true}, Method: ExperimentReportMethod{Confidence: .95},
				Metrics: []ExperimentMetricComparison{craftedSuccessMetric("job_failure_rate", 0, 0, 20, 0, 0), craftedSuccessMetric("off_plan_rate", 0, 0, 20, 0, 0)},
			}
			primary := craftedSuccessMetric(tc.metric, tc.def, tc.exp, tc.n, tc.low, tc.high)
			primary.PValue = value(.0002)
			if tc.metric == "job_failure_rate" {
				r.Metrics[0] = primary
			} else {
				r.Metrics = append(r.Metrics, primary)
			}
			result := evaluateExperimentSuccess(r)
			require.NotNil(t, result)
			assert.Equal(t, tc.want, result.State)
			for _, reason := range tc.reasons {
				assert.Contains(t, result.Reason, reason)
			}
			if tc.guard != "" {
				require.Len(t, result.Guards, 1)
				assert.Equal(t, "bar not met", result.Guards[0].State)
			}
		})
	}
}

func TestExperimentGuardZeroEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, guard, metric, state, reason string
		n                                  int
		def, exp, low, high                float64
	}{
		{"one small", "job_failure_rate <= +0.05", "job_failure_rate", "not enough data", "default", 4, 1, 1, 0, 0},
		{"one below", "job_failure_rate <= +0.05", "job_failure_rate", "not enough data", "71", 71, 1, 1, 0, 0},
		{"one met", "job_failure_rate <= +0.05", "job_failure_rate", "bar met", "", 72, 1, 1, 0, 0},
		{"one zero margin", "job_failure_rate <= +0", "job_failure_rate", "not enough data", "positive tolerance", 100, 1, 1, 0, 0},
		{"one ge below", "job_failure_rate >= -0.05", "job_failure_rate", "not enough data", "experiment", 71, 1, 1, 0, 0},
		{"one ge met", "job_failure_rate >= -0.05", "job_failure_rate", "bar met", "", 72, 1, 1, 0, 0},
		{"opposite below", "job_failure_rate <= +0", "job_failure_rate", "not enough data", "default", 6, 1, 0, -1, -1},
		{"opposite met", "job_failure_rate <= +0", "job_failure_rate", "bar met", "", 7, 1, 0, -1, -1},
		{"opposite ge below", "job_failure_rate >= +0", "job_failure_rate", "not enough data", "experiment", 6, 0, 1, 1, 1},
		{"opposite ge met", "job_failure_rate >= +0", "job_failure_rate", "bar met", "", 7, 0, 1, 1, 1},
		{"opposite adverse", "job_failure_rate <= +0.05", "job_failure_rate", "bar not met", "", 4, 0, 1, 1, 1},
		{"opposite adverse ge", "job_failure_rate >= -0.05", "job_failure_rate", "bar not met", "", 4, 1, 0, -1, -1},
		{"partial", "job_failure_rate <= +0", "job_failure_rate", "not enough data", "default", 40, 1, .95, -.05, -.05},
		{"partial met", "job_failure_rate <= +0", "job_failure_rate", "bar met", "", 40, 1, .5, -.5, -.5},
		{"unbounded one", "findings_critical_per_review <= +0", "findings_critical_per_review", "bar met", "", 4, 1, 1, 0, 0},
		{"float one", "job_failure_rate <= +0.05", "job_failure_rate", "not enough data", "default", 4, .9999999999999999, .9999999999999999, 0, 0},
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
			metric := craftedSuccessMetric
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
			overall := tc.state
			if tc.metric == "job_failure_rate" && tc.exp > tc.def {
				overall = "bar not met"
			}
			assert.Equal(t, overall, result.State)
			if tc.reason != "" {
				assert.Contains(t, result.Guards[0].Reason, tc.reason)
			}
			switch tc.name {
			case "small":
				assert.Contains(t, result.Guards[0].Reason, "zero events, so its one-sided 97.5% upper bound on the rate is 60.2%")
			case "one small":
				assert.Contains(t, result.Guards[0].Reason, "all 100% observations, so its one-sided 97.5% lower bound on the rate is 60.2% below 100%")
			case "opposite below":
				assert.Contains(t, result.Guards[0].Reason, "one-sided 98.8%")
				assert.Contains(t, result.Guards[0].Reason, "all-zero or all-100% arm")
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
	assert.InDelta(t, 0.465, experimentZeroEventBound(7, .975), .001)
	assert.InDelta(t, 0.518, experimentZeroEventBound(6, .975), .001)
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

func TestExperimentSuccessMixedEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		guards         []string
		failExperiment bool
		want           string
		states         []string
	}{
		{"worse and unavailable", []string{"findings_critical_per_review <= +0"}, true, "bar not met", []string{"not enough data"}},
		{"failed and unavailable", []string{"cost_per_review <= -6", "findings_critical_per_review <= +0"}, false, "bar not met", []string{"bar not met", "not enough data"}},
		{"zero and worse", []string{"off_plan_rate <= +0.05"}, true, "bar not met", []string{"not enough data"}},
		{"unavailable only", []string{"findings_critical_per_review <= +0"}, false, "not enough data", []string{"not enough data"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bar := successBar()
			bar.Guards = tc.guards
			db, _ := successReportFixture(t, bar, 4, 10, 5)
			if tc.failExperiment {
				_, err := db.Exec(`UPDATE review_jobs SET status='failed' WHERE git_ref LIKE 'experiment-%'`)
				require.NoError(t, err)
			}
			r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, r.Success.State)
			require.Len(t, r.Success.Guards, len(tc.states))
			for i, state := range tc.states {
				assert.Equal(t, state, r.Success.Guards[i].State)
			}
			if tc.failExperiment {
				assert.Contains(t, r.Success.Reason, "job failure or off-plan")
			}
		})
	}
}

func TestExperimentSuccessAllFailedRounding(t *testing.T) {
	t.Parallel()
	bar := successBar()
	bar.Guards = []string{"job_failure_rate <= +0.05"}
	db, _ := successReportFixture(t, bar, 10, 10, 5)
	_, err := db.Exec(`UPDATE review_jobs SET status='failed'`)
	require.NoError(t, err)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "not enough data", r.Success.State)
	assert.Equal(t, "not enough data", r.Success.Guards[0].State)
}

func TestExperimentSuccessPrimaryIncompleteCoverageReason(t *testing.T) {
	t.Parallel()
	bar := &config.ExperimentSuccess{Metric: "fail_verdict_rate", Direction: "lower", MinEffect: "0"}
	db, _ := successReportFixture(t, bar, 5, 10, 5)
	_, err := db.Exec(`DELETE FROM reviews WHERE job_id IN (SELECT id FROM review_jobs WHERE git_ref='experiment-0')`)
	require.NoError(t, err)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "not enough data", r.Success.State)
	assert.Contains(t, r.Success.Reason, "Required metric coverage is incomplete.")
}

func TestExperimentSuccessAdverseBeforeMissingPrimary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		fail   bool
		guards []string
	}{
		{"reliability worse", true, nil},
		{"guard failed", false, []string{"cost_per_review <= -6"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bar := &config.ExperimentSuccess{Metric: "confirmed_per_review", Direction: "higher", MinEffect: "0", Guards: tc.guards}
			db, _ := successReportFixture(t, bar, 4, 10, 5)
			if tc.fail {
				_, err := db.Exec(`UPDATE review_jobs SET status='failed' WHERE git_ref LIKE 'experiment-%'`)
				require.NoError(t, err)
			}
			r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
			require.NoError(t, err)
			assert.Equal(t, "bar not met", r.Success.State)
			if tc.fail {
				assert.Equal(t, "worse", reportMetric(t, r, "job_failure_rate").State)
			} else {
				require.Len(t, r.Success.Guards, 1)
				assert.Equal(t, "bar not met", r.Success.Guards[0].State)
			}
		})
	}
}

func TestExperimentSuccessAdverseBeforeMissingReliability(t *testing.T) {
	t.Parallel()
	db, _ := successReportFixture(t, successBar(), 4, 10, 5)
	_, err := db.Exec(`UPDATE review_jobs SET status='failed' WHERE git_ref LIKE 'experiment-%'`)
	require.NoError(t, err)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	small, _ := successReportFixture(t, successBar(), 3, 10, 5)
	missing, err := small.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	for i := range r.Metrics {
		if r.Metrics[i].Metric == "off_plan_rate" {
			r.Metrics[i] = reportMetric(t, missing, "off_plan_rate")
		}
	}
	assert.Equal(t, "worse", reportMetric(t, r, "job_failure_rate").State)
	assert.Equal(t, "not enough data", reportMetric(t, r, "off_plan_rate").State)
	assert.Equal(t, "bar not met", evaluateExperimentSuccess(r).State)
}

func TestExperimentSuccessAdverseBeforeZeroPrimaryBaseline(t *testing.T) {
	t.Parallel()
	bar := &config.ExperimentSuccess{Metric: "cost_per_review", Direction: "higher", MinEffect: "10%", Guards: []string{"job_failure_rate <= -0.1"}}
	db, _ := successReportFixture(t, bar, 4, 0, 5)
	r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{})
	require.NoError(t, err)
	assert.Equal(t, "bar not met", r.Success.State)
	require.Len(t, r.Success.Guards, 1)
	assert.Equal(t, "bar not met", r.Success.Guards[0].State)
}

func TestExperimentSuccessDecidedFailureBeforeUnknown(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		defaultCost      float64
		experimentalCost float64
		minimum          string
		subjects         int
		want             string
		reason           string
	}{
		{"adverse primary", 10, 20, "0", 4, "bar not met", "no statistically detectable improvement"},
		{"unimproved primary", 20, 18, "0", 3, "bar not met", "no statistically detectable improvement"},
		{"minimum not established", 20, 18, "20%", 4, "bar not met", "minimum improvement"},
		{"zero relative baseline", 0, 20, "10%", 4, "bar not met", "no statistically detectable improvement"},
		{"improved primary", 10, 5, "0", 4, "not enough data", ExperimentSuccessGuardUnavailableReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bar := &config.ExperimentSuccess{Metric: "cost_per_review", Direction: "lower", MinEffect: tc.minimum, Guards: []string{"confirmed_per_review <= +0"}}
			db, _ := successReportFixture(t, bar, tc.subjects, tc.defaultCost, tc.experimentalCost)
			r, err := db.GetExperimentReport(t.Context(), "success-v1", ExperimentReportOptions{MinSubjects: 1})
			require.NoError(t, err)
			require.NotNil(t, r.Success)
			assert.Equal(t, tc.want, r.Success.State)
			assert.Contains(t, r.Success.Reason, tc.reason)
			require.Len(t, r.Success.Guards, 1)
			assert.Equal(t, "not enough data", r.Success.Guards[0].State)
			assert.Contains(t, r.Success.Guards[0].Reason, "stable finding identity")
		})
	}
}

// cliffArm returns n subject rates equal to base, with the last len(tail)
// subjects replaced by tail.
func cliffArm(n int, base float64, tail ...float64) []float64 {
	arm := make([]float64, n)
	for i := range arm {
		arm[i] = base
	}
	copy(arm[n-len(tail):], tail)
	return arm
}

// cliffSuccess evaluates a stored bar from explicit per-subject values pushed
// through the real bootstrap producer. Required reliability and cost metrics
// default to an all-zero reliability pair and a clear cost improvement.
func cliffSuccess(t *testing.T, definition string, subjects map[string][2][]float64) *ExperimentSuccessResult {
	t.Helper()
	n := 0
	for _, arms := range subjects {
		n = len(arms[0])
	}
	for _, name := range []string{"job_failure_rate", "off_plan_rate"} {
		if _, ok := subjects[name]; !ok {
			subjects[name] = [2][]float64{cliffArm(n, 0), cliffArm(n, 0)}
		}
	}
	if _, ok := subjects["cost_per_review"]; !ok {
		subjects["cost_per_review"] = [2][]float64{cliffArm(n, 10), cliffArm(n, 5)}
	}
	var units []experimentReportUnit
	for i := range n {
		for a, arm := range []string{"default", "experiment"} {
			u := experimentReportUnit{arm: arm, subject: fmt.Sprintf("%s-%d", arm, i), values: map[string]float64{}, expected: map[string]bool{}}
			for name, arms := range subjects {
				u.values[name], u.expected[name] = arms[a][i], true
			}
			units = append(units, u)
		}
	}
	r := &ExperimentReport{definitionJSON: definition, MinSubjects: 4, Ratio: new(.5), Integrity: ExperimentIntegrity{Complete: true}, Method: ExperimentReportMethod{Confidence: .95}}
	metrics, err := buildExperimentComparisons(t.Context(), units, r)
	require.NoError(t, err)
	r.Metrics = metrics
	result := evaluateExperimentSuccess(r)
	require.NotNil(t, result)
	return result
}

func cliffGuardDefinition(guard string) string {
	return fmt.Sprintf(`{"success":{"metric":"cost_per_review","direction":"lower","min_effect":"0","guards":[%q]}}`, guard)
}

// A bounded-rate guard must never clear on evidence that is strictly less
// favorable than an arm it already refuses to clear: an arm one small
// observation away from all-zero or all-100% is held to the exact-edge bound.
func TestExperimentGuardNearDegenerateEvidence(t *testing.T) {
	t.Parallel()
	rampDefault := []float64{.1, .1, .1, .1, .1, .5, .5, .5, .5, .5}
	wide := []float64{.1, .3, .5, .7, .9, .1, .3, .5, .7, .9}
	for _, tc := range []struct {
		name, guard, metric, state, reason string
		def, exp                           []float64
	}{
		{"fractional ten", "job_failure_rate <= +0.05", "job_failure_rate", "not enough data", "10 subjects", cliffArm(10, 0), cliffArm(10, 0, .04)},
		{"fractional ten ge", "job_failure_rate >= -0.05", "job_failure_rate", "not enough data", "10 subjects", cliffArm(10, 0, .04), cliffArm(10, 0)},
		{"zero of 71", "job_failure_rate <= +0.05", "job_failure_rate", "not enough data", "71", cliffArm(71, 0), cliffArm(71, 0)},
		{"one of 71", "job_failure_rate <= +0.05", "job_failure_rate", "not enough data", "71", cliffArm(71, 0), cliffArm(71, 0, 1)},
		{"two of 71", "job_failure_rate <= +0.05", "job_failure_rate", "bar not met", "", cliffArm(71, 0), cliffArm(71, 0, 1, 1)},
		{"zero of 72", "job_failure_rate <= +0.05", "job_failure_rate", "bar met", "", cliffArm(72, 0), cliffArm(72, 0)},
		{"one of 72", "job_failure_rate <= +0.05", "job_failure_rate", "bar met", "", cliffArm(72, 0), cliffArm(72, 0, 1)},
		{"two of 72", "job_failure_rate <= +0.05", "job_failure_rate", "bar not met", "", cliffArm(72, 0), cliffArm(72, 0, 1, 1)},
		{"one of 71 ge", "job_failure_rate >= -0.05", "job_failure_rate", "not enough data", "71", cliffArm(71, 0, 1), cliffArm(71, 0)},
		{"one of 72 ge", "job_failure_rate >= -0.05", "job_failure_rate", "bar met", "", cliffArm(72, 0, 1), cliffArm(72, 0)},
		{"two of 71 ge", "job_failure_rate >= -0.05", "job_failure_rate", "bar not met", "", cliffArm(71, 0, 1, 1), cliffArm(71, 0)},
		// The experiment arm's near-zero edge must keep the default arm's own
		// bootstrap noise, so a nonzero default is held like an all-zero arm.
		{"nonzero default exact zero", "job_failure_rate <= +0.05", "job_failure_rate", "not enough data", "experiment", rampDefault, cliffArm(10, 0)},
		{"nonzero default near zero", "job_failure_rate <= +0.05", "job_failure_rate", "not enough data", "experiment", rampDefault, cliffArm(10, 0, .04)},
		{"near zero default ge", "fail_verdict_rate >= +0.1", "fail_verdict_rate", "not enough data", "default", cliffArm(10, 0, .04), wide},
		{"near 100 default", "fail_verdict_rate <= -0.2", "fail_verdict_rate", "not enough data", "default", cliffArm(10, 1, .96), wide},
		{"near 100 experiment ge", "fail_verdict_rate >= +0.2", "fail_verdict_rate", "not enough data", "experiment", wide, cliffArm(10, 1, .96)},
		{"both near edges", "fail_verdict_rate <= -0.5", "fail_verdict_rate", "not enough data", "", cliffArm(10, 1, .96), cliffArm(10, 0, .04)},
		// Moving the default from exactly 100% to near 100% can only make the
		// pair less favorable, so the combined floor must bind here.
		{"exact zero experiment near 100 default", "fail_verdict_rate <= -0.5", "fail_verdict_rate", "not enough data", "", cliffArm(10, 1, .96), cliffArm(10, 0)},
		{"exact both edges", "fail_verdict_rate <= -0.5", "fail_verdict_rate", "not enough data", "", cliffArm(10, 1), cliffArm(10, 0)},
		// A real decrease keeps clearing a zero margin, near-zero or not.
		{"real decrease exact zero", "job_failure_rate <= +0", "job_failure_rate", "bar met", "", cliffArm(40, 0, cliffArm(20, 1)...), cliffArm(40, 0)},
		{"real decrease near zero", "job_failure_rate <= +0", "job_failure_rate", "bar met", "", cliffArm(40, 0, cliffArm(20, 1)...), cliffArm(40, 0, .04)},
		// A raw miss stays a failure and is never softened to unknown.
		{"raw failure near zero", "job_failure_rate <= -0.1", "job_failure_rate", "bar not met", "", cliffArm(10, 0), cliffArm(10, 0, .04)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := cliffSuccess(t, cliffGuardDefinition(tc.guard), map[string][2][]float64{tc.metric: {tc.def, tc.exp}})
			require.Len(t, result.Guards, 1)
			assert.Equal(t, tc.state, result.Guards[0].State, result.Guards[0].Reason)
			assert.Equal(t, tc.state, result.State, result.Reason)
			assert.Contains(t, result.Guards[0].Reason, tc.reason)
		})
	}
}

// With the experiment arm exactly zero, a default arm moving toward 100% is
// strictly more favorable for a "<=" guard, so no default level below an exact
// all-100% arm may clear a bound that the exact arm does not.
func TestExperimentGuardNearEdgeOrdering(t *testing.T) {
	t.Parallel()
	for _, level := range []float64{1, 1 - 1e-9, 1 - 1e-6, .996, .98} {
		t.Run(fmt.Sprint(level), func(t *testing.T) {
			result := cliffSuccess(t, cliffGuardDefinition("fail_verdict_rate <= -0.5"), map[string][2][]float64{"fail_verdict_rate": {cliffArm(10, level), cliffArm(10, 0)}})
			require.Len(t, result.Guards, 1)
			assert.Equal(t, "not enough data", result.Guards[0].State, result.Guards[0].Reason)
		})
	}
}

// The positive primary minimum shares the endpoint owner, so a near-degenerate
// arm needs the same evidence as an exactly degenerate one.
func TestExperimentPrimaryNearDegenerateMinimum(t *testing.T) {
	t.Parallel()
	mixed := cliffArm(20, 0, cliffArm(12, 1)...)
	for _, tc := range []struct {
		name, metric, direction, minimum, state, reason string
		def, exp                                        []float64
	}{
		{"lower near zero", "job_failure_rate", "lower", "0.3", "not enough data", "minimum improvement", mixed, cliffArm(20, 0, .04)},
		{"lower exact zero", "job_failure_rate", "lower", "0.3", "not enough data", "minimum improvement", mixed, cliffArm(20, 0)},
		{"higher near zero", "fail_verdict_rate", "higher", "0.3", "not enough data", "minimum improvement", cliffArm(20, 0, .04), mixed},
		{"lower raw shortfall", "job_failure_rate", "lower", "0.5", "bar not met", "minimum improvement", mixed, cliffArm(20, 0, .04)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			definition := fmt.Sprintf(`{"success":{"metric":%q,"direction":%q,"min_effect":%q}}`, tc.metric, tc.direction, tc.minimum)
			result := cliffSuccess(t, definition, map[string][2][]float64{tc.metric: {tc.def, tc.exp}})
			assert.Equal(t, tc.state, result.State, result.Reason)
			assert.Contains(t, result.Reason, tc.reason)
		})
	}
}

// A zero quantile is valid arm evidence, not a missing marker, while a crafted
// report without arm quantiles skips the floor that needs them.
func TestExperimentGuardArmQuantilePresence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		bounds *[2]float64
		want   string
	}{
		{"zero quantiles", &[2]float64{0, 0}, "not enough data"},
		{"absent quantiles", nil, "bar met"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metric := craftedSuccessMetric
			near := metric("job_failure_rate", 0, .004, 10, 0, .04)
			near.Default.bootstrap = tc.bounds
			r := &ExperimentReport{definitionJSON: cliffGuardDefinition("job_failure_rate <= +0.05"), Ratio: new(.5), Integrity: ExperimentIntegrity{Complete: true}, Method: ExperimentReportMethod{Confidence: .95}, Metrics: []ExperimentMetricComparison{metric("cost_per_review", 10, 5, 10, -5, -5), near, metric("off_plan_rate", 0, 0, 10, 0, 0)}}
			result := evaluateExperimentSuccess(r)
			require.Len(t, result.Guards, 1)
			assert.Equal(t, tc.want, result.Guards[0].State, result.Guards[0].Reason)
		})
	}
}
