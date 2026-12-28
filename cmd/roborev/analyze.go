package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	gitcmd "go.kenn.io/kit/git/cmd"
	gitrepo "go.kenn.io/kit/git/repo"
	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/autofix"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/prompt/analyze"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/streamfmt"
	"go.kenn.io/roborev/internal/telemetry"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

// Maximum time to wait for an analysis job to complete
const analyzeJobTimeout = 30 * time.Minute

func analyzeCmd() *cobra.Command {
	var (
		agentName  string
		model      string
		reasoning  string
		wait       bool
		quiet      bool
		listTypes  bool
		showPrompt bool
		fix        bool
		fixAgent   string
		fixModel   string
		perFile    bool
		jsonOutput bool
		branch     string
		baseBranch string
	)

	cmd := &cobra.Command{
		Use:   "analyze <type> <files...>",
		Short: "Run built-in analysis on files",
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 0 {
				// Complete analysis type names
				var completions []string
				for _, t := range analyze.AllTypes {
					completions = append(completions, t.Name+"\t"+t.Description)
				}
				return completions, cobra.ShellCompDirectiveNoFileComp
			}
			// After the type, complete file paths
			return nil, cobra.ShellCompDirectiveDefault
		},
		Long: `Run a built-in analysis type on one or more files.

This command provides predefined analysis prompts for common code review
tasks like finding duplication, suggesting refactorings, or identifying
test fixture opportunities.

When the prompt exceeds the size limit (default 200 KB), roborev gives the
agent paths to the files you named. With --branch, the agent reads a prompt
file containing the selected commit's code.

The output is formatted for easy copy-paste into agent sessions, with
a header showing the analysis type and files analyzed.

Available analysis types:
  test-fixtures  Find test fixture and helper opportunities
  duplication    Find code duplication across files
  refactor       Suggest refactoring opportunities
  complexity     Analyze complexity and suggest simplifications
  api-design     Review API consistency and design patterns
  dead-code      Find unused exports and unreachable code
  architecture   Review architectural patterns and structure
  security       Find concrete security risks in existing code

Examples:
  roborev analyze test-fixtures "internal/storage/*_test.go"
  roborev analyze duplication "cmd/roborev/*.go"
  roborev analyze refactor --wait main.go utils.go
  roborev analyze complexity --agent gemini ./...
  roborev analyze architecture internal/storage/    # analyze a directory
  roborev analyze security ./...                    # security hardening pass
  roborev analyze --list

In a Git repository, quoted patterns skip files Git ignores; files your shell
expands from an unquoted pattern count as named and are always read.

Per-file mode (--per-file):
  Creates one analysis job per file instead of bundling all files together.
  Useful for parallel analysis or when total content would be too large.

  roborev analyze refactor --per-file "internal/storage/*.go"
  roborev analyze complexity --per-file --wait "*.go"

Branch mode (--branch):
  Analyzes files changed on the current branch since diverging from the base.
  Non-code files (.md, .yml, .json, .toml, etc.) are excluded automatically.
  To analyze a different branch, specify its name. With --fix, check it out first.

  roborev analyze refactor --branch                  # Current branch vs auto-detected base
  roborev analyze complexity --branch --per-file     # Per-file analysis of branch changes
  roborev analyze refactor --branch=feature-xyz      # Analyze a specific branch
  roborev analyze refactor --branch --base develop   # Compare against develop

Fix mode (--fix):
  Runs analysis, then invokes an agentic agent to apply the suggested changes.
  The analysis job stays open if the agent makes no changes, leaves changes
  uncommitted without making any commit, or roborev cannot queue a review of
  the fix commit. If the agent commits only part of a fix, the job still closes.

  roborev analyze refactor --fix ./...
  roborev analyze duplication --fix --fix-agent claude-code "*.go"

To fix an existing analysis job, use: roborev fix <job_id>
`,
		Args: func(cmd *cobra.Command, args []string) error {
			if listTypes {
				return cobra.NoArgs(cmd, args)
			}
			if showPrompt {
				if len(args) < 1 {
					return fmt.Errorf("--show-prompt requires an analysis type")
				}
				return cobra.MaximumNArgs(1)(cmd, args)
			}
			if branch != "" {
				if len(args) < 1 {
					return fmt.Errorf("--branch requires an analysis type")
				}
				if len(args) > 1 {
					return fmt.Errorf("cannot specify file patterns with --branch (to analyze a specific branch, use --branch=<name>)")
				}
				return nil
			}
			if cmd.Flags().Changed("base") {
				return fmt.Errorf("--base requires --branch and takes no files (to analyze a branch against a base, use roborev analyze <type> --branch --base <base>)")
			}
			if len(args) < 2 {
				return fmt.Errorf("requires analysis type and at least one file")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if listTypes {
				return listAnalysisTypes(cmd)
			}
			if showPrompt {
				return showAnalysisPrompt(cmd, args[0])
			}
			if jsonOutput && wait {
				return cli.UsageError(cmd, fmt.Errorf("--json cannot be combined with --wait"))
			}
			if jsonOutput && fix {
				return cli.UsageError(cmd, fmt.Errorf("--json cannot be combined with --fix"))
			}
			// A blank base is auto-detected, which can change what --fix edits.
			if err := cli.RejectBlank(cmd, "base"); err != nil && fix {
				return err
			}
			opts := analyzeOptions{
				agentName:  agentName,
				model:      model,
				reasoning:  reasoning,
				wait:       wait,
				quiet:      quiet,
				fix:        fix,
				fixAgent:   fixAgent,
				fixModel:   fixModel,
				perFile:    perFile,
				jsonOutput: jsonOutput,
				branch:     branch,
				baseBranch: baseBranch,
			}
			var filePatterns []string
			if len(args) > 1 {
				filePatterns = args[1:]
			}
			return runAnalysis(cmd, args[0], filePatterns, opts)
		},
	}

	cmd.Flags().StringVar(&agentName, "agent", "", "agent to use for analysis (default: from config)")
	cmd.Flags().StringVar(&model, "model", "", "model for analysis agent")
	cmd.Flags().StringVar(&reasoning, "reasoning", "", "reasoning level: legacy presets fast, standard, thorough, maximum; exact tiers low, medium, high, xhigh, max")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for job to complete and show result")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "suppress output (just enqueue)")
	cmd.Flags().BoolVar(&listTypes, "list", false, "list available analysis types")
	cmd.Flags().BoolVar(&showPrompt, "show-prompt", false, "show the prompt template for an analysis type")
	cmd.Flags().BoolVar(&fix, "fix", false, "after analysis, run an agentic agent to apply fixes")
	cmd.Flags().StringVar(&fixAgent, "fix-agent", "", "agent to use for fixes (default: same as --agent)")
	cmd.Flags().StringVar(&fixModel, "fix-model", "", "model for fix agent (default: same as --model)")
	cmd.Flags().BoolVar(&perFile, "per-file", false, "create one analysis job per file")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output job info as JSON without waiting (incompatible with --wait and --fix)")
	cmd.Flags().StringVar(&branch, "branch", "", "analyze files changed on branch (default: current branch, or specify name)")
	cmd.Flags().Lookup("branch").NoOptDefVal = "HEAD"
	cmd.Flags().StringVar(&baseBranch, "base", "", "base branch for --branch comparison (default: auto-detect)")
	cli.RegisterAgentCompletion(cmd)
	cli.RegisterReasoningCompletion(cmd)

	return cmd
}

type analyzeOptions struct {
	agentName         string
	model             string
	reasoning         string
	wait              bool
	quiet             bool
	fix               bool
	fixAgent          string
	fixModel          string
	perFile           bool
	jsonOutput        bool
	branch            string
	baseBranch        string
	analysisCommitSHA string
}

// AnalyzeResult is the JSON output format for analyze command
type AnalyzeResult struct {
	Jobs         []AnalyzeJobInfo `json:"jobs"`
	AnalysisType string           `json:"analysis_type"`
	Files        []string         `json:"files"`
}

// AnalyzeJobInfo contains job details for JSON output
type AnalyzeJobInfo struct {
	ID    int64  `json:"id"`
	Agent string `json:"agent"`
	File  string `json:"file,omitempty"` // Only set in per-file mode
}

func (result AnalyzeResult) writeJSON(cmd *cobra.Command) error {
	for i, path := range result.Files {
		result.Files[i] = strings.ToValidUTF8(path, "\uFFFD")
	}
	for i, job := range result.Jobs {
		result.Jobs[i].File = strings.ToValidUTF8(job.File, "\uFFFD")
	}
	enc := jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.AllowInvalidUTF8(true))
	return json.MarshalEncode(enc, result)
}

func listAnalysisTypes(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "Available analysis types:")
	fmt.Fprintln(out)
	for _, t := range analyze.AllTypes {
		fmt.Fprintf(out, "  %-14s %s\n", t.Name, t.Description)
	}
	return nil
}

func showAnalysisPrompt(cmd *cobra.Command, typeName string) error {
	analysisType := analyze.GetType(typeName)
	if analysisType == nil {
		return cli.ValidationError(cmd, fmt.Errorf("unknown analysis type %q (use --list to see available types)", typeName))
	}

	prompt, err := analysisType.GetPrompt()
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "# %s\n\n", analysisType.Name)
	fmt.Fprintf(out, "Description: %s\n\n", analysisType.Description)
	fmt.Fprintln(out, "## Prompt Template")
	fmt.Fprintln(out)
	fmt.Fprintln(out, prompt)
	return nil
}

func runAnalysis(cmd *cobra.Command, typeName string, filePatterns []string, opts analyzeOptions) error {
	ctx := cmd.Context()

	// Validate analysis type
	analysisType := analyze.GetType(typeName)
	if analysisType == nil {
		return cli.ValidationError(cmd, fmt.Errorf("unknown analysis type %q (use --list to see available types)", typeName))
	}

	// Get working directory and repo root
	workDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get working directory: %w", err)
	}
	workDir, err = pathresolve.EvalSymlinks(workDir)
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}

	repoRoot := workDir
	if root, err := gitrepo.Root(ctx, workDir); err == nil {
		repoRoot = root
	}

	var files map[string]string

	if opts.branch != "" {
		// Branch mode: discover changed files from git
		var branch string
		files, opts.analysisCommitSHA, branch, err = getBranchFiles(ctx, cmd, repoRoot, opts)
		if err == nil && opts.branch != "HEAD" {
			opts.branch = branch
		}
	} else {
		// File pattern mode
		files, err = expandAndReadFiles(ctx, workDir, repoRoot, filePatterns)
	}
	if err != nil {
		return err
	}

	if len(files) == 0 {
		return fmt.Errorf("no files matched the provided patterns")
	}

	// Ensure daemon is running
	if err := lifecycle.EnsureDaemon(); err != nil {
		return err
	}

	// Load config and resolve max prompt size once for all analysis modes
	cfg, _ := cli.LoadConfig()
	maxPromptSize := config.ResolveMaxPromptSize(repoRoot, cfg)

	ep := lifecycle.GetDaemonEndpoint()

	// Per-file mode: create one job per file
	if opts.perFile {
		return runPerFileAnalysis(ctx, cmd, ep, repoRoot, analysisType, files, opts, maxPromptSize)
	}

	// Standard mode: all files in one job
	return runSingleAnalysis(ctx, cmd, ep, repoRoot, analysisType, files, opts, maxPromptSize)
}

// runSingleAnalysis creates a single analysis job for all files
func runSingleAnalysis(ctx context.Context, cmd *cobra.Command, ep daemon.DaemonEndpoint, repoRoot string, analysisType *analyze.AnalysisType, files map[string]string, opts analyzeOptions, maxPromptSize int) error {
	if !opts.quiet && !opts.jsonOutput {
		cmd.Printf("Analyzing %d file(s) with %q analysis...\n", len(files), analysisType.Name)
	}

	// Build the full prompt with file contents
	fullPrompt, err := analysisType.BuildPrompt(files)
	if err != nil {
		return fmt.Errorf("build prompt: %w", err)
	}

	// Build relative file paths for output prefix
	relPaths := make([]string, 0, len(files))
	for name := range files {
		relPaths = append(relPaths, name)
	}
	outputPrefix := analyze.BuildOutputPrefix(analysisType.Name, relPaths)

	// Checkout paths may not match the selected branch.
	if opts.branch == "" && len(fullPrompt) > maxPromptSize {
		if !opts.quiet && !opts.jsonOutput {
			cmd.Printf("Files too large to embed (%dKB), using file paths...\n", len(fullPrompt)/1024)
		}
		absPaths := make([]string, 0, len(files))
		for name := range files {
			absPaths = append(absPaths, filepath.Join(repoRoot, name))
		}
		fullPrompt, err = analysisType.BuildPromptWithPaths(repoRoot, absPaths)
		if err != nil {
			return fmt.Errorf("build prompt with paths: %w", err)
		}
		opts.analysisCommitSHA = ""
	} else if opts.branch == "" {
		opts.analysisCommitSHA = analysisCommitSHAForFiles(ctx, repoRoot, files)
	}

	// Enqueue the job
	job, err := enqueueAnalysisJob(ctx, ep, repoRoot, fullPrompt, outputPrefix, analysisType.Name, normalizeAnalysisFiles(files), opts)
	if err != nil {
		return err
	}

	if job.Skip.Skipped {
		return reportEnqueueSkipped(cmd, opts.jsonOutput, opts.quiet, job.Skip)
	}

	// JSON output mode
	if opts.jsonOutput {
		sort.Strings(relPaths)
		result := AnalyzeResult{
			Jobs:         []AnalyzeJobInfo{{ID: job.ID, Agent: job.Agent}},
			AnalysisType: analysisType.Name,
			Files:        relPaths,
		}
		return result.writeJSON(cmd)
	}

	if !opts.quiet {
		cmd.Printf("Enqueued analysis job %d (agent: %s)\n", job.ID, job.Agent)
	}

	// Wait for the analysis before running the fix agent.
	if opts.fix {
		return runAnalyzeAndFix(cmd, ep, repoRoot, job.ID, analysisType, opts)
	}

	// If --wait, poll until job completes and show result
	if opts.wait {
		return waitForPromptJob(cmd, ep, job.ID, opts.quiet, promptPollInterval)
	}

	return nil
}

// runPerFileAnalysis creates one analysis job per file
func runPerFileAnalysis(ctx context.Context, cmd *cobra.Command, ep daemon.DaemonEndpoint, repoRoot string, analysisType *analyze.AnalysisType, files map[string]string, opts analyzeOptions, maxPromptSize int) error {
	// Sort files for deterministic order
	fileNames := make([]string, 0, len(files))
	for name := range files {
		fileNames = append(fileNames, name)
	}
	sort.Strings(fileNames)

	if !opts.quiet && !opts.jsonOutput {
		cmd.Printf("Creating %d analysis jobs (%q, one per file)...\n", len(files), analysisType.Name)
	}

	var jobInfos []AnalyzeJobInfo
	var commitContext analysisCommitContext
	commitContextReady := false

	for i, fileName := range fileNames {
		singleFile := map[string]string{fileName: files[fileName]}

		fullPrompt, err := analysisType.BuildPrompt(singleFile)
		if err != nil {
			return fmt.Errorf("build prompt for %s: %w", fileName, err)
		}

		// Build output prefix for this file
		outputPrefix := analyze.BuildOutputPrefix(analysisType.Name, []string{fileName})

		pathOnly := opts.branch == "" && len(fullPrompt) > maxPromptSize
		if pathOnly {
			if !opts.quiet && !opts.jsonOutput {
				cmd.Printf("  %s too large (%dKB), using file path...\n", fileName, len(fullPrompt)/1024)
			}
			filePath := filepath.Join(repoRoot, fileName)
			fullPrompt, err = analysisType.BuildPromptWithPaths(repoRoot, []string{filePath})
			if err != nil {
				return fmt.Errorf("build prompt with path for %s: %w", fileName, err)
			}
		}

		jobOpts := opts
		if opts.branch == "" && !pathOnly {
			if !commitContextReady {
				commitContext = analysisCommitContextForFiles(ctx, repoRoot)
				commitContextReady = true
			}
			jobOpts.analysisCommitSHA = commitContext.shaForFiles(ctx, repoRoot, singleFile)
		}
		if pathOnly {
			jobOpts.analysisCommitSHA = ""
		}
		job, err := enqueueAnalysisJob(ctx, ep, repoRoot, fullPrompt, outputPrefix, analysisType.Name, []string{normalizeAnalysisPath(fileName)}, jobOpts)
		if err != nil {
			return fmt.Errorf("enqueue job for %s: %w", fileName, err)
		}

		if job.Skip.Skipped {
			if len(jobInfos) == 0 {
				return reportEnqueueSkipped(cmd, opts.jsonOutput, opts.quiet, job.Skip)
			}
			if !opts.quiet {
				cmd.PrintErrln(job.Skip.Reason)
			}
			fileNames = fileNames[:i]
			break
		}

		jobInfos = append(jobInfos, AnalyzeJobInfo{ID: job.ID, Agent: job.Agent, File: fileName})

		if !opts.quiet && !opts.jsonOutput {
			cmd.Printf("  [%d/%d] Job %d: %s (agent: %s)\n", i+1, len(files), job.ID, fileName, job.Agent)
		}
	}

	// JSON output mode
	if opts.jsonOutput {
		result := AnalyzeResult{
			Jobs:         jobInfos,
			AnalysisType: analysisType.Name,
			Files:        fileNames,
		}
		return result.writeJSON(cmd)
	}

	if !opts.quiet {
		jobIDs := make([]int64, len(jobInfos))
		for i, info := range jobInfos {
			jobIDs[i] = info.ID
		}
		cmd.Printf("\nCreated %d jobs: %v\n", len(jobIDs), jobIDs)
		cmd.Println("Use 'roborev fix <job_id>' to apply fixes for individual jobs.")
	}

	// If --fix with per-file, run fixes sequentially
	if opts.fix {
		if !opts.quiet {
			cmd.Println("\nRunning fixes for each job...")
		}
		var errs []error
		for i, info := range jobInfos {
			if !opts.quiet {
				cmd.Printf("\n=== Fixing job %d (%d/%d) ===\n", info.ID, i+1, len(jobInfos))
			}
			if err := runAnalyzeAndFix(cmd, ep, repoRoot, info.ID, analysisType, opts); err != nil {
				errs = append(errs, fmt.Errorf("job %d (%s): %w", info.ID, info.File, err))
				if !opts.quiet {
					cmd.Printf("Warning: fix for job %d failed: %v\n", info.ID, err)
				}
			}
		}
		return errors.Join(errs...)
	}

	// If --wait with per-file, wait for all jobs
	if opts.wait {
		if !opts.quiet {
			cmd.Println("\nWaiting for all jobs to complete...")
		}
		var errs []error
		for i, info := range jobInfos {
			if !opts.quiet {
				cmd.Printf("\n=== Job %d (%d/%d) ===\n", info.ID, i+1, len(jobInfos))
			}
			if err := waitForPromptJob(cmd, ep, info.ID, opts.quiet, promptPollInterval); err != nil {
				errs = append(errs, fmt.Errorf("job %d: %w", info.ID, err))
				if !opts.quiet {
					cmd.Printf("Warning: job %d failed: %v\n", info.ID, err)
				}
			}
		}
		return errors.Join(errs...)
	}

	return nil
}

// enqueueAnalysisJob sends a job to the daemon
func enqueueAnalysisJob(ctx context.Context, ep daemon.DaemonEndpoint, repoRoot, prompt, outputPrefix, label string, files []string, opts analyzeOptions) (*session.EnqueueResult, error) {
	branch := gitrepo.CurrentBranch(ctx, repoRoot)
	if opts.branch != "" && opts.branch != "HEAD" {
		branch = strings.TrimPrefix(opts.branch, "refs/heads/")
	}

	reviewType := analyze.ReviewType(label)
	cfg, err := cli.LoadConfig()
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	resolved, err := config.ResolveAnalyzeConfig(
		opts.agentName, opts.model, opts.reasoning, repoRoot, cfg,
		label, analyze.Workflow(label), "",
	)
	if err != nil {
		return nil, fmt.Errorf("resolve analyze config: %w", err)
	}

	reqBody, err := session.EncodeEnqueueRequest(daemon.EnqueueRequest{
		RepoPath:          repoRoot,
		GitRef:            label, // Use analysis type name as the TUI label
		Branch:            branch,
		Agent:             resolved.Agent,
		Model:             opts.model,
		Reasoning:         resolved.Reasoning,
		ReviewType:        reviewType,
		CustomPrompt:      prompt,
		OutputPrefix:      outputPrefix,
		AnalysisType:      label,
		AnalysisFiles:     normalizeAnalysisFileList(files),
		AnalysisCommitSHA: opts.analysisCommitSHA,
	})
	if err != nil {
		return nil, err
	}

	resp, err := ep.APIClient(10*time.Second).EnqueueJobRaw(ctx, nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return nil, fmt.Errorf("failed to connect to daemon: %w", err)
	}
	return session.DecodeEnqueueResponse(resp)
}

// stateBeforeFix returns HEAD, which is empty before the first commit, and the
// dirty files.
func stateBeforeFix(ctx context.Context, repoRoot string) (string, map[string]string, error) {
	head, err := gitrepo.Resolve(ctx, repoRoot, "HEAD")
	if err != nil && !gitrepo.IsUnbornHead(ctx, repoRoot) {
		return "", nil, fmt.Errorf("resolve HEAD: %w", err)
	}
	files, err := git.SnapshotDirtyFiles(ctx, repoRoot)
	if err != nil {
		return "", nil, fmt.Errorf("snapshot before fix: %w", err)
	}
	return head, files, nil
}

// runAnalyzeAndFix waits for the analysis and runs the fix agent locally.
func runAnalyzeAndFix(cmd *cobra.Command, ep daemon.DaemonEndpoint, repoRoot string, jobID int64, analysisType *analyze.AnalysisType, opts analyzeOptions) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	var progress io.Writer
	if !opts.quiet {
		progress = cmd.OutOrStderr()
		cmd.Printf("Waiting for analysis to complete...")
	}

	// Wait for analysis job to complete (with timeout)
	waitCtx, cancel := context.WithTimeout(ctx, analyzeJobTimeout)
	defer cancel()

	review, err := waitForAnalysisJob(waitCtx, ep, jobID, progress)
	if err != nil {
		return fmt.Errorf("analysis failed: %w", err)
	}

	if !opts.quiet {
		cmd.Printf(" done!\n\n")
		fmt.Fprintln(cmd.OutOrStdout(), "Analysis result:")
		fmt.Fprintln(cmd.OutOrStdout(), strings.Repeat("-", 60))
		fmt.Fprintln(cmd.OutOrStdout(), streamfmt.SanitizeBlock(review.Output))
		fmt.Fprintln(cmd.OutOrStdout(), strings.Repeat("-", 60))
		fmt.Fprintln(cmd.OutOrStdout())
	}

	cfg, _ := cli.LoadConfig()
	metadata, err := config.ResolveFixCommitMetadata(repoRoot, cfg)
	if err != nil {
		return fmt.Errorf("resolve fix commit metadata: %w", err)
	}

	// Build the fix prompt
	fixPrompt := buildFixPromptWithMetadata(analysisType, review.Output, metadata)

	// Resolve fix agent (defaults to analysis agent)
	fixAgentName := opts.fixAgent
	if fixAgentName == "" {
		fixAgentName = opts.agentName
	}
	fixModel := opts.fixModel
	if fixModel == "" {
		fixModel = opts.model
	}

	headBefore, before, err := stateBeforeFix(ctx, repoRoot)
	if err != nil {
		return err
	}
	// Run the fix agent locally in agentic mode
	report, err := runFixAgent(cmd, repoRoot, fixAgentName, fixModel, opts.reasoning, fixPrompt, opts.quiet, true)
	if err != nil {
		return fmt.Errorf("fix agent failed: %w", err)
	}

	headAfter, err := gitrepo.Resolve(ctx, repoRoot, "HEAD")
	commitCreated := err == nil && headBefore != headAfter
	if config.ReportsNoChanges(report) {
		result := &autofix.Result{NoChanges: true, AgentOutput: report}
		if commitCreated {
			result.OtherCommit = headAfter
		}
		response := result.Response("`roborev analyze --fix`", "")
		if err := addJobResponse(ctx, ep.BaseURL(), jobID, "roborev-fix", response); err != nil && !opts.quiet {
			cmd.Printf("Warning: could not save fix report: %v\n", err)
		}
		if !opts.quiet {
			cmd.Println("\nNo changes were made by the fix agent.")
			if commitCreated {
				cmd.Println(autofix.OtherCommitMessage(headAfter))
			}
			cmd.Printf("Analysis job %d left open\n", jobID)
		}
		return nil
	}
	var after map[string]string
	var snapshotErr error
	// If no commit was created, check for uncommitted changes and retry with commit instructions
	if !commitCreated {
		after, snapshotErr = git.SnapshotDirtyFiles(ctx, repoRoot)
		if changed := autofix.ChangedFiles(before, after); snapshotErr == nil && len(changed) > 0 {
			if !opts.quiet {
				cmd.Println("\nNo commit was created. Re-running agent with commit instructions...")
				cmd.Println()
			}

			commitPrompt := buildCommitPromptWithMetadata(analysisType, metadata, autofix.FormatCommitScope(before, changed))
			if _, err := runFixAgent(cmd, repoRoot, fixAgentName, fixModel, opts.reasoning, commitPrompt, opts.quiet, false); err != nil {
				if !opts.quiet {
					cmd.Printf("\nWarning: commit agent failed: %v\n", err)
				}
			}

			// Check again if commit was created
			headFinal, err := gitrepo.Resolve(ctx, repoRoot, "HEAD")
			if err == nil && headFinal != headAfter {
				headAfter = headFinal
				commitCreated = true
			} else {
				after, snapshotErr = git.SnapshotDirtyFiles(ctx, repoRoot)
				if snapshotErr == nil && len(autofix.ChangedFiles(before, after)) > 0 {
					return fmt.Errorf("no fix commit was created; review the uncommitted changes (analysis job %d stays open)", jobID)
				}
			}
		}
	}

	var unchanged bool
	if !commitCreated && snapshotErr == nil {
		unchanged, snapshotErr = git.DirtyFilesUnchanged(ctx, repoRoot, before, after)
	}
	if snapshotErr != nil {
		return fmt.Errorf("snapshot after fix: %w (analysis job %d stays open)", snapshotErr, jobID)
	}
	if unchanged {
		if !opts.quiet {
			cmd.Println("\nNo changes were made by the fix agent.")
			cmd.Printf("Analysis job %d left open\n", jobID)
		}
		return nil
	}

	if !opts.quiet {
		if commitCreated {
			cmd.Println("\nChanges committed successfully.")
		} else if len(after) == 0 {
			cmd.Println("\nThe working tree is clean.")
		} else {
			cmd.Println("\nWarning: Changes were made but not committed. Please review and commit manually.")
		}
	}

	// Ensure the fix commit gets a review enqueued
	if commitCreated {
		if !opts.quiet {
			session.ReportActionOutput(cmd.OutOrStderr(), telemetry.EventFindingFixed)
		}
		if err := enqueueIfNeeded(ctx, ep.BaseURL(), repoRoot, headAfter); err != nil {
			cmd.Printf("Warning: could not enqueue review for fix commit %s: %v\nAnalysis job %d left open\n", gitrepo.ShortSHA(headAfter), err, jobID)
			response := (&autofix.Result{CommitCreated: true, NewCommitSHA: headAfter}).Response("`roborev analyze --fix`", "")
			if err := addJobResponse(ctx, ep.BaseURL(), jobID, "roborev-fix", response); err != nil && !opts.quiet {
				cmd.Printf("Warning: could not add comment: %v\n", err)
			}
			return nil
		}
	}

	// Close the analysis job
	if err := markJobClosed(ctx, ep.BaseURL(), jobID); err != nil {
		// Non-fatal - the fixes were applied, just couldn't update status
		if !opts.quiet {
			cmd.Printf("\nWarning: could not close job: %v\n", err)
		}
	} else if !opts.quiet {
		cmd.Printf("Analysis job %d closed\n", jobID)
	}

	return nil
}

// waitForAnalysisJob polls until the job completes and returns the review.
// The context controls the maximum wait time.
func waitForAnalysisJob(ctx context.Context, ep daemon.DaemonEndpoint, jobID int64, progress io.Writer) (*storage.Review, error) {
	api := session.NewDaemonReviewAPI(ep.BaseURL(), ep.HTTPClient(30*time.Second))
	var pause session.QueuePauseNotice

	for {
		// Check for cancellation/timeout
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for job: %w", ctx.Err())
		default:
		}

		job, err := api.GetJob(ctx, jobID)
		if err != nil {
			return nil, fmt.Errorf("check job status: %w", err)
		}
		switch job.Status {
		case storage.JobStatusQueued:
			if progress != nil {
				pause.Check(ctx, ep, progress)
			}
		case storage.JobStatusDone:
			return api.GetReview(ctx, jobID, "review")
		case storage.JobStatusFailed:
			return nil, fmt.Errorf("job failed: %s", job.Error)
		case storage.JobStatusCanceled:
			return nil, fmt.Errorf("job was canceled")
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for job: %w", ctx.Err())
		case <-time.After(lifecycle.PollStartInterval):
		}
	}
}

func buildFixPromptWithMetadata(
	analysisType *analyze.AnalysisType,
	analysisOutput string,
	metadata config.FixCommitMetadata,
) string {
	var sb strings.Builder
	sb.WriteString("# Fix Request\n\n")
	fmt.Fprintf(&sb, "An analysis of type **%s** was performed and produced the following findings:\n\n", analysisType.Name)
	sb.WriteString("## Analysis Findings\n\n")
	sb.WriteString(analysisOutput)
	sb.WriteString("\n\n## Restoration History\n\n")
	sb.WriteString(autofix.RestorationHistoryGuidance)
	sb.WriteString("\n\n## Instructions\n\n")
	sb.WriteString("Please apply the suggested changes from the analysis above. ")
	sb.WriteString("Make the necessary edits to address each finding. ")
	sb.WriteString("Focus on the highest priority items first.\n\n")
	sb.WriteString("After making changes:\n")
	sb.WriteString("1. Verify the code still compiles/passes linting\n")
	sb.WriteString("2. Run any relevant tests to ensure nothing is broken\n")
	sb.WriteString("3. Create a git commit with a descriptive message summarizing the changes\n")
	sb.WriteString(config.NoChangesInstruction)
	sb.WriteString(autofix.FormatCommitMetadataInstructions(metadata))
	return sb.String()
}

func buildCommitPromptWithMetadata(
	analysisType *analyze.AnalysisType,
	metadata config.FixCommitMetadata,
	scope string,
) string {
	var sb strings.Builder
	sb.WriteString("# Commit Request\n\n")
	sb.WriteString("There are uncommitted changes from a previous fix operation.\n\n")
	sb.WriteString(scope)
	sb.WriteString("## Instructions\n\n")
	sb.WriteString("1. Review the current uncommitted changes using `git status` and `git diff`\n")
	sb.WriteString("2. Stage the appropriate files\n")
	sb.WriteString("3. Create a git commit with a descriptive message\n\n")
	sb.WriteString("The commit message should:\n")
	fmt.Fprintf(&sb, "- Reference the '%s' analysis that prompted the changes\n", analysisType.Name)
	sb.WriteString("- Summarize what was changed and why\n")
	sb.WriteString("- Be concise but informative\n")
	sb.WriteString(autofix.FormatCommitMetadataInstructions(metadata))
	return sb.String()
}

// runFixAgent runs an agent locally in agentic mode to apply fixes
func runFixAgent(cmd *cobra.Command, repoPath, agentName, model, reasoning, prompt string, quiet, announce bool) (string, error) {
	a, err := resolveFixAgent(repoPath, fixOptions{agentName: agentName, model: model, reasoning: reasoning})
	if err != nil {
		return "", err
	}

	// Use stdout for streaming output, with stream formatting for TTY
	var out io.Writer
	var fmtr *streamfmt.Formatter
	if quiet {
		out = io.Discard
	} else {
		if announce {
			cmd.Printf("Running fix agent (%s) to apply changes...\n\n", a.Name())
		}
		fmtr = streamfmt.New(
			cmd.OutOrStdout(),
			streamfmt.WriterIsTerminal(cmd.OutOrStdout()),
			streamfmt.DecoderForAgent(a.Name()),
		)
		out = fmtr
	}

	// Use command context for cancellation support
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	report, err := a.Review(ctx, repoPath, "fix", prompt, out)
	if fmtr != nil {
		fmtr.Flush()
	}
	if err != nil {
		return "", err
	}

	if !quiet {
		fmt.Fprintln(cmd.OutOrStdout()) // Final newline
	}
	return report, nil
}

// markJobClosed closes a job via the API
func markJobClosed(ctx context.Context, serverAddr string, jobID int64) error {
	reqBody, _ := json.Marshal(map[string]any{
		"job_id": jobID,
		"closed": true,
	})

	_, err := withFixDaemonRetryContext(ctx, serverAddr, func(addr string) (struct{}, error) {
		resp, err := session.NewDaemonAPI(addr, lifecycle.GetDaemonHTTPClientForURL(addr, 30*time.Second)).CloseReviewRaw(ctx, nil, roborevclient.WithBody(reqBody))
		if err != nil {
			return struct{}{}, err
		}
		defer resp.Body.Close()
		return struct{}{}, session.CheckDaemonResponse(resp, "close job failed")
	})
	return err
}

// Resolve checkout aliases only when the spelling falls outside the root.
// Stop at the first prefix inside the checkout. Later links belong to
// the repository, and later directories may no longer exist for old jobs.
func analysisFileRel(root, path string) (string, error) {
	rel, err := filepath.Rel(root, path)
	if err == nil && filepath.IsLocal(rel) {
		return rel, nil
	}
	rootInfo, _ := os.Stat(root)
	prefix := filepath.VolumeName(path)
	rest := path[len(prefix):]
	for i := 1; i <= len(rest); i++ {
		if i < len(rest) && !os.IsPathSeparator(rest[i]) {
			continue
		}
		dir := prefix + rest[:i]
		info, statErr := os.Lstat(dir)
		if statErr != nil {
			break
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := pathresolve.EvalSymlinks(dir)
			if err != nil {
				break
			}
			if base, err := filepath.Rel(root, target); err == nil && filepath.IsLocal(base) {
				return analysisFileRel(root, filepath.Join(target, rest[min(i+1, len(rest)):]))
			}
		} else if os.SameFile(rootInfo, info) {
			return filepath.Clean(rest[min(i+1, len(rest)):]), nil
		}
	}
	return rel, err
}

// Shell-expanded paths can still contain glob characters like [id].
func matchPattern(ctx context.Context, workDir, pattern string, cache map[string]map[string]bool) ([]string, error) {
	if pattern == "" {
		return nil, fmt.Errorf("no files match pattern %q", pattern)
	}
	path := pattern
	if !filepath.IsAbs(pattern) {
		path = filepath.Join(workDir, pattern)
	}
	if _, err := os.Lstat(path); err == nil || errors.Is(err, fs.ErrPermission) {
		return []string{path}, nil
	}
	if !filepath.IsAbs(pattern) {
		path = filepath.Join(escapeGlob(workDir), pattern)
	}
	matches, err := filepath.Glob(path)
	if err != nil {
		return nil, fmt.Errorf("invalid pattern %q: %w", pattern, err)
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no files match pattern %q", pattern)
	}

	// Check every component from the first wildcard, including any
	// directory that could lead into an ignored checkout.
	depth := 1
	clean := filepath.ToSlash(filepath.Clean(pattern))
	if i := strings.IndexAny(clean, "*?["); i >= 0 {
		depth += strings.Count(clean[i:], "/")
	}
	allowed := matches[:0]
	for _, match := range matches {
		ok, err := globMatchAllowed(ctx, match, depth, cache)
		if err != nil {
			return nil, err
		}
		if ok {
			allowed = append(allowed, match)
		}
	}
	return allowed, nil
}

func globMatchAllowed(ctx context.Context, path string, depth int, cache map[string]map[string]bool) (bool, error) {
	parent := filepath.Dir(path)
	if depth > 1 {
		if ok, err := globMatchAllowed(ctx, parent, depth-1, cache); err != nil || !ok {
			return false, err
		}
	}
	info, err := os.Lstat(path)
	if isMissing(err) {
		return false, nil
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return false, err
	}
	children, ok := cache[parent]
	if !ok {
		names, err := analysisGitFiles(ctx, parent)
		if err != nil {
			return false, err
		}
		if names != nil {
			children = make(map[string]bool)
			for _, name := range names {
				children[strings.SplitAfterN(name, "/", 2)[0]] = true // folders keep the slash
			}
		}
		cache[parent] = children
	}
	return children == nil || children[info.Name()] || info.IsDir() && children[info.Name()+"/"], nil
}

// escapeGlob makes filepath.Glob treat every character of path literally.
func escapeGlob(path string) string {
	pairs := []string{"[", "[[]", "?", "[?]", "*", "[*]"}
	if runtime.GOOS != "windows" { // backslash is the separator on Windows
		pairs = append(pairs, `\`, `\\`)
	}
	return strings.NewReplacer(pairs...).Replace(path)
}

// expandAndReadFiles expands glob patterns and reads file contents.
// Returns a map of relative path -> content.
func expandAndReadFiles(ctx context.Context, workDir, repoRoot string, patterns []string) (map[string]string, error) {
	files := make(map[string]string)
	read := func(path string) error {
		name, err := analysisFileRel(repoRoot, path)
		if err != nil {
			name = path
		}
		if _, ok := files[name]; ok {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}
		files[name] = string(content)
		return nil
	}

	readSource := func(path string) error {
		if !isSourceFile(path) {
			return nil
		}
		return read(path)
	}
	cache := make(map[string]map[string]bool)
	for _, pattern := range patterns {
		recursive := pattern == "./..." || pattern == "..."
		matches := []string{repoRoot}
		if !recursive {
			var err error
			matches, err = matchPattern(ctx, workDir, pattern, cache)
			if err != nil {
				return nil, err
			}
		}
		for _, match := range matches {
			info, err := os.Stat(match)
			if err != nil {
				return nil, err
			}
			if info.IsDir() {
				err = readAnalysisDir(ctx, match, recursive, readSource)
			} else if info.Mode().IsRegular() {
				err = read(match)
			}
			if err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}

// analysisGitFiles returns nil outside Git.
func analysisGitFiles(ctx context.Context, dir string) ([]string, error) {
	runner := git.UserConfigRunner()
	dir = filepath.Clean(dir)
	runner.Env = append(runner.Env, "LC_ALL=C")
	out, err := runner.Output(ctx, dir, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	var gitErr *gitcmd.GitError
	if ctx.Err() == nil && errors.As(err, &gitErr) && strings.Contains(err.Error(), "not a git repository (or any") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return strings.Split(string(out), "\x00"), nil
}

// analysisDirFiles lists dir through Git, or its direct entries outside Git.
// A symlinked folder outside Git has none.
func analysisDirFiles(ctx context.Context, dir string) ([]string, error) {
	names, err := analysisGitFiles(ctx, dir)
	if err != nil || names != nil {
		return names, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, err
}

func readAnalysisDir(ctx context.Context, dir string, recursive bool, read func(string) error) error {
	dir = filepath.Clean(dir)
	names, err := analysisDirFiles(ctx, dir)
	if err != nil {
		return err
	}
	for _, name := range names {
		name = strings.TrimSuffix(name, "/")
		if name == "" || name == "." {
			continue
		}
		if recursive && inCommonDir(name) {
			continue
		}
		if err := readAnalysisEntry(ctx, dir, name, recursive, read); err != nil {
			return err
		}
	}
	return nil
}

func readAnalysisEntry(ctx context.Context, dir, name string, recursive bool, read func(string) error) error {
	linked, err := underSymlink(dir, name)
	if err != nil || linked {
		return err
	}
	path := filepath.Join(dir, filepath.FromSlash(name))
	info, err := os.Lstat(path)
	switch {
	case isMissing(err):
		return nil
	case err != nil:
		return err
	case info.IsDir():
		if recursive && isCommonDir(info.Name()) {
			return nil
		}
		return readAnalysisDir(ctx, path, recursive, read)
	case info.Mode().IsRegular():
		return read(path)
	}
	return nil
}

// underSymlink checks each directory in a Git entry before descending into it.
func underSymlink(dir, name string) (bool, error) {
	for i, c := range name {
		if c != '/' {
			continue
		}
		info, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(name[:i])))
		if isMissing(err) {
			continue
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return err == nil, err
		}
	}
	return false, nil
}

// isMissing also covers a listed path whose ancestor is now a regular file or a symlink loop.
func isMissing(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)
}

func isCommonDir(base string) bool {
	return strings.HasPrefix(base, ".") || base == "node_modules" || base == "vendor"
}

func inCommonDir(name string) bool {
	parts := strings.Split(name, "/")
	return slices.ContainsFunc(parts[:len(parts)-1], isCommonDir)
}

func normalizeAnalysisFiles(files map[string]string) []string {
	paths := make([]string, 0, len(files))
	for name := range files {
		paths = append(paths, name)
	}
	return normalizeAnalysisFileList(paths)
}

func normalizeAnalysisFileList(paths []string) []string {
	paths = append([]string(nil), paths...)
	for i := range paths {
		paths[i] = normalizeAnalysisPath(paths[i])
	}
	sort.Strings(paths)
	return paths
}

func normalizeAnalysisPath(path string) string {
	return filepath.ToSlash(path)
}

type analysisCommitContext struct {
	head  string
	dirty map[string]struct{}
}

func analysisCommitContextForFiles(ctx context.Context, repoRoot string) analysisCommitContext {
	head, err := gitrepo.Resolve(ctx, repoRoot, "HEAD")
	if err != nil {
		return analysisCommitContext{}
	}
	dirtyFiles, err := git.GetDirtyFilesChanged(repoRoot)
	if err != nil {
		return analysisCommitContext{}
	}
	dirty := make(map[string]struct{}, len(dirtyFiles))
	for _, name := range dirtyFiles {
		dirty[normalizeAnalysisPath(name)] = struct{}{}
	}
	return analysisCommitContext{head: head, dirty: dirty}
}

func (c analysisCommitContext) shaForFiles(ctx context.Context, repoRoot string, files map[string]string) string {
	if c.head == "" || len(files) == 0 {
		return ""
	}
	for name, content := range files {
		path := normalizeAnalysisPath(name)
		if _, ok := c.dirty[path]; ok {
			return ""
		}
		headContent, err := git.ReadFile(ctx, repoRoot, c.head, path)
		if err != nil || string(headContent) != content {
			return ""
		}
	}
	return c.head
}

func analysisCommitSHAForFiles(ctx context.Context, repoRoot string, files map[string]string) string {
	return analysisCommitContextForFiles(ctx, repoRoot).shaForFiles(ctx, repoRoot, files)
}

// getBranchFiles discovers files changed on a branch and reads their contents.
// When opts.branch is "HEAD", uses the current branch. Otherwise uses the named branch.
func getBranchFiles(ctx context.Context, cmd *cobra.Command, repoRoot string, opts analyzeOptions) (map[string]string, string, string, error) {
	// Determine which branch to analyze
	targetRef := "HEAD"
	branchLabel := gitrepo.CurrentBranch(ctx, repoRoot)
	var targetSHA string
	if opts.branch != "HEAD" {
		var err error
		targetRef, targetSHA, err = git.ResolveBranchTarget(ctx, repoRoot, opts.branch)
		if err != nil {
			return nil, "", "", fmt.Errorf("cannot resolve branch %q: %w", opts.branch, err)
		}
		name := strings.TrimPrefix(targetRef, "refs/heads/")
		if opts.fix && name != branchLabel {
			return nil, "", "", fmt.Errorf("not on branch %q (currently on %q) -- check out a local branch and pass its name to --branch", opts.branch, branchLabel)
		}
		branchLabel = name
	} else {
		targetSHA, _ = gitrepo.Resolve(ctx, repoRoot, targetRef)
	}

	// Determine base branch
	base := opts.baseBranch
	if base == "" {
		base = git.GetBranchBase(repoRoot, targetRef)
	}
	if base == "" {
		// Prefer the branch's upstream tracking ref only when it resolves to
		// a trunk-named branch (e.g., local main tracking upstream/main in a
		// fork). A branch tracking its own remote counterpart (feature
		// tracking origin/feature) is not trunk — using it would skip
		// already-pushed feature commits, contradicting "--branch analyzes
		// all commits since trunk".
		upstream, uerr := git.GetUpstream(repoRoot, targetRef)
		if missing, ok := errors.AsType[*git.UpstreamMissingError](uerr); ok {
			return nil, "", "", fmt.Errorf("%w (or pass --base <ref>)", missing)
		}
		if uerr != nil {
			return nil, "", "", fmt.Errorf("resolve upstream for %s: %w (pass --base <ref> to skip)", targetRef, uerr)
		}
		if upstream != "" && git.UpstreamIsTrunk(repoRoot, targetRef) {
			base = upstream
		}
	}
	if base == "" {
		var err error
		base, err = gitrepo.DefaultBranch(ctx, repoRoot)
		if err != nil {
			return nil, "", "", fmt.Errorf("cannot determine base branch: %w", err)
		}
	}

	// Validate not on base branch (only when analyzing current branch)
	if targetRef == "HEAD" {
		currentBranch := gitrepo.CurrentBranch(ctx, repoRoot)
		if git.IsOnBaseBranch(repoRoot, currentBranch, base) {
			return nil, "", "", fmt.Errorf("already on %s - switch to a feature branch first", currentBranch)
		}
	}

	// Get merge-base
	mergeBase, err := branchMergeBase(ctx, repoRoot, base, targetSHA)
	if err != nil {
		return nil, "", "", fmt.Errorf("cannot find merge-base with %s: %w", base, err)
	}

	// Validate has commits
	rangeRef := mergeBase + ".." + targetSHA
	commits, err := git.GetRangeCommitsCtx(ctx, repoRoot, rangeRef)
	if err != nil {
		return nil, "", "", fmt.Errorf("cannot get commits: %w", err)
	}
	if len(commits) == 0 {
		return nil, "", "", fmt.Errorf("no commits on branch since %s", base)
	}

	// Get changed files
	changedFiles, err := git.GetRangeFilesChangedCtx(ctx, repoRoot, rangeRef)
	if err != nil {
		return nil, "", "", fmt.Errorf("cannot get changed files: %w", err)
	}

	codeFiles, err := codeFilePaths(changedFiles)
	if err != nil {
		return nil, "", "", err
	}

	if len(codeFiles) == 0 {
		return nil, "", "", fmt.Errorf("no code files changed on branch (found %d non-code files)", len(changedFiles))
	}

	if !opts.quiet && !opts.jsonOutput {
		cmd.Printf("Branch %q: %d commits, %d code files changed since %s\n",
			branchLabel, len(commits), len(codeFiles), base)
	}

	// Read file contents from git (not working tree) for consistency with the commit range
	files := make(map[string]string, len(codeFiles))
	for _, f := range codeFiles {
		content, readErr := git.ReadFile(ctx, repoRoot, targetSHA, f)
		if readErr != nil {
			// A submodule points to a commit in another repository.
			if strings.Contains(readErr.Error(), "bad object") {
				continue
			}
			return nil, "", "", fmt.Errorf("read %s at %s: %w", f, targetRef, readErr)
		}
		files[f] = string(content)
	}

	return files, targetSHA, branchLabel, nil
}

// codeFilePaths filters paths to code files. It rejects a non-UTF-8 path
// because the enqueue request cannot carry it unchanged.
func codeFilePaths(paths []string) ([]string, error) {
	var codeFiles []string
	for _, f := range paths {
		if !analyze.IsCodeFile(f) {
			continue
		}
		if !utf8.ValidString(f) {
			return nil, fmt.Errorf("cannot analyze %q: path is not valid UTF-8", f)
		}
		codeFiles = append(codeFiles, f)
	}
	return codeFiles, nil
}

// isSourceFile returns true if the file looks like source code
func isSourceFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	sourceExts := map[string]bool{
		".go": true, ".py": true, ".js": true, ".mjs": true, ".cjs": true,
		".ts": true, ".tsx": true, ".jsx": true,
		".rs": true, ".c": true, ".h": true, ".cpp": true, ".hpp": true, ".cc": true,
		".java": true, ".kt": true, ".scala": true, ".rb": true, ".php": true,
		".swift": true, ".m": true, ".cs": true, ".fs": true, ".vb": true,
		".sh": true, ".bash": true, ".zsh": true, ".fish": true,
		".sql": true, ".graphql": true, ".proto": true,
		".yaml": true, ".yml": true, ".toml": true, ".json": true,
		".md": true, ".txt": true, ".html": true, ".css": true, ".scss": true,
	}
	return sourceExts[ext]
}
