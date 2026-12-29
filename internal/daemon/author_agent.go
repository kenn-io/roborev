package daemon

import (
	"log"
	"slices"
	"strings"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/provenance"
	"go.kenn.io/roborev/internal/storage"
)

// selectReviewAgent reports whether the backup took first place so the caller
// can keep each agent paired with its configured model.
func selectReviewAgent(in singleAgentInputs, jobType string, resolution agent.WorkflowConfig) (agent.Agent, bool, error) {
	preferred, backup := resolution.PreferredAgent, resolution.BackupAgent
	if backup != "" && !resolution.AgentMatches(preferred, backup) &&
		preferReviewBackup(in, jobType, agent.CanonicalName(preferred), agent.CanonicalName(backup)) {
		if other, err := agent.GetAvailableExactWithConfigFromConfig(in.repoCfg, backup, in.cfg); err == nil {
			return other, true, nil
		}
	}
	selected, err := agent.GetPreferredOrBackupWithConfigFromConfig(in.repoCfg, preferred, in.cfg, backup)
	return selected, false, err
}

func preferReviewBackup(in singleAgentInputs, jobType, preferred, backup string) bool {
	if !config.ResolveReviewAvoidAuthorAgentFromConfig(in.repoCfg, in.cfg) ||
		(jobType != storage.JobTypeReview && jobType != storage.JobTypeRange) ||
		in.req.Source == storage.JobSourceCI || in.req.Source == storage.JobSourceCIBranch ||
		in.experiment != nil || strings.TrimSpace(in.req.Agent) != "" ||
		in.requestedModel != "" || in.descriptor.RequestedProvider != "" {
		return false
	}

	commits := []string{in.descriptor.GitRef}
	if jobType == storage.JobTypeRange {
		var err error
		commits, err = in.metadata.RangeCommits(in.descriptor.GitRef)
		if err != nil {
			log.Printf("review_avoid_author_agent: list commits: %v", err)
			return false
		}
	}
	wrote := false
	for _, sha := range commits {
		info, err := in.metadata.CommitInfo(sha)
		if err != nil {
			log.Printf("review_avoid_author_agent: read commit: %v", err)
			return false
		}
		authors := provenance.AuthorAgents(info.Body)
		if slices.Contains(authors, backup) {
			return false
		}
		wrote = wrote || slices.Contains(authors, preferred)
	}
	return wrote
}
