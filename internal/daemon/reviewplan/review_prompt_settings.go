package reviewplan

import (
	"go.kenn.io/roborev/internal/daemonapi"
)

// The existing member-settings column travels with jobs through sync and rerun.
// Execution keeps the original choice after a within-job backup-agent failover.
type SuppliedReviewSnapshot struct {
	daemonapi.SuppliedReviewSettings
	Execution ExperimentJobPlan `json:"execution"`
}
