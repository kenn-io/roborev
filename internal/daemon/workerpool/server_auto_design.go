package workerpool

import (
	"sync/atomic"

	"go.kenn.io/roborev/internal/storage"
)

// AutoDesignMetrics carries per-outcome counters for the auto-design router.
// Counters use atomics so producers (enqueue handler, CI poller, worker)
// don't contend on a mutex. Process-global because every producer needs to
// reach it without plumbing a reference through every code path.
type AutoDesignMetrics struct {
	TriggeredHeuristic  atomic.Int64
	SkippedHeuristic    atomic.Int64
	TriggeredClassifier atomic.Int64
	SkippedClassifier   atomic.Int64
	ClassifierFailed    atomic.Int64
}

// DesignMetrics is the process-global instance.
var DesignMetrics = &AutoDesignMetrics{}

const LocalAutoDesignReviewReasoning = "thorough"

// RecordHeuristic bumps either TriggeredHeuristic or SkippedHeuristic.
func (m *AutoDesignMetrics) RecordHeuristic(run bool) {
	if run {
		m.TriggeredHeuristic.Add(1)
		return
	}
	m.SkippedHeuristic.Add(1)
}

// RecordClassifier bumps a classifier counter. failed=true wins over run.
func (m *AutoDesignMetrics) RecordClassifier(run, failed bool) {
	if failed {
		m.ClassifierFailed.Add(1)
		return
	}
	if run {
		m.TriggeredClassifier.Add(1)
		return
	}
	m.SkippedClassifier.Add(1)
}

// Snapshot returns a copy of the current counter values.
func (m *AutoDesignMetrics) Snapshot() storage.AutoDesignStatus {
	return storage.AutoDesignStatus{
		TriggeredHeuristic:  m.TriggeredHeuristic.Load(),
		SkippedHeuristic:    m.SkippedHeuristic.Load(),
		TriggeredClassifier: m.TriggeredClassifier.Load(),
		SkippedClassifier:   m.SkippedClassifier.Load(),
		ClassifierFailed:    m.ClassifierFailed.Load(),
	}
}
