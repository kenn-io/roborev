package githook

import (
	"bytes"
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

var repoHookNames = []string{"post-commit", "post-rewrite", "pre-push"}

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
	for _, name := range repoHookNames {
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

type hookFileSnapshot struct {
	path   string
	exists bool
	mode   os.FileMode
	data   []byte
	link   string
}

func snapshotDirect(path string) (hookFileSnapshot, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return hookFileSnapshot{path: path}, nil
	}
	if err != nil {
		return hookFileSnapshot{}, err
	}
	state := hookFileSnapshot{path: path, exists: true, mode: info.Mode()}
	if info.Mode()&os.ModeSymlink != 0 {
		state.link, err = os.Readlink(path)
		return state, err
	}
	state.data, err = os.ReadFile(path)
	return state, err
}

// snapshotHookFile records path and, for a symlink, every file it leads to.
func snapshotHookFile(path string) ([]hookFileSnapshot, error) {
	state, err := snapshotDirect(path)
	if err != nil {
		return nil, err
	}
	if state.mode&os.ModeSymlink == 0 {
		return []hookFileSnapshot{state}, nil
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	snapshots, err := snapshotHookFile(target)
	if err != nil {
		return nil, err
	}
	return append(snapshots, state), nil
}

func sameHookFile(a, b hookFileSnapshot) bool {
	return a.exists == b.exists && a.mode == b.mode && a.link == b.link && bytes.Equal(a.data, b.data)
}

func restoreHookFile(state hookFileSnapshot) error {
	if err := os.Remove(state.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !state.exists {
		return nil
	}
	if state.mode&os.ModeSymlink != 0 {
		return os.Symlink(state.link, state.path)
	}
	mode := state.mode & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
	if err := os.WriteFile(state.path, state.data, mode); err != nil {
		return err
	}
	return os.Chmod(state.path, mode)
}

// InstallRepoWithUndo installs hooks and returns an undo that puts back the
// hook files it changed and removes directories it created.
// The caller invokes undo when installation or a later setup step fails. Undo
// leaves alone, and reports, a file someone else changed after the install.
// A file that can't be recorded fails the call before anything is written.
func InstallRepoWithUndo(ctx context.Context, root string, opts InstallOptions) (func() error, error) {
	dir, err := gitrepo.HooksPath(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("get hooks path: %w", err)
	}
	var paths []string
	for _, name := range repoHookNames {
		paths = append(paths, filepath.Join(dir, name))
	}
	var before []hookFileSnapshot
	for _, path := range paths {
		states, err := snapshotHookFile(path)
		if err != nil {
			return nil, err
		}
		before = append(before, states...)
	}
	var createdDirs []string
	for current := dir; ; current = filepath.Dir(current) {
		if _, err := os.Stat(current); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		createdDirs = append(createdDirs, current)
	}

	installErr := os.MkdirAll(dir, 0o755)
	if installErr == nil {
		installErr = InstallAllWithOptions(dir, opts)
	}
	after := make([]hookFileSnapshot, len(before))
	for i, file := range before {
		after[i], err = snapshotDirect(file.path)
		if err != nil {
			installErr = errors.Join(installErr, err)
		}
	}
	undo := func() error {
		var errs []error
		for i, file := range before {
			if sameHookFile(file, after[i]) {
				continue
			}
			current, err := snapshotDirect(file.path)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !sameHookFile(current, after[i]) {
				errs = append(errs, fmt.Errorf("%s changed during setup", file.path))
				continue
			}
			if err := restoreHookFile(file); err != nil {
				errs = append(errs, err)
			}
		}
		for _, dir := range createdDirs {
			if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	return undo, installErr
}
