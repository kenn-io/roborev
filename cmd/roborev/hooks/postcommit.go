// Package hooks holds the commands that Git hooks and coding-agent hooks run.
package hooks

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
	"go.kenn.io/kit/textcut"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/postcommit"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

// hookHTTPClient returns an HTTP client for hook requests with the given
// timeout, which bounds how long the hook waits for the daemon so a stalled
// daemon never blocks a commit. The timeout is resolved from config (see
// config.ResolveHookTimeout). Tests override this variable to inject custom
// transports.
var hookHTTPClient = func(endpoint daemonapi.DaemonEndpoint, timeout time.Duration) *http.Client {
	return endpoint.HTTPClient(timeout)
}

// testHookAfterBatchPlan runs after batch planning and before the enqueue
// request is built. Tests use it to simulate concurrent git activity.
var testHookAfterBatchPlan = func() {}

func PostCommitCmd() *cobra.Command {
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
			if flushBranch == "" && git.IsRebaseInProgress(root) && !git.IsApplyingPatches(root) {
				hookLog(root, "skip", "rebase in progress")
				return nil
			}

			// Migrate stale relative core.hooksPath to absolute
			// so linked worktrees resolve hooks correctly.
			_ = gitrepo.EnsureAbsoluteHooksPath(ctx, root)
			var batch postcommit.Decision
			var configFailure string
			batchSize := 0
			quietPeriod := time.Duration(0)
			unlock, err := postcommit.AcquireLock(ctx, root)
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
				batch = postcommit.Decision{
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
					configFailure = fmt.Sprintf("load quiet-period config: %v", err)
					break
				}
				batchSize, err = config.ResolvePostCommitBatchSizeWithError(root)
				if err != nil {
					configFailure = fmt.Sprintf("load batch config: %v", err)
					break
				}
				if flushBranch != "" {
					batch = postcommit.PlanStoredBatch(
						ctx, root, batchSize, flushBranch, flushHead,
					)
					// If a quiet-period flush fires after the branch was
					// renamed, follow the branch that now sits at quietHead so
					// the waiting commits are reviewed instead of silently
					// dropped.
					if quietHead != "" && batch.Head == "" {
						if renamed := findBranchAtHead(ctx, root, flushBranch, quietHead); renamed != "" {
							flushBranch = renamed
							batch = postcommit.PlanStoredBatch(
								ctx, root, batchSize, flushBranch, flushHead,
							)
						}
					}
				} else {
					batch = postcommit.PlanBatch(ctx, root, batchSize, quietPeriod > 0)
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
			keepPending := func(singleCommit bool) string {
				if batch.Track {
					if batch.Reason != "" {
						return ""
					}
					if err := postcommit.ExtendPendingTip(ctx, root, batch); err != nil {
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
					relock, err := postcommit.AcquireLock(ctx, root)
					if err != nil {
						hookLog(root, "fail", fmt.Sprintf("record pending commit: acquire post-commit lock: %v", err))
						return ""
					}
					defer func() { _ = relock() }()
				}
				recorded, err := postcommit.RememberFailed(ctx, root, pendingBranch, pendingHead)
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

			if configFailure != "" {
				return failed(configFailure, configFailure, flushBranch == "")
			}
			// Compare the planned tip, rather than resolving the branch separately:
			// git can advance the ref even while its post-commit hook waits on our lock.
			if quietHead != "" && batch.Head != quietHead {
				hookLog(root, "skip", fmt.Sprintf(
					"quiet flush skipped branch=%s expected_head=%s current_head=%s",
					flushBranch, git.ShortSHA(quietHead), git.ShortSHA(batch.Head),
				))
				return nil
			}
			testHookAfterBatchPlan()
			if flush && !batch.Enabled {
				hookLog(root, "skip", "batch flush disabled")
				return nil
			}
			upgradeDeferred := false
			if batch.Enabled && !batch.Ready && (!flush || batch.Pending == 0) {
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
					upgradeDeferred = errors.Is(err, lifecycle.ErrUpgradeDeferred)
					// If the timer cannot be registered, enqueue the accumulated range
					// now. The checkpoint still advances only after a successful enqueue.
					if !upgradeDeferred {
						hookLog(root, "fail", fmt.Sprintf("schedule quiet flush: %v", err))
					}
				}
			}

			if !upgradeDeferred {
				if err := lifecycle.EnsureDaemonForHook(); err != nil {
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
			// AdvanceBatch still advances the planned branch.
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
			if ref, ok := postcommit.BranchReviewRange(
				ctx, root, baseBranch, headRef, branchName,
			); ok {
				gitRef = ref
			}
			// A retry of a failed branch review drains the recorded range
			// through BranchReviewRange, so it keeps the branch scope.
			singleCommit := !batch.Enabled
			reqBody, err := session.EncodeEnqueueRequest(daemonapi.EnqueueRequest{
				RepoPath: root,
				GitRef:   gitRef,
				Branch:   branchName,
				Source:   "post_commit",
			})
			if err != nil {
				return failed(err.Error(), err.Error(), singleCommit)
			}

			// Resolve the hook timeout from config (per-repo > global >
			// platform default). ResolveHookTimeout is strictly filesystem-only
			// (it reads .roborev.toml directly and never spawns git), so it adds
			// no git-subprocess latency to the hook. A failed global load falls
			// back to the platform default inside Resolve.
			globalCfg, _ := config.LoadGlobal()
			timeout := config.ResolveHookTimeout(root, globalCfg)

			ep := lifecycle.GetDaemonEndpoint()
			resp, err := session.NewDaemonAPI(ep.BaseURL(), hookHTTPClient(ep, timeout)).EnqueueJobRaw(cmd.Context(), nil, roborevclient.WithBody(reqBody))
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
					shortResponseBody(body),
				), daemonErrorMessage(resp.StatusCode, body), singleCommit)
			}

			var skipped daemonapi.EnqueueSkippedResponse
			_ = json.Unmarshal(body, &skipped)
			var checkpointErr error
			paused := skipped.Skipped && skipped.Reason == daemonapi.ReviewsPausedReason
			if paused && (!batch.ClearCheckpoint || batch.HadPending) {
				keepPending(false)
			} else {
				checkpointErr = postcommit.AdvanceBatch(ctx, root, batch)
			}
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
	ancestors := postcommit.PushedAncestorBranches(ctx, root, branches, pushedHeads)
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
	cmd := PostCommitCmd()
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{
		"--repo", branchRoot, "--flush", "--flush-branch", branch,
		"--flush-head", head,
	})
	_ = cmd.Execute()
}

// EnqueueCmd returns a hidden backward-compatibility alias
// for PostCommitCmd. Old hooks that call `roborev enqueue`
// continue to work.
func EnqueueCmd() *cobra.Command {
	cmd := PostCommitCmd()
	cmd.Use = "enqueue"
	cmd.Hidden = true
	return cmd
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
	logPath := postcommit.LogPath()

	entry := struct {
		TS      string `json:"ts"`
		Repo    string `json:"repo"`
		Outcome string `json:"outcome"`
		Message string `json:"message"`
	}{
		TS:      time.Now().Format(time.RFC3339),
		Repo:    strings.ToValidUTF8(repo, "\uFFFD"),
		Outcome: outcome,
		Message: strings.ToValidUTF8(message, "\uFFFD"),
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

func shortResponseBody(body []byte) string {
	if len(body) <= 200 {
		return string(body)
	}
	return textcut.PrefixBytes(string(body), 200) + "..."
}

func findBranchAtHead(ctx context.Context, root, excludeBranch, targetHead string) string {
	branches, err := git.BranchesContaining(ctx, root, targetHead)
	if err != nil {
		return ""
	}
	for _, b := range branches {
		if b == excludeBranch {
			continue
		}
		if sha, err := git.ResolveSHACtx(ctx, root, "refs/heads/"+b); err == nil && sha == targetHead {
			return b
		}
	}
	return ""
}

func schedulePostCommitBatch(ctx context.Context, root string, batch postcommit.Decision) error {
	if err := lifecycle.EnsureDaemonWith(true); err != nil {
		return err
	}
	body, err := json.Marshal(daemonapi.PostCommitScheduleRequest{RepoPath: root, Branch: batch.Branch, Head: batch.Head})
	if err != nil {
		return fmt.Errorf("encode schedule request: %w", err)
	}
	global, _ := config.LoadGlobal()
	ep := lifecycle.GetDaemonEndpoint()
	response, err := session.NewDaemonAPI(ep.BaseURL(), hookHTTPClient(ep, config.ResolveHookTimeout(root, global))).SchedulePostCommitRaw(ctx, nil, roborevclient.WithBody(body))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("daemon returned HTTP %d", response.StatusCode)
	}
	return nil
}
