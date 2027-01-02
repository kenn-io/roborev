package autofix

import (
	"fmt"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"
)

// Result contains the outcome of a fix operation.
type Result struct {
	CommitCreated bool
	NewCommitSHA  string
	NoChanges     bool
	OtherCommit   string
	AgentOutput   string
}

func OtherCommitMessage(sha string) string {
	return fmt.Sprintf("HEAD moved to %s during the run, but that commit wasn't counted as the fix.", gitrepo.ShortSHA(sha))
}

func (result *Result) Response(commandLabel, fixGuidelines string) string {
	includeReport := result.NoChanges || strings.TrimSpace(fixGuidelines) != ""
	status := "Fix applied"
	if includeReport {
		switch {
		case result.CommitCreated:
			status = "Changes applied"
		case result.NoChanges:
			status = "No changes applied"
		default:
			status = "No commit created"
		}
	}

	response := fmt.Sprintf("%s via %s", status, commandLabel)
	if result.CommitCreated {
		response += fmt.Sprintf(" (commit: %s)", gitrepo.ShortSHA(result.NewCommitSHA))
	}
	if result.OtherCommit != "" {
		response += "\n" + OtherCommitMessage(result.OtherCommit)
	}
	if includeReport {
		if report := strings.TrimSpace(result.AgentOutput); report != "" {
			response += "\n\nAgent report:\n" + report
		}
	}
	return response
}
