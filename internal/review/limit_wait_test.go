package review

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/storage"
)

func TestLimitWaitLabel(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	future := now.Add(3 * time.Hour)
	tomorrow := now.Add(24 * time.Hour)
	job := storage.ReviewJob{Status: storage.JobStatusQueued, Agent: "claude-code", Error: "quota: exhausted", RetryNotBefore: &future}
	assert.Equal(t, "waiting: claude quota until 3:00 PM", LimitWaitLabel(job, now))
	job.RetryNotBefore = &tomorrow
	assert.Equal(t, "waiting: claude quota until Dec 2 12:00 PM", LimitWaitLabel(job, now))
	assert.Empty(t, LimitWaitLabel(job, tomorrow))
	for _, message := range []string{"", "quota:missing space", "outage: limit", "unknown"} {
		job.Error = message
		assert.Empty(t, LimitWaitLabel(job, now))
	}
	job.Error = "quota: exhausted"
	job.Status = storage.JobStatusRunning
	assert.Empty(t, LimitWaitLabel(job, now))
}
