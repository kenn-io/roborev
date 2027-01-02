package cipoll

import (
	"go.kenn.io/roborev/internal/storage"
)

// IsRerunnableStatus reports whether a job in this status may be rerun. It
// mirrors EnqueueRerunJob's terminal-state guard so panel synthesis reruns
// reject queued/running jobs the same way single-job reruns do.
func IsRerunnableStatus(status storage.JobStatus) bool {
	switch status {
	case storage.JobStatusDone, storage.JobStatusFailed,
		storage.JobStatusCanceled, storage.JobStatusSkipped:
		return true
	default:
		return false
	}
}
