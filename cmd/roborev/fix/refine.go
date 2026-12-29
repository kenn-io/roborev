package fix

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"
	gitworktree "go.kenn.io/kit/git/worktree"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/autofix"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/procutil"
	"go.kenn.io/roborev/internal/prompt"
	reviewpkg "go.kenn.io/roborev/internal/review"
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

func RefineCmd() *cobra.Command {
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
			opts.reasoning = cli.ResolveReasoning(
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
			if opts.list {
				return runRefineList(cmd, opts)
			}
			if err := cli.RejectBlank(cmd, "branch", "since", "min-severity"); err != nil {
				return err
			}
			if opts.planOnly {
				return runRefinePlanOnly(cmd, opts)
			}
			if opts.allBranches {
				return runRefineAllBranches(cmd, opts)
			}

			cwd, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("get working directory: %w", err)
			}

			return runRefine(cmd.Context(), runContext{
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
	cli.RegisterAgentCompletion(cmd)
	cli.RegisterReasoningCompletion(cmd)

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

		mergeBase, err = git.BranchMergeBase(ctx, repoPath, base, "HEAD")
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

// runContext encapsulates the runtime context for the refine command,
// allowing tests to override the working directory and polling interval.
type runContext struct {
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

func runRefine(ctx context.Context, runCtx runContext, opts refineOptions) error {
	// 1. Validate git and branch context (before touching daemon)
	repoPath, currentBranch, base, mergeBase, err := validateRefineContext(
		ctx, runCtx.WorkingDir, opts.since, opts.branch,
	)
	if err != nil {
		return err
	}

	cfg, err := cli.LoadConfig()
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
	if err := lifecycle.EnsureDaemon(); err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}

	client := daemonapi.NewHTTPClient(lifecycle.GetDaemonEndpoint())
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
	addressAgent, _ = cli.ApplyModelForAgent(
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
					latest, err := client.FindJobForCommit(ctx, repoPath, rangeRef)
					if err == nil && latest != nil && latest.Status == storage.JobStatusDone {
						review, err = client.GetReviewByJobID(ctx, latest.ID)
					}
					if err != nil {
						return fmt.Errorf("fetch branch review: %w", err)
					}
					if review != nil && review.IncompletePanel() {
						review = nil
					}
					if review != nil && stall.pendingFixSHA == "" {
						// Only a pending fix can be confirmed by a previous pass.
						if review.Closed || skippedReviews[review.ID] || review.Verdict() != "F" ||
							review.Job == nil || !reviewpkg.IsFixCandidate(*review.Job) {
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
					if skipped, ok := errors.AsType[*daemonapi.ReviewSkippedError](err); ok {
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
					if review.IncompletePanel() {
						return fmt.Errorf("branch review failed: %s", incompletePanelMessage(review.JobID))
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

		if currentFailedReview.IncompletePanel() {
			fmt.Println(incompletePanelMessage(currentFailedReview.JobID))
			skippedReviews[currentFailedReview.ID] = true
			currentFailedReview = nil
			stall.reset()
			continue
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
		kataDiscussion := fetchKataDiscussionPromptForJob(ctx, lifecycle.GetDaemonEndpoint().BaseURL(), refineJob, currentFailedReview)
		builder := prompt.NewBuilderWithConfig(nil, cfg).ForRepo(repoPath, 0).WithKataDiscussion(kataDiscussion)
		addressPrompt, err := builder.BuildAddressPrompt(currentFailedReview, previousAttempts, minSev)
		if err != nil {
			return fmt.Errorf("build address prompt: %w", err)
		}

		before, err := captureRefineRepoState(ctx, repoPath)
		if err != nil {
			return err
		}

		if opts.plan {
			planningPrompt, planErr := builder.BuildPlanPrompt(currentFailedReview, previousAttempts, minSev)
			if planErr != nil {
				return planErr
			}
			planCmd := &cobra.Command{}
			planCtx, release := holdSignals(ctx)
			planCmd.SetContext(ctx)
			planCmd.SetOut(os.Stdout)
			addressPrompt, planErr = planFixAtRevision(planCtx, planCmd, repoPath, before.head, addressAgent, planningPrompt, addressPrompt, []int64{currentFailedReview.JobID}, fixOptions{quiet: opts.quiet}, cfg, failover)
			release()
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

		fix, err := runRefineFix(ctx, refineFixStep{
			repoPath: repoPath, before: before, jobID: currentFailedReview.JobID, prompt: addressPrompt,
			agent: addressAgent, failover: failover, builder: builder, commit: commitOpts,
			quiet: opts.quiet, liveTimer: liveTimer,
		})
		if err != nil {
			return err
		}
		output := fix.output
		if fix.agentErr != nil {
			if opts.plan {
				if saveErr := client.AddComment(ctx, currentFailedReview.JobID, "roborev-refine", fmt.Sprintf("Implementation failed: %v\n\n%s", fix.agentErr, output)); saveErr != nil {
					return saveErr
				}
			}
			fmt.Printf("Agent error: %v\n", fix.agentErr)
			fmt.Println("Will retry in next iteration")
			continue
		}
		if fix.newCommit == "" {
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

		newCommit := fix.newCommit
		fmt.Printf("Created commit %s\n", gitrepo.ShortSHA(newCommit))
		session.ReportActionOutput(os.Stdout, telemetry.EventFindingFixed)

		// Add response recording what was done
		responseText := fmt.Sprintf("Created commit %s to address findings\n\n%s", gitrepo.ShortSHA(newCommit), output)
		var skippedCommits []string
		if opts.skipTrivialRereview {
			if commits, ok := refineTrivialFixCommits(ctx, repoPath, before.head, newCommit); ok {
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

// refineRepoState is the user's checkout before an agent runs. A fix must not
// change it by any way other than refine's own commit.
type refineRepoState struct {
	head, branch string
	submodules   autofix.SubmoduleSnapshot
}

type refineFixStep struct {
	repoPath  string
	before    refineRepoState
	jobID     int64
	prompt    string
	agent     agent.Agent
	failover  func() agent.Agent
	builder   *prompt.Builder
	commit    git.CommitOptions
	quiet     bool
	liveTimer bool
}

// refineFixResult holds the new commit, or none when the agent changed nothing.
// agentErr reports a failed agent; refine tries again in its next iteration.
type refineFixResult struct {
	newCommit, output string
	agentErr          error
}

// Tests of the loop around a fix replace these two with cheap versions.
var (
	captureRefineRepoState = readRefineRepoState
	runRefineFix           = fixInWorktree
)

func readRefineRepoState(ctx context.Context, repoPath string) (refineRepoState, error) {
	// The user can edit files while refine waits for a review. The fix commit
	// would include those edits.
	if !git.IsWorkingTreeClean(repoPath) {
		return refineRepoState{}, fmt.Errorf("working tree changed during refine - commit or stash your changes, then run refine again")
	}
	head, err := gitrepo.Resolve(ctx, repoPath, "HEAD")
	if err != nil {
		return refineRepoState{}, fmt.Errorf("cannot determine HEAD: %w", err)
	}
	branch := gitrepo.CurrentBranch(ctx, repoPath)
	submodules, err := autofix.SnapshotSubmodules(ctx, repoPath)
	if err != nil {
		return refineRepoState{}, fmt.Errorf("snapshot submodule state: %w", err)
	}
	if dirtySubmodules := autofix.DirtySubmodules(submodules); len(dirtySubmodules) > 0 {
		return refineRepoState{}, dirtyRefineSubmodulesError(dirtySubmodules)
	}
	return refineRepoState{head: head, branch: branch, submodules: submodules}, nil
}

func refineSignals() []os.Signal {
	var signals []os.Signal
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if !signal.Ignored(sig) {
			signals = append(signals, sig)
		}
	}
	return signals
}

// holdSignals lets Git and the agent stop before we remove the checkout.
// Release only after cleanup, before applying changes or retrying.
func holdSignals(parent context.Context) (context.Context, func()) {
	signals := refineSignals()
	if len(signals) == 0 {
		return parent, func() {}
	}
	// Keep a copy in case release runs before NotifyContext cancels ctx.
	pending := make(chan os.Signal, 1)
	signal.Notify(pending, signals...)
	ctx, stop := signal.NotifyContext(parent, signals...)
	return ctx, func() {
		stop()
		signal.Stop(pending)
		if len(pending) != 0 {
			os.Exit(130)
		}
	}
}

// fixInWorktree runs the agent in a temporary worktree and commits its changes
// to the user's checkout.
func fixInWorktree(parent context.Context, step refineFixStep) (refineFixResult, error) {
	before, fixer := step.before, step.agent
retryImplementation:
	ctx, stopSignals := holdSignals(parent)
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE) // `| tee` can exit first on Ctrl-C
	release := func() { signal.Stop(pipe); stopSignals() }
	// Create temp worktree to isolate agent from user's working tree
	wt, err := createRefineWorktreeAtRef(ctx, step.repoPath, before.head)
	if err != nil {
		release()
		return refineFixResult{}, fmt.Errorf("create worktree: %w", err)
	}
	worktreePath := wt.Dir
	cleanup := func() {
		_ = wt.Close(context.WithoutCancel(ctx))
		release()
	}

	submodulesBeforeAgent, err := autofix.SnapshotSubmodules(ctx, worktreePath)
	if err != nil {
		cleanup()
		return refineFixResult{}, fmt.Errorf("snapshot submodule state: %w", err)
	}
	if dirtySubmodules := autofix.DirtySubmodules(submodulesBeforeAgent); len(dirtySubmodules) > 0 {
		cleanup()
		return refineFixResult{}, dirtyRefineSubmodulesError(dirtySubmodules)
	}

	// Save exclusions before the agent can create or move branches.
	exclusions, err := existingCommits(ctx, wt)
	if err != nil {
		cleanup()
		return refineFixResult{}, err
	}

	prepared, prepareErr := step.builder.Prepare(step.prompt, prompt.SnapshotTarget{RepoPath: worktreePath, ConfigRepoPath: step.repoPath})
	if prepareErr != nil {
		cleanup()
		return refineFixResult{}, prepareErr
	}

	// Determine output writer
	var agentOutput io.Writer
	var fmtr *streamfmt.Formatter
	if step.quiet {
		agentOutput = io.Discard
	} else {
		fmtr = streamfmt.New(
			os.Stdout,
			isTerminal(os.Stdout.Fd()),
			streamfmt.DecoderForAgent(fixer.Name()),
		)
		agentOutput = fmtr
	}

	// Run agent in isolated worktree (1 hour timeout)
	timer := newStepTimer()
	if step.liveTimer {
		timer.startLive(fmt.Sprintf("Addressing review (job %d)...", step.jobID))
	}
	fixCtx, fixCancel := withAgentCallTimeout(ctx)
	output, agentErr := fixer.Review(fixCtx, worktreePath, "HEAD", prepared.Prompt, agentOutput)
	fixCancel()
	if prepared.Cleanup != nil {
		prepared.Cleanup()
	}
	if fmtr != nil {
		fmtr.Flush()
	}

	// Show elapsed time
	if step.liveTimer {
		timer.stopLive()
	} else if step.quiet {
		_, err = fmt.Printf("Addressing review (job %d)... %s\n", step.jobID, timer.elapsed())
	} else {
		_, err = fmt.Printf("Agent completed %s\n", timer.elapsed())
	}
	if cli.IsBrokenPipe(err) {
		cleanup()
		return refineFixResult{}, err
	}

	// Safety checks on main repo (before applying any changes)
	if !git.IsWorkingTreeClean(step.repoPath) {
		cleanup()
		return refineFixResult{}, fmt.Errorf("working tree changed during refine - aborting to prevent data loss")
	}
	headAfterAgent, resolveErr := gitrepo.Resolve(ctx, step.repoPath, "HEAD")
	if resolveErr != nil {
		cleanup()
		return refineFixResult{}, fmt.Errorf("cannot determine HEAD after agent run: %w", resolveErr)
	}
	branchAfterAgent := gitrepo.CurrentBranch(ctx, step.repoPath)
	if headAfterAgent != before.head || branchAfterAgent != before.branch {
		cleanup()
		return refineFixResult{}, fmt.Errorf("HEAD changed during refine (was %s on %s, now %s on %s) - aborting to prevent applying patch to wrong commit",
			gitrepo.ShortSHA(before.head), before.branch, gitrepo.ShortSHA(headAfterAgent), branchAfterAgent)
	}

	changedMainSubmodules, err := autofix.ChangedSubmodules(
		ctx, step.repoPath, before.submodules,
	)
	if err != nil {
		cleanup()
		return refineFixResult{}, fmt.Errorf("check submodule changes: %w", err)
	}
	if len(changedMainSubmodules) > 0 {
		cleanup()
		return refineFixResult{}, refineSubmoduleChangesError(changedMainSubmodules)
	}

	if agentErr != nil {
		cleanup()
		failed := fixer.Name()
		if backup := step.failover(); backup != nil {
			reportAgentSwitch(os.Stdout, failed, agentErr, backup.Name())
			fixer = backup
			goto retryImplementation
		}
		return refineFixResult{output: output, agentErr: agentErr}, nil
	}

	changedSubmodules, err := autofix.ChangedSubmodules(
		ctx, worktreePath, submodulesBeforeAgent,
	)
	if err != nil {
		cleanup()
		return refineFixResult{}, fmt.Errorf("check submodule changes: %w", err)
	}
	if len(changedSubmodules) > 0 {
		cleanup()
		return refineFixResult{}, refineSubmoduleChangesError(changedSubmodules)
	}

	work, err := captureNewWork(ctx, wt, exclusions)
	cleanup()
	if err != nil {
		return refineFixResult{}, err
	}
	if work.patch == "" {
		return refineFixResult{output: output}, nil
	}

	// Stage the patch so new ignore rules can't hide files the agent committed.
	if _, _, err := git.UserConfigRunner().Run(parent, step.repoPath, strings.NewReader(work.patch), "apply", "--index", "--binary", "-"); err != nil {
		return refineFixResult{}, fmt.Errorf("apply worktree patch: %w", err)
	}

	commitMsg := fmt.Sprintf("Address review findings (job %d)\n\n%s", step.jobID, agent.SummarizeOutput(output))
	newCommit, err := commitWithHookRetry(parent, step.repoPath, work.tree, commitMsg, fixer, step.quiet, step.commit, step.failover)
	if err != nil {
		return refineFixResult{}, fmt.Errorf("failed to commit changes: %w", err)
	}
	return refineFixResult{newCommit: newCommit, output: output}, nil
}

// existingCommits returns the rev-list arguments that leave out every commit the
// worktree can reach now.
func existingCommits(ctx context.Context, wt *gitworktree.Worktree) ([]byte, error) {
	exclusions, _, err := git.UserConfigRunner().Run(ctx, wt.Dir, nil, "rev-parse", "--not", "HEAD", "--all")
	if err != nil {
		return nil, fmt.Errorf("snapshot worktree refs: %w", err)
	}
	return exclusions, nil
}

// worktreeWork is what an agent did in a temporary worktree, as a patch and the
// tree that results from it. The patch is empty if the agent changed nothing.
type worktreeWork struct{ patch, tree string }

func captureNewWork(ctx context.Context, wt *gitworktree.Worktree, exclusions []byte) (worktreeWork, error) {
	runner := git.UserConfigRunner()
	// A clean checkout only counts if HEAD includes a new commit.
	if git.IsWorkingTreeClean(wt.Dir) {
		commits, _, err := runner.Run(ctx, wt.Dir, bytes.NewReader(exclusions), "rev-list", "-1", "HEAD", "--stdin")
		if err != nil {
			return worktreeWork{}, fmt.Errorf("check for new worktree commits: %w", err)
		}
		if len(commits) == 0 {
			return worktreeWork{}, nil
		}
	}
	patch, err := wt.CapturePatch(ctx)
	if err != nil {
		return worktreeWork{}, fmt.Errorf("capture worktree patch: %w", err)
	}
	tree, err := runner.Output(ctx, wt.Dir, "write-tree")
	if err != nil {
		return worktreeWork{}, fmt.Errorf("save worktree changes: %w", err)
	}
	return worktreeWork{patch: patch, tree: strings.TrimSpace(string(tree))}, nil
}

func refineMainRoot(ctx context.Context, root string) string {
	if mainRoot, err := gitrepo.MainRoot(ctx, root); err == nil {
		return mainRoot
	}
	return root
}

// Refine discovers failures in the same committed history as its per-SHA
// lookup. The daemon keeps uncommitted reviews scoped to this checkout.
func refineRoots(ctx context.Context, root string) cli.RepoRoots {
	// The worktree supplies the branch, but the main checkout owns its jobs.
	return cli.RepoRoots{MainRepoRoot: refineMainRoot(ctx, root), WorktreeRoot: root}
}

func queryRefineFailures(ctx context.Context, roots cli.RepoRoots, branch string) ([]storage.ReviewJob, error) {
	if !utf8.ValidString(roots.WorktreeRoot) || !utf8.ValidString(roots.MainRepoRoot) || !utf8.ValidString(branch) {
		return nil, fmt.Errorf("invalid UTF-8 in repository path or branch")
	}
	jobs, err := queryOpenJobMetadata(ctx, roots.MainRepoRoot, branch, generated.ListJobsQuery{SharedHistory: new(true), IncludeFindings: new(generated.ListJobsQueryIncludeFindingsTrue)})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(jobs, func(j storage.ReviewJob) bool {
		// Default-branch reviews are CI reviews, which IsRefineReview leaves out.
		refinable := daemonapi.IsRefineReview(j) ||
			(j.Source == storage.JobSourceCIBranch && reviewpkg.IsFixCandidate(j))
		return j.Status != storage.JobStatusDone || j.Verdict == nil || *j.Verdict != "F" || j.IncompletePanel() || !refinable
	}), nil
}

// A branch recorded by a review may be absent or point to unrelated work
// here. Preview and branch discovery must agree before attempting checkout.
func queryRefineBranchFailures(ctx context.Context, root, branch string, stderr io.Writer) ([]storage.ReviewJob, error) {
	roots := refineRoots(ctx, root)
	jobs, err := queryRefineFailures(ctx, roots, branch)
	if err != nil {
		return nil, err
	}
	isLocal := localJobMatcher(ctx, roots.MainRepoRoot)
	skipped := 0
	eligible := jobs[:0]
	for _, job := range jobs {
		// A review without a branch belongs to the requested branch only
		// if that branch contains its commit.
		candidate := job
		dirty := job.IsDirtyJob() || job.GitRef == "dirty"
		if candidate.Branch == "" && job.JobType != storage.JobTypeCompact && !dirty {
			candidate.Branch = branch
		}
		local := true
		if job.JobType == storage.JobTypeCompact || candidate.Branch == "" || dirty {
			local, err = isLocal(job)
			if err != nil {
				return nil, err
			}
		}
		if !local {
			applies, err := otherCloneJobApplies(ctx, root, candidate)
			if err != nil {
				return nil, err
			}
			if !applies {
				continue
			}
		} else if candidate.Branch != "" && !dirty {
			target, err := refineBranchTarget(ctx, root, candidate)
			if err != nil {
				return nil, err
			}
			if target == "" {
				if job.Source == storage.JobSourceCIBranch {
					skipped++
				}
				continue
			}
		}
		eligible = append(eligible, job)
	}
	reportSkippedDefaultBranchReviews(stderr, skipped, ", then run `roborev refine --since <commit>^` there")
	return eligible, ctx.Err()
}

// A detached HEAD has no branch to select by, so only reviews of commits in its
// history apply.
func queryRefineHistoryFailures(ctx context.Context, root string) ([]storage.ReviewJob, error) {
	jobs, err := queryRefineFailures(ctx, refineRoots(ctx, root), "")
	if err != nil {
		return nil, err
	}
	matcher, err := git.NewHeadAncestryMatcherCtx(ctx, root, "HEAD")
	if err != nil {
		return nil, err
	}
	refs := make([]string, 0, len(jobs))
	for _, job := range jobs {
		refs = append(refs, job.GitRef)
	}
	// A range ending at an annotated tag stores the tag's ID, not the commit's.
	if err := matcher.ResolveRefs(ctx, refs); err != nil {
		return nil, err
	}
	// Default-branch reviews need their branch checked out to plan or fix.
	return slices.DeleteFunc(jobs, func(job storage.ReviewJob) bool {
		return job.Source == storage.JobSourceCIBranch || job.GitRef == "dirty" || !matcher.Matches(job.GitRef)
	}), nil
}

// runRefineList lists reviews that would be refined, without running.
// Filters to failed verdicts only (refine only cares about failures).
func runRefineList(
	cmd *cobra.Command, opts refineOptions,
) error {
	if err := lifecycle.EnsureDaemon(); err != nil {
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
	var failed []storage.ReviewJob
	if !opts.allBranches && branch == "" {
		failed, err = queryRefineHistoryFailures(ctx, worktreeRoot)
		if err != nil {
			return err
		}
	} else {
		failed, err = queryRefineBranchFailures(ctx, worktreeRoot, branch, cmd.ErrOrStderr())
		if err != nil {
			return err
		}
	}

	// Reverse for oldest-first by default (API returns newest first)
	if !opts.newestFirst {
		for i, j := 0, len(failed)-1; i < j; i, j = i+1, j-1 {
			failed[i], failed[j] = failed[j], failed[i]
		}
	}

	out := cmd.OutOrStdout()
	if len(failed) == 0 {
		fmt.Fprintln(out, "No failed reviews to refine.")
		return nil
	}

	fmt.Fprintf(out, "Found %d failed review(s) to refine:\n\n", len(failed))

	refineListAddr := lifecycle.GetDaemonEndpoint().BaseURL()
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

		fmt.Fprintf(out, "Job #%d\n", job.ID)
		fmt.Fprintf(out, "  Git Ref:  %s\n", git.ShortRef(job.GitRef))
		if job.Branch != "" {
			fmt.Fprintf(out, "  Branch:   %s\n", job.Branch)
		}
		if job.CommitSubject != "" {
			fmt.Fprintf(out,
				"  Subject:  %s\n",
				cli.Truncate(cli.SanitizeLine(job.CommitSubject), 60),
			)
		}
		fmt.Fprintf(out, "  Agent:    %s\n", job.Agent)
		if job.Model != "" {
			fmt.Fprintf(out, "  Model:    %s\n", job.Model)
		}
		if job.FinishedAt != nil {
			fmt.Fprintf(out,
				"  Finished: %s\n",
				job.FinishedAt.Local().Format("2006-01-02 15:04:05"),
			)
		}
		summary := firstLine(review.Output)
		if summary != "" {
			fmt.Fprintf(out, "  Summary:  %s\n", cli.SanitizeLine(summary))
		}
		fmt.Fprintln(out)
	}

	fmt.Fprintln(out, "To refine: roborev refine (for default-branch reviews, check out that branch first: roborev refine --since <commit>^)")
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

	if err := lifecycle.EnsureDaemon(); err != nil {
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
	jobs, err := queryRefineBranchFailures(ctx, repoPath, "", cmd.ErrOrStderr())
	if err != nil {
		return err
	}

	// Track the newest failed-job timestamp per branch so we can
	// sort by recency rather than alphabetically.
	branchNewest := make(map[string]time.Time)
	var defaultBranch string
	for _, j := range jobs {
		// Refine needs --since on the default branch, which this run lacks.
		if j.Source == storage.JobSourceCIBranch {
			defaultBranch = j.Branch
			continue
		}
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

	if defaultBranch != "" {
		fmt.Printf("Skipping default-branch reviews; check out %s, then run `roborev refine --since <commit>^`.\n", defaultBranch)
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

	stopped := func() error {
		return fmt.Errorf("stopped on branch %q and left the uncommitted changes in place", gitrepo.CurrentBranch(context.WithoutCancel(ctx), repoPath))
	}
	for _, b := range branches {
		// A canceled run still returns to the original branch.
		edited, err := autofix.HasEdits(context.WithoutCancel(ctx), repoPath)
		if err != nil {
			return err
		}
		if edited {
			return fmt.Errorf("stopped before branch %q and left the uncommitted changes in place", b)
		}
		fmt.Printf("\n=== Refining branch %q ===\n", b)

		if err := git.CheckoutBranch(repoPath, b); err != nil {
			fmt.Printf(
				"Warning: cannot checkout %q: %v (skipping)\n",
				b, err,
			)
			failedBranches = append(failedBranches, b)
			continue
		}
		if !git.IsWorkingTreeClean(repoPath) {
			if edited, err := autofix.HasEdits(context.WithoutCancel(ctx), repoPath); err != nil {
				return err
			} else if edited {
				return stopped()
			}
			fmt.Printf(
				"Warning: branch %q uses a different submodule commit (skipping)\n", b,
			)
			failedBranches = append(failedBranches, b)
			continue
		}

		branchOpts := opts
		branchOpts.branch = b
		branchOpts.allBranches = false

		err = runRefine(ctx, runContext{
			WorkingDir: repoPath,
		}, branchOpts)
		if _, changed := errors.AsType[*planningStateError](err); changed {
			// Preserve caller changes, including their current branch.
			return err
		}
		if !git.IsWorkingTreeClean(repoPath) {
			// The changes can be the user's, so leave them and the branch alone.
			if err != nil {
				return fmt.Errorf("%w: %w", stopped(), err)
			}
			return stopped()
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

	edited, err := autofix.HasEdits(context.WithoutCancel(ctx), repoPath)
	if err != nil {
		return err
	}
	if edited {
		return stopped()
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
	_, unreachable := errors.AsType[*daemonapi.DaemonUnreachableError](err)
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
func findFailedReviewForBranch(ctx context.Context, client daemonapi.Client, repoPath string, commits []string, skip map[int64]bool) (*storage.Review, error) {
	jobs, err := queryOpenJobMetadata(ctx, refineMainRoot(ctx, repoPath), "", generated.ListJobsQuery{SharedHistory: new(true), IncludeFindings: new(generated.ListJobsQueryIncludeFindingsTrue)})
	if err != nil {
		return nil, err
	}
	byCommit := make(map[string][]int64)
	defaultFailures := make(map[string][]int64)
	for _, job := range slices.Backward(jobs) {
		if daemonapi.IsRefineReview(job) {
			byCommit[job.GitRef] = append(byCommit[job.GitRef], job.ID)
		} else if endpoint := defaultReviewEndpoint(ctx, repoPath, job); endpoint != "" {
			defaultFailures[endpoint] = append(defaultFailures[endpoint], job.ID)
		}
	}
	for _, sha := range commits {
		for _, id := range append(byCommit[sha], defaultFailures[sha]...) {
			review, err := client.GetReviewByJobID(ctx, id)
			if err != nil {
				return nil, fmt.Errorf("fetching review for %s (job %d): %w", gitrepo.ShortSHA(sha), id, err)
			}
			if review == nil || review.Closed || skip[review.ID] {
				continue
			}
			switch review.Verdict() {
			case "F":
				return review, nil
			case "P":
				if err := client.MarkReviewClosed(ctx, review.JobID); err != nil {
					return nil, fmt.Errorf("closing review (job %d): %w", review.JobID, err)
				}
			}
		}
	}

	return nil, nil
}

// defaultReviewEndpoint returns the commit a fixable default-branch review's
// range ends at, or "" if the job is not one for the checked-out branch.
// Callers check that the commit is in that branch's history.
func defaultReviewEndpoint(ctx context.Context, repoPath string, job storage.ReviewJob) string {
	if job.Source != storage.JobSourceCIBranch || !reviewpkg.IsFixCandidate(job) || job.IncompletePanel() ||
		job.Branch != gitrepo.CurrentBranch(ctx, repoPath) {
		return ""
	}
	endpoint, _ := refinePlanReviewEndpoint(job.GitRef)
	return endpoint
}

// findPendingJobForBranch finds a queued or running job for any of the given commits.
// Returns the first pending job found (oldest commit first), or nil if all jobs are complete.
func findPendingJobForBranch(ctx context.Context, client daemonapi.Client, repoPath string, commits []string) (*storage.ReviewJob, error) {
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
// replace the pending fix's stall chain.
func resolvePendingReviewRef(ctx context.Context, client daemonapi.Client, repoPath, gitRef string) (*storage.Review, *storage.ReviewJob, error) {
	job, err := client.FindJobForCommit(ctx, repoPath, gitRef)
	if err != nil || job == nil {
		return nil, nil, err
	}

	var review *storage.Review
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

// commitWithHookRetry commits the staged fix in the user's checkout, where hooks
// find their installed dependencies. Before each attempt, the staged files must be
// exactly tree, because anything else is the user's. On failure, it runs the agent
// in a temporary worktree to fix whatever the hook complained about. Only
// retries when a hook (pre-commit, commit-msg, etc.) caused the
// failure — other commit failures (missing identity, empty commit,
// lockfile) are returned immediately. Retries up to 3 total attempts.
func commitWithHookRetry(
	ctx context.Context,
	repoPath, tree, commitMsg string,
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
	submodulesBeforeRetry, err := autofix.SnapshotSubmodules(ctx, repoPath)
	if err != nil {
		return "", fmt.Errorf("snapshot submodule state: %w", err)
	}
	if dirtySubmodules := autofix.DirtySubmodules(submodulesBeforeRetry); len(dirtySubmodules) > 0 {
		return "", dirtyRefineSubmodulesError(dirtySubmodules)
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := requireStagedTree(ctx, repoPath, tree); err != nil {
			return "", err
		}
		fixFiles, err := stagedFiles(ctx, repoPath)
		if err != nil {
			return "", err
		}
		sha, err := git.CreateCommitWithOptions(ctx, repoPath, commitMsg, commitOpts)
		if err == nil {
			changedSubmodules, err := autofix.ChangedSubmodules(
				ctx, repoPath, submodulesBeforeRetry,
			)
			if err != nil {
				return "", rollbackRefineCommit(
					ctx, repoPath, expectedHead, sha,
					fmt.Errorf("check submodule changes: %w", err),
				)
			}
			if len(changedSubmodules) > 0 {
				return "", rollbackRefineCommit(
					ctx, repoPath, expectedHead, sha,
					refineSubmoduleChangesError(changedSubmodules),
				)
			}
			return sha, nil
		}

		// Only retry when a hook positively caused the failure.
		var commitErr *git.CommitError
		if !errors.As(err, &commitErr) || !commitErr.HookFailed {
			return "", err
		}
		changedSubmodules, checkErr := autofix.ChangedSubmodules(
			ctx, repoPath, submodulesBeforeRetry,
		)
		if checkErr != nil {
			return "", fmt.Errorf(
				"cannot automatically retry hooks in repositories with git submodules; check submodule changes: %w",
				checkErr,
			)
		}
		if len(changedSubmodules) > 0 {
			// The user can have made these changes, so leave them in place.
			return "", fmt.Errorf("%w; commit hook failed: %w", refineSubmoduleChangesError(changedSubmodules), err)
		}
		if submodulesBeforeRetry.HasSubmodules() {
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

		tree, err = stageHookChanges(ctx, repoPath, fixFiles)
		if err != nil {
			return "", fmt.Errorf("%w; commit hook failed: %w", err, commitErr)
		}

		var agentOutput io.Writer
		if quiet {
			agentOutput = io.Discard
		} else {
			agentOutput = os.Stdout
		}

		repair, err := repairHookFailure(ctx, repoPath, tree, hookErr, fixAgent, agentOutput)
		if agentErr, ok := errors.AsType[*hookRepairAgentError](err); ok && failover != nil {
			if backup := failover(); backup != nil {
				if err := verifyRepoState(ctx, repoPath, expectedHead, expectedBranch); err != nil {
					return "", fmt.Errorf("aborting hook retry: %w", err)
				}
				reportAgentSwitch(agentOutput, fixAgent.Name(), agentErr.err, backup.Name())
				fixAgent = backup
				repair, err = repairHookFailure(ctx, repoPath, tree, hookErr, fixAgent, agentOutput)
			}
		}
		if err != nil {
			return "", err
		}

		if err := verifyRepoState(
			ctx, repoPath, expectedHead, expectedBranch,
		); err != nil {
			return "", fmt.Errorf(
				"repo state changed during hook fix: %w",
				err,
			)
		}
		// If a hook fails again, these edits would look like the hook's own.
		if err := requireOnlyStagedChanges(ctx, repoPath); err != nil {
			return "", err
		}
		// Check before the repair changes the files, so they stay as the user has them.
		if err := requireStagedTree(ctx, repoPath, tree); err != nil {
			return "", err
		}
		if repair.patch == "" {
			continue
		}
		if _, _, err := git.UserConfigRunner().Run(ctx, repoPath, strings.NewReader(repair.patch), "apply", "--index", "--binary", "-"); err != nil {
			return "", fmt.Errorf("apply hook repair: %w", err)
		}
		tree = repair.tree
	}

	// unreachable, but satisfies the compiler
	return "", fmt.Errorf("commit retry loop exited unexpectedly")
}

// stagedFiles returns the files that differ between HEAD and the index.
func stagedFiles(ctx context.Context, repoPath string) ([]string, error) {
	out, _, err := git.UserConfigRunner().Run(ctx, repoPath, nil, "diff", "--cached", "--name-only", "--no-renames", "--no-relative", "-z")
	if err != nil {
		return nil, fmt.Errorf("list staged files: %w", err)
	}
	return splitNUL(out), nil
}

func splitNUL(out []byte) []string {
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 })
}

// stageHookChanges adds what a failed hook changed in the files of the fix, such
// as reformatted code, and returns the resulting tree. A change to any other file
// can be the user's, so it returns an error and leaves that file alone.
func stageHookChanges(ctx context.Context, repoPath string, fixFiles []string) (string, error) {
	staged, err := stagedFiles(ctx, repoPath)
	if err != nil {
		return "", err
	}
	others := slices.DeleteFunc(staged, func(path string) bool { return slices.Contains(fixFiles, path) })
	if len(others) > 0 {
		return "", changedDuringCommitError(others)
	}
	paths := strings.NewReader(strings.Join(fixFiles, "\x00"))
	if _, _, err := git.UserConfigRunner().Run(ctx, repoPath, paths, "update-index", "--add", "--remove", "--ignore-skip-worktree-entries", "-z", "--stdin"); err != nil {
		return "", fmt.Errorf("stage hook changes: %w", err)
	}
	if err := requireOnlyStagedChanges(ctx, repoPath); err != nil {
		return "", err
	}
	return writeStagedTree(ctx, repoPath)
}

func requireOnlyStagedChanges(ctx context.Context, repoPath string) error {
	others, _, err := git.UserConfigRunner().Run(ctx, repoPath, nil, "ls-files", "--modified", "--others", "--exclude-standard", "-z")
	if err != nil {
		return fmt.Errorf("list changed files: %w", err)
	}
	if len(others) > 0 {
		return changedDuringCommitError(splitNUL(others))
	}
	return nil
}

func requireStagedTree(ctx context.Context, repoPath, tree string) error {
	staged, err := writeStagedTree(ctx, repoPath)
	if err != nil {
		return err
	}
	if staged != tree {
		return fmt.Errorf("the staged files are not the fix that refine made; left them in place")
	}
	return nil
}

func writeStagedTree(ctx context.Context, repoPath string) (string, error) {
	tree, err := git.UserConfigRunner().Output(ctx, repoPath, "write-tree")
	if err != nil {
		return "", fmt.Errorf("read staged files: %w", err)
	}
	return strings.TrimSpace(string(tree)), nil
}

func changedDuringCommitError(paths []string) error {
	return fmt.Errorf("files changed while refine committed its fix: %s; left them in place", strings.Join(paths, ", "))
}

// hookRepairAgentError reports that the agent failed, so another agent can try.
type hookRepairAgentError struct{ err error }

func (e *hookRepairAgentError) Error() string {
	return fmt.Sprintf("agent failed to fix hook issues: %v", e.err)
}

func (e *hookRepairAgentError) Unwrap() error { return e.err }

// repairHookFailure runs the agent on the rejected tree in a temporary worktree.
func repairHookFailure(parent context.Context, repoPath, tree, hookErr string, fixer agent.Agent, output io.Writer) (worktreeWork, error) {
	ctx, release := holdSignals(parent)
	defer release()

	// No branch points to this commit, so Git removes it later.
	runner := git.UserConfigRunner().WithConfig("user.name", "roborev").WithConfig("user.email", "roborev@localhost")
	rejected, err := runner.Output(ctx, repoPath, "commit-tree", tree, "-p", "HEAD", "-m", "Commit rejected by a Git hook")
	if err != nil {
		return worktreeWork{}, fmt.Errorf("save staged fix: %w", err)
	}
	wt, err := createRefineWorktreeAtRef(ctx, repoPath, strings.TrimSpace(string(rejected)))
	if err != nil {
		return worktreeWork{}, fmt.Errorf("create worktree: %w", err)
	}
	defer func() { _ = wt.Close(context.WithoutCancel(ctx)) }()

	exclusions, err := existingCommits(ctx, wt)
	if err != nil {
		return worktreeWork{}, err
	}

	fixCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	fixPrompt := "A git hook rejected the changes in the HEAD commit with the " +
		"following error output. Fix the issues so the commit can succeed.\n\n" + hookErr
	if _, err := fixer.Review(fixCtx, wt.Dir, "HEAD", fixPrompt, output); err != nil {
		return worktreeWork{}, &hookRepairAgentError{err}
	}
	return captureNewWork(ctx, wt, exclusions)
}

func createRefineWorktreeAtRef(ctx context.Context, repoPath, ref string) (*gitworktree.Worktree, error) {
	wt, err := gitworktree.Create(ctx, repoPath, ref, gitworktree.Options{
		Prefix:         "roborev-worktree-",
		InitSubmodules: true,
		PullLFS:        true,
		Runner:         git.UserConfigRunner(),
	})
	if err != nil {
		return nil, err
	}
	if err := git.MarkAgentWorktree(wt.Dir); err != nil {
		// A commit by the agent then only queues a needless review.
		fmt.Fprintf(os.Stderr, "Warning: mark agent worktree: %v\n", err)
	}
	return wt, nil
}

func rollbackRefineCommit(
	ctx context.Context,
	repoPath, expectedHead, createdSHA string,
	cause error,
) error {
	cmd := procutil.CommandContext(ctx, "git", "-C", repoPath, "reset", "--mixed", expectedHead)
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
