package git

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"
)

type RepoConflictError struct {
	Stored, Enclosing string
	Worktree          bool
}

func (e *RepoConflictError) Error() string {
	return fmt.Sprintf("stored repository %q is now inside registered repository %q", e.Stored, e.Enclosing)
}

// HasParentComponent reports whether cleaning path can skip a filesystem traversal.
func HasParentComponent(path string) bool {
	return strings.Contains("/"+filepath.ToSlash(path)+"/", "/../")
}

// ResolveRepoFilter returns the registered root, or "" when lookup finds none.
// Dot prefers the main checkout. An explicit worktree has its own history.
func ResolveRepoFilter(ctx context.Context, abs, path string, lookup func(string) (string, error)) (string, error) {
	// Foreign drive paths can only be looked up as stored.
	if !filepath.IsAbs(abs) {
		return lookup(abs)
	}
	root, err := RegisteredRoot(ctx, abs, path == ".", false, lookup)
	if err != nil || root != "" || path == abs {
		return root, err
	}
	if stored, err := lookup(path); err != nil || stored == path {
		return stored, err
	}
	return "", nil
}

// RegisteredRoot checks the stored path before following links or using Git's root.
// Repo commands leave an unmatched path to the caller and check dot for split histories.
func RegisteredRoot(ctx context.Context, abs string, dot, repoCommand bool, lookup func(string) (string, error)) (string, error) {
	if HasParentComponent(abs) {
		target, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return "", nil
		}
		abs = target
	}
	root, _ := gitrepo.Root(ctx, abs)
	var exact string
	var err error
	if abs != root || (dot && repoCommand) {
		exact, err = lookupStoredPath(abs, root, lookup)
		if err != nil {
			return "", err
		}
	}
	if root == "" {
		return exact, nil
	}
	if repoCommand && dot && exact == "" && abs != root {
		exact, err = lookup(root)
		if err != nil {
			return "", err
		}
	}
	if repoCommand && exact == "" {
		return "", nil
	}
	main, _ := gitrepo.MainRoot(ctx, root)
	worktree := dot && repoCommand && exact == root
	if dot && main != "" && (!repoCommand || worktree) {
		root, main = main, root
	}
	if exact == root {
		return exact, nil
	}
	enclosing, err := lookup(root)
	if err == nil && enclosing == "" && main != "" && main != root && main != exact {
		enclosing, err = lookup(main)
	}
	if err != nil || exact == "" {
		return enclosing, err
	}
	if enclosing != "" && exact != enclosing {
		return "", &RepoConflictError{Stored: exact, Enclosing: enclosing, Worktree: worktree}
	}
	return exact, nil
}

func lookupStoredPath(abs, root string, lookup func(string) (string, error)) (string, error) {
	exact, err := lookup(abs)
	if err != nil || exact != "" {
		return exact, err
	}
	if target, err := filepath.EvalSymlinks(abs); err == nil && target != abs && target != root {
		return lookup(target)
	}
	return "", nil
}
