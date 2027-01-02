package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// DirtyDiffSet holds uncommitted file paths and diffs captured from a single
// temporary tree snapshot so filtered and security diffs describe the exact
// same working-tree state without mutating the repository's index or objects.
type DirtyDiffSet struct {
	DirtyFiles          []string
	Diff                string
	SecurityDiff        string
	HasIncluded         bool
	HasSecurityIncluded bool
}

// CaptureDirtyDiffSet snapshots the working tree (tracked edits, deletions,
// and readable untracked files) into a temporary index and object directory,
// then asks Git for both the normal diff (using excludes) and the security
// diff (using securityExcludes) against the same immutable tree object.
func CaptureDirtyDiffSet(
	ctx context.Context, repoPath string, excludes, securityExcludes []string,
) (DirtyDiffSet, error) {
	baseRef, err := snapshotBaseRef(ctx, repoPath)
	if err != nil {
		return DirtyDiffSet{}, err
	}

	tmpDir, err := os.MkdirTemp("", "roborev-dirty-snap-")
	if err != nil {
		return DirtyDiffSet{}, fmt.Errorf("create dirty snapshot dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	tmpIndex := filepath.Join(tmpDir, "index")
	tmpObjDir := filepath.Join(tmpDir, "objects")
	if err := os.MkdirAll(tmpObjDir, 0o700); err != nil {
		return DirtyDiffSet{}, fmt.Errorf("create dirty snapshot object dir: %w", err)
	}

	indexPath, err := gitPath(ctx, repoPath, "index")
	if err != nil {
		return DirtyDiffSet{}, fmt.Errorf("resolve git index path: %w", err)
	}
	if data, err := os.ReadFile(indexPath); err == nil {
		if err := os.WriteFile(tmpIndex, data, 0o600); err != nil {
			return DirtyDiffSet{}, fmt.Errorf("copy git index: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return DirtyDiffSet{}, fmt.Errorf("read git index: %w", err)
	}

	realObjDir, err := gitPath(ctx, repoPath, "objects")
	if err != nil {
		return DirtyDiffSet{}, fmt.Errorf("resolve git objects dir: %w", err)
	}

	snapEnv := snapshotGitEnv(tmpIndex, tmpObjDir, realObjDir)

	// Stage tracked modifications and deletions into the temporary index.
	addTracked := newGitCmdContext(ctx, "-c", "core.safecrlf=false", "add", "-u", "--sparse")
	addTracked.Dir = repoPath
	addTracked.Env = append(addTracked.Environ(), snapEnv...)
	if _, err := gitOutput(addTracked); err != nil {
		return DirtyDiffSet{}, fmt.Errorf("snapshot tracked changes: %w", err)
	}

	// Discover untracked files once and stage readable non-local-kata entries
	// into the temporary index.
	lsCmd := newGitCmdContext(ctx, "ls-files", "-z", "--others", "--exclude-standard", "--", ".")
	lsCmd.Dir = repoPath
	untrackedOut, err := gitOutput(lsCmd)
	if err != nil {
		return DirtyDiffSet{}, fmt.Errorf("list untracked files: %w", err)
	}

	var untrackedPaths strings.Builder
	var untrackedLocalKata []string
	for file := range strings.SplitSeq(string(untrackedOut), "\x00") {
		if file == "" || strings.HasSuffix(file, "/") {
			continue
		}
		if path.Base(file) == ".kata.local.toml" {
			untrackedLocalKata = append(untrackedLocalKata, file)
			continue
		}
		readable, err := isSnapshotReadable(filepath.Join(repoPath, file))
		if err != nil {
			return DirtyDiffSet{}, fmt.Errorf("read untracked file %q: %w", file, err)
		}
		if readable {
			untrackedPaths.WriteString(file)
			untrackedPaths.WriteByte(0)
		}
	}

	if untrackedPaths.Len() > 0 {
		addUntracked := newGitCmdContext(
			ctx, "-c", "core.safecrlf=false", "--literal-pathspecs",
			"add", "-f", "--sparse", "--pathspec-from-file=-", "--pathspec-file-nul",
		)
		addUntracked.Dir = repoPath
		addUntracked.Env = append(addUntracked.Environ(), snapEnv...)
		addUntracked.Stdin = strings.NewReader(untrackedPaths.String())
		if _, err := gitOutput(addUntracked); err != nil {
			return DirtyDiffSet{}, fmt.Errorf("snapshot untracked files: %w", err)
		}
	}

	writeTree := newGitCmdContext(ctx, "write-tree")
	writeTree.Dir = repoPath
	writeTree.Env = append(writeTree.Environ(), snapEnv...)
	treeOut, err := gitOutput(writeTree)
	if err != nil {
		return DirtyDiffSet{}, fmt.Errorf("write dirty snapshot tree: %w", err)
	}
	snapshotTree := strings.TrimSpace(string(treeOut))

	dirtyFiles, err := snapshotDiffPaths(ctx, repoPath, baseRef, snapshotTree, nil, false, snapEnv)
	if err != nil {
		return DirtyDiffSet{}, fmt.Errorf("list dirty snapshot files: %w", err)
	}
	if len(untrackedLocalKata) > 0 {
		dirtyFiles = append(dirtyFiles, untrackedLocalKata...)
		slices.Sort(dirtyFiles)
		dirtyFiles = slices.Compact(dirtyFiles)
	}

	stagedReverted := false
	if len(dirtyFiles) == 0 {
		// Handle index-only state where a tracked change was staged and then
		// reverted in the working tree (net tree equals HEAD, but git status is dirty).
		dirtyFiles, err = GetDirtyFilesChangedCtx(ctx, repoPath)
		if err != nil {
			return DirtyDiffSet{}, fmt.Errorf("get dirty files: %w", err)
		}
		if len(dirtyFiles) == 0 {
			return DirtyDiffSet{}, nil
		}
		stagedReverted = true
	}

	diffBytes, err := reviewDiffOutput(ctx, repoPath, snapshotDiffArgs(baseRef, snapshotTree, excludes), snapEnv...)
	if err != nil {
		return DirtyDiffSet{}, fmt.Errorf("get dirty diff: %w", err)
	}
	diffStr := string(diffBytes)

	var secDiffStr string
	if slices.Equal(excludes, securityExcludes) {
		secDiffStr = diffStr
	} else {
		secBytes, err := reviewDiffOutput(ctx, repoPath, snapshotDiffArgs(baseRef, snapshotTree, securityExcludes), snapEnv...)
		if err != nil {
			return DirtyDiffSet{}, fmt.Errorf("get security dirty diff: %w", err)
		}
		secDiffStr = string(secBytes)
	}

	hasIncluded := diffStr != ""
	if !hasIncluded {
		if stagedReverted {
			hasIncluded, err = HasReviewableDirtyChanges(repoPath, excludes...)
		} else {
			var paths []string
			paths, err = snapshotDiffPaths(ctx, repoPath, baseRef, snapshotTree, excludes, true, snapEnv)
			hasIncluded = len(paths) > 0
		}
		if err != nil {
			return DirtyDiffSet{}, fmt.Errorf("check reviewable dirty changes: %w", err)
		}
	}

	hasSecIncluded := secDiffStr != ""
	if !hasSecIncluded {
		if slices.Equal(excludes, securityExcludes) {
			hasSecIncluded = hasIncluded
		} else if stagedReverted {
			hasSecIncluded, err = HasReviewableDirtyChanges(repoPath, securityExcludes...)
		} else {
			var paths []string
			paths, err = snapshotDiffPaths(ctx, repoPath, baseRef, snapshotTree, securityExcludes, true, snapEnv)
			hasSecIncluded = len(paths) > 0
		}
		if err != nil {
			return DirtyDiffSet{}, fmt.Errorf("check security reviewable dirty changes: %w", err)
		}
	}

	return DirtyDiffSet{
		DirtyFiles:          dirtyFiles,
		Diff:                diffStr,
		SecurityDiff:        secDiffStr,
		HasIncluded:         hasIncluded,
		HasSecurityIncluded: hasSecIncluded,
	}, nil
}

func snapshotBaseRef(ctx context.Context, repoPath string) (string, error) {
	if sha, err := ResolveSHACtx(ctx, repoPath, "HEAD"); err == nil && sha != "" {
		return sha, nil
	}
	cmd := newGitCmdContext(ctx, "hash-object", "-t", "tree", "--stdin")
	cmd.Dir = repoPath
	cmd.Stdin = strings.NewReader("")
	out, err := gitOutput(cmd)
	if err != nil {
		return "", fmt.Errorf("resolve empty tree: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func gitPath(ctx context.Context, repoPath, rel string) (string, error) {
	cmd := newGitCmdContext(ctx, "rev-parse", "--git-path", rel)
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(string(out))
	if !filepath.IsAbs(p) {
		p = filepath.Join(repoPath, p)
	}
	return filepath.Clean(p), nil
}

func snapshotGitEnv(tmpIndex, tmpObjDir, realObjDir string) []string {
	altDirs := quoteGitAlternateObjectDir(realObjDir)
	if existing := os.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES"); existing != "" {
		altDirs = altDirs + string(os.PathListSeparator) + existing
	}
	return []string{
		"GIT_INDEX_FILE=" + tmpIndex,
		"GIT_OBJECT_DIRECTORY=" + tmpObjDir,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + altDirs,
	}
}

func quoteGitAlternateObjectDir(dir string) string {
	needsQuote := strings.ContainsAny(dir, string(os.PathListSeparator)+"\"\\\n\r")
	if !needsQuote {
		return dir
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := range len(dir) {
		switch dir[i] {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteByte(dir[i])
		default:
			b.WriteByte(dir[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

func snapshotDiffArgs(baseRef, snapshotTree string, extraExcludes []string) []string {
	args := []string{"diff", baseRef, snapshotTree, "--", "."}
	args = append(args, excludedPathPatterns...)
	args = append(args, FormatExcludeArgs(extraExcludes)...)
	return args
}

func snapshotDiffPaths(
	ctx context.Context, repoPath, baseRef, snapshotTree string,
	extraExcludes []string, applyBuiltins bool, snapEnv []string,
) ([]string, error) {
	args := []string{"diff", "--no-renames", "--ignore-submodules=none", "--name-only", "-z", baseRef, snapshotTree, "--", "."}
	if applyBuiltins {
		args = append(args, excludedPathPatterns...)
		args = append(args, FormatExcludeArgs(extraExcludes)...)
	}
	cmd := newGitCmdContext(ctx, args...)
	cmd.Dir = repoPath
	cmd.Env = append(cmd.Environ(), snapEnv...)
	out, err := gitOutput(cmd)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	paths := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// isSnapshotReadable reports whether git can hash an untracked path into the
// temporary snapshot index. Regular files are opened to check permissions,
// symlinks are accepted without dereferencing (Git hashes the link target), and
// special files such as FIFOs or sockets are skipped so git add never blocks.
func isSnapshotReadable(p string) (bool, error) {
	info, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return true, nil
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	_ = f.Close()
	return true, nil
}
