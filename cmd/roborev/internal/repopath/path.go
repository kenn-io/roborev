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
		return LookupBare(ctx, api, id.Arg, id.PathCandidate)
	}
	return Lookup(ctx, api, id.Arg, id.Root)
}

// History falls back to the main checkout only for read-only history requests.
func (id Identifier) History(ctx context.Context, api *roborevclient.Client) (*generated.GetRepoResponse, error) {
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
func LookupBare(ctx context.Context, api *roborevclient.Client, arg, pathCandidate string) (*generated.GetRepoResponse, error) {
	byName, nameErr := api.GetRepo(ctx, &generated.GetRepoRequestOptions{
		Query: &generated.GetRepoQuery{Identifier: arg, ByPath: new(false)},
	})
	if nameErr != nil && !NotFound(nameErr) {
		return nil, nameErr
	}

	byPath, pathErr := api.GetRepo(ctx, &generated.GetRepoRequestOptions{
		Query: &generated.GetRepoQuery{Identifier: pathCandidate, ByPath: new(true)},
	})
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
	path, err := filepath.Abs(arg)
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

func fetchEnclosingRepo(ctx context.Context, api *roborevclient.Client, root string) (*generated.GetRepoResponse, error) {
	enclosing, err := Fetch(ctx, api, root)
	if NotFound(err) {
		// A stored path can now be inside an unregistered worktree.
		if main, gitErr := git.MainCheckoutRoot(ctx, root); gitErr == nil && main != root {
			return Fetch(ctx, api, main)
		}
	}
	return enclosing, err
}

// Lookup returns nil when the caller should use the resolved identifier.
// A retired checkout can become an ordinary subdirectory of another repository.
func Lookup(ctx context.Context, api *roborevclient.Client, arg, root string) (*generated.GetRepoResponse, error) {
	if !filepath.IsAbs(root) {
		return nil, nil
	}
	path, err := filepath.Abs(arg)
	if err != nil || path == root {
		return nil, err
	}
	exact, err := Fetch(ctx, api, path)
	var checkout string
	if arg == "." {
		checkout, _ = gitrepo.Root(ctx, path)
		if NotFound(err) && checkout != "" && checkout != path && checkout != root {
			path = checkout
			exact, err = Fetch(ctx, api, path)
		}
	}
	if NotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if checkout != "" && checkout != path {
		root = checkout
	}
	enclosing, err := fetchEnclosingRepo(ctx, api, root)
	if NotFound(err) {
		return exact, nil
	}
	if err != nil {
		return nil, err
	}
	if exact.Repo.ID == enclosing.Repo.ID {
		return exact, nil
	}
	if checkout == path {
		return nil, fmt.Errorf("worktree and main checkout have separate histories; pass the full path to select one: %s or %s", path, root)
	}
	return nil, nestedRepoError(exact, enclosing)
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
