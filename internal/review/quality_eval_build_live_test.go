//go:build qualityeval

package review

import (
	"context"
	"fmt"
	"os"
	"os/exec"
)

var qualityBuiltProductHead, qualityBuiltHarnessHead string

func qualityBuildEvaluationBinary(ctx context.Context, export, productHead, harnessHead, destination string) error {
	ldflags := "-X=go.kenn.io/roborev/internal/review.qualityBuiltProductHead=" + productHead + " -X=go.kenn.io/roborev/internal/review.qualityBuiltHarnessHead=" + harnessHead
	cmd := exec.CommandContext(ctx, "go", "test", "-c", "-tags=qualityeval", "-mod=readonly", "-trimpath", "-o", destination, "-ldflags="+ldflags, "./internal/review")
	cmd.Dir = export
	cmd.Env = append(qualityOfflineEnv(os.Environ()), "GOTOOLCHAIN=local", "GOPROXY=off", "GOSUMDB=off")
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("compile evaluation child: %w: %s", err, output)
	}
	return nil
}
