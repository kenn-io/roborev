package storage

import (
	"context"
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExperimentComparisonExactPermutation(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		n int
		p float64
	}{{3, 0.1}, {4, 2.0 / 70}} {
		t.Run(string(rune('0'+tt.n)), func(t *testing.T) {
			d := make([]float64, tt.n)
			e := make([]float64, tt.n)
			for i := range e {
				e[i] = 1
			}
			got := compareExperimentSubjectsForTest(t, d, e)
			assert := assert.New(t)
			assert.InDelta(tt.p, got.PValue, 1e-12)
			assert.InDelta(1.0, got.Delta, 1e-12)
			assert.Equal([2]float64{1, 1}, got.Interval)
			assert.False(got.Approximate)
			if tt.n == 3 {
				assert.Equal(20, got.Permutations)
			} else {
				assert.Equal(70, got.Permutations)
			}
		})
	}
}

func TestExperimentComparisonDegenerate(t *testing.T) {
	t.Parallel()
	got := compareExperimentSubjectsForTest(t, []float64{2, 2, 2, 2}, []float64{2, 2, 2, 2})
	assert.InDelta(t, 0.0, got.Delta, 1e-12)
	assert.InDelta(t, 1.0, got.PValue, 1e-12)
	assert.Equal(t, [2]float64{0, 0}, got.Interval)
	assert.InDelta(t, 0.0, got.Threshold, 1e-12)
	got = compareExperimentSubjectsForTest(t, []float64{0, 1, 2, 3, 4, 5, 6, 7}, []float64{8, 9, 10, 11, 12, 13, 14, 15})
	assert.True(t, got.Approximate)
	assert.Equal(t, 4096, got.Permutations)
	assert.GreaterOrEqual(t, got.PValue, 1.0/4097)
}

func TestExperimentComparisonGates(t *testing.T) {
	t.Parallel()
	baseline := ExperimentMetricValue{Value: new(0.0), Subjects: 4, Units: 4, ExpectedUnits: 4, Complete: true}
	treatment := ExperimentMetricValue{Value: new(1.0), Subjects: 4, Units: 4, ExpectedUnits: 4, Complete: true}
	for _, tt := range []struct {
		name, metric    string
		integrity       bool
		n               int
		complete        bool
		p               float64
		lo, hi          float64
		want, direction string
	}{
		{"detected lower better", "cost_per_review", true, 4, true, .03, -2, -1, "better", "better"},
		{"detected higher worse", "job_failure_rate", true, 4, true, .03, 1, 2, "worse", "worse"},
		{"descriptive count", "findings_high_per_review", true, 4, true, .03, 1, 2, "higher", "higher"},
		{"partial findings", "findings_high_per_review", true, 4, false, .03, 1, 2, "higher", "higher"},
		{"partial verdict integrity", "fail_verdict_rate", false, 4, false, .03, 1, 2, "not enough data", "higher"},
		{"partial findings small n", "findings_high_per_review", true, 3, false, .03, 1, 2, "not enough data", "higher"},
		{"p gate", "cost_per_review", true, 4, true, .1, 1, 2, "no detectable difference", "no detectable difference"},
		{"interval gate", "cost_per_review", true, 4, true, .03, -1, 2, "no detectable difference", "no detectable difference"},
		{"small n", "cost_per_review", true, 3, true, .03, 1, 2, "not enough data", "worse"},
		{"coverage", "cost_per_review", true, 4, false, .03, 1, 2, "not enough data", "worse"},
		{"integrity", "cost_per_review", false, 4, true, .03, 1, 2, "not enough data", "worse"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := ExperimentMetricComparison{Metric: tt.metric, Default: baseline, Experiment: treatment}
			m.Experiment.Subjects = tt.n
			m.Experiment.Complete = tt.complete
			reason := experimentDataReason(m, 4, tt.integrity, "integrity")
			if tt.want == "not enough data" {
				assert.NotEmpty(t, reason)
			} else {
				assert.Empty(t, reason)
			}
			assert.Equal(t, tt.direction, experimentDirection(tt.metric, experimentInference{PValue: tt.p, Interval: [2]float64{tt.lo, tt.hi}}))
		})
	}
}

func FuzzExperimentComparison(f *testing.F) {
	f.Add([]byte{0, 0, 0, 3, 3, 3}, uint8(3))
	f.Add([]byte{2, 2, 2, 2, 2, 2, 2, 2}, uint8(4))
	f.Fuzz(func(t *testing.T, b []byte, cut uint8) {
		if len(b) < 4 {
			t.Skip()
		}
		if len(b) > 16 {
			b = b[:16]
		}
		n := 2 + int(cut)%(len(b)-3)
		d := make([]float64, n)
		e := make([]float64, len(b)-n)
		for i, v := range b {
			value := float64(int(v)-128) / 8
			if i < n {
				d[i] = value
			} else {
				e[i-n] = value
			}
		}
		got := compareExperimentSubjectsForTest(t, d, e)
		require.False(t, math.IsNaN(got.PValue))
		assert.GreaterOrEqual(t, got.PValue, 0.0)
		assert.LessOrEqual(t, got.PValue, 1.0)
		slices.Reverse(d)
		slices.Reverse(e)
		assert.Equal(t, got, compareExperimentSubjectsForTest(t, d, e))
		swapped := compareExperimentSubjectsForTest(t, e, d)
		assert.InDelta(t, -got.Delta, swapped.Delta, 1e-10)
		assert.InDelta(t, got.PValue, swapped.PValue, 1e-10)
		for i := range d {
			d[i] *= 2
		}
		for i := range e {
			e[i] *= 2
		}
		scaled := compareExperimentSubjectsForTest(t, d, e)
		assert.InDelta(t, got.Delta*2, scaled.Delta, 1e-10)
		assert.InDelta(t, got.Threshold*2, scaled.Threshold, 1e-10)
		assert.InDelta(t, got.Interval[0]*2, scaled.Interval[0], 1e-10)
		assert.InDelta(t, got.Interval[1]*2, scaled.Interval[1], 1e-10)
		assert.InDelta(t, got.PValue, scaled.PValue, 1e-10)
	})
}

// Identical arm RNG streams incorrectly cancel sampling variation in shifted
// distributions, yielding [1,1] here despite substantial subject variation.
func TestExperimentComparisonIndependentBootstrap(t *testing.T) {
	t.Parallel()
	got := compareExperimentSubjectsForTest(t, []float64{0, 1, 2, 3}, []float64{1, 2, 3, 4})
	assert.Less(t, got.Interval[0], 0.0)
	assert.Greater(t, got.Interval[1], 1.0)
}

func compareExperimentSubjectsForTest(t *testing.T, defaults, experimental []float64) experimentInference {
	t.Helper()
	result, err := compareExperimentSubjects(t.Context(), defaults, experimental)
	require.NoError(t, err)
	return result
}

func TestExperimentComparisonCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := compareExperimentSubjects(ctx, []float64{1}, []float64{2})
	require.ErrorIs(t, err, context.Canceled)
}

func TestExperimentComparisonConstantUnequalArms(t *testing.T) {
	t.Parallel()
	got := compareExperimentSubjectsForTest(t, []float64{1, 1, 1, 1}, []float64{1, 1, 1, 1, 1, 1})
	assert := assert.New(t)
	assert.Zero(got.Delta)
	assert.Equal([2]float64{0, 0}, got.Interval)
	assert.Zero(got.Threshold)
	assert.InDelta(1.0, got.PValue, 1e-12)
}

func TestExperimentComparisonZeroDifferenceTies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		d, e []float64
	}{
		{"integers", []float64{1, 1, 1, 5, 5, 5}, []float64{2, 2, 2, 4, 4, 4}},
		{"decimals", []float64{0.1, 0.1, 0.5, 0.5}, []float64{0.2, 0.2, 0.4, 0.4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := compareExperimentSubjectsForTest(t, tc.d, tc.e)
			assert.InDelta(t, 0.0, got.Delta, 1e-12)
			assert.InDelta(t, 1.0, got.PValue, 1e-12)
		})
	}
}

func TestExperimentAllocationExtremeRatio(t *testing.T) {
	t.Parallel()
	got := experimentAllocation(0, 1, new(1e-310))
	assert.Nil(t, got.ChiSquare)
	assert.Nil(t, got.PValue)
}

// Arm bootstrap bounds come from the same resamples as the delta interval, so
// an all-zero experiment arm mirrors the default arm's quantiles exactly and
// raising experiment observations (or lowering default ones) can only move the
// delta interval up. The tolerance covers separate float interpolation.
func TestExperimentComparisonArmBoundsOrdering(t *testing.T) {
	t.Parallel()
	defaults := []float64{.1, .1, .1, .1, .1, .5, .5, .5, .5, .5}
	zero := compareExperimentSubjectsForTest(t, defaults, cliffArm(10, 0))
	assert.Equal(t, [2]float64{0, 0}, zero.ExperimentBounds)
	assert.InDelta(t, -zero.DefaultBounds[0], zero.Interval[1], 1e-12)
	assert.InDelta(t, -zero.DefaultBounds[1], zero.Interval[0], 1e-12)
	assert.Less(t, zero.DefaultBounds[0], .3)
	assert.Greater(t, zero.DefaultBounds[1], .3)
	previous := zero
	for _, experimental := range [][]float64{cliffArm(10, 0, .04), cliffArm(10, 0, .5), cliffArm(10, .1, .9)} {
		got := compareExperimentSubjectsForTest(t, defaults, experimental)
		assert.GreaterOrEqual(t, got.Interval[0], previous.Interval[0]-1e-12)
		assert.GreaterOrEqual(t, got.Interval[1], previous.Interval[1]-1e-12)
		assert.GreaterOrEqual(t, got.ExperimentBounds[0], previous.ExperimentBounds[0]-1e-12)
		assert.GreaterOrEqual(t, got.ExperimentBounds[1], previous.ExperimentBounds[1]-1e-12)
		previous = got
	}
	experimental := cliffArm(10, 0, .5)
	base := compareExperimentSubjectsForTest(t, defaults, experimental)
	lowered := compareExperimentSubjectsForTest(t, []float64{.05, .05, .05, .05, .05, .4, .4, .4, .4, .4}, experimental)
	assert.GreaterOrEqual(t, lowered.Interval[0], base.Interval[0]-1e-12)
	assert.GreaterOrEqual(t, lowered.Interval[1], base.Interval[1]-1e-12)
}
