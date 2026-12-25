package prompt

import (
	"strings"

	"go.kenn.io/roborev/internal/autofix"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

// BuildGenericFixPrompt asks the agent to address analysis findings.
func BuildGenericFixPrompt(
	analysisOutput, minSeverity string,
	responses []storage.Response,
	kataDiscussion string,
	metadata config.FixCommitMetadata,
	fixGuidelines, reviewedRef string,
) string {
	toolAttempts, userComments, plans := SplitResponses(responses)
	var sb strings.Builder
	sb.WriteString("# Fix Request\n\n")
	if inst := config.SeverityInstruction(minSeverity); inst != "" {
		sb.WriteString(inst)
		sb.WriteString("\n")
	}
	sb.WriteString("An analysis was performed and produced the following findings:\n\n")
	sb.WriteString("## Analysis Findings\n\n")
	sb.WriteString(analysisOutput)
	sb.WriteString("\n\n")
	sb.WriteString(FormatPlans(plans))
	sb.WriteString(FormatToolAttempts(toolAttempts))
	sb.WriteString(FormatUserComments(userComments))
	sb.WriteString(FormatKataDiscussionSection(kataDiscussion))
	sb.WriteString("## Restoration History\n\n")
	sb.WriteString(autofix.RestorationHistoryGuidance)
	sb.WriteString("\n\n")
	sb.WriteString(autofix.FormatReviewedRef(reviewedRef))
	sb.WriteString("## Instructions\n\n")
	if strings.TrimSpace(fixGuidelines) == "" {
		sb.WriteString("Please apply the suggested changes from the analysis above. ")
		sb.WriteString("Make the necessary edits to address each finding. ")
	} else {
		sb.WriteString(autofix.GuidelinesEvaluationInstruction)
		sb.WriteString(" ")
	}
	sb.WriteString("Focus on the highest priority items first.\n\n")
	sb.WriteString("After making changes:\n")
	sb.WriteString("1. Verify the code still compiles/passes linting\n")
	sb.WriteString("2. Run any relevant tests to ensure nothing is broken\n")
	sb.WriteString("3. Create a git commit with a descriptive message summarizing the changes\n")
	sb.WriteString(config.NoChangesInstruction)
	sb.WriteString(autofix.FormatCommitMetadataInstructions(metadata))
	return autofix.AppendGuidelines(sb.String(), fixGuidelines)
}
