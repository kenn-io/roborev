package git

import (
	"context"
	"fmt"

	gitrepo "go.kenn.io/kit/git/repo"
)

// ResolveRepoFilter returns the registered root, or "" when lookup finds none.
// Dot prefers the main checkout. An explicit worktree has its own history.
func ResolveRepoFilter(ctx context.Context, abs string, dot bool, lookup func(string) (string, error)) (string, error) {
	root, _ := gitrepo.Root(ctx, abs)
	if root == "" {
		return lookup(abs)
	}
	main, _ := gitrepo.MainRoot(ctx, root)
	if dot && main != "" && main != root {
		if stored, err := lookup(main); err != nil || stored != "" {
			return stored, err
		}
	}
	var exact string
	var err error
	if !dot && abs != root {
		exact, err = lookup(abs)
		if err != nil {
			return "", err
		}
	}
	enclosing, err := lookup(root)
	if err == nil && enclosing == "" && !dot && main != "" && main != root {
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
