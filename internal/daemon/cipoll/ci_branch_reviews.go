package cipoll

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	googlegithub "github.com/google/go-github/v93/github"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/checkouts"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	gitpkg "go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/procutil"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
)

// ciBranchStatusContext keeps default-branch results apart from the pull
// request status, which can share a commit after a fast-forward merge.
const ciBranchStatusContext = "roborev/default-branch"

// pollDefaultBranch reviews commits that landed on the repository's default
// branch since the previous poll. The first poll records the current head
// without reviewing history, so enabling the feature does not review a
// repository's past.
func (p *CIPoller) pollDefaultBranch(ctx context.Context, ghRepo string, cfg *config.Config) error {
	// Results can finish after the feature is turned off; still publish them.
	p.recordFinishedBranchReviews(ctx, ghRepo)
	// Publish once, after this poll has recorded every result it can. While
	// GitHub fails status writes, each result then costs one request a poll.
	defer p.deliverPendingBranchStatuses(ctx, ghRepo)
	if !cfg.CI.ReviewDefaultBranch {
		return nil
	}
	p.expireTimedOutBranchReviews(ctx, ghRepo, cfg)
	repo, err := p.findOrCloneRepo(ctx, ghRepo)
	if err != nil {
		return fmt.Errorf("find local repo for %s: %w", ghRepo, err)
	}
	fetchErr := p.callGitFetch(ctx, ghRepo, repo.RootPath)
	branch, err := p.DefaultBranchFn(ctx, ghRepo, repo.RootPath)
	switch {
	case fetchErr != nil && err != nil:
		return fmt.Errorf("git fetch: %w", fetchErr)
	case err != nil:
		return fmt.Errorf("detect default branch: %w", err)
	case fetchErr != nil:
		// A checkout that fetches only a deleted former default branch fails
		// every fetch. remoteDefaultBranch fetched the current default branch,
		// so its reviews continue.
		log.Printf("CI poller: git fetch failed for %s; reviewing %s from its own fetch: %v",
			ghRepo, branch, fetchErr)
	}
	// The full name keeps a local branch named origin/<branch> from shadowing
	// the fetched one.
	head, err := gitText(ctx, repo.RootPath, "rev-parse", "--verify", "refs/remotes/origin/"+branch+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolve origin/%s: %w", branch, err)
	}

	scopedCfg := cfg.ForRepo(repo.RootPath)
	// All commits of this poll use the settings that the fetch above brought in.
	ctx = p.rememberSettings(ctx)
	repoConfig, err := p.loadCIRepoConfigFor(ctx, repo.RootPath, ghRepo)
	configErr := err
	if err != nil && !config.IsExperimentConfigError(err) && !config.IsConfigValidationError(err) {
		return err
	}

	cursor, err := cistore.GetCIBranchCursor(ctx, p.Db, ghRepo)
	if err != nil {
		return err
	}
	if cursor == nil || cursor.Branch != branch {
		log.Printf("CI poller: starting %s default-branch reviews after %s@%s", ghRepo, branch, gitpkg.ShortSHA(head))
		return cistore.SetCIBranchCursor(ctx, p.Db, ghRepo, branch, head)
	}
	if cursor.HeadSHA == head {
		return nil
	}
	if q := p.QuietHours; q != nil && q.Active(p.NowFn()) {
		return nil
	}
	landed, onBranch, err := LandedCommits(ctx, repo.RootPath, cursor.HeadSHA, head)
	if err != nil {
		return fmt.Errorf("list landed commits: %w", err)
	}
	if !onBranch {
		// The branch was rewritten, the last reviewed commit is reachable only
		// through a merged branch, or the clone no longer has it. Later
		// commits cannot be told apart from reviewed ones, so continue from
		// the new head.
		log.Printf("CI poller: %s %s no longer follows %s; continuing default-branch reviews after %s",
			ghRepo, branch, gitpkg.ShortSHA(cursor.HeadSHA), gitpkg.ShortSHA(head))
		return cistore.SetCIBranchCursor(ctx, p.Db, ghRepo, branch, head)
	}
	for _, commit := range landed {
		if commitOptedOut(repo.RootPath, commit.sha, scopedCfg, repoConfig) {
			if err := cistore.SetCIBranchCursor(ctx, p.Db, ghRepo, branch, commit.sha); err != nil {
				return err
			}
			continue
		}
		if configErr != nil {
			if err := cistore.RecordCIBranchCommitOutcome(ctx, p.Db, ghRepo, branch, commit.sha, "error",
				"Review could not be queued; run roborev config validate"); err != nil {
				return err
			}
			continue
		}
		if err := p.enqueueBranchCommit(ctx, scopedCfg, repoConfig, repo, ghRepo, branch, commit.parent, commit.sha); err != nil {
			return fmt.Errorf("review %s@%s: %w", branch, gitpkg.ShortSHA(commit.sha), err)
		}
	}
	return nil
}

type landedCommit struct {
	sha, parent string
}

// LandedCommits lists the first-parent commits from cursor to head, oldest
// first, each with its first parent. onBranch is false when cursor is not on
// head's first-parent chain: it was rewritten away, is reachable only through
// a merged branch, or is missing from the clone.
func LandedCommits(ctx context.Context, repoPath, cursor, head string) ([]landedCommit, bool, error) {
	// With --quiet, rev-parse exits 1 for a commit the clone does not have.
	// Other failures, such as an unreadable repository, exit 128.
	if _, err := gitText(ctx, repoPath, "rev-parse", "--verify", "--quiet", cursor+"^{commit}"); err != nil {
		if ctx.Err() == nil && checkouts.IsGitExitCode(err, 1) {
			return nil, false, nil
		}
		return nil, false, err
	}
	out, err := gitText(ctx, repoPath, "log", "--first-parent", "--reverse", "--format=%H %P", cursor+".."+head)
	if err != nil {
		return nil, false, err
	}
	var commits []landedCommit
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		commit := landedCommit{sha: fields[0]}
		if len(fields) > 1 {
			commit.parent = fields[1]
		}
		commits = append(commits, commit)
	}
	if len(commits) == 0 || commits[0].parent != cursor {
		return nil, false, nil
	}
	return commits, true, nil
}

// commitOptedOut reports whether the .roborev.toml in a landed commit turns
// default-branch reviews off, so a commit that lands while a repo has opted
// out is skipped even when the opt-out was reverted before the next poll. A
// commit without the file follows loaded, the configuration the poll uses,
// when it came from the poller's checkout because the branch commits none. An
// explicit opt-out holds even when other settings in the file are invalid. A
// file that cannot be parsed leaves the decision to the global config.
func commitOptedOut(repoPath, sha string, cfg *config.Config, loaded reviewplan.CiRepoConfigSource) bool {
	repoCfg, err := config.LoadRepoConfigFromRef(repoPath, sha)
	if err != nil {
		enabled := config.RepoCIReviewDefaultBranchAtRef(repoPath, sha)
		return enabled != nil && !*enabled
	}
	if repoCfg == nil && loaded.Ref == "" {
		repoCfg = loaded.Config
	}
	return !config.ResolveCIReviewDefaultBranch(repoCfg, cfg)
}

// enqueueBranchCommit reviews one landed commit against its first parent, so
// a merge commit is reviewed as the change it brought to the branch.
func (p *CIPoller) enqueueBranchCommit(
	ctx context.Context, cfg *config.Config, repoConfig reviewplan.CiRepoConfigSource,
	repo *storage.Repo, ghRepo, branch, parent, sha string,
) error {
	plan, err := p.planCIPanel(ctx, cfg, repoConfig, ciPanelTarget{
		repo: repo, ghRepo: ghRepo, base: parent, head: sha,
		branch: branch, baseBranch: branch,
		// Landed commits share one branch name. Assigning each commit on its
		// own splits them between arms by the experiment's ratio.
		experimentSubject: sha,
	})
	if err != nil {
		if _, ok := errors.AsType[*ciConfigurationError](err); ok {
			return cistore.RecordCIBranchCommitOutcome(ctx, p.Db, ghRepo, branch, sha, "error",
				"Review could not be queued; run roborev config validate")
		}
		if nothing, ok := errors.AsType[*ciNothingToReviewError](err); ok {
			log.Printf("CI poller: skipping default-branch commit %s@%s because %s",
				ghRepo, gitpkg.ShortSHA(sha), nothing.reason)
			return cistore.RecordCIBranchCommitOutcome(ctx, p.Db, ghRepo, branch, sha, "success",
				CiNothingToReviewSkipReason)
		}
		return err
	}
	if len(plan.memberOpts) == 0 {
		return cistore.SetCIBranchCursor(ctx, p.Db, ghRepo, branch, sha)
	}
	existing, err := cistore.GetCIBranchReview(ctx, p.Db, ghRepo, sha)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if existing == nil {
		// Post pending before the jobs exist. A fast review could otherwise
		// publish its result first and be overwritten by pending.
		err := p.callSetBranchStatus(ctx, ghRepo, sha, "pending", "Review in progress")
		if err != nil && !errors.Is(err, ErrBranchStatusNoToken) {
			log.Printf("CI poller: failed to set pending default-branch status for %s@%s: %v",
				ghRepo, gitpkg.ShortSHA(sha), err)
		}
	}
	created, synth, err := cistore.CreateCIBranchReviewRun(ctx, p.Db, ghRepo, branch, sha, plan.memberOpts, plan.synthOpts)
	if err != nil {
		return fmt.Errorf("create default-branch panel run: %w", err)
	}
	if !created {
		return nil
	}
	p.broadcastJobEvent("job.enqueued", synth)
	log.Printf("CI poller: created default-branch panel run for %s@%s (%s, %d members)",
		ghRepo, gitpkg.ShortSHA(sha), branch, len(plan.memberOpts))
	return nil
}

// expireTimedOutBranchReviews applies ci.batch_timeout to default-branch
// panel runs, as expireTimedOutPanels does for pull requests.
func (p *CIPoller) expireTimedOutBranchReviews(ctx context.Context, ghRepo string, cfg *config.Config) {
	timeout := cfg.CI.ResolvedBatchTimeout()
	if timeout <= 0 {
		return
	}
	runs, err := cistore.GetTimedOutCIBranchReviewRuns(ctx, p.Db, ghRepo, timeout)
	if err != nil {
		log.Printf("CI poller: error listing timed-out default-branch reviews for %s: %v", ghRepo, err)
		return
	}
	expired := 0
	for _, run := range runs {
		if p.expireTimedOutRun(run, timeout) {
			expired++
		}
	}
	if expired > 0 {
		log.Printf("CI poller: expired hung members in %d timed-out default-branch review(s) for %s", expired, ghRepo)
	}
}

// routeBranchReviewEvent records and publishes the result when jobID is the
// synthesis job of a default-branch review. Other jobs are ignored.
func (p *CIPoller) routeBranchReviewEvent(jobID int64) {
	// The event listener carries no context yet, so this starts its own, as
	// routePanelEvent does.
	ctx := context.Background()
	review, err := cistore.GetCIBranchReviewBySynthesisJobID(ctx, p.Db, jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		log.Printf("CI poller: error checking default-branch review for job %d: %v", jobID, err)
		return
	}
	p.recordBranchReviewResult(ctx, *review)
	// Publish this result only. The poll retries the statuses that failed
	// earlier, so a completion never waits on a GitHub outage for them.
	recorded, err := cistore.GetCIBranchReviewBySynthesisJobID(ctx, p.Db, jobID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("CI poller: error loading default-branch result for job %d: %v", jobID, err)
		}
		return
	}
	if recorded.FinalState != "" {
		p.deliverBranchStatus(ctx, *recorded)
	}
}

// recordFinishedBranchReviews recovers results whose completion events were
// lost, for example in a restart.
func (p *CIPoller) recordFinishedBranchReviews(ctx context.Context, ghRepo string) {
	reviews, err := cistore.ListCIBranchReviewsAwaitingResult(ctx, p.Db, ghRepo)
	if err != nil {
		log.Printf("CI poller: error listing default-branch results for %s: %v", ghRepo, err)
	}
	for _, review := range reviews {
		p.recordBranchReviewResult(ctx, review)
	}
}

// recordBranchReviewResult stores the status to publish for a review whose
// synthesis job has finished. It does not publish it.
func (p *CIPoller) recordBranchReviewResult(ctx context.Context, review cistore.CIBranchReview) {
	if review.SynthesisJobID == nil || review.PanelRunUUID == nil {
		return
	}
	synth, err := p.Db.GetJobByIDContext(ctx, *review.SynthesisJobID)
	if err != nil {
		log.Printf("CI poller: error loading default-branch synthesis job %d: %v", *review.SynthesisJobID, err)
		return
	}
	var state, desc string
	switch synth.Status {
	case storage.JobStatusDone:
		members, err := p.Db.GetPanelMemberReviews(*review.PanelRunUUID)
		if err != nil {
			log.Printf("CI poller: error loading default-branch member reviews for %s@%s: %v",
				review.GithubRepo, gitpkg.ShortSHA(review.SHA), err)
			return
		}
		result, err := p.Db.GetReviewByJobID(synth.ID)
		if err != nil {
			// Leave the result unrecorded so the next poll retries instead of
			// publishing a verdict that was never read.
			log.Printf("CI poller: error loading default-branch review for %s@%s: %v",
				review.GithubRepo, gitpkg.ShortSHA(review.SHA), err)
			return
		}
		state, desc = branchCommitStatus(members, result.VerdictBool != nil && *result.VerdictBool == 0)
	case storage.JobStatusFailed:
		state, desc = "error", "Review failed"
	case storage.JobStatusCanceled:
		state, desc = "error", "Review canceled"
	default:
		return
	}
	if err := cistore.SetCIBranchReviewFinalStatus(ctx, p.Db, review, state, desc); err != nil {
		log.Printf("CI poller: error recording default-branch result for %s@%s: %v",
			review.GithubRepo, gitpkg.ShortSHA(review.SHA), err)
	}
}

// branchCommitStatus reports review execution in the state, as pull request
// statuses do, and the verdict in the description. Findings do not mark the
// landed commit failed; they are followed up from the stored review.
func branchCommitStatus(members []storage.BatchReviewResult, foundIssues bool) (state, desc string) {
	state, execution := panelCommitStatus(members)
	desc = "No issues found"
	if foundIssues {
		desc = "Issues found"
	}
	return state, desc + strings.TrimPrefix(execution, "Review complete")
}

// deliverPendingBranchStatuses publishes every recorded result of a
// repository that is still unpublished, including those whose earlier send
// failed.
func (p *CIPoller) deliverPendingBranchStatuses(ctx context.Context, ghRepo string) {
	reviews, err := cistore.ListCIBranchReviewStatuses(ctx, p.Db, ghRepo)
	if err != nil {
		log.Printf("CI poller: error listing default-branch statuses for %s: %v", ghRepo, err)
		return
	}
	for _, review := range reviews {
		p.deliverBranchStatus(ctx, review)
	}
}

// deliverBranchStatus publishes one recorded result. A failed send stays
// unpublished for the next poll, unless GitHub will never accept the status.
// That result stays in the database, and its commit gets no status.
func (p *CIPoller) deliverBranchStatus(ctx context.Context, review cistore.CIBranchReview) {
	target := review.GithubRepo + "@" + gitpkg.ShortSHA(review.SHA)
	won, err := cistore.ClaimCIBranchReviewStatus(ctx, p.Db, review, panelPostingStaleWindow)
	if err != nil {
		log.Printf("CI poller: error claiming default-branch status for %s: %v", target, err)
		return
	}
	if !won {
		return
	}
	sendErr := p.callSetBranchStatus(ctx, review.GithubRepo, review.SHA, review.FinalState, review.FinalDescription)
	refused := branchStatusRefused(sendErr)
	switch {
	case refused:
		log.Printf("CI poller: default-branch status for %s will not be published: %v", target, sendErr)
	case sendErr != nil:
		finished, err := cistore.CIBranchReviewFinishedAt(context.WithoutCancel(ctx), p.Db, review)
		if err != nil {
			log.Printf("CI poller: error reading default-branch review finish time for %s: %v", target, err)
		} else if reviewpkg.DefaultRetrySchedule.TransientExhausted(p.NowFn().Sub(finished)) {
			refused = true
			log.Printf("CI poller: giving up on default-branch status for %s after %s: %v", target, reviewpkg.DefaultRetrySchedule.TransientWall, sendErr)
		} else {
			log.Printf("CI poller: failed to set default-branch status for %s: %v", target, sendErr)
		}
	}
	// The send already happened. Record its outcome even when the poller is
	// stopping, so a restart does not publish the status again.
	if err := cistore.FinishCIBranchReviewStatus(context.WithoutCancel(ctx), p.Db, review, sendErr == nil || refused); err != nil {
		log.Printf("CI poller: error acknowledging default-branch status for %s: %v", target, err)
	}
}

// ErrBranchStatusNoToken means the daemon has no GitHub credentials. Reviews
// still run and are stored; their commit statuses wait for credentials.
var ErrBranchStatusNoToken = errors.New("GitHub token required to publish commit status")

// branchStatusRefused reports whether GitHub will never accept a commit status
// from this daemon, so sending it again cannot succeed.
func branchStatusRefused(err error) bool {
	// GitHub answers 422 for a commit it no longer has, such as one removed by
	// a force push, and for a commit that already holds its maximum number of
	// statuses for one context.
	githubErr, ok := errors.AsType[*googlegithub.ErrorResponse](err)
	return ok && githubErr.Response != nil && githubErr.Response.StatusCode == http.StatusUnprocessableEntity
}

func (p *CIPoller) callSetBranchStatus(ctx context.Context, ghRepo, sha, state, description string) error {
	if p.SetBranchStatusFn != nil {
		return p.SetBranchStatusFn(ghRepo, sha, state, description)
	}
	token, appErr := p.resolveGitHubToken(ctx, ghRepo)
	if strings.TrimSpace(token) == "" {
		if appErr != nil {
			// The token exchange can succeed on a later poll, so the status
			// stays unpublished instead of being dropped as uncredentialed.
			return fmt.Errorf("get GitHub App token: %w", appErr)
		}
		return ErrBranchStatusNoToken
	}
	client, err := p.githubClientWithToken(token)
	if err != nil {
		return err
	}
	err = client.SetNamedCommitStatus(ctx, ghRepo, sha, ciBranchStatusContext, state, description)
	if err != nil && appErr != nil {
		// Preserve the fallback response so a missing commit stops retries.
		return fmt.Errorf("get GitHub App token: %w; fallback token: %w", appErr, err)
	}
	return err
}

// remoteDefaultBranch asks the remote which branch is its default and returns
// that branch's name. A local branch in the poller's clone does not track what
// landed on GitHub, so only a fetched remote branch is reviewed.
//
// Git writes origin/HEAD when it clones, and fetch does not move it.
// Without asking on each poll, a default branch that is renamed or replaced on
// GitHub would never be followed. Pull request reviews read their repository
// configuration through origin/HEAD too, so they follow the change as well.
func (p *CIPoller) remoteDefaultBranch(ctx context.Context, ghRepo, repoPath string) (string, error) {
	if err := ciFetchStalled(ctx); err != nil {
		return "", err
	}
	env := p.GitEnvForRepo(ghRepo)
	out, err := runGitEnv(ctx, repoPath, env, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return "", fmt.Errorf("read the remote default branch: %w", err)
	}
	branch, head, ok := parseRemoteHead(out)
	if !ok {
		return "", errors.New("the remote does not report a default branch")
	}
	err = CiFetchWithLock(ctx, repoPath, func(ctx context.Context) error {
		// A checkout that fetches only some branches has no current copy of a
		// branch that became the default after it was cloned.
		tracking := "refs/remotes/origin/" + branch
		if local, err := gitText(ctx, repoPath, "rev-parse", "--verify", "--quiet", tracking+"^{commit}"); err != nil || local != head {
			if out, err := ciGitCommand(ctx, repoPath, env, "fetch", "--quiet", "origin", "+refs/heads/"+branch+":"+tracking).CombinedOutput(); err != nil {
				return fmt.Errorf("fetch origin/%s: %w: %s", branch, err, strings.TrimSpace(string(out)))
			}
		}
		if _, err := runGitEnv(ctx, repoPath, env, "remote", "set-head", "origin", branch); err != nil {
			return fmt.Errorf("update origin/HEAD: %w", err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return branch, nil
}

// parseRemoteHead reads the default branch and its commit from the output of
// git ls-remote --symref origin HEAD.
func parseRemoteHead(out string) (branch, head string, ok bool) {
	for line := range strings.Lines(out) {
		target, name, found := strings.Cut(strings.TrimSpace(line), "\t")
		if !found || name != "HEAD" {
			continue
		}
		if ref, isSymref := strings.CutPrefix(target, "ref: "); isSymref {
			branch, _ = strings.CutPrefix(ref, "refs/heads/")
			if branch == ref {
				branch = ""
			}
		} else {
			head = target
		}
	}
	return branch, head, branch != "" && head != ""
}

func runGitEnv(ctx context.Context, repoPath string, env []string, args ...string) (string, error) {
	cmd := procutil.CommandContext(ctx, "git", append([]string{"-C", repoPath}, args...)...)
	procutil.HideConsole(cmd)
	if env != nil {
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func gitText(ctx context.Context, repoPath string, args ...string) (string, error) {
	out, err := checkouts.GitOutput(ctx, repoPath, args...)
	return strings.TrimSpace(string(out)), err
}
