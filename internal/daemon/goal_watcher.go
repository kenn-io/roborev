package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	gitcmd "go.kenn.io/kit/git/cmd"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
)

type goalWatchInput struct {
	enabled  bool
	watch    []string
	snapshot goalreview.Snapshot
}

// Capturing 2,001 issues and 1,999 links from compact Kata list results took
// 85.0 and 76.7 seconds in two runs. The initial step limit is two minutes.
var goalWatchTimeout = 2 * time.Minute

func goalWatchStep(ctx context.Context, timeout time.Duration, label string, fn func(context.Context) error) (error, bool) {
	stepCtx, cancel := withWallClockTimeout(ctx, timeout)
	defer cancel()
	err := fn(stepCtx)
	if err != nil && ctx.Err() == nil && errors.Is(stepCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%s: gave up after %s", label, timeout), true
	}
	return err, false
}

type goalCheckout struct {
	root       string
	configRoot string
	err        error
}
type goalWatchDeps struct {
	checkouts func(context.Context) ([]goalCheckout, error)
	inspect   func(context.Context, goalCheckout) (goalWatchInput, error)
	pending   func(string, []string) ([]string, error)
	completed func(string, []string) (string, error)
	enqueue   func(context.Context, goalCheckout, goalreview.Snapshot) (string, error)
	report    func(string, error)
	timeout   func(goalCheckout) time.Duration
}
type goalWatcher struct {
	deps         goalWatchDeps
	fingerprints map[string]string
	errors       map[string]string
	timeouts     map[string]time.Duration
}

func newGoalWatcher(deps goalWatchDeps) *goalWatcher {
	return &goalWatcher{deps: deps, fingerprints: map[string]string{}, errors: map[string]string{}, timeouts: map[string]time.Duration{}}
}

func (w *goalWatcher) poll(ctx context.Context) {
	checkouts, err := w.deps.checkouts(ctx)
	if err != nil {
		w.report("", err)
		return
	}
	w.report("", nil)
	seen := map[string]bool{}
	completeDiscovery := true
	for _, checkout := range checkouts {
		root := checkout.root
		if ctx.Err() != nil {
			return
		}
		seen[root] = true
		err := checkout.err
		if err != nil {
			completeDiscovery = false
		}
		if err == nil {
			limit := time.Duration(config.ResolveJobTimeoutFromConfig(nil, nil)) * time.Minute
			if w.deps.timeout != nil {
				limit = w.deps.timeout(checkout)
			}
			timeout := goalWatchTimeout
			if previous := w.timeouts[root]; previous > timeout {
				timeout = previous
			}
			timeout = min(timeout, limit)
			var timedOut bool
			err, timedOut = goalWatchStep(ctx, timeout, fmt.Sprintf("goal review for %s", root), func(ctx context.Context) error {
				return w.pollCheckout(ctx, checkout)
			})
			if timedOut {
				if timeout >= limit/2 {
					w.timeouts[root] = limit
				} else {
					w.timeouts[root] = 2 * timeout
				}
			} else if err == nil {
				delete(w.timeouts, root)
			}
		}
		w.report(root, err)
	}
	for root := range w.fingerprints {
		if !seen[root] {
			delete(w.fingerprints, root)
		}
	}
	for root := range w.errors {
		if !seen[root] {
			delete(w.errors, root)
		}
	}
	if completeDiscovery {
		for root := range w.timeouts {
			if !seen[root] {
				delete(w.timeouts, root)
			}
		}
	}
}

func (w *goalWatcher) pollCheckout(ctx context.Context, checkout goalCheckout) error {
	root := checkout.root
	input, err := w.deps.inspect(ctx, checkout)
	if err != nil {
		return err
	}
	if !input.enabled || len(input.watch) == 0 {
		delete(w.fingerprints, root)
		return nil
	}
	if _, loaded := w.fingerprints[root]; !loaded {
		completed, err := w.deps.completed(root, input.watch)
		if err != nil {
			return err
		}
		w.fingerprints[root] = completed
	}
	hash := input.snapshot.WatchID(input.watch)
	if hash == w.fingerprints[root] {
		return nil
	}
	pending, err := w.deps.pending(root, input.watch)
	if err != nil {
		return err
	}
	if slices.Contains(pending, hash) {
		w.fingerprints[root] = hash
		return nil
	}
	if len(pending) > 0 {
		return nil
	}
	admitted, err := w.deps.enqueue(ctx, checkout, input.snapshot)
	if err != nil {
		return err
	}
	w.fingerprints[root] = admitted
	return nil
}

func (w *goalWatcher) report(root string, err error) {
	if err == nil {
		delete(w.errors, root)
		return
	}
	if message := err.Error(); message != w.errors[root] {
		w.errors[root] = message
		w.deps.report(root, err)
	}
}

func (w *goalWatcher) run(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		w.poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) goalCheckouts(ctx context.Context) ([]goalCheckout, error) {
	repos, err := s.db.ListRepos()
	if err != nil {
		return nil, err
	}
	checkouts := []goalCheckout{}
	seen := map[string]bool{}
	for _, repo := range repos {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := os.Stat(repo.RootPath); os.IsNotExist(err) {
			continue
		}
		repoConfig, err := config.LoadRepoConfig(repo.RootPath)
		if err != nil {
			checkouts = append(checkouts, goalCheckout{root: repo.RootPath, err: err})
			continue
		}
		cfg := config.ResolveGoalReview(repoConfig)
		if !cfg.Enabled || len(cfg.Watch) == 0 {
			continue
		}
		var out []byte
		err, _ = goalWatchStep(ctx, goalWatchTimeout, fmt.Sprintf("list goal review checkouts in %s", repo.RootPath), func(ctx context.Context) error {
			runner := gitcmd.Runner{DisableSafeDirectoryForward: true, AcceptSuccessfulWaitDelay: true}
			var err error
			out, err = runner.Output(ctx, "", "-C", repo.RootPath, "worktree", "list", "--porcelain", "-z")
			if err != nil {
				return fmt.Errorf("list goal review checkouts in %s: %w", repo.RootPath, err)
			}
			return nil
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			checkouts = append(checkouts, goalCheckout{root: repo.RootPath, err: err})
			continue
		}
		for block := range strings.SplitSeq(string(out), "\x00\x00") {
			if slices.Contains(strings.Split(block, "\x00"), "bare") || strings.Contains(block, "\x00prunable") {
				continue
			}
			first, _, _ := strings.Cut(block, "\x00")
			if root, ok := strings.CutPrefix(first, "worktree "); ok {
				if info, err := os.Stat(root); err == nil && info.IsDir() {
					root = filepath.Clean(root)
					if !seen[root] {
						checkouts = append(checkouts, goalCheckout{root: root, configRoot: filepath.Clean(repo.RootPath)})
						seen[root] = true
					}
				}
			}
		}
	}
	slices.SortFunc(checkouts, func(a, b goalCheckout) int {
		return strings.Compare(a.root, b.root)
	})
	return checkouts, nil
}

func (s *Server) goalPending(root string, watch []string) ([]string, error) {
	pending := []string{}
	for _, status := range []string{"queued", "running"} {
		jobs, err := s.db.ListJobs(status, "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview), storage.WithoutPrompt())
		if err != nil {
			return nil, err
		}
		for _, job := range jobs {
			if job.Source == "goal_gate" {
				continue
			}
			checkout := job.RepoPath
			if job.WorktreePath != "" {
				checkout = job.WorktreePath
			}
			if filepath.Clean(checkout) == filepath.Clean(root) {
				snapshot, err := goalreview.ParseSnapshot(job.Prompt)
				if err != nil {
					return nil, fmt.Errorf("parse pending goal review %d snapshot: %w", job.ID, err)
				}
				if snapshot.ID() != job.GitRef {
					return nil, fmt.Errorf("pending goal review %d snapshot digest mismatch", job.ID)
				}
				pending = append(pending, snapshot.WatchID(watch))
			}
		}
	}
	return pending, nil
}

func (s *Server) goalCompleted(root string, watch []string) (string, error) {
	job, err := s.db.LatestCompletedGoalReview(filepath.Clean(root))
	if err != nil || job == nil {
		return "", err
	}
	snapshot, err := goalreview.ParseSnapshot(job.Prompt)
	if err != nil {
		return "", fmt.Errorf("parse completed goal review %d snapshot: %w", job.ID, err)
	}
	if snapshot.ID() != job.GitRef {
		return "", fmt.Errorf("completed goal review %d snapshot digest mismatch", job.ID)
	}
	return snapshot.WatchID(watch), nil
}

func (s *Server) startGoalWatcher(ctx context.Context) {
	s.goalWatchMu.Lock()
	defer s.goalWatchMu.Unlock()
	if s.goalWatchCancel != nil {
		return
	}
	watchCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.goalWatchCancel = cancel
	s.goalWatchDone = done
	watcher := s.newGoalWatcher()
	go func() { defer close(done); watcher.run(watchCtx) }()
}

func (s *Server) newGoalWatcher() *goalWatcher {
	return newGoalWatcher(goalWatchDeps{
		checkouts: s.goalCheckouts,
		inspect: func(ctx context.Context, checkout goalCheckout) (goalWatchInput, error) {
			repo, err := config.LoadRepoConfig(checkout.configRoot)
			if err != nil {
				return goalWatchInput{}, err
			}
			cfg := config.ResolveGoalReview(repo)
			input := goalWatchInput{enabled: cfg.Enabled, watch: cfg.Watch}
			if !cfg.Enabled || len(cfg.Watch) == 0 {
				return input, nil
			}
			selection, err := goalreview.Select(repo, nil, nil)
			if err != nil {
				return input, err
			}
			input.snapshot, err = goalreview.Capture(ctx, checkout.root, selection, kata.NewCLIClient(checkout.configRoot))
			if errors.Is(err, goalreview.ErrNoSpecs) {
				return goalWatchInput{}, nil
			}
			return input, err
		},
		pending:   s.goalPending,
		completed: s.goalCompleted,
		enqueue: func(ctx context.Context, checkout goalCheckout, snapshot goalreview.Snapshot) (string, error) {
			output, err := s.enqueueGoalReviewWithConfig(ctx, EnqueueRequest{RepoPath: checkout.root, ReviewType: config.ReviewTypeGoal, Source: "goal_watch"}, checkout.configRoot, &snapshot)
			if err != nil {
				return "", err
			}
			if output.Status != 201 {
				return "", fmt.Errorf("enqueue goal review: %v", output.Body)
			}
			created, ok := output.Body.(EnqueueCreatedResponse)
			if !ok || created.ReviewJob == nil {
				return "", fmt.Errorf("unexpected goal enqueue response")
			}
			repo, err := config.LoadRepoConfig(checkout.configRoot)
			if err != nil {
				return "", err
			}
			return snapshot.WatchID(config.ResolveGoalReview(repo).Watch), nil
		},
		report: s.reportGoalWatchError,
		timeout: func(checkout goalCheckout) time.Duration {
			minutes := config.ResolveJobTimeout(checkout.configRoot, s.configWatcher.Config())
			return time.Duration(min(int64(minutes), int64(math.MaxInt64)/int64(time.Minute))) * time.Minute
		},
	})
}

func (s *Server) stopGoalWatcher() {
	s.goalWatchMu.Lock()
	cancel, done := s.goalWatchCancel, s.goalWatchDone
	s.goalWatchCancel = nil
	s.goalWatchDone = nil
	s.goalWatchMu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

func (s *Server) reportGoalWatchError(root string, err error) {
	log.Printf("goal watcher: %v", err)
	if s.errorLog != nil {
		s.errorLog.LogError("goal_watcher", err.Error(), 0)
	}
	s.broadcaster.Broadcast(Event{Type: "goal_review.watch_error", TS: time.Now(), Repo: root, Error: err.Error()})
}
