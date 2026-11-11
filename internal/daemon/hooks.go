package daemon

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.kenn.io/roborev/internal/config"
	gitpkg "go.kenn.io/roborev/internal/git"
	ghpkg "go.kenn.io/roborev/internal/github"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/procutil"
	"go.kenn.io/roborev/internal/storage"
)

const hookOutputWaitDelay = time.Second

// HookRunner listens for broadcaster events and runs configured hooks.
type HookRunner struct {
	cfgGetter          ConfigGetter
	broadcaster        Broadcaster
	logger             *log.Logger
	subID              int
	stopCh             chan struct{}
	idleCh             chan chan struct{}
	wg                 sync.WaitGroup
	shellCtx           context.Context //nolint:containedctx // The runner owns this context until shutdown.
	cancelShell        context.CancelFunc
	shutdownGrace      time.Duration
	newKataClient      func(workdir string) kata.Client
	publisher          *kataPublisher
	publicationCtx     context.Context //nolint:containedctx // owns the hook runner's publication lifetime
	cancelPublications context.CancelFunc
	startupCh          chan struct{}
	doneCh             chan struct{}
	manualKataCh       chan kataManualRequest
}

// NewHookRunner creates a new HookRunner that subscribes to events from the broadcaster.
func NewHookRunner(cfgGetter ConfigGetter, broadcaster Broadcaster, logger *log.Logger, databases ...*storage.DB) *HookRunner {
	if logger == nil {
		logger = log.Default()
	}
<<<<<<< ours
	subID, queue := broadcaster.SubscribeQueue("")
	shellCtx, cancelShell := context.WithCancel(context.Background())

	hr := &HookRunner{
		cfgGetter:          cfgGetter,
		broadcaster:        broadcaster,
		logger:             logger,
		subID:              subID,
		stopCh:             make(chan struct{}),
		idleCh:             make(chan chan struct{}),
		shellCtx:           shellCtx,
		cancelShell:        cancelShell,
		shutdownGrace:      5 * time.Second,
	}
	hr.publicationCtx, hr.cancelPublications = context.WithCancel(context.Background())
	hr.startupCh = make(chan struct{}, 1)
	hr.doneCh = make(chan struct{})
	hr.manualKataCh = make(chan kataManualRequest)
	hr.newKataClient = hr.defaultKataClient
	if len(databases) != 0 && databases[0] != nil {
		hr.publisher = newKataPublisher(databases[0], cfgGetter)
	}
	go hr.listen(queue)
	hr.newKataClient = hr.defaultKataClient

	// The runner is a lifecycle root; it has no caller context at construction.
	hr.publicationCtx, hr.cancelPublications = context.WithCancel(context.Background())
	hr.startupCh = make(chan struct{}, 1)
	hr.doneCh = make(chan struct{})
	hr.manualKataCh = make(chan kataManualRequest)
	if len(databases) != 0 && databases[0] != nil {
		hr.publisher = newKataPublisher(databases[0], cfgGetter)
	}
	go hr.listen(eventCh)

	return hr
}

// listen processes events from the broadcaster and fires matching hooks.
func (hr *HookRunner) listen(eventCh <-chan Event) {
	defer close(hr.doneCh)
	for {
		// Prioritize processing events
		select {
		case <-hr.stopCh:
			return
		case event, ok := <-eventCh:
			if !ok {
				return
			}
			hr.handleEvent(event)
			continue
		default:
		}

		select {
		case <-hr.stopCh:
			return
		case req := <-hr.manualKataCh:
			hr.wg.Add(1)
			go hr.runManualKata(req)
		case <-hr.startupCh:
			if hr.publisher != nil {
				hr.wg.Add(1)
				go hr.recoverKataPublications()
			}
		case req := <-hr.idleCh:
			// Drain any currently queued events before acknowledging idle
		drainLoop:
			for {
				select {
				case <-hr.stopCh:
					close(req)
					return
				case event, ok := <-eventCh:
					if !ok {
						close(req)
						return
					}
					hr.handleEvent(event)
				default:
					break drainLoop
				}
			}
			// Wait for in-flight hooks here (inside the listener) so
			// no new wg.Add(1) can race with wg.Wait().
			hr.wg.Wait()
			close(req)
		case event, ok := <-eventCh:
			if !ok {
				return
			}
			hr.handleEvent(event)
		}
	}
}

// WaitUntilIdle blocks until the currently queued events are drained and
// all in-flight hooks have finished. It is a point-in-time barrier: events
// arriving after the drain starts are handled on the next listener iteration.
func (hr *HookRunner) WaitUntilIdle() {
	ch := make(chan struct{})
	select {
	case hr.idleCh <- ch:
	case <-hr.stopCh:
		return
	}
	select {
	case <-ch:
	case <-hr.stopCh:
	}
}

// Stop shuts down the hook runner, waits for in-flight hooks to finish,
// and unsubscribes from the broadcaster. Unsubscribe runs before Wait to
// prevent the broadcaster from blocking on a full channel after the
// event loop exits.
func (hr *HookRunner) Stop() {
	hr.cancelPublications()
	close(hr.stopCh)
	hr.broadcaster.Unsubscribe(hr.subID)
	<-hr.doneCh
	hr.wg.Wait()
	hr.cancelShell()
}

// Shutdown drains queued hooks, giving shell hooks a grace period to finish.
func (hr *HookRunner) Shutdown() {
	timer := time.AfterFunc(hr.shutdownGrace, hr.cancelShell)
	defer timer.Stop()
	hr.WaitUntilIdle()
	hr.Stop()
}

// handleEvent checks all configured hooks against the event and fires matches.
func (hr *HookRunner) handleEvent(event Event) {
	if event.SuppressHooks && !event.PanelFailureSummary {
		return
	}
	// Goal reviews use their own event names and require explicit hooks.
	if !strings.HasPrefix(event.Type, "review.") && !strings.HasPrefix(event.Type, "goal_review.") {
		return
	}

	cfg := hr.cfgGetter.Config()
	if cfg == nil {
		return
	}

	// Resolve one effective repo path: prefer the worktree if it still
	// exists and belongs to the same repository. Used for both config
	// loading (.roborev.toml) and as the hook working directory.
	effectiveRepo := event.Repo
	if event.WorktreePath != "" && event.Repo != "" {
		if gitpkg.ValidateWorktreeForRepo(event.WorktreePath, event.Repo) {
			effectiveRepo = event.WorktreePath
		}
	}

	// Collect hooks: copy global slice to avoid aliasing, then append repo-specific.
	hooks := append([]config.HookConfig{}, cfg.Hooks...)
	if effectiveRepo != "" && !event.SuppressRepoHooks {
		if repoCfg, err := config.LoadRepoConfig(effectiveRepo); err == nil && repoCfg != nil {
			hooks = append(hooks, repoCfg.Hooks...)
		}
	}

	fired := 0
	publicationScheduled := false
	for _, hook := range hooks {
		if !matchEvent(hook.Event, event.Type) {
			continue
		}

		if !matchBranch(hook.Branches, event.Branch) {
			continue
		}

		if !matchSource(hook.Sources, event.Source) {
			continue
		}

		if event.PanelFailureSummary && hook.Type != "kata" {
			continue
		}

		if hook.Type == "webhook" {
			if hook.URL == "" {
				continue
			}

			fired++
			hr.wg.Add(1)
			go hr.postWebhook(hook.URL, event)
			continue
		}

		if hook.Type == "kata" {
			if hr.publisher != nil {
				// Queued legacy hooks must still drain after publication cancellation.
				job, err := hr.publisher.db.GetJobByIDContext(context.WithoutCancel(hr.publicationCtx), event.JobID)
				if err != nil || job.IsCIReview() || job.PanelRole == storage.PanelRoleMember || job.Source == storage.JobSourceRebuttal {
					continue
				}
			}
			if hook.Findings != "" {
				if hr.publisher != nil && event.Type == "review.completed" && event.Verdict == "F" && !publicationScheduled {
					publicationScheduled = true
					fired++
					hr.wg.Add(1)
					go hr.publishKata(event.JobID)
				}
				continue
			}
			fired++
			hr.wg.Add(1)
			go hr.runKataHook(hook, event, effectiveRepo)
			continue
		}

		cmd := resolveCommand(hook, event)
		if cmd == "" {
			continue
		}

		fired++
		// Run async so hooks don't block workers
		hr.wg.Add(1)
		go hr.runHook(cmd, effectiveRepo)
	}

	if fired > 0 {
		hr.logger.Printf("Hooks: fired %d hook(s) for %s (job %d)", fired, event.Type, event.JobID)
	}
}

// HookEvents are the event types the daemon broadcasts to [[hooks]]. Add an
// event here when the daemon starts publishing it, so configuration checks
// such as roborev doctor accept hooks that subscribe to it.
var HookEvents = []string{
	"review.started", "review.completed", "review.failed", "review.canceled",
	"review.closed", "review.reopened", "review.commented", "review.remapped",
}

// HookEventFires reports whether a hook's event pattern matches any event the
// daemon broadcasts.
func HookEventFires(pattern string) bool {
	return slices.ContainsFunc(HookEvents, func(event string) bool {
		return matchEvent(pattern, event)
	})
}

// matchEvent checks if an event type matches a hook's event pattern.
// Supports exact matches and event-family wildcards such as "review.*".
func matchEvent(pattern, eventType string) bool {
	if pattern == eventType {
		return true
	}
	// Support wildcard like "review.*"
	if before, ok := strings.CutSuffix(pattern, ".*"); ok {
		prefix := before
		return strings.HasPrefix(eventType, prefix+".")
	}
	return false
}

// matchBranch reports whether an event's branch satisfies a hook's branches
// allowlist. An empty allowlist matches every branch (the default). When an
// allowlist is set, an empty or unknown branch never matches (fail closed: an
// unknown branch is not the branch you asked for). Patterns are path.Match
// globs, so "main" matches exactly and "release/*" matches "release/1.2".
//
// Every review event tied to a job carries that job's branch, so lifecycle
// hooks (started/canceled/completed/failed/closed/reopened) filter correctly.
// The few repo-level events without a single job (e.g. review.remapped) carry
// no branch and so never match a non-empty allowlist.
func matchBranch(patterns []string, branch string) bool {
	if len(patterns) == 0 {
		return true
	}
	if branch == "" {
		return false
	}
	for _, p := range patterns {
		if ok, err := path.Match(p, branch); err == nil && ok {
			return true
		}
	}
	return false
}

// HookSources are the job sources a hook's sources allowlist can match. Add a
// source here when hooks start receiving its events, so configuration checks
// such as roborev doctor accept hooks that filter on it. Rebuttal jobs are
// left out: their events never reach hooks.
var HookSources = []string{
	storage.JobSourceCI, storage.JobSourceCIBranch, storage.JobSourcePostCommit,
	storage.JobSourceAutoDesign, storage.JobSourceReviewPrompt, storage.JobSourceScheduled,
}

// matchSource reports whether an event's job source satisfies a hook's sources
// allowlist. An empty allowlist matches every event. Explicit reviews have no
// source, so a non-empty allowlist never matches them.
func matchSource(sources []string, source string) bool {
	return len(sources) == 0 || (source != "" && slices.Contains(sources, source))
}

// resolveCommand builds the shell command for a hook, handling built-in types
// and template variable interpolation.
func resolveCommand(hook config.HookConfig, event Event) string {
	if hook.Type == "beads" {
		return beadsCommand(event)
	}
	return interpolate(hook.Command, event)
}

// beadsCommand generates a bd create command for the beads built-in hook.
func beadsCommand(event Event) string {
	repoName := event.RepoName
	if repoName == "" {
		repoName = filepath.Base(event.Repo)
	}

	shortSHA := gitpkg.ShortSHA(event.SHA)

	switch event.Type {
	case "review.failed":
		title := fmt.Sprintf("Review failed for %s (%s): run roborev show %d", repoName, shortSHA, event.JobID)
		return fmt.Sprintf("bd create %s -p 1", ShellEscape(title))
	case "review.completed":
		if event.Verdict == "F" {
			title := fmt.Sprintf("Review findings for %s (%s): roborev show %d / one-shot fix with roborev fix %d", repoName, shortSHA, event.JobID, event.JobID)
			return fmt.Sprintf("bd create %s -p 2", ShellEscape(title))
		}
		return "" // No issue for passing reviews
	default:
		return ""
	}
}

// interpolate replaces {var} template variables in a command string.
// Values are shell-escaped to prevent injection via event fields.
func interpolate(cmd string, event Event) string {
	if cmd == "" {
		return ""
	}

	r := strings.NewReplacer(
		"{job_id}", fmt.Sprintf("%d", event.JobID),
		"{repo}", ShellEscape(event.Repo),
		"{repo_name}", ShellEscape(event.RepoName),
		"{sha}", ShellEscape(event.SHA),
		"{agent}", ShellEscape(event.Agent),
		"{rubric_sha256}", ShellEscape(derefString(event.RubricSHA256)),
		"{verdict}", ShellEscape(event.Verdict),
		"{findings}", ShellEscape(event.Findings),
		"{error}", ShellEscape(event.Error),
	)
	return r.Replace(cmd)
}

// ShellEscape quotes a value for safe interpolation into a shell command.
// Wraps in single quotes on all platforms, with embedded single quotes escaped.
// On Windows (PowerShell), a doubled single-quote escapes a literal one. On Unix, uses the quote-break-quote idiom.
func ShellEscape(s string) string {
	if runtime.GOOS == "windows" {
		// PowerShell single-quoted strings: only escape is '' for literal '.
		if s == "" {
			return "''"
		}
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// runHook executes a shell command in the given working directory.
// Hooks outlive the event that fired them and are canceled only during shutdown.
// Errors are logged but never propagated.
func (hr *HookRunner) runHook(command, workDir string) {
	defer hr.wg.Done()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		// Use PowerShell for reliable path handling and command execution.
		// -NoProfile avoids loading user profiles that could slow or alter execution.
		// -Command takes the rest as a PowerShell script string.
		cmd = exec.CommandContext(hr.shellCtx, "powershell", "-NoProfile", "-Command", command)
		procutil.HideConsole(cmd)
	} else {
		cmd = exec.CommandContext(hr.shellCtx, "sh", "-c", command)
	}
	if workDir != "" {
		cmd.Dir = workDir
	}
	var killed atomic.Bool
	cmd.Cancel = func() error {
		err := cmd.Process.Kill()
		if err == nil {
			killed.Store(true)
		}
		return err
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		hr.logger.Printf("Hook error (cmd=%q dir=%q): %v", command, workDir, err)
		return
	}
	defer reader.Close()
	cmd.Stdout, cmd.Stderr = writer, writer
	err = cmd.Start()
	_ = writer.Close()
	if err != nil {
		if errors.Is(err, context.Canceled) {
			hr.logger.Printf("Hook canceled before start at shutdown (cmd=%q dir=%q)", command, workDir)
		} else {
			hr.logger.Printf("Hook error (cmd=%q dir=%q): %v", command, workDir, err)
		}
		return
	}
	outputDone := make(chan []byte, 1)
	go func() {
		output, _ := io.ReadAll(reader)
		outputDone <- output
	}()
	err = cmd.Wait()
	var output []byte
	select {
	case output = <-outputDone:
	case <-hr.shellCtx.Done():
		select {
		case output = <-outputDone:
		case <-time.After(hookOutputWaitDelay):
			_ = reader.Close()
			output = <-outputDone
		}
	}
	if killed.Load() || errors.Is(err, context.Canceled) {
		hr.logger.Printf("Hook stopped at shutdown (cmd=%q dir=%q): shell killed; child processes may continue\n%s", command, workDir, output)
		return
	}
	if err != nil {
		hr.logger.Printf("Hook error (cmd=%q dir=%q): %v\n%s", command, workDir, err, output)
		return
	}
	if len(output) > 0 {
		hr.logger.Printf("Hook output (cmd=%q): %s", command, output)
	}
}

func (hr *HookRunner) postWebhook(webhookURL string, event Event) {
	defer hr.wg.Done()
	// Hooks run detached from the event that fired them: Stop waits for
	// running hooks to finish instead of canceling them.
	safeURL := redactWebhookURL(webhookURL)

	payload, err := json.Marshal(event)
	if err != nil {
		hr.logger.Printf("Webhook error (url=%q): marshal event: %v", safeURL, err)
		return
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, webhookURL, bytes.NewReader(payload))
	if err != nil {
		hr.logger.Printf("Webhook error (url=%q): build request: %v", safeURL, redactURLError(err))
		return
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		hr.logger.Printf("Webhook error (url=%q): %v", safeURL, redactURLError(err))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		if len(body) > 0 {
			hr.logger.Printf("Webhook error (url=%q): status %s: %s", safeURL, resp.Status, strings.TrimSpace(string(body)))
			return
		}
		hr.logger.Printf("Webhook error (url=%q): status %s", safeURL, resp.Status)
	}
}

func redactWebhookURL(raw string) string {
	parsed, err := neturl.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "<invalid webhook url>"
	}

	redacted := &neturl.URL{
		Scheme: parsed.Scheme,
		Host:   parsed.Host,
	}

	if p := parsed.EscapedPath(); p != "" && p != "/" {
		redacted.Path = "/..."
	}

	return redacted.String()
}

// redactURLError unwraps *url.Error to return only its inner
// error, preventing Go's HTTP client from leaking the raw URL
// (including secret path segments) in log output.
func redactURLError(err error) error {
	if ue, ok := errors.AsType[*neturl.Error](err); ok {
		return ue.Err
	}
	return err
}

const kataHookMaxBodyBytes = 16384

// kataCommit identifies the reviewed commit in issue text. Fields the
// repository cannot supply stay empty and are left out of the issue.
type kataCommit struct {
	SHA            string
	Subject        string
	URL            string
	PullRequestURL string
	// RepoIdentity is the repository's roborev identity, which survives
	// `roborev repo rename` and tells same-named repositories apart.
	RepoIdentity string
}

// kataEventFiles reports whether an event should open an issue: a failed
// review, or a completed review with findings.
func kataEventFiles(event Event) bool {
	// The synthesis review carries the panel's result; filing for each member
	// too would open duplicate issues for the same findings.
	if event.PanelRole == storage.PanelRoleMember {
		return false
	}
	switch event.Type {
	case "review.failed":
		return true
	case "review.completed":
		return event.Verdict == "F"
	}
	return false
}

// kataCreateRequest builds the kata issue for an event, or ok=false when no
// issue should be filed (e.g. a passing review).
func kataCreateRequest(hook config.HookConfig, event Event, commit kataCommit) (kata.CreateReq, bool) {
	if !kataEventFiles(event) {
		return kata.CreateReq{}, false
	}
	repoName := event.RepoName
	if repoName == "" {
		repoName = filepath.Base(event.Repo)
	}
	if commit.SHA == "" {
		commit.SHA = reviewedHead(event.SHA)
	}
	shortSHA := gitpkg.ShortSHA(commit.SHA)

	var summary, marker string
	defaultPriority := 0
	switch event.Type {
	case "review.failed":
		summary = "Review failed"
		marker, defaultPriority = "review-failed", 1
	case "review.completed":
		summary = "Review findings"
		marker, defaultPriority = "review-finding", 2
	}
	title := fmt.Sprintf("%s for %s (%s): roborev show %d", summary, repoName, shortSHA, event.JobID)
	if commit.Subject != "" {
		title = fmt.Sprintf("%s for %s (%s): %s", summary, repoName, shortSHA, commit.Subject)
	}

	priority := defaultPriority
	if hook.Priority != nil {
		priority = *hook.Priority
	}

	idempotencyKey := fmt.Sprintf("roborev:%d:%s:%s", event.JobID, event.Type, event.SHA)
	if event.JobUUID != nil {
		idempotencyKey = fmt.Sprintf("roborev:job:%s:%s", event.JobUUID, event.Type)
	}
	if event.Source == storage.JobSourceCIBranch {
		// Rerunning a landed commit's review queues new jobs. Keying on the
		// repository and commit keeps one findings issue and one failure
		// issue per commit. The identity is hashed so local paths and remote
		// URLs stay out of the key the issue tracker stores.
		repoKey := commit.RepoIdentity
		if repoKey == "" {
			repoKey = "name:" + repoName
		}
		sum := sha256.Sum256([]byte(repoKey))
		idempotencyKey = fmt.Sprintf("roborev:landed:%x:%s:%s", sum[:16], commit.SHA, event.Type)
	}

	return kata.CreateReq{
		Title:          title,
		Body:           buildKataHookBody(event, commit),
		Project:        hook.Project,
		Labels:         dedupeStrings(append([]string{kata.RoborevLabel, marker}, hook.Labels...)),
		Priority:       &priority,
		IdempotencyKey: idempotencyKey,
	}, true
}

func buildKataHookBody(event Event, commit kataCommit) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- repo: %s\n", event.RepoName)
	if commit.SHA != "" && commit.SHA != event.SHA {
		fmt.Fprintf(&b, "- commit: %s\n", commit.SHA)
		fmt.Fprintf(&b, "- reviewed: %s\n", event.SHA)
	} else {
		fmt.Fprintf(&b, "- commit: %s\n", event.SHA)
	}
	if commit.URL != "" {
		fmt.Fprintf(&b, "- commit link: %s\n", commit.URL)
	}
	if commit.PullRequestURL != "" {
		fmt.Fprintf(&b, "- pull request: %s\n", commit.PullRequestURL)
	}
	if event.Agent != "" {
		fmt.Fprintf(&b, "- agent: %s\n", event.Agent)
	}
	if event.Verdict != "" {
		fmt.Fprintf(&b, "- verdict: %s\n", event.Verdict)
	}
	if id := storage.RubricID(event.ReviewType, event.RubricSHA256); id != "" {
		fmt.Fprintf(&b, "- rubric: %s\n", id)
	}
	fmt.Fprintf(&b, "- event: %s\n", event.Type)
	if !event.TS.IsZero() {
		fmt.Fprintf(&b, "- time: %s\n", event.TS.Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "\nInspect: `roborev show %d`\n", event.JobID)
	if event.Type == "review.completed" && event.Verdict == "F" {
		fmt.Fprintf(&b, "\nFix: `roborev fix %d`\n", event.JobID)
	}
	if event.Error != "" {
		fmt.Fprintf(&b, "\n## Error\n\n%s\n", event.Error)
	}
	if event.Findings != "" {
		fmt.Fprintf(&b, "\n## Findings\n\n%s\n", event.Findings)
	}
	return capBody(b.String(), event.JobID)
}

// reviewedHead returns the newest commit of a reviewed git ref: the end of a
// range, or the ref itself.
func reviewedHead(gitRef string) string {
	if _, head, ok := strings.Cut(gitRef, ".."); ok {
		return strings.TrimPrefix(head, ".")
	}
	return gitRef
}

// pullRequestSubject matches the subjects GitHub writes for squash merges,
// "Title (#123)", and merge commits, "Merge pull request #123 from ...".
var pullRequestSubject = regexp.MustCompile(`\(#(\d+)\)$|^Merge pull request #(\d+) `)

// lookupKataCommit describes the reviewed commit from the local repository.
// Links are added only for a GitHub remote, so they never point at a host
// whose URL layout is unknown.
func lookupKataCommit(ctx context.Context, workdir string, event Event) kataCommit {
	commit := kataCommit{SHA: reviewedHead(event.SHA)}
	// The main checkout owns the identity; a linked worktree shares it.
	if root := cmp.Or(event.Repo, workdir); root != "" {
		commit.RepoIdentity = config.ResolveRepoIdentity(root, nil)
	}
	if workdir == "" || !gitpkg.LooksLikeSHA(commit.SHA) {
		return commit
	}
	if out, err := gitOutput(ctx, workdir, "log", "-1", "--format=%H%x00%s", commit.SHA, "--"); err == nil {
		if sha, subject, ok := strings.Cut(strings.TrimSpace(string(out)), "\x00"); ok {
			commit.SHA, commit.Subject = sha, subject
		}
	}
	base := githubWebURL(gitpkg.GetRemoteURL(workdir, ""))
	if base == "" {
		return commit
	}
	commit.URL = base + "/commit/" + commit.SHA
	if m := pullRequestSubject.FindStringSubmatch(commit.Subject); m != nil {
		commit.PullRequestURL = base + "/pull/" + m[1] + m[2]
	}
	return commit
}

// githubWebURL turns a GitHub remote URL into the repository's web URL, or
// returns "" for other remotes. It keeps only the host and path, so
// credentials embedded in a clone URL never reach issue text.
func githubWebURL(remote string) string {
	var host, repoPath string
	if rest, ok := strings.CutPrefix(remote, "git@"); ok && !strings.Contains(remote, "://") {
		host, repoPath, _ = strings.Cut(rest, ":")
	} else if parsed, err := neturl.Parse(remote); err == nil && parsed.Host != "" {
		host, repoPath = parsed.Hostname(), parsed.Path
		if parsed.Scheme == "https" || parsed.Scheme == "http" {
			host = parsed.Host
		}
	}
	host = strings.ToLower(host)
	if host != "github.com" && host != strings.ToLower(ghpkg.DefaultGitHubHost()) {
		return ""
	}
	repoPath = strings.TrimSuffix(strings.Trim(repoPath, "/"), ".git")
	owner, name, ok := strings.Cut(repoPath, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return ""
	}
	return "https://" + host + "/" + owner + "/" + name
}

func capBody(body string, jobID int64) string {
	if len(body) <= kataHookMaxBodyBytes {
		return body
	}
	marker := fmt.Sprintf("\n\n_[truncated; see roborev show %d]_", jobID)
	keep := max(kataHookMaxBodyBytes-len(marker), 0)
	for keep > 0 && !utf8.RuneStart(body[keep]) {
		keep--
	}
	return body[:keep] + marker
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// defaultKataClient builds the Kata client from the current configuration.
func (hr *HookRunner) defaultKataClient(workdir string) kata.Client {
	var cfg *config.Config
	if hr.cfgGetter != nil {
		cfg = hr.cfgGetter.Config()
	}
	return kata.NewFromConfig(workdir, cfg)
}

// runKataHook files a kata issue for the event. Every failure is logged
// visibly because the hook is explicitly configured.
func (hr *HookRunner) runKataHook(hook config.HookConfig, event Event, workdir string) {
	defer hr.wg.Done()
	if !kataEventFiles(event) {
		return
	}

	client := hr.newKataClient(workdir)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	req, ok := kataCreateRequest(hook, event, lookupKataCommit(ctx, workdir, event))
	if !ok {
		return
	}

	if _, api := client.(*kata.APIClient); req.Project == "" && !api {
		if _, err := client.Binding(ctx); err != nil {
			hr.logger.Printf("kata hook (job %d): %v", event.JobID, err)
			return
		}
	}

	res, err := client.Create(ctx, req)
	if err != nil {
		hr.logger.Printf("kata hook error (job %d): %v", event.JobID, err)
		return
	}
	action := "created"
	if res.Reused {
		action = "reused"
	}
	if res.Attribution.Author != "" {
		hr.logger.Printf("kata hook: %s issue %s (job %d, author %s)", action, res.ShortID, event.JobID, res.Attribution.Author)
		return
	}
	hr.logger.Printf("kata hook: %s issue %s (job %d)", action, res.ShortID, event.JobID)
}

// startKataRecovery requests one startup pass through the listener, which owns
// all wait-group registrations.
func (hr *HookRunner) startKataRecovery() {
	select {
	case hr.startupCh <- struct{}{}:
	default:
	}
}

func (hr *HookRunner) publishKata(jobID int64) {
	defer hr.wg.Done()
	ctx, cancel := context.WithTimeout(hr.publicationCtx, 30*time.Second)
	defer cancel()
	if _, err := hr.publisher.Publish(ctx, jobID); err != nil {
		hr.logger.Printf("Kata publication for job %d: %v", jobID, err)
	}
}

func (hr *HookRunner) recoverKataPublications() {
	defer hr.wg.Done()
	ctx, cancel := context.WithTimeout(hr.publicationCtx, 30*time.Second)
	records, err := hr.publisher.db.PendingKataPublications(ctx)
	cancel()
	if err != nil {
		hr.logger.Printf("Kata publication recovery: %v", err)
		return
	}
	for _, record := range records {
		if hr.publicationCtx.Err() != nil {
			return
		}
		attempt, stop := context.WithTimeout(hr.publicationCtx, 30*time.Second)
		_, err := hr.publisher.Publish(attempt, record.JobID)
		stop()
		if err != nil {
			hr.logger.Printf("Kata publication recovery for job %d: %v", record.JobID, err)
		}
	}
}

type kataManualRequest struct {
	ctx    context.Context //nolint:containedctx // caller request lifetime is passed to the queued publication attempt
	jobID  int64
	policy string
	result chan kataManualResult
}
type kataManualResult struct {
	status *KataPublicationStatus
	err    error
}

// PublishKata registers a manual attempt with the runner's shutdown lifecycle.
func (hr *HookRunner) PublishKata(ctx context.Context, jobID int64) (*KataPublicationStatus, error) {
	return hr.publishKataManual(ctx, jobID, "")
}

func (hr *HookRunner) publishKataManual(ctx context.Context, jobID int64, policy string) (*KataPublicationStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if hr.publisher == nil {
		return nil, errors.New("kata publisher unavailable")
	}
	req := kataManualRequest{ctx: ctx, jobID: jobID, policy: policy, result: make(chan kataManualResult, 1)}
	select {
	case hr.manualKataCh <- req:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-hr.stopCh:
		return nil, context.Canceled
	}
	select {
	case result := <-req.result:
		return result.status, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-hr.stopCh:
		return nil, context.Canceled
	}
}

func (hr *HookRunner) runManualKata(req kataManualRequest) {
	defer hr.wg.Done()
	ctx, cancel := context.WithTimeout(req.ctx, 30*time.Second)
	stop := context.AfterFunc(hr.publicationCtx, cancel)
	defer stop()
	defer cancel()
	var status *KataPublicationStatus
	var err error
	if req.policy != "" {
		err = hr.publisher.Authorize(ctx, req.jobID, req.policy)
	}
	if err == nil {
		status, err = hr.publisher.Publish(ctx, req.jobID)
	}
	req.result <- kataManualResult{status: status, err: err}
}
