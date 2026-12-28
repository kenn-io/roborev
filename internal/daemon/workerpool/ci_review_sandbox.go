package workerpool

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/cicheck"
	"go.kenn.io/roborev/internal/sandbox"
	"go.kenn.io/roborev/internal/storage"
)

// errCIReviewSandboxAgent reports an agent the sandbox cannot confine. Retrying
// the same agent cannot help, and it must never run unconfined instead.
var errCIReviewSandboxAgent = errors.New("ci.sandbox_reviews runs only Codex")

// ciReviewSandbox is the disposable directory tree behind one sandboxed CI review.
type ciReviewSandbox struct {
	root    string // holds the agent's writable directories and its clone
	repo    string // the clone the agent reads
	objects string // the shared object store the clone borrows
}

// sandboxesCIReview reports whether the job's agent must run in the sandbox.
// Fix jobs edit code for the user, so the CI review setting does not cover them.
func sandboxesCIReview(job *storage.ReviewJob, cfg *config.Config, ciPanel bool) bool {
	return cfg != nil && cfg.CI.SandboxReviews && !job.IsFixJob() && (ciPanel || job.IsCIReview())
}

// newCIReviewSandbox clones the exact checkout, because a linked worktree
// needs the shared repository's Git directory, whose config can hold credentials.
// The checkout owns everything created here, so its cleanup and startup
// recovery remove it.
func newCIReviewSandbox(ctx context.Context, job *storage.ReviewJob, checkout string) (*ciReviewSandbox, error) {
	root, err := os.MkdirTemp(checkout, "roborev-ci-review-*")
	if err != nil {
		return nil, fmt.Errorf("create review sandbox: %w", err)
	}
	repo, objects, err := cloneCICheckRepo(ctx, job.RepoPath, checkout, filepath.Join(root, "source"))
	if err != nil {
		return nil, err
	}
	return &ciReviewSandbox{root: root, repo: repo, objects: objects}, nil
}

// sandboxCIReviewAgent confines a to the job's sandbox. The clone is a read
// grant outside the writable work directory, so the review cannot change it.
func (wp *WorkerPool) sandboxCIReviewAgent(ctx context.Context, job *storage.ReviewJob, a agent.Agent, s *ciReviewSandbox) (agent.Agent, error) {
	codex, ok := a.(*agent.CodexAgent)
	if !ok {
		return nil, fmt.Errorf("%w, not %s", errCIReviewSandboxAgent, a.Name())
	}
	command, codexPath, err := cicheck.ResolveCICheckCodex(ctx, "/", codex.Command)
	if err != nil {
		return nil, err
	}
	miseRoots, miseBins, miseData := ciCheckMisePaths(ctx, log.Writer())
	readPaths := append([]string{codexPath, s.objects, s.repo}, miseRoots...)
	if err := validateCICheckReadPaths(readPaths); err != nil {
		return nil, err
	}
	workDir := filepath.Join(s.root, "work")
	env, err := ciSandboxEnv(s.root, workDir, filepath.Join(workDir, "tmp"), miseBins, miseData)
	if err != nil {
		return nil, err
	}
	sandboxed := codex.WithSandbox(wp.ciCheckSandbox(job, sandbox.Job{
		WorkDir: workDir, ReadPaths: readPaths, Env: env, MemoryMax: ciSandboxMemoryMax,
	}))
	sandboxed.Command = command
	return sandboxed, nil
}
