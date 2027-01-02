package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	googlegithub "github.com/google/go-github/v93/github"
)

type OpenPullRequest struct {
	Number      int
	HeadRefOID  string
	HeadRefName string
	BaseRefOID  string
	BaseRefName string
	Title       string
	Body        string
	AuthorLogin string
	// AuthorAssociation is GitHub's author_association, such as OWNER,
	// MEMBER, COLLABORATOR, CONTRIBUTOR, or NONE.
	AuthorAssociation string
	Draft             bool
	Labels            []string
}

type PullRequestInfo struct {
	Number      int
	State       string
	Merged      bool
	HeadRefOID  string
	HeadRefName string
	BaseRefOID  string
	BaseRefName string
	Title       string
	Body        string
	AuthorLogin string
	// AuthorAssociation is GitHub's author_association, such as OWNER,
	// MEMBER, COLLABORATOR, CONTRIBUTOR, or NONE.
	AuthorAssociation string
	Draft             bool
	Labels            []string
}

// ListOpenPullRequests returns every open pull request, following all API pages.
func (c *Client) ListOpenPullRequests(ctx context.Context, ghRepo string) ([]OpenPullRequest, error) {
	owner, repo, err := parseRepo(ghRepo)
	if err != nil {
		return nil, err
	}
	opts := &googlegithub.PullRequestListOptions{
		State:   "open",
		PerPage: 100,
	}

	var result []OpenPullRequest
	for {
		prs, resp, err := readGitHub(ctx, "list pull requests", func() ([]*googlegithub.PullRequest, *googlegithub.Response, error) {
			return c.api.PullRequests.List(ctx, owner, repo, opts)
		})
		if err != nil {
			return nil, err
		}
		for _, pr := range prs {
			result = append(result, OpenPullRequest{
				Number:            pr.GetNumber(),
				HeadRefOID:        pr.GetHead().GetSHA(),
				HeadRefName:       pr.GetHead().GetRef(),
				BaseRefOID:        pr.GetBase().GetSHA(),
				BaseRefName:       pr.GetBase().GetRef(),
				Title:             pr.GetTitle(),
				Body:              pr.GetBody(),
				AuthorLogin:       pr.GetUser().GetLogin(),
				AuthorAssociation: pr.GetAuthorAssociation(),
				Draft:             pr.GetDraft(),
				Labels:            pullRequestLabelNames(pr.GetLabels()),
			})
		}
		if resp.NextPage == 0 {
			return result, nil
		}
		opts.Page = resp.NextPage
	}
}

func (c *Client) IsPullRequestOpen(ctx context.Context, ghRepo string, prNumber int) (bool, error) {
	pr, err := c.GetPullRequest(ctx, ghRepo, prNumber)
	if err != nil {
		return false, err
	}
	return strings.EqualFold(pr.State, "open"), nil
}

func (c *Client) GetPullRequest(ctx context.Context, ghRepo string, prNumber int) (PullRequestInfo, error) {
	owner, repo, err := parseRepo(ghRepo)
	if err != nil {
		return PullRequestInfo{}, err
	}

	pr, _, err := readGitHub(ctx, "get pull request", func() (*googlegithub.PullRequest, *googlegithub.Response, error) {
		return c.api.PullRequests.Get(ctx, owner, repo, prNumber)
	})
	if err != nil {
		return PullRequestInfo{}, err
	}
	return PullRequestInfo{
		Number:            pr.GetNumber(),
		State:             pr.GetState(),
		Merged:            pr.GetMerged(),
		HeadRefOID:        pr.GetHead().GetSHA(),
		HeadRefName:       pr.GetHead().GetRef(),
		BaseRefOID:        pr.GetBase().GetSHA(),
		BaseRefName:       pr.GetBase().GetRef(),
		Title:             pr.GetTitle(),
		Body:              pr.GetBody(),
		AuthorLogin:       pr.GetUser().GetLogin(),
		AuthorAssociation: pr.GetAuthorAssociation(),
		Draft:             pr.GetDraft(),
		Labels:            pullRequestLabelNames(pr.GetLabels()),
	}, nil
}

// IsIssue reports whether the number identifies an ordinary issue rather than
// a pull request. GitHub's issue endpoint returns both kinds of records.
func (c *Client) IsIssue(ctx context.Context, ghRepo string, number int) (bool, error) {
	owner, repo, err := parseRepo(ghRepo)
	if err != nil {
		return false, err
	}
	issue, _, err := readGitHub(ctx, "get issue", func() (*googlegithub.Issue, *googlegithub.Response, error) {
		return c.api.Issues.Get(ctx, owner, repo, number)
	})
	if err != nil {
		return false, err
	}
	return !issue.IsPullRequest(), nil
}

func pullRequestLabelNames(labels []*googlegithub.Label) []string {
	names := make([]string, 0, len(labels))
	for _, label := range labels {
		if name := strings.TrimSpace(label.GetName()); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// ListOwnerRepos discovers CI repositories, excluding archived repositories and
// those that explicitly disable pull requests.
func (c *Client) ListOwnerRepos(ctx context.Context, owner string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 1000
	}

	repos, orgErr := c.listOrgRepos(ctx, owner, limit)
	if orgErr == nil {
		return repos, nil
	}
	if !isGitHubStatus(orgErr, 404) {
		return nil, orgErr
	}

	userRepos, userErr := c.listUserRepos(ctx, owner, limit)
	if userErr != nil {
		return nil, userErr
	}
	return userRepos, nil
}

func (c *Client) GetRepositoryFullName(ctx context.Context, ghRepo string) (string, error) {
	owner, repo, err := parseRepo(ghRepo)
	if err != nil {
		return "", err
	}
	got, _, err := readGitHub(ctx, "get repository", func() (*googlegithub.Repository, *googlegithub.Response, error) {
		return c.api.Repositories.Get(ctx, owner, repo)
	})
	if err != nil {
		return "", err
	}
	fullName := strings.TrimSpace(got.GetFullName())
	if fullName == "" {
		return ghRepo, nil
	}
	return fullName, nil
}

func (c *Client) SetCommitStatus(ctx context.Context, ghRepo, sha, state, description string) error {
	return c.SetNamedCommitStatus(ctx, ghRepo, sha, "roborev", state, description)
}

// SetNamedCommitStatus publishes a commit status under statusContext, the name
// GitHub shows for it, so separate review flows on one commit do not replace
// each other's results.
func (c *Client) SetNamedCommitStatus(ctx context.Context, ghRepo, sha, statusContext, state, description string) error {
	owner, repo, err := parseRepo(ghRepo)
	if err != nil {
		return err
	}

	_, _, err = c.api.Repositories.CreateStatus(ctx, owner, repo, sha, googlegithub.RepoStatus{
		State:       ptr(state),
		Description: ptr(description),
		Context:     ptr(statusContext),
	})
	if err != nil {
		return fmt.Errorf("create commit status: %w", err)
	}
	return nil
}

// EnsureSkippedCommitStatus publishes the skip only when the latest roborev
// status differs, so polling a labeled PR does not create duplicate statuses.
func (c *Client) EnsureSkippedCommitStatus(ctx context.Context, ghRepo, sha, description string) error {
	owner, repo, err := parseRepo(ghRepo)
	if err != nil {
		return err
	}
	opts := &googlegithub.ListOptions{}
	for {
		combined, resp, err := readGitHub(ctx, "get commit statuses", func() (*googlegithub.CombinedStatus, *googlegithub.Response, error) {
			return c.api.Repositories.GetCombinedStatus(ctx, owner, repo, sha, opts)
		})
		if err != nil {
			return err
		}
		for _, status := range combined.Statuses {
			if status.GetContext() != "roborev" {
				continue
			}
			if status.GetState() == "success" && status.GetDescription() == description {
				return nil
			}
			return c.SetCommitStatus(ctx, ghRepo, sha, "success", description)
		}
		if resp.NextPage == 0 {
			return c.SetCommitStatus(ctx, ghRepo, sha, "success", description)
		}
		opts.Page = resp.NextPage
	}
}

// EnsureSkippedCheckRun creates a completed roborev check run with a skipped
// conclusion unless the latest roborev check run for the commit already
// matches. When an in-progress roborev check run exists, it is updated to
// skipped rather than left running.
func (c *Client) EnsureSkippedCheckRun(ctx context.Context, ghRepo, sha string, appID int64, summary string) error {
	owner, repo, err := parseRepo(ghRepo)
	if err != nil {
		return err
	}

	const checkName = "roborev"
	existing, err := c.latestCheckRun(ctx, owner, repo, sha, checkName, appID)
	if err != nil {
		return err
	}
	if existing != nil &&
		existing.GetStatus() == "completed" &&
		existing.GetConclusion() == "skipped" &&
		existing.GetOutput().GetSummary() == summary {
		return nil
	}

	completedAt := &googlegithub.Timestamp{Time: time.Now().UTC()}
	output := &googlegithub.CheckRunOutput{
		Title:   ptr("Review skipped"),
		Summary: ptr(summary),
	}
	if existing != nil && existing.GetStatus() != "completed" && existing.GetID() > 0 {
		_, _, err = c.api.Checks.UpdateCheckRun(
			ctx, owner, repo, existing.GetID(),
			googlegithub.UpdateCheckRunOptions{
				Name:        checkName,
				Status:      ptr("completed"),
				Conclusion:  ptr("skipped"),
				CompletedAt: completedAt,
				Output:      output,
			},
		)
		if err != nil {
			return fmt.Errorf("update skipped check run: %w", err)
		}
		return nil
	}

	_, _, err = c.api.Checks.CreateCheckRun(
		ctx, owner, repo,
		googlegithub.CreateCheckRunOptions{
			Name:        checkName,
			HeadSHA:     sha,
			Status:      ptr("completed"),
			Conclusion:  ptr("skipped"),
			CompletedAt: completedAt,
			Output:      output,
		},
	)
	if err != nil {
		return fmt.Errorf("create skipped check run: %w", err)
	}
	return nil
}

// SyncExistingCheckRun updates or replaces an existing roborev check run on sha
// (for example, a prior skipped check run on a draft PR that was marked ready)
// to match a review's commit status. When no roborev check run exists on sha,
// it is a no-op so normal reviews do not create duplicate check entries.
func (c *Client) SyncExistingCheckRun(ctx context.Context, ghRepo, sha string, appID int64, state, description string) error {
	targetStatus, targetConclusion, targetTitle, ok := checkRunForCommitStatus(state, description)
	if !ok {
		return nil
	}
	owner, repo, err := parseRepo(ghRepo)
	if err != nil {
		return err
	}

	const checkName = "roborev"
	existing, err := c.latestCheckRun(ctx, owner, repo, sha, checkName, appID)
	if err != nil || existing == nil {
		return err
	}
	if existing.GetStatus() == targetStatus &&
		existing.GetConclusion() == targetConclusion &&
		existing.GetOutput().GetSummary() == description {
		return nil
	}

	now := &googlegithub.Timestamp{Time: time.Now().UTC()}
	output := &googlegithub.CheckRunOutput{
		Title:   ptr(targetTitle),
		Summary: ptr(description),
	}

	// Moving a completed check run back to queued/in_progress requires clearing
	// its conclusion, which go-github's omitempty UpdateCheckRunOptions cannot
	// encode as JSON null. Create a fresh check run so the newest check reflects
	// the active review.
	if targetStatus != "completed" && existing.GetStatus() == "completed" {
		opts := googlegithub.CreateCheckRunOptions{
			Name:    checkName,
			HeadSHA: sha,
			Status:  ptr(targetStatus),
			Output:  output,
		}
		if targetStatus == "in_progress" {
			opts.StartedAt = now
		}
		_, _, err = c.api.Checks.CreateCheckRun(ctx, owner, repo, opts)
		if err != nil {
			return fmt.Errorf("create check run: %w", err)
		}
		return nil
	}

	opts := googlegithub.UpdateCheckRunOptions{
		Name:   checkName,
		Status: ptr(targetStatus),
		Output: output,
	}
	if targetStatus == "completed" {
		opts.Conclusion = ptr(targetConclusion)
		opts.CompletedAt = now
	}
	_, _, err = c.api.Checks.UpdateCheckRun(ctx, owner, repo, existing.GetID(), opts)
	if err != nil {
		return fmt.Errorf("update check run: %w", err)
	}
	return nil
}

func (c *Client) latestCheckRun(ctx context.Context, owner, repo, sha, checkName string, appID int64) (*googlegithub.CheckRun, error) {
	// Use filter=all and pick the highest check run ID rather than relying on
	// filter=latest (which GitHub orders by completed_at, ambiguous when an
	// in_progress/queued check has completed_at=null alongside an older
	// completed check).
	opts := &googlegithub.ListCheckRunsOptions{
		CheckName: ptr(checkName),
		Filter:    ptr("all"),
	}
	opts.PerPage = 100
	if appID > 0 {
		opts.AppID = ptr(appID)
	}
	var latest *googlegithub.CheckRun
	for {
		runs, resp, err := readGitHub(ctx, "list check runs", func() (*googlegithub.ListCheckRunsResults, *googlegithub.Response, error) {
			return c.api.Checks.ListCheckRunsForRef(ctx, owner, repo, sha, opts)
		})
		if err != nil {
			return nil, err
		}
		for _, run := range runs.CheckRuns {
			if appID > 0 && run.GetApp() != nil && run.GetApp().GetID() != 0 && run.GetApp().GetID() != appID {
				continue
			}
			if latest == nil || run.GetID() > latest.GetID() {
				latest = run
			}
		}
		if resp == nil || resp.NextPage == 0 {
			return latest, nil
		}
		opts.Page = resp.NextPage
	}
}

func checkRunForCommitStatus(state, description string) (status, conclusion, title string, ok bool) {
	if strings.HasPrefix(description, "Review canceled") {
		return "completed", "cancelled", "Review canceled", true
	}
	switch state {
	case "pending":
		if strings.HasPrefix(description, "Review deferred") || strings.HasPrefix(description, "Review pending") {
			return "queued", "", "Review queued", true
		}
		return "in_progress", "", "Review in progress", true
	case "success":
		return "completed", "success", "Review complete", true
	case "failure", "error":
		return "completed", "failure", "Review failed", true
	default:
		return "", "", "", false
	}
}

func CloneURLForBase(ghRepo, rawBase string) (string, error) {
	if _, _, err := parseRepo(ghRepo); err != nil {
		return "", err
	}
	webBase, err := GitHubWebBaseURL(rawBase)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s%s.git", webBase, ghRepo), nil
}

func GitAuthEnvForBase(baseEnv []string, token, rawBase string) []string {
	token = strings.TrimSpace(token)
	if token == "" {
		return baseEnv
	}

	webBase, err := GitHubWebBaseURL(rawBase)
	if err != nil {
		return baseEnv
	}

	header := "AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	env, configs := splitGitConfigEnv(baseEnv)
	configs = append(configs, gitConfigEntry{
		key:   "http." + webBase + ".extraheader",
		value: header,
	})

	env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(configs)))
	for i, cfg := range configs {
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, cfg.key),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, cfg.value),
		)
		if cfg.scope != "" {
			env = append(env, fmt.Sprintf("GIT_CONFIG_SCOPE_%d=%s", i, cfg.scope))
		}
	}
	return env
}

type gitConfigEntry struct {
	key   string
	value string
	scope string
}

func splitGitConfigEnv(baseEnv []string) ([]string, []gitConfigEntry) {
	env := make([]string, 0, len(baseEnv))
	keys := map[int]string{}
	values := map[int]string{}
	scopes := map[int]string{}
	configCount := 0
	hasConfigCount := false

	for _, entry := range baseEnv {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			env = append(env, entry)
			continue
		}
		switch {
		case name == "GIT_CONFIG_COUNT":
			parsed, err := strconv.Atoi(value)
			if err == nil && parsed >= 0 {
				configCount = parsed
				hasConfigCount = true
			}
		case strings.HasPrefix(name, "GIT_CONFIG_KEY_"):
			if index, err := strconv.Atoi(strings.TrimPrefix(name, "GIT_CONFIG_KEY_")); err == nil {
				keys[index] = value
			}
		case strings.HasPrefix(name, "GIT_CONFIG_VALUE_"):
			if index, err := strconv.Atoi(strings.TrimPrefix(name, "GIT_CONFIG_VALUE_")); err == nil {
				values[index] = value
			}
		case strings.HasPrefix(name, "GIT_CONFIG_SCOPE_"):
			if index, err := strconv.Atoi(strings.TrimPrefix(name, "GIT_CONFIG_SCOPE_")); err == nil {
				scopes[index] = value
			}
		default:
			env = append(env, entry)
		}
	}

	if !hasConfigCount {
		return env, nil
	}

	configs := make([]gitConfigEntry, 0, configCount)
	for i := 0; i < configCount; i++ {
		key, ok := keys[i]
		if !ok {
			continue
		}
		config := gitConfigEntry{
			key:   key,
			value: values[i],
			scope: scopes[i],
		}
		configs = append(configs, config)
	}
	return env, configs
}

func (c *Client) listOrgRepos(ctx context.Context, owner string, limit int) ([]string, error) {
	opts := &googlegithub.RepositoryListByOrgOptions{
		Type:    "all",
		PerPage: min(limit, 100),
	}
	return c.collectRepos(ctx, limit, func() ([]*googlegithub.Repository, *googlegithub.Response, error) {
		return readGitHub(ctx, "list organization repositories", func() ([]*googlegithub.Repository, *googlegithub.Response, error) {
			return c.api.Repositories.ListByOrg(ctx, owner, opts)
		})
	}, func(nextPage int) {
		opts.Page = nextPage
	})
}

func (c *Client) listUserRepos(ctx context.Context, owner string, limit int) ([]string, error) {
	seen := make(map[string]struct{})
	var repos []string

	userOpts := &googlegithub.RepositoryListByUserOptions{
		Type:    "owner",
		PerPage: min(limit, 100),
	}
	pageRepos, err := c.collectRepos(ctx, limit, func() ([]*googlegithub.Repository, *googlegithub.Response, error) {
		return readGitHub(ctx, "list user repositories", func() ([]*googlegithub.Repository, *googlegithub.Response, error) {
			return c.api.Repositories.ListByUser(ctx, owner, userOpts)
		})
	}, func(nextPage int) {
		userOpts.Page = nextPage
	})
	if err != nil {
		return nil, err
	}
	for _, repo := range pageRepos {
		if _, ok := seen[strings.ToLower(repo)]; ok {
			continue
		}
		seen[strings.ToLower(repo)] = struct{}{}
		repos = append(repos, repo)
	}

	// The user listing above returns only public repositories. A user token
	// adds private ones through /user/repos. A GitHub App installation token
	// cannot call that endpoint, so it lists the installation's repositories.
	add := func(page []*googlegithub.Repository) bool {
		for _, repo := range page {
			fullName := repo.GetFullName()
			if repo.GetArchived() || (repo.HasPullRequests != nil && !repo.GetHasPullRequests()) || !strings.EqualFold(strings.TrimSpace(repoOwner(repo)), owner) {
				continue
			}
			if _, ok := seen[strings.ToLower(fullName)]; ok {
				continue
			}
			seen[strings.ToLower(fullName)] = struct{}{}
			repos = append(repos, fullName)
			if len(repos) >= limit {
				return true
			}
		}
		return false
	}
	authOpts := &googlegithub.RepositoryListByAuthenticatedUserOptions{
		Affiliation: "owner,collaborator",
		Visibility:  "all",
		PerPage:     min(limit, 100),
	}
	_, err = pagedRepos(func() ([]*googlegithub.Repository, *googlegithub.Response, error) {
		return readGitHub(ctx, "list accessible repositories", func() ([]*googlegithub.Repository, *googlegithub.Response, error) {
			return c.api.Repositories.ListByAuthenticatedUser(ctx, authOpts)
		})
	}, func(next int) { authOpts.Page = next }, add)
	if refusedForToken(err) {
		installOpts := &googlegithub.ListOptions{PerPage: min(limit, 100)}
		_, err = pagedRepos(func() ([]*googlegithub.Repository, *googlegithub.Response, error) {
			return readGitHub(ctx, "list installation repositories", func() ([]*googlegithub.Repository, *googlegithub.Response, error) {
				list, resp, err := c.api.Apps.ListRepos(ctx, installOpts)
				if list == nil {
					return nil, resp, err
				}
				return list.Repositories, resp, err
			})
		}, func(next int) { installOpts.Page = next }, add)
	}
	// A token that may use neither listing still sees the public
	// repositories. Any other failure leaves the private set incomplete, so
	// discovery must keep what it found before instead of caching this list.
	if err != nil && !refusedForToken(err) {
		return nil, err
	}

	slices.Sort(repos)
	if len(repos) > limit {
		repos = repos[:limit]
	}
	return repos, nil
}

// refusedForToken reports whether GitHub declined a listing for the kind of
// token in use, rather than failing to answer it.
func refusedForToken(err error) bool {
	failure, ok := errors.AsType[*googlegithub.ErrorResponse](err)
	if !ok || failure.Response == nil {
		return false
	}
	switch failure.Response.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return true
	}
	return false
}

// pagedRepos passes each page to add until add reports the limit is reached
// or the pages end. It reports whether add reached the limit.
func pagedRepos(fetch func() ([]*googlegithub.Repository, *googlegithub.Response, error), setPage func(int), add func([]*googlegithub.Repository) bool) (bool, error) {
	for {
		page, resp, err := fetch()
		if err != nil {
			return false, err
		}
		if add(page) {
			return true, nil
		}
		if resp == nil || resp.NextPage == 0 {
			return false, nil
		}
		setPage(resp.NextPage)
	}
}

func (c *Client) collectRepos(ctx context.Context, limit int, fetch func() ([]*googlegithub.Repository, *googlegithub.Response, error), setPage func(int)) ([]string, error) {
	var repos []string
	for {
		pageRepos, resp, err := fetch()
		if err != nil {
			return nil, err
		}
		for _, repo := range pageRepos {
			if repo.GetArchived() || (repo.HasPullRequests != nil && !repo.GetHasPullRequests()) {
				continue
			}
			repos = append(repos, repo.GetFullName())
			if len(repos) >= limit {
				slices.Sort(repos)
				return repos, nil
			}
		}
		if resp == nil || resp.NextPage == 0 {
			slices.Sort(repos)
			return repos, nil
		}
		setPage(resp.NextPage)
	}
}

func repoOwner(repo *googlegithub.Repository) string {
	if repo == nil || repo.Owner == nil {
		return ""
	}
	return repo.Owner.GetLogin()
}
