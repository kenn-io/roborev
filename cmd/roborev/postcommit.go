package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/git"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

// hookHTTPClient returns an HTTP client for hook requests with the given
// timeout, which bounds how long the hook waits for the daemon so a stalled
// daemon never blocks a commit. The timeout is resolved from config (see
// config.ResolveHookTimeout). Tests override this variable to inject custom
// transports.
var hookHTTPClient = func(endpoint daemon.DaemonEndpoint, timeout time.Duration) *http.Client {
	return endpoint.HTTPClient(timeout)
}

// hookLogPath can be overridden in tests.
var hookLogPath = ""

// testHookAfterBatchPlan runs after batch planning and before the enqueue
// request is built. Tests use it to simulate concurrent git activity.
var testHookAfterBatchPlan = func() {}

func postCommitCmd() *cobra.Command {
	var (
		repoPath    string
		baseBranch  string
		flush       bool
		flushPush   bool
		flushBranch string
		flushHead   string
		quietHead   string
	)

	cmd := &cobra.Command{
		Use:   "post-commit",
		Short: "Hook entry point: enqueue a review after commit",
		Args:  cobra.NoArgs,
		// Hook entrypoint: every outcome goes to the hook log file. Git
		// shows stderr to the committer, so a commit that will not be
		// reviewed prints there (see warnNotQueued), as does any daemon
		// start or recovery progress. Set both silences
		// explicitly so future changes that return non-nil from RunE don't
		// leak Cobra-formatted output to git.
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			notQueued := func(root, reason string) {
				hookLog(root, "fail", reason)
				warnNotQueued(cmd.ErrOrStderr(), reason, "")
			}
			if repoPath == "" {
				repoPath = "."
			}

			root, err := gitrepo.Root(ctx, repoPath)
			if err != nil {
				// Include the underlying error: failures here are
				// not always "no repo" (e.g. git exits 128 on
				// dubious-ownership refusals) and the hook log is
				// the only place they surface.
				hookLog(repoPath, "skip", fmt.Sprintf(
					"not a git repo: %v", err,
				))
				return nil
			}
			if flushPush {
				flushPushedPostCommitBatches(ctx, root, os.Stdin)
				return nil
			}

			// The rebase guard suppresses per-commit enqueues while a rebase
			// replays commits. Pre-push flushes carry an explicit branch and
			// pushed SHA that a rebase in this worktree cannot corrupt, and
			// skipping them would push pending commits unreviewed.
			if flushBranch == "" && git.IsRebaseInProgress(root) {
				hookLog(root, "skip", "rebase in progress")
				return nil
			}

			// Migrate stale relative core.hooksPath to absolute
			// so linked worktrees resolve hooks correctly.
			_ = gitrepo.EnsureAbsoluteHooksPath(ctx, root)
			var batch postCommitBatchDecision
			batchSize := 0
			quietPeriod := time.Duration(0)
			unlock, err := acquirePostCommitBatchLock(ctx, root)
			locked := err == nil
			switch {
			case err != nil && (flush || flushBranch != ""):
				// A flush can wait: its pending range is recorded, so a
				// later commit or push retries it.
				hookLog(root, "fail", fmt.Sprintf(
					"acquire post-commit lock: %v", err,
				))
				if quietHead != "" {
					// The daemon retries a quiet flush that reports failure.
					return fmt.Errorf("acquire post-commit lock: %w", err)
				}
				return nil
			case err != nil:
				// Fail open like every other error: an immediate
				// single-commit review that reads and writes no batch state.
				// In immediate mode nothing would retry a dropped commit.
				batch = postCommitBatchDecision{
					Ready:  true,
					Reason: "acquire post-commit lock: " + err.Error(),
				}
			default:
				// Keep planning, enqueueing, and checkpoint advancement in
				// one transaction. Releasing this lock before the daemon
				// response would let a concurrent hook plan from stale batch
				// state.
				defer func() { _ = unlock() }()

				var err error
				quietPeriod, err = config.ResolvePostCommitQuietPeriod(root)
				if err != nil {
					notQueued(root, fmt.Sprintf("load quiet-period config: %v", err))
					return nil
				}
				batchSize, err = config.ResolvePostCommitBatchSizeWithError(root)
				if err != nil {
					notQueued(root, fmt.Sprintf("load batch config: %v", err))
					return nil
				}
				if flushBranch != "" {
					batch = planStoredPostCommitBatch(
						ctx, root, batchSize, flushBranch, flushHead,
					)
				} else {
					batch = planPostCommitBatch(ctx, root, batchSize, quietPeriod > 0)
				}
			}
			// Compare the planned tip, rather than resolving the branch separately:
			// git can advance the ref even while its post-commit hook waits on our lock.
			if quietHead != "" && batch.Head != quietHead {
				return nil
			}
			testHookAfterBatchPlan()
			if flush && !batch.Enabled {
				hookLog(root, "skip", "batch flush disabled")
				return nil
			}
			upgradeDeferred := false
			if batch.Enabled && !batch.Ready && (!flush || batch.Pending == 0) {
				if batch.Track {
					paused, err := postCommitPaused(ctx, root)
					if err != nil {
						if err = ensureDaemon(); err == nil {
							paused, err = postCommitPaused(ctx, root)
						}
					}
					if err != nil {
						hookLog(root, "fail", fmt.Sprintf("check pause state: %v", err))
						return nil
					}
					if paused {
						if err := advancePostCommitBatch(ctx, root, batch); err != nil {
							hookLog(root, "fail", fmt.Sprintf("advance paused batch: %v", err))
							return nil
						}
						hookLog(root, "skip", "reviews are paused")
						return nil
					}
				}
				hookLog(root, "skip", fmt.Sprintf(
					"batch pending branch=%s commits=%d threshold=%d",
					batch.Branch, batch.Pending, batchSize,
				))
				if quietPeriod == 0 || batch.Pending == 0 {
					return nil
				}
				if err := schedulePostCommitBatch(ctx, root, batch); err == nil {
					return nil
				} else {
					upgradeDeferred = errors.Is(err, errUpgradeDeferred)
					// If the timer cannot be registered, enqueue the accumulated range
					// now. The checkpoint still advances only after a successful enqueue.
					if !upgradeDeferred {
						hookLog(root, "fail", fmt.Sprintf("schedule quiet flush: %v", err))
					}
				}
			}

			// keepPending runs when the daemon did not accept the review and
			// returns how the commit will still be reviewed. A planned range
			// keeps its checkpoint on failure, so the next hook retries it. An
			// immediate review has no range yet, so record one that starts at
			// this commit; the next commit or push then reviews it. Writing
			// state requires the batch lock this hook holds.
			// Capture the commit before contacting the daemon: another
			// process can advance the branch while this hook waits.
			var pendingBranch, pendingHead string
			if !batch.Track {
				pendingBranch = git.GetCurrentBranch(root)
				if pendingBranch != "" {
					pendingHead, _ = git.ResolveSHACtx(ctx, root, "refs/heads/"+pendingBranch)
				}
			}
			var immediatePending postCommitBatchDecision
			keepPending := func(singleCommit bool) string {
				if immediatePending.Track {
					return "the next commit or push will retry it"
				}
				if batch.Track {
					if batch.Reason != "" {
						return ""
					}
					if err := extendPendingTip(ctx, root, batch); err != nil {
						hookLog(root, "fail", fmt.Sprintf("record pending tip: %v", err))
					}
					return "the next commit or push will retry it"
				}
				if !singleCommit || pendingHead == "" {
					return ""
				}
				if !locked {
					// This hook fell back to an immediate review because another
					// hook held the batch lock. The daemon drops an enqueue its
					// hook abandoned, so take the lock now, with the same bounded
					// wait, to record the commit instead of losing it.
					relock, err := acquirePostCommitBatchLock(ctx, root)
					if err != nil {
						hookLog(root, "fail", fmt.Sprintf("record pending commit: acquire post-commit lock: %v", err))
						return ""
					}
					defer func() { _ = relock() }()
				}
				recorded, err := rememberFailedPostCommit(ctx, root, pendingBranch, pendingHead)
				if err != nil {
					hookLog(root, "fail", fmt.Sprintf("record pending commit: %v", err))
				}
				if !recorded {
					return ""
				}
				return "the next commit or push will retry it"
			}
			// failed reports a review the daemon did not accept. Git ignores
			// a hook's exit status, but a daemon-scheduled quiet flush reads
			// it: an error makes the daemon retry the flush.
			failed := func(reason, shown string, singleCommit bool) error {
				retry := keepPending(singleCommit)
				if retry != "" {
					reason += "; " + retry
				}
				hookLog(root, "fail", reason)
				warnNotQueued(cmd.ErrOrStderr(), shown, retry)
				if quietHead != "" {
					return errors.New("quiet flush not queued: " + reason)
				}
				return nil
			}

			if !upgradeDeferred {
				if err := ensureDaemonForHook(); err != nil {
					reason := fmt.Sprintf("daemon unavailable: %v", err)
					return failed(reason, reason, !batch.Enabled)
				}
			}

			gitRef := "HEAD"
			if batch.Enabled {
				gitRef = batch.AccumulatedRef()
			}
			// Enqueue the branch and head the plan captured under the batch
			// lock. Re-reading live git state here would let a concurrent
			// commit or checkout change what is reviewed while
			// advancePostCommitBatch still advances the planned branch.
			branchName := gitrepo.CurrentBranch(ctx, root)
			headRef := "HEAD"
			if flushBranch != "" {
				branchName = flushBranch
				headRef = "refs/heads/" + flushBranch
			}
			if batch.Branch != "" {
				branchName = batch.Branch
			}
			if batch.Head != "" {
				headRef = batch.Head
			}
			if ref, ok := tryBranchReviewForRef(
				ctx, root, baseBranch, headRef, branchName,
			); ok {
				gitRef = ref
			}
			// A retry of a failed branch review drains the recorded range
			// through tryBranchReviewForRef, so it keeps the branch scope.
			singleCommit := !batch.Enabled
			// Record an immediate review before contacting the daemon. The
			// checkout may move while the request is in flight, making its
			// original path unavailable when the daemon rejects the request.
			if locked && !batch.Track && singleCommit && pendingHead != "" {
				recorded, recordErr := rememberFailedPostCommit(ctx, root, pendingBranch, pendingHead)
				if recordErr != nil {
					hookLog(root, "fail", fmt.Sprintf("record pending commit: %v", recordErr))
				} else if recorded {
					statePath, pathErr := postCommitBatchStatePath(root)
					if pathErr == nil {
						state, _, stateErr := loadPostCommitBatchState(statePath)
						if stateErr == nil {
							immediatePending = postCommitBatchDecision{Track: true, ClearCheckpoint: true, Branch: pendingBranch, Head: pendingHead, statePath: statePath, state: state}
						}
					}
				}
			}

			reqBody, _ := json.Marshal(daemon.EnqueueRequest{
				RepoPath: root,
				GitRef:   gitRef,
				Branch:   branchName,
				Source:   "post_commit",
			})

			// Resolve the hook timeout from config (per-repo > global >
			// platform default). ResolveHookTimeout is strictly filesystem-only
			// (it reads .roborev.toml directly and never spawns git), so it adds
			// no git-subprocess latency to the hook. A failed global load falls
			// back to the platform default inside Resolve.
			globalCfg, _ := config.LoadGlobal()
			timeout := config.ResolveHookTimeout(root, globalCfg)

			ep := getDaemonEndpoint()
			resp, err := newDaemonAPI(ep.BaseURL(), hookHTTPClient(ep, timeout)).EnqueueJobRaw(cmd.Context(), nil, roborevclient.WithBody(reqBody))
			if err != nil {
				reason := fmt.Sprintf("enqueue request failed: %v", err)
				return failed(reason, reason, singleCommit)
			}
			defer resp.Body.Close()

			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode >= 400 {
				return failed(fmt.Sprintf(
					"daemon returned %d: %s",
					resp.StatusCode,
					truncateBytes(body, 200),
				), daemonErrorMessage(resp.StatusCode, body), singleCommit)
			}

			checkpointErr := advancePostCommitBatch(ctx, root, batch)
			if err := advancePostCommitBatch(ctx, root, immediatePending); err != nil {
				checkpointErr = errors.Join(checkpointErr, err)
			}
			var skipped daemon.EnqueueSkippedResponse
			_ = json.Unmarshal(body, &skipped)
			message := fmt.Sprintf(
				"enqueued ref=%s branch=%s", gitRef, branchName,
			)
			outcome := "ok"
			if skipped.Skipped {
				outcome = "skip"
				message = fmt.Sprintf("skipped ref=%s branch=%s reason=%s", gitRef, branchName, skipped.Reason)
			}
			if batch.Enabled {
				message += fmt.Sprintf(" batch_commits=%d", batch.Pending)
			}
			if batch.Reason != "" {
				message += " fallback=" + batch.Reason
			}
			if checkpointErr != nil {
				message += " checkpoint_error=" + checkpointErr.Error()
			}
			hookLog(root, outcome, message)
			return nil
		},
	}

	cmd.Flags().StringVar(
		&repoPath, "repo", "",
		"path to git repository (default: current directory)",
	)
	cmd.Flags().BoolVar(&flush, "flush", false, "flush pending batched commits")
	_ = cmd.Flags().MarkHidden("flush")
	cmd.Flags().BoolVar(&flushPush, "flush-push", false, "flush pushed branches")
	_ = cmd.Flags().MarkHidden("flush-push")
	cmd.Flags().StringVar(&flushBranch, "flush-branch", "", "branch to flush")
	_ = cmd.Flags().MarkHidden("flush-branch")
	cmd.Flags().StringVar(&quietHead, "quiet-head", "", "flush only if the branch still has this tip")
	_ = cmd.Flags().MarkHidden("quiet-head")
	cmd.Flags().StringVar(&flushHead, "flush-head", "", "pushed commit to flush")
	_ = cmd.Flags().MarkHidden("flush-head")
	cmd.Flags().StringVar(
		&baseBranch, "base", "",
		"base branch for branch review comparison",
	)

	// Accept --quiet without error for backward compat with
	// old hooks that called `roborev enqueue --quiet`.
	var quiet bool
	cmd.Flags().BoolVarP(
		&quiet, "quiet", "q", false,
		"accepted for backward compatibility (no-op)",
	)
	_ = cmd.Flags().MarkHidden("quiet")

	return cmd
}

func flushPushedPostCommitBatches(
	ctx context.Context, root string, input io.Reader,
) {
	branches := make(map[string]string)
	pushedHeads := make(map[string]struct{})
	scanner := bufio.NewScanner(input)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		if strings.Trim(fields[1], "0") == "" {
			continue
		}
		head, err := git.ResolveSHACtx(ctx, root, fields[1]+"^{commit}")
		if err != nil {
			continue
		}
		pushedHeads[head] = struct{}{}
		branch := strings.TrimPrefix(fields[0], "refs/heads/")
		if branch == fields[0] {
			if fields[0] != "HEAD" {
				continue
			}
			branch = git.GetCurrentBranch(root)
			if branch == "" {
				continue
			}
		}
		branches[branch] = head
	}
	// A push also carries any unpushed ancestor commits, so stored batch
	// branches whose ranges sit on a pushed head's chain flush too —
	// otherwise a child branch pushes its parent's pending commits without a
	// review. Ancestor flushes run as separate invocations so a branch pushed
	// by name can additionally flush a recorded range on abandoned history.
	ancestors := pushedAncestorFlushBranches(ctx, root, branches, pushedHeads)
	for branch, head := range branches {
		flushPushedBranch(ctx, root, branch, head)
	}
	for branch, head := range ancestors {
		flushPushedBranch(ctx, root, branch, head)
	}
}

func flushPushedBranch(ctx context.Context, root, branch, head string) {
	branchRoot, checkedOut, err := git.WorktreePathForBranch(root, branch)
	if err != nil || !checkedOut {
		// No checkout holds this branch. Flush from the pushing worktree
		// anyway: its config may differ from the branch's own, but pushed
		// commits must never leave the machine unreviewed.
		hookLog(root, "ok", fmt.Sprintf(
			"batch flush using pushing worktree for branch=%s", branch,
		))
		branchRoot = root
	}
	cmd := postCommitCmd()
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{
		"--repo", branchRoot, "--flush", "--flush-branch", branch,
		"--flush-head", head,
	})
	_ = cmd.Execute()
}

// enqueueCmd returns a hidden backward-compatibility alias
// for postCommitCmd. Old hooks that call `roborev enqueue`
// continue to work.
func enqueueCmd() *cobra.Command {
	cmd := postCommitCmd()
	cmd.Use = "enqueue"
	cmd.Hidden = true
	return cmd
}

// postCommitLogPath returns the JSONL file hookLog appends to.
func postCommitLogPath() string {
	if hookLogPath != "" {
		return hookLogPath
	}
	return filepath.Join(config.DataDir(), "post-commit.log")
}

// warnNotQueued tells the committer that this commit will not be reviewed.
// Without it the failure would only reach the hook log.
// retry, when set, says how the commit will still get a review.
func warnNotQueued(w io.Writer, reason, retry string) {
	reason, _, _ = strings.Cut(reason, "\n")
	fmt.Fprintf(w, "roborev: commit not queued for review: %s\n", reason)
	if retry != "" {
		fmt.Fprintf(w, "roborev: %s\n", retry)
	}
	fmt.Fprintln(w, "roborev: run 'roborev doctor' to diagnose")
}

// daemonErrorMessage returns the error a daemon response reports, or the
// status code when the body has none.
func daemonErrorMessage(status int, body []byte) string {
	var resp struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &resp); err == nil && resp.Error != "" {
		return resp.Error
	}
	return fmt.Sprintf("daemon returned %d", status)
}

// hookLog appends a single JSONL entry to the post-commit log.
// Best-effort: errors are silently ignored so the hook never
// blocks a commit.
func hookLog(repo, outcome, message string) {
	logPath := postCommitLogPath()

	entry := struct {
		TS      string `json:"ts"`
		Repo    string `json:"repo"`
		Outcome string `json:"outcome"`
		Message string `json:"message"`
	}{
		TS:      time.Now().Format(time.RFC3339),
		Repo:    repo,
		Outcome: outcome,
		Message: message,
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	data = append(data, '\n')

	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(
		logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600,
	)
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Chmod(0o600)
	_, _ = f.Write(data)
}

func truncateBytes(b []byte, max int) string {
	if len(b) <= max {
		return string(b)
	}
	return string(b[:max]) + "..."
}

func schedulePostCommitBatch(ctx context.Context, root string, batch postCommitBatchDecision) error {
	if err := ensureDaemonWith(true); err != nil {
		return err
	}
	body, err := json.Marshal(daemon.PostCommitScheduleRequest{RepoPath: root, Branch: batch.Branch, Head: batch.Head})
	if err != nil {
		return err
	}
	global, _ := config.LoadGlobal()
	ep := getDaemonEndpoint()
	response, err := newDaemonAPI(ep.BaseURL(), hookHTTPClient(ep, config.ResolveHookTimeout(root, global))).SchedulePostCommitRaw(ctx, nil, roborevclient.WithBody(body))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("daemon returned HTTP %d", response.StatusCode)
	}
	return nil
}

func postCommitPaused(ctx context.Context, root string) (bool, error) {
	global, _ := config.LoadGlobal()
	ep := getDaemonEndpoint()
	response, err := newDaemonAPI(ep.BaseURL(), hookHTTPClient(ep, config.ResolveHookTimeout(root, global))).GetPostCommitPaused(ctx, &generated.GetPostCommitPausedRequestOptions{Query: &generated.GetPostCommitPausedQuery{RepoPath: root}})
	if err != nil {
		return false, err
	}
	if response == nil {
		return false, errors.New("empty pause response")
	}
	return response.Paused, nil
}
