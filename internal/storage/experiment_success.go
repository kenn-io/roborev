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
	if experimentSuccessDataAvailable(primary) {
		minimum, _ := config.ParseExperimentMinEffect(bar.MinEffect)
		var ok bool
		threshold, ok = experimentSuccessThreshold(minimum, primary.Default.Value)
		if !ok && missing == "" {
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
		raw := m.Interval.High
		if guard.Operator == ">=" {
			raw = m.Interval.Low
		}
		meets := func(endpoint float64) bool {
			return (guard.Operator == "<=" && endpoint <= bound) || (guard.Operator == ">=" && endpoint >= bound)
		}
		g.State, g.Reason = "bar met", "Conservative confidence bound meets the guard."
		if !meets(raw) {
			g.State, g.Reason = "bar not met", "Conservative confidence bound does not meet the guard."
			guardsMet = false
			continue
		}
		bounded := guard.Metric == "job_failure_rate" || guard.Metric == "off_plan_rate" || guard.Metric == "fail_verdict_rate"
		type edge struct {
			name string
			arm  ExperimentMetricValue
			one  bool
		}
		edges := []edge{{"experiment", m.Experiment, false}, {"default", m.Default, true}}
		if guard.Operator == ">=" {
			edges = []edge{{"default", m.Default, false}, {"experiment", m.Experiment, true}}
		}
		var hit []edge
		for _, e := range edges {
			if (!e.one && *e.arm.Value == 0) || (e.one && bounded && *e.arm.Value >= 1-1e-9) {
				hit = append(hit, e)
			}
		}
		if len(hit) > 0 {
			if !bounded {
				g.State, g.Reason = "not enough data", fmt.Sprintf("Zero observations in the %s arm do not bound this metric.", hit[0].name)
				unavailable = true
				continue
			}
			confidence := 1 - (1-r.Method.Confidence)/float64(len(hit))
			adjusted := raw
			var descriptions []string
			for _, e := range hit {
				z := experimentZeroEventBound(e.arm.Subjects, confidence)
				if guard.Operator == ">=" {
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
				g.State = "not enough data"
				g.Reason = strings.Join(descriptions, "; ") + "; this does not establish the guard."
				if (guard.Operator == "<=" && bound <= 0) || (guard.Operator == ">=" && bound >= 0) {
					g.Reason += " A guard that allows no adverse change clears on an all-zero or all-100% arm only when the favorable difference exceeds that bound; declare a positive tolerance, or rely on the implicit reliability gate for job failures and off-plan execution."
				} else {
					g.Reason += " Collect more subjects or declare a wider tolerance."
				}
				unavailable = true
			}
		}
	}
	for _, name := range []string{"job_failure_rate", "off_plan_rate"} {
		if experimentSuccessDataAvailable(metrics[name]) && metrics[name].State == "worse" {
			result.State, result.Reason = "bar not met", "A statistically detectable increase in job failure or off-plan execution gates success."
			return result
		}
	}
	if !guardsMet && (missing != "" || unavailable) {
		result.State, result.Reason = "bar not met", ExperimentSuccessGuardsFailedReason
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
	// A zero minimum still requires a detected improvement in the declared
	// direction; a positive bootstrap interval alone cannot establish it.
	orientedLow := primary.Interval.Low
	if bar.Direction == "lower" {
		orientedLow = -primary.Interval.High
	}
	result.State = "bar not met"
	switch {
	case *primary.PValue > .05 || orientedLow <= 0:
		result.Reason = "The primary metric has no statistically detectable improvement in the declared direction."
	case orientedLow < threshold:
		result.Reason = "The primary confidence bound does not establish the minimum improvement."
	case !guardsMet:
		result.Reason = ExperimentSuccessGuardsFailedReason
	default:
		result.State, result.Reason = "bar met", "Detected improvement meets the minimum confidence bound and every guard."
	}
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
