package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"path"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/prompt/analyze"
	"go.kenn.io/roborev/internal/review/autotype"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
)

type analysisScheduler struct {
	server                *Server
	lastRun               map[int64]time.Time
	testHookBeforeEnqueue func()
	// openCommit replaces openGitCommit in tests about scheduling, not Git.
	openCommit func(ctx context.Context, root string) (scheduledCommit, error)
}

// scheduledCommit is the commit whose files the scheduler considers.
type scheduledCommit interface {
	SHA() string
	List(ctx context.Context) ([]git.TreeBlob, error)
	Check(ctx context.Context, oids []string, limit int) (missing, large map[string]bool, err error)
	Binary(ctx context.Context, paths []string) (map[string]bool, error)
	Contents(ctx context.Context) (blobContents, error)
}

type blobContents interface {
	Read(oid string) ([]byte, error)
	Close() error
}

// gitCommit reads a commit from a repository with Git.
type gitCommit struct{ root, sha string }

func openGitCommit(ctx context.Context, root string) (scheduledCommit, error) {
	sha, err := git.ResolveCommitCtx(ctx, root, "HEAD")
	return gitCommit{root, sha}, err
}

func (c gitCommit) SHA() string { return c.sha }

func (c gitCommit) List(ctx context.Context) ([]git.TreeBlob, error) {
	return git.ListRefFiles(ctx, c.root, c.sha)
}

func (c gitCommit) Check(ctx context.Context, oids []string, limit int) (missing, large map[string]bool, err error) {
	return git.CheckBlobs(ctx, c.root, oids, limit)
}

func (c gitCommit) Binary(ctx context.Context, paths []string) (map[string]bool, error) {
	return git.BinaryAttributes(ctx, c.root, c.sha, paths)
}

func (c gitCommit) Contents(ctx context.Context) (blobContents, error) {
	return git.NewBlobReader(ctx, c.root)
}

func (s *Server) startAnalysisScheduler(ctx context.Context) {
	scheduler := &analysisScheduler{server: s, lastRun: map[int64]time.Time{}}
	s.scheduleMu.Lock()
	defer s.scheduleMu.Unlock()
	if s.scheduleCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.scheduleCancel, s.scheduleDone = cancel, done
	go func() { defer close(done); scheduler.run(ctx) }()
}

func (s *Server) stopAnalysisScheduler() {
	s.scheduleMu.Lock()
	cancel, done := s.scheduleCancel, s.scheduleDone
	s.scheduleCancel, s.scheduleDone = nil, nil
	s.scheduleMu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

func (w *analysisScheduler) run(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		w.poll(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *analysisScheduler) poll(ctx context.Context, now time.Time) {
	if w.server.isSyncRecoveryHeld() {
		return
	}
	repos, err := w.server.db.ListRepos()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("analysis scheduler: %v", err)
		}
		return
	}
	// Enqueue rechecks the state under the settings lock, so a state that
	// changes during the pass cannot enqueue into a removed repository.
	states, err := w.server.db.RepoReviewStates(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("analysis scheduler: %v", err)
		}
		return
	}
	global := w.server.configWatcher.Config()
	for _, repo := range repos {
		if ctx.Err() != nil {
			return
		}
		if repoReviewState(states, repo) == storage.RepoReviewsRemoved {
			continue
		}
		if err := w.pollRepo(ctx, repo, global, now); err != nil && ctx.Err() == nil {
			log.Printf("analysis scheduler %s: %v", repo.RootPath, err)
		}
	}
}

func (w *analysisScheduler) pollRepo(ctx context.Context, repo storage.Repo, global *config.Config, now time.Time) error {
	w.server.scheduleRetryMu.Lock()
	defer w.server.scheduleRetryMu.Unlock()
	repoCfg, err := w.server.repoConfigs.Load(ctx, repo.RootPath)
	if err != nil {
		return err
	}
	if repoCfg == nil {
		repoCfg = &config.RepoConfig{}
	}
	schedule, err := config.ResolveSchedule(global.Schedule, repoCfg.Schedule)
	if err != nil {
		return err
	}
	retry, err := w.pruneRetry(ctx, repo.ID, schedule.Types)
	if err != nil || !schedule.Enabled {
		return err
	}
	return w.runRepo(ctx, repo, repoCfg, global.ForRepo(repo.RootPath), schedule, retry, now)
}

func (w *analysisScheduler) runRepo(ctx context.Context, repo storage.Repo, repoCfg *config.RepoConfig, global *config.Config, schedule config.Schedule, entries []storage.AnalysisScheduleEntry, now time.Time) error {
	last, loaded := w.lastRun[repo.ID]
	if !loaded {
		var err error
		last, err = w.server.db.AnalysisScheduleLastRun(ctx, repo.ID)
		if err != nil {
			return err
		}
		w.lastRun[repo.ID] = last
	}
	rollover := last.IsZero() || now.Sub(last) >= schedule.Interval
	var watched []storage.AnalysisScheduleEntry
	only := map[string][]string{}
	blocked := map[string]map[string]bool{}
	for _, entry := range entries {
		if entry.Job != 0 {
			job, err := w.server.db.GetJobByIDContext(ctx, entry.Job)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			switch job.Status {
			case storage.JobStatusQueued, storage.JobStatusRunning:
				watched = append(watched, entry)
				continue
			case storage.JobStatusFailed:
				if !rollover {
					watched = append(watched, entry)
					if blocked[entry.Type] == nil {
						blocked[entry.Type] = map[string]bool{}
					}
					for _, name := range entry.Files {
						blocked[entry.Type][name] = true
					}
					continue
				}
			default:
				continue
			}
		}
		files, exists := only[entry.Type]
		if !exists {
			only[entry.Type] = entry.Files
		} else if files == nil || entry.Files == nil {
			only[entry.Type] = nil
		} else {
			only[entry.Type] = append(files, entry.Files...)
		}
	}
	var errs []error
	if !rollover && len(only) > 0 {
		retrySchedule := schedule
		retrySchedule.Types = nil
		for _, typ := range schedule.Types {
			if _, ok := only[typ]; ok {
				retrySchedule.Types = append(retrySchedule.Types, typ)
			}
		}
		result, err := w.scheduleRepo(ctx, repo, repoCfg, global, retrySchedule, only, nil, blocked)
		if result == nil {
			for _, typ := range retrySchedule.Types {
				result = append(result, storage.AnalysisScheduleEntry{Type: typ, Files: only[typ]})
			}
		}
		watched = append(watched, result...)
		errs = append(errs, err)
	}
	if err := w.server.db.SetAnalysisScheduleRetry(ctx, repo.ID, watched); err != nil {
		return errors.Join(append(errs, err)...)
	}
	if !rollover {
		return errors.Join(errs...)
	}
	result, err := w.scheduleRepo(ctx, repo, repoCfg, global, schedule, nil, only, nil)
	if result == nil {
		for _, typ := range schedule.Types {
			result = append(result, storage.AnalysisScheduleEntry{Type: typ})
		}
	}
	watched = append(watched, result...)
	errs = append(errs, err)
	if err := w.server.db.SetAnalysisScheduleRetry(ctx, repo.ID, watched); err != nil {
		return errors.Join(append(errs, err)...)
	}
	if setErr := w.server.db.SetAnalysisScheduleLastRun(ctx, repo.ID, now); setErr != nil {
		return errors.Join(append(errs, setErr)...)
	}
	w.lastRun[repo.ID] = now
	return errors.Join(errs...)
}

// pruneRetry drops watched entries for types outside the schedule.
func (w *analysisScheduler) pruneRetry(ctx context.Context, repoID int64, types []string) ([]storage.AnalysisScheduleEntry, error) {
	saved, err := w.server.db.AnalysisScheduleRetry(ctx, repoID)
	if err != nil {
		return nil, err
	}
	kept := slices.DeleteFunc(slices.Clone(saved), func(entry storage.AnalysisScheduleEntry) bool { return !slices.Contains(types, entry.Type) })
	if len(kept) == len(saved) {
		return kept, nil
	}
	return kept, w.server.db.SetAnalysisScheduleRetry(ctx, repoID, kept)
}

type changeSet struct {
	all   bool
	paths map[string]struct{}
}

type analysisCandidate struct {
	path   string
	oid    string
	due    map[string]bool
	oldest time.Time
}

// scheduleRepo returns watched jobs and failed enqueues. A nil result means the pass failed before enqueueing.
func (w *analysisScheduler) scheduleRepo(ctx context.Context, repo storage.Repo, repoCfg *config.RepoConfig, global *config.Config, schedule config.Schedule, only, pendingRetry map[string][]string, blocked map[string]map[string]bool) ([]storage.AnalysisScheduleEntry, error) {
	open := w.openCommit
	if open == nil {
		open = openGitCommit
	}
	commit, err := open(ctx, repo.RootPath)
	if err != nil {
		return nil, fmt.Errorf("scheduled repository unavailable: %w", err)
	}
	head := commit.SHA()
	tree, err := commit.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("scheduled repository unavailable: %w", err)
	}
	candidates, err := scheduleCandidates(tree, schedule.Paths)
	if err != nil {
		return nil, err
	}
	entries := []storage.AnalysisScheduleEntry{}
	usable := make(map[string]bool)
	var errs []error
	for _, typ := range schedule.Types {
		resolved, err := config.ResolveAnalyzeConfigFromConfig("", "", "", repoCfg, global, typ, analyze.Workflow(typ), "")
		if err == nil {
			var workflow agent.WorkflowConfig
			workflow, err = agent.ResolveWorkflowConfigFromConfig(resolved.Agent, repoCfg, global, analyze.Workflow(typ), resolved.Reasoning)
			if err == nil {
				_, err = agent.GetPreferredOrBackupWithConfigFromConfig(repoCfg, workflow.PreferredAgent, global, workflow.BackupAgent)
			}
		}
		if err != nil {
			entries = append(entries, storage.AnalysisScheduleEntry{Type: typ, Files: only[typ]})
			errs = append(errs, fmt.Errorf("%s: %w", typ, err))
			continue
		}
		usable[typ] = true
		typeCandidates := candidates
		if names, restricted := only[typ]; restricted && names != nil {
			typeCandidates = make(map[string]*analysisCandidate)
			for _, name := range names {
				if candidate, ok := candidates[name]; ok {
					typeCandidates[name] = candidate
				}
			}
		}
		if len(blocked[typ]) > 0 {
			if len(typeCandidates) == len(candidates) {
				typeCandidates = maps.Clone(typeCandidates)
			}
			for name := range blocked[typ] {
				delete(typeCandidates, name)
			}
		}
		if pending, err := w.markDue(ctx, repo, head, typ, typeCandidates); err != nil {
			return nil, err
		} else {
			if only == nil {
				names, exists := pendingRetry[typ]
				if !exists {
					pending = nil
				} else if names != nil {
					pending = slices.DeleteFunc(pending, func(name string) bool { return !slices.Contains(names, name) })
				}
			}
			if len(pending) > 0 {
				entries = append(entries, storage.AnalysisScheduleEntry{Type: typ, Files: pending})
			}
		}
	}
	ordered := selectCandidates(candidates)
	if len(ordered) == 0 {
		return entries, errors.Join(errs...)
	}
	var attributes []git.TreeBlob
	var oids, names []string
	for _, blob := range tree {
		if path.Base(blob.Path) == ".gitattributes" {
			attributes = append(attributes, blob)
			oids = append(oids, blob.OID)
		}
	}
	for _, candidate := range ordered {
		oids, names = append(oids, candidate.oid), append(names, candidate.path)
	}
	missing, large, err := commit.Check(ctx, oids, config.ResolveMaxPromptSize(repo.RootPath, global)+1)
	if err != nil {
		return nil, err
	}
	binary, err := commit.Binary(ctx, names)
	if err != nil {
		return nil, err
	}
	reader, err := commit.Contents(ctx)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	files := map[string]string{}
	var skipped []string
	for i, candidate := range ordered {
		if len(files) == schedule.MaxFiles {
			if only == nil {
				ordered = ordered[:i]
			}
			break
		}
		if missing[candidate.oid] || attributesMissing(attributes, missing, candidate.path) {
			continue
		}
		if binary[candidate.path] || large[candidate.oid] {
			skipped = append(skipped, candidate.path)
			continue
		}
		content, err := reader.Read(candidate.oid)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			errs = append(errs, err)
			continue
		}
		if !isSourceContent(content) {
			skipped = append(skipped, candidate.path)
			continue
		}
		files[candidate.path] = string(content)
	}
	if len(skipped) > 0 {
		log.Printf("analysis scheduler %s: skipped %d binary or oversized files: %s", repo.RootPath, len(skipped), strings.Join(skipped[:min(len(skipped), 3)], ", "))
	}
	for _, typ := range schedule.Types {
		if !usable[typ] {
			continue
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if names := dueNames(ordered, typ, files, true); len(names) > 0 {
			id, err := w.enqueueType(ctx, repo, typ, names, head, files)
			entries = append(entries, storage.AnalysisScheduleEntry{Type: typ, Files: names, Job: id})
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", typ, err))
			}
		}
		if names := dueNames(ordered, typ, files, false); len(names) > 0 {
			entries = append(entries, storage.AnalysisScheduleEntry{Type: typ, Files: names})
		}
	}
	return entries, errors.Join(errs...)
}

// attributesMissing reports whether a committed .gitattributes file that can
// apply to p is unavailable locally, leaving p's classification unknown.
func attributesMissing(attributes []git.TreeBlob, missing map[string]bool, p string) bool {
	for _, file := range attributes {
		if dir := path.Dir(file.Path); missing[file.OID] && (dir == "." || strings.HasPrefix(p, dir+"/")) {
			return true
		}
	}
	return false
}

func scheduleCandidates(tree []git.TreeBlob, patterns []string) (map[string]*analysisCandidate, error) {
	candidates := map[string]*analysisCandidate{}
	for _, blob := range tree {
		matched, err := matchesSchedulePaths(patterns, blob.Path)
		if err != nil {
			return nil, err
		}
		if matched && analyze.IsCodeFile(blob.Path) {
			candidates[blob.Path] = &analysisCandidate{path: blob.Path, oid: blob.OID, due: map[string]bool{}}
		}
	}
	return candidates, nil
}

func matchesSchedulePaths(patterns []string, path string) (bool, error) {
	if len(patterns) == 0 {
		return true, nil
	}
	for _, pattern := range patterns {
		if strings.HasSuffix(pattern, "/") {
			pattern += "**"
		}
		ok, err := autotype.AnyMatch([]string{pattern}, path)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// markDue records which candidates need an analysis of the given type.
func (w *analysisScheduler) markDue(ctx context.Context, repo storage.Repo, head, typ string, candidates map[string]*analysisCandidate) (deferred []string, err error) {
	jobs, err := listing.ListJobs(w.server.db, "", "", 0, 0, storage.WithRepoIDs([]int64{repo.ID}), storage.WithAnalysisType(typ), storage.WithoutPrompt())
	if err != nil {
		return nil, err
	}
	pending := map[string]bool{}
	baseline := map[string]storage.ReviewJob{}
	attempts := map[string]storage.ReviewJob{}
	for _, job := range jobs {
		for _, path := range job.AnalysisFiles {
			if _, ok := attempts[path]; !ok {
				attempts[path] = job
			}
			if job.Status == storage.JobStatusQueued || job.Status == storage.JobStatusRunning {
				pending[path] = true
			}
			if _, ok := baseline[path]; !ok && job.Status == storage.JobStatusDone && job.AnalysisCommitSHA != "" {
				baseline[path] = job
			}
		}
	}
	changes := map[string]changeSet{}
	for path, candidate := range candidates {
		if pending[path] {
			deferred = append(deferred, path)
			continue
		}
		job, ok := baseline[path]
		due := !ok
		if ok {
			changed, cached := changes[job.AnalysisCommitSHA]
			if !cached {
				if changed, err = changedSince(ctx, repo.RootPath, job.AnalysisCommitSHA, head); err != nil {
					return nil, err
				}
				changes[job.AnalysisCommitSHA] = changed
			}
			_, modified := changed.paths[path]
			due = changed.all || modified
		}
		if due {
			candidate.due[typ] = true
			attempt := attempts[path]
			if len(candidate.due) == 1 || attempt.EnqueuedAt.Before(candidate.oldest) {
				candidate.oldest = attempt.EnqueuedAt
			}
		}
	}
	sort.Strings(deferred)
	return deferred, nil
}

// changedSince lists paths modified between base and head; an unresolvable
// base marks every path changed.
func changedSince(ctx context.Context, repoRoot, base, head string) (changeSet, error) {
	changed := changeSet{paths: map[string]struct{}{}}
	if base == head {
		return changed, nil // no new commits since the last analysis
	}
	if _, err := git.ResolveCommitCtx(ctx, repoRoot, base); err != nil {
		if ctx.Err() != nil {
			return changed, ctx.Err()
		}
		changed.all = true
		return changed, nil
	}
	paths, err := git.DiffPathsCtx(ctx, repoRoot, base+".."+head, nil)
	for _, p := range paths {
		changed.paths[p] = struct{}{}
	}
	return changed, err
}

func selectCandidates(candidates map[string]*analysisCandidate) []*analysisCandidate {
	var selected []*analysisCandidate
	for _, c := range candidates {
		if len(c.due) > 0 {
			selected = append(selected, c)
		}
	}
	sort.Slice(selected, func(i, j int) bool {
		if selected[i].oldest.Equal(selected[j].oldest) {
			return selected[i].path < selected[j].path
		}
		return selected[i].oldest.Before(selected[j].oldest)
	})
	return selected
}

// dueNames lists candidates due for typ whose content was read, or was not.
func dueNames(candidates []*analysisCandidate, typ string, read map[string]string, wantRead bool) []string {
	var names []string
	for _, c := range candidates {
		if _, ok := read[c.path]; c.due[typ] && ok == wantRead {
			names = append(names, c.path)
		}
	}
	return names
}

// lockRegistered coordinates enqueue with repo deletion, merge, and move so it
// cannot recreate a repository removed or moved after it was selected.
func (w *analysisScheduler) lockRegistered(repo storage.Repo) (func(), error) {
	w.server.scheduledRepoMu.Lock()
	if registered, err := w.server.db.GetRepoByID(repo.ID); err != nil || registered.RootPath != repo.RootPath {
		w.server.scheduledRepoMu.Unlock()
		return nil, fmt.Errorf("scheduled repository no longer registered")
	}
	return w.server.scheduledRepoMu.Unlock, nil
}

func (w *analysisScheduler) enqueueType(ctx context.Context, repo storage.Repo, typ string, names []string, head string, contents map[string]string) (int64, error) {
	files := make(map[string]string, len(names))
	for _, name := range names {
		files[name] = contents[name]
	}
	prompt, err := analyze.GetType(typ).BuildPrompt(files)
	if err != nil {
		return 0, err
	}
	unlock, err := w.lockRegistered(repo)
	if err != nil {
		return 0, err
	}
	defer unlock()
	// Run the hook while only the registration lock is held.
	if w.testHookBeforeEnqueue != nil {
		w.testHookBeforeEnqueue()
	}
	w.server.settingsMu.Lock()
	defer w.server.settingsMu.Unlock()
	state, err := w.server.db.RepoReviewState(ctx, repo.RootPath)
	if err != nil {
		return 0, err
	}
	if state == storage.RepoReviewsRemoved {
		return 0, fmt.Errorf("scheduled repository was removed")
	}
	result, err := w.server.humaEnqueue(ctx, &daemonapi.EnqueueInput{Body: daemonapi.EnqueueRequest{RepoPath: repo.RootPath, GitRef: typ, ReviewType: analyze.ReviewType(typ), CustomPrompt: prompt, OutputPrefix: analyze.BuildOutputPrefix(typ, names), AnalysisType: typ, AnalysisFiles: names, AnalysisCommitSHA: head, Source: storage.JobSourceScheduled}})
	if err != nil {
		return 0, err
	}
	if result.Status != 201 {
		return 0, fmt.Errorf("enqueue analysis: %v", result.Body)
	}
	created, ok := result.Body.(daemonapi.EnqueueCreatedResponse)
	if !ok || created.ReviewJob == nil {
		return 0, fmt.Errorf("enqueue analysis: unexpected response")
	}
	return created.ID, nil
}

// isSourceContent accepts non-NUL source text, including legacy encodings such
// as Latin-1, and rejects content with a binary signature such as PDF or with
// no valid UTF-8 at all.
func isSourceContent(content []byte) bool {
	text, kind := string(content), http.DetectContentType(content)
	return !strings.ContainsRune(text, 0) && (text == "" || strings.ToValidUTF8(text, "") != "") &&
		(strings.HasPrefix(kind, "text/") || kind == "application/octet-stream" && utf8.Valid(content))
}
