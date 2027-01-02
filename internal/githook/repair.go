package githook

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/agenthook"
	gitcmd "go.kenn.io/kit/git/cmd"
	gitrepo "go.kenn.io/kit/git/repo"
	"go.kenn.io/kit/pathresolve"
	"golang.org/x/mod/semver"

	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/version"
)

// runner shells out through kit's defensive git runner so inherited git
// environment variables do not affect repository discovery.
var runner = gitcmd.New()

// IgnoredHooksWarning explains how to select the installed hooks when
// Git uses another directory.
func IgnoredHooksWarning(ctx context.Context, root string) string {
	if NotInstalled(ctx, root, "post-commit") {
		return ""
	}
	installed, err := gitrepo.HooksPath(ctx, root)
	if err != nil {
		return ""
	}
	effective, err := git.EffectiveHooksPath(ctx, root)
	if err != nil || canonicalizePath(installed) == canonicalizePath(effective) {
		return ""
	}
	return fmt.Sprintf("Warning: Reviews may not run. roborev installed hooks in %s, but core.hooksPath points Git to %s.\n"+
		"Ignore this warning if the hooks there already run roborev or this repo's hooks.\n"+
		"To use this repo's own hooks, run: %s\n"+
		"Hooks in %s will then stop running in this repo.", installed, effective, hooksPathCommand(runtime.GOOS, root, installed), effective)
}

// hooksPathCommand builds the command that points core.hooksPath at dir in the
// repository at root.
func hooksPathCommand(goos, root, dir string) string {
	// BuildCommand fails only for a blank executable.
	commands, _ := agenthook.BuildCommand("git", "-C", root, "config", "--local", "core.hooksPath", dir)
	if goos != "windows" {
		return commands.POSIX
	}
	// PowerShell expands $ and backticks inside double quotes.
	if strings.ContainsAny(root+dir, "$`") {
		return commands.PowerShell
	}
	return fmt.Sprintf("git -C \"%s\" config --local core.hooksPath \"%s\"", root, dir)
}

// RepairRepoHooks rewrites roborev-managed hooks in repoPath so they invoke
// binaryPath. With keepWorking, a hook keeps the path installedWorkingBinary returns.
// Only hook files containing roborev marker comments are modified; unmanaged
// hooks are left alone. Returns whether any managed hooks were found. A repoPath
// that is not a git repository is not an error: it reports (false, nil) so
// callers can sweep registered repos that may have been deleted.
func RepairRepoHooks(ctx context.Context, repoPath, binaryPath string, keepWorking bool) (bool, error) {
	root, err := gitrepo.Root(ctx, repoPath)
	if err != nil {
		return false, nil
	}
	hooksDir, err := gitrepo.HooksPath(ctx, root)
	if err != nil {
		return false, fmt.Errorf("get hooks path: %w", err)
	}

	var found bool
	var errs []error
	for _, hookName := range HookNames {
		managed, err := repairHook(ctx, hooksDir, hookName, binaryPath, keepWorking)
		found = found || managed
		if err != nil {
			errs = append(errs, fmt.Errorf("%s hook: %w", hookName, err))
		}
	}

	return found, errors.Join(errs...)
}

func repairHook(ctx context.Context, dir, name, binary string, keepWorking bool) (bool, error) {
	path := filepath.Join(dir, name)
	managed, err := hookFileHasRoborevMarker(path, name)
	if err != nil {
		return false, err
	}
	migrate := false
	if isHuskyWrapperDir(dir) {
		dir = filepath.Dir(dir)
		migrate = managed
		if !managed {
			managed, err = hookFileHasRoborevMarker(filepath.Join(dir, name), name)
		}
	}
	if !managed {
		return false, err
	}
	if keepWorking {
		checkPath := filepath.Join(dir, name)
		if migrate {
			checkPath = path
		}
		if content, readErr := os.ReadFile(checkPath); readErr == nil && !hookInvokesRoborevInDir(dir, name, string(content)) {
			// Leave hooks the user disabled by commenting out commands alone
			// during automatic startup repair; explicit init or hook repair
			// restores them.
			return false, nil
		}
	}
	if err := installWithOptions(ctx, dir, name, InstallOptions{BinaryPath: binary, KeepWorking: keepWorking}); err != nil {
		return true, err
	}
	if migrate {
		return true, Uninstall(path)
	}
	return true, nil
}

// installedWorkingBinary returns the installed executable to keep during automatic repair.
// Versioned package directories and older roborev installs give way to targetBinary.
func installedWorkingBinary(ctx context.Context, path, targetBinary string) string {
	content, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return workingBinary(ctx, string(content), targetBinary)
}

func workingBinary(ctx context.Context, content, targetBinary string) string {
	managed := false
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if !managed {
			managed = isRoborevMarker(line)
			continue
		}
		if line == roborevHookEndMarker {
			break
		}
		if value, ok := strings.CutPrefix(line, "ROBOREV="); ok {
			path, err := strconv.Unquote(value)
			if err == nil && filepath.IsAbs(path) && versionedManagerInstall(path) == "" && isExecutableFile(path) {
				if isOlderRoborevBinary(ctx, path, targetBinary) {
					return ""
				}
				return path
			}
			break
		}
	}
	return ""
}

const versionProbeTimeout = 2 * time.Second

// isOlderRoborevBinary reports whether hookBinary runs an older roborev version
// than targetBinary. Shims that invoke the current version, custom scripts
// without a parseable roborev version, and equal/newer binaries return false.
func isOlderRoborevBinary(ctx context.Context, hookBinary, targetBinary string) bool {
	if sameExecutable(hookBinary, targetBinary) {
		return false
	}
	targetVer, ok := resolveTargetVersion(ctx, targetBinary)
	if !ok {
		return false
	}
	hookVer, ok := probeRoborevVersion(ctx, hookBinary)
	if !ok {
		return false
	}
	return hookVer.olderThan(targetVer)
}

func resolveTargetVersion(ctx context.Context, targetBinary string) (comparableVersion, bool) {
	if targetBinary == "" || sameExecutable(targetBinary, currentExecutablePath()) {
		if v, ok := parseComparableVersion(version.Version); ok {
			return v, true
		}
	}
	if targetBinary != "" {
		if v, ok := probeRoborevVersion(ctx, targetBinary); ok {
			return v, true
		}
	}
	return parseComparableVersion(version.Version)
}

func currentExecutablePath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return exe
}

func sameExecutable(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

func probeRoborevVersion(ctx context.Context, binaryPath string) (comparableVersion, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, versionProbeTimeout)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, binaryPath, "version").Output()
	if err != nil {
		return comparableVersion{}, false
	}
	line, _, _ := strings.Cut(string(out), "\n")
	fields := strings.Fields(line)
	if len(fields) < 2 || fields[0] != "roborev" {
		return comparableVersion{}, false
	}
	return parseComparableVersion(fields[1])
}

var gitDescribeVersionRe = regexp.MustCompile(`^v?(\d+\.\d+\.\d+)(?:-(\d+)-g[0-9a-f]+)?(?:-dirty)?$`)

type comparableVersion struct {
	semverStr   string
	gitDescribe bool
	baseSemver  string
	commits     int
}

func parseComparableVersion(raw string) (comparableVersion, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return comparableVersion{}, false
	}
	if m := gitDescribeVersionRe.FindStringSubmatch(raw); m != nil {
		commits := 0
		if m[2] != "" {
			commits, _ = strconv.Atoi(m[2])
		}
		return comparableVersion{
			semverStr:   "v" + m[1],
			gitDescribe: true,
			baseSemver:  "v" + m[1],
			commits:     commits,
		}, true
	}
	v := raw
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if !semver.IsValid(v) {
		return comparableVersion{}, false
	}
	return comparableVersion{semverStr: v}, true
}

func (v comparableVersion) olderThan(other comparableVersion) bool {
	if v.gitDescribe && other.gitDescribe {
		if cmp := semver.Compare(v.baseSemver, other.baseSemver); cmp != 0 {
			return cmp < 0
		}
		return v.commits < other.commits
	}
	return semver.Compare(v.semverStr, other.semverStr) < 0
}

// HookBinaryStale reports whether the repo's named hook is roborev-managed
// but needs a replacement binary. Read-only: callers that
// cannot rewrite the hook (e.g. the daemon when hooks live inside the
// working tree) use this to detect and warn about stale hooks that
// NeedsUpgrade misses because the version marker is current.
func HookBinaryStale(ctx context.Context, repoPath, hookName, binaryPath string) bool {
	hooksDir, err := HooksDir(ctx, repoPath)
	if err != nil {
		return false
	}
	content, err := os.ReadFile(filepath.Join(hooksDir, hookName))
	if err != nil {
		return false
	}
	s := string(content)
	if !hasRoborevHookMarker(s, hookName) || !hookInvokesRoborevInDir(hooksDir, hookName, s) {
		return false
	}
	return !hookUsesBinary(s, binaryPath) && workingBinary(ctx, s, binaryPath) == ""
}

// HooksInsideGitDir reports whether the repo's effective hooks directory and
// managed hook symlink targets lie inside its git or common git directory — the
// layout roborev's own hook installs use, including linked worktrees. Any
// other location (core.hooksPath into a working tree, an external shared
// hooks directory) may hold tracked or user-managed files, so background
// processes and automatic CLI maintenance must only write hooks when this
// reports true. Explicit installation and repair may opt into other locations.
func HooksInsideGitDir(ctx context.Context, repoPath string) (bool, error) {
	hooksDir, err := HooksDir(ctx, repoPath)
	if err != nil {
		return false, fmt.Errorf("get hooks path: %w", err)
	}
	gitDir, err := gitrepo.GitDir(ctx, repoPath)
	if err != nil {
		return false, fmt.Errorf("get git dir: %w", err)
	}
	// Git reports some paths physically (--git-path resolves symlinks) and
	// others logically, so canonicalize before comparing.
	gitDir = canonicalizePath(gitDir)
	commonDir, err := gitCommonDir(ctx, repoPath)
	if err != nil {
		return false, fmt.Errorf("get git common dir: %w", err)
	}
	commonDir = canonicalizePath(commonDir)
	inside := func(path string) bool {
		return isPathWithin(path, gitDir) || isPathWithin(path, commonDir)
	}
	if !inside(canonicalizePath(hooksDir)) {
		return false, nil
	}
	for _, name := range HookNames {
		path := filepath.Join(hooksDir, name)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("inspect %s hook: %w", name, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		resolved, err := pathresolve.EvalSymlinks(path)
		// A dangling link can create an outside file during companion install.
		// Leave unresolved links to explicit maintenance as well.
		if err != nil || !inside(resolved) {
			return false, nil
		}
	}
	return true, nil
}

// canonicalizePath resolves symlinks in the longest existing prefix of path
// and rejoins the remainder, so paths that do not fully exist yet (for
// example a hooks dir that was never created) still canonicalize.
func canonicalizePath(path string) string {
	remainder := ""
	for current := path; ; {
		resolved, err := pathresolve.EvalSymlinks(current)
		if err == nil {
			return filepath.Join(resolved, remainder)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return path
		}
		remainder = filepath.Join(filepath.Base(current), remainder)
		current = parent
	}
}

// gitCommonDir returns the absolute path of the repository's common git
// directory, resolving relative rev-parse output the same way kit's
// gitrepo.GitDir does.
func gitCommonDir(ctx context.Context, repoPath string) (string, error) {
	out, err := runner.Output(ctx, repoPath, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-common-dir: %w", err)
	}
	dir := gitrepo.NormalizePath(string(out))
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repoPath, dir)
	}
	return filepath.Clean(dir), nil
}

// isPathWithin reports whether path is dir or inside dir. Both paths must
// be absolute; comparison is lexical (no symlink resolution).
func isPathWithin(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func hookFileHasRoborevMarker(path, hookName string) (bool, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return hasRoborevHookMarker(string(content), hookName), nil
}

func hasRoborevHookMarker(content, hookName string) bool {
	prefix := "# roborev " + strings.ToLower(hookName) + " hook"
	for line := range strings.Lines(content) {
		if strings.HasPrefix(strings.TrimSpace(strings.ToLower(line)), prefix) {
			return true
		}
	}
	return false
}
