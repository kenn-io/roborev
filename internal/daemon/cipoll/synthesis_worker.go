package cipoll

import (
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/storage"
)

func synthesisExperimentConfig(snapshot string) (string, error) {
	c, err := reviewplan.SynthesisConfig(&storage.ReviewJob{JobType: storage.JobTypeSynthesis, PanelMemberConfigJSON: snapshot})
	if err != nil {
		return "", err
	}
	if c.Check != nil {
		c.Check.PullRequest = ""
	}
	return c.Encode()
}
