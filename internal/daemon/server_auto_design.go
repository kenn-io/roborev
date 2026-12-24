package daemon

import (
	"context"
	"errors"
	"log"
	"time"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/review/autotype"
	"go.kenn.io/roborev/internal/storage"
)

// Repo config has no watcher, and scanning worktrees can spawn git per repo.
const autoDesignRepoScanTTL = 30 * time.Second

const (
	autoDesignHookSource = "post_commit"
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
	snap := workerpool.DesignMetrics.Snapshot()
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
func (s *Server) maybeDispatchAutoDesign(ctx context.Context, parent *storage.ReviewJob) error {
	cfg := s.autoDesignConfig()
	configPath := daemonapi.GoalReviewConfigRepoPath(parent)
	if !autoDesignEnabledForSource(configPath, parent.Source, cfg) {
		return nil
	}

	if parent.CommitID != nil {
		c, err := s.db.GetCommitByID(*parent.CommitID)
		if err == nil && c != nil {
			if has, err := s.db.HasAutoDesignSlotForCommit(parent.RepoID, c.SHA); err == nil && has {
				return nil
			}
		}
	}

	h := config.ResolveAutoDesignHeuristics(configPath, cfg)
	if err := h.Validate(); err != nil {
		log.Printf("auto-design: invalid heuristics config for %s, skipping dispatch: %v", configPath, err)
		return nil
	}

	// Resolve heuristic inputs. Per spec policy, git-lookup failures
	// on a real-commit review must degrade to classifier-ambiguous,
	// NOT to a heuristic skip decision that an empty diff would
	// naturally produce (MinDiffLines would treat 0 lines as
	// "trivial"). When DiffContent is already provided inline (dirty
	// review) or JobType isn't a single-commit review, skip git
	// entirely — the caller carries what we need and git-based
	// file/diff lookup doesn't apply.
	diff := events.DerefString(parent.DiffContent)
	var files []string
	if diff == "" && parent.JobType == storage.JobTypeReview && parent.GitRef != "" && parent.GitRef != "dirty" {
		inputsIncomplete := false
		var err error
		diff, err = git.GetDiffCtx(ctx, parent.RepoPath, parent.GitRef)
		if err != nil {
			log.Printf("auto-design: git.GetDiff(%s) failed, deferring to classifier: %v", parent.GitRef, err)
			inputsIncomplete = true
			diff = ""
		}
		if !inputsIncomplete {
			files, err = git.GetFilesChangedCtx(ctx, parent.RepoPath, parent.GitRef)
			if err != nil {
				log.Printf("auto-design: git.GetFilesChanged(%s) failed, deferring to classifier: %v", parent.GitRef, err)
				inputsIncomplete = true
				files = nil
			}
		}
		if inputsIncomplete {
			return s.enqueueClassifyJob(parent)
		}
	}

	in := autotype.Input{
		RepoPath:     parent.RepoPath,
		GitRef:       parent.GitRef,
		Diff:         diff,
		Message:      reviewplan.ClassifierCommitMessage(ctx, parent.RepoPath, parent.GitRef, parent.CommitSubject),
		ChangedFiles: files,
	}

	d, err := autotype.Classify(ctx, in, h, autotype.ErrOnClassifier{})
	switch {
	case err == nil && d.Method == autotype.MethodHeuristic:
		workerpool.DesignMetrics.RecordHeuristic(d.Run)
		if d.Run {
			return s.enqueueDesignFollowUp(parent, configPath)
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

func (s *Server) enqueueClassifyJob(parent *storage.ReviewJob) error {
	_, err := s.db.EnqueueAutoDesignJob(storage.EnqueueOpts{
		RepoID:       parent.RepoID,
		CommitID:     parent.CommitIDValue(),
		GitRef:       parent.GitRef,
		Branch:       parent.Branch,
		WorktreePath: parent.WorktreePath,
		JobType:      storage.JobTypeClassify,
		ReviewType:   "design",
	})
	return err
}

func (s *Server) enqueueDesignFollowUp(parent *storage.ReviewJob, configPath string) error {
	cfg := s.autoDesignConfig()
	designAgent, designModel := resolveDesignAgent(configPath, cfg)
	_, err := s.db.EnqueueAutoDesignJob(storage.EnqueueOpts{
		RepoID:       parent.RepoID,
		CommitID:     parent.CommitIDValue(),
		GitRef:       parent.GitRef,
		Branch:       parent.Branch,
		WorktreePath: parent.WorktreePath,
		Agent:        designAgent,
		Model:        designModel,
		JobType:      storage.JobTypeReview,
		ReviewType:   "design",
	})
	return err
}

// resolveDesignAgent returns the (agent, model) pair the auto-design follow-up
// should persist for execution. Workflow-specific design agents and backups
// stay strict, while generic defaults can auto-detect an installed agent like
// the normal blank-agent path.
func resolveDesignAgent(repoPath string, cfg *config.Config) (string, string) {
	repoCfg, _ := config.LoadRepoConfig(repoPath)
	return reviewplan.ResolveDesignFollowUpAgentFromConfig(
		repoCfg, cfg, workerpool.LocalAutoDesignReviewReasoning, "",
	)
}

func (s *Server) insertSkippedDesign(parent *storage.ReviewJob, reason string) error {
	return s.db.InsertSkippedDesignJob(storage.InsertSkippedDesignJobParams{
		RepoID:       parent.RepoID,
		CommitID:     parent.CommitIDValue(),
		GitRef:       parent.GitRef,
		Branch:       parent.Branch,
		SkipReason:   reason,
		WorktreePath: parent.WorktreePath,
	})
}
