// Package repopath resolves CLI paths against Git checkouts and stored repositories.
package repopath

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/git"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

type Identifier struct {
	Arg, Root, PathCandidate string
}

func Resolve(ctx context.Context, arg string) (Identifier, error) {
	if IsExplicit(arg) {
		root, err := Root(ctx, arg)
		return Identifier{Arg: arg, Root: root}, err
	}
	candidate, _ := BareCandidate(ctx, arg)
	return Identifier{Arg: arg, Root: arg, PathCandidate: candidate}, nil
}

func (id Identifier) Get(ctx context.Context, api *roborevclient.Client) (*generated.GetRepoResponse, error) {
	if exact, err := id.Lookup(ctx, api); err != nil || exact != nil {
		return exact, err
	}
	return Fetch(ctx, api, id.Root)
}

func (id Identifier) Lookup(ctx context.Context, api *roborevclient.Client) (*generated.GetRepoResponse, error) {
	if id.PathCandidate != "" {
		return LookupBare(ctx, api, id.Arg, id.PathCandidate, false)
	}
	return Lookup(ctx, api, id.Arg, id.Root)
}

// History falls back to the main checkout only for read-only history requests.
func (id Identifier) History(ctx context.Context, api *roborevclient.Client) (*generated.GetRepoResponse, error) {
	if id.PathCandidate != "" {
		return LookupBare(ctx, api, id.Arg, id.PathCandidate, true)
	}
	repo, err := id.Get(ctx, api)
	if NotFound(err) && filepath.IsAbs(id.Root) {
		if main, gitErr := git.MainCheckoutRoot(ctx, id.Root); gitErr == nil && main != id.Root {
			return Fetch(ctx, api, main)
		}
	}
	return repo, err
}

func NotFound(err error) bool {
	var status interface{ StatusCode() int }
	return errors.As(err, &status) && status.StatusCode() == http.StatusNotFound
}

// BareCandidate returns a local path candidate for a bare argument when it
// names an existing directory that is either a git repository root itself or
// outside any git repository. Subdirectories inside an enclosing git repository
// return false so they cannot silently resolve to the enclosing repository.
func BareCandidate(ctx context.Context, identifier string) (string, bool) {
	info, err := os.Stat(identifier)
	if err != nil || !info.IsDir() {
		return "", false
	}

	absPath, err := filepath.Abs(identifier)
	if err != nil {
		return "", false
	}

	repoRoot, err := gitrepo.Root(ctx, absPath)
	if err != nil {
		return absPath, true
	}

	rootInfo, err := os.Stat(repoRoot)
	if err != nil || !os.SameFile(info, rootInfo) {
		return "", false
	}

	return repoRoot, true
}

// LookupBare checks both the repository name and the local path for a bare argument.
func LookupBare(ctx context.Context, api *roborevclient.Client, arg, pathCandidate string, history bool) (*generated.GetRepoResponse, error) {
	byName, nameErr := api.GetRepo(ctx, &generated.GetRepoRequestOptions{
		Query: &generated.GetRepoQuery{Identifier: arg, ByPath: new(false)},
	})
	if nameErr != nil && !NotFound(nameErr) {
		return nil, nameErr
	}

	candidate := Identifier{Arg: arg, Root: pathCandidate}
	get := candidate.Get
	if history {
		get = candidate.History
	}
	byPath, pathErr := get(ctx, api)
	if pathErr != nil && !NotFound(pathErr) {
		return nil, pathErr
	}

	switch {
	case nameErr == nil && pathErr == nil:
		if byName.Repo.ID == byPath.Repo.ID {
			return byName, nil
		}
		return nil, fmt.Errorf(
			"repository %q is ambiguous; matches both a name and a local repository path; use a repository path:\n  %s (name: %s)\n  %s (name: %s)",
			arg,
			byName.Repo.RootPath, byName.Repo.Name,
			byPath.Repo.RootPath, byPath.Repo.Name,
		)
	case nameErr == nil:
		return byName, nil
	case pathErr == nil:
		return byPath, nil
	default:
		return nil, nameErr
	}
}

func Root(ctx context.Context, arg string) (string, error) {
	path, err := checkedAbs(arg, true)
	if err != nil {
		return "", err
	}

	root, err := gitrepo.Root(ctx, path)
	if err != nil {
		return path, nil // A stored checkout may no longer exist.
	}

	if arg == "." {
		main, err := git.MainCheckoutRoot(ctx, path)
		if err != nil {
			return "", fmt.Errorf("resolve main checkout: %w", err)
		}
		root = main
	}
	return root, nil
}

func Fetch(ctx context.Context, api *roborevclient.Client, identifier string) (*generated.GetRepoResponse, error) {
	return api.GetRepo(ctx, &generated.GetRepoRequestOptions{
		Query: &generated.GetRepoQuery{Identifier: identifier, ByPath: new(filepath.IsAbs(identifier))},
	})
}

// Lookup returns nil when the caller should use the resolved identifier.
// A retired checkout can become an ordinary subdirectory of another repository.
func Lookup(ctx context.Context, api *roborevclient.Client, arg, root string) (*generated.GetRepoResponse, error) {
	if !filepath.IsAbs(root) {
		return nil, nil
	}
	path, err := checkedAbs(arg, true)
	if err != nil || path == root {
		return nil, err
	}
	entries := make(map[string]*generated.GetRepoResponse)
	matched, err := git.RegisteredRoot(ctx, path, arg == ".", true, func(candidate string) (string, error) {
		entry, err := Fetch(ctx, api, candidate)
		if NotFound(err) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		entries[candidate] = entry
		return candidate, nil
	})
	if conflict, ok := errors.AsType[*git.RepoConflictError](err); ok {
		exact, enclosing := entries[conflict.Stored], entries[conflict.Enclosing]
		if exact.Repo.ID == enclosing.Repo.ID {
			return exact, nil
		}
		if conflict.Worktree {
			return nil, fmt.Errorf("worktree and main checkout have separate histories; pass the full path to select one: %s or %s", conflict.Stored, conflict.Enclosing)
		}
		return nil, nestedRepoError(exact, enclosing)
	}
	return entries[matched], err
}

func nestedRepoError(exact, enclosing *generated.GetRepoResponse) error {
	return fmt.Errorf("%s is stored as repository %q, but Git now resolves it to repository %q at %s\n"+
		"To select %q, pass its name. If both repositories share that name, first run `roborev repo rename %s <new-name>`.\n"+
		"To select %q, pass %s",
		exact.Repo.RootPath, exact.Repo.Name, enclosing.Repo.Name, enclosing.Repo.RootPath,
		exact.Repo.Name, enclosing.Repo.RootPath,
		enclosing.Repo.Name, enclosing.Repo.RootPath)
}

func IsExplicit(path string) bool {
	path = filepath.ToSlash(path)
	return filepath.IsAbs(path) || path == "." || path == ".." ||
		strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../")
}

// MoveTarget resolves the second argument to roborev repo move.
// It accepts:
//   - "." or relative paths starting with ./ or ../
//   - absolute paths
//   - bare identifiers (treated as relative to cwd)
//
// Inside a git repository, return the main checkout.
func MoveTarget(ctx context.Context, p string) (string, error) {
	if err := checkMoveDirectory(p); err != nil {
		return "", err
	}
	root, err := git.MainCheckoutRoot(ctx, p)
	if err == nil {
		err = checkMoveDirectory(root)
	}
	if err == nil {
		_, err = gitrepo.Root(ctx, root)
	}
	return filepath.ToSlash(root), err
}

func checkMoveDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("cannot use new repository path: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("new repository path %q is not a directory", path)
	}
	return nil
}

// checkedAbs preserves stored paths unless cleaning .. crosses a symlink.
func checkedAbs(path string, repoCommand bool) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil || abs == path {
		return abs, err
	}
	typed, err := os.Stat(path)
	if err != nil && !git.HasParentComponent(path) {
		return abs, nil // Removed checkouts can still have history.
	}
	if clean, err := os.Stat(abs); typed != nil && err == nil && os.SameFile(typed, clean) {
		return abs, nil
	}
	if repoCommand {
		return "", fmt.Errorf("cannot verify the destination of %q; pass the resolved path", path)
	}
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		// Join would collapse link/.. before following the link.
		path = cwd + string(filepath.Separator) + path
	}
	return filepath.EvalSymlinks(path)
}
