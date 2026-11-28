package storage

import (
	"fmt"
	"math"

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

// experimentEndpointState owns conservative endpoint selection and the
// dominance floors for every bar that trusts a bootstrap interval. The
// operator "<=" relies on the interval's High endpoint and ">=" on its Low
// endpoint. The result is "bar not met" when the raw endpoint misses bound,
// "not enough data" when it meets bound but a floor does not, and "bar met"
// otherwise. A bounded rate is never judged more favorably than the same
// cohort with an arm replaced by an all-zero (or all-100%) arm; see
// experimentWorstFloor. what names the claim in the reason, and advice
// follows a floor shortfall.
func experimentEndpointState(metric string, m ExperimentMetricComparison, op string, bound, confidence float64, what, advice string) (string, string) {
	// Orient so that a larger value is always less favorable. The "zero" arm
	// is the one whose all-zero observations favor the bar: the experiment arm
	// for "<=", the default arm for ">=".
	sign, raw := 1.0, m.Interval.High
	zero, one := experimentEdgeArm{"experiment", m.Experiment}, experimentEdgeArm{"default", m.Default}
	if op == ">=" {
		sign, raw, zero, one = -1, m.Interval.Low, one, zero
	}
	if sign*raw > sign*bound {
		return "bar not met", "Conservative confidence bound does not meet " + what + "."
	}
	if metric != "job_failure_rate" && metric != "off_plan_rate" && metric != "fail_verdict_rate" {
		if *zero.Value == 0 {
			return "not enough data", fmt.Sprintf("Zero observations in the %s arm do not bound this metric.", zero.name)
		}
		return "bar met", "Conservative confidence bound meets " + what + "."
	}
	if floor := experimentWorstFloor(sign*raw, confidence, zero, one); floor.value > sign*bound {
		return "not enough data", floor.description + "; this does not establish " + what + "." + advice
	}
	return "bar met", "Conservative confidence bound meets " + what + "."
}

type experimentEdgeArm struct {
	name string
	ExperimentMetricValue
}

type experimentFloor struct {
	value       float64
	description string
}

// experimentWorstFloor returns the least favorable oriented endpoint of a
// bounded-rate bar among its dominance floors. Each floor is the endpoint the
// same cohort would get with an arm replaced by an all-zero or all-100% arm,
// plus the exact zero-event bound for that replacement, so an arm one
// observation away from degenerate is never held to less than the degenerate
// arm. Replacing one arm keeps the other arm's own bootstrap noise; replacing
// both is the constant -1 plus both split bounds. Each floor is nondecreasing
// as the zero arm's observations rise or the one arm's fall, because the
// bootstrap streams are value-independent, so the result is an ordering rule,
// not a coverage guarantee. An arm that is already degenerate reuses the raw
// endpoint, which also serves reports without arm quantiles. A non-degenerate
// arm without quantiles skips that floor. The 1e-9 all-100% tolerance, which
// absorbs float error in an all-one mean, applies only without quantiles:
// producer reports use the arm's real quantiles, so a mean just inside the
// tolerance is a near-degenerate arm, not an exact one. confidence is the report's
// two-sided level, so experimentZeroEventBound yields one-sided 97.5% for one
// replaced arm and 98.75% each for both.
func experimentWorstFloor(raw, confidence float64, zero, one experimentEdgeArm) experimentFloor {
	split := 1 - (1-confidence)/2
	zeroBound, oneBound := experimentZeroEventBound(zero.Subjects, confidence), experimentZeroEventBound(one.Subjects, confidence)
	splitZero, splitOne := experimentZeroEventBound(zero.Subjects, split), experimentZeroEventBound(one.Subjects, split)
	floors := []experimentFloor{{-1 + splitZero + splitOne, zero.describe(false, split, splitZero) + "; " + one.describe(true, split, splitOne)}}
	switch {
	case *zero.Value == 0:
		floors = append(floors, experimentFloor{raw + zeroBound, zero.describe(false, confidence, zeroBound)})
	case one.bootstrap != nil:
		floors = append(floors, experimentFloor{-one.bootstrap[0] + zeroBound, zero.describe(false, confidence, zeroBound)})
	}
	switch {
	case zero.bootstrap != nil:
		floors = append(floors, experimentFloor{zero.bootstrap[1] - 1 + oneBound, one.describe(true, confidence, oneBound)})
	case *one.Value >= 1-1e-9:
		floors = append(floors, experimentFloor{raw + oneBound, one.describe(true, confidence, oneBound)})
	}
	worst := floors[0]
	for _, f := range floors[1:] {
		if f.value > worst.value {
			worst = f
		}
	}
	return worst
}

// describe states what an arm's floor assumes: an exactly degenerate arm
// reports its zero-event or all-100% observations, and any other arm reports
// that it is held to the degenerate arm's bound. A held arm's distance from
// its edge uses two significant digits so a small positive mean never reads
// as zero events or all 100%. confidence is the two-sided level whose
// one-sided half bound applies.
func (a experimentEdgeArm) describe(hundred bool, confidence, bound float64) string {
	level := 50 * (1 + confidence)
	switch {
	case !hundred && *a.Value == 0:
		return fmt.Sprintf("the %s arm has %d subjects with zero events, so its one-sided %.1f%% upper bound on the rate is %.1f%%", a.name, a.Subjects, level, 100*bound)
	case !hundred:
		return fmt.Sprintf("the %s arm's observed mean of %.2g%% is judged no more favorably than an all-zero arm of %d subjects, whose one-sided %.1f%% upper bound on the rate is %.1f%%", a.name, 100**a.Value, a.Subjects, level, 100*bound)
	case *a.Value >= 1-1e-9:
		return fmt.Sprintf("the %s arm has %d subjects with all 100%% observations, so its one-sided %.1f%% lower bound on the rate is %.1f%% below 100%%", a.name, a.Subjects, level, 100*bound)
	}
	return fmt.Sprintf("the %s arm's observed mean, %.2g%% below 100%%, is judged no more favorably than an all-100%% arm of %d subjects, whose one-sided %.1f%% lower bound on the rate is %.1f%% below 100%%", a.name, 100*(1-*a.Value), a.Subjects, level, 100*bound)
}
