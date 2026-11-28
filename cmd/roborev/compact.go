package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/telemetry"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func compactCmd() *cobra.Command {
	var (
		agentName   string
		model       string
		reasoning   string
		quiet       bool
		allBranches bool
		branch      string
		dryRun      bool
		limit       int
		wait        bool
		timeout     time.Duration
	)

	cmd := &cobra.Command{
		Use:   "compact",
		Short: "Verify and consolidate open review findings",
		Long: `Verify and consolidate open review findings.

Discovers all completed review jobs still open and asks an agent to check
each of their findings against the current codebase. Every original finding
gets one outcome: valid, fixed, false positive, duplicate of another finding,
or unresolved. The new compact review keeps every valid and unresolved finding
unchanged, so 'roborev fix' can still act on them, and its summary lists each
outcome with its reason.

A fixed or false-positive outcome needs a quote from the current code. When
that quote does not match, or the agent gives no clear decision, the finding
stays unresolved and actionable.

By default, compact runs in the background. Use --wait to block until complete.
Check progress with 'roborev status' or 'roborev tui'.

The compact review replaces its sources: they close in the same step that saves
it. Reviews without usable findings are skipped and stay open. If a source
changes or closes before then, the compact fails without replacing anything:
it closes no source and saves no result.

Examples:
  roborev compact                              # Enqueue consolidation (background)
  roborev compact --wait                       # Wait for completion
  roborev compact --branch main                # Compact jobs on main branch
  roborev compact --all-branches               # Compact jobs across all branches
  roborev compact --dry-run                    # Show what would be done
  roborev compact --limit 10                   # Process at most 10 jobs
  roborev compact --agent claude-code          # Use specific agent for verification
  roborev compact --reasoning thorough         # Use thorough reasoning level
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Validate flags
			if branch != "" && allBranches {
				return usageErr(cmd, fmt.Errorf("--branch and --all-branches are mutually exclusive"))
			}

			return runCompact(cmd, compactOptions{
				agentName:   agentName,
				model:       model,
				reasoning:   reasoning,
				quiet:       quiet,
				allBranches: allBranches,
				branch:      branch,
				dryRun:      dryRun,
				limit:       limit,
				wait:        wait,
				timeout:     timeout,
			})
		},
	}

	cmd.Flags().StringVar(&agentName, "agent", "", "agent to use for verification (defaults to fix agent from config)")
	cmd.Flags().StringVar(&model, "model", "", "model to use")
	cmd.Flags().StringVar(&reasoning, "reasoning", "", "reasoning level (fast/standard/medium/thorough/maximum)")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "suppress progress output")
	cmd.Flags().BoolVar(&allBranches, "all-branches", false, "include all branches")
	cmd.Flags().StringVar(&branch, "branch", "", "filter by branch (default: current branch)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show what would be done without executing")
	cmd.Flags().IntVar(&limit, "limit", 20, "maximum number of jobs to compact at once")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for consolidation to complete and show result")
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "timeout for --wait mode (e.g., 15m, 1h); 0 or negative values use the 10m default")

	return cmd
}

type compactOptions struct {
	agentName   string
	model       string
	reasoning   string
	quiet       bool
	allBranches bool
	branch      string
	dryRun      bool
	limit       int
	wait        bool
	timeout     time.Duration
}

type jobReview struct {
	jobID  int64
	job    *storage.ReviewJob
	review *storage.Review
}

// maxBatchFetch matches the server-side maxBatchSize for /api/jobs/batch.
const maxBatchFetch = 100

// fetchJobReviews fetches job and review data for all job IDs, chunking
// into batches of maxBatchFetch to respect the server-side limit.
// Returns successfully fetched entries and list of IDs that were processed.
func fetchJobReviews(ctx context.Context, jobIDs []int64, quiet bool, cmd *cobra.Command) ([]jobReview, []int64, error) {
	if !quiet {
		cmd.Printf("  Fetching %d job(s)... ", len(jobIDs))
	}

	// Fetch in chunks to stay within server batch limit
	allResults := make(map[int64]storage.JobWithReview)
	for i := 0; i < len(jobIDs); i += maxBatchFetch {
		end := min(i+maxBatchFetch, len(jobIDs))
		results, err := fetchJobBatch(ctx, jobIDs[i:end])
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(allResults, results)
	}

	var jobReviews []jobReview
	var successfulJobIDs []int64

	// Iterate in the original order to maintain deterministic output
	for _, jobID := range jobIDs {
		entry, ok := allResults[jobID]
		if !ok || entry.Review == nil {
			if !quiet {
				cmd.Printf("\n  Skipping job %d (no review found)", jobID)
			}
			continue
		}

		successfulJobIDs = append(successfulJobIDs, jobID)
		jobReviews = append(jobReviews, jobReview{
			jobID:  jobID,
			job:    &entry.Job,
			review: entry.Review,
		})
	}

	if !quiet {
		cmd.Printf("done (%d fetched)\n", len(jobReviews))
	}

	if len(jobReviews) == 0 {
		return nil, nil, fmt.Errorf("failed to fetch any review outputs")
	}

	return jobReviews, successfulJobIDs, nil
}

// fetchJobBatch fetches a single batch of job reviews from the daemon.
func fetchJobBatch(ctx context.Context, ids []int64) (map[int64]storage.JobWithReview, error) {
	reqBody, err := json.Marshal(map[string]any{
		"job_ids": ids,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal batch request: %w", err)
	}

	ep := getDaemonEndpoint()
	resp, err := ep.APIClient(30*time.Second).BatchJobsRaw(ctx, nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return nil, fmt.Errorf("batch fetch: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("batch fetch failed (%d): %s", resp.StatusCode, body)
	}

	var batchResp struct {
		Results map[int64]storage.JobWithReview `json:"results"`
	}
	if err := json.UnmarshalRead(resp.Body, &batchResp); err != nil {
		return nil, fmt.Errorf("decode batch response: %w", err)
	}
	return batchResp.Results, nil
}

// enqueueConsolidation creates and enqueues a consolidation job.
// Returns the job ID for tracking.
func enqueueConsolidation(ctx context.Context, cmd *cobra.Command, repoRoot string, jobReviews []jobReview, branchFilter string, opts compactOptions) (int64, error) {
	// Resolve agent/model/reasoning using "fix" workflow so compact
	// uses the same config as `roborev fix`.  Pass the resolved values
	// to the daemon so it doesn't re-resolve under the "review" workflow.
	cfg, err := loadClientConfig()
	if err != nil {
		return 0, fmt.Errorf("load config: %w", err)
	}
	reasoning, err := config.ResolveFixReasoning(opts.reasoning, repoRoot, cfg)
	if err != nil {
		return 0, fmt.Errorf("resolve reasoning: %w", err)
	}
	if err := config.ValidateRepoConfig(repoRoot); err != nil {
		return 0, fmt.Errorf("resolve agent/model: %w", err)
	}
	agentName := config.ResolveAgentForWorkflow(
		opts.agentName, repoRoot, cfg, "fix", reasoning,
	)
	manifest := buildCompactManifest(cmd, jobReviews, opts.quiet)
	if len(manifest.Sources) == 0 {
		return 0, fmt.Errorf("no source reviews could be compacted")
	}
	guidelines := prompt.LoadGuidelinesWithConfig(ctx, repoRoot, cfg)
	compactPrompt, err := review.BuildCompactPrompt(manifest, guidelines, branchFilter)
	if err != nil {
		return 0, fmt.Errorf("build compact prompt: %w", err)
	}
	// The daemon treats the sent model as explicit, so resolve it for the
	// selected agent: models paired with a different agent are skipped.
	model, err := resolveFixModel(agentName, opts.model, repoRoot, cfg, reasoning)
	if err != nil {
		return 0, fmt.Errorf("resolve agent/model: %w", err)
	}

	if !opts.quiet {
		cmd.Printf("\nRunning verification agent (%s) to check findings against current codebase...\n\n", agentName)
	}

	// Enqueue consolidated task job
	timestamp := time.Now().Format("20060102-150405")
	label := fmt.Sprintf("compact-%s-%s", branchFilter, timestamp)
	if branchFilter == "" {
		label = fmt.Sprintf("compact-all-%s", timestamp)
	}

	sourceIDs := make([]int64, 0, len(manifest.Sources))
	for _, source := range manifest.Sources {
		sourceIDs = append(sourceIDs, source.JobID)
	}
	outputPrefix := buildCompactOutputPrefix(len(sourceIDs), branchFilter, sourceIDs)

	// Use resolved values so daemon enqueues with the correct agent/model
	resolved := opts
	resolved.agentName = agentName
	resolved.model = model
	resolved.reasoning = reasoning
	job, err := enqueueCompactJob(ctx, repoRoot, compactPrompt, outputPrefix, label, branchFilter, resolved)
	if err != nil {
		return 0, fmt.Errorf("enqueue verification job: %w", err)
	}

	return job.ID, nil
}

// waitForConsolidation waits for a consolidation job to complete.
func waitForConsolidation(ctx context.Context, cmd *cobra.Command, jobID int64, opts compactOptions) error {
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var output io.Writer
	if !opts.quiet {
		output = cmd.OutOrStdout()
	}

	review, err := waitForJobCompletion(ctx, getDaemonEndpoint().BaseURL(), jobID, output)
	if err != nil {
		return fmt.Errorf("verification failed: %w", err)
	}

	if output != nil && review.Output != "" && review.Job != nil && review.Job.IsReadableReview() {
		reportCLIActionOutput(output, telemetry.EventReviewViewed)
	}

	return nil
}

// runCompact verifies and consolidates open review findings.
func runCompact(cmd *cobra.Command, opts compactOptions) error {
	// Setup
	if err := ensureDaemon(); err != nil {
		return err
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	roots, err := resolveCurrentRepoRoots(ctx)
	if err != nil {
		return err
	}

	branchFilter := resolveCurrentBranchFilter(
		ctx, roots.worktreeRoot, opts.branch, opts.allBranches,
	)
	explicitBranch := opts.branch != ""

	// When the branch was auto-resolved, skip the API-level branch
	// filter so jobs from merged branches are included.
	apiBranch := branchFilter
	if !explicitBranch {
		apiBranch = ""
	}

	// Query and limit jobs, excluding non-review types (compact, task)
	// to prevent recursive self-compaction loops
	allJobs, err := queryOpenJobs(ctx, roots.mainRepoRoot, apiBranch)
	if err != nil {
		return err
	}
	if !opts.allBranches {
		filterBranch := ""
		if explicitBranch {
			filterBranch = branchFilter
		}
		allJobs = filterReachableJobs(ctx,
			roots.worktreeRoot, filterBranch, allJobs,
		)
	}
	jobs := filterReviewJobs(allJobs)

	if len(jobs) == 0 {
		if !opts.quiet {
			cmd.Println("No open jobs found.")
			printOutsideRepoHint(ctx, cmd, roots)
		}
		return nil
	}

	// Apply limit
	if opts.limit > 0 && len(jobs) > opts.limit {
		if !opts.quiet {
			cmd.Printf("Found %d open jobs, limiting to %d (use --limit to adjust)\n\n",
				len(jobs), opts.limit)
		}
		jobs = jobs[:opts.limit]
	} else if !opts.quiet {
		branchMsg := ""
		if branchFilter != "" {
			branchMsg = fmt.Sprintf(" on branch %s", branchFilter)
		}
		cmd.Printf("Found %d open job(s)%s\n\n", len(jobs), branchMsg)
	}

	// Warn about very large limits
	if opts.limit > 50 && !opts.quiet {
		cmd.Printf("Warning: --limit=%d may create a very large prompt\n\n", opts.limit)
	}

	// Extract job IDs
	jobIDs := make([]int64, len(jobs))
	for i, j := range jobs {
		jobIDs[i] = j.ID
	}

	// Dry-run early exit
	if opts.dryRun {
		cmd.Println("Would verify and consolidate these reviews")
		cmd.Println("Would create 1 consolidated review job")
		cmd.Printf("Would close up to %d jobs (reviews without usable findings stay open)\n\n", len(jobIDs))
		cmd.Println("Run without --dry-run to execute.")
		return nil
	}

	// Fetch review outputs
	if !opts.quiet {
		cmd.Println("Fetching review outputs:")
	}

	jobReviews, _, err := fetchJobReviews(ctx, jobIDs, opts.quiet, cmd)
	if err != nil {
		return err
	}

	// Enqueue consolidation job
	consolidatedJobID, err := enqueueConsolidation(ctx, cmd, roots.worktreeRoot, jobReviews, branchFilter, opts)
	if err != nil {
		return err
	}

	if !opts.quiet {
		cmd.Printf("\nEnqueued consolidation job %d\n", consolidatedJobID)
	}

	// If --wait flag not set, return immediately (background mode)
	if !opts.wait {
		if !opts.quiet {
			cmd.Println("\nConsolidation running in background.")
			cmd.Println("\nCheck progress: roborev status")
			cmd.Println("View results:   roborev tui")
			cmd.Printf("Wait for job:   roborev compact --wait (or wait for job %d)\n", consolidatedJobID)
		}
		return nil
	}

	// Wait for completion
	if !opts.quiet {
		cmd.Println("\nWaiting for consolidation to complete...")
	}

	err = waitForConsolidation(ctx, cmd, consolidatedJobID, opts)
	if err != nil {
		return err
	}

	if !opts.quiet {
		cmd.Println("\nVerification complete!")
		cmd.Printf("\nConsolidated review created: job %d\n", consolidatedJobID)
	}

	// Note: the daemon closes the source jobs in the same transaction that
	// saves the compact review (see storage CompleteCompactJobResult).

	// Show next steps
	if !opts.quiet {
		cmd.Println("\nView with: roborev tui")
		cmd.Printf("Fix with: roborev fix %d\n", consolidatedJobID)
	}

	return nil
}

func buildCompactManifest(cmd *cobra.Command, reviews []jobReview, quiet bool) review.CompactManifest {
	manifest := review.CompactManifest{Version: 1}
	for _, jr := range reviews {
		var doc structuredreview.Document
		var err error
		if jr.review == nil || jr.review.UUID == nil || *jr.review.UUID == uuid.Nil() || jr.job == nil {
			err = fmt.Errorf("missing review identity")
		} else if len(jr.review.StructuredOutput) > 0 {
			var raw []byte
			raw, err = json.Marshal(jr.review.StructuredOutput)
			if err == nil {
				doc, err = structuredreview.Decode(raw)
			}
			if err == nil && doc.Legacy != nil {
				doc, err = structuredreview.ParseMarkdown(doc.Legacy.Markdown, structuredreview.ParseMarkdownOptions{})
			}
		} else {
			doc, err = structuredreview.ParseMarkdown(jr.review.Output, structuredreview.ParseMarkdownOptions{})
		}
		if err == nil && (doc.UnableToReview() || len(doc.Findings) == 0) {
			err = fmt.Errorf("no usable findings")
		}
		if err != nil {
			if !quiet {
				cmd.Printf("Skipping job %d: %v\n", jr.jobID, err)
			}
			continue
		}
		manifest.Sources = append(manifest.Sources, review.CompactSource{JobID: jr.jobID, ReviewUUID: *jr.review.UUID, GitRef: jr.job.GitRef, Label: fmt.Sprintf("job %d", jr.jobID), Findings: doc.Findings})
	}
	return manifest
}

func buildCompactOutputPrefix(jobCount int, branch string, jobIDs []int64) string {
	var sb strings.Builder
	sb.WriteString("## Compact Analysis\n\n")
	reviewWord := "review"
	if jobCount != 1 {
		reviewWord = "reviews"
	}
	fmt.Fprintf(&sb, "Verified and consolidated %d open %s", jobCount, reviewWord)
	if branch != "" {
		fmt.Fprintf(&sb, " from branch %s", branch)
	}
	sb.WriteString("\n\n")
	fmt.Fprintf(&sb, "Original jobs: %s\n\n", formatJobIDs(jobIDs))
	sb.WriteString("---\n\n")
	return sb.String()
}

func enqueueCompactJob(ctx context.Context, repoRoot, prompt, outputPrefix, label, branch string, opts compactOptions) (*storage.ReviewJob, error) {
	if branch == "" {
		branch = gitrepo.CurrentBranch(ctx, repoRoot)
	}

	reqBody, err := json.Marshal(daemon.EnqueueRequest{
		RepoPath:     repoRoot,
		GitRef:       label,
		Branch:       branch,
		Agent:        opts.agentName,
		Model:        opts.model,
		Reasoning:    opts.reasoning,
		CustomPrompt: prompt,
		OutputPrefix: outputPrefix,
		Agentic:      false,
		JobType:      "compact",
	})
	if err != nil {
		return nil, fmt.Errorf("marshal enqueue request: %w", err)
	}

	ep := getDaemonEndpoint()
	resp, err := ep.APIClient(10*time.Second).EnqueueJobRaw(ctx, nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return nil, fmt.Errorf("connect to daemon: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("enqueue failed: %s", body)
	}

	var job storage.ReviewJob
	if err := json.Unmarshal(body, &job); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}

	return &job, nil
}

// filterReviewJobs excludes non-review job types and goal reviews from the
// source list so compaction only reconciles code-review findings.
func filterReviewJobs(jobs []storage.ReviewJob) []storage.ReviewJob {
	filtered := make([]storage.ReviewJob, 0, len(jobs))
	for _, j := range jobs {
		switch j.JobType {
		case "compact", "task", storage.JobTypeGoalReview:
			continue
		default:
			filtered = append(filtered, j)
		}
	}
	return filtered
}

// extractJobIDs extracts job IDs from jobReview slice
func extractJobIDs(reviews []jobReview) []int64 {
	ids := make([]int64, len(reviews))
	for i, jr := range reviews {
		ids[i] = jr.jobID
	}
	return ids
}

// cancelJob cancels a job by ID via the daemon API
func cancelJob(serverAddr string, jobID int64) error {
	reqBody, err := json.Marshal(map[string]any{"job_id": jobID})
	if err != nil {
		return fmt.Errorf("marshal cancel request: %w", err)
	}
	resp, err := newDaemonAPI(serverAddr, getDaemonHTTPClientForURL(serverAddr, 10*time.Second)).CancelJobRaw(context.Background(), nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w: server error (%d)", daemon.ErrDaemonAccessDenied, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("cancel failed: %s", body)
	}

	return nil
}
