package jobtest

import (
	"go.kenn.io/roborev/internal/daemonapi"
)

// CiEvent builds a review.completed/failed Event for a synthesis or member job.
func CiEvent(jobID int64, eventType string) daemonapi.Event {
	return daemonapi.Event{Type: eventType, JobID: jobID}
}
