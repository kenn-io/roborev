package githook

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	gitrepo "go.kenn.io/kit/git/repo"
)

// ErrHooksOutsideGit is returned when a checkout's effective hooks directory,
// or a hook symlink in it, lies outside its git directories.
var ErrHooksOutsideGit = errors.New("hooks directory is outside the git directory")

var ErrHookNotExecutable = errors.New("hook is not executable")

// HookNames lists the primary hook followed by its companions.
var HookNames = []string{"post-commit", "post-rewrite", "pre-push", "post-applypatch"}

// PrepareRepoInstall reports, without writing anything, whether installation
// would write outside the checkout's git directories or meet a hook it can't
// extend. It returns ErrHooksOutsideGit or an error wrapping ErrNonShellHook.
func PrepareRepoInstall(ctx context.Context, root string) error {
	inside, err := HooksInsideGitDir(ctx, root)
	if err != nil {
		return err
	}
	if !inside {
		return ErrHooksOutsideGit
	}
	dir, err := gitrepo.HooksPath(ctx, root)
	if err != nil {
		return fmt.Errorf("get hooks path: %w", err)
	}
	for _, name := range HookNames {
		content, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s hook: %w", name, err)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil {
				return fmt.Errorf("stat %s hook: %w", name, err)
			}
			if info.Mode().Perm()&0o111 == 0 {
				return fmt.Errorf("%s: %w", name, ErrHookNotExecutable)
			}
		}
		if !isShellHook(string(content)) {
			return fmt.Errorf("%s hook: %w", name, ErrNonShellHook)
		}
	}
	return nil
}
