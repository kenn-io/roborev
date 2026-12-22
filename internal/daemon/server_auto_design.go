package daemon

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/review/autotype"
	"go.kenn.io/roborev/internal/storage"
)

// AutoDesignMetrics carries per-outcome counters for the auto-design router.
// Counters use atomics so producers (enqueue handler, CI poller, worker)
// don't contend on a mutex. Process-global because every producer needs to
// reach it without plumbing a reference through every code path.
type AutoDesignMetrics struct {
	triggeredHeuristic  atomic.Int64
	skippedHeuristic    atomic.Int64
	triggeredClassifier atomic.Int64
	skippedClassifier   atomic.Int64
	classifierFailed    atomic.Int64
}

// autoDesignMetrics is the process-global instance.
var autoDesignMetrics = &AutoDesignMetrics{}

// Repo config has no watcher, and scanning worktrees can spawn git per repo.
const autoDesignRepoScanTTL = 30 * time.Second

const (
	autoDesignHookSource           = "post_commit"
	localAutoDesignReviewReasoning = "thorough"
)

func (s *Server) autoDesignConfig() *config.Config {
	if s != nil && s.configWatcher != nil {
		if cfg := s.configWatcher.Config(); cfg != nil {
			return cfg
		}
	}
	cfg, _ := config.LoadGlobal()
	return cfg
}

// RecordHeuristic bumps either TriggeredHeuristic or SkippedHeuristic.
func (m *AutoDesignMetrics) RecordHeuristic(run bool) {
	if run {
		m.triggeredHeuristic.Add(1)
		return
	}
	m.skippedHeuristic.Add(1)
}

// RecordClassifier bumps a classifier counter. failed=true wins over run.
func (m *AutoDesignMetrics) RecordClassifier(run, failed bool) {
	if failed {
		m.classifierFailed.Add(1)
		return
	}
	if run {
		m.triggeredClassifier.Add(1)
		return
	}
	m.skippedClassifier.Add(1)
}

// Snapshot returns a copy of the current counter values.
func (m *AutoDesignMetrics) Snapshot() storage.AutoDesignStatus {
	return storage.AutoDesignStatus{
		TriggeredHeuristic:  m.triggeredHeuristic.Load(),
		SkippedHeuristic:    m.skippedHeuristic.Load(),
		TriggeredClassifier: m.triggeredClassifier.Load(),
		SkippedClassifier:   m.skippedClassifier.Load(),
		ClassifierFailed:    m.classifierFailed.Load(),
	}
}

// autoDesignStatusForResponse returns a populated AutoDesignStatus when
// auto-design is effectively enabled (globally, or by at least one
// registered repo). Returns nil otherwise so the JSON omits the field.
func (s *Server) autoDesignStatusForResponse() *storage.AutoDesignStatus {
	cfg := s.autoDesignConfig()
	enabled := cfg != nil && (cfg.AutoDesignReview.Enabled || cfg.AutoDesignReview.HookEnabled)

	if !enabled {
		s.startAutoDesignRepoScan()
		s.autoDesignScanMu.Lock()
		enabled = s.autoDesignScanEnabled
		s.autoDesignScanMu.Unlock()
	}

	if !enabled {
		return nil
	}
	snap := autoDesignMetrics.Snapshot()
	snap.Enabled = true
	return &snap
}

func (s *Server) startAutoDesignRepoScan() {
	s.autoDesignScanMu.Lock()
	defer s.autoDesignScanMu.Unlock()
	if !s.autoDesignScanStopped && !s.autoDesignScanRunning && (s.autoDesignScanAt.IsZero() || time.Since(s.autoDesignScanAt) >= autoDesignRepoScanTTL) {
		s.autoDesignScanRunning = true
		s.autoDesignScanDBWG.Add(1)
		go s.refreshAutoDesignRepoScan()
	}
}

func (s *Server) stopAutoDesignRepoScan() {
	s.autoDesignScanMu.Lock()
	s.autoDesignScanStopped = true
	s.autoDesignScanMu.Unlock()
	// Join database access before its owner closes SQLite. Repo config can
	// stall in git, so the remaining filesystem scan stays detached.
	s.autoDesignScanDBWG.Wait()
}

func (s *Server) refreshAutoDesignRepoScan() {
	repos, err := s.db.ListRepos()
	s.autoDesignScanDBWG.Done()
	enabled := err == nil && anyRepoEnablesAutoDesign(repos)
	s.autoDesignScanMu.Lock()
	defer s.autoDesignScanMu.Unlock()
	s.autoDesignScanRunning = false
	if err == nil {
		s.autoDesignScanEnabled = enabled
		s.autoDesignScanAt = time.Now()
	}
}

func anyRepoEnablesAutoDesign(repos []storage.Repo) bool {
	for _, r := range repos {
		repoCfg, _ := config.LoadRepoConfig(r.RootPath)
		if config.AutoDesignEnabledFromConfig(repoCfg, nil) ||
			config.AutoDesignHookEnabledFromConfig(repoCfg, nil) {
			return true
		}
	}
	return false
}

// maybeDispatchAutoDesign decides whether to enqueue a follow-up design
// review (or a classify job) for the just-enqueued primary review job.
// Opportunistic: errors are logged but never bubble up to the caller's HTTP
// response.
func (s *Server) maybeDispatchAutoDesign(ctx context.Context, parent *storage.ReviewJob, rangeMessage *string) error {
	cfg := s.autoDesignConfig()
	if !autoDesignEnabledForSource(parent.RepoPath, parent.Source, cfg) {
		return nil
	}

	if parent.GitRef != "dirty" && parent.CommitID != nil {
		c, err := s.db.GetCommitByID(*parent.CommitID)
		if err == nil && c != nil {
			if has, err := s.db.HasAutoDesignSlotForCommit(parent.RepoID, c.SHA); err == nil && has {
				return nil
			}
		}
	}

	h := config.ResolveAutoDesignHeuristics(parent.RepoPath, cfg)
	if err := h.Validate(); err != nil {
		log.Printf("auto-design: invalid heuristics config for %s, skipping dispatch: %v", parent.RepoPath, err)
		return nil
	}

	in, err := autoDesignInput(ctx, parent, cfg, rangeMessage)
	if err != nil {
		log.Printf("auto-design: incomplete inputs for %s, deferring to classifier: %v", parent.GitRef, err)
		return s.enqueueClassifyJob(parent)
	}
	d, err := autotype.Classify(ctx, in, h, autotype.ErrOnClassifier{})
	switch {
	case err == nil && d.Method == autotype.MethodHeuristic:
		autoDesignMetrics.RecordHeuristic(d.Run)
		if d.Run {
			return s.enqueueDesignFollowUp(parent)
		}
		return s.insertSkippedDesign(parent, d.Reason)
	case errors.Is(err, autotype.ErrNeedsClassifier):
		return s.enqueueClassifyJob(parent)
	default:
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			log.Printf("auto-design: context ended during heuristics (%v); skipping opportunistic work", err)
			return nil
		}
		log.Printf("auto-design: Classify error, skipping: %v", err)
		return s.insertSkippedDesign(parent, "auto-design: heuristic error")
	}
}

func autoDesignEnabledForSource(repoPath, source string, cfg *config.Config) bool {
	if config.ResolveAutoDesignEnabled(repoPath, cfg) {
		return true
	}
	return source == autoDesignHookSource && config.ResolveAutoDesignHookEnabled(repoPath, cfg)
}

// Classifier jobs have their own job type, so resolve the subject by ref.
func autoDesignInput(ctx context.Context, job *storage.ReviewJob, cfg *config.Config, rangeMessage *string) (autotype.Input, error) {
	in := autotype.Input{RepoPath: job.RepoPath, GitRef: job.GitRef}
	var err error
	if job.GitRef == "dirty" {
		in.Diff = derefString(job.DiffContent)
		in.ChangedFiles = job.DirtyFiles
		if len(in.ChangedFiles) == 0 && in.Diff != "" {
			in.ChangedFiles, err = git.PatchPaths(ctx, job.RepoPath, in.Diff)
		}
		return in, err
	}
	excludes := config.ResolveExcludePatterns(ctx, job.RepoPath, cfg, "design")
	if git.IsRange(job.GitRef) {
		in.Diff, err = git.GetRangeDiffCtx(ctx, job.RepoPath, job.GitRef, excludes...)
		if rangeMessage != nil {
			in.Message = *rangeMessage
		} else if commits, e := git.GetRangeCommitsCtx(ctx, job.RepoPath, job.GitRef); e == nil && len(commits) == 1 {
			in.Message = classifierCommitMessage(ctx, job.RepoPath, commits[0], "")
		}
	} else {
		in.Message = classifierCommitMessage(ctx, job.RepoPath, job.GitRef, job.CommitSubject)
		in.Diff, err = git.GetDiffCtx(ctx, job.RepoPath, job.GitRef, excludes...)
	}
	files, pathErr := git.DiffPathsCtx(ctx, job.RepoPath, job.GitRef, nil)
	in.ChangedFiles = files
	return in, errors.Join(err, pathErr)
}

func autoDesignOpts(parent *storage.ReviewJob) storage.EnqueueOpts {
	opts := storage.EnqueueOpts{RepoID: parent.RepoID, GitRef: parent.GitRef, Branch: parent.Branch, JobType: parent.JobType, ReviewType: "design", WorktreePath: parent.WorktreePath}
	if parent.GitRef == "dirty" {
		opts.DiffContent = derefString(parent.DiffContent)
		opts.DirtyFiles = parent.DirtyFiles
	} else {
		opts.CommitID = parent.CommitIDValue()
	}
	return opts
}

func (s *Server) enqueueClassifyJob(parent *storage.ReviewJob) error {
	opts := autoDesignOpts(parent)
	opts.JobType = storage.JobTypeClassify
	_, err := s.db.EnqueueAutoDesignJob(opts)
	return err
}

func (s *Server) enqueueDesignFollowUp(parent *storage.ReviewJob) error {
	opts := autoDesignOpts(parent)
	opts.Agent, opts.Model = resolveDesignAgent(parent.RepoPath, s.autoDesignConfig())
	_, err := s.db.EnqueueAutoDesignJob(opts)
	return err
}

// resolveDesignAgent returns the (agent, model) pair the auto-design follow-up
// should persist for execution. Workflow-specific design agents and backups
// stay strict, while generic defaults can auto-detect an installed agent like
// the normal blank-agent path.
func resolveDesignAgent(repoPath string, cfg *config.Config) (string, string) {
	repoCfg, _ := config.LoadRepoConfig(repoPath)
	return resolveDesignFollowUpAgentFromConfig(
		repoCfg, cfg, localAutoDesignReviewReasoning, "",
	)
}

func resolveDesignFollowUpAgentFromConfig(
	repoCfg *config.RepoConfig,
	cfg *config.Config,
	reasoning string,
	modelOverride string,
) (string, string) {
	resolution, err := agent.ResolveWorkflowConfigFromConfig(
		"", repoCfg, cfg, "design", reasoning)
	if err != nil || resolution.PreferredAgent == "" {
		designAgent, designModel := config.DesignAgentFromConfig(repoCfg, cfg)
		if modelOverride != "" {
			designModel = modelOverride
		}
		return agent.StorageNameFromConfig(designAgent, repoCfg, cfg), designModel
	}
	primary := resolution.PreferredAgent
	strictDesignAgent := config.HasWorkflowAgentOverrideFromConfig(
		repoCfg, cfg, "design", reasoning,
	) ||
		strings.TrimSpace(resolution.BackupAgent) != ""
	var chosen agent.Agent
	if strictDesignAgent {
		chosen, err = agent.GetPreferredOrBackupWithConfigFromConfig(
			repoCfg, primary, cfg, resolution.BackupAgent,
		)
	} else {
		chosen, err = agent.GetAvailableWithConfigFromConfig(repoCfg, primary, cfg)
	}
	if err != nil {
		// Nothing installed — fall back to the primary name anyway so
		// the row has a readable agent value, even if the worker will
		// error. Better than persisting the sentinel.
		return agent.StorageNameFromConfig(primary, repoCfg, cfg),
			resolution.ModelForSelectedAgent(primary, modelOverride)
	}
	chosenName := agent.StorageNameFromConfig(chosen.Name(), repoCfg, cfg)
	return chosenName, resolution.ModelForSelectedAgent(chosenName, modelOverride)
}

func (s *Server) insertSkippedDesign(parent *storage.ReviewJob, reason string) error {
	opts := autoDesignOpts(parent)
	return s.db.InsertSkippedDesignJob(storage.InsertSkippedDesignJobParams{
		RepoID: opts.RepoID, CommitID: opts.CommitID, GitRef: opts.GitRef, Branch: opts.Branch,
		DiffContent: opts.DiffContent, DirtyFiles: opts.DirtyFiles, WorktreePath: opts.WorktreePath,
		SkipReason: reason,
	})
}
