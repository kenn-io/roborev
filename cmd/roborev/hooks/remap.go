package hooks

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/postcommit"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

// remapBatchSize matches the daemon's per-request /api/remap limit.
// Tests shorten it to exercise chunking without large fixtures.
var remapBatchSize = 1000

// gitSHAPattern matches a full hex git SHA: 40 chars (SHA-1)
// or 64 chars (SHA-256).
var gitSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func parseRemapPairs(r io.Reader) ([][2]string, error) {
	var pairs [][2]string
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pairs = append(pairs, [2]string{fields[0], fields[1]})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return pairs, nil
}

func RemapCmd() *cobra.Command {
	var quiet bool

	cmd := &cobra.Command{
		Use:    "remap [rebase|amend]",
		Short:  "Remap review jobs after a rebase",
		Hidden: true,
		Args:   cobra.ArbitraryArgs,
		Long: `Reads old-sha/new-sha pairs from stdin (one per line,
space-separated) and updates review jobs to point at the
new commits. Called automatically by the post-rewrite hook.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			rewriteKind := ""
			if len(args) > 0 {
				rewriteKind = args[0]
			}
			gitCwd, err := gitrepo.Root(ctx, ".")
			if err != nil {
				return fmt.Errorf("not a git repository: %w", err)
			}
			repoRoot, err := gitrepo.MainRoot(ctx, ".")
			if err != nil {
				repoRoot = gitCwd
			}

			pairs, err := parseRemapPairs(os.Stdin)
			if err != nil {
				return fmt.Errorf("read stdin: %w", err)
			}

			var validPairs [][2]string
			var mappings []daemonapi.RemapMapping
			cleanRemapped := make(map[string]bool)
			changedTarget := make(map[string]bool)

			for _, pair := range pairs {
				oldSHA, newSHA := pair[0], pair[1]

				if !gitSHAPattern.MatchString(oldSHA) ||
					!gitSHAPattern.MatchString(newSHA) {
					continue
				}
				validPairs = append(validPairs, pair)

				oldPatchID := git.GetPatchID(gitCwd, oldSHA)
				newPatchID := git.GetPatchID(gitCwd, newSHA)

				// Skip remapping if either has no patch-id or they differ.
				if oldPatchID == "" || newPatchID == "" {
					continue
				}
				if oldPatchID != newPatchID {
					changedTarget[newSHA] = true
					continue
				}

				info, err := git.GetCommitInfo(gitCwd, newSHA)
				if err != nil {
					continue
				}

				cleanRemapped[newSHA] = true
				mappings = append(mappings, daemonapi.RemapMapping{
					OldSHA:    oldSHA,
					NewSHA:    newSHA,
					PatchID:   newPatchID,
					Author:    info.Author,
					Subject:   info.Subject,
					Timestamp: info.Timestamp.Format("2006-01-02T15:04:05Z07:00"),
				})
			}

			for newSHA := range changedTarget {
				delete(cleanRemapped, newSHA)
			}
			if len(changedTarget) > 0 && len(mappings) > 0 {
				filtered := mappings[:0]
				for _, m := range mappings {
					if !changedTarget[m.NewSHA] {
						filtered = append(filtered, m)
					}
				}
				mappings = filtered
			}

			if len(mappings) > 0 {
				sendRemapMappings(ctx, repoRoot, mappings, quiet)
			} else if !quiet {
				fmt.Println("No mappings to remap")
			}

			if rewriteKind != "amend" && len(validPairs) > 0 {
				unreviewed := discoverUnreviewedRebasedCommits(ctx, gitCwd, validPairs, cleanRemapped)
				reconcileRebasedReviews(ctx, gitCwd, validPairs, cleanRemapped, unreviewed)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&quiet, "quiet", false, "suppress output")

	return cmd
}

func sendRemapMappings(ctx context.Context, repoRoot string, mappings []daemonapi.RemapMapping, quiet bool) {
	_ = lifecycle.EnsureDaemonForHook()
	ep := lifecycle.GetDaemonEndpoint()
	client := daemonapi.NewHTTPClient(ep)

	var totalRemapped, totalSkipped int
	for start := 0; start < len(mappings); start += remapBatchSize {
		end := min(start+remapBatchSize, len(mappings))
		result, err := client.Remap(ctx, daemonapi.RemapRequest{
			RepoPath: repoRoot,
			Mappings: mappings[start:end],
		})
		if err != nil {
			hookLog(repoRoot, "fail", fmt.Sprintf("remap failed: %v", err))
			if !quiet {
				fmt.Fprintf(os.Stderr, "remap failed: %v\n", err)
			}
			return // Don't fail the hook
		}
		totalRemapped += result.Remapped
		totalSkipped += result.Skipped
	}

	if !quiet {
		fmt.Printf("Remapped %d review(s), skipped %d\n", totalRemapped, totalSkipped)
	}
}

// discoverUnreviewedRebasedCommits traverses the replayed commit graph
// reachable from HEAD in a single git rev-list pass (oldest first, including
// side branches from --rebase-merges and commits inserted before or between
// mapped replacements) and returns commits that were not cleanly remapped.
func discoverUnreviewedRebasedCommits(
	ctx context.Context,
	gitCwd string,
	validPairs [][2]string,
	cleanRemapped map[string]bool,
) []string {
	head, err := git.ResolveSHACtx(ctx, gitCwd, "HEAD")
	if err != nil || head == "" {
		return nil
	}
	branch := gitrepo.CurrentBranch(ctx, gitCwd)
	commits, err := git.ReplayedRebaseCommits(ctx, gitCwd, head, branch, validPairs)
	if err != nil {
		return nil
	}
	var unreviewed []string
	for _, sha := range commits {
		if !cleanRemapped[sha] {
			unreviewed = append(unreviewed, sha)
		}
	}
	return unreviewed
}

func reconcileRebasedReviews(
	ctx context.Context,
	root string,
	validPairs [][2]string,
	cleanRemapped map[string]bool,
	unreviewedCommits []string,
) {
	unlock, err := postcommit.AcquireLock(ctx, root)
	if err != nil {
		hookLog(root, "fail", fmt.Sprintf("acquire post-commit lock after rebase: %v", err))
		enqueueUnreviewedRebasedCommits(ctx, root, unreviewedCommits, false)
		return
	}
	defer func() { _ = unlock() }()

	quietPeriod, err := config.ResolvePostCommitQuietPeriod(root)
	if err != nil {
		hookLog(root, "fail", fmt.Sprintf("load quiet-period config after rebase: %v", err))
		enqueueUnreviewedRebasedCommits(ctx, root, unreviewedCommits, false)
		return
	}
	batchSize, err := config.ResolvePostCommitBatchSizeWithError(root)
	if err != nil {
		hookLog(root, "fail", fmt.Sprintf("load batch config after rebase: %v", err))
		enqueueUnreviewedRebasedCommits(ctx, root, unreviewedCommits, false)
		return
	}
	batched := batchSize >= 2 || quietPeriod > 0

	reconciled, err := postcommit.ReconcileRebase(ctx, root, validPairs, cleanRemapped, unreviewedCommits, batched)
	if err != nil {
		hookLog(root, "fail", fmt.Sprintf("reconcile batch state after rebase: %v", err))
		enqueueUnreviewedRebasedCommits(ctx, root, unreviewedCommits, false)
		return
	}

	if batched {
		if len(reconciled.UncoveredCommits) > 0 {
			enqueueUnreviewedRebasedCommits(ctx, root, reconciled.UncoveredCommits, false)
		}
		if !reconciled.Reconciled || reconciled.Pending <= 0 {
			return
		}
		if batchSize >= 2 && reconciled.Pending >= batchSize {
			enqueueRebasedBatchNow(ctx, root, reconciled)
			return
		}
		if quietPeriod > 0 {
			if err := schedulePostCommitBatch(ctx, root, reconciled.Decision); err != nil {
				hookLog(root, "fail", fmt.Sprintf("schedule quiet flush after rebase: %v", err))
				enqueueRebasedBatchNow(ctx, root, reconciled)
			}
		}
		return
	}

	enqueueUnreviewedRebasedCommits(ctx, root, unreviewedCommits, true)
}

func enqueueRebasedBatchNow(ctx context.Context, root string, reconciled postcommit.RebaseBatchResult) {
	gitRef := reconciled.Decision.AccumulatedRef()
	if ref, ok := postcommit.BranchReviewRange(ctx, root, "", reconciled.Head, reconciled.Branch); ok {
		gitRef = ref
	}
	skipped, err := enqueueHookRef(ctx, root, gitRef, reconciled.Branch)
	if err != nil {
		hookLog(root, "fail", fmt.Sprintf("enqueue rebased batch ref=%s branch=%s: %v", gitRef, reconciled.Branch, err))
		return
	}
	paused := skipped.Skipped && skipped.Reason == daemonapi.ReviewsPausedReason
	if !paused {
		if err := postcommit.AdvanceBatch(ctx, root, reconciled.Decision); err != nil {
			hookLog(root, "fail", fmt.Sprintf("advance batch after rebase: %v", err))
		}
	}
	logRebaseEnqueue(root, gitRef, reconciled.Branch, skipped)
}

func enqueueUnreviewedRebasedCommits(ctx context.Context, root string, unreviewedCommits []string, rememberFailed bool) {
	if len(unreviewedCommits) == 0 {
		return
	}
	branch := gitrepo.CurrentBranch(ctx, root)
	head, _ := git.ResolveSHACtx(ctx, root, "HEAD")
	if ref, ok := postcommit.BranchReviewRange(ctx, root, "", head, branch); ok {
		skipped, err := enqueueHookRef(ctx, root, ref, branch)
		if err != nil {
			if rememberFailed && branch != "" && head != "" {
				_, _ = postcommit.RememberFailed(ctx, root, branch, head)
			}
			hookLog(root, "fail", fmt.Sprintf("enqueue rebased branch review ref=%s branch=%s: %v", ref, branch, err))
			return
		}
		logRebaseEnqueue(root, ref, branch, skipped)
		return
	}

	for _, sha := range unreviewedCommits {
		skipped, err := enqueueHookRef(ctx, root, sha, branch)
		if err != nil {
			if rememberFailed && branch != "" {
				_, _ = postcommit.RememberFailed(ctx, root, branch, sha)
			}
			hookLog(root, "fail", fmt.Sprintf("enqueue rebased commit ref=%s branch=%s: %v", sha, branch, err))
			continue
		}
		logRebaseEnqueue(root, sha, branch, skipped)
	}
}

func enqueueHookRef(ctx context.Context, root, gitRef, branch string) (daemonapi.EnqueueSkippedResponse, error) {
	if err := lifecycle.EnsureDaemonForHook(); err != nil {
		return daemonapi.EnqueueSkippedResponse{}, fmt.Errorf("daemon unavailable: %w", err)
	}
	reqBody, err := session.EncodeEnqueueRequest(daemonapi.EnqueueRequest{
		RepoPath: root,
		GitRef:   gitRef,
		Branch:   branch,
		Source:   "post_commit",
	})
	if err != nil {
		return daemonapi.EnqueueSkippedResponse{}, err
	}
	globalCfg, _ := config.LoadGlobal()
	timeout := config.ResolveHookTimeout(root, globalCfg)
	ep := lifecycle.GetDaemonEndpoint()
	resp, err := session.NewDaemonAPI(ep.BaseURL(), hookHTTPClient(ep, timeout)).EnqueueJobRaw(ctx, nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return daemonapi.EnqueueSkippedResponse{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return daemonapi.EnqueueSkippedResponse{}, fmt.Errorf("daemon returned %d: %s", resp.StatusCode, shortResponseBody(body))
	}
	var skipped daemonapi.EnqueueSkippedResponse
	_ = json.Unmarshal(body, &skipped)
	return skipped, nil
}

func logRebaseEnqueue(root, gitRef, branch string, skipped daemonapi.EnqueueSkippedResponse) {
	if skipped.Skipped {
		hookLog(root, "skip", fmt.Sprintf("rebased commit skipped ref=%s branch=%s reason=%s", gitRef, branch, skipped.Reason))
		return
	}
	hookLog(root, "ok", fmt.Sprintf("rebased commit enqueued ref=%s branch=%s", gitRef, branch))
}
