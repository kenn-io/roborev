package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	gitcmd "go.kenn.io/kit/git/cmd"
	gitrepo "go.kenn.io/kit/git/repo"

	gitpkg "go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
)

type WebRepository struct {
	Name           string `json:"name"`
	RootPath       string `json:"root_path"`
	Paused         bool   `json:"paused"`
	PostCommitHook bool   `json:"post_commit_hook"`
	HeadSHA        string `json:"head_sha,omitempty"`
	HeadSubject    string `json:"head_subject,omitempty"`
}

type WebRepositories struct {
	Repositories []WebRepository `json:"repositories"`
}

type WebRepositoriesOutput struct {
	Body WebRepositories
}

type WebRepositoryAddInput struct {
	Body struct {
		Path      string `json:"path"`
		ExactRoot bool   `json:"exact_root,omitempty"`
	}
}

type WebRepositoryPausedInput struct {
	Body struct {
		RootPath string `json:"root_path"`
		Paused   bool   `json:"paused"`
	}
}

type WebRepositoryReviewInput struct {
	Body struct {
		RootPath string `json:"root_path"`
	}
}

type WebRepositoryRemoveInput struct {
	Body struct {
		RootPath string `json:"root_path"`
	}
}

func requireLocalPrincipal(ctx context.Context) error {
	principal, found := BrowserPrincipalFromContext(ctx)
	if !found || !principal.Local {
		return huma.Error403Forbidden("settings can only be changed from this computer")
	}
	return nil
}

func (s *Server) humaGetWebRepositories(ctx context.Context, _ *struct{}) (*WebRepositoriesOutput, error) {
	out, err := s.webRepositories(ctx)
	if err != nil {
		return nil, err
	}
	for i := range out.Body.Repositories {
		repo := &out.Body.Repositories[i]
		if head, err := gitpkg.GetCommitInfoCtx(ctx, repo.RootPath, "HEAD"); err == nil {
			repo.HeadSHA = head.SHA
			repo.HeadSubject = head.Subject
		}
	}
	return out, nil
}

func (s *Server) webRepositories(ctx context.Context) (*WebRepositoriesOutput, error) {
	repos, err := s.db.ListRepos()
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("list repositories: %v", err))
	}
	states, err := s.db.RepoReviewStates(ctx)
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	out := &WebRepositoriesOutput{Body: WebRepositories{Repositories: []WebRepository{}}}
	for _, repo := range repos {
		state := states[repo.RootPath]
		if !filepath.IsAbs(repo.RootPath) || state == storage.RepoReviewsRemoved {
			continue
		}
		out.Body.Repositories = append(out.Body.Repositories, WebRepository{
			Name:           repo.Name,
			RootPath:       repo.RootPath,
			Paused:         state == storage.RepoReviewsPaused,
			PostCommitHook: postCommitHookActive(ctx, repo.RootPath),
		})
	}
	return out, nil
}

// watchedRepos lists the checkouts the web UI shows, with the stored identity
// and automatic-review state for each.
func (s *Server) watchedRepos(ctx context.Context) []watchedRepo {
	out, err := s.webRepositories(ctx)
	if err != nil {
		return nil
	}
	repos := make([]watchedRepo, 0, len(out.Body.Repositories))
	for _, shown := range out.Body.Repositories {
		repo, err := s.db.GetRepoByPath(shown.RootPath)
		if err != nil {
			continue
		}
		repos = append(repos, watchedRepo{
			Repo:           *repo,
			Paused:         shown.Paused,
			PostCommitHook: shown.PostCommitHook,
		})
	}
	return repos
}

// humaAddWebRepository installs hooks in a checkout and registers it.
func (s *Server) humaAddWebRepository(ctx context.Context, input *WebRepositoryAddInput) (*WebRepositoriesOutput, error) {
	if err := requireLocalPrincipal(ctx); err != nil {
		return nil, err
	}
	path := strings.TrimSpace(input.Body.Path)
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, huma.Error500InternalServerError(fmt.Sprintf("find home folder: %v", err))
		}
		path = filepath.Join(home, path[1:])
	}
	if !filepath.IsAbs(path) {
		return nil, huma.Error400BadRequest("Enter the full path to a checkout.")
	}
	checkoutRoot, err := gitrepo.Root(ctx, path)
	if err != nil {
		if input.Body.ExactRoot {
			return nil, huma.Error404NotFound(fmt.Sprintf("%s is no longer a Git checkout.", path))
		}
		return nil, huma.Error400BadRequest(fmt.Sprintf("%s is not inside a Git checkout.", path))
	}
	if input.Body.ExactRoot && !samePath(checkoutRoot, path) {
		return nil, huma.Error404NotFound(fmt.Sprintf("%s is no longer a Git checkout.", path))
	}
	mainRoot, err := gitrepo.MainRoot(ctx, checkoutRoot)
	if err != nil {
		return nil, huma.Error400BadRequest(fmt.Sprintf("%s is not inside a Git checkout.", path))
	}

	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if err := s.installWebRepositoryHooks(ctx, checkoutRoot, mainRoot); err != nil {
		return nil, err
	}
	if _, err := s.registerRepoPath(ctx, mainRoot); err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("Git hooks are installed, but registration failed: %v. Press Add repository again to finish setup.", err))
	}
	s.agentHealth.refresh(s.configWatcher.Config())
	return s.webRepositories(ctx)
}

func (s *Server) installWebRepositoryHooks(ctx context.Context, checkoutRoot, mainRoot string) error {
	action, retry := "add this checkout", "press Add repository again"
	checkoutHooks, err := gitcmd.New().Output(ctx, checkoutRoot, "rev-parse", "--git-path", "hooks")
	if err != nil {
		return huma.Error500InternalServerError(fmt.Sprintf("check hooks: %v", err))
	}
	mainHooks, err := gitrepo.HooksPath(ctx, mainRoot)
	if err != nil {
		return huma.Error500InternalServerError(fmt.Sprintf("check hooks: %v", err))
	}
	outsideMessage := fmt.Sprintf("Settings can't %s because its Git hooks folder is outside .git or differs from the main checkout's hooks folder.", action)
	checkoutHooksPath := strings.TrimSpace(string(checkoutHooks))
	if !filepath.IsAbs(checkoutHooksPath) {
		checkoutHooksPath = filepath.Join(checkoutRoot, checkoutHooksPath)
	}
	if filepath.Clean(checkoutHooksPath) != filepath.Clean(mainHooks) {
		return huma.Error409Conflict(outsideMessage)
	}
	if err := githook.PrepareRepoInstall(ctx, mainRoot); err != nil {
		switch {
		case errors.Is(err, githook.ErrHooksOutsideGit):
			return huma.Error409Conflict(outsideMessage)
		case errors.Is(err, githook.ErrHookNotExecutable):
			return huma.Error409Conflict(fmt.Sprintf("%s. Repair this hook, then %s.", err, retry))
		case errors.Is(err, githook.ErrNonShellHook):
			return huma.Error409Conflict("This checkout has a post-commit, post-rewrite or pre-push hook that isn't a shell script, so roborev can't add itself to it.")
		}
		return huma.Error500InternalServerError(fmt.Sprintf("check hooks: %v", err))
	}
	binary, err := s.hookBinary()
	if err != nil {
		return huma.Error500InternalServerError(fmt.Sprintf("find roborev for hooks: %v", err))
	}
	if err := os.MkdirAll(mainHooks, 0o755); err != nil {
		return huma.Error500InternalServerError(fmt.Sprintf("Could not install the Git hooks: %v. Fix the problem and %s.", err, retry))
	}
	if err := githook.InstallAllWithOptions(mainHooks, githook.InstallOptions{BinaryPath: binary}); err != nil {
		return huma.Error500InternalServerError(fmt.Sprintf("Could not install the Git hooks: %v. Fix the problem and %s.", err, retry))
	}
	return nil
}

func (s *Server) humaSetWebRepositoryPaused(ctx context.Context, input *WebRepositoryPausedInput) (*WebRepositoriesOutput, error) {
	state := ""
	if input.Body.Paused {
		state = storage.RepoReviewsPaused
	}
	return s.setWebRepositoryState(ctx, input.Body.RootPath, state)
}

func (s *Server) humaRemoveWebRepository(ctx context.Context, input *WebRepositoryRemoveInput) (*WebRepositoriesOutput, error) {
	return s.setWebRepositoryState(ctx, input.Body.RootPath, storage.RepoReviewsRemoved)
}

func (s *Server) setWebRepositoryState(ctx context.Context, rootPath, state string) (*WebRepositoriesOutput, error) {
	if err := requireLocalPrincipal(ctx); err != nil {
		return nil, err
	}
	s.scheduledRepoMu.Lock()
	defer s.scheduledRepoMu.Unlock()
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	repo, err := s.db.GetRepoByPath(rootPath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, huma.Error404NotFound("repository not found")
	}
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("find repository: %v", err))
	}
	current, err := s.db.RepoReviewState(ctx, repo.RootPath)
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	if current == storage.RepoReviewsRemoved {
		return nil, huma.Error404NotFound("repository not found")
	}
	if s.testBeforeWebRepoStateSet != nil {
		s.testBeforeWebRepoStateSet()
	}
	if err := s.db.SetRepoReviewState(ctx, repo.RootPath, state); err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	s.agentHealth.refresh(s.configWatcher.Config())
	return s.webRepositories(ctx)
}

// humaReviewWebRepository queues a manual review of HEAD for a watched checkout.
func (s *Server) humaReviewWebRepository(ctx context.Context, input *WebRepositoryReviewInput) (*WebReviewOutput, error) {
	if err := requireLocalPrincipal(ctx); err != nil {
		return nil, err
	}
	repo, err := s.db.GetRepoByPath(input.Body.RootPath)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, huma.Error404NotFound("repository not found")
	}
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("find repository: %v", err))
	}
	state, err := s.db.RepoReviewState(ctx, repo.RootPath)
	if err != nil {
		return nil, huma.Error500InternalServerError(err.Error())
	}
	if state == storage.RepoReviewsRemoved {
		return nil, huma.Error404NotFound("repository not found")
	}
	// A nested checkout that lost its .git resolves to its parent, which
	// enqueue would then review in its place.
	if !isCheckoutRoot(ctx, repo.RootPath) {
		return nil, huma.Error404NotFound("checkout not found")
	}
	result, err := s.humaEnqueue(ctx, &EnqueueInput{Body: EnqueueRequest{RepoPath: repo.RootPath, GitRef: "HEAD"}})
	if err != nil {
		return nil, err
	}
	out := &WebReviewOutput{}
	switch body := result.Body.(type) {
	case EnqueueSkippedResponse:
		out.Body.Reason = body.Reason
	case ErrorResponse:
		out.Body.Reason = body.Error
	default:
		out.Body.Queued = true
	}
	return out, nil
}

type WebReviewOutput struct {
	Body struct {
		Queued bool   `json:"queued"`
		Reason string `json:"reason"`
	}
}

func isCheckoutRoot(ctx context.Context, path string) bool {
	root, err := gitrepo.Root(ctx, path)
	return err == nil && samePath(root, path)
}

func postCommitHookActive(ctx context.Context, rootPath string) bool {
	return isCheckoutRoot(ctx, rootPath) && githook.HookActive(ctx, rootPath, "post-commit")
}

func samePath(a, b string) bool {
	if resolved, err := filepath.EvalSymlinks(a); err == nil {
		a = resolved
	}
	if resolved, err := filepath.EvalSymlinks(b); err == nil {
		b = resolved
	}
	return filepath.Clean(a) == filepath.Clean(b)
}
