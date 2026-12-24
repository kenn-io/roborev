package git

import (
	"context"
	"fmt"
	"path/filepath"

	gitrepo "go.kenn.io/kit/git/repo"
)

type RepoConflictError struct {
	Stored, Enclosing string
	Worktree          bool
}

func (e *RepoConflictError) Error() string {
	return fmt.Sprintf("stored repository %q is now inside registered repository %q", e.Stored, e.Enclosing)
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
	root, _ := gitrepo.Root(ctx, abs)
	var exact string
	var err error
	if abs != root || (dot && repoCommand) {
		exact, err = lookup(abs)
		if err != nil {
			return "", err
		}
		if exact == "" {
			if target, linkErr := filepath.EvalSymlinks(abs); linkErr == nil && target != abs && target != root {
				exact, err = lookup(target)
				if err != nil {
					return "", err
				}
			}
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
