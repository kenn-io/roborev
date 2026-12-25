package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/streamfmt"
	"go.kenn.io/roborev/internal/telemetry"
	"go.kenn.io/roborev/internal/tokens"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

type cliHint struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Next    string `json:"next,omitempty"`
}

// openReviewHint suggests the next step for an open failed review. A
// panel member's findings are closed through its run's synthesis parent, so
// for a member the hint targets synthesis, and is omitted unless that parent
// is an open failed review.
func openReviewHint(review storage.Review, synthesis *storage.ReviewJob, command string) *cliHint {
	if review.Job == nil || !review.Job.IsReadableReview() || review.Verdict() != storage.VerdictFail {
		return nil
	}
	if review.Job.PanelRole != storage.PanelRoleMember {
		if review.Closed {
			return nil
		}
		if review.IncompletePanel() {
			return rerunPanelHint(review.JobID, command)
		}
		return closeReviewHint(review.JobID,
			fmt.Sprintf("review %d is open. After its findings are fixed or answered, record what changed and close it", review.JobID),
			command)
	}
	if synthesis == nil || synthesis.Closed == nil || *synthesis.Closed ||
		synthesis.Verdict == nil || *synthesis.Verdict != string(storage.VerdictFail) {
		return nil
	}
	if synthesis.IncompletePanel() {
		return rerunPanelHint(synthesis.ID, command)
	}
	return closeReviewHint(synthesis.ID,
		fmt.Sprintf("review %d is a panel member; its combined review %d is open and can hold findings from other reviewers. Read review %d, and after all its findings are fixed or answered, record what changed and close it", review.JobID, synthesis.ID, synthesis.ID),
		command)
}

func rerunPanelHint(id int64, command string) *cliHint {
	return &cliHint{Code: "review_open", Message: fmt.Sprintf("panel %d has no findings to fix", id), Next: fmt.Sprintf("press r on it in %s tui, then close the old panel after the rerun with %s close %d", command, command, id)}
}

func closeReviewHint(jobID int64, message, command string) *cliHint {
	next := fmt.Sprintf("%s job comment --job %d -m \"<what changed>\" && %s job close %d", command, jobID, command, jobID)
	if runtime.GOOS == "windows" {
		next = fmt.Sprintf("%s job comment --job %d -m \"<what changed>\"; if ($LASTEXITCODE -eq 0) { %s job close %d }", command, jobID, command, jobID)
	}
	return &cliHint{Code: "review_open", Message: message, Next: next}
}

// showPanelMember is one reviewer in the additive show --json panel block.
type showPanelMember struct {
	JobID      int64  `json:"job_id"`
	Name       string `json:"name"`
	Agent      string `json:"agent"`
	ReviewType string `json:"review_type"`
	Status     string `json:"status"`
	Verdict    string `json:"verdict,omitempty"`
	NonVoting  bool   `json:"non_voting,omitempty"`
}

// showPanelBlock is the additive "panel" object on show --json for a panel
// review, either the synthesis parent or a member: the run handle, its
// synthesis parent, and its member reviewers.
type showPanelBlock struct {
	RunUUID        uuid.UUID         `json:"run_uuid"`
	Name           string            `json:"name"`
	SynthesisJobID int64             `json:"synthesis_job_id"`
	Members        []showPanelMember `json:"members"`
}

// buildShowPanelBlock maps a run's member jobs to the panel block. Members are
// assumed already ordered by panel_member_index.
func buildShowPanelBlock(synthesisJobID int64, runUUID uuid.UUID, name string, members []storage.ReviewJob) showPanelBlock {
	block := showPanelBlock{RunUUID: runUUID, Name: name, SynthesisJobID: synthesisJobID}
	for _, m := range members {
		member := showPanelMember{
			JobID:      m.ID,
			Name:       m.PanelMemberName,
			Agent:      m.Agent,
			ReviewType: m.ReviewType,
			Status:     string(m.Status),
			NonVoting:  m.NonVoting,
		}
		if m.Verdict != nil {
			member.Verdict = *m.Verdict
		}
		block.Members = append(block.Members, member)
	}
	return block
}

// formatReviewersSummary renders a one-line panel header for human output,
// e.g. "3 reviewers: bug P, security F, design -" ('-' = no verdict yet).
func formatReviewersSummary(members []storage.ReviewJob) string {
	parts := make([]string, len(members))
	for i, m := range members {
		verdict := "-"
		if m.Verdict != nil && *m.Verdict != "" {
			verdict = *m.Verdict
		}
		name := m.PanelMemberName
		if name == "" {
			name = m.Agent
		}
		if m.NonVoting {
			name += " (non-voting)"
		}
		parts[i] = fmt.Sprintf("%s %s", name, verdict)
	}
	return fmt.Sprintf("%d reviewers: %s", len(members), strings.Join(parts, ", "))
}

func showCmd() *cobra.Command {
	var forceJobID bool
	var showPrompt, all bool
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "show [job_id|sha]",
		Short: "Show review for a commit or job",
		Long: `Show review output for a commit or job.

The argument can be either a job ID (numeric) or a commit SHA.
Job IDs are displayed in review notifications and the TUI.

In a git repo, the argument is first tried as a git ref. A positive numeric
argument is tried as a job ID if the ref cannot be resolved or has no review.
When the ref has no review, a note on stderr reports the retry. With --json, a
failed command leaves out the note so stderr holds only the JSON error.
Use --job to force job ID.

Examples:
  roborev show              # Show review for HEAD
  roborev show abc123       # Show review for commit
  roborev show 42           # Git ref first, then job ID if no review
  roborev show --job 42     # Force as job ID even if "42" is a valid ref
  roborev show --prompt 42  # Show the prompt sent to the agent`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			ep := getDaemonEndpoint()
			if forceJobID {
				if len(args) == 0 {
					return usageErr(cmd, fmt.Errorf("--job requires a job ID argument"))
				}
				id, err := strconv.ParseInt(args[0], 10, 64)
				if err != nil || id <= 0 {
					if ep.IsRemote() {
						return validationErr(cmd, fmt.Errorf("remote show requires a positive numeric job ID"))
					}
					return validationErr(cmd, fmt.Errorf("invalid job ID: %s", args[0]))
				}
			}
			if len(args) == 0 && !ep.IsRemote() {
				if _, err := gitrepo.Root(ctx, "."); err != nil {
					return withHint(invalidValue(fmt.Errorf("not in a git repository; use a job ID instead (e.g., roborev show 42)")),
						"change into a git repository, or use a job ID: roborev show --job 42")
				}
			}
			if ep.IsRemote() {
				if !forceJobID || len(args) != 1 {
					return usageErr(cmd, fmt.Errorf("remote show requires --job with a numeric job ID"))
				}
				id, err := strconv.ParseInt(args[0], 10, 64)
				if err != nil || id <= 0 {
					return usageErr(cmd, fmt.Errorf("remote show requires a positive numeric job ID"))
				}
			}
			// Ensure daemon is running (and restart if version mismatch).
			if err := ensureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}
			ep = getDaemonEndpoint()
			addr := ep.BaseURL()
			client := ep.HTTPClient(5 * time.Second)

			query := url.Values{}
			var displayRef string
			// jobIDForPromptFallback carries the numeric job ID when the
			// lookup is keyed by job ID, so a 404 from /api/review (no
			// review row yet) can fall back to the job's stored prompt for
			// jobs without reviews. -1 means "not applicable" (SHA lookups).
			jobIDForPromptFallback := int64(-1)
			// skippedCommitSHA carries the commit of a SHA lookup, so a 404
			// can report that the commit's latest review job was skipped.
			var skippedCommitSHA string
			var numericRefJobID int64
			var numericRefArg string

			if len(args) == 0 {
				if forceJobID {
					return usageErr(cmd, fmt.Errorf("--job requires a job ID argument"))
				}
				// Default to HEAD
				sha := "HEAD"
				root, rootErr := gitrepo.Root(ctx, ".")
				if rootErr != nil {
					return fmt.Errorf("not in a git repository; use a job ID instead (e.g., roborev show 42)")
				}
				if resolved, err := git.ResolveCommitCtx(ctx, root, sha); err == nil {
					sha = resolved
				}
				query.Set("sha", sha)
				displayRef = gitrepo.ShortSHA(sha)
				skippedCommitSHA = sha
			} else {
				arg := args[0]
				var isJobID bool
				var resolvedSHA string

				if forceJobID {
					isJobID = true
				} else {
					// Try to resolve as SHA first (handles numeric SHAs like "123456")
					if root, err := gitrepo.Root(ctx, "."); err == nil {
						if resolved, err := git.ResolveCommitCtx(ctx, root, arg); err == nil {
							resolvedSHA = resolved
						}
					}
					// If not resolvable as SHA and is numeric, treat as job ID
					if resolvedSHA == "" {
						if _, err := strconv.ParseInt(arg, 10, 64); err == nil {
							isJobID = true
						}
					}
				}

				if isJobID {
					query.Set("job_id", arg)
					displayRef = "job " + arg
					if id, perr := strconv.ParseInt(arg, 10, 64); perr == nil {
						jobIDForPromptFallback = id
					}
				} else {
					sha := arg
					if resolvedSHA != "" {
						sha = resolvedSHA
					}
					query.Set("sha", sha)
					displayRef = gitrepo.ShortSHA(sha)
					skippedCommitSHA = sha
					if id, err := strconv.ParseInt(arg, 10, 64); resolvedSHA != "" && err == nil && id > 0 {
						numericRefJobID = id
						numericRefArg = arg
					}
				}
			}

			if query.Has("sha") {
				query.Set("range_fallback", "true")
			}
			if query.Has("sha") && !ep.IsRemote() {
				root, err := gitrepo.MainRoot(ctx, ".")
				if err != nil {
					root, _ = gitrepo.Root(ctx, ".")
				}
				if root != "" {
					query.Set("repo", root)
				}
			}
			resp, err := newDaemonAPI(addr, client).GetReviewRaw(ctx, nil, roborevclient.WithQuery(query))
			if err != nil {
				return fmt.Errorf("failed to connect to daemon (is it running?)")
			}
			if resp.StatusCode == http.StatusNotFound && numericRefJobID > 0 {
				resp.Body.Close()
				// Say which lookup missed, so a reader of the job review (or of
				// the job error below) knows the commit was tried first.
				// Under --json the note is held back, so a failure leaves the
				// JSON error alone on stderr.
				fmt.Fprintf(cliWarningWriter(cmd.ErrOrStderr()), "note: no review found for commit %s; trying job %s\n", displayRef, numericRefArg)
				query.Del("sha")
				query.Del("range_fallback")
				query.Del("repo")
				query.Set("job_id", numericRefArg)
				displayRef = "job " + numericRefArg
				jobIDForPromptFallback = numericRefJobID
				resp, err = newDaemonAPI(addr, client).GetReviewRaw(ctx, nil, roborevclient.WithQuery(query))
				if err != nil {
					return fmt.Errorf("failed to connect to daemon while looking up %s", displayRef)
				}
			}
			defer resp.Body.Close()

			command := followupCommand(ep)

			var review storage.Review
			skipped := false
			if resp.StatusCode == http.StatusNotFound {
				if jobIDForPromptFallback < 0 {
					// A commit whose latest review job was skipped has no
					// review row because no agent ran. Report the skip.
					if showPrompt || skippedCommitSHA == "" || !fetchSkippedCommitReview(ctx, skippedCommitSHA, &review) {
						return fmt.Errorf("no review found for %s", displayRef)
					}
					skipped = true
				} else {
					job, err := newDaemonReviewAPI(addr, client).getJob(ctx, jobIDForPromptFallback)
					switch {
					case errors.Is(err, ErrJobNotFound):
						return fmt.Errorf("job %d not found", jobIDForPromptFallback)
					case err != nil:
						return fmt.Errorf("no review found for %s (job lookup failed: %w)", displayRef, err)
					case showPrompt && jobHasStoredPrompt(job):
						// Active, failed, and canceled jobs can have stored
						// prompts without a review row.
						review = storage.Review{JobID: job.ID, Agent: job.Agent, Prompt: job.Prompt, Job: job}
					case !showPrompt && job.Status == storage.JobStatusSkipped:
						// A skipped job has no review because no agent ran.
						// Report the skip rather than a missing review.
						review = storage.Review{JobID: job.ID, Agent: job.Agent, Job: job}
						skipped = true
					default:
						return jobWithoutReviewError(job, command)
					}
				}
			} else if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				return fmt.Errorf("daemon returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
			} else if err := json.UnmarshalRead(resp.Body, &review); err != nil {
				return fmt.Errorf("failed to parse response: %w", err)
			}

			// A panel review, parent or member, shows its run. A member's
			// hint also needs the run's synthesis parent.
			var panelMembers []storage.ReviewJob
			var panelSynthesis *storage.ReviewJob
			if review.Job != nil && review.Job.PanelRunUUID != nil &&
				(review.Job.IsSynthesisJob() || review.Job.PanelRole == storage.PanelRoleMember) {
				if members, synthesis, err := fetchPanelRun(ctx, client, addr, *review.Job.PanelRunUUID); err == nil {
					panelMembers, panelSynthesis = members, synthesis
				}
				if review.Job.IsSynthesisJob() {
					panelSynthesis = review.Job
				}
			}

			var hint *cliHint
			// Remote history is read-only, so it cannot run the suggested writes.
			if !showPrompt && !ep.IsRemote() {
				hint = openReviewHint(review, panelSynthesis, command)
			}

			var allComments []storage.Response
			if ep.IsRemote() {
				// Remote job comments already include eligible legacy comments.
				allComments, err = getCommentsForJob(review.JobID)
				if err != nil {
					return err
				}
			}

			if jsonOutput {
				// Include comments so tools/skills can see developer feedback.
				type reviewWithComments struct {
					storage.Review
					Comments []storage.Response `json:"comments,omitempty"`
					Panel    *showPanelBlock    `json:"panel,omitempty"`
					Hints    []cliHint          `json:"hints,omitempty"`
				}
				out := reviewWithComments{Review: review, Comments: allComments}
				if hint != nil {
					out.Hints = []cliHint{*hint}
				}
				if !ep.IsRemote() {
					out.Comments = fetchShowComments(client, addr, review)
				}
				if len(panelMembers) > 0 && panelSynthesis != nil {
					block := buildShowPanelBlock(panelSynthesis.ID, *review.Job.PanelRunUUID, panelSynthesis.PanelName, panelMembers)
					out.Panel = &block
				}
				enc := jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.WithIndent("  "))
				if err := json.MarshalEncode(enc, &out); err != nil {
					return err
				}
				if !showPrompt && review.Job != nil && review.Job.IsReadableReview() {
					reportCLIActionOutput(cmd.OutOrStdout(), telemetry.EventReviewViewed)
				}
				return nil
			}

			if skipped {
				fmt.Printf("Job %d was skipped: %s\n", review.JobID, review.Job.SkipReason)
				if line := reviewedRangeLine(review.Job); line != "" {
					fmt.Println(line)
				}
				return nil
			}

			// Avoid redundant "job X (job X, ...)" output
			if strings.HasPrefix(displayRef, "job ") {
				fmt.Printf("Review for %s (by %s)\n", displayRef, review.Agent)
			} else {
				fmt.Printf("Review for %s (job %d, by %s)\n", displayRef, review.JobID, review.Agent)
			}
			if line := reviewedRangeLine(review.Job); line != "" {
				fmt.Println(line)
			}
			if review.Job != nil {
				if id := storage.RubricID(review.Job.ReviewType, review.Job.RubricSHA256); id != "" {
					fmt.Printf("Rubric: %s\n", id)
				}
				if tu := tokens.ParseJSON(review.Job.TokenUsage); tu != nil {
					if summary := tu.FormatSummary(); summary != "" {
						fmt.Printf("Tokens: %s\n", summary)
					}
				}
			}
			if s := review.FileCoverage.FormatSummary(); s != "" {
				fmt.Printf("Files: %s\n", s)
			}
			if review.Job != nil && review.Job.IsSynthesisJob() && len(panelMembers) > 0 {
				fmt.Println(formatReviewersSummary(panelMembers))
			}
			fmt.Println(strings.Repeat("-", 60))
			if showPrompt {
				fmt.Println(streamfmt.SanitizeBlock(review.Prompt))
			} else {
				fmt.Println(streamfmt.SanitizeBlock(reviewText(&review, all, ep)))
			}

			// Fetch and display comments (including legacy commit-based)
			if !ep.IsRemote() {
				allComments = fetchShowComments(client, addr, review)
			}
			if len(allComments) > 0 {
				fmt.Println()
				fmt.Println("--- Comments ---")
				for _, r := range allComments {
					ts := r.CreatedAt.Format("Jan 02 15:04")
					fmt.Printf("\n[%s] %s:\n", ts, r.Responder)
					fmt.Println(streamfmt.SanitizeBlock(r.Response))
				}
			}

			if hint != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "hint: %s: %s\n", hint.Message, hint.Next)
			}

			if !showPrompt && review.Job != nil && review.Job.IsReadableReview() {
				reportCLIActionOutput(os.Stdout, telemetry.EventReviewViewed)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&forceJobID, "job", false, "force argument to be treated as job ID")
	cmd.Flags().BoolVar(&all, "all", false, "list low-severity and unlikely findings instead of folding them")
	cmd.Flags().BoolVar(&showPrompt, "prompt", false, "show the prompt sent to the agent instead of the review output")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output as JSON")
	return cmd
}

// reviewedRangeLine names the commits a range review covers, so a result found
// by one of them is not read as that commit's alone. It is empty otherwise.
func reviewedRangeLine(job *storage.ReviewJob) string {
	if job == nil || !job.IsReadableReview() || !git.IsRange(job.GitRef) {
		return ""
	}
	return "Range: " + git.ShortRef(job.GitRef)
}

// fetchSkippedCommitReview populates out with the latest review job for sha in
// the current repo when that job was skipped. The daemon's commit lookup picks
// the same job and returns 404 because a skipped job has no review row.
func fetchSkippedCommitReview(ctx context.Context, sha string, out *storage.Review) bool {
	repoRoot, _ := gitrepo.MainRoot(ctx, ".")
	if repoRoot == "" {
		repoRoot, _ = gitrepo.Root(ctx, ".")
	}
	if repoRoot == "" {
		return false
	}
	job, err := findJobForCommitMatching(ctx, repoRoot, sha, isCommitReviewLookupJob)
	if err != nil || job == nil || job.Status != storage.JobStatusSkipped {
		return false
	}
	*out = storage.Review{JobID: job.ID, Agent: job.Agent, Job: job}
	return true
}

// isCommitReviewLookupJob matches the jobs the daemon considers when it looks
// up a review by commit SHA (storage.DB.GetReviewByCommitSHA).
func isCommitReviewLookupJob(job storage.ReviewJob) bool {
	if job.PanelRole == storage.PanelRoleMember {
		return false
	}
	switch job.JobType {
	case storage.JobTypeReview, storage.JobTypeRange, storage.JobTypeDirty,
		storage.JobTypeSynthesis, storage.JobTypeCompact:
		return true
	}
	return false
}

// jobHasStoredPrompt reports whether show --prompt can print a job's stored
// prompt when the job has no review.
func jobHasStoredPrompt(job *storage.ReviewJob) bool {
	if job.Prompt == "" {
		return false
	}
	switch job.Status {
	case storage.JobStatusQueued, storage.JobStatusRunning, storage.JobStatusFailed, storage.JobStatusCanceled:
		return true
	}
	return false
}

// jobWithoutReviewError explains why a job has no review. Active jobs point to
// job wait; finished jobs say how they ended.
func jobWithoutReviewError(job *storage.ReviewJob, command string) error {
	switch job.Status {
	case storage.JobStatusQueued, storage.JobStatusRunning:
		return withHint(fmt.Errorf("job %d has no review yet: it is %s", job.ID, job.Status),
			fmt.Sprintf("wait for the review: %s job wait --job %d", command, job.ID))
	case storage.JobStatusCanceled:
		return fmt.Errorf("job %d has no review: it was canceled", job.ID)
	case storage.JobStatusFailed:
		if job.Error != "" {
			return fmt.Errorf("job %d has no review: it failed: %s", job.ID, job.Error)
		}
		return fmt.Errorf("job %d has no review: it failed", job.ID)
	case storage.JobStatusSkipped:
		return fmt.Errorf("job %d has no review: it was skipped: %s", job.ID, job.SkipReason)
	}
	return fmt.Errorf("job %d has no review (status %s)", job.ID, job.Status)
}

// fetchPanelRun loads a panel run via GET /api/jobs?panel_run=<uuid> and
// returns its member rows (ordered by member index) and its synthesis row,
// which is nil if the run has none. limit=0 requests the full run so a panel
// with >=50 rows is not truncated (the synthesis row also counts toward the
// default cap).
func fetchPanelRun(ctx context.Context, client *http.Client, addr string, runUUID uuid.UUID) ([]storage.ReviewJob, *storage.ReviewJob, error) {
	resp, err := newDaemonAPI(addr, client).ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: &generated.ListJobsQuery{OmitStats: new(generated.ListJobsQueryOmitStatsTrue), PanelRun: new(runUUID), IncludeFindings: new(generated.ListJobsQueryIncludeFindingsTrue), Limit: new(int64(0))}})
	if err != nil {
		return nil, nil, err
	}
	result, err := decodeDaemonResponse[jobsResponse](resp, "list panel run")
	if err != nil {
		return nil, nil, err
	}

	var members []storage.ReviewJob
	var synthesis *storage.ReviewJob
	for i, j := range result.Jobs {
		switch j.PanelRole {
		case storage.PanelRoleMember:
			members = append(members, j)
		case storage.PanelRoleSynthesis:
			synthesis = &result.Jobs[i]
		}
	}
	sort.Slice(members, func(i, j int) bool {
		return members[i].PanelMemberIndex < members[j].PanelMemberIndex
	})
	return members, synthesis, nil
}

// fetchShowComments retrieves comments for a review, merging legacy
// SHA-based comments via storage.MergeResponses.
func fetchShowComments(client *http.Client, addr string, review storage.Review) []storage.Response {
	var responses []storage.Response

	// Fetch by job ID
	if resp, err := newDaemonAPI(addr, client).ListCommentsRaw(context.Background(), &generated.ListCommentsRequestOptions{Query: &generated.ListCommentsQuery{JobID: &review.JobID}}); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not fetch comments for job %d: %v\n", review.JobID, err)
	} else if result, err := decodeDaemonResponse[commentsResponse](resp, "fetch comments"); err == nil {
		responses = result.Responses
	}

	// Also fetch legacy commit-based comments and merge.
	// Prefer commit_id (unambiguous), fall back to SHA for legacy jobs.
	var legacyQuery *generated.ListCommentsQuery
	if review.Job != nil {
		commitID, fallbackSHA := review.Job.LegacyCommentLookupTarget()
		if commitID > 0 {
			legacyQuery = &generated.ListCommentsQuery{CommitID: &commitID}
		} else if fallbackSHA != "" {
			legacyQuery = &generated.ListCommentsQuery{Sha: &fallbackSHA}
		}
	}
	if legacyQuery != nil {
		if resp, err := newDaemonAPI(addr, client).ListCommentsRaw(context.Background(), &generated.ListCommentsRequestOptions{Query: legacyQuery}); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not fetch legacy comments: %v\n", err)
		} else if result, err := decodeDaemonResponse[commentsResponse](resp, "fetch legacy comments"); err == nil {
			responses = storage.MergeResponses(responses, result.Responses)
		}
	}

	return responses
}
