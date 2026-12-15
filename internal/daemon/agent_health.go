package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/procutil"
	"go.kenn.io/roborev/internal/storage"
)

const (
	// signInNeededMarker precedes the sign-in instruction that ends every health
	// problem caused by a signed-out agent.
	signInNeededMarker       = "(sign-in needed) "
	inconclusiveSignInPrefix = "Roborev could not check whether "
)

// SignInUnchecked reports whether a sign-in instruction or health problem says
// the check couldn't finish, as opposed to the agent being signed out.
func SignInUnchecked(text string) bool {
	return strings.Contains(text, inconclusiveSignInPrefix)
}

type agentAvailability struct {
	manual    bool
	automatic bool
	// checking is set while the first check hasn't finished: neither kind of
	// review is known to run, and neither is known to be blocked.
	checking bool
	// manualSignIn and automaticSignIn hold the sign-in instruction of a
	// signed-out agent that keeps that kind of review from running, or "".
	manualSignIn    string
	automaticSignIn string
	automaticAgent  string
	problems        []string
}

type watchedRepo struct {
	storage.Repo
	Paused bool
}

// reviewAgentHealth reports whether this daemon can run the review agents
// that the global config selects for post-commit and manual reviews. Enqueue
// rejects a review whose agents cannot run, and a post-commit hook has no
// terminal to report that on, so the daemon reports it here instead. Repo
// configs can select other agents; `roborev doctor` checks those per repo.
// It also reports separately whether manual and automatic reviews can run.
func reviewAgentHealth(ctx context.Context, cfg *config.Config) (storage.ComponentHealth, agentAvailability) {
	problems, manual, automatic, automaticAgent := reviewAgentProblems(withSignInProbe(ctx), cfg)
	if len(problems) == 0 {
		return storage.ComponentHealth{Name: "agents", Healthy: true}, agentAvailability{manual: true, automatic: true, automaticAgent: automaticAgent}
	}
	return storage.ComponentHealth{
		Name:    "agents",
		Healthy: false,
		Message: agentHealthMessage(problems),
	}, agentAvailability{
		manual:          len(manual) == 0,
		automatic:       len(automatic) == 0,
		manualSignIn:    signInInstruction(manual),
		automaticSignIn: signInInstruction(automatic),
		automaticAgent:  automaticAgent,
		problems:        problems,
	}
}

type signInProbeKey struct{}

type signInProbeState struct {
	done       map[signInProbeTarget]agent.ProbeResult
	background bool
}

type signInProbeTarget struct{ name, model string }

func withSignInProbe(ctx context.Context) context.Context {
	if ctx.Value(signInProbeKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, signInProbeKey{}, &signInProbeState{done: make(map[signInProbeTarget]agent.ProbeResult)})
}

func probeSignInIfRelevant(ctx context.Context, repoCfg *config.RepoConfig, cfg *config.Config, targets ...signInProbeTarget) {
	state, ok := ctx.Value(signInProbeKey{}).(*signInProbeState)
	if !ok {
		return
	}
	for _, target := range targets {
		name := agent.CanonicalName(strings.TrimSpace(target.name))
		target.name = name
		if name == "" || state.done[target] != agent.ProbeUnsupported {
			continue
		}
		if name == "codex" {
			state.done[target] = agent.ProbeComplete
			agent.ProbeCodexLogin(ctx, cfg)
			continue
		}
		a, err := agent.GetAvailableExactWithConfigFromConfig(repoCfg, name, cfg)
		if err == nil {
			if state.background {
				state.done[target] = agent.ProbeSignIn(ctx, a.WithModel(target.model))
			} else {
				state.done[target] = agent.ProbeSignInForeground(ctx, a.WithModel(target.model))
			}
		}
	}
}

func signInProbeProblem(ctx context.Context, name, model string) string {
	state, ok := ctx.Value(signInProbeKey{}).(*signInProbeState)
	if ok && state.done[signInProbeTarget{agent.CanonicalName(name), model}] == agent.ProbeInconclusive {
		return signInNeededMarker + fmt.Sprintf("%s%s is signed in.", inconclusiveSignInPrefix, name)
	}
	return ""
}

// signInInstruction returns the sign-in instruction of the first problem that
// is a signed-out agent, or "". The panel and member that the problem names are
// dropped: they are user text, which clients would render as code if it holds a
// backtick.
func signInInstruction(problems []string) string {
	for _, problem := range problems {
		if _, instruction, ok := strings.Cut(problem, signInNeededMarker); ok {
			return instruction
		}
	}
	return ""
}

// agentHealthMessage joins the problems and appends the daemon's PATH when a
// problem could stem from it. A signed-out agent is found on PATH, so its
// message stays short; the long PATH would only bury the sign-in instruction.
func agentHealthMessage(problems []string) string {
	message := strings.Join(problems, "; ")
	if slices.ContainsFunc(problems, func(p string) bool { return !strings.Contains(p, signInNeededMarker) }) {
		message = fmt.Sprintf("%s (daemon PATH=%s)", message, os.Getenv("PATH"))
	}
	return displaySignInProblem(message)
}

// An inconclusive probe uses the sign-in route for its retry action, but it
// does not establish that the agent is signed out.
func displaySignInProblem(message string) string {
	return strings.ReplaceAll(message, signInNeededMarker+inconclusiveSignInPrefix, inconclusiveSignInPrefix)
}

func (s *Server) logInitialAgentHealth(health storage.ComponentHealth, problems []string) {
	if health.Healthy {
		return
	}
	var confirmed []string
	for _, problem := range problems {
		if SignInUnchecked(problem) {
			log.Printf("Warning: %s", displaySignInProblem(problem))
		} else {
			confirmed = append(confirmed, problem)
		}
	}
	if len(confirmed) > 0 {
		message := "reviews will be rejected until their agent can run: " + agentHealthMessage(confirmed)
		log.Printf("Warning: %s", message)
		if s.errorLog != nil {
			s.errorLog.LogError("agents", message, 0)
		}
	}
}

// agentHealthCache serves the agents health component without running the
// check inside a health request. The check can run an agent executable to
// identify it, and that can hang, while roborev status stops waiting for
// health after two seconds. At most one background check runs at a time. A
// request returns the last result, or a pending observation before the first
// one exists. Health requests always ask for a refresh. Stopping the cache
// cancels its context and waits for the running check.
type agentHealthCache struct {
	ctx    context.Context //nolint:containedctx // cache lifetime; Stop cancels it and waits for the check
	cancel context.CancelFunc
	// run performs one check; it is a field so tests can control it.
	run func(ctx context.Context, cfg *config.Config) (storage.ComponentHealth, agentAvailability)
	// onFirst, when set, receives the first completed result.
	onFirst func(storage.ComponentHealth, []string)
	// repos, when set, lists the watched checkouts. Manual and automatic review
	// availability follow the configs each checkout selects, whatever the
	// global agent can run.
	repos func(ctx context.Context) ([]watchedRepo, error)

	probePATH func(context.Context) (string, error)
	waiters   []chan agentRecheckResult // callers of the recheck in flight; guarded by mu

	mu            sync.Mutex
	started       uint64
	stored        uint64
	latest        storage.ComponentHealth
	availability  agentAvailability
	checked       bool
	checkedConfig *config.Config
	checkedAt     time.Time
	epoch         uint64 // sign-in epoch the latest result was computed under
	refreshing    bool
	dirty         bool
	dirtyCfg      *config.Config
	// running closes when the running check finishes; next closes when the
	// follow-up check queued behind it finishes.
	running  chan struct{}
	next     chan struct{}
	runEpoch uint64 // sign-in epoch when the running check started
	wg       sync.WaitGroup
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
	done := c.next
	if done == nil {
		done = make(chan struct{})
	}
	c.next = nil
	c.running = done
	epoch := agent.SignInEpoch()
	c.runEpoch = epoch
	c.started++
	seq := c.started
	c.wg.Go(func() {
		defer close(done)
		health, availability, repoErr := c.check(c.ctx, cfg)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.refreshing = false
		if c.ctx.Err() != nil {
			c.dirty = false
			c.dirtyCfg = nil
			if c.next != nil {
				close(c.next)
				c.next = nil
			}
			return
		}
		c.storeLocked(seq, cfg, epoch, health, availability, repoErr)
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

// observe waits briefly for the first check, then returns the last result and
// starts a refresh. If the first check is still running, it reports unhealthy
// with a message that says so.
func (c *agentHealthCache) observe(cfg *config.Config) storage.ComponentHealth {
	c.settleSignIn(cfg)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshLocked(cfg)
	if !c.checked {
		return storage.ComponentHealth{Name: "agents", Healthy: false, Message: "first agent check is still running"}
	}
	return c.latest
}

// signInSettleTimeout bounds how long a request waits for a check that a
// sign-in change made stale or the first check, staying under the shortest
// one-second status timeout.
const signInSettleTimeout = 750 * time.Millisecond

// settleSignIn waits for the first check, a fresh check after a sign-in state
// change, or when the cached result asks the user to sign in. A running check
// may have read the old state, so it waits for a follow-up behind it.
func (c *agentHealthCache) settleSignIn(cfg *config.Config) {
	c.mu.Lock()
	if c.ctx.Err() != nil || (c.checked && c.epoch == agent.SignInEpoch() && (!agent.PreflightSignInNeeded() || (c.availability.manualSignIn == "" && c.availability.automaticSignIn == ""))) {
		c.mu.Unlock()
		return
	}
	var wait chan struct{}
	if c.refreshing && (!c.checked || (c.runEpoch == agent.SignInEpoch() && c.epoch != agent.SignInEpoch())) {
		wait = c.running
	} else if c.refreshing {
		if c.next == nil {
			c.next = make(chan struct{})
		}
		c.dirty = true
		c.dirtyCfg = cfg
		wait = c.next
	} else {
		c.refreshLocked(cfg)
		wait = c.running
	}
	c.mu.Unlock()
	timer := time.NewTimer(signInSettleTimeout)
	defer timer.Stop()
	select {
	case <-wait:
	case <-timer.C:
	case <-c.ctx.Done():
	}
}

// A full check took over 700 ms for 12 checkouts in BenchmarkIdleStatus.
// Reuse a positive result for four 30-second browser poll intervals. Missing
// agents need an immediate retry after installation. A config reload replaces
// cfg, and explicit repository changes call refresh directly.
const availabilityFreshFor = 2 * time.Minute

// observeAvailability waits briefly for the first check, then reports the last
// result while a stale check refreshes. If the first check is still running,
// it reports checking and neither kind of review as available.
func (c *agentHealthCache) observeAvailability(cfg *config.Config) agentAvailability {
	c.settleSignIn(cfg)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.checkedConfig != cfg || c.epoch != agent.SignInEpoch() || time.Since(c.checkedAt) >= availabilityFreshFor {
		c.refreshLocked(cfg)
	}
	if !c.checked {
		return agentAvailability{checking: true}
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
func (c *agentHealthCache) check(ctx context.Context, cfg *config.Config) (storage.ComponentHealth, agentAvailability, error) {
	ctx = context.WithValue(ctx, signInProbeKey{}, &signInProbeState{done: make(map[signInProbeTarget]agent.ProbeResult), background: true})
	health, availability := c.run(ctx, cfg)
	var repoErr error
	if c.repos != nil {
		var repos []watchedRepo
		repos, repoErr = c.repos(ctx)
		if repoErr == nil && len(repos) > 0 {
			problems := slices.DeleteFunc(slices.Clone(availability.problems), func(p string) bool {
				return strings.Contains(p, signInNeededMarker)
			})
			availability = repoReviewAvailability(ctx, cfg, repos, availability)
			for _, problem := range availability.problems {
				if !slices.Contains(problems, problem) {
					problems = append(problems, problem)
				}
			}
			for _, instruction := range []string{availability.manualSignIn, availability.automaticSignIn} {
				if instruction != "" && !slices.Contains(problems, signInNeededMarker+instruction) {
					problems = append(problems, signInNeededMarker+instruction)
				}
			}
			health.Healthy = len(problems) == 0
			health.Message = agentHealthMessage(problems)
			availability.problems = problems
		}
	}
	return health, availability, repoErr
}

// storeLocked keeps the result of the most recently started check.
func (c *agentHealthCache) storeLocked(seq uint64, cfg *config.Config, epoch uint64, health storage.ComponentHealth, availability agentAvailability, repoErr error) {
	if seq <= c.stored {
		return
	}
	first := !c.checked
	c.latest, c.availability, c.checked, c.epoch, c.stored = health, availability, true, epoch, seq
	c.checkedConfig = nil
	if repoErr == nil && availability.manual && availability.automatic {
		c.checkedConfig, c.checkedAt = cfg, time.Now()
	}
	if first && c.onFirst != nil {
		c.onFirst(health, availability.problems)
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
		_, added := procutil.AppendPathDirs(previous, filepath.SplitList(path))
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
	epoch := agent.SignInEpoch()
	cfg := getConfig()
	c.mu.Unlock()
	health, availability, repoErr := c.check(c.ctx, cfg)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return agentRecheckResult{}, false
	}
	c.storeLocked(seq, cfg, epoch, health, availability, repoErr)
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
// otherwise valid watched checkouts. A sign-in instruction comes from the same
// checkouts that decide whether its kind of review can run. When no valid
// checkout exists, automatic availability and both instructions come from
// global. A path that is not the root of its own checkout is skipped, as
// enqueue would review the enclosing checkout in its place. problems holds
// every checkout's sign-in problem, and the other errors of a kind of review
// none of these checkouts can run.
func repoReviewAvailability(
	ctx context.Context, cfg *config.Config, repos []watchedRepo, global agentAvailability,
) agentAvailability {
	var (
		manualOK                    bool
		eligibleAutoOK              bool
		anyValidAutoOK              bool
		eligibleRepos               int
		validRepos                  int
		manualSignIn                string
		eligibleSignIn              string
		anyValidSignIn              string
		eligibleAgents, validAgents []string
		manualProblems              []string
		eligibleProblems            []string
		anyValidProblems            []string
	)
	for _, repo := range repos {
		if ctx.Err() != nil {
			return agentAvailability{}
		}
		if !isCheckoutRoot(ctx, repo.RootPath) {
			continue
		}
		validRepos++
		eligible := !repo.Paused && repo.postCommitHookActive(ctx)
		if eligible {
			eligibleRepos++
		}
		scoped := cfg.ForRepoCtx(ctx, repo.RootPath)
		arm, err := selectedReviewArm(ctx, scoped, repo.Repo)
		if err != nil {
			problem := firstLine(err.Error())
			manualProblems = append(manualProblems, problem)
			anyValidProblems = append(anyValidProblems, problem)
			if eligible {
				eligibleProblems = append(eligibleProblems, problem)
			}
			continue
		}
		_, manual, automatic, name := reviewArmsProblems(ctx, scoped, repo.RootPath, []config.ExperimentArmConfig{arm})
		manualProblems = append(manualProblems, manual...)
		anyValidProblems = append(anyValidProblems, automatic...)
		if eligible {
			eligibleProblems = append(eligibleProblems, automatic...)
		}
		validAgents = append(validAgents, name)
		if eligible {
			eligibleAgents = append(eligibleAgents, name)
		}
		if len(manual) == 0 {
			manualOK = true
		}
		manualSignIn = cmp.Or(manualSignIn, signInInstruction(manual))
		anyValidSignIn = cmp.Or(anyValidSignIn, signInInstruction(automatic))
		if eligible {
			eligibleSignIn = cmp.Or(eligibleSignIn, signInInstruction(automatic))
		}
		if len(automatic) == 0 {
			anyValidAutoOK = true
			if eligible {
				eligibleAutoOK = true
			}
		}
	}
	automaticOK, automaticSignIn, agents := global.automatic, global.automaticSignIn, []string{global.automaticAgent}
	var automaticProblems []string
	if eligibleRepos > 0 {
		automaticOK, automaticSignIn, agents = eligibleAutoOK, eligibleSignIn, eligibleAgents
		automaticProblems = eligibleProblems
	} else if validRepos > 0 {
		automaticOK, automaticSignIn, agents = anyValidAutoOK, anyValidSignIn, validAgents
		automaticProblems = anyValidProblems
	}
	if validRepos == 0 {
		manualSignIn = global.manualSignIn
	}
	problems := signedOutProblems(slices.Concat(manualProblems, anyValidProblems))
	if manualOK {
		manualSignIn, manualProblems = "", nil
	}
	if automaticOK {
		automaticSignIn, automaticProblems = "", nil
	}
	for _, problem := range slices.Concat(manualProblems, automaticProblems) {
		if !strings.Contains(problem, signInNeededMarker) && !slices.Contains(problems, problem) {
			problems = append(problems, problem)
		}
	}
	return agentAvailability{
		problems:        problems,
		manual:          manualOK,
		automatic:       automaticOK,
		manualSignIn:    manualSignIn,
		automaticSignIn: automaticSignIn,
		automaticAgent:  soleAgent(agents),
	}
}

// signedOutProblems returns each sign-in instruction in problems once, behind
// signInNeededMarker and without any panel name that preceded it.
func signedOutProblems(problems []string) []string {
	var signedOut []string
	for _, problem := range problems {
		_, instruction, ok := strings.Cut(problem, signInNeededMarker)
		if ok && !slices.Contains(signedOut, signInNeededMarker+instruction) {
			signedOut = append(signedOut, signInNeededMarker+instruction)
		}
	}
	return signedOut
}

// soleAgent returns the agent every result names, or "" when they differ.
func soleAgent(names []string) string {
	if len(slices.Compact(slices.Clone(names))) != 1 {
		return ""
	}
	return names[0]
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
func reviewAgentProblems(ctx context.Context, cfg *config.Config) (problems, manual, automatic []string, automaticAgent string) {
	arms, err := config.WorkflowExperimentArms(config.ExperimentWorkflowReview, cfg, nil, nil)
	if err != nil {
		problem := []string{firstLine(err.Error())}
		return problem, problem, problem, ""
	}
	return reviewArmsProblems(ctx, cfg, "", arms)
}

// reviewArmsProblems returns the problems of each assignable arm for every
// kind of review, and separately those manual and automatic reviews meet. A
// non-empty repo is the checkout the reviews run in, whose own ACP agents panel
// members can use. It also names the agent post-commit reviews would run with.
func reviewArmsProblems(
	ctx context.Context, cfg *config.Config, repo string, arms []config.ExperimentArmConfig,
) (problems, manual, automatic []string, automaticAgent string) {
	add := func(list *[]string, problem string) {
		if !slices.Contains(*list, problem) {
			*list = append(*list, problem)
		}
	}
	var agents []string
	for _, arm := range arms {
		if !arm.Assignable {
			continue
		}
		for _, src := range doctorPanelSources {
			if ctx.Err() != nil {
				return problems, manual, automatic, soleAgent(agents)
			}
			name, problem := armProblem(ctx, cfg, repo, arm, src.source)
			if src.source == storage.JobSourcePostCommit {
				agents = append(agents, name)
			}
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
	return problems, manual, automatic, soleAgent(agents)
}

// automaticReviewProblem reports why a post-commit review of the checkout
// would not run, using the config enqueue selects for its current branch. It
// names the single review agent when that agent and its backup cannot run.
// Both results are empty when the review can run.
func automaticReviewProblem(ctx context.Context, cfg *config.Config, repo storage.Repo) (agentName, problem string) {
	ctx = withSignInProbe(ctx)
	scoped := cfg.ForRepoCtx(ctx, repo.RootPath)
	arm, err := selectedReviewArm(ctx, scoped, repo)
	if err != nil {
		return "", firstLine(err.Error())
	}
	name, problem := armProblem(ctx, scoped, repo.RootPath, arm, storage.JobSourcePostCommit)
	if problem == "" {
		return "", ""
	}
	return name, problem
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
	name, err := singleReviewAgentError(ctx, arm.RepoConfig, cfg)
	if err != nil {
		return name, firstLine(err.Error())
	}
	return name, ""
}

// singleReviewAgentError reports why the single review agent cannot run, and
// the name of the preferred agent once resolved. It resolves the reasoning
// level first because reasoning-specific agent settings such as
// review_agent_thorough select the agent.
func singleReviewAgentError(ctx context.Context, repoCfg *config.RepoConfig, cfg *config.Config) (string, error) {
	reasoning, err := config.ResolveReviewReasoningFromConfig("", repoCfg, cfg)
	if err != nil {
		return "", err
	}
	resolution, err := agent.ResolveWorkflowConfigFromConfig("", repoCfg, cfg, "review", reasoning)
	if err != nil {
		return "", err
	}
	a, err := agent.GetPreferredOrBackupWithConfigFromConfig(
		repoCfg, resolution.PreferredAgent, cfg, resolution.BackupAgent,
	)
	if err != nil {
		return resolution.PreferredAgent, err
	}
	model := resolution.ModelForSelectedAgent(a.Name(), "")
	probeSignInIfRelevant(ctx, repoCfg, cfg, signInProbeTarget{a.Name(), model})
	if agent.SignInNeededForModel(a.Name(), model) {
		if backupCanRun(ctx, repoCfg, a.Name(), resolution.BackupAgent, resolution.ModelForSelectedAgent(resolution.BackupAgent, ""), cfg) {
			return agent.CanonicalName(strings.TrimSpace(resolution.BackupAgent)), nil
		}
		return a.Name(), errors.New(signInNeededMarker + agent.SignInMessageForModel(a.Name(), model))
	}
	if problem := signInProbeProblem(ctx, a.Name(), model); problem != "" {
		return a.Name(), errors.New(problem)
	}
	return a.Name(), nil
}

// backupCanRun reports whether the configured backup is installed and signed
// in, so it can take over from a signed-out agent.
func backupCanRun(ctx context.Context, repoCfg *config.RepoConfig, failingAgent, name, model string, cfg *config.Config) bool {
	if agent.CanonicalName(failingAgent) == agent.CanonicalName(name) {
		return false
	}
	backup, err := agent.GetAvailableExactWithConfigFromConfig(repoCfg, name, cfg)
	if err != nil {
		return false
	}
	probeSignInIfRelevant(ctx, repoCfg, cfg, signInProbeTarget{backup.Name(), model})
	return !agent.SignInNeededForModel(backup.Name(), model) && signInProbeProblem(ctx, backup.Name(), model) == ""
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
