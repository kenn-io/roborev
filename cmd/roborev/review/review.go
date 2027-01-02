// Package review holds the commands that start agent work without changing code: review,
// goal reviews, run and check-agents.
package review

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/prompt"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/streamfmt"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

// describeEnqueue formats the post-enqueue confirmation line. The
// "Enqueued job <id>" token is preserved verbatim (skills parse it). For a
// panel run the id is the synthesis (parent) job and the line notes the panel
// name and reviewer count; memberCount is 0 for a single-agent review.
func describeEnqueue(job storage.ReviewJob, memberCount int, dirty bool) string {
	if memberCount > 0 {
		name := job.PanelName
		if name == "" {
			name = "panel"
		}
		return fmt.Sprintf("Enqueued job %d (panel: %s, %d reviewers) for %s",
			job.ID, name, memberCount, git.ShortRef(job.GitRef))
	}
	if dirty {
		return fmt.Sprintf("Enqueued dirty review job %d (agent: %s)", job.ID, job.Agent)
	}
	return fmt.Sprintf("Enqueued job %d for %s (agent: %s)", job.ID, git.ShortRef(job.GitRef), job.Agent)
}

func ReviewCmd() *cobra.Command {
	var (
		repoPath    string
		sha         string
		agent       string
		model       string
		reasoning   string
		reviewType  string
		fast        bool
		quiet       bool
		dirty       bool
		wait        bool
		all         bool
		branch      string
		baseBranch  string
		since       string
		local       bool
		provider    string
		minSeverity string
		panel       string
		specFile    string
		planFile    string
	)

	cmd := &cobra.Command{
		Use:   "review [commit | start end]",
		Short: "Review a commit, commit range, or uncommitted changes",
		Long: `Review a commit, commit range, or uncommitted changes.

Examples:
  roborev review              # Review HEAD
  roborev review abc123       # Review specific commit
  roborev review abc123 def456  # Review range from abc123 to def456 (inclusive)
  roborev review --dirty      # Review uncommitted changes
  roborev review --dirty --wait  # Review uncommitted changes and wait for result
  roborev review --type design   # Design-focused review of HEAD
  roborev review --branch     # Review all commits on current branch since main
  roborev review --branch --base develop  # Review branch against develop
  roborev review --branch=feature-xyz     # Review a specific branch
  roborev review --since HEAD~5  # Review last 5 commits
  roborev review --since abc123  # Review commits since abc123 (exclusive)
  roborev review --type security   # Security-focused review of HEAD
  roborev review --branch --type security  # Security review of branch
  roborev review --type lookahead  # Time-series look-ahead bias review of HEAD
  roborev review --type test-value # Find worthless tests in HEAD
  roborev review --type exhaustive  # Default review that reports every supportable finding
`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			ctx := cmd.Context()
			// In quiet mode, any error becomes a silent non-zero exit
			// (hook backgrounds the call, so output would be noise).
			if quiet {
				defer func() { err = cli.QuietExit(cmd, err) }()
			}

			// Default to current directory
			if repoPath == "" {
				repoPath = "."
			}

			// Get repo root
			root, err := git.GetRepoRoot(repoPath)
			if err != nil {
				if quiet && reviewType != config.ReviewTypeGoal {
					return nil // Not a repo - silent exit for hooks
				}
				// Scan for child git repos to give a helpful hint
				if children := findChildGitRepos(repoPath); len(children) > 0 {
					absDir, _ := filepath.Abs(repoPath)
					var b strings.Builder
					b.WriteString("not in a git repository; use --repo to specify one:")
					for _, name := range children {
						b.WriteString("\n  roborev review --repo ")
						b.WriteString(filepath.Join(absDir, name))
					}
					return fmt.Errorf("%s", b.String())
				}
				return cli.WithHint(cli.InvalidValue(fmt.Errorf("not a git repository: %w", err)), "change into a git repository, or pass --repo <path>; then run 'roborev init' for setup")
			}

			// --fast is shorthand for --reasoning fast (explicit --reasoning takes precedence)
			reasoning = cli.ResolveReasoning(reasoning, fast, cmd.Flags().Changed("reasoning"))
			if _, err := config.NormalizeReasoning(reasoning); err != nil {
				return cli.ValidationError(cmd, fmt.Errorf("--reasoning: %w", err))
			}

			if reviewType == config.ReviewTypeGoal {
				if len(args) != 0 {
					return cli.UsageError(cmd, fmt.Errorf("goal review takes no commit arguments"))
				}
				for _, name := range []string{"sha", "dirty", "branch", "since", "base", "panel", "min-severity"} {
					if cmd.Flags().Changed(name) {
						return cli.UsageError(cmd, fmt.Errorf("goal review does not support --%s", name))
					}
				}
				var spec, plan *string
				if cmd.Flags().Changed("spec") {
					spec = &specFile
				}
				if cmd.Flags().Changed("plan") {
					plan = &planFile
				}
				return runGoalReview(cmd, root, goalreview.AgentOptions{Agent: agent, Model: model, Provider: provider, Reasoning: reasoning}, local, wait, quiet, all, spec, plan)
			}
			if cmd.Flags().Changed("spec") || cmd.Flags().Changed("plan") {
				return cli.UsageError(cmd, fmt.Errorf("--spec and --plan require --type goal"))
			}

			if _, err := config.NormalizeMinSeverity(minSeverity); err != nil {
				return cli.ValidationError(cmd, fmt.Errorf("--min-severity: %w", err))
			}
			hasCommit := len(args) > 0 || cmd.Flags().Changed("sha")
			switch {
			case cmd.Flags().Changed("base") && branch == "":
				return cli.UsageError(cmd, fmt.Errorf("--base requires --branch (to review a branch against a base, use --branch --base <branch>)"))
			case cmd.Flags().Changed("base") && baseBranch == "":
				return cli.UsageError(cmd, fmt.Errorf("--base requires a branch name"))
			case len(args) > 2:
				return cli.UsageError(cmd, fmt.Errorf("review takes at most two commits (to review a range, use roborev review <start> <end>; both ends are included)"))
			case dirty && hasCommit:
				return cli.UsageError(cmd, fmt.Errorf("cannot specify commits with --dirty"))
			case cmd.Flags().Changed("since") && since == "":
				return cli.UsageError(cmd, fmt.Errorf("--since requires a commit"))
			case cmd.Flags().Changed("branch") && branch == "":
				return cli.UsageError(cmd, fmt.Errorf("--branch= requires a branch name (to review the current branch, use --branch)"))
			case branch != "" && dirty:
				return cli.UsageError(cmd, fmt.Errorf("cannot use --branch with --dirty"))
			case branch != "" && since != "":
				return cli.UsageError(cmd, fmt.Errorf("cannot use --branch with --since"))
			case since != "" && dirty:
				return cli.UsageError(cmd, fmt.Errorf("cannot use --since with --dirty"))
			case branch != "" && hasCommit:
				return cli.UsageError(cmd, fmt.Errorf("cannot specify commits with --branch (to review a specific branch, use --branch=<name>)"))
			case since != "" && hasCommit:
				return cli.UsageError(cmd, fmt.Errorf("cannot specify commits with --since"))
			case len(args) > 0 && cmd.Flags().Changed("sha"):
				return cli.UsageError(cmd, fmt.Errorf("cannot specify commits with --sha"))
			case slices.Contains(args, "") || (cmd.Flags().Changed("sha") && sha == ""):
				return cli.UsageError(cmd, fmt.Errorf("commit argument cannot be empty"))
			}

			gitRef := sha
			switch len(args) {
			case 1:
				gitRef = args[0]
			case 2:
				start, err := git.ResolveCommitCtx(ctx, root, args[0])
				if err != nil {
					return cli.UsageError(cmd, fmt.Errorf("cannot resolve commit %q: %w", args[0], err))
				}
				end, err := git.ResolveCommitCtx(ctx, root, args[1])
				if err != nil {
					return cli.UsageError(cmd, fmt.Errorf("cannot resolve commit %q: %w", args[1], err))
				}
				ancestor, err := git.IsAncestor(root, start, end)
				if err != nil {
					return err
				}
				if !ancestor {
					return cli.UsageError(cmd, fmt.Errorf("%s is not an ancestor of %s (pass the older commit first; both must be on the same line of history)", args[0], args[1]))
				}
				// Include the first commit by starting at its parent.
				gitRef = start + "^.." + end
			}

			// Skip during rebase to avoid reviewing every replayed commit
			if git.IsRebaseInProgress(root) {
				if !quiet {
					cmd.Println("Skipping: rebase in progress")
				}
				return nil // Intentional skip, exit 0
			}

			// Validate --type against the effective global and repository config.
			if reviewType != "" {
				globalCfg, loadErr := cli.LoadConfig()
				if loadErr != nil {
					return fmt.Errorf("load config: %w", loadErr)
				}
				repoCfg, loadErr := config.LoadRepoConfig(root)
				if loadErr != nil {
					return fmt.Errorf("load repository config: %w", loadErr)
				}
				canonical, reviewTypeErr := config.ValidateReviewTypesFromConfig(
					[]string{reviewType}, repoCfg, globalCfg,
				)
				if reviewTypeErr != nil {
					return cli.ValidationError(cmd, fmt.Errorf(
						"invalid --type %q: %w", reviewType, reviewTypeErr,
					))
				}
				reviewType = canonical[0]
			}

			// Auto-install/upgrade hooks when running from CLI
			// (not when called from a hook via --quiet).
			// Runs after validation so invalid args don't
			// cause side effects.
			if !quiet {
				githook.AutoInstall(ctx, root)
			}

			// Ensure daemon is running (skip for --local mode)
			if !local {
				if err := lifecycle.EnsureDaemon(); err != nil {
					return err // Return error (quiet mode silences output, not exit code)
				}
			}

			var diffContent string
			var securityDiffContent string
			var dirtyFiles []string
			branchName := gitrepo.CurrentBranch(ctx, root)

			if branch != "" {
				// Branch review - review all commits since diverging from base
				targetRef := "HEAD"
				targetTip := targetRef
				if branch != "HEAD" {
					targetRef, targetTip, err = git.ResolveBranchTarget(ctx, root, branch)
					if err != nil {
						return fmt.Errorf("cannot resolve branch %q: %w", branch, err)
					}
					branchName = strings.TrimPrefix(targetRef, "refs/heads/")
				}

				base := baseBranch
				if base == "" {
					base = git.GetBranchBase(root, targetRef)
				}
				if base == "" {
					// Prefer the branch's upstream tracking ref only when it resolves
					// to a trunk-named branch (e.g., local main tracking upstream/main
					// in a fork). A branch tracking its own remote counterpart
					// (e.g., feature tracking origin/feature) is not trunk — using it
					// would skip already-pushed feature commits, contradicting
					// "--branch reviews all commits since trunk".
					upstream, uerr := git.GetUpstream(root, targetRef)
					if missing, ok := errors.AsType[*git.UpstreamMissingError](uerr); ok {
						// A missing PR head or feature counterpart cannot be the
						// trunk base. Fall back to the default branch, just as we
						// do for a resolved non-trunk upstream. A missing trunk-
						// shaped upstream (e.g. upstream/main) must fail closed:
						// origin/main might point to a different commit.
						if git.UpstreamIsTrunk(root, targetRef) {
							return fmt.Errorf("%w (or pass --base <ref>)", missing)
						}
					} else if uerr != nil {
						return fmt.Errorf("resolve upstream for %s: %w (pass --base <ref> to skip)", targetRef, uerr)
					} else if upstream != "" && git.UpstreamIsTrunk(root, targetRef) {
						base = upstream
					}
				}
				if base == "" {
					var err error
					base, err = gitrepo.DefaultBranch(ctx, root)
					if err != nil {
						return fmt.Errorf("cannot determine base branch: %w", err)
					}
				}

				// Validate not on base branch (only when reviewing current branch).
				// With UpstreamIsTrunk gating, `base` is either the user's --base
				// override, a trunk-shaped upstream, or GetDefaultBranch — never a
				// self-counterpart, so this check fires only for true trunk cases.
				if targetRef == "HEAD" && git.IsOnBaseBranch(root, branchName, base) {
					return fmt.Errorf("already on %s - create a feature branch first", branchName)
				}

				// Get merge-base
				mergeBase, err := git.BranchMergeBase(ctx, root, base, targetTip)
				if err != nil {
					return fmt.Errorf("cannot find merge-base with %s: %w", base, err)
				}

				// Validate has commits
				rangeRef := mergeBase + ".." + targetTip
				commits, err := git.GetRangeCommitsCtx(ctx, root, rangeRef)
				if err != nil {
					return fmt.Errorf("cannot get commits: %w", err)
				}
				if len(commits) == 0 {
					return fmt.Errorf("no commits on branch since %s", base)
				}

				gitRef = rangeRef

				if !quiet {
					cmd.Printf("Reviewing branch %q: %d commits since %s\n",
						branchName, len(commits), base)
				}
			} else if since != "" {
				// Review commits since a specific commit (exclusive)
				sinceCommit, err := gitrepo.Resolve(ctx, root, since)
				if err != nil {
					return fmt.Errorf("invalid --since commit %q: %w", since, err)
				}

				// Validate has commits
				commits, err := git.GetCommitsSince(root, sinceCommit)
				if err != nil {
					return fmt.Errorf("cannot get commits: %w", err)
				}
				if len(commits) == 0 {
					return fmt.Errorf("no commits since %s", since)
				}

				gitRef = sinceCommit + ".." + "HEAD"

				if !quiet {
					cmd.Printf("Reviewing %d commits since %s\n", len(commits), since)
				}
			} else if dirty {
				// Dirty review - capture uncommitted changes. Use working-tree
				// repo config (not default branch) so local exclude_patterns
				// changes apply.
				dirtyFiles, err = git.GetDirtyFilesChangedCtx(ctx, root)
				if err != nil {
					return fmt.Errorf("get dirty files: %w", err)
				}
				if len(dirtyFiles) == 0 {
					return fmt.Errorf("no uncommitted changes to review")
				}

				globalCfg, _ := cli.LoadConfig()
				hasOrdinary, hasSecurity := dirtyPanelReviewTypes(
					root, panel, reviewType, local, globalCfg,
				)
				diffReviewType := reviewType
				if hasOrdinary && strings.EqualFold(strings.TrimSpace(diffReviewType), "security") {
					diffReviewType = ""
				}
				excludes := config.ResolveExcludePatternsLocal(
					root, globalCfg, diffReviewType,
				)
				diffContent, err = git.GetDirtyDiff(root, excludes...)
				if err != nil {
					return fmt.Errorf("get dirty diff: %w", err)
				}

				securityExcludes := excludes
				securityDiffContent = diffContent
				if hasSecurity {
					securityExcludes = config.ResolveExcludePatternsLocal(
						root, globalCfg, "security",
					)
					if !slices.Equal(excludes, securityExcludes) {
						// Capture the security diff with a second git.GetDirtyDiff
						// call without repo exclude_patterns. If files change
						// between the two calls, the two diffs may differ.
						securityDiffContent, err = git.GetDirtyDiff(root, securityExcludes...)
						if err != nil {
							return fmt.Errorf("get dirty security diff: %w", err)
						}
					}
				}

				hasAnyDiff := diffContent != "" || (hasSecurity && securityDiffContent != "")
				if !hasAnyDiff && !prompt.HasDependencyMetadataFiles(dirtyFiles) {
					included, err := git.HasReviewableDirtyChanges(root, excludes...)
					if err != nil {
						return fmt.Errorf("list uncommitted files left after exclusions: %w", err)
					}
					if !included && hasSecurity && !slices.Equal(excludes, securityExcludes) {
						included, err = git.HasReviewableDirtyChanges(root, securityExcludes...)
						if err != nil {
							return fmt.Errorf("list uncommitted security files left after exclusions: %w", err)
						}
					}
					if !included {
						return &prompt.NoReviewableChangesError{Ref: "the working tree", Excluded: len(dirtyFiles)}
					}
					return fmt.Errorf("no changes to review (diff is empty)")
				}

				gitRef = "dirty"
			}

			// Only --dirty may send the daemon's working-tree sentinel.
			if !dirty && gitRef == "dirty" {
				gitRef, err = git.ResolveCommitCtx(ctx, root, gitRef)
				if err != nil {
					return fmt.Errorf("no such ref dirty: %w", err)
				}
			}

			// Handle --local mode: run agent directly without daemon
			if local {
				// Panels are resolved daemon-side, so --local can only run a
				// single agent. Warn rather than silently dropping the panel.
				if panel != "" && panel != "none" && !quiet {
					cmd.PrintErrf("Note: --panel %q is ignored with --local (panels require the daemon); running a single-agent review.\n", panel)
				}
				return runLocalReview(cmd, root, gitRef, diffContent, dirtyFiles, agent, model, provider, reasoning, reviewType, quiet, minSeverity)
			}

			// Dirty content and filenames can contain arbitrary bytes.
			diffContent = strings.ToValidUTF8(diffContent, "\uFFFD")
			securityDiffContent = strings.ToValidUTF8(securityDiffContent, "\uFFFD")
			for i, name := range dirtyFiles {
				dirtyFiles[i] = strings.ToValidUTF8(name, "\uFFFD")
			}
			// Only send security_diff_content when it differs from diff_content
			// so ordinary repos without repo exclude_patterns avoid doubling the
			// payload.
			reqSecurityDiff := ""
			if securityDiffContent != diffContent {
				reqSecurityDiff = securityDiffContent
			}

			reqFields := daemonapi.EnqueueRequest{
				RepoPath:            root,
				GitRef:              gitRef,
				Branch:              branchName,
				Agent:               agent,
				Model:               model,
				Provider:            provider,
				Reasoning:           reasoning,
				ReviewType:          reviewType,
				DiffContent:         diffContent,
				SecurityDiffContent: reqSecurityDiff,
				DirtyFiles:          dirtyFiles,
				MinSeverity:         minSeverity,
				Panel:               panel,
			}

			reqBody, err := json.Marshal(reqFields)
			if err != nil {
				return fmt.Errorf("encode review request: %w", err)
			}

			ep := lifecycle.GetDaemonEndpoint()
			resp, err := ep.APIClient(10*time.Second).EnqueueJobRaw(context.Background(), nil, roborevclient.WithBody(reqBody))
			if err != nil {
				return fmt.Errorf("failed to connect to daemon: %w", err)
			}
			defer resp.Body.Close()

			body, _ := io.ReadAll(resp.Body)

			// Handle skipped response (200 OK with skipped flag)
			if resp.StatusCode == http.StatusOK {
				var skipResp struct {
					Skipped bool   `json:"skipped"`
					Reason  string `json:"reason"`
				}
				if err := json.Unmarshal(body, &skipResp); err == nil && skipResp.Skipped {
					if !quiet {
						cmd.Printf("Skipped: %s\n", skipResp.Reason)
					}
					return nil
				}
			}

			if resp.StatusCode != http.StatusCreated {
				if dirty && diffContent == "" && reqSecurityDiff != "" &&
					resp.StatusCode == http.StatusBadRequest &&
					strings.Contains(string(body), "diff_content required for dirty review") {
					return fmt.Errorf("daemon needs an update to review excluded-only uncommitted changes in mixed panels; update and restart it ('roborev daemon restart')")
				}
				return fmt.Errorf("review failed: %s", body)
			}

			// A panel enqueue returns a PanelEnqueueResponse: the embedded
			// synthesis job plus member_job_ids. A single-agent enqueue returns
			// a bare ReviewJob (no member_job_ids). Decoding into the embedded
			// shape handles both.
			var enq struct {
				storage.ReviewJob
				MemberJobIDs []int64 `json:"member_job_ids"`
			}
			_ = json.Unmarshal(body, &enq)
			job := enq.ReviewJob

			if !quiet {
				cmd.Println(describeEnqueue(job, len(enq.MemberJobIDs), dirty))
			}

			// If --wait, poll until job completes and show result.
			// Verdict-fail comes back as a bare *ExitError; silence cobra
			// here so the user doesn't see "Error: exit code 1" after the
			// review output is already on screen.
			if wait {
				return cli.SilenceIfExit(cmd, session.WaitForJob(cmd, ep, job.ID, quiet, all))
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&repoPath, "repo", "", "path to git repository (default: current directory)")
	cmd.Flags().StringVar(&sha, "sha", "HEAD", "commit SHA to review (used when no positional args)")
	cmd.Flags().StringVar(&agent, "agent", "", "agent to use (codex, claude-code, gemini, copilot, opencode, cursor, kiro, kilo, droid, pi, grok, muse, omp)")
	cmd.Flags().StringVar(&model, "model", "", "model for agent (format varies: opencode uses provider/model, others use model name)")
	cmd.Flags().StringVar(&reasoning, "reasoning", "", "reasoning level: legacy presets fast, standard, thorough (default), maximum; exact tiers low, medium, high, xhigh, max")
	cmd.Flags().BoolVar(&fast, "fast", false, "shorthand for --reasoning fast")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "suppress informational output and usage, but show runtime errors; except with --type goal, exit successfully outside a Git repository and skip automatic Git hook installation and upgrades")
	cmd.Flags().BoolVar(&dirty, "dirty", false, "review uncommitted changes instead of a commit")
	cmd.Flags().BoolVar(&all, "all", false, "list low-severity and unlikely findings instead of folding them")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for review to complete and show result")
	cmd.Flags().StringVar(&branch, "branch", "", "review all changes since branch diverged from base (optionally specify branch name)")
	cmd.Flags().Lookup("branch").NoOptDefVal = "HEAD"
	cmd.Flags().StringVar(&baseBranch, "base", "", "base branch for --branch comparison (default: auto-detect)")
	cmd.Flags().StringVar(&since, "since", "", "review commits since this commit (exclusive, like git's .. range)")
	cmd.Flags().BoolVar(&local, "local", false, "run review locally without daemon (streams output to console)")
	cmd.Flags().StringVar(&reviewType, "type", "", "review type (security, design, lookahead, test-value, exhaustive, goal)")
	cmd.Flags().StringVar(&specFile, "spec", "", "Superpowers design spec for --type goal")
	cmd.Flags().StringVar(&planFile, "plan", "", "Superpowers implementation plan for --type goal")
	cmd.Flags().StringVar(&provider, "provider", "", "provider for pi agent (e.g. anthropic, openai)")
	cmd.Flags().StringVar(&minSeverity, "min-severity", "", "minimum severity threshold: critical, high, medium, low")
	cmd.Flags().StringVar(&panel, "panel", "", "review panel to fan out to (config panel name; 'none' forces single-agent)")
	cli.RegisterAgentCompletion(cmd)
	cli.RegisterReasoningCompletion(cmd)
	cli.RegisterReviewTypeCompletion(cmd)

	return cmd
}

// runLocalReview runs a review directly without the daemon
func runLocalReview(cmd *cobra.Command, repoPath string, gitRef, diffContent string, dirtyFiles []string, agentName, model, provider, reasoning, reviewType string, quiet bool, minSeverity string) error {
	ctx := cmd.Context()
	dirty := diffContent != "" || len(dirtyFiles) > 0
	if !dirty {
		frozen, err := git.FreezeRef(ctx, repoPath, gitRef)
		if err != nil {
			return fmt.Errorf("resolve %s: %w", gitRef, err)
		}
		gitRef = frozen
	}

	// Load config
	cfg, err := cli.LoadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	cfg = cfg.ForRepo(repoPath)
	agent.SetCodexSandboxDisabled(cfg.DisableCodexSandbox)
	repoCfg, err := config.LoadRepoConfig(repoPath)
	if err != nil {
		return fmt.Errorf("load repository config: %w", err)
	}
	settings, err := config.ResolveReviewSettings(reviewType, nil, dirty, repoCfg, cfg)
	if err != nil {
		return err
	}

	// Resolve and validate reasoning (matches daemon behavior)
	reasoning, err = config.ResolveReviewReasoningForTypeFromConfig(
		reasoning, repoCfg, cfg, reviewType,
	)
	if err != nil {
		return cli.InvalidValue(fmt.Errorf("invalid reasoning: %w", err))
	}

	// Resolve review min-severity
	resolvedMinSev, err := config.ResolveReviewMinSeverity(minSeverity, repoPath, cfg)
	if err != nil {
		return cli.InvalidValue(fmt.Errorf("invalid min-severity: %w", err))
	}

	// Map review_type to config workflow (matches daemon behavior)
	workflow := config.WorkflowForReviewType(reviewType)
	if err := config.ValidateRepoConfig(repoPath); err != nil {
		return fmt.Errorf("resolve workflow config: %w", err)
	}

	// Resolve agent/model preferences (matches daemon behavior).
	resolution, err := agent.ResolveWorkflowConfig(
		agentName, repoPath, cfg, workflow, reasoning,
	)
	if err != nil {
		return fmt.Errorf("resolve workflow config: %w", err)
	}

	// Get the agent (try backup before hardcoded chain)
	a, err := agent.GetPreferredOrBackupWithConfig(
		repoPath, resolution.PreferredAgent, cfg, resolution.BackupAgent,
	)
	if err != nil {
		return fmt.Errorf("get agent: %w", err)
	}

	// Configure agent with model and reasoning. ApplyModelForAgent
	// handles backup-vs-primary model resolution.
	a = a.WithReasoning(agent.ParseReasoningLevel(reasoning))
	a, model = cli.ApplyModelForAgent(
		a, resolution.PreferredAgent, resolution.BackupAgent,
		model, repoPath, cfg, workflow, reasoning,
	)
	a = cli.ApplyCodexReviewSettings(a, repoPath, cfg)

	// Configure provider for pi agent
	if provider != "" {
		if pa, ok := a.(*agent.PiAgent); ok {
			a = pa.WithProvider(provider)
		}
	}
	if err := agent.ValidateStructuredReviewSelection(reviewType, a); err != nil {
		return fmt.Errorf("invalid agent: %w", err)
	}

	// Use consistent output writer, respecting --quiet
	out := cmd.OutOrStdout()
	if quiet {
		out = io.Discard
	}

	if !quiet {
		fmt.Fprintf(out, "Running %s review (model: %s, reasoning: %s)...\n\n", a.Name(), cmp.Or(model, "agent default"), reasoning)
	}

	// Build prompt
	pb := prompt.NewBuilderWithConfig(nil, cfg).
		WithContext(ctx).
		ForRepo(repoPath, 0).
		WithRepoConfig(repoCfg, "").
		WithKataClient(kata.NewFromConfig(repoPath, cfg)).
		WithSessionContext().
		WithBinaryEvidence(settings.BinaryEvidence).
		WithStructuredOutput(true)
	contextCount := config.ResolveReviewContextCount(repoCfg, cfg)
	var reviewPrompt string
	var snapshotCleanup func()
	if dirty {
		// Dirty review
		dirtyResult, dirtyErr := pb.BuildDirtyWithSnapshotAndFiles(diffContent, dirtyFiles, contextCount, a.Name(), reviewType, resolvedMinSev)
		reviewPrompt = dirtyResult.Prompt
		snapshotCleanup = dirtyResult.Cleanup
		err = dirtyErr
	} else {
		excludes := config.ResolveExcludePatterns(ctx, repoPath, cfg, reviewType)
		// An agent shown an empty diff reports no issues, which reads as a
		// pass. Skip instead. A census failure leaves prompt building to
		// report the error.
		if census, censusErr := prompt.TakeReviewPathCensus(ctx, repoPath, gitRef, excludes); censusErr == nil {
			if empty := census.Reviewable(ctx, settings.BinaryEvidence); empty != nil {
				fmt.Fprintf(out, "Skipped: %s\n", empty)
				return nil
			}
		}
		result, buildErr := pb.BuildWithSnapshot(gitRef, contextCount, a.Name(), reviewType, resolvedMinSev, excludes)
		reviewPrompt = result.Prompt
		snapshotCleanup = result.Cleanup
		err = buildErr
	}
	if snapshotCleanup != nil {
		defer snapshotCleanup()
	}
	if err != nil {
		return fmt.Errorf("build prompt: %w", err)
	}

	a, toolCleanup, err := agent.PrepareReviewToolPolicy(a, settings.Tools, cfg)
	if err != nil {
		return fmt.Errorf("invalid agent: %w", err)
	}
	defer toolCleanup()

	result, err := reviewpkg.RunAgentReview(
		cmd.Context(), a, repoPath, gitRef, reviewPrompt, reviewType,
		resolvedMinSev, settings.Tools, out,
	)
	if err != nil {
		return fmt.Errorf("review failed: %w", err)
	}
	fmt.Fprintln(out, streamfmt.SanitizeBlock(result.Output))

	if !quiet {
		fmt.Fprintln(out) // Final newline
	}
	if !result.Passed() {
		return cli.SilentExit(cmd, 1)
	}
	return nil
}

// dirtyPanelReviewTypes reports whether the requested dirty review may run
// ordinary (non-security) and/or security reviewers. When a panel has an
// ordinary member, the filtered diff must be captured even if --type security
// was passed, because panel members use their own configured review_type.
func dirtyPanelReviewTypes(
	repoPath, requestedPanel, reviewType string, local bool, globalCfg *config.Config,
) (hasOrdinary, hasSecurity bool) {
	isSec := strings.EqualFold(strings.TrimSpace(reviewType), "security")
	if local || strings.EqualFold(strings.TrimSpace(requestedPanel), "none") {
		return !isSec, isSec
	}
	panelName := strings.TrimSpace(requestedPanel)
	repoCfg, repoErr := config.LoadRepoConfig(repoPath)
	if repoErr != nil {
		if panelName != "" {
			return true, true
		}
		return !isSec, isSec
	}
	if panelName == "" {
		if !config.IsGeneralReviewType(reviewType) {
			return !isSec, isSec
		}
		merged := config.MergeReviewConfigFromConfig(repoCfg, globalCfg)
		panelName = strings.TrimSpace(merged.DefaultPanel)
		if panelName == "" {
			return !isSec, isSec
		}
	}
	members, _, err := config.ResolveCIPanel(panelName, repoCfg, globalCfg)
	if err != nil {
		return true, true
	}
	for _, m := range members {
		if strings.EqualFold(strings.TrimSpace(m.ReviewType), "security") {
			hasSecurity = true
		} else {
			hasOrdinary = true
		}
	}
	if !hasOrdinary && !hasSecurity {
		return !isSec, isSec
	}
	return hasOrdinary, hasSecurity
}

// findChildGitRepos returns the names of immediate child directories that are git repos.
func findChildGitRepos(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var repos []string
	for _, e := range entries {
		if !e.IsDir() || e.Name()[0] == '.' {
			continue
		}
		gitDir := filepath.Join(dir, e.Name(), ".git")
		if _, err := os.Stat(gitDir); err == nil {
			repos = append(repos, e.Name())
		}
	}
	return repos
}
