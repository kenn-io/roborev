package reviewplan

import (
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

const AgentTimeoutErrorPrefix = "agent timeout after"

func SessionCLIForAgent(a agent.Agent) string {
	if cli, ok := a.(interface{ SessionCLI() string }); ok {
		return cli.SessionCLI()
	}
	return ""
}

// MemberInstructionSuffix returns the trusted reviewer-instruction block to
// append to a panel member's review prompt. It returns "" for a non-member job,
// or when the member config is missing/unparseable or carries no instructions.
func MemberInstructionSuffix(job *storage.ReviewJob) string {
	if job.PanelRole != storage.PanelRoleMember || job.PanelMemberConfigJSON == "" {
		return ""
	}
	var m config.ResolvedMember
	if json.Unmarshal([]byte(job.PanelMemberConfigJSON), &m) != nil || m.Instructions == "" {
		return ""
	}
	return fmt.Sprintf(
		"\n\n## Additional reviewer instructions (panel: %s / member: %s)\n%s\n",
		job.PanelName, job.PanelMemberName, m.Instructions,
	)
}

// Keep the full list for reruns. Next is one past the selected entry, or
// one past the end of the list after switching to the legacy backup.
type FallbackProgress struct {
	Primary config.FallbackTarget `json:"primary"`
	Next    int                   `json:"next"`
}

func WorkflowForJob(jobType, reviewType string) string {
	// Compact jobs use the "fix" workflow settings.
	if jobType == storage.JobTypeCompact {
		return "fix"
	}
	return config.WorkflowForReviewType(reviewType)
}
