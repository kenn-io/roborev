package prompt

import (
	"strings"

	"go.kenn.io/roborev/internal/autofix"
	"go.kenn.io/roborev/internal/config"
)

// BuildFixCommit asks the agent to commit pending changes from a fix.
func BuildFixCommit(metadata config.FixCommitMetadata, fixGuidelines, scope string) string {
	var sb strings.Builder
	sb.WriteString("# Commit Request\n\n")
	sb.WriteString("There are uncommitted changes from a previous fix operation.\n\n")
	sb.WriteString(scope)
	sb.WriteString("## Instructions\n\n")
	if strings.TrimSpace(fixGuidelines) != "" {
		sb.WriteString("Check the pending changes against the autofix guidelines and revise them if needed before committing.\n")
	}
	sb.WriteString("1. Review the current uncommitted changes using `git status` and `git diff`\n")
	sb.WriteString("2. Stage the appropriate files\n")
	sb.WriteString("3. Create a git commit with a descriptive message\n\n")
	sb.WriteString("The commit message should:\n")
	sb.WriteString("- Summarize what was changed and why\n")
	sb.WriteString("- Be concise but informative\n")
	sb.WriteString(autofix.FormatCommitMetadataInstructions(metadata))
	return autofix.AppendGuidelines(sb.String(), fixGuidelines)
}
