package storage

import (
	"fmt"
	"math"
	"strings"

	"go.kenn.io/roborev/internal/config"
)

// Shared reason strings used by report rendering.
const (
	ExperimentSuccessGatedReason             = "Success evaluation is gated."
	ExperimentSuccessGuardsFailedReason      = "One or more conservative guard bounds are not met."
	ExperimentSuccessGuardUnavailableReason  = "Required guard evidence is unavailable or insufficient."
	ExperimentMetricCoverageIncompleteReason = "Required metric coverage is incomplete."
)

// ExperimentSuccessResult evaluates the enrolled definition's objective. The
// free metric comparisons remain exploratory and are reported independently.
type ExperimentSuccessResult struct {
	Metric    string                  `json:"metric"`
	Direction string                  `json:"direction"`
	MinEffect string                  `json:"min_effect"`
	State     string                  `json:"state"`
	Reason    string                  `json:"reason"`
	Guards    []ExperimentGuardResult `json:"guards"`
}

type ExperimentGuardResult struct {
	Guard  string `json:"guard"`
	State  string `json:"state"`
	Reason string `json:"reason"`
}

func evaluateExperimentSuccess(r *ExperimentReport) *ExperimentSuccessResult {
	bar, err := config.StoredExperimentSuccess(r.definitionJSON)
	if err != nil {
		return &ExperimentSuccessResult{State: "not enough data", Reason: "Stored success definition is invalid."}
	}
	if bar == nil {
		return nil
	}
	result := &ExperimentSuccessResult{State: "not enough data"}
	result.Metric, result.Direction, result.MinEffect = bar.Metric, bar.Direction, bar.MinEffect
	for _, guard := range bar.Guards {
		result.Guards = append(result.Guards, ExperimentGuardResult{Guard: guard, State: "not enough data", Reason: ExperimentSuccessGatedReason})
	}
	if !r.Integrity.Complete {
		result.Reason = r.Integrity.Reason
		return result
	}
	if r.Ratio == nil || *r.Ratio <= 0 || *r.Ratio >= 1 {
		result.Reason = "Allocation ratio endpoints cannot support a two-arm comparison."
		return result
	}
	metrics := make(map[string]ExperimentMetricComparison, len(r.Metrics))
	for _, m := range r.Metrics {
		metrics[m.Metric] = m
	}
	// Record unavailable required evidence, but evaluate independent guards and
	// detected reliability regressions before returning it.
	var missing string
	for _, name := range []string{"job_failure_rate", "off_plan_rate"} {
		if !experimentSuccessDataAvailable(metrics[name]) && missing == "" {
			missing = fmt.Sprintf("%s: reliability observations are incomplete.", name)
		}
	}
	primary := metrics[bar.Metric]
	if !experimentSuccessDataAvailable(primary) && missing == "" {
		missing = fmt.Sprintf("%s: %s", bar.Metric, experimentSuccessDataReason(primary))
	}
	var threshold float64
	var thresholdValid bool
	if experimentSuccessDataAvailable(primary) {
		minimum, _ := config.ParseExperimentMinEffect(bar.MinEffect)
		threshold, thresholdValid = experimentSuccessThreshold(minimum, primary.Default.Value)
		if !thresholdValid && missing == "" {
			missing = "Primary relative effect is unavailable for a zero or undefined default baseline."
		}
	}
	// Evaluate every requested guard's data before declaring a failed or met bar.
	// Unrelated unavailable metrics (including finding labels) do not gate it.
	unavailable, guardsMet := false, true
	for i, text := range bar.Guards {
		guard, _ := config.ParseExperimentGuard(text)
		m := metrics[guard.Metric]
		g := &result.Guards[i]
		if !experimentSuccessDataAvailable(m) {
			reason := experimentSuccessDataReason(m)
			g.Reason = fmt.Sprintf("%s: %s", guard.Metric, reason)
			unavailable = true
			continue
		}
		bound, valid := experimentSuccessThreshold(guard.Effect, m.Default.Value)
		if !valid {
			g.Reason = "Relative guard is unavailable for a zero or undefined default baseline."
			unavailable = true
			continue
		}
		advice := " Collect more subjects or declare a wider tolerance."
		if (guard.Operator == "<=" && bound <= 0) || (guard.Operator == ">=" && bound >= 0) {
			advice = " A guard that allows no adverse change clears on an all-zero or all-100% arm only when the favorable difference exceeds that bound; declare a positive tolerance, or rely on the implicit reliability gate for job failures and off-plan execution."
		}
		g.State, g.Reason = experimentEndpointState(guard.Metric, m, guard.Operator, bound, r.Method.Confidence, "the guard", advice)
		guardsMet = guardsMet && g.State != "bar not met"
		unavailable = unavailable || g.State == "not enough data"
	}
	var failure string
	for _, name := range []string{"job_failure_rate", "off_plan_rate"} {
		if experimentSuccessDataAvailable(metrics[name]) && metrics[name].State == "worse" {
			failure = "A statistically detectable increase in job failure or off-plan execution gates success."
			break
		}
	}
	// A zero minimum still requires a detected improvement in the declared
	// direction, even when a relative minimum cannot be computed.
	if failure == "" && experimentSuccessDataAvailable(primary) {
		orientedLow := primary.Interval.Low
		if bar.Direction == "lower" {
			orientedLow = -primary.Interval.High
		}
		switch {
		case *primary.PValue > .05 || orientedLow <= 0:
			failure = "The primary metric has no statistically detectable improvement in the declared direction."
		case thresholdValid && orientedLow < threshold:
			failure = "The primary confidence bound does not establish the minimum improvement."
		case thresholdValid && threshold > 0 && missing == "":
			op, bound := ">=", threshold
			if bar.Direction == "lower" {
				op, bound = "<=", -threshold
			}
			advice := " Collect more subjects or declare a smaller minimum improvement."
			if state, reason := experimentEndpointState(bar.Metric, primary, op, bound, r.Method.Confidence, "the minimum improvement", advice); state == "not enough data" {
				missing = fmt.Sprintf("%s: %s", bar.Metric, reason)
			}
		}
	}
	if failure == "" && !guardsMet {
		failure = ExperimentSuccessGuardsFailedReason
	}
	if failure != "" {
		result.State, result.Reason = "bar not met", failure
		return result
	}
	if missing != "" {
		result.Reason = missing
		return result
	}
	if unavailable {
		result.Reason = ExperimentSuccessGuardUnavailableReason
		return result
	}
	result.State, result.Reason = "bar met", "Detected improvement meets the minimum confidence bound and every guard."
	return result
}

func experimentSuccessDataReason(m ExperimentMetricComparison) string {
	if m.State != "not enough data" && (!m.Default.Complete || !m.Experiment.Complete) {
		return ExperimentMetricCoverageIncompleteReason
	}
	return m.Reason
}

func experimentSuccessDataAvailable(m ExperimentMetricComparison) bool {
	return m.State != "not enough data" && m.Default.Complete && m.Experiment.Complete && m.Default.Value != nil && m.Experiment.Value != nil && m.Interval != nil && m.PValue != nil
}

func experimentSuccessThreshold(effect config.ExperimentEffect, baseline *float64) (float64, bool) {
	value := effect.Value
	if effect.Relative {
		if baseline == nil || *baseline == 0 {
			return 0, false
		}
		value = math.Abs(*baseline) * (value / 100)
	}
	return value, !math.IsInf(value, 0) && !math.IsNaN(value)
}

// experimentZeroEventBound is the exact one-sided bound for an all-zero or
// all-100% bounded rate: how far, at that confidence, the true rate can lie
// above 0 or below 1.
func experimentZeroEventBound(subjects int, confidence float64) float64 {
	return 1 - math.Pow((1-confidence)/2, 1/float64(subjects))
}

// experimentEndpointState owns conservative endpoint selection and the exact
// zero-event correction for every bar that trusts a bootstrap interval. The
// operator "<=" relies on the interval's High endpoint and ">=" on its Low
// endpoint. The result is "bar not met" when the raw endpoint misses bound,
// "not enough data" when it meets bound only because an all-zero (or, for the
// opposite side, all-100%) arm collapsed the bootstrap and the corrected
// endpoint does not, and "bar met" otherwise. what names the claim in the
// reason, and advice follows a corrected-endpoint shortfall.
func experimentEndpointState(metric string, m ExperimentMetricComparison, op string, bound, confidence float64, what, advice string) (string, string) {
	raw := m.Interval.High
	if op == ">=" {
		raw = m.Interval.Low
	}
	meets := func(endpoint float64) bool {
		return (op == "<=" && endpoint <= bound) || (op == ">=" && endpoint >= bound)
	}
	if !meets(raw) {
		return "bar not met", "Conservative confidence bound does not meet " + what + "."
	}
	bounded := metric == "job_failure_rate" || metric == "off_plan_rate" || metric == "fail_verdict_rate"
	type edge struct {
		name string
		arm  ExperimentMetricValue
		one  bool
	}
	edges := []edge{{"experiment", m.Experiment, false}, {"default", m.Default, true}}
	if op == ">=" {
		edges = []edge{{"default", m.Default, false}, {"experiment", m.Experiment, true}}
	}
	var hit []edge
	for _, e := range edges {
		if (!e.one && *e.arm.Value == 0) || (e.one && bounded && *e.arm.Value >= 1-1e-9) {
			hit = append(hit, e)
		}
	}
	if len(hit) > 0 && !bounded {
		return "not enough data", fmt.Sprintf("Zero observations in the %s arm do not bound this metric.", hit[0].name)
	}
	confidence = 1 - (1-confidence)/float64(max(len(hit), 1))
	adjusted := raw
	var descriptions []string
	for _, e := range hit {
		z := experimentZeroEventBound(e.arm.Subjects, confidence)
		if op == ">=" {
			adjusted -= z
		} else {
			adjusted += z
		}
		description := fmt.Sprintf("the %s arm has %d subjects with zero events, so its one-sided %.1f%% upper bound on the rate is %.1f%%", e.name, e.arm.Subjects, 50*(1+confidence), 100*z)
		if e.one {
			description = fmt.Sprintf("the %s arm has %d subjects with all 100%% observations, so its one-sided %.1f%% lower bound on the rate is %.1f%% below 100%%", e.name, e.arm.Subjects, 50*(1+confidence), 100*z)
		}
		descriptions = append(descriptions, description)
	}
	if !meets(adjusted) {
		return "not enough data", strings.Join(descriptions, "; ") + "; this does not establish " + what + "." + advice
	}
	return "bar met", "Conservative confidence bound meets " + what + "."
}
