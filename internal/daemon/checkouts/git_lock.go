// Package checkouts creates and removes the Git worktrees that reviews run in, and runs Git in
// repositories that are not trusted.
package checkouts

import (
	"context"
	"path/filepath"
	"sync"
)

var gitMetadataLocks sync.Map

func canonicalPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return filepath.Clean(path)
}

func LockGitMetadata(repoPath string) func() {
	lock := gitMetadataLock(repoPath)
	lock <- struct{}{}
	return func() { <-lock }
}

func gitMetadataLock(repoPath string) chan struct{} {
	key := canonicalPath(repoPath)
	value, _ := gitMetadataLocks.LoadOrStore(key, make(chan struct{}, 1))
	return value.(chan struct{})
}

func LockGitMetadataContext(ctx context.Context, repoPath string) (func(), error) {
	lock := gitMetadataLock(repoPath)
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
