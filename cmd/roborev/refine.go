package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"
	gitworktree "go.kenn.io/kit/git/worktree"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/autofix"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/procutil"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/streamfmt"
	"go.kenn.io/roborev/internal/telemetry"
	"go.kenn.io/roborev/pkg/client/generated"
)

// postCommitWaitDelay is the delay after creating a commit before checking
// if a review was queued by the post-commit hook. Tests can override this.
var postCommitWaitDelay = 1 * time.Second

// refineOptions groups all CLI parameters for the refine command.
type refineOptions struct {
	plan              bool
	planOnly          bool
	stopOnStall       bool
	agentName         string
	model             string
	reasoning         string
	minSeverity       string
	maxIterations     int
	quiet             bool
	allowUnsafeAgents bool
	unsafeFlagChanged bool
	since             string
	branch            string
	allBranches       bool
	list              bool
	newestFirst       bool

	skipTrivialRereview bool
}

func refineCmd() *cobra.Command {
	var (
		opts refineOptions
		fast bool
	)

	cmd := &cobra.Command{
		Use:   "refine",
		Short: "Iterative review-fix loop until all reviews pass",
		Long: `Automatically address failed code reviews in a loop.

Refine finds failed reviews on the current branch, runs an agent to fix
them, commits the changes, then waits for re-review. If the new commit
also fails review, it tries again. Once all per-commit reviews pass, it
runs a branch-level review covering the full commit range and addresses
any findings from that too. The loop continues until everything passes
or --max-iterations is reached.

Unlike 'roborev fix' (which is a single-pass fix with no re-review),
refine is fully automated: it reviews, fixes, re-reviews, and iterates.

The agent runs in an isolated worktree so your working tree is not
modified during the process.

Prerequisites:
- Must be in a git repository with a clean working tree
- Must be on a feature branch (or use --since on the default branch)

Use --since to specify a starting commit when on the main branch or to
limit how far back to look for reviews to address.

Automatic hook reviews still run.

Use --list to preview which reviews would be refined without running.
Use --branch to validate the current branch before refining.
Use --all-branches to discover and refine all branches with failed reviews.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// --fast is shorthand for --reasoning fast
			opts.reasoning = resolveReasoningWithFast(
				opts.reasoning, fast,
				cmd.Flags().Changed("reasoning"),
			)
			opts.unsafeFlagChanged = cmd.Flags().Changed(
				"allow-unsafe-agents",
			)

			// Flag validation
			if opts.allBranches && opts.branch != "" {
				return fmt.Errorf(
					"--all-branches and --branch are " +
						"mutually exclusive",
				)
			}
			if opts.allBranches && opts.since != "" {
				return fmt.Errorf(
					"--all-branches and --since are " +
						"mutually exclusive",
				)
			}
			if opts.newestFirst && !opts.allBranches && !opts.list {
				return fmt.Errorf(
					"--newest-first requires " +
						"--all-branches or --list",
				)
			}
			if opts.list && opts.since != "" {
				return fmt.Errorf(
					"--list and --since are " +
						"mutually exclusive",
				)
			}

			if opts.list && (opts.plan || opts.planOnly) {
				return fmt.Errorf("--list cannot be used with --plan or --plan-only")
			}
			if opts.planOnly {
				return runRefinePlanOnly(cmd, opts)
			}
			if opts.list {
				return runRefineList(cmd, opts)
			}
			if opts.allBranches {
				return runRefineAllBranches(cmd, opts)
			}

			cwd, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("get working directory: %w", err)
			}

			return runRefine(cmd.Context(), RunContext{
				WorkingDir: cwd,
			}, opts)
		},
	}

	cmd.Flags().StringVar(&opts.agentName, "agent", "", "agent to use for addressing findings (default: from config)")
	cmd.Flags().StringVar(&opts.model, "model", "", "model for agent (format varies: opencode uses provider/model, others use model name)")
	cmd.Flags().StringVar(&opts.reasoning, "reasoning", "", "reasoning level: legacy presets fast, standard (default), thorough, maximum; exact tiers low, medium, high, xhigh, max")
	cmd.Flags().StringVar(&opts.minSeverity, "min-severity", "", "minimum finding severity to address: critical, high, medium, or low")
	cmd.Flags().BoolVar(
		&opts.skipTrivialRereview, "skip-trivial-rereview", false,
		"do not wait for re-reviews of fixes that change only docs and tests",
	)
	cmd.Flags().BoolVar(&opts.plan, "plan", false, "plan each fix before implementing")
	cmd.Flags().BoolVar(&opts.planOnly, "plan-only", false, "print and store plans for existing failed reviews without edits or new reviews")
	cmd.Flags().BoolVar(&fast, "fast", false, "shorthand for --reasoning fast")
	cmd.Flags().IntVar(&opts.maxIterations, "max-iterations", 10, "maximum refinement iterations")
	cmd.Flags().BoolVar(&opts.stopOnStall, "stop-on-stall", false, "stop with an error at a refine stall advisory")
	cmd.Flags().BoolVar(&opts.quiet, "quiet", false, "suppress agent output, show elapsed time instead")
	cmd.Flags().BoolVar(&opts.allowUnsafeAgents, "allow-unsafe-agents", false, "allow agents to run without sandboxing")
	cmd.Flags().StringVar(&opts.since, "since", "", "base commit to refine from (exclusive, like git's .. range)")
	cmd.Flags().StringVar(&opts.branch, "branch", "", "validate current branch before refining")
	cmd.Flags().BoolVar(&opts.allBranches, "all-branches", false, "discover and refine all branches with failed reviews")
	cmd.Flags().BoolVar(&opts.list, "list", false, "list reviews that would be refined without running")
	cmd.Flags().BoolVar(&opts.newestFirst, "newest-first", false, "process branches/jobs newest first (requires --all-branches or --list)")
	registerAgentCompletion(cmd)
	registerReasoningCompletion(cmd)

	return cmd
}

// stepTimer tracks elapsed time for quiet mode display
type stepTimer struct {
	start  time.Time
	stop   chan struct{}
	done   chan struct{}
	prefix string
}

var isTerminal = func(fd uintptr) bool {
	return isatty.IsTerminal(fd)
}

func newStepTimer() *stepTimer {
	return &stepTimer{start: time.Now()}
}

func (t *stepTimer) elapsed() string {
	d := time.Since(t.start)
	return fmt.Sprintf("[%d:%02d]", int(d.Minutes()), int(d.Seconds())%60)
}

// startLive begins a live-updating timer display. Call stopLive() when done.
func (t *stepTimer) startLive(prefix string) {
	t.prefix = prefix
	t.stop = make(chan struct{})
	t.done = make(chan struct{})
	t.start = time.Now()

	go func() {
		defer close(t.done)
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		// Print initial state
		fmt.Printf("\r%s %s", t.prefix, t.elapsed())

		for {
			select {
			case <-t.stop:
				return
			case <-ticker.C:
				fmt.Printf("\r%s %s", t.prefix, t.elapsed())
			}
		}
	}()
}

// stopLive stops the live timer and prints the final elapsed time
func (t *stepTimer) stopLive() {
	if t.stop != nil {
		close(t.stop)
		<-t.done // Wait for goroutine to exit
	}
	// Clear line and print final time with newline
	fmt.Printf("\r%s %s\n", t.prefix, t.elapsed())
}

// validateRefineContext validates git and branch preconditions for refine.
// Returns repoPath, currentBranch, base, mergeBase, or an error.
// base is the ref that HEAD was diverged from — the branch's upstream
// tracking ref when configured, otherwise the repository's default branch.
// If branchFlag is non-empty, validates that the user is on that branch.
// This validation happens before any daemon interaction.
func validateRefineContext(
	ctx context.Context, cwd, since, branchFlag string,
) (repoPath, currentBranch, base, mergeBase string, err error) {
	repoPath, err = gitrepo.Root(ctx, cwd)
	if err != nil {
		return "", "", "", "",
			fmt.Errorf("not in a git repository: %w", err)
	}

	if git.IsRebaseInProgress(repoPath) {
		return "", "", "", "",
			fmt.Errorf(
				"rebase in progress - " +
					"complete or abort it first",
			)
	}

	if !git.IsWorkingTreeClean(repoPath) {
		return "", "", "", "",
			fmt.Errorf(
				"working tree not clean - " +
					"commit or stash your changes first",
			)
	}

	currentBranch = gitrepo.CurrentBranch(ctx, repoPath)
	if !utf8.ValidString(repoPath) || !utf8.ValidString(refineMainRoot(ctx, repoPath)) || !utf8.ValidString(currentBranch) {
		return "", "", "", "", fmt.Errorf("invalid UTF-8 in repository path or branch")
	}

	// --branch: validate the user is on the expected branch
	if branchFlag != "" && currentBranch != branchFlag {
		return "", "", "", "", fmt.Errorf(
			"not on branch %q (currently on %q) -- "+
				"run 'git checkout %s' first",
			branchFlag, currentBranch, branchFlag,
		)
	}

	if since != "" {
		// --since provides an explicit merge base, so upstream/default-branch
		// resolution is unnecessary. Skip it so a misconfigured or unfetched
		// upstream doesn't block an otherwise-valid --since invocation.
		mergeBase, err = gitrepo.Resolve(ctx, repoPath, since)
		if err != nil {
			return "", "", "", "",
				fmt.Errorf(
					"cannot resolve --since %q: %w",
					since, err,
				)
		}
		isAncestor, ancestorErr := gitrepo.IsAncestor(ctx,
			repoPath, mergeBase, "HEAD")

		if ancestorErr != nil {
			return "", "", "", "",
				fmt.Errorf(
					"checking --since ancestry: %w",
					ancestorErr,
				)
		}
		if !isAncestor {
			return "", "", "", "",
				fmt.Errorf(
					"--since %q is not an ancestor of HEAD",
					since,
				)
		}
	} else {
		base = git.GetBranchBase(repoPath, "HEAD")
		if base == "" {
			// Prefer the current branch's upstream tracking ref only when it
			// resolves to a trunk-named branch (e.g., local main tracking
			// upstream/main in a fork). A branch tracking its own remote
			// counterpart is not trunk — use GetDefaultBranch instead.
			upstream, uerr := git.GetUpstream(repoPath, "HEAD")
			if missing, ok := errors.AsType[*git.UpstreamMissingError](uerr); ok {
				return "", "", "", "",
					fmt.Errorf(
						"%w (run 'git fetch' or pass --since)", missing,
					)
			}
			if uerr != nil {
				return "", "", "", "",
					fmt.Errorf(
						"resolve upstream for HEAD: %w (pass --since to skip)", uerr,
					)
			}
			if upstream != "" && git.UpstreamIsTrunk(repoPath, "HEAD") {
				base = upstream
			}
		}
		if base == "" {
			base, err = gitrepo.DefaultBranch(ctx, repoPath)
			if err != nil {
				return "", "", "", "",
					fmt.Errorf(
						"cannot determine default branch: %w", err,
					)
			}
		}

		if git.IsOnBaseBranch(repoPath, currentBranch, base) {
			return "", "", "", "", fmt.Errorf(
				"refusing to refine on %s branch "+
					"without --since flag",
				currentBranch,
			)
		}

		mergeBase, err = git.GetMergeBase(
			repoPath, base, "HEAD",
		)
		if err != nil {
			return "", "", "", "",
				fmt.Errorf(
					"cannot find merge-base with %s: %w",
					base, err,
				)
		}
	}

	return repoPath, currentBranch, base, mergeBase, nil
}

// RunContext encapsulates the runtime context for the refine command,
// allowing tests to override the working directory and polling interval.
type RunContext struct {
	WorkingDir      string
	PollInterval    time.Duration
	PostCommitDelay time.Duration
}

// appendRefineFixGuidelines keeps trusted policy after all review context.
func appendRefineFixGuidelines(addressPrompt, guidelines string) string {
	if strings.TrimSpace(guidelines) == "" {
		return addressPrompt
	}
	addressPrompt += "\n\n" + autofix.GuidelinesEvaluationInstruction
	return autofix.AppendGuidelines(addressPrompt, guidelines)
}

func runRefine(ctx context.Context, runCtx RunContext, opts refineOptions) error {
	// 1. Validate git and branch context (before touching daemon)
	repoPath, currentBranch, base, mergeBase, err := validateRefineContext(
		ctx, runCtx.WorkingDir, opts.since, opts.branch,
	)
	if err != nil {
		return err
	}

	cfg, err := loadClientConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	// Resolve config-driven workflow settings before touching the daemon so
	// malformed repo config fails during validation, not after startup.
	resolvedReasoning, err := config.ResolveRefineReasoning(
		opts.reasoning, repoPath, cfg,
	)
	if err != nil {
		return err
	}
	reasoningLevel := agent.ParseReasoningLevel(resolvedReasoning)
	if err := config.ValidateRepoConfig(repoPath); err != nil {
		return fmt.Errorf("resolve workflow config: %w", err)
	}
	metadata, err := config.ResolveFixCommitMetadata(repoPath, cfg)
	if err != nil {
		return fmt.Errorf("resolve fix commit metadata: %w", err)
	}
	commitOpts := git.CommitOptions{
		Author:    metadata.Author,
		CoAuthors: metadata.CoAuthors,
	}
	resolution, err := agent.ResolveWorkflowConfig(
		opts.agentName, repoPath, cfg, "refine", resolvedReasoning,
	)
	if err != nil {
		return fmt.Errorf("resolve workflow config: %w", err)
	}

	// 2. Connect to daemon (only after all validation passes)
	if err := ensureDaemon(); err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}

	client, err := daemon.NewHTTPClientFromRuntime(ctx)
	if err != nil {
		return fmt.Errorf("cannot connect to daemon: %w", err)
	}
	client.BindCheckout(ctx, repoPath)
	if runCtx.PollInterval > 0 {
		client.SetPollInterval(runCtx.PollInterval)
	}

	// Determine delays
	commitWaitDelay := postCommitWaitDelay
	if runCtx.PostCommitDelay > 0 {
		commitWaitDelay = runCtx.PostCommitDelay
	}

	// Print branch context after successful connection
	if opts.since != "" {
		fmt.Printf("Refining commits since %s on branch %q\n", gitrepo.ShortSHA(mergeBase), currentBranch)
	} else {
		fmt.Printf("Refining branch %q (diverged from %s at %s)\n", currentBranch, base, gitrepo.ShortSHA(mergeBase))
	}

	allowUnsafe := resolveAllowUnsafeAgents(opts.allowUnsafeAgents, opts.unsafeFlagChanged, cfg)
	agent.SetAllowUnsafeAgents(allowUnsafe)
	if cfg != nil {
		agent.SetAnthropicAPIKey(cfg.AnthropicAPIKey)
	}

	// Get the agent with configured reasoning level (model applied after
	// backup determination to avoid baking the primary model into a
	// backup agent).
	addressAgent, err := selectRefineAgent(
		repoPath, cfg, resolution.PreferredAgent, reasoningLevel, resolution.BackupAgent,
	)
	if err != nil {
		return fmt.Errorf("no agent available: %w", err)
	}
	addressAgent, _ = applyModelForAgent(
		addressAgent, resolution.PreferredAgent, resolution.BackupAgent,
		opts.model, repoPath, cfg, "refine", resolvedReasoning,
	)
	fmt.Printf("Using agent: %s\n", addressAgent.Name())
	failover := func() agent.Agent {
		backup := foregroundBackup(ctx, os.Stderr, resolution, addressAgent.Name())
		if backup != nil {
			addressAgent = backup
		}
		return backup
	}

	// Resolve minimum severity filter
	minSev, err := config.ResolveRefineMinSeverity(
		opts.minSeverity, repoPath, cfg,
	)
	if err != nil {
		return fmt.Errorf("resolve min-severity: %w", err)
	}

	// 3. Refinement loop
	// Track current failed review - when a fix fails, we continue fixing it
	// before moving on to the next oldest failed commit
	var currentFailedReview *storage.Review
	var carriedAttempts []storage.Response
	var chainHead string
	var stall refineStallTracker
	observeStall := func(review *storage.Review) error {
		if !stall.observeReview(ctx, repoPath, review) {
			return nil
		}
		files := make([]string, 0, len(stall.previous))
		for file := range stall.previous {
			files = append(files, file)
		}
		sort.Strings(files)
		var reasons []string
		if stall.rounds == 3 {
			reasons = append(reasons, "three consecutive fix rounds received failing findings in the same or fewer located files")
		}
		if stall.severityRounds == 3 {
			reasons = append(reasons, "three consecutive fix rounds received no fewer High plus Medium findings")
		}
		advisory := "Refine advisory: " + strings.Join(reasons, "; ") + "."
		if len(files) > 0 {
			advisory += " Located files: " + strings.Join(files, ", ") + "."
		}
		advisory += " Change the plan, or split the change into smaller reviewable pieces."
		fmt.Println(advisory)
		if err := client.AddComment(ctx, review.JobID, "roborev-refine", advisory); err != nil {
			fmt.Printf("Warning: failed to save refine advisory: %v\n", err)
		}
		if opts.stopOnStall {
			return fmt.Errorf("refine stalled: review remains open")
		}
		return nil
	}
	// Track reviews we've given up on this run to avoid re-selecting them
	skippedReviews := make(map[int64]bool)
	// Automatic reviews remain untouched; skips last only for this invocation.
	skippedFixes := make(map[string]bool)

	// A final fix can still have a deferred review. Recover and observe it
	// without permitting another fix or enqueueing a new branch review.
	for iteration := 1; iteration <= opts.maxIterations || stall.pendingFixSHA != ""; {
		// Get commits on current branch
		commits, err := git.GetCommitsSince(repoPath, mergeBase)
		if err != nil {
			return fmt.Errorf("cannot get commits: %w", err)
		}

		if len(commits) == 0 {
			fmt.Println("No commits on branch - nothing to refine")
			return nil
		}

		reviewCommits := commits
		if len(skippedFixes) > 0 {
			reviewCommits = slices.DeleteFunc(slices.Clone(commits), func(sha string) bool { return skippedFixes[sha] })
		}

		// Recover and observe the pending fix before selecting any other
		// failed commit, including when a previous review is still in memory.
		if stall.pendingFixSHA != "" {
			headSHA, err := gitrepo.Resolve(ctx, repoPath, "HEAD")
			if err != nil {
				return fmt.Errorf("cannot resolve HEAD: %w", err)
			}
			rangeRef := mergeBase + ".." + headSHA
			pendingRefs := []string{stall.pendingFixSHA}
			if rangeRef != stall.pendingFixSHA {
				pendingRefs = append(pendingRefs, rangeRef)
			}

			branchName := gitrepo.CurrentBranch(ctx, repoPath)
			// A quiet period batches hook reviews even at the default batch size.
			// On a config error, still search; an unmatched lookup is harmless.
			// A repo that acts on its first failed review reviews every commit
			// at once, but the commit after the setting lands can drain an
			// older checkpoint into a range job only this lookup finds.
			if config.RefineNeedsRangeReview(ctx, repoPath) {
				hookJob, err := client.FindPostCommitRangeReviewForHead(ctx, repoPath, branchName, headSHA)
				if err != nil {
					return fmt.Errorf("fetch pending post-commit range review: %w", err)
				}
				if hookJob != nil && hookJob.GitRef != stall.pendingFixSHA && hookJob.GitRef != rangeRef {
					pendingRefs = append(pendingRefs, hookJob.GitRef)
				}
			}
			for _, pendingRef := range pendingRefs {
				pendingReview, pendingJob, err := resolvePendingReviewRef(ctx, client, repoPath, pendingRef)
				if err != nil {
					if waitAbandoned(ctx, err) {
						return err
					}
					if pendingJob == nil {
						return fmt.Errorf("fetch pending fix review: %w", err)
					}
					fmt.Printf("Warning: review failed: %v\n", err)
					stall.resetSignals()
					continue
				}
				if pendingJob != nil && pendingReview == nil {
					// A terminal job without a review is an unable re-review. Do
					// not carry its signals into another commit's review chain.
					stall.resetSignals()
				}
				if pendingReview == nil {
					continue
				}
				if pendingReview.Closed || pendingReview.Verdict() != "F" {
					if pendingReview.Verdict() == "P" && reviewRangeCoversRefineRange(
						ctx, repoPath, pendingRef, mergeBase, headSHA,
					) {
						fmt.Println("\nAll reviews passed! Branch is ready.")
						return nil
					}
					if currentFailedReview != nil && currentFailedReview.JobID == pendingReview.JobID {
						currentFailedReview = nil
					}
					stall.reset()
					continue
				}
				// Finish observing this fix before another open review can
				// replace its chain, including on the final iteration.
				currentFailedReview = pendingReview
				break
			}
		}

		// Only search for a new failed review if we don't have one to work on
		// (either first iteration, or previous fix passed).
		if currentFailedReview == nil {
			currentFailedReview, err = findFailedReviewForBranch(ctx, client, repoPath, reviewCommits, skippedReviews)
			if err != nil {
				return fmt.Errorf("error finding reviews: %w", err)
			}
		}

		if currentFailedReview == nil {
			// Check for pending jobs before triggering a branch review
			pendingJob, err := findPendingJobForBranch(ctx, client, repoPath, reviewCommits)
			if err != nil {
				return fmt.Errorf("error checking pending jobs: %w", err)
			}
			if pendingJob != nil {
				// Wait for the pending job to complete, then loop back to check its result
				// This does NOT consume an iteration - we only count actual fix attempts
				fmt.Printf("Waiting for in-progress review (job %d)...\n", pendingJob.ID)
				review, err := client.WaitForReview(ctx, pendingJob.ID)
				if err != nil {
					if waitAbandoned(ctx, err) {
						return err
					}
					fmt.Printf("Warning: review failed: %v\n", err)
					stall.resetSignals()
					if iteration > opts.maxIterations {
						break
					}
					continue // Loop back, will re-check
				}
				if err := observeStall(review); err != nil {
					return err
				}
				verdict := review.Verdict()
				if verdict == "F" && !review.Closed {
					currentFailedReview = review
				} else if verdict == "P" {
					if err := client.MarkReviewClosed(ctx, review.JobID); err != nil {
						fmt.Printf("Warning: failed to close review (job %d): %v\n", review.JobID, err)
					}
					continue // Loop back to check for more
				}
				// If we have a failed review now, fall through to address it
				// Otherwise loop back
				if currentFailedReview == nil {
					continue
				}
			} else {
				// No pending commit jobs and no failed reviews - check for branch review
				// Resolve HEAD to SHA to ensure stable rangeRef (avoids stale results if HEAD moves)
				headSHA, err := gitrepo.Resolve(ctx, repoPath, "HEAD")
				if err != nil {
					return fmt.Errorf("cannot resolve HEAD: %w", err)
				}
				rangeRef := mergeBase + ".." + headSHA

				var review *storage.Review
				// Check for a pending branch review first. If it completed since
				// its status was checked, recover the result before the limit or enqueue.
				existingJob, err := client.FindPendingJobForRef(ctx, repoPath, rangeRef)
				if err != nil {
					return fmt.Errorf("error checking for existing branch review: %w", err)
				}

				var jobID int64
				if existingJob != nil {
					// Note: We don't filter by agent here because the --agent flag controls
					// the ADDRESSING agent (which fixes code), not the REVIEW agent.
					// We use the SHA-based rangeRef to ensure we only reuse jobs for the
					// exact same HEAD - if HEAD has moved, we want a fresh review.
					fmt.Printf("Waiting for in-progress branch review (job %d)...\n", existingJob.ID)
					jobID = existingJob.ID
				} else {
					// Check the exact range after pending jobs so we also catch
					// a review that finished between the two lookups.
					review, err = client.GetReviewBySHA(ctx, repoPath, rangeRef)
					if err != nil {
						return fmt.Errorf("fetch branch review: %w", err)
					}
					if review != nil && stall.pendingFixSHA == "" {
						// Only a pending fix can be confirmed by a previous pass.
						if review.Closed || skippedReviews[review.ID] || review.Verdict() != "F" ||
							review.Job == nil || !isFixCandidateJob(*review.Job) {
							review = nil
						}
					} else if review != nil && review.Closed && review.Verdict() != "P" {
						stall.reset()
						review = nil
					}
				}

				if review == nil && jobID == 0 {
					// Past the limit, refine enqueues nothing new. A hook batch that
					// has not been enqueued yet, such as one waiting on a quiet-period
					// timer, leaves the final fix's stall signal unchecked.
					if iteration > opts.maxIterations {
						break
					}
					// No pending or completed branch review - enqueue a new one.
					fmt.Println("No individual failed reviews - running branch review...")
					jobID, err = client.EnqueueReview(ctx, repoPath, rangeRef, "")
					if err != nil {
						return fmt.Errorf("failed to enqueue branch review: %w", err)
					}
					fmt.Printf("Waiting for branch review (job %d)...\n", jobID)
				}

				if review == nil {
					review, err = client.WaitForReview(ctx, jobID)
					if skipped, ok := errors.AsType[*daemon.ReviewSkippedError](err); ok {
						// Nothing on the branch reaches a reviewer, so
						// there is nothing to fix.
						fmt.Printf("\nSkipped: %s\n", skipped.Reason)
						return nil
					}
					if err != nil {
						if waitAbandoned(ctx, err) {
							return err
						}
						return fmt.Errorf("branch review failed: %w", err)
					}
				}

				if err := observeStall(review); err != nil {
					return err
				}
				verdict := review.Verdict()
				if verdict == "P" {
					fmt.Println("\nAll reviews passed! Branch is ready.")
					return nil
				}

				// Branch review failed - address its findings
				fmt.Printf("\nBranch review failed. Addressing findings...\n")
				currentFailedReview = review
			}
		}

		if err := observeStall(currentFailedReview); err != nil {
			return err
		}
		if iteration > opts.maxIterations {
			break
		}

		// Now we have a review to address - this counts as an iteration
		fmt.Printf("\n=== Refinement iteration %d/%d ===\n", iteration, opts.maxIterations)
		iteration++

		// Address the failed review
		liveTimer := opts.quiet && isTerminal(os.Stdout.Fd())
		if !opts.quiet {
			fmt.Printf("Addressing review (job %d)...\n", currentFailedReview.JobID)
		}

		if len(carriedAttempts) > 0 {
			if !refineReviewIncludes(ctx, repoPath, currentFailedReview, chainHead) {
				carriedAttempts = nil
				chainHead = ""
			}
		}

		// Get previous attempts for context (including legacy commit-based)
		var reviewCommitID int64
		var reviewGitRef string
		if currentFailedReview.Job != nil {
			reviewCommitID, reviewGitRef = currentFailedReview.Job.LegacyCommentLookupTarget()
		}
		previousAttempts, err := client.GetAllCommentsForJob(ctx, currentFailedReview.JobID, reviewCommitID, reviewGitRef)
		if err != nil {
			return fmt.Errorf("fetch previous comments: %w", err)
		}
		// Keep earlier reviews in the prompt without posting their comments again.
		previousAttempts = append(carriedAttempts, previousAttempts...)

		// Build address prompt
		refineJob := currentFailedReview.Job
		if refineJob == nil && currentFailedReview.JobID > 0 {
			refineJob = &storage.ReviewJob{ID: currentFailedReview.JobID}
		}
		kataDiscussion := fetchKataDiscussionPromptForJob(ctx, getDaemonEndpoint().BaseURL(), refineJob, currentFailedReview)
		builder := prompt.NewBuilderWithConfig(nil, cfg).ForRepo(repoPath, 0).WithKataDiscussion(kataDiscussion)
		addressPrompt, err := builder.BuildAddressPrompt(currentFailedReview, previousAttempts, minSev)
		if err != nil {
			return fmt.Errorf("build address prompt: %w", err)
		}

		// Verify main repo state before planning or starting an agent.
		// Allow clean commits made on the same branch between iterations by
		// re-reading headBefore for this attempt.
		if err := verifyRefineCheckoutState(ctx, repoPath, "", currentBranch); err != nil {
			return err
		}
		headBefore, err := gitrepo.Resolve(ctx, repoPath, "HEAD")
		if err != nil {
			return fmt.Errorf("cannot determine HEAD: %w", err)
		}
		submodulesBeforeMain, err := snapshotRefineSubmodules(ctx, repoPath)
		if err != nil {
			return fmt.Errorf("snapshot submodule state: %w", err)
		}
		if dirtySubmodules := dirtyRefineSubmodules(submodulesBeforeMain); len(dirtySubmodules) > 0 {
			return dirtyRefineSubmodulesError(dirtySubmodules)
		}

		if opts.plan {
			planningPrompt, planErr := builder.BuildPlanPrompt(currentFailedReview, previousAttempts, minSev)
			if planErr != nil {
				return planErr
			}
			planCmd := &cobra.Command{}
			planCmd.SetContext(ctx)
			planCmd.SetOut(os.Stdout)
			addressPrompt, planErr = planFixAtRevision(ctx, planCmd, repoPath, headBefore, addressAgent, planningPrompt, addressPrompt, []int64{currentFailedReview.JobID}, fixOptions{quiet: opts.quiet}, cfg, failover)
			if planErr != nil {
				fmt.Printf("Planning error: %v\n", planErr)
				if _, stateChanged := errors.AsType[*planningStateError](planErr); stateChanged {
					return fmt.Errorf("planning cannot continue: %w", planErr)
				}
				fmt.Println("Will retry in next iteration")
				continue
			}
			// The newly persisted plan is part of the next re-review's history.
			previousAttempts, err = client.GetAllCommentsForJob(ctx, currentFailedReview.JobID, reviewCommitID, reviewGitRef)
			if err != nil {
				return err
			}
			previousAttempts = append(carriedAttempts, previousAttempts...)
		}
		addressPrompt = appendRefineFixGuidelines(addressPrompt, cfg.FixGuidelines)

	retryImplementation:
		// Create temp worktree to isolate agent from user's working tree
		wt, err := createRefineWorktreeAtRef(ctx, repoPath, headBefore)
		if err != nil {
			return fmt.Errorf("create worktree: %w", err)
		}
		worktreePath := wt.Dir
		// Detach cancellation so worktree removal still succeeds after ctx
		// cancellation. Not deferred because we are inside a loop.
		closeWorktree := func() {
			_ = wt.Close(context.WithoutCancel(ctx))
		}

		submodulesBeforeAgent, err := snapshotRefineSubmodules(ctx, worktreePath)
		if err != nil {
			closeWorktree()
			return fmt.Errorf("snapshot submodule state: %w", err)
		}
		if dirtySubmodules := dirtyRefineSubmodules(submodulesBeforeAgent); len(dirtySubmodules) > 0 {
			closeWorktree()
			return dirtyRefineSubmodulesError(dirtySubmodules)
		}

		// Save exclusions before the agent can create or move branches.
		runner := git.UserConfigRunner()
		exclusions, _, err := runner.Run(ctx, worktreePath, nil, "rev-parse", "--not", headBefore, "--all")
		if err != nil {
			closeWorktree()
			return fmt.Errorf("snapshot worktree refs: %w", err)
		}

		prepared, prepareErr := builder.Prepare(addressPrompt, prompt.SnapshotTarget{RepoPath: worktreePath, ConfigRepoPath: repoPath})
		if prepareErr != nil {
			closeWorktree()
			return prepareErr
		}

		// Determine output writer
		var agentOutput io.Writer
		var fmtr *streamfmt.Formatter
		if opts.quiet {
			agentOutput = io.Discard
		} else {
			fmtr = streamfmt.New(
				os.Stdout,
				isTerminal(os.Stdout.Fd()),
				streamfmt.DecoderForAgent(addressAgent.Name()),
			)
			agentOutput = fmtr
		}

		// Run agent in isolated worktree (1 hour timeout)
		timer := newStepTimer()
		if liveTimer {
			timer.startLive(fmt.Sprintf("Addressing review (job %d)...", currentFailedReview.JobID))
		}
		fixCtx, fixCancel := withAgentCallTimeout(ctx)
		output, agentErr := addressAgent.Review(fixCtx, worktreePath, "HEAD", prepared.Prompt, agentOutput)
		fixCancel()
		if prepared.Cleanup != nil {
			prepared.Cleanup()
		}
		if fmtr != nil {
			fmtr.Flush()
		}

		// Show elapsed time
		if liveTimer {
			timer.stopLive()
		} else if opts.quiet {
			fmt.Printf("Addressing review (job %d)... %s\n", currentFailedReview.JobID, timer.elapsed())
		} else {
			fmt.Printf("Agent completed %s\n", timer.elapsed())
		}

		// Safety checks on main repo (before applying any changes).
		// Detach cancellation so a canceled agent run still detects caller edits
		// and cleans up its temporary worktree.
		if stateErr := verifyRefineCheckoutState(
			context.WithoutCancel(ctx), repoPath, headBefore, currentBranch,
		); stateErr != nil {
			closeWorktree()
			return stateErr
		}

		changedMainSubmodules, err := changedRefineSubmodules(
			ctx, repoPath, submodulesBeforeMain,
		)
		if err != nil {
			closeWorktree()
			return fmt.Errorf("check submodule changes: %w", err)
		}
		if len(changedMainSubmodules) > 0 {
			closeWorktree()
			return refineSubmoduleChangesError(changedMainSubmodules)
		}

		if agentErr != nil {
			closeWorktree()
			failed := addressAgent.Name()
			if backup := failover(); backup != nil {
				reportAgentSwitch(os.Stdout, failed, agentErr, backup.Name())
				goto retryImplementation
			}
			if opts.plan {
				if saveErr := client.AddComment(ctx, currentFailedReview.JobID, "roborev-refine", fmt.Sprintf("Implementation failed: %v\n\n%s", agentErr, output)); saveErr != nil {
					return saveErr
				}
			}
			fmt.Printf("Agent error: %v\n", agentErr)
			fmt.Println("Will retry in next iteration")
			continue
		}

		changedSubmodules, err := changedRefineSubmodules(
			ctx, worktreePath, submodulesBeforeAgent,
		)
		if err != nil {
			closeWorktree()
			return fmt.Errorf("check submodule changes: %w", err)
		}
		if len(changedSubmodules) > 0 {
			closeWorktree()
			return refineSubmoduleChangesError(changedSubmodules)
		}

		// A clean checkout only counts if HEAD includes a new commit.
		capture := !git.IsWorkingTreeClean(worktreePath)
		if !capture {
			commits, _, err := runner.Run(ctx, worktreePath, bytes.NewReader(exclusions), "rev-list", "-1", "HEAD", "--stdin")
			if err != nil {
				closeWorktree()
				return fmt.Errorf("check for new worktree commits: %w", err)
			}
			capture = len(commits) > 0
		}
		var patch string
		if capture {
			patch, err = wt.CapturePatch(ctx)
		}
		closeWorktree()
		if err != nil {
			return fmt.Errorf("capture worktree patch: %w", err)
		}
		if patch == "" {
			stall.reset()

			// When severity filtering is active and the agent
			// signals all findings are below threshold, treat as
			// resolved rather than a fix failure. Require the
			// marker to stand alone so prose findings echoed
			// alongside it cannot silently close the review.
			if minSev != "" && config.IsMarkerOnlyOutput(output) {
				fmt.Println(
					"All findings below severity " +
						"threshold - closing review",
				)
				if err := client.MarkReviewClosed(ctx,
					currentFailedReview.JobID,
				); err != nil {
					fmt.Printf(
						"Warning: failed to close "+
							"review (job %d): %v\n",
						currentFailedReview.JobID, err,
					)
				}
				currentFailedReview = nil
				continue
			}

			fmt.Println("Agent made no changes - skipping this review")
			if err := client.AddComment(ctx, currentFailedReview.JobID, "roborev-refine", "No changes made.\n\n"+output); err != nil {
				fmt.Printf("Warning: failed to add comment to job %d: %v\n", currentFailedReview.JobID, err)
			}
			skippedReviews[currentFailedReview.ID] = true
			currentFailedReview = nil
			continue
		}

		if stateErr := verifyRefineCheckoutState(
			context.WithoutCancel(ctx), repoPath, headBefore, currentBranch,
		); stateErr != nil {
			return stateErr
		}
		// Stage the patch so new ignore rules can't hide files the agent committed.
		if _, _, err := git.UserConfigRunner().Run(ctx, repoPath, strings.NewReader(patch), "apply", "--index", "--binary", "-"); err != nil {
			return fmt.Errorf("apply worktree patch: %w", err)
		}

		commitMsg := fmt.Sprintf("Address review findings (job %d)\n\n%s", currentFailedReview.JobID, summarizeAgentOutput(output))
		newCommit, err := commitWithHookRetry(ctx, repoPath, commitMsg, addressAgent, opts.quiet, commitOpts, failover)
		if err != nil {
			return fmt.Errorf("failed to commit changes: %w", err)
		}
		fmt.Printf("Created commit %s\n", gitrepo.ShortSHA(newCommit))
		reportCLIActionOutput(os.Stdout, telemetry.EventFindingFixed)

		// Add response recording what was done
		responseText := fmt.Sprintf("Created commit %s to address findings\n\n%s", gitrepo.ShortSHA(newCommit), output)
		var skippedCommits []string
		if opts.skipTrivialRereview {
			if commits, ok := refineTrivialFixCommits(ctx, repoPath, headBefore, newCommit); ok {
				skippedCommits = commits
				responseText += "\n\n" + refineSkipNote
			}
		}
		if err := client.AddComment(ctx, currentFailedReview.JobID, "roborev-refine", responseText); err != nil {
			fmt.Printf("Warning: failed to add comment to job %d: %v\n", currentFailedReview.JobID, err)
		}

		carriedAttempts = append(previousAttempts, storage.Response{Responder: "roborev-refine", Response: responseText, CreatedAt: time.Now()})
		chainHead = newCommit
		stall.pendingFixSHA = newCommit

		// Close old review
		if err := client.MarkReviewClosed(ctx, currentFailedReview.JobID); err != nil {
			fmt.Printf("Warning: failed to close review (job %d): %v\n", currentFailedReview.JobID, err)
		}

		if len(skippedCommits) > 0 {
			stall.reset()
			fmt.Println(refineSkipNote)
			for _, sha := range skippedCommits {
				skippedFixes[sha] = true
			}
			currentFailedReview = nil
			continue
		}

		// Wait for new commit to be reviewed
		time.Sleep(commitWaitDelay)

		newJob, err := client.FindJobForCommit(ctx, repoPath, newCommit)
		if err != nil || newJob == nil {
			currentFailedReview = nil
			continue
		}

		fmt.Printf("Waiting for review of new commit (job %d)...\n", newJob.ID)
		review, err := client.WaitForReview(ctx, newJob.ID)
		if err != nil {
			if waitAbandoned(ctx, err) {
				return err
			}
			fmt.Printf("Warning: review failed: %v\n", err)
			stall.reset()
			stall.pendingFixSHA = newCommit
			currentFailedReview = nil
			continue
		}

		if err := observeStall(review); err != nil {
			return err
		}
		verdict := review.Verdict()
		if verdict == "P" {
			carriedAttempts = nil
			chainHead = ""
			fmt.Println("New commit passed review!")
			if err := client.MarkReviewClosed(ctx, review.JobID); err != nil {
				fmt.Printf("Warning: failed to close review (job %d): %v\n", review.JobID, err)
			}
			currentFailedReview = nil
		} else {
			fmt.Println("New commit failed review - continuing to address")
			currentFailedReview = review
		}
	}

	return fmt.Errorf("max iterations (%d) reached without all reviews passing", opts.maxIterations)
}

func refineMainRoot(ctx context.Context, root string) string {
	if mainRoot, err := gitrepo.MainRoot(ctx, root); err == nil {
		return mainRoot
	}
	return root
}

// Refine discovers failures in the same committed history as its per-SHA
// lookup. The daemon keeps uncommitted reviews scoped to this checkout.
func queryRefineFailures(ctx context.Context, root, branch string) ([]storage.ReviewJob, error) {
	// The worktree supplies the branch, but the main checkout owns its jobs.
	mainRoot := refineMainRoot(ctx, root)
	if !utf8.ValidString(root) || !utf8.ValidString(mainRoot) || !utf8.ValidString(branch) {
		return nil, fmt.Errorf("invalid UTF-8 in repository path or branch")
	}
	jobs, err := queryOpenJobMetadata(ctx, mainRoot, branch, generated.ListJobsQuery{SharedHistory: new(true)})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(jobs, func(j storage.ReviewJob) bool {
		return j.Status != storage.JobStatusDone || j.Verdict == nil || *j.Verdict != "F" || !isFixCandidateJob(j)
	}), nil
}

// A branch recorded by a review may be absent or point to unrelated work
// here. Preview and branch discovery must agree before attempting checkout.
func queryRefineBranchFailures(ctx context.Context, root, branch string) ([]storage.ReviewJob, error) {
	jobs, err := queryRefineFailures(ctx, root, branch)
	if err != nil {
		return nil, err
	}
	eligible := jobs[:0]
	for _, job := range jobs {
		if job.Branch != "" && !job.IsDirtyJob() {
			target, err := refineBranchTarget(ctx, root, job)
			if err != nil {
				return nil, err
			}
			if target == "" {
				continue
			}
		}
		eligible = append(eligible, job)
	}
	return eligible, nil
}

// runRefineList lists reviews that would be refined, without running.
// Filters to failed verdicts only (refine only cares about failures).
func runRefineList(
	cmd *cobra.Command, opts refineOptions,
) error {
	if err := ensureDaemon(); err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}
	ctx := cmd.Context()

	workDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get working directory: %w", err)
	}

	worktreeRoot, err := gitrepo.Root(ctx, workDir)
	if err != nil {
		return fmt.Errorf("not in a git repository: %w", err)
	}
	branch := opts.branch
	if opts.allBranches {
		branch = ""
	} else if branch == "" {
		branch = gitrepo.CurrentBranch(ctx, worktreeRoot)
	}
	failed, err := queryRefineBranchFailures(ctx, worktreeRoot, branch)
	if err != nil {
		return err
	}

	// Reverse for oldest-first by default (API returns newest first)
	if !opts.newestFirst {
		for i, j := 0, len(failed)-1; i < j; i, j = i+1, j-1 {
			failed[i], failed[j] = failed[j], failed[i]
		}
	}

	if len(failed) == 0 {
		cmd.Println("No failed reviews to refine.")
		return nil
	}

	cmd.Printf("Found %d failed review(s) to refine:\n\n", len(failed))

	refineListAddr := getDaemonEndpoint().BaseURL()
	for _, job := range failed {
		review, err := fetchReview(ctx, refineListAddr, job.ID)
		if err != nil {
			fmt.Fprintf(
				cmd.ErrOrStderr(),
				"Warning: could not fetch review for job %d: %v\n",
				job.ID, err,
			)
			continue
		}

		cmd.Printf("Job #%d\n", job.ID)
		cmd.Printf("  Git Ref:  %s\n", gitrepo.ShortSHA(job.GitRef))
		if job.Branch != "" {
			cmd.Printf("  Branch:   %s\n", job.Branch)
		}
		if job.CommitSubject != "" {
			cmd.Printf(
				"  Subject:  %s\n",
				truncateString(job.CommitSubject, 60),
			)
		}
		cmd.Printf("  Agent:    %s\n", job.Agent)
		if job.Model != "" {
			cmd.Printf("  Model:    %s\n", job.Model)
		}
		if job.FinishedAt != nil {
			cmd.Printf(
				"  Finished: %s\n",
				job.FinishedAt.Local().Format("2006-01-02 15:04:05"),
			)
		}
		summary := firstLine(review.Output)
		if summary != "" {
			cmd.Printf("  Summary:  %s\n", summary)
		}
		cmd.Println()
	}

	cmd.Println("To refine: roborev refine")
	return nil
}

// runRefineAllBranches discovers all branches with failed reviews and
// refines each one in sequence, checking out each branch in turn.
// The user's explicit --all-branches flag serves as confirmation for
// branch switching.
func runRefineAllBranches(
	cmd *cobra.Command, opts refineOptions,
) error {
	ctx := cmd.Context()

	repoPath, err := gitrepo.Root(ctx, ".")
	if err != nil {
		return fmt.Errorf("not in a git repository: %w", err)
	}

	if git.IsRebaseInProgress(repoPath) {
		return fmt.Errorf(
			"rebase in progress - complete or abort it first",
		)
	}
	if !git.IsWorkingTreeClean(repoPath) {
		return fmt.Errorf(
			"working tree not clean - " +
				"commit or stash your changes first",
		)
	}

	if err := ensureDaemon(); err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}

	originalBranch := gitrepo.CurrentBranch(ctx, repoPath)
	var originalHEAD string
	if originalBranch == "" {
		if gitrepo.IsUnbornHead(ctx, repoPath) {
			return fmt.Errorf(
				"cannot run --all-branches from an unborn HEAD " +
					"(no commits on current branch)",
			)
		}
		// Detached HEAD — capture SHA for restore after processing.
		originalHEAD, err = gitrepo.Resolve(ctx, repoPath, "HEAD")
		if err != nil {
			return fmt.Errorf("cannot resolve HEAD: %w", err)
		}
	}

	// Query all open jobs (no branch filter)
	jobs, err := queryRefineBranchFailures(ctx, repoPath, "")
	if err != nil {
		return err
	}

	// Track the newest failed-job timestamp per branch so we can
	// sort by recency rather than alphabetically.
	branchNewest := make(map[string]time.Time)
	for _, j := range jobs {
		if j.Branch == "" {
			continue
		}
		var ts time.Time
		if j.FinishedAt != nil {
			ts = *j.FinishedAt
		}
		if cur, ok := branchNewest[j.Branch]; !ok || ts.After(cur) {
			branchNewest[j.Branch] = ts
		}
	}

	if len(branchNewest) == 0 {
		fmt.Println("No branches with failed reviews found.")
		return nil
	}

	branches := make([]string, 0, len(branchNewest))
	for b := range branchNewest {
		branches = append(branches, b)
	}

	// Default: oldest branch first (by newest failed job).
	// --newest-first reverses to newest branch first.
	sort.Slice(branches, func(i, j int) bool {
		ti := branchNewest[branches[i]]
		tj := branchNewest[branches[j]]
		if opts.newestFirst {
			return ti.After(tj)
		}
		return ti.Before(tj)
	})

	fmt.Printf(
		"Found %d branch(es) with failed reviews: %s\n",
		len(branches), strings.Join(branches, ", "),
	)

	var failedBranches []string
	var waitErr error
	currentBranch := originalBranch
	currentHEAD := originalHEAD
	allowSubmoduleDrift := false

	if stateErr := verifyAllBranchesCheckoutState(
		ctx, repoPath, currentBranch, currentHEAD, false,
	); stateErr != nil {
		return stateErr
	}

	for _, b := range branches {
		fmt.Printf("\n=== Refining branch %q ===\n", b)

		if err := git.CheckoutBranch(repoPath, b); err != nil {
			if stateErr := verifyAllBranchesCheckoutState(
				ctx, repoPath, currentBranch, currentHEAD, allowSubmoduleDrift,
			); stateErr != nil {
				return fmt.Errorf("%w (checkout %q failed: %w)", stateErr, b, err)
			}
			fmt.Printf(
				"Warning: cannot checkout %q: %v (skipping)\n",
				b, err,
			)
			failedBranches = append(failedBranches, b)
			continue
		}
		currentBranch = b
		currentHEAD = ""
		allowSubmoduleDrift = false
		if !git.IsWorkingTreeClean(repoPath) {
			if driftedSubmodules, ok := onlySubmodulePointerDrift(ctx, repoPath); ok {
				fmt.Printf(
					"Warning: skipping %q: branch has a different submodule commit (%s)\n",
					b, strings.Join(driftedSubmodules, ", "),
				)
				failedBranches = append(failedBranches, b)
				allowSubmoduleDrift = true
				continue
			}
			return &refineCheckoutStateError{
				reason: fmt.Sprintf(
					"checking out branch %q left the working tree dirty - stopping refine --all-branches without resetting files",
					b,
				),
			}
		}

		branchOpts := opts
		branchOpts.branch = b
		branchOpts.allBranches = false

		err := runRefine(ctx, RunContext{
			WorkingDir: repoPath,
		}, branchOpts)
		if err != nil && isRefineCheckoutStateError(err) {
			// Preserve caller changes, including their current branch.
			return err
		}
		if stateErr := verifyAllBranchesCheckoutState(
			ctx, repoPath, currentBranch, currentHEAD, false,
		); stateErr != nil {
			// Stop the run without resetting files or switching branches so
			// uncommitted changes (user edits or an uncommitted fix) stay intact.
			if err != nil {
				return fmt.Errorf("%w (branch %q: %w)", stateErr, b, err)
			}
			return stateErr
		}
		if err != nil {
			if waitAbandoned(ctx, err) {
				waitErr = err
				break
			}
			fmt.Printf(
				"Warning: refine on %q: %v\n", b, err,
			)
			failedBranches = append(failedBranches, b)
		}
	}

	// Restore original branch (or detached HEAD)
	if originalBranch != "" {
		if err := git.CheckoutBranch(repoPath, originalBranch); err != nil {
			return fmt.Errorf(
				"cannot restore original branch %q: %w",
				originalBranch, err,
			)
		}
		fmt.Printf("\nRestored to branch %q\n", originalBranch)
	} else if originalHEAD != "" {
		// Detached HEAD — restore to the original commit
		if err := git.CheckoutBranch(repoPath, originalHEAD); err != nil {
			return fmt.Errorf(
				"cannot restore detached HEAD %s: %w",
				gitrepo.ShortSHA(originalHEAD), err,
			)
		}
		fmt.Printf(
			"\nRestored to detached HEAD at %s\n",
			gitrepo.ShortSHA(originalHEAD),
		)
	}

	if waitErr != nil {
		if len(failedBranches) > 0 {
			return fmt.Errorf("refine failed on %d branch(es): %s: %w", len(failedBranches), strings.Join(failedBranches, ", "), waitErr)
		}
		return waitErr
	}
	if len(failedBranches) > 0 {
		return fmt.Errorf(
			"refine failed on %d branch(es): %s",
			len(failedBranches),
			strings.Join(failedBranches, ", "),
		)
	}

	return nil
}

func waitAbandoned(ctx context.Context, err error) bool {
	_, unreachable := errors.AsType[*daemon.DaemonUnreachableError](err)
	return ctx.Err() != nil || unreachable
}

// resolveAllowUnsafeAgents determines whether to allow unsafe agents.
// Priority: CLI flag > config file > default (true for refine).
// Refine defaults to true because it fundamentally requires file modifications.
// Users can disable with --allow-unsafe-agents=false or config if they want (though refine won't work).
func resolveAllowUnsafeAgents(flag bool, flagChanged bool, cfg *config.Config) bool {
	// If user explicitly set the CLI flag, honor their choice
	if flagChanged {
		return flag
	}
	// If config file explicitly sets allow_unsafe_agents, honor it
	if cfg != nil && cfg.AllowUnsafeAgents != nil {
		return *cfg.AllowUnsafeAgents
	}
	// Default to true for refine - it can't work without file modifications
	return true
}

// findFailedReviewForBranch finds an open failed review for any of the given commits.
// Iterates oldest to newest so earlier commits are fixed before later ones.
// Passing reviews are closed automatically.
// Reviews in the skip set are ignored (used for reviews we've given up on this run).
func findFailedReviewForBranch(ctx context.Context, client daemon.Client, repoPath string, commits []string, skip map[int64]bool) (*storage.Review, error) {
	// Iterate oldest to newest (commits are in chronological order)
	for _, sha := range commits {
		review, err := client.GetReviewBySHA(ctx, repoPath, sha)
		if err != nil {
			return nil, fmt.Errorf("fetching review for %s: %w", gitrepo.ShortSHA(sha), err)
		}
		if review == nil {
			continue
		}

		// Skip already closed reviews
		if review.Closed {
			continue
		}

		// Skip reviews we've given up on this run
		if skip[review.ID] {
			continue
		}

		verdict := review.Verdict()
		if verdict == "F" {
			return review, nil
		}

		// Close passing reviews so they don't need to be checked again
		if verdict == "P" {
			if err := client.MarkReviewClosed(ctx, review.JobID); err != nil {
				return nil, fmt.Errorf("closing review (job %d): %w", review.JobID, err)
			}
		}
	}

	return nil, nil
}

// findPendingJobForBranch finds a queued or running job for any of the given commits.
// Returns the first pending job found (oldest commit first), or nil if all jobs are complete.
func findPendingJobForBranch(ctx context.Context, client daemon.Client, repoPath string, commits []string) (*storage.ReviewJob, error) {
	for _, sha := range commits {
		job, err := client.FindJobForCommit(ctx, repoPath, sha)
		if err != nil {
			return nil, err
		}
		if job == nil {
			continue
		}
		// Check if job is still pending (queued or running)
		if job.Status == storage.JobStatusQueued || job.Status == storage.JobStatusRunning {
			return job, nil
		}
	}
	return nil, nil
}

// resolvePendingReviewRef recovers a review before another branch review can
// replace the pending fix's stall chain. The SHA lookup catches completed
// results; the job lookup covers queued, running, and completed reviews.
func resolvePendingReviewRef(ctx context.Context, client daemon.Client, repoPath, gitRef string) (*storage.Review, *storage.ReviewJob, error) {
	review, err := client.GetReviewBySHA(ctx, repoPath, gitRef)
	if err != nil {
		return nil, nil, err
	}
	if review != nil {
		return review, nil, nil
	}

	job, err := client.FindJobForCommit(ctx, repoPath, gitRef)
	if err != nil {
		return nil, nil, err
	}
	if job == nil || !job.IsReadableReview() {
		return nil, nil, nil
	}

	switch job.Status {
	case storage.JobStatusQueued, storage.JobStatusRunning, storage.JobStatusDone:
		// The review may not be stored yet even when the job is done.
		review, err = client.WaitForReview(ctx, job.ID)
	default:
		// Failed, canceled, skipped, and superseded jobs cannot produce a
		// pending review result. Preserve a stored result if one exists.
		review, err = client.GetReviewByJobID(ctx, job.ID)
	}
	return review, job, err
}

// reviewRangeCoversRefineRange reports whether a passing range review includes
// every commit requested by refine. A range starting after the requested base
// only validates its suffix, as with a batch hook checkpoint.
func reviewRangeCoversRefineRange(
	ctx context.Context,
	repoPath, reviewRef, refineBase, headSHA string,
) bool {
	reviewBase, reviewHead, ok := strings.Cut(reviewRef, "..")
	if !ok || reviewBase == "" || (reviewHead != headSHA && reviewHead != "HEAD") {
		return false
	}
	if reviewBase == refineBase {
		return true
	}
	covers, err := gitrepo.IsAncestor(ctx, repoPath, reviewBase, refineBase)
	return err == nil && covers
}

// summarizeAgentOutput extracts a short summary from agent output
func summarizeAgentOutput(output string) string {
	lines := strings.Split(output, "\n")
	// Take first non-empty lines as summary
	var summary []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			summary = append(summary, line)
			if len(summary) >= 10 {
				break
			}
		}
	}
	if len(summary) == 0 {
		return "Automated fix"
	}
	return strings.Join(summary, "\n")
}

// commitWithHookRetry attempts git.CreateCommit and, on failure,
// runs the agent to fix whatever the hook complained about. Only
// retries when a hook (pre-commit, commit-msg, etc.) caused the
// failure — other commit failures (missing identity, empty commit,
// lockfile) are returned immediately. Retries up to 3 total attempts.
func commitWithHookRetry(
	ctx context.Context,
	repoPath, commitMsg string,
	fixAgent agent.Agent,
	quiet bool,
	commitOpts git.CommitOptions,
	failover func() agent.Agent,
) (string, error) {
	const maxAttempts = 3

	expectedHead, err := gitrepo.Resolve(ctx, repoPath, "HEAD")
	if err != nil {
		return "", fmt.Errorf("cannot determine HEAD: %w", err)
	}
	expectedBranch := gitrepo.CurrentBranch(ctx, repoPath)
	submodulesBeforeRetry, err := snapshotRefineSubmodules(ctx, repoPath)
	if err != nil {
		return "", fmt.Errorf("snapshot submodule state: %w", err)
	}
	if dirtySubmodules := dirtyRefineSubmodules(submodulesBeforeRetry); len(dirtySubmodules) > 0 {
		return "", dirtyRefineSubmodulesError(dirtySubmodules)
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		sha, err := git.CreateCommitWithOptions(ctx, repoPath, commitMsg, commitOpts)
		if err == nil {
			changedSubmodules, err := changedRefineSubmodules(
				ctx, repoPath, submodulesBeforeRetry,
			)
			if err != nil {
				return "", rollbackRefineCommit(
					ctx, repoPath, expectedHead, sha,
					fmt.Errorf("check submodule changes: %w", err),
				)
			}
			if len(changedSubmodules) > 0 {
				err := rollbackRefineCommit(
					ctx, repoPath, expectedHead, sha,
					refineSubmoduleChangesError(changedSubmodules),
				)
				if restoreErr := restoreRefineParentSubmoduleState(
					ctx, repoPath, submodulesBeforeRetry, changedSubmodules,
				); restoreErr != nil {
					return "", fmt.Errorf("%w; failed to restore parent submodule state: %w", err, restoreErr)
				}
				return "", err
			}
			return sha, nil
		}

		// Only retry when a hook positively caused the failure.
		// Add-phase errors, non-hook commit errors, and commit
		// failures without hooks are returned immediately.
		var commitErr *git.CommitError
		if !errors.As(err, &commitErr) || !commitErr.HookFailed {
			return "", err
		}
		changedSubmodules, checkErr := changedRefineSubmodules(
			ctx, repoPath, submodulesBeforeRetry,
		)
		if checkErr != nil {
			return "", fmt.Errorf(
				"cannot automatically retry hooks in repositories with git submodules; check submodule changes: %w",
				checkErr,
			)
		}
		if len(changedSubmodules) > 0 {
			err := refineSubmoduleChangesError(changedSubmodules)
			if restoreErr := restoreRefineParentSubmoduleState(
				ctx, repoPath, submodulesBeforeRetry, changedSubmodules,
			); restoreErr != nil {
				return "", fmt.Errorf("%w; failed to restore parent submodule state: %w", err, restoreErr)
			}
			return "", err
		}
		if len(submodulesBeforeRetry.submodules) > 0 {
			return "", fmt.Errorf(
				"cannot automatically retry hooks in repositories with git submodules: %w",
				err,
			)
		}

		if attempt == maxAttempts {
			return "", fmt.Errorf(
				"hook failed after %d attempts: %w",
				maxAttempts, err,
			)
		}

		hookErr := err.Error()
		if !quiet {
			fmt.Printf(
				"Hook failed (attempt %d/%d), "+
					"running agent to fix:\n%s\n",
				attempt, maxAttempts, hookErr,
			)
		}

		if err := verifyRepoState(
			ctx, repoPath, expectedHead, expectedBranch,
		); err != nil {
			return "", fmt.Errorf(
				"aborting hook retry: %w", err,
			)
		}

		fixPrompt := fmt.Sprintf(
			"A git hook rejected this commit with the "+
				"following error output. Fix the issues so "+
				"the commit can succeed.\n\n%s",
			hookErr,
		)

		var agentOutput io.Writer
		if quiet {
			agentOutput = io.Discard
		} else {
			agentOutput = os.Stdout
		}

		repair := func() error {
			fixCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			_, err := fixAgent.Review(fixCtx, repoPath, "HEAD", fixPrompt, agentOutput)
			return err
		}
		agentErr := repair()
		if agentErr != nil && failover != nil {
			if backup := failover(); backup != nil {
				if err := verifyRepoState(ctx, repoPath, expectedHead, expectedBranch); err != nil {
					return "", fmt.Errorf("aborting hook retry: %w", err)
				}
				reportAgentSwitch(agentOutput, fixAgent.Name(), agentErr, backup.Name())
				fixAgent = backup
				agentErr = repair()
			}
		}

		if agentErr != nil {
			return "", fmt.Errorf(
				"agent failed to fix hook issues: %w", agentErr,
			)
		}

		if err := verifyRepoState(
			ctx, repoPath, expectedHead, expectedBranch,
		); err != nil {
			return "", fmt.Errorf(
				"agent changed repo state during hook fix: %w",
				err,
			)
		}
	}

	// unreachable, but satisfies the compiler
	return "", fmt.Errorf("commit retry loop exited unexpectedly")
}

type refineSubmoduleState struct {
	gitlink     string
	initialized bool
	head        string
	status      string
	artifacts   bool
}

const refineGitmodulesPath = ".gitmodules"

type refineSubmoduleSnapshot struct {
	submodules        map[string]refineSubmoduleState
	gitmodulesExists  bool
	gitmodulesContent string
	gitmodulesIndex   string
}

func createRefineWorktreeAtRef(ctx context.Context, repoPath, ref string) (*gitworktree.Worktree, error) {
	return gitworktree.Create(ctx, repoPath, ref, gitworktree.Options{
		Prefix:         "roborev-worktree-",
		InitSubmodules: true,
		PullLFS:        true,
		Runner:         git.UserConfigRunner(),
	})
}

func snapshotRefineSubmodules(ctx context.Context, repoPath string) (refineSubmoduleSnapshot, error) {
	gitlinks, gitmodulesIndex, err := readRefineSubmoduleIndex(ctx, repoPath)
	if err != nil {
		return refineSubmoduleSnapshot{}, err
	}
	gitmodulesExists, gitmodulesContent, err := readRefineGitmodules(repoPath)
	if err != nil {
		return refineSubmoduleSnapshot{}, err
	}

	snapshot := refineSubmoduleSnapshot{
		submodules:        make(map[string]refineSubmoduleState, len(gitlinks)),
		gitmodulesExists:  gitmodulesExists,
		gitmodulesContent: gitmodulesContent,
		gitmodulesIndex:   gitmodulesIndex,
	}
	for path, gitlink := range gitlinks {
		state := refineSubmoduleState{
			gitlink: gitlink,
		}
		initialized, err := isInitializedRefineSubmodule(ctx, repoPath, path)
		if err != nil {
			return refineSubmoduleSnapshot{}, err
		}
		state.initialized = initialized
		if initialized {
			head, err := refineSubmoduleHead(ctx, repoPath, path)
			if err != nil {
				return refineSubmoduleSnapshot{}, err
			}
			status, err := refineSubmoduleStatus(ctx, repoPath, path)
			if err != nil {
				return refineSubmoduleSnapshot{}, err
			}
			state.head = head
			state.status = status
		} else {
			artifacts, err := hasRefineSubmoduleArtifacts(repoPath, path)
			if err != nil {
				return refineSubmoduleSnapshot{}, err
			}
			state.artifacts = artifacts
		}
		snapshot.submodules[path] = state
	}
	return snapshot, nil
}

func changedRefineSubmodules(
	ctx context.Context,
	repoPath string,
	before refineSubmoduleSnapshot,
) ([]string, error) {
	current, err := snapshotRefineSubmodules(ctx, repoPath)
	if err != nil {
		return nil, err
	}

	seen := make(map[string]struct{}, len(current.submodules))
	var changed []string
	changedSet := make(map[string]struct{})
	addChanged := func(path string) {
		if _, ok := changedSet[path]; ok {
			return
		}
		changedSet[path] = struct{}{}
		changed = append(changed, path)
	}
	for path, currentState := range current.submodules {
		seen[path] = struct{}{}
		beforeState, ok := before.submodules[path]
		if !ok || currentState != beforeState {
			addChanged(path)
		}
	}
	for path := range before.submodules {
		if _, ok := seen[path]; !ok {
			addChanged(path)
		}
	}
	if current.gitmodulesExists != before.gitmodulesExists ||
		current.gitmodulesContent != before.gitmodulesContent ||
		current.gitmodulesIndex != before.gitmodulesIndex {
		changedBeforeGitmodules := len(changed)
		for path := range current.submodules {
			addChanged(path)
		}
		for path := range before.submodules {
			addChanged(path)
		}
		if len(changed) == changedBeforeGitmodules {
			addChanged(refineGitmodulesPath)
		}
	}

	sort.Strings(changed)
	return changed, nil
}

func dirtyRefineSubmodules(snapshot refineSubmoduleSnapshot) []string {
	var paths []string
	for path, state := range snapshot.submodules {
		if state.initialized {
			if state.status != "" || (state.head != "" && state.gitlink != "" && state.head != state.gitlink) {
				paths = append(paths, path)
			}
			continue
		}
		if state.artifacts {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	return paths
}

func refineGitCmd(ctx context.Context, args ...string) *exec.Cmd {
	return procutil.CommandContext(ctx, "git", args...)
}

// readRefineSubmoduleIndex returns the gitlink of every submodule and the blob
// of .gitmodules (empty when untracked) from one read of the index.
func readRefineSubmoduleIndex(ctx context.Context, repoPath string) (gitlinks map[string]string, gitmodules string, err error) {
	cmd := refineGitCmd(ctx, "-C", repoPath, "ls-files", "--stage", "-z")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, "", fmt.Errorf(
			"git ls-files for submodules: %w: %s",
			err,
			strings.TrimSpace(string(out)),
		)
	}

	gitlinks = make(map[string]string)
	for record := range strings.SplitSeq(string(out), "\x00") {
		if record == "" {
			continue
		}
		metadata, path, ok := strings.Cut(record, "\t")
		if !ok {
			return nil, "", fmt.Errorf("git ls-files returned malformed output: %s", record)
		}
		fields := strings.Fields(metadata)
		if len(fields) < 2 {
			return nil, "", fmt.Errorf("git ls-files returned malformed metadata: %s", metadata)
		}
		if fields[0] == "160000" {
			gitlinks[path] = fields[1]
		}
		// An unmerged file has one record per stage; keep the first.
		if path == refineGitmodulesPath && gitmodules == "" {
			gitmodules = fields[1]
		}
	}
	return gitlinks, gitmodules, nil
}

func isInitializedRefineSubmodule(ctx context.Context, repoPath, path string) (bool, error) {
	submodulePath := filepath.Join(repoPath, filepath.FromSlash(path))
	cmd := refineGitCmd(ctx, "-C", submodulePath, "rev-parse", "--show-toplevel")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			return false, nil
		}
		return false, fmt.Errorf(
			"git rev-parse --show-toplevel for submodule %s: %w: %s",
			path,
			err,
			strings.TrimSpace(string(out)),
		)
	}
	return sameRefinePath(strings.TrimSpace(string(out)), submodulePath), nil
}

func refineSubmoduleHead(ctx context.Context, repoPath, path string) (string, error) {
	cmd := refineGitCmd(ctx, "-C", filepath.Join(repoPath, filepath.FromSlash(path)), "rev-parse", "HEAD")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf(
			"git rev-parse HEAD for submodule %s: %w: %s",
			path,
			err,
			strings.TrimSpace(string(out)),
		)
	}
	return strings.TrimSpace(string(out)), nil
}

func refineSubmoduleStatus(ctx context.Context, repoPath, path string) (string, error) {
	cmd := refineGitCmd(ctx, "-C", filepath.Join(repoPath, filepath.FromSlash(path)), "status", "--porcelain")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf(
			"git status for submodule %s: %w: %s",
			path,
			err,
			strings.TrimSpace(string(out)),
		)
	}
	return strings.TrimSpace(string(out)), nil
}

func hasRefineSubmoduleArtifacts(repoPath, path string) (bool, error) {
	entries, err := os.ReadDir(filepath.Join(repoPath, filepath.FromSlash(path)))
	if err == nil {
		return len(entries) > 0, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("read submodule path %s: %w", path, err)
}

func readRefineGitmodules(repoPath string) (bool, string, error) {
	content, err := os.ReadFile(filepath.Join(repoPath, ".gitmodules"))
	if err == nil {
		return true, string(content), nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, "", nil
	}
	return false, "", fmt.Errorf("read .gitmodules: %w", err)
}

func sameRefinePath(a, b string) bool {
	return canonicalRefinePath(a) == canonicalRefinePath(b)
}

func canonicalRefinePath(path string) string {
	absPath, err := filepath.Abs(path)
	if err == nil {
		path = absPath
	}
	resolved, err := pathresolve.EvalSymlinks(path)
	if err == nil {
		path = resolved
	}
	return filepath.Clean(path)
}

func rollbackRefineCommit(
	ctx context.Context,
	repoPath, expectedHead, createdSHA string,
	cause error,
) error {
	cmd := refineGitCmd(ctx, "-C", repoPath, "reset", "--mixed", expectedHead)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf(
			"%w; failed to roll back created commit %s to %s: git reset --mixed: %w: %s",
			cause,
			gitrepo.ShortSHA(createdSHA),
			gitrepo.ShortSHA(expectedHead),
			err,
			strings.TrimSpace(string(out)),
		)
	}
	return cause
}

func restoreRefineParentSubmoduleState(
	ctx context.Context,
	repoPath string,
	before refineSubmoduleSnapshot,
	paths []string,
) error {
	var restoreErrs []string
	for _, path := range paths {
		if path == refineGitmodulesPath {
			continue
		}
		beforeState, ok := before.submodules[path]
		if ok && beforeState.gitlink != "" {
			cmd := refineGitCmd(ctx, "-C", repoPath,
				"update-index", "--add", "--cacheinfo", "160000",
				beforeState.gitlink, path)
			out, err := cmd.CombinedOutput()
			if err != nil {
				restoreErrs = append(restoreErrs, fmt.Sprintf(
					"restore gitlink for submodule %s: %v: %s",
					path, err, strings.TrimSpace(string(out)),
				))
			}
			if beforeState.initialized {
				if err := restoreRefineSubmoduleWorktree(ctx, repoPath, path, beforeState); err != nil {
					restoreErrs = append(restoreErrs, err.Error())
				}
			}
			continue
		}
		cmd := refineGitCmd(ctx, "-C", repoPath, "update-index", "--force-remove", "--", path)
		out, err := cmd.CombinedOutput()
		if err != nil {
			restoreErrs = append(restoreErrs, fmt.Sprintf(
				"remove gitlink for submodule %s: %v: %s",
				path, err, strings.TrimSpace(string(out)),
			))
		}
	}
	if err := restoreRefineGitmodules(ctx, repoPath, before); err != nil {
		restoreErrs = append(restoreErrs, err.Error())
	}
	if len(restoreErrs) > 0 {
		return fmt.Errorf("%s", strings.Join(restoreErrs, "; "))
	}
	return nil
}

func restoreRefineSubmoduleWorktree(
	ctx context.Context,
	repoPath, path string,
	state refineSubmoduleState,
) error {
	submodulePath := filepath.Join(repoPath, filepath.FromSlash(path))
	reset := refineGitCmd(ctx, "-C", submodulePath, "reset", "--hard", state.head)
	out, err := reset.CombinedOutput()
	if err != nil {
		return fmt.Errorf(
			"reset submodule %s to %s: %w: %s",
			path,
			gitrepo.ShortSHA(state.head),
			err,
			strings.TrimSpace(string(out)),
		)
	}
	clean := refineGitCmd(ctx, "-C", submodulePath, "clean", "-fd")
	out, err = clean.CombinedOutput()
	if err != nil {
		return fmt.Errorf(
			"clean submodule %s: %w: %s",
			path,
			err,
			strings.TrimSpace(string(out)),
		)
	}
	return nil
}

func restoreRefineGitmodules(
	ctx context.Context,
	repoPath string,
	before refineSubmoduleSnapshot,
) error {
	if before.gitmodulesExists {
		gitmodulesPath := filepath.Join(repoPath, ".gitmodules")
		if err := os.WriteFile(gitmodulesPath, []byte(before.gitmodulesContent), 0o644); err != nil {
			return fmt.Errorf("restore .gitmodules: %w", err)
		}
		cmd := refineGitCmd(ctx, "-C", repoPath, "add", "--", ".gitmodules")
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("stage restored .gitmodules: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	return removeRefineGitmodules(ctx, repoPath)
}

func removeRefineGitmodules(ctx context.Context, repoPath string) error {
	gitmodulesPath := filepath.Join(repoPath, ".gitmodules")
	if err := os.Remove(gitmodulesPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove restored .gitmodules: %w", err)
	}
	cmd := refineGitCmd(ctx, "-C", repoPath,
		"rm", "--cached", "--ignore-unmatch", "--", ".gitmodules")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("unstage .gitmodules: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func refineSubmoduleChangesError(paths []string) error {
	return fmt.Errorf(
		"roborev refine cannot modify git submodules from the parent repo: "+
			"%s; run roborev refine from inside the submodule repo or fix "+
			"those changes manually",
		strings.Join(paths, ", "),
	)
}

func dirtyRefineSubmodulesError(paths []string) error {
	return fmt.Errorf(
		"roborev refine cannot run with dirty git submodules: %s; "+
			"commit, stash, or clean those submodule changes before "+
			"running refine from the parent repo",
		strings.Join(paths, ", "),
	)
}

type refineCheckoutStateError struct {
	reason string
}

func (e *refineCheckoutStateError) Error() string { return e.reason }

func isRefineCheckoutStateError(err error) bool {
	if _, ok := errors.AsType[*planningStateError](err); ok {
		return true
	}
	_, ok := errors.AsType[*refineCheckoutStateError](err)
	return ok
}

func verifyRefineCheckoutState(
	ctx context.Context, repoPath, expectedHead, expectedBranch string,
) error {
	if git.IsRebaseInProgress(repoPath) {
		return &refineCheckoutStateError{
			reason: "rebase started during refine - aborting to prevent data loss",
		}
	}
	if !git.IsWorkingTreeClean(repoPath) {
		return &refineCheckoutStateError{
			reason: "working tree changed during refine - aborting to prevent data loss",
		}
	}
	currentBranch := gitrepo.CurrentBranch(ctx, repoPath)
	if expectedHead == "" {
		if currentBranch != expectedBranch {
			return &refineCheckoutStateError{
				reason: fmt.Sprintf(
					"checked-out branch changed during refine (was %q, now %q) - aborting to prevent data loss",
					expectedBranch, currentBranch,
				),
			}
		}
		return nil
	}
	currentHead, err := gitrepo.Resolve(ctx, repoPath, "HEAD")
	if err != nil {
		return fmt.Errorf("cannot determine HEAD: %w", err)
	}
	if currentHead != expectedHead || currentBranch != expectedBranch {
		return &refineCheckoutStateError{
			reason: fmt.Sprintf(
				"HEAD changed during refine (was %s on %s, now %s on %s) - aborting to prevent applying patch to wrong commit",
				gitrepo.ShortSHA(expectedHead), expectedBranch,
				gitrepo.ShortSHA(currentHead), currentBranch,
			),
		}
	}
	return nil
}

// onlySubmodulePointerDrift reports whether the checkout is clean except for
// initialized submodules whose checked-out HEAD differs from the branch's
// gitlink (which happens after git checkout without --recurse-submodules).
func onlySubmodulePointerDrift(ctx context.Context, repoPath string) ([]string, bool) {
	cmd := refineGitCmd(ctx, "-C", repoPath, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=all")
	out, err := cmd.Output()
	if err != nil || len(strings.TrimSpace(string(out))) != 0 {
		return nil, false
	}
	snapshot, err := snapshotRefineSubmodules(ctx, repoPath)
	if err != nil {
		return nil, false
	}
	var drifted []string
	for path, state := range snapshot.submodules {
		if !state.initialized {
			if state.artifacts {
				return nil, false
			}
			continue
		}
		if state.status != "" {
			return nil, false
		}
		if state.head != "" && state.gitlink != "" && state.head != state.gitlink {
			drifted = append(drifted, path)
		}
	}
	if len(drifted) == 0 {
		return nil, false
	}
	sort.Strings(drifted)
	return drifted, true
}

// verifyAllBranchesCheckoutState ensures the checkout is still clean, not
// rebasing, and on the expected branch or detached commit before switching
// branches or restoring the original checkout.
func verifyAllBranchesCheckoutState(
	ctx context.Context, repoPath, expectedBranch, expectedHEAD string,
	allowSubmoduleDrift bool,
) error {
	// Detach cancellation so post-cancel inspection still reads git state.
	checkCtx := context.WithoutCancel(ctx)
	if git.IsRebaseInProgress(repoPath) {
		return &refineCheckoutStateError{
			reason: "rebase in progress - stopping refine --all-branches without modifying checkout",
		}
	}
	if !git.IsWorkingTreeClean(repoPath) {
		if !allowSubmoduleDrift {
			return &refineCheckoutStateError{
				reason: "working tree is not clean - stopping refine --all-branches without resetting files",
			}
		}
		if _, ok := onlySubmodulePointerDrift(checkCtx, repoPath); !ok {
			return &refineCheckoutStateError{
				reason: "working tree is not clean - stopping refine --all-branches without resetting files",
			}
		}
	}
	curBranch := gitrepo.CurrentBranch(checkCtx, repoPath)
	if expectedBranch != "" {
		if curBranch != expectedBranch {
			return &refineCheckoutStateError{
				reason: fmt.Sprintf(
					"checked-out branch changed (expected %q, now %q) - stopping refine --all-branches to preserve checkout state",
					expectedBranch, curBranch,
				),
			}
		}
		return nil
	}
	if expectedHEAD != "" {
		curHEAD, err := gitrepo.Resolve(checkCtx, repoPath, "HEAD")
		if err != nil {
			return &refineCheckoutStateError{
				reason: fmt.Sprintf(
					"cannot verify detached HEAD %s: %v - stopping refine --all-branches to preserve checkout state",
					gitrepo.ShortSHA(expectedHEAD), err,
				),
			}
		}
		if curBranch != "" || curHEAD != expectedHEAD {
			return &refineCheckoutStateError{
				reason: fmt.Sprintf(
					"checkout changed from detached HEAD %s (now %s on %q) - stopping refine --all-branches to preserve checkout state",
					gitrepo.ShortSHA(expectedHEAD), gitrepo.ShortSHA(curHEAD), curBranch,
				),
			}
		}
	}
	return nil
}

// verifyRepoState checks that HEAD and current branch match expected
// values. Returns an error describing the drift if they don't.
func verifyRepoState(
	ctx context.Context, repoPath, expectedHead, expectedBranch string,
) error {
	currentHead, err := gitrepo.Resolve(ctx, repoPath, "HEAD")
	if err != nil {
		return fmt.Errorf("cannot verify HEAD: %w", err)
	}
	currentBranch := gitrepo.CurrentBranch(ctx, repoPath)
	if currentHead != expectedHead ||
		currentBranch != expectedBranch {
		return fmt.Errorf(
			"HEAD was %s on %s, now %s on %s",
			gitrepo.ShortSHA(expectedHead), expectedBranch,
			gitrepo.ShortSHA(currentHead), currentBranch,
		)
	}
	return nil
}

func selectRefineAgent(repoPath string, cfg *config.Config, resolvedAgent string, reasoningLevel agent.ReasoningLevel, backups ...string) (agent.Agent, error) {
	baseAgent, err := agent.GetPreferredOrBackupWithConfig(repoPath, resolvedAgent, cfg, backups...)
	if err != nil {
		return nil, err
	}
	return baseAgent.WithReasoning(reasoningLevel), nil
}

// applyModelForAgent resolves the correct model for the selected agent
// and applies it. When the selected agent is the configured backup (not
// the preferred primary), the backup model is used instead of the
// primary model. Returns the agent with the model applied (if any) and
// the resolved model string.
func applyModelForAgent(
	a agent.Agent,
	preferredAgent string,
	backupAgentName string,
	cliModel string,
	repoPath string,
	cfg *config.Config,
	workflow string,
	reasoning string,
) (agent.Agent, string) {
	resolution := agent.WorkflowConfig{
		RepoPath:       repoPath,
		GlobalConfig:   cfg,
		Workflow:       workflow,
		Reasoning:      reasoning,
		PreferredAgent: preferredAgent,
		BackupAgent:    backupAgentName,
	}
	model := resolution.ModelForSelectedAgent(a.Name(), cliModel)

	if model != "" {
		a = a.WithModel(model)
	}
	return a, model
}
