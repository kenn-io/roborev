package reviewplan

import (
	"go.kenn.io/roborev/internal/daemonapi"
)

// The existing member-settings column travels with jobs through sync and rerun.
// Execution keeps the original choice after a within-job backup-agent failover.
type SuppliedReviewSnapshot struct {
	daemonapi.SuppliedReviewSettings
	Execution ExperimentJobPlan `json:"execution"`
	// Instructions use the key MemberInstructionSuffix reads for every panel.
	Instructions string `json:"instructions,omitempty"`
	// BuiltPrompt marks a prompt roborev built, which it may split by file.
	BuiltPrompt bool `json:"built_prompt,omitzero"`
}
