package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
)

type goalWatchInput struct {
	enabled  bool
	watch    []string
	snapshot goalreview.Snapshot
}
type goalCheckout struct {
	root       string
	configRoot string
	err        error
}
type pendingGoal struct {
	hash string
	id   int64
}
type goalRetry struct {
	id      int64
	attempt int
}

type goalWatchDeps struct {
	checkouts func(context.Context) ([]goalCheckout, error)
	inspect   func(context.Context, goalCheckout) (goalWatchInput, error)
	pending   func(string, []string) ([]pendingGoal, error)
	job       func(context.Context, int64) (*storage.ReviewJob, error)
	succeeded func(string, string) (bool, error)
	completed func(string, []string) (string, error)
	enqueue   func(context.Context, goalCheckout, goalreview.Snapshot) (pendingGoal, error)
	report    func(string, error)
}
type goalWatcher struct {
	deps         goalWatchDeps
	fingerprints map[string]string
	retries      map[string]goalRetry
	errors       map[string]string
}

func newGoalWatcher(deps goalWatchDeps) *goalWatcher {
	return &goalWatcher{deps: deps, fingerprints: map[string]string{}, retries: map[string]goalRetry{}, errors: map[string]string{}}
}

func (w *goalWatcher) poll(ctx context.Context) {
	checkouts, err := w.deps.checkouts(ctx)
	if err != nil {
		w.report("", err)
		return
	}
	w.report("", nil)
	seen := map[string]bool{}
	for _, checkout := range checkouts {
		root := checkout.root
		if ctx.Err() != nil {
			return
		}
		seen[root] = true
		err := checkout.err
		if err == nil {
			err = w.pollCheckout(ctx, checkout)
		}
		w.report(root, err)
	}
	for root := range w.fingerprints {
		if !seen[root] {
			delete(w.fingerprints, root)
			delete(w.retries, root)
		}
	}
	for root := range w.errors {
		if !seen[root] {
			delete(w.errors, root)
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
		delete(w.retries, root)
		return nil
	}
	hash := input.snapshot.WatchID(input.watch)
	var pending []pendingGoal
	if _, loaded := w.fingerprints[root]; !loaded {
		pending, err = w.deps.pending(root, input.watch)
		if err != nil {
			return err
		}
		for _, item := range pending {
			if item.hash == hash && item.id != 0 {
				w.track(root, item, 1)
				return nil
			}
		}
		completed, err := w.deps.completed(root, input.watch)
		if err != nil {
			return err
		}
		w.fingerprints[root] = completed
	}
	attempt := 1
	if hash == w.fingerprints[root] {
		attempt, err = w.retryAttempt(ctx, root, input.snapshot.ID())
		if err != nil || attempt == 0 {
			return err
		}
	}
	if pending == nil {
		pending, err = w.deps.pending(root, input.watch)
		if err != nil {
			return err
		}
	}
	for _, item := range pending {
		if item.hash == hash {
			w.track(root, item, attempt)
			return nil
		}
	}
	if len(pending) > 0 {
		return nil
	}
	admitted, err := w.deps.enqueue(ctx, checkout, input.snapshot)
	if err != nil {
		return err
	}
	w.track(root, admitted, attempt)
	return nil
}

func (w *goalWatcher) track(root string, item pendingGoal, attempt int) {
	w.fingerprints[root] = item.hash
	if attempt == 1 {
		delete(w.retries, root)
	}
	if item.id != 0 {
		w.retries[root] = goalRetry{id: item.id, attempt: attempt}
	}
}

func (w *goalWatcher) retryAttempt(ctx context.Context, root, currentRef string) (int, error) {
	retry, ok := w.retries[root]
	if !ok {
		return 0, nil
	}
	job, err := w.deps.job(ctx, retry.id)
	if err != nil {
		return 0, err
	}
	if job == nil || job.Status != storage.JobStatusFailed {
		if job == nil || (job.Status != storage.JobStatusQueued && job.Status != storage.JobStatusRunning) {
			delete(w.retries, root)
		}
		return 0, nil
	}
	if review.DefaultRetrySchedule.GenuineExhausted(retry.attempt) {
		delete(w.retries, root)
		return 0, fmt.Errorf("goal review retries exhausted after %d attempts for %s, job %d", retry.attempt, root, job.ID)
	}
	if job.FinishedAt == nil || time.Since(*job.FinishedAt) < review.DefaultRetrySchedule.NextDelay(retry.attempt) {
		return 0, nil
	}
	succeeded, err := w.deps.succeeded(root, currentRef)
	if err != nil {
		return 0, err
	}
	if succeeded {
		delete(w.retries, root)
		return 0, nil
	}
	return retry.attempt + 1, nil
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
	states, err := s.db.RepoReviewStates(ctx)
	if err != nil {
		return nil, err
	}
	checkouts := []goalCheckout{}
	seen := map[string]bool{}
	for _, repo := range repos {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if repoReviewState(states, repo) == storage.RepoReviewsRemoved {
			continue
		}
		if _, err := os.Stat(repo.RootPath); os.IsNotExist(err) {
			continue
		}
		repoConfig, err := s.repoConfigs.Load(ctx, repo.RootPath)
		if err != nil {
			checkouts = append(checkouts, goalCheckout{root: repo.RootPath, err: err})
			continue
		}
		cfg := config.ResolveGoalReview(repoConfig)
		if !cfg.Enabled || len(cfg.Watch) == 0 {
			continue
		}
		cmd := daemonapi.HiddenCommand(ctx, "git", "-C", repo.RootPath, "worktree", "list", "--porcelain", "-z")
		out, err := cmd.Output()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			checkouts = append(checkouts, goalCheckout{root: repo.RootPath, err: fmt.Errorf("list goal review checkouts: %w", err)})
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

func goalJobMatches(job storage.ReviewJob, root string) bool {
	checkout := job.RepoPath
	if job.WorktreePath != "" {
		checkout = job.WorktreePath
	}
	return job.Source != "goal_gate" && filepath.Clean(checkout) == filepath.Clean(root)
}

func (s *Server) goalSucceeded(root, ref string) (bool, error) {
	jobs, err := listing.ListJobs(s.db, "done", "", 0, 0, storage.WithGitRef(ref), storage.WithJobType(storage.JobTypeGoalReview), storage.WithoutPrompt())
	if err != nil {
		return false, err
	}
	for _, job := range jobs {
		if goalJobMatches(job, root) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) goalPending(root string, watch []string) ([]pendingGoal, error) {
	pending := []pendingGoal{}
	for _, status := range []string{"queued", "running"} {
		jobs, err := listing.ListJobs(s.db, status, "", 0, 0, storage.WithJobType(storage.JobTypeGoalReview), storage.WithoutPrompt())
		if err != nil {
			return nil, err
		}
		for _, job := range jobs {
			if goalJobMatches(job, root) {
				snapshot, err := goalreview.ParseSnapshot(job.Prompt)
				if err != nil {
					return nil, fmt.Errorf("parse pending goal review %d snapshot: %w", job.ID, err)
				}
				if snapshot.ID() != job.GitRef {
					return nil, fmt.Errorf("pending goal review %d snapshot digest mismatch", job.ID)
				}
				item := pendingGoal{hash: snapshot.WatchID(watch)}
				if job.Source == "goal_watch" {
					item.id = job.ID
				}
				pending = append(pending, item)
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
			repo, err := s.repoConfigs.Load(ctx, checkout.configRoot)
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
			input.snapshot, err = goalreview.Capture(ctx, checkout.root, selection, kata.NewFromConfig(checkout.configRoot, s.configWatcher.Config()))
			if errors.Is(err, goalreview.ErrNoSpecs) {
				return goalWatchInput{}, nil
			}
			return input, err
		},
		pending:   s.goalPending,
		job:       s.db.GetJobByIDContext,
		succeeded: s.goalSucceeded,
		completed: s.goalCompleted,
		enqueue: func(ctx context.Context, checkout goalCheckout, snapshot goalreview.Snapshot) (pendingGoal, error) {
			if s.isSyncRecoveryHeld() {
				return pendingGoal{}, nil
			}
			s.settingsMu.Lock()
			defer s.settingsMu.Unlock()
			state, err := s.db.RepoReviewState(ctx, checkout.configRoot)
			if err != nil {
				return pendingGoal{}, err
			}
			if state == storage.RepoReviewsRemoved {
				return pendingGoal{}, nil
			}
			output, err := s.enqueueGoalReviewWithConfig(ctx, daemonapi.EnqueueRequest{RepoPath: checkout.root, ReviewType: config.ReviewTypeGoal, Source: "goal_watch"}, checkout.configRoot, &snapshot)
			if err != nil {
				return pendingGoal{}, err
			}
			if output.Status != 201 {
				return pendingGoal{}, fmt.Errorf("enqueue goal review: %v", output.Body)
			}
			created, ok := output.Body.(daemonapi.EnqueueCreatedResponse)
			if !ok || created.ReviewJob == nil {
				return pendingGoal{}, fmt.Errorf("unexpected goal enqueue response")
			}
			repo, err := config.LoadRepoConfig(checkout.configRoot)
			if err != nil {
				return pendingGoal{}, err
			}
			return pendingGoal{hash: snapshot.WatchID(config.ResolveGoalReview(repo).Watch), id: created.ID}, nil
		},
		report: s.reportGoalWatchError,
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
	s.broadcaster.Broadcast(daemonapi.Event{Type: "goal_review.watch_error", TS: time.Now(), Repo: root, Error: err.Error()})
}
