package daemon

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/procutil"
	"go.kenn.io/roborev/internal/storage"
)

type agentAvailability struct {
	manual    bool
	automatic bool
}

type watchedRepo struct {
	storage.Repo
	Paused         bool
	PostCommitHook bool
}

// reviewAgentHealth reports whether this daemon can run the review agents
// that the global config selects for post-commit and manual reviews. Enqueue
// rejects a review whose agents cannot run, and a post-commit hook has no
// terminal to report that on, so the daemon reports it here instead. Repo
// configs can select other agents; `roborev doctor` checks those per repo.
// It also reports separately whether manual and automatic reviews can run.
func reviewAgentHealth(ctx context.Context, cfg *config.Config) (storage.ComponentHealth, agentAvailability) {
	problems, manual, automatic := reviewAgentProblems(ctx, cfg)
	if len(problems) == 0 {
		return storage.ComponentHealth{Name: "agents", Healthy: true}, agentAvailability{manual: true, automatic: true}
	}
	return storage.ComponentHealth{
		Name:    "agents",
		Healthy: false,
		Message: fmt.Sprintf("%s (daemon PATH=%s)", strings.Join(problems, "; "), os.Getenv("PATH")),
	}, agentAvailability{
		manual:    len(manual) == 0,
		automatic: len(automatic) == 0,
	}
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
	run func(ctx context.Context, cfg *config.Config) (storage.ComponentHealth, agentAvailability)
	// onFirst, when set, receives the first completed result.
	onFirst func(storage.ComponentHealth)
	// repos, when set, lists the watched checkouts. Manual and automatic review
	// availability follow the configs each checkout selects, whatever the
	// global agent can run.
	repos func(ctx context.Context) []watchedRepo

	probePATH func(context.Context) (string, error)
	waiters   []chan agentRecheckResult // callers of the recheck in flight; guarded by mu

	mu           sync.Mutex
	started      uint64
	stored       uint64
	latest       storage.ComponentHealth
	availability agentAvailability
	checked      bool
	refreshing   bool
	dirty        bool
	dirtyCfg     *config.Config
	wg           sync.WaitGroup
}

func newAgentHealthCache() *agentHealthCache {
	ctx, cancel := context.WithCancel(context.Background())
	return &agentHealthCache{ctx: ctx, cancel: cancel, run: reviewAgentHealth, probePATH: procutil.LoginShellPATH}
}

// refreshLocked starts a background check unless one is running or the cache is
// stopped. The caller holds c.mu.
func (c *agentHealthCache) refreshLocked(cfg *config.Config) {
	if c.refreshing || c.ctx.Err() != nil {
		return
	}
	c.refreshing = true
	c.started++
	seq := c.started
	c.wg.Go(func() {
		health, availability := c.check(c.ctx, cfg)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.refreshing = false
		if c.ctx.Err() != nil {
			c.dirty = false
			c.dirtyCfg = nil
			return
		}
		c.storeLocked(seq, health, availability)
		if c.dirty {
			nextCfg := c.dirtyCfg
			c.dirty = false
			c.dirtyCfg = nil
			c.refreshLocked(nextCfg)
		}
	})
}

// start begins the first check at daemon startup.
func (c *agentHealthCache) start(cfg *config.Config) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshLocked(cfg)
}

// refresh requests a background check for updated config or repository state.
// If a check is already running, one follow-up check starts once it finishes.
func (c *agentHealthCache) refresh(cfg *config.Config) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return
	}
	if c.refreshing {
		c.dirty = true
		c.dirtyCfg = cfg
		return
	}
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

// observeAvailability reports whether manual and automatic reviews can run and
// starts a refresh. Until the first check finishes both report available.
func (c *agentHealthCache) observeAvailability(cfg *config.Config) agentAvailability {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshLocked(cfg)
	if !c.checked {
		return agentAvailability{manual: true, automatic: true}
	}
	return c.availability
}

// wait blocks until a running background check finishes.
func (c *agentHealthCache) wait() { c.wg.Wait() }

// stop cancels the context, which ends the running check between routes, and
// waits for it. A probe in progress ends at its own deadline.
func (c *agentHealthCache) stop() {
	c.cancel()
	// Wait for a start that already passed its context check to register its work.
	c.mu.Lock()
	c.dirty = false
	c.dirtyCfg = nil
	c.mu.Unlock()
	c.wg.Wait()
}

// check runs the global and repository availability checks.
func (c *agentHealthCache) check(ctx context.Context, cfg *config.Config) (storage.ComponentHealth, agentAvailability) {
	health, availability := c.run(ctx, cfg)
	if c.repos != nil {
		if repos := c.repos(ctx); len(repos) > 0 {
			availability = repoReviewAvailability(ctx, cfg, repos, availability.automatic)
		}
	}
	return health, availability
}

// storeLocked keeps the result of the most recently started check.
func (c *agentHealthCache) storeLocked(seq uint64, health storage.ComponentHealth, availability agentAvailability) {
	if seq <= c.stored {
		return
	}
	first := !c.checked
	c.latest, c.availability, c.checked, c.stored = health, availability, true, seq
	if first && c.onFirst != nil {
		c.onFirst(health)
	}
}

func (c *agentHealthCache) discoverPATH(ctx context.Context) error {
	path, err := c.probePATH(ctx)
	if err != nil {
		return err
	}
	previous := os.Getenv("PATH")
	previousDirs := filepath.SplitList(previous)
	loginPath, _ := procutil.AppendPathDirs("", filepath.SplitList(path))
	merged, _ := procutil.AppendPathDirs(loginPath, previousDirs)
	if merged != previous {
		var added []string
		for _, dir := range filepath.SplitList(path) {
			if !slices.Contains(previousDirs, dir) && !slices.Contains(added, dir) {
				added = append(added, dir)
			}
		}
		if err := os.Setenv("PATH", merged); err == nil {
			log.Printf("Updated PATH from login shell (new directories: %v)", added)
		}
	}
	return nil
}

type agentRecheckResult struct {
	availability agentAvailability
	probeErr     error
}

// startRecheck joins the check in flight or starts one, and returns a channel
// that receives its result. The check remains active after a caller times out.
func (c *agentHealthCache) startRecheck(getConfig func() *config.Config) (<-chan agentRecheckResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return nil, false
	}
	result := make(chan agentRecheckResult, 1)
	c.waiters = append(c.waiters, result)
	if len(c.waiters) == 1 {
		c.wg.Go(func() { c.finishRecheck(c.recheck(getConfig)) })
	}
	return result, true
}

func (c *agentHealthCache) recheck(getConfig func() *config.Config) (agentRecheckResult, bool) {
	probeErr := c.discoverPATH(c.ctx)
	c.mu.Lock()
	c.started++
	seq := c.started
	cfg := getConfig()
	c.mu.Unlock()
	health, availability := c.check(c.ctx, cfg)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return agentRecheckResult{}, false
	}
	c.storeLocked(seq, health, availability)
	return agentRecheckResult{availability: availability, probeErr: probeErr}, true
}

// finishRecheck hands the result to every caller that joined the check.
func (c *agentHealthCache) finishRecheck(result agentRecheckResult, ok bool) {
	c.mu.Lock()
	waiters := c.waiters
	c.waiters = nil
	c.mu.Unlock()
	for _, w := range waiters {
		if ok {
			w <- result
		}
	}
}

// repoReviewAvailability reports whether manual and automatic reviews can run
// in the watched checkouts, using the config enqueue selects for each one's
// current branch (inferred from HEAD when detached), its experiment assignment
// included. Automatic availability considers repositories eligible for
// automatic reviews (unpaused with an active post-commit hook) when any exist,
// otherwise valid watched checkouts, and falls back to globalAutomatic when no
// valid checkout exists. A path that is not the root of its own checkout is
// skipped, as enqueue would review the enclosing checkout in its place.
func repoReviewAvailability(
	ctx context.Context, cfg *config.Config, repos []watchedRepo, globalAutomatic bool,
) agentAvailability {
	var (
		manualOK       bool
		eligibleAutoOK bool
		anyValidAutoOK bool
		eligibleRepos  int
		validRepos     int
	)
	for _, repo := range repos {
		if ctx.Err() != nil {
			return agentAvailability{}
		}
		if !isCheckoutRoot(ctx, repo.RootPath) {
			continue
		}
		validRepos++
		eligible := !repo.Paused && repo.PostCommitHook
		if eligible {
			eligibleRepos++
		}
		scoped := cfg.ForRepoCtx(ctx, repo.RootPath)
		arm, err := selectedReviewArm(ctx, scoped, repo.Repo)
		if err != nil {
			continue
		}
		_, manual, automatic := reviewArmsProblems(ctx, scoped, repo.RootPath, []config.ExperimentArmConfig{arm})
		if len(manual) == 0 {
			manualOK = true
		}
		if len(automatic) == 0 {
			anyValidAutoOK = true
			if eligible {
				eligibleAutoOK = true
			}
		}
		if manualOK && eligibleAutoOK {
			break
		}
	}
	automaticOK := globalAutomatic
	if eligibleRepos > 0 {
		automaticOK = eligibleAutoOK
	} else if validRepos > 0 {
		automaticOK = anyValidAutoOK
	}
	return agentAvailability{
		manual:    manualOK,
		automatic: automaticOK,
	}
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
// problems for all of them and, separately, those manual and automatic reviews
// meet.
func reviewAgentProblems(ctx context.Context, cfg *config.Config) (problems, manual, automatic []string) {
	arms, err := config.WorkflowExperimentArms(config.ExperimentWorkflowReview, cfg, nil, nil)
	if err != nil {
		problem := []string{firstLine(err.Error())}
		return problem, problem, problem
	}
	return reviewArmsProblems(ctx, cfg, "", arms)
}

// reviewArmsProblems returns the problems of each assignable arm for every
// kind of review, and separately those manual and automatic reviews meet. A
// non-empty repo is the checkout the reviews run in, whose own ACP agents panel
// members can use.
func reviewArmsProblems(
	ctx context.Context, cfg *config.Config, repo string, arms []config.ExperimentArmConfig,
) (problems, manual, automatic []string) {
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
				return problems, manual, automatic
			}
			_, problem := armProblem(ctx, cfg, repo, arm, src.source)
			if problem == "" {
				continue
			}
			add(&problems, problem)
			switch src.source {
			case "":
				add(&manual, problem)
			case storage.JobSourcePostCommit:
				add(&automatic, problem)
			}
		}
	}
	return problems, manual, automatic
}

// automaticReviewProblem reports why a post-commit review of the checkout
// would not run, using the config enqueue selects for its current branch. It
// names the single review agent when that agent and its backup cannot run.
// Both results are empty when the review can run.
func automaticReviewProblem(ctx context.Context, cfg *config.Config, repo storage.Repo) (agentName, problem string) {
	scoped := cfg.ForRepoCtx(ctx, repo.RootPath)
	arm, err := selectedReviewArm(ctx, scoped, repo)
	if err != nil {
		return "", firstLine(err.Error())
	}
	return armProblem(ctx, scoped, repo.RootPath, arm, storage.JobSourcePostCommit)
}

// armProblem reports why the arm's review for the job source cannot run, from
// its panel's members or synthesis agent or its single review agent, or ""
// when it can. It names the single agent when that agent and its backup
// cannot run.
func armProblem(
	ctx context.Context, cfg *config.Config, repo string, arm config.ExperimentArmConfig, source string,
) (agentName, problem string) {
	if name := arm.PanelName(source); name != "" {
		p := planDoctorPanel(ctx, repo, name, arm.RepoConfig, cfg)
		if p.Error != "" {
			return "", fmt.Sprintf("panel %s: %s", p.Name, firstLine(p.Error))
		}
		if p.Synthesis.Error != "" {
			return "", fmt.Sprintf("panel %s synthesis: %s", p.Name, firstLine(p.Synthesis.Error))
		}
		return "", ""
	}
	name, err := singleReviewAgentError(arm.RepoConfig, cfg)
	if err != nil {
		return name, firstLine(err.Error())
	}
	return "", ""
}

// singleReviewAgentError reports why the single review agent cannot run, and
// the name of the preferred agent once resolved. It resolves the reasoning
// level first because reasoning-specific agent settings such as
// review_agent_thorough select the agent.
func singleReviewAgentError(repoCfg *config.RepoConfig, cfg *config.Config) (string, error) {
	reasoning, err := config.ResolveReviewReasoningFromConfig("", repoCfg, cfg)
	if err != nil {
		return "", err
	}
	resolution, err := agent.ResolveWorkflowConfigFromConfig("", repoCfg, cfg, "review", reasoning)
	if err != nil {
		return "", err
	}
	_, err = agent.GetPreferredOrBackupWithConfigFromConfig(
		repoCfg, resolution.PreferredAgent, cfg, resolution.BackupAgent,
	)
	return resolution.PreferredAgent, err
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
