package git

import (
	"context"
	"fmt"
	"path/filepath"

	gitrepo "go.kenn.io/kit/git/repo"
	"go.kenn.io/kit/pathresolve"
)

// ResolveRepoFilter returns the registered root, or "" when lookup finds none.
// Dot prefers the main checkout. An explicit worktree has its own history.
func ResolveRepoFilter(ctx context.Context, abs, path string, lookup func(string) (string, error)) (string, error) {
	// Foreign drive paths can only be looked up as stored.
	if !filepath.IsAbs(abs) {
		return lookup(abs)
	}
	resolved, err := pathresolve.EvalSymlinksAllowMissing(abs)
	if err != nil {
		return "", err
	}
	if abs != resolved && path != "." {
		if stored, err := lookup(abs); err != nil || stored != "" {
			return stored, err
		}
	}
	root, err := registeredRoot(ctx, resolved, path == ".", lookup)
	if err != nil || root != "" || path == abs {
		return root, err
	}
	if stored, err := lookup(path); err != nil || stored == path {
		return stored, err
	}
	return "", nil
}

func registeredRoot(ctx context.Context, abs string, dot bool, lookup func(string) (string, error)) (string, error) {
	root, _ := gitrepo.Root(ctx, abs)
	if root == "" {
		return lookup(abs)
	}
	var exact string
	var err error
	if abs != root {
		exact, err = lookup(abs)
		if err != nil {
			return "", err
		}
	}
	main, _ := gitrepo.MainRoot(ctx, root)
	if dot && main != "" {
		root, main = main, root
	}
	enclosing, err := lookup(root)
	if err == nil && enclosing == "" && main != "" && main != root {
		enclosing, err = lookup(main)
	}
	if err != nil || exact == "" {
		return enclosing, err
	}
	if enclosing != "" && exact != enclosing {
		return "", fmt.Errorf("stored repository %q is now inside registered repository %q", exact, enclosing)
	}
	return exact, nil
}
