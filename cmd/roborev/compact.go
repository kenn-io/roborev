package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/telemetry"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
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
		Args:  cobra.NoArgs,
		Short: "Verify and consolidate open review findings",
		Long: `Verify and consolidate open review findings.

Discovers all completed review jobs still open, including earlier compact
reviews, and asks an agent to check each of their findings against their
branch's code. Every original finding gets one outcome: valid, fixed, false
positive, duplicate of another finding, or unresolved. Each compact review
keeps every valid and unresolved finding, so 'roborev fix' can still act on
them, and its summary lists each outcome with its reason. The review's
check record keeps the complete text of every original finding. The findings
that 'roborev fix' reads are only the kept ones, but fix also reads the whole
summary, including reasons and the agent's commentary, which roborev does not
filter and which can repeat dismissed text.

A default run creates one compact job on the current branch, or on the branch
named by --branch. --all-branches creates one per source branch plus one for
reviews with no branch, and a detached HEAD creates a single branchless job. A
branchless compact belongs to the whole repository, so 'roborev fix' finds it
from any branch or detached HEAD. --limit counts reviews with usable findings
across all of these jobs.

Each branch's findings are checked against that branch's code. If you run compact
in a checkout of that branch, it uses the code there, including uncommitted
changes; otherwise it uses the branch's last commit. A branchless compact checks
the code in this checkout, including uncommitted changes. If a branch no longer
exists locally, its job fails naming the branch, and its reviews stay open.

A fixed or false-positive outcome needs a quote from that code. A matching quote
does not prove the conclusion. When the quote does not match, or the agent gives
no clear decision, the finding stays unresolved and actionable.

By default, compact runs in the background. Use --wait to wait for each job in
turn. Check progress with 'roborev status' or 'roborev tui'.

Each compact review replaces its sources: they close in the same step that saves
it. Reviews without usable findings are skipped and stay open. If a source's
content changes or it closes before then, the compact fails without replacing
anything: it closes no source and saves no result. Run compact again to recheck
earlier compact reviews. If you ran compact from a linked worktree and that
worktree is removed, or its path no longer holds a valid checkout, before the
job starts, the job fails: it closes no source and saves no result. Run compact
again from a valid checkout.

Examples:
  roborev compact                              # Enqueue consolidation (background)
  roborev compact --wait                       # Wait for completion
  roborev compact --branch main                # Compact jobs on main branch
  roborev compact --all-branches               # Compact jobs across all branches
  roborev compact --dry-run                    # Show what would be done
  roborev compact --limit 10                   # Compact at most 10 reviews
  roborev compact --agent claude-code          # Use specific agent for verification
  roborev compact --reasoning thorough         # Use thorough reasoning level
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Validate flags
			if branch != "" && allBranches {
				return cli.UsageError(cmd, fmt.Errorf("--branch and --all-branches are mutually exclusive"))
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
	cmd.Flags().BoolVar(&allBranches, "all-branches", false, "include all branches, with one compact job per source branch")
	cmd.Flags().StringVar(&branch, "branch", "", "filter by branch (default: current branch)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "count open reviews without fetching or compacting them")
	cmd.Flags().IntVar(&limit, "limit", 20, "maximum number of reviews with usable findings to compact, across all compact jobs")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for every enqueued compact job to complete, even after one fails, and show each result")
	cmd.Flags().DurationVar(&timeout, "timeout", 10*time.Minute, "how long --wait waits for each job (e.g., 15m, 1h); a job that takes longer keeps running in the background; 0 or negative values use the 10m default")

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
// Returns the successfully fetched entries.
func fetchJobReviews(ctx context.Context, jobIDs []int64, quiet bool, cmd *cobra.Command) ([]jobReview, error) {
	if !quiet {
		cmd.Printf("  Fetching %d job(s)... ", len(jobIDs))
	}

	// Fetch in chunks to stay within server batch limit
	allResults := make(map[int64]storage.JobWithReview)
	for i := 0; i < len(jobIDs); i += maxBatchFetch {
		end := min(i+maxBatchFetch, len(jobIDs))
		results, err := fetchJobBatch(ctx, jobIDs[i:end])
		if err != nil {
			return nil, err
		}
		maps.Copy(allResults, results)
	}

	var jobReviews []jobReview

	// Iterate in the original order to maintain deterministic output
	for _, jobID := range jobIDs {
		entry, ok := allResults[jobID]
		if !ok || entry.Review == nil {
			if !quiet {
				cmd.Printf("\n  Skipping job %d (no review found)", jobID)
			}
			continue
		}

		jobReviews = append(jobReviews, jobReview{
			jobID:  jobID,
			job:    &entry.Job,
			review: entry.Review,
		})
	}

	if !quiet {
		cmd.Printf("done (%d fetched)\n", len(jobReviews))
	}

	return jobReviews, nil
}

// fetchJobBatch fetches a single batch of job reviews from the daemon.
func fetchJobBatch(ctx context.Context, ids []int64) (map[int64]storage.JobWithReview, error) {
	reqBody, err := json.Marshal(map[string]any{
		"job_ids": ids,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal batch request: %w", err)
	}

	ep := lifecycle.GetDaemonEndpoint()
	resp, err := ep.APIClient(30*time.Second).BatchJobsRaw(ctx, nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return nil, fmt.Errorf("batch fetch: %w", err)
	}
	batchResp, err := session.DecodeDaemonResponse[struct {
		Results map[int64]storage.JobWithReview `json:"results"`
	}](resp, "batch fetch failed")
	return batchResp.Results, err
}

// enqueueConsolidation creates and enqueues a consolidation job.
// Returns the job ID for tracking.
func enqueueConsolidation(ctx context.Context, cmd *cobra.Command, repoRoot string, manifest review.CompactManifest, branchFilter string, opts compactOptions) (int64, error) {
	// Resolve agent/model/reasoning using "fix" workflow so compact
	// uses the same config as `roborev fix`.  Pass the resolved values
	// to the daemon so it doesn't re-resolve under the "review" workflow.
	cfg, err := cli.LoadConfig()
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
	guidelines := prompt.LoadGuidelinesWithConfig(ctx, repoRoot, cfg)
	compactPrompt, err := review.BuildCompactPrompt(manifest, guidelines)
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
		cmd.Printf("\nRunning verification agent (%s) to check findings against their branch's code...\n\n", agentName)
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

	ep := lifecycle.GetDaemonEndpoint()
	review, err := session.WaitForJobCompletion(ctx, ep.BaseURL(), jobID, output)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			if output != nil {
				fmt.Fprintln(output)
			}
			return fmt.Errorf("stopped waiting at the --timeout limit; the job was not canceled. To wait for its result, run: %s job wait --job %d", session.FollowupCommand(ep), jobID)
		}
		return fmt.Errorf("verification failed: %w", err)
	}

	if output != nil && review.Output != "" && review.Job != nil && review.Job.IsReadableReview() {
		session.ReportActionOutput(output, telemetry.EventReviewViewed)
	}

	return nil
}

// runCompact verifies and consolidates open review findings.
func runCompact(cmd *cobra.Command, opts compactOptions) error {
	// Setup
	if err := lifecycle.EnsureDaemon(); err != nil {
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

	// Query open review jobs, including previous compact results.
	allJobs, err := queryOpenJobMetadata(ctx, roots.mainRepoRoot, apiBranch, generated.ListJobsQuery{
		IncludeFindings: new(generated.ListJobsQueryIncludeFindingsTrue),
	})
	if err != nil {
		return err
	}
	if !opts.allBranches {
		filterBranch := ""
		if explicitBranch {
			filterBranch = branchFilter
		}
		allJobs = review.FilterReachableJobs(ctx,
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

	compactBranch := func(job *storage.ReviewJob) string {
		name := branchFilter
		if opts.allBranches {
			name = job.Branch
		}
		return strings.TrimPrefix(name, "refs/heads/")
	}
	if cfg, err := config.LoadRepoConfig(roots.worktreeRoot); err == nil && cfg != nil {
		jobs = slices.DeleteFunc(jobs, func(job storage.ReviewJob) bool {
			branch := compactBranch(&job)
			if branch == "" || !slices.Contains(cfg.ExcludedBranches, branch) {
				return false
			}
			if !opts.quiet {
				cmd.Printf("Skipping job %d: branch %q is excluded\n", job.ID, branch)
			}
			return true
		})
		if len(jobs) == 0 {
			return nil
		}
	}

	if opts.limit > 50 && !opts.quiet {
		cmd.Printf("Warning: --limit=%d may create a very large prompt\n\n", opts.limit)
	}
	jobIDs := make([]int64, len(jobs))
	for i, j := range jobs {
		jobIDs[i] = j.ID
	}
	if opts.dryRun {
		count := len(jobIDs)
		if opts.limit > 0 {
			count = min(count, opts.limit)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Would verify and consolidate up to %d open reviews\n", count)
		fmt.Fprintln(cmd.OutOrStdout(), "Reviews without usable findings would be skipped and stay open")
		fmt.Fprintln(cmd.OutOrStdout())
		fmt.Fprintln(cmd.OutOrStdout(), "Run without --dry-run to execute.")
		return nil
	}
	if !opts.quiet {
		cmd.Println("Fetching review outputs:")
	}
	var groups []compactGroup
	groupIndex := map[string]int{}
	count := 0
	for i := 0; i < len(jobIDs) && (opts.limit <= 0 || count < opts.limit); {
		batchSize := maxBatchFetch
		if opts.limit > 0 {
			batchSize = min(batchSize, opts.limit-count)
		}
		end := min(i+batchSize, len(jobIDs))
		reviews, err := fetchJobReviews(ctx, jobIDs[i:end], opts.quiet, cmd)
		if err != nil {
			return err
		}
		i = end
		for _, jr := range reviews {
			source, err := compactSourceFor(jr)
			if err != nil {
				if !opts.quiet {
					cmd.Printf("Skipping job %d: %v\n", jr.jobID, err)
				}
				continue
			}
			source.Comments, err = compactComments(ctx, jr)
			if err != nil {
				return fmt.Errorf("fetch comments for job %d: %w", jr.jobID, err)
			}
			lineage := compactBranch(jr.job)
			idx, ok := groupIndex[lineage]
			if !ok {
				idx = len(groups)
				groupIndex[lineage] = idx
				groups = append(groups, compactGroup{branch: lineage, manifest: review.CompactManifest{Version: 1}})
			}
			for i := range source.Findings {
				groups[idx].findings++
				source.Findings[i].ID = fmt.Sprintf("F%d", groups[idx].findings)
			}
			groups[idx].manifest.Sources = append(groups[idx].manifest.Sources, source)
			count++
			if opts.limit > 0 && count >= opts.limit {
				break
			}
		}
	}
	if count == 0 {
		return fmt.Errorf("no source reviews could be compacted")
	}
	if !opts.quiet {
		cmd.Printf("Found %d review(s) with usable findings for %d compact job(s)\n", count, len(groups))
	}
	ids, enqueueErr := enqueueCompactGroups(ctx, cmd, roots.worktreeRoot, groups, opts)
	return finishCompact(ctx, cmd, ids, enqueueErr, opts)
}

type compactGroup struct {
	branch   string
	manifest review.CompactManifest
	findings int
}

// enqueueCompactGroups submits groups in order and stops at the first
// failure, returning the IDs of the jobs the daemon already accepted.
func enqueueCompactGroups(ctx context.Context, cmd *cobra.Command, repoRoot string, groups []compactGroup, opts compactOptions) ([]int64, error) {
	var ids []int64
	for _, g := range groups {
		id, err := enqueueConsolidation(ctx, cmd, repoRoot, g.manifest, g.branch, opts)
		if err != nil {
			return ids, err
		}
		ids = append(ids, id)
		if !opts.quiet {
			cmd.Printf("\nEnqueued consolidation job %d\n", id)
		}
	}
	return ids, nil
}

// finishCompact reports accepted jobs after a partial enqueue and, when
// --wait was requested, observes every accepted job before returning.
func finishCompact(ctx context.Context, cmd *cobra.Command, ids []int64, enqueueErr error, opts compactOptions) error {
	if enqueueErr != nil && len(ids) > 0 {
		enqueueErr = fmt.Errorf("accepted compact jobs %s before enqueue failure: %w", formatJobIDs(ids), enqueueErr)
	}
	if enqueueErr != nil && (!opts.wait || len(ids) == 0) {
		return enqueueErr
	}
	if !opts.wait {
		if !opts.quiet {
			cmd.Println("\nConsolidation running in background.")
			cmd.Println("\nCheck progress: roborev status")
			cmd.Println("View results:   roborev tui")
		}
		return nil
	}
	err := errors.Join(enqueueErr, waitForCompactJobs(ctx, cmd, ids, opts))
	if err == nil && !opts.quiet {
		cmd.Println("\nVerification complete!")
		cmd.Println("\nView with: roborev tui")
	}
	return err
}

// waitForCompactJobs waits for every job even when an earlier one fails.
func waitForCompactJobs(ctx context.Context, cmd *cobra.Command, ids []int64, opts compactOptions) error {
	if !opts.quiet {
		cmd.Println("\nWaiting for each consolidation job to complete...")
	}
	var errs []error
	for _, id := range ids {
		if err := waitForConsolidation(ctx, cmd, id, opts); err != nil {
			errs = append(errs, fmt.Errorf("job %d: %w", id, err))
			continue
		}
		if !opts.quiet {
			cmd.Printf("\nConsolidated review created: job %d\n", id)
			cmd.Printf("Fix with: roborev fix %d\n", id)
		}
	}
	return errors.Join(errs...)
}

func decodeCompactSourceDocument(output storage.StructuredOutput) (structuredreview.Document, error) {
	raw, err := json.Marshal(output)
	if err != nil {
		return structuredreview.Document{}, err
	}
	doc, err := structuredreview.Decode(raw)
	if err == nil && doc.Legacy != nil {
		doc, err = structuredreview.ParseMarkdown(doc.Legacy.Markdown, structuredreview.ParseMarkdownOptions{})
	}
	return doc, err
}

func compactSourceFor(jr jobReview) (review.CompactSource, error) {
	if jr.review == nil || jr.review.UUID == nil || *jr.review.UUID == uuid.Nil() || jr.job == nil {
		return review.CompactSource{}, fmt.Errorf("missing review identity")
	}
	digest, err := storage.StructuredOutputDigest(jr.review.StructuredOutput)
	if err != nil || len(jr.review.StructuredOutput) == 0 {
		return review.CompactSource{}, fmt.Errorf("missing structured output")
	}
	doc, err := decodeCompactSourceDocument(jr.review.StructuredOutput)
	if err == nil && (doc.UnableToReview() || len(doc.Findings) == 0) {
		err = fmt.Errorf("no usable findings")
	}
	if err != nil {
		return review.CompactSource{}, err
	}
	source := review.CompactSource{JobID: jr.jobID, ReviewUUID: *jr.review.UUID, ContentDigest: digest, SourceLabels: doc.SourceLabels}
	for _, finding := range doc.Findings {
		source.Findings = append(source.Findings, review.CompactFinding{Finding: finding})
	}
	return source, nil
}

// compactComments returns the user's comments on a source review, which closes
// once it is compacted.
func compactComments(ctx context.Context, jr jobReview) ([]review.CompactComment, error) {
	api := lifecycle.GetDaemonEndpoint().APIClient(30 * time.Second)
	list := func(query generated.ListCommentsQuery, ok ...int) ([]storage.Response, error) {
		resp, err := api.ListCommentsRaw(ctx, &generated.ListCommentsRequestOptions{Query: &query})
		if err != nil {
			return nil, err
		}
		result, err := session.DecodeDaemonResponse[session.CommentsResponse](resp, "list comments failed", ok...)
		return result.Responses, err
	}
	responses, err := list(generated.ListCommentsQuery{JobID: &jr.jobID})
	if err != nil {
		return nil, err
	}
	// fetchComments ignores a failed commit lookup. Compact must not, because
	// it closes the source.
	var onCommit []storage.Response
	if commitID, sha := jr.job.LegacyCommentLookupTarget(); commitID > 0 {
		onCommit, err = list(generated.ListCommentsQuery{CommitID: &commitID})
	} else if sha != "" {
		// The daemon answers 404 for a commit it does not know.
		onCommit, err = list(generated.ListCommentsQuery{Sha: &sha}, http.StatusOK, http.StatusNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("comments on its commit: %w", err)
	}
	responses = storage.MergeResponses(responses, onCommit)
	_, comments, _ := prompt.SplitResponses(responses)
	var result []review.CompactComment
	for _, comment := range comments {
		result = append(result, review.CompactComment{Author: comment.Responder, Text: comment.Response})
	}
	return result, nil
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

	ep := lifecycle.GetDaemonEndpoint()
	resp, err := ep.APIClient(10*time.Second).EnqueueJobRaw(ctx, nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return nil, fmt.Errorf("connect to daemon: %w", err)
	}
	job, err := session.DecodeDaemonResponse[storage.ReviewJob](resp, "enqueue failed", http.StatusCreated)
	if err != nil {
		return nil, err
	}
	return &job, nil
}

// filterReviewJobs excludes non-review job types, goal reviews and CI reviews
// from the source list so compaction only reconciles code-review findings. A
// passed review stays: its verdict does not decide whether it has findings. A
// review whose finding counts are known to be zero has nothing to compact.
func filterReviewJobs(jobs []storage.ReviewJob) []storage.ReviewJob {
	return slices.DeleteFunc(slices.Clone(jobs), isNonCompactSourceJob)
}

func isNonCompactSourceJob(job storage.ReviewJob) bool {
	switch job.JobType {
	case storage.JobTypeTask, storage.JobTypeGoalReview, storage.JobTypeInsights, storage.JobTypeFix, storage.JobTypeClassify:
		return true
	}
	return job.IsCIReview() || (job.FindingCounts != nil && *job.FindingCounts == storage.FindingCounts{})
}

// cancelJob cancels a job by ID via the daemon API
func cancelJob(serverAddr string, jobID int64) error {
	reqBody, err := json.Marshal(map[string]any{"job_id": jobID})
	if err != nil {
		return fmt.Errorf("marshal cancel request: %w", err)
	}
	resp, err := session.NewDaemonAPI(serverAddr, lifecycle.GetDaemonHTTPClientForURL(serverAddr, 10*time.Second)).CancelJobRaw(context.Background(), nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}
	defer resp.Body.Close()
	return session.CheckDaemonResponse(resp, "cancel failed")
}
