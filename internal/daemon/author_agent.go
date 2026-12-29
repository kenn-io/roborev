package daemon

import (
	"fmt"
	"log"
	"slices"
	"strings"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/provenance"
	"go.kenn.io/roborev/internal/storage"
)

const bothAuthorsReason = "backup agent %s also wrote these commits"

// authorChoice records how review_avoid_author_agent affected a review.
type authorChoice struct {
	Agents           []string // Agents that wrote the commits; nil when the setting does not apply
	SelfReviewReason string   // Why one of Agents reviews its own commits
	Swapped          bool     // The backup agent reviews and the review agent backs it up
}

// selectReviewAgent picks the review agent, or its backup when the review agent
// is unavailable. With review_avoid_author_agent, the backup also goes first
// when the review agent wrote the commits and the backup did not.
func selectReviewAgent(
	authors []string, resolution agent.WorkflowConfig,
) (agent.Agent, authorChoice, error) {
	choice := authorChoice{Agents: authors}
	preferred, backup := resolution.PreferredAgent, strings.TrimSpace(resolution.BackupAgent)
	wrote := func(name string) bool {
		return slices.Contains(choice.Agents, agent.CanonicalName(name))
	}

	reason := fmt.Sprintf("review agent %s is unavailable", preferred)
	if wrote(preferred) {
		switch {
		case backup == "" || resolution.AgentMatches(preferred, backup):
			reason = "no other agent is configured as the review backup"
		case wrote(backup):
			reason = fmt.Sprintf(bothAuthorsReason, backup)
		default:
			other, err := agent.GetAvailableExactWithConfigFromConfig(resolution.RepoConfig, backup, resolution.GlobalConfig)
			if err == nil {
				choice.Swapped = true
				return other, choice, nil
			}
			reason = err.Error()
		}
	}

	selected, err := agent.GetPreferredOrBackupWithConfigFromConfig(
		resolution.RepoConfig, preferred, resolution.GlobalConfig, backup,
	)
	if err == nil && wrote(selected.Name()) {
		choice.SelfReviewReason = reason
	}
	return selected, choice, err
}

// authorAgents returns the agents credited in the trailers of the commits under
// review. It returns nil when review_avoid_author_agent is off or the request
// or an experiment already decides which agent, model, or provider to use.
func authorAgents(in singleAgentInputs) []string {
	if !config.ResolveReviewAvoidAuthorAgentFromConfig(in.repoCfg, in.cfg) ||
		in.req.Source == storage.JobSourceCI || in.req.Source == storage.JobSourceCIBranch ||
		in.experiment != nil || (in.descriptor.Prompt != "" && in.req.ReviewPrompt == "") ||
		strings.TrimSpace(in.req.Agent) != "" || in.requestedModel != "" ||
		strings.TrimSpace(in.req.Provider) != "" {
		return nil
	}

	var commits []string
	switch classifyTarget("", in.descriptor.GitRef) {
	case kindDirty:
		return nil
	case kindRange:
		var err error
		if commits, err = in.metadata.RangeCommits(in.descriptor.GitRef); err != nil {
			log.Printf("review_avoid_author_agent: list commits: %v", err)
			return nil
		}
	default:
		commits = []string{in.descriptor.GitRef}
	}

	var agents []string
	for _, sha := range commits {
		info, err := in.metadata.CommitInfo(sha)
		if err != nil {
			log.Printf("review_avoid_author_agent: read commit: %v", err)
			continue
		}
		agents = append(agents, provenance.AuthorAgents(info.Body)...)
	}
	slices.Sort(agents)
	return slices.Compact(agents)
}
