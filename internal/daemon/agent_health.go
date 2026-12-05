package daemon

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
)

// reviewAgentHealth reports whether this daemon can run the review agents
// that the global config selects for post-commit and manual reviews. Enqueue
// rejects a review whose agents cannot run, and a post-commit hook has no
// terminal to report that on, so the daemon reports it here instead. Repo
// configs can select other agents; `roborev doctor` checks those per repo.
// It also reports whether a manual review alone can run.
func reviewAgentHealth(ctx context.Context, cfg *config.Config) (storage.ComponentHealth, bool) {
	problems, manual := reviewAgentProblems(ctx, cfg)
	if len(problems) == 0 {
		return storage.ComponentHealth{Name: "agents", Healthy: true}, true
	}
	return storage.ComponentHealth{
		Name:    "agents",
		Healthy: false,
		Message: fmt.Sprintf("%s (daemon PATH=%s)", strings.Join(problems, "; "), os.Getenv("PATH")),
	}, len(manual) == 0
}

// agentHealthCache serves the agents health component without running the
// check inside a health request. The check can run an agent executable to
// identify it, and that can hang, while roborev status stops waiting for
// health after two seconds. At most one background check runs at a time. A
// request returns the last result, or a pending observation before the first
// one exists, and starts a refresh. Stopping the cache cancels its context and
// waits for the running check, so no check outlives the daemon.
type agentHealthCache struct {
	ctx    context.Context //nolint:containedctx // cache lifetime; Stop cancels it and waits for the check
	cancel context.CancelFunc
	// run performs one check; it is a field so tests can control it.
	run func(ctx context.Context, cfg *config.Config) (storage.ComponentHealth, bool)
	// onFirst, when set, receives the first completed result.
	onFirst func(storage.ComponentHealth)
	// repos, when set, lists the watched checkouts. A manual review can only
	// target one of them, so its availability follows the config each one
	// selects, whatever the global agent can run.
	repos func() []storage.Repo

	mu              sync.Mutex
	latest          storage.ComponentHealth
	manualAvailable bool
	checked         bool
	refreshing      bool
	wg              sync.WaitGroup
}

func newAgentHealthCache() *agentHealthCache {
	ctx, cancel := context.WithCancel(context.Background())
	return &agentHealthCache{ctx: ctx, cancel: cancel, run: reviewAgentHealth}
}

// refreshLocked starts a background check unless one is running or the cache is
// stopped. The caller holds c.mu.
func (c *agentHealthCache) refreshLocked(cfg *config.Config) {
	if c.refreshing || c.ctx.Err() != nil {
		return
	}
	c.refreshing = true
	c.wg.Go(func() {
		health, manualAvailable := c.run(c.ctx, cfg)
		if c.repos != nil {
			if repos := c.repos(); len(repos) > 0 {
				manualAvailable = repoManualReviewAvailable(c.ctx, cfg, repos)
			}
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.refreshing = false
		if c.ctx.Err() != nil {
			return
		}
		first := !c.checked
		c.latest, c.manualAvailable, c.checked = health, manualAvailable, true
		if first && c.onFirst != nil {
			c.onFirst(health)
		}
	})
}

// start begins the first check at daemon startup.
func (c *agentHealthCache) start(cfg *config.Config) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshLocked(cfg)
}

// observe returns the last result and starts a refresh. Before the first check
// finishes it reports that the check is still running, as healthy, so that
// no request waits for an executable probe.
func (c *agentHealthCache) observe(cfg *config.Config) storage.ComponentHealth {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshLocked(cfg)
	if !c.checked {
		return storage.ComponentHealth{Name: "agents", Healthy: true, Message: "first agent check is still running"}
	}
	return c.latest
}

// observeManual reports whether a manual review can run and starts a refresh.
// Until the first check finishes it reports available.
func (c *agentHealthCache) observeManual(cfg *config.Config) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshLocked(cfg)
	if !c.checked {
		return true
	}
	return c.manualAvailable
}

// wait blocks until a running background check finishes.
func (c *agentHealthCache) wait() { c.wg.Wait() }

// stop cancels the context, which ends the running check between routes, and
// waits for it. A probe in progress ends at its own deadline.
func (c *agentHealthCache) stop() {
	c.cancel()
	c.wg.Wait()
}

// repoManualReviewAvailable reports whether a manual review can run in any of
// the checkouts, using the config enqueue selects for each one's current
// branch (inferred from HEAD when detached), its experiment assignment
// included. A path that is not the root of its own checkout is skipped, as
// enqueue would review the enclosing checkout in its place.
func repoManualReviewAvailable(ctx context.Context, cfg *config.Config, repos []storage.Repo) bool {
	for _, repo := range repos {
		if ctx.Err() != nil {
			return false
		}
		if root, err := gitrepo.Root(ctx, repo.RootPath); err != nil || !samePath(root, repo.RootPath) {
			continue
		}
		scoped := cfg.ForRepoCtx(ctx, repo.RootPath)
		arm, err := selectedReviewArm(ctx, scoped, repo)
		if err != nil {
			continue
		}
		if _, manual := reviewArmsProblems(ctx, scoped, repo.RootPath, []config.ExperimentArmConfig{arm}); len(manual) == 0 {
			return true
		}
	}
	return false
}

// selectedReviewArm returns the config a review of the checkout's current
// branch runs with, the way enqueue selects it: under the identity stored for
// the repository, or the one it resolves when none is stored yet. cfg is
// already scoped to the checkout's project.
func selectedReviewArm(ctx context.Context, cfg *config.Config, repo storage.Repo) (config.ExperimentArmConfig, error) {
	repoCfg, raw, err := config.LoadRepoConfigWithRawCtx(ctx, repo.RootPath)
	if err != nil {
		return config.ExperimentArmConfig{}, err
	}
	identity := repo.Identity
	if identity == "" {
		identity = config.ResolveRepoIdentity(repo.RootPath, func(path, remote string) string {
			return git.GetRemoteURLCtx(ctx, path, remote)
		})
	}
	sel, err := config.SelectReviewExperiment(config.ExperimentSelectionInput{
		Workflow: config.ExperimentWorkflowReview,
		Subject: config.ExperimentSubject{
			Repository: identity,
			Branch:     reviewBranch(ctx, repo.RootPath),
		},
		Global: cfg, Repo: repoCfg, RawRepo: raw,
	})
	return config.ExperimentArmConfig{
		RepoConfig: sel.RepoConfig, Assignable: true,
		Review: config.MergeReviewConfigFromConfig(sel.RepoConfig, cfg),
	}, err
}

// reviewBranch returns the branch a review of HEAD is attributed to: the
// checked-out branch, or for a detached HEAD the one enqueue infers from the
// commit.
func reviewBranch(ctx context.Context, path string) string {
	if branch := git.GetCurrentBranchCtx(ctx, path); branch != "" {
		return branch
	}
	sha, err := git.ResolveSHACtx(ctx, path, "HEAD")
	if err != nil {
		return ""
	}
	return git.InferBranchForCommit(ctx, path, sha)
}

// reviewAgentProblems checks every kind of review the global config can start:
// post-commit and manual reviews, in the default arm and in the experimental
// arm of an enabled review experiment. Each one runs the panel it selects, or
// else the single review agent, the way enqueue resolves them. It returns the
// problems for all of them and, separately, those a manual review meets.
func reviewAgentProblems(ctx context.Context, cfg *config.Config) (problems, manual []string) {
	arms, err := config.WorkflowExperimentArms(config.ExperimentWorkflowReview, cfg, nil, nil)
	if err != nil {
		problem := []string{firstLine(err.Error())}
		return problem, problem
	}
	return reviewArmsProblems(ctx, cfg, "", arms)
}

// reviewArmsProblems returns the problems of each assignable arm for every
// kind of review, and separately those a manual review meets. A non-empty
// repo is the checkout the reviews run in, whose own ACP agents panel members
// can use.
func reviewArmsProblems(
	ctx context.Context, cfg *config.Config, repo string, arms []config.ExperimentArmConfig,
) (problems, manual []string) {
	add := func(list *[]string, problem string) {
		if !slices.Contains(*list, problem) {
			*list = append(*list, problem)
		}
	}
	for _, arm := range arms {
		if !arm.Assignable {
			continue
		}
		for _, src := range doctorPanelSources {
			if ctx.Err() != nil {
				return problems, manual
			}
			problem := ""
			if name := arm.PanelName(src.source); name == "" {
				if err := singleReviewAgentError(arm.RepoConfig, cfg); err != nil {
					problem = firstLine(err.Error())
				}
			} else if p := planDoctorPanel(ctx, repo, name, arm.RepoConfig, cfg); p.Error != "" {
				problem = fmt.Sprintf("panel %s: %s", p.Name, firstLine(p.Error))
			} else if p.Synthesis.Error != "" {
				problem = fmt.Sprintf("panel %s synthesis: %s", p.Name, firstLine(p.Synthesis.Error))
			}
			if problem == "" {
				continue
			}
			add(&problems, problem)
			if src.source == "" {
				add(&manual, problem)
			}
		}
	}
	return problems, manual
}

// singleReviewAgentError reports why the single review agent cannot run. It
// resolves the reasoning level first because reasoning-specific agent
// settings such as review_agent_thorough select the agent.
func singleReviewAgentError(repoCfg *config.RepoConfig, cfg *config.Config) error {
	reasoning, err := config.ResolveReviewReasoningFromConfig("", repoCfg, cfg)
	if err != nil {
		return err
	}
	resolution, err := agent.ResolveWorkflowConfigFromConfig("", repoCfg, cfg, "review", reasoning)
	if err != nil {
		return err
	}
	_, err = agent.GetPreferredOrBackupWithConfigFromConfig(
		repoCfg, resolution.PreferredAgent, cfg, resolution.BackupAgent,
	)
	return err
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
