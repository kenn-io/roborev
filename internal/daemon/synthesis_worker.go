package daemon

import (
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/storage"
)

func restoreSynthesisExperimentConfig(frozen, snapshot string) (string, error) {
	c, err := reviewplan.SynthesisConfig(&storage.ReviewJob{JobType: storage.JobTypeSynthesis, PanelMemberConfigJSON: frozen})
	if err != nil {
		return "", err
	}
	job, err := reviewplan.SynthesisConfig(&storage.ReviewJob{JobType: storage.JobTypeSynthesis, PanelMemberConfigJSON: snapshot})
	if err != nil {
		return "", err
	}
	if c.Check != nil {
		c.Check.PullRequest = ""
		if job.Check != nil {
			c.Check.PullRequest = job.Check.PullRequest
		}
	}
	return c.Encode()
}
