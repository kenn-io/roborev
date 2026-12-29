package autofix

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/roborev/internal/procutil"
)

type refineSubmoduleState struct {
	gitlink     string
	initialized bool
	head        string
	status      string
	artifacts   bool
}

const refineGitmodulesPath = ".gitmodules"

type SubmoduleSnapshot struct {
	submodules        map[string]refineSubmoduleState
	gitmodulesExists  bool
	gitmodulesContent string
	gitmodulesIndex   string
}

func (s SubmoduleSnapshot) HasSubmodules() bool { return len(s.submodules) > 0 }

func SnapshotSubmodules(ctx context.Context, repoPath string) (SubmoduleSnapshot, error) {
	gitlinks, gitmodulesIndex, err := readRefineSubmoduleIndex(ctx, repoPath)
	if err != nil {
		return SubmoduleSnapshot{}, err
	}
	gitmodulesExists, gitmodulesContent, err := readRefineGitmodules(repoPath)
	if err != nil {
		return SubmoduleSnapshot{}, err
	}

	snapshot := SubmoduleSnapshot{
		submodules:        make(map[string]refineSubmoduleState, len(gitlinks)),
		gitmodulesExists:  gitmodulesExists,
		gitmodulesContent: gitmodulesContent,
		gitmodulesIndex:   gitmodulesIndex,
	}
	for path, gitlink := range gitlinks {
		state := refineSubmoduleState{
			gitlink: gitlink,
		}
		initialized, err := isInitializedRefineSubmodule(ctx, repoPath, path)
		if err != nil {
			return SubmoduleSnapshot{}, err
		}
		state.initialized = initialized
		if initialized {
			head, err := refineSubmoduleHead(ctx, repoPath, path)
			if err != nil {
				return SubmoduleSnapshot{}, err
			}
			status, err := refineSubmoduleStatus(ctx, repoPath, path)
			if err != nil {
				return SubmoduleSnapshot{}, err
			}
			state.head = head
			state.status = status
		} else {
			artifacts, err := hasRefineSubmoduleArtifacts(repoPath, path)
			if err != nil {
				return SubmoduleSnapshot{}, err
			}
			state.artifacts = artifacts
		}
		snapshot.submodules[path] = state
	}
	return snapshot, nil
}

func ChangedSubmodules(
	ctx context.Context,
	repoPath string,
	before SubmoduleSnapshot,
) ([]string, error) {
	current, err := SnapshotSubmodules(ctx, repoPath)
	if err != nil {
		return nil, err
	}

	seen := make(map[string]struct{}, len(current.submodules))
	var changed []string
	changedSet := make(map[string]struct{})
	addChanged := func(path string) {
		if _, ok := changedSet[path]; ok {
			return
		}
		changedSet[path] = struct{}{}
		changed = append(changed, path)
	}
	for path, currentState := range current.submodules {
		seen[path] = struct{}{}
		beforeState, ok := before.submodules[path]
		if !ok || currentState != beforeState {
			addChanged(path)
		}
	}
	for path := range before.submodules {
		if _, ok := seen[path]; !ok {
			addChanged(path)
		}
	}
	if current.gitmodulesExists != before.gitmodulesExists ||
		current.gitmodulesContent != before.gitmodulesContent ||
		current.gitmodulesIndex != before.gitmodulesIndex {
		changedBeforeGitmodules := len(changed)
		for path := range current.submodules {
			addChanged(path)
		}
		for path := range before.submodules {
			addChanged(path)
		}
		if len(changed) == changedBeforeGitmodules {
			addChanged(refineGitmodulesPath)
		}
	}

	sort.Strings(changed)
	return changed, nil
}

func DirtySubmodules(snapshot SubmoduleSnapshot) []string {
	var paths []string
	for path, state := range snapshot.submodules {
		if state.initialized {
			if state.status != "" || (state.head != "" && state.gitlink != "" && state.head != state.gitlink) {
				paths = append(paths, path)
			}
			continue
		}
		if state.artifacts {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	return paths
}

// HasEdits reports whether repoPath or a submodule at any depth has uncommitted
// changes, including those that Git settings hide. A submodule on another commit
// does not count, because Git by default leaves it there when it switches branches.
func HasEdits(ctx context.Context, repoPath string) (bool, error) {
	out, err := refineGitCmd(ctx, "-C", repoPath, "status", "--porcelain=v2", "-z",
		"--no-renames", "--untracked-files=normal").Output()
	if err != nil {
		return false, fmt.Errorf("git status in %s: %w", repoPath, err)
	}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		// "1 .M S" is an unstaged change in a submodule. Its files are checked below.
		if entry != "" && !strings.HasPrefix(entry, "1 .M S") {
			return true, nil
		}
	}
	gitlinks, _, err := readRefineSubmoduleIndex(ctx, repoPath)
	if err != nil {
		return false, err
	}
	for path := range gitlinks {
		initialized, err := isInitializedRefineSubmodule(ctx, repoPath, path)
		if err != nil {
			return false, err
		}
		edited := false
		if initialized {
			edited, err = HasEdits(ctx, filepath.Join(repoPath, filepath.FromSlash(path)))
		} else {
			edited, err = hasRefineSubmoduleArtifacts(repoPath, path)
		}
		if edited || err != nil {
			return edited, err
		}
	}
	return false, nil
}

func refineGitCmd(ctx context.Context, args ...string) *exec.Cmd {
	return procutil.CommandContext(ctx, "git", args...)
}

// readRefineSubmoduleIndex returns the gitlink of every submodule and the blob
// of .gitmodules (empty when untracked) from one read of the index.
func readRefineSubmoduleIndex(ctx context.Context, repoPath string) (gitlinks map[string]string, gitmodules string, err error) {
	cmd := refineGitCmd(ctx, "-C", repoPath, "ls-files", "--stage", "-z")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, "", fmt.Errorf(
			"git ls-files for submodules: %w: %s",
			err,
			strings.TrimSpace(string(out)),
		)
	}

	gitlinks = make(map[string]string)
	for record := range strings.SplitSeq(string(out), "\x00") {
		if record == "" {
			continue
		}
		metadata, path, ok := strings.Cut(record, "\t")
		if !ok {
			return nil, "", fmt.Errorf("git ls-files returned malformed output: %s", record)
		}
		fields := strings.Fields(metadata)
		if len(fields) < 2 {
			return nil, "", fmt.Errorf("git ls-files returned malformed metadata: %s", metadata)
		}
		if fields[0] == "160000" {
			gitlinks[path] = fields[1]
		}
		// An unmerged file has one record per stage; keep the first.
		if path == refineGitmodulesPath && gitmodules == "" {
			gitmodules = fields[1]
		}
	}
	return gitlinks, gitmodules, nil
}

func isInitializedRefineSubmodule(ctx context.Context, repoPath, path string) (bool, error) {
	submodulePath := filepath.Join(repoPath, filepath.FromSlash(path))
	cmd := refineGitCmd(ctx, "-C", submodulePath, "rev-parse", "--show-toplevel")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			return false, nil
		}
		return false, fmt.Errorf(
			"git rev-parse --show-toplevel for submodule %s: %w: %s",
			path,
			err,
			strings.TrimSpace(string(out)),
		)
	}
	return sameRefinePath(strings.TrimSpace(string(out)), submodulePath), nil
}

func refineSubmoduleHead(ctx context.Context, repoPath, path string) (string, error) {
	cmd := refineGitCmd(ctx, "-C", filepath.Join(repoPath, filepath.FromSlash(path)), "rev-parse", "HEAD")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf(
			"git rev-parse HEAD for submodule %s: %w: %s",
			path,
			err,
			strings.TrimSpace(string(out)),
		)
	}
	return strings.TrimSpace(string(out)), nil
}

func refineSubmoduleStatus(ctx context.Context, repoPath, path string) (string, error) {
	cmd := refineGitCmd(ctx, "-C", filepath.Join(repoPath, filepath.FromSlash(path)), "-c", "status.showUntrackedFiles=normal", "status", "--porcelain")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf(
			"git status for submodule %s: %w: %s",
			path,
			err,
			strings.TrimSpace(string(out)),
		)
	}
	return strings.TrimSpace(string(out)), nil
}

func hasRefineSubmoduleArtifacts(repoPath, path string) (bool, error) {
	entries, err := os.ReadDir(filepath.Join(repoPath, filepath.FromSlash(path)))
	if err == nil {
		return len(entries) > 0, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("read submodule path %s: %w", path, err)
}

func readRefineGitmodules(repoPath string) (bool, string, error) {
	content, err := os.ReadFile(filepath.Join(repoPath, ".gitmodules"))
	if err == nil {
		return true, string(content), nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, "", nil
	}
	return false, "", fmt.Errorf("read .gitmodules: %w", err)
}

func sameRefinePath(a, b string) bool {
	return canonicalRefinePath(a) == canonicalRefinePath(b)
}

func canonicalRefinePath(path string) string {
	absPath, err := filepath.Abs(path)
	if err == nil {
		path = absPath
	}
	resolved, err := pathresolve.EvalSymlinks(path)
	if err == nil {
		path = resolved
	}
	return filepath.Clean(path)
}
