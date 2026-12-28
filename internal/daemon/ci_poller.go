package daemon

import (
	"context"

	"go.kenn.io/roborev/internal/daemon/reviewplan"
)

func loadCIRepoConfig(repoPath string) (reviewplan.CiRepoConfigSource, error) {
	return reviewplan.LoadCIRepoConfigContext(context.Background(), repoPath)
}
