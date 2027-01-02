// Package githook manages roborev's git hook installation,
// upgrade, and removal. It supports both standalone hooks
// (fresh installs) and embedded snippets that coexist with
// existing hook scripts.
package githook

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"
	"go.kenn.io/kit/pathenv"
	"go.kenn.io/kit/pathresolve"
)

// ErrNonShellHook is returned when a hook uses a non-shell
// interpreter and cannot be safely modified.
var ErrNonShellHook = errors.New("non-shell interpreter")

// BinaryResolution describes the roborev binary path to bake into hooks.
type BinaryResolution struct {
	Path   string
	Notice string
}

// InstallOptions configures hook installation.
type InstallOptions struct {
	Force       bool
	BinaryPath  string
	KeepWorking bool // Prefer the hook's working executable over BinaryPath.
}

type binaryResolverDeps struct {
	executable  func() (string, error)
	lookPath    func(string) (string, error)
	lookPathAll func(string) []string
	userHomeDir func() (string, error)
}

func defaultBinaryResolverDeps() binaryResolverDeps {
	return binaryResolverDeps{
		executable:  os.Executable,
		lookPath:    pathenv.LookPath,
		lookPathAll: lookPathAll,
		userHomeDir: os.UserHomeDir,
	}
}

// HasRealErrors returns true if err contains any error that
// is not ErrNonShellHook. Use this instead of errors.Is when
// checking joined errors that may contain both non-shell
// warnings and real failures.
func HasRealErrors(err error) bool {
	if err == nil {
		return false
	}
	type unwrapper interface{ Unwrap() []error }
	if joined, ok := err.(unwrapper); ok {
		for _, e := range joined.Unwrap() {
			if !errors.Is(e, ErrNonShellHook) {
				return true
			}
		}
		return false
	}
	return !errors.Is(err, ErrNonShellHook)
}

// Version markers identify the current hook template version.
// Bump these when the hook template changes to trigger
// upgrade warnings and auto-upgrades.
const (
	PostCommitVersionMarker     = "post-commit hook v8"
	PostRewriteVersionMarker    = "post-rewrite hook v4"
	PostApplypatchVersionMarker = "post-applypatch hook v1"
	PrePushVersionMarker        = "pre-push hook v4"
	roborevHookEndMarker        = "# roborev hook end"
)

// VersionMarker returns the current version marker for a hook.
func VersionMarker(hookName string) string {
	switch hookName {
	case "post-commit":
		return PostCommitVersionMarker
	case "post-rewrite":
		return PostRewriteVersionMarker
	case "post-applypatch":
		return PostApplypatchVersionMarker
	case "pre-push":
		return PrePushVersionMarker
	default:
		return ""
	}
}

// ReadFile is the function used to re-read a hook file after
// cleanup during upgrade. Replaceable in tests to simulate
// read failures.
var ReadFile = os.ReadFile

// NeedsUpgrade checks whether a repo's named hook contains
// roborev but is outdated (missing the given version marker).
func NeedsUpgrade(ctx context.Context, repoPath, hookName, versionMarker string) bool {
	hooksDir, err := HooksDir(ctx, repoPath)
	if err != nil {
		return false
	}
	return NeedsUpgradeInDir(hooksDir, hookName, versionMarker)
}

// NeedsUpgradeInDir checks whether a hook in hooksDir contains an active
// roborev invocation but is outdated. Callers that already resolved the hooks
// directory can use this to avoid repeated git config lookups.
func NeedsUpgradeInDir(hooksDir, hookName, versionMarker string) bool {
	content, err := os.ReadFile(filepath.Join(hooksDir, hookName))
	if err != nil {
		return false
	}
	s := string(content)
	return shellHookInDir(hooksDir, s) && (hasRoborevMarker(s) || hookInvokesRoborevInDir(hooksDir, hookName, s)) &&
		!hookHasVersionMarker(s, versionMarker) && !sharedApplypatchHook(hookName, s)
}

// NotInstalled checks whether the named hook file is absent
// or does not invoke roborev.
func NotInstalled(ctx context.Context, repoPath, hookName string) bool {
	hooksDir, err := HooksDir(ctx, repoPath)
	if err != nil {
		return false
	}
	content, err := os.ReadFile(
		filepath.Join(hooksDir, hookName),
	)
	if err != nil {
		return os.IsNotExist(err)
	}
	return !hookInvokesRoborevInDir(hooksDir, hookName, string(content))
}

// HookActive reports whether the named hook exists in repoPath's effective
// hooks directory, is executable, and invokes roborev outside comments.
func HookActive(ctx context.Context, repoPath, hookName string) bool {
	hooksDir, err := HooksDir(ctx, repoPath)
	if err != nil {
		return false
	}
	hookPath := filepath.Join(hooksDir, hookName)
	gitHooks, err := gitrepo.HooksPath(ctx, repoPath)
	if err != nil || !isExecutableFile(filepath.Join(gitHooks, hookName)) {
		return false
	}
	content, err := os.ReadFile(hookPath)
	if err != nil {
		return false
	}
	return hookInvokesRoborevInDir(hooksDir, hookName, string(content))
}

// Missing checks whether a repo has roborev installed
// (post-commit hook present) but is missing the named hook.
func Missing(ctx context.Context, repoPath, hookName string) bool {
	hooksDir, err := HooksDir(ctx, repoPath)
	if err != nil {
		return false
	}
	return MissingInDir(hooksDir, hookName)
}

// MissingInDir checks whether hooksDir has roborev installed in post-commit
// but is missing the named hook.
func MissingInDir(hooksDir, hookName string) bool {
	pcContent, err := os.ReadFile(
		filepath.Join(hooksDir, "post-commit"),
	)
	if err != nil {
		return false
	}
	if !strings.Contains(
		strings.ToLower(string(pcContent)), "roborev",
	) {
		return false
	}
	content, err := os.ReadFile(filepath.Join(hooksDir, hookName))
	if err != nil {
		return os.IsNotExist(err)
	}
	return !strings.Contains(
		strings.ToLower(string(content)), "roborev",
	)
}

// ResolveRoborevPath returns the roborev path to bake into git hooks.
// When override is empty, it lightly probes common version managers and
// prefers their stable shim/symlink over a versioned install path.
func ResolveRoborevPath(override string) (BinaryResolution, error) {
	return resolveRoborevPathWithDeps(override, defaultBinaryResolverDeps())
}

func resolveRoborevPathWithDeps(override string, deps binaryResolverDeps) (BinaryResolution, error) {
	override = strings.TrimSpace(override)
	if override != "" {
		path, err := normalizeOverridePath(override, deps)
		if err != nil {
			return BinaryResolution{}, err
		}
		return BinaryResolution{Path: path}, nil
	}

	current, err := deps.executable()
	roborevPath, _ := deps.lookPath("roborev")
	if err != nil {
		if roborevPath == "" {
			roborevPath = "roborev"
		}
		return BinaryResolution{Path: roborevPath}, nil
	}

	if roborevPath != "" {
		if manager, ok := managedBinaryShim(current, roborevPath); ok {
			return BinaryResolution{
				Path: roborevPath,
				Notice: fmt.Sprintf(
					"Detected roborev managed by %s; installing hooks with %s instead of versioned binary %s",
					manager, roborevPath, current,
				),
			}, nil
		}
	}
	if versionedManagerInstall(current) != "" && deps.lookPathAll != nil {
		for _, path := range deps.lookPathAll("roborev") {
			if manager, ok := managedBinaryShim(current, path); ok {
				return BinaryResolution{
					Path: path,
					Notice: fmt.Sprintf(
						"Detected roborev managed by %s; installing hooks with %s instead of versioned binary %s",
						manager, path, current,
					),
				}, nil
			}
		}
	}

	if manager := versionedManagerInstall(current); manager != "" {
		return BinaryResolution{
			Path: current,
			Notice: fmt.Sprintf(
				"Warning: roborev appears to be running from a versioned %s install (%s); use --binary to install hooks with a stable shim if available",
				manager, current,
			),
		}, nil
	}

	return BinaryResolution{Path: current}, nil
}

func lookPathAll(file string) []string {
	var matches []string
	seen := make(map[string]bool)
	add := func(path string) {
		if seen[path] || !isExecutableFile(path) {
			return
		}
		seen[path] = true
		matches = append(matches, path)
	}

	if hasPathSeparator(file) {
		add(file)
		return matches
	}

	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			dir = "."
		}
		base := filepath.Join(dir, file)
		add(base)
		if runtime.GOOS == "windows" && filepath.Ext(file) == "" {
			for _, ext := range windowsPathExts() {
				add(base + ext)
			}
		}
	}
	return matches
}

func windowsPathExts() []string {
	pathext := os.Getenv("PATHEXT")
	if pathext == "" {
		pathext = ".COM;.EXE;.BAT;.CMD"
	}
	exts := filepath.SplitList(pathext)
	for i, ext := range exts {
		if ext != "" && !strings.HasPrefix(ext, ".") {
			exts[i] = "." + ext
		}
	}
	return exts
}

// resolveRoborevPath returns the path to use in generated hooks. It is kept
// for callers that only need the legacy default behavior.
func resolveRoborevPath() string {
	resolution, err := ResolveRoborevPath("")
	if err == nil {
		return resolution.Path
	}
	roborevPath, _ := pathenv.LookPath("roborev")
	if roborevPath == "" {
		roborevPath = "roborev"
	}
	return roborevPath
}

func normalizeOverridePath(raw string, deps binaryResolverDeps) (string, error) {
	path := expandHome(raw, deps)
	if !hasPathSeparator(path) {
		resolved, err := deps.lookPath(path)
		if err != nil {
			return "", fmt.Errorf("find %s on PATH: %w", path, err)
		}
		path = resolved
	} else if !filepath.IsAbs(path) {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", fmt.Errorf("resolve %s: %w", raw, err)
		}
		path = abs
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory, not a binary", path)
	}
	if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("%s is not executable", path)
	}
	return path, nil
}

func expandHome(path string, deps binaryResolverDeps) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := deps.userHomeDir()
		if err == nil && home != "" {
			if path == "~" {
				return home
			}
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

func hasPathSeparator(path string) bool {
	return strings.ContainsRune(path, os.PathSeparator) ||
		(os.PathSeparator != '/' && strings.ContainsRune(path, '/'))
}

func managedBinaryShim(current, pathRoborev string) (string, bool) {
	current = filepath.ToSlash(current)
	pathRoborev = filepath.ToSlash(pathRoborev)
	switch {
	case isMiseManagedRoborev(current) &&
		strings.Contains(pathRoborev, "/mise/shims/roborev"):
		return "mise", true
	case strings.Contains(current, "/Cellar/roborev/") &&
		isHomebrewBin(pathRoborev):
		return "Homebrew", true
	default:
		return "", false
	}
}

func versionedManagerInstall(current string) string {
	current = filepath.ToSlash(current)
	switch {
	case isMiseManagedRoborev(current):
		return "mise"
	case strings.Contains(current, "/Cellar/roborev/"):
		return "Homebrew"
	default:
		return ""
	}
}

func isMiseManagedRoborev(path string) bool {
	return strings.Contains(path, "/mise/installs/") &&
		(strings.HasSuffix(path, "/roborev") ||
			strings.HasSuffix(strings.ToLower(path), "/roborev.exe"))
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	_, err = exec.LookPath(path)
	return err == nil
}

func isHomebrewBin(path string) bool {
	return strings.HasSuffix(path, "/bin/roborev") &&
		(strings.HasPrefix(path, "/opt/homebrew/") ||
			strings.HasPrefix(path, "/usr/local/") ||
			strings.HasPrefix(path, "/home/linuxbrew/.linuxbrew/"))
}

type hookTemplate struct {
	marker         string
	comment        string
	funcName       string
	standaloneBody string
	embeddableBody string
	endMarker      string
}

// Skip replays, but allow git am when post-applypatch links to post-commit.
const postCommitBody = `if ! _roborev_git_dir=$(git rev-parse --git-dir 2>/dev/null) ||
    { [ ! -d "$_roborev_git_dir/rebase-merge" ] &&
      { [ ! -d "$_roborev_git_dir/rebase-apply" ] || [ -f "$_roborev_git_dir/rebase-apply/applying" ]; }; }; then
    "$ROBOREV" post-commit
fi`

const postApplypatchBody = `if [ -f "$(git rev-parse --git-dir)/rebase-apply/applying" ]; then
    "$ROBOREV" post-commit
fi`

func replayStdin(name, args string) string {
	return `_roborev_input=$(mktemp "${TMPDIR:-/tmp}/roborev-` + name + `.XXXXXX") || return 0
cat > "$_roborev_input"
"$ROBOREV" ` + args + ` < "$_roborev_input" 2>/dev/null || true
exec 0< "$_roborev_input"
rm -f "$_roborev_input"`
}

var hookTemplates = map[string]hookTemplate{
	"post-commit": {
		marker:         PostCommitVersionMarker,
		comment:        "auto-reviews every commit",
		funcName:       "_roborev_hook",
		standaloneBody: postCommitBody + "\n" + roborevHookEndMarker,
		embeddableBody: postCommitBody,
		endMarker:      roborevHookEndMarker + "\n",
	},
	"post-rewrite": {
		marker:         PostRewriteVersionMarker,
		comment:        "remaps reviews after rebase/amend",
		funcName:       "_roborev_remap",
		standaloneBody: `"$ROBOREV" remap --quiet 2>/dev/null`,
		embeddableBody: replayStdin("post-rewrite", "remap --quiet"),
		endMarker:      roborevHookEndMarker + "\n",
	},
	"post-applypatch": {
		marker:         PostApplypatchVersionMarker,
		comment:        "reviews patches applied by git am",
		funcName:       "_roborev_applypatch",
		standaloneBody: postApplypatchBody + "\n" + roborevHookEndMarker,
		embeddableBody: postApplypatchBody,
		endMarker:      roborevHookEndMarker + "\n",
	},
	"pre-push": {
		marker:         PrePushVersionMarker,
		comment:        "flushes pending post-commit batches before push",
		funcName:       "_roborev_flush",
		standaloneBody: `"$ROBOREV" post-commit --flush-push 2>/dev/null || true`,
		embeddableBody: replayStdin("pre-push", "post-commit --flush-push"),
		endMarker:      roborevHookEndMarker + "\n",
	},
}

// GeneratePostCommit returns a standalone post-commit hook
// (with shebang, suitable for fresh installs).
func GeneratePostCommit() string {
	return GeneratePostCommitWithBinary(resolveRoborevPath())
}

// GeneratePostCommitWithBinary returns a post-commit hook using roborevPath.
func GeneratePostCommitWithBinary(roborevPath string) string {
	return generateContentWithBinary("post-commit", roborevPath)
}

// GeneratePostRewrite returns a standalone post-rewrite hook
// (with shebang, suitable for fresh installs).
func GeneratePostRewrite() string {
	return GeneratePostRewriteWithBinary(resolveRoborevPath())
}

// GeneratePostRewriteWithBinary returns a post-rewrite hook using roborevPath.
func GeneratePostRewriteWithBinary(roborevPath string) string {
	return generateContentWithBinary("post-rewrite", roborevPath)
}

// GeneratePrePushWithBinary returns a pre-push hook using roborevPath.
func GeneratePrePushWithBinary(roborevPath string) string {
	return generateContentWithBinary("pre-push", roborevPath)
}

func generateContentWithBinary(hookName, roborevPath string) string {
	tmpl, ok := hookTemplates[hookName]
	if !ok {
		return ""
	}
	return fmt.Sprintf(`#!/bin/sh
# roborev %s - %s
ROBOREV=%q
if [ ! -x "$ROBOREV" ]; then
    ROBOREV=$(command -v roborev 2>/dev/null) || true
    [ -z "$ROBOREV" ] || [ ! -x "$ROBOREV" ] && exit 0
fi
%s
`, tmpl.marker, tmpl.comment, roborevPath, tmpl.standaloneBody)
}

func generateEmbeddableWithBinary(hookName, roborevPath string) string {
	tmpl, ok := hookTemplates[hookName]
	if !ok {
		return ""
	}
	return fmt.Sprintf(`# roborev %s - %s
%s() {
ROBOREV=%q
if [ ! -x "$ROBOREV" ]; then
    ROBOREV=$(command -v roborev 2>/dev/null) || true
    [ -z "$ROBOREV" ] || [ ! -x "$ROBOREV" ] && return 0
fi
%s
}
%s
%s`, tmpl.marker, tmpl.comment, tmpl.funcName, roborevPath, tmpl.embeddableBody, tmpl.funcName, tmpl.endMarker)
}

// embedSnippet inserts snippet after the shebang line of
// existing, so it runs before any possible exit in the
// original script. If there is no shebang, the snippet is
// prepended.
func embedSnippet(existing, snippet string) string {
	lines := strings.SplitAfter(existing, "\n")
	if len(lines) > 0 &&
		strings.HasPrefix(strings.TrimSpace(lines[0]), "#!") {
		shebang := lines[0]
		if !strings.HasSuffix(shebang, "\n") {
			shebang += "\n"
		}
		return shebang + snippet + strings.Join(lines[1:], "")
	}
	return snippet + existing
}

// Install installs or upgrades a single hook. It handles:
//   - No existing hook: write standalone content
//   - Existing without roborev: embed snippet after shebang
//   - Existing with current version: skip (no-op)
//   - Existing with old version: remove old, embed new
//   - force=true: overwrite unconditionally
func Install(hooksDir, hookName string, force bool) error {
	return InstallWithOptions(hooksDir, hookName, InstallOptions{
		Force: force,
	})
}

// InstallWithOptions installs or upgrades a single hook with options.
func InstallWithOptions(hooksDir, hookName string, opts InstallOptions) error {
	// Exported signature does not accept a caller context; version checks use a
	// short per-probe timeout.
	return installWithOptions(context.Background(), hooksDir, hookName, opts)
}

func installWithOptions(ctx context.Context, hooksDir, hookName string, opts InstallOptions) error {
	hookPath := filepath.Join(hooksDir, hookName)
	versionMarker := VersionMarker(hookName)
	resolution, err := ResolveRoborevPath(opts.BinaryPath)
	if err != nil {
		return err
	}
	if opts.KeepWorking {
		if current := installedWorkingBinary(ctx, hookPath, resolution.Path); current != "" {
			resolution.Path = current
		}
	}
	hookContent := generateContentWithBinary(hookName, resolution.Path)

	if opts.Force {
		// Replace the hook itself, not another hook it links to.
		if err := os.Remove(hookPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s hook: %w", hookName, err)
		}
	} else if existing, err := os.ReadFile(hookPath); err == nil {
		// Upgrade cleanup can remove a standalone hook. Resolve the target
		// first so cleanup and replacement preserve the user's symlink.
		hookPath, err = pathresolve.EvalSymlinks(hookPath)
		if err != nil {
			return fmt.Errorf("resolve %s hook: %w", hookName, err)
		}
		existingStr := string(existing)
		if sharedApplypatchHook(hookName, existingStr) {
			return nil
		}
		mentionsRoborev := strings.Contains(strings.ToLower(existingStr), "roborev")
		if !shellHookInDir(hooksDir, existingStr) {
			if referencesRoborev(existingStr) {
				return nil
			}
			return fmt.Errorf(
				"%s hook: %w; add the roborev command to it yourself, "+
					"or run 'roborev hook install --force' to overwrite every hook "+
					"roborev installs, including your own scripts in them",
				hookName, ErrNonShellHook,
			)
		}
		if !mentionsRoborev {
			hookContent = embedSnippet(
				existingStr,
				generateEmbeddableWithBinary(hookName, resolution.Path),
			)
		} else if hookHasVersionMarker(existingStr, versionMarker) &&
			hookUsesBinary(existingStr, resolution.Path) &&
			hookInvokesRoborevInDir(hooksDir, hookName, existingStr) {
			fmt.Printf("%s hook already installed (current)\n", hookName)
			return nil
		} else {
			hookContent, err = renderUpdatedHookContent(
				hookPath,
				hookName,
				resolution.Path,
			)
			if err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read %s hook: %w", hookName, err)
	}

	if err := os.WriteFile(
		hookPath, []byte(hookContent), 0o755,
	); err != nil {
		return fmt.Errorf("write %s hook: %w", hookName, err)
	}
	fmt.Printf("Installed %s hook at %s\n", hookName, hookPath)
	return nil
}

func hookUsesBinary(content, roborevPath string) bool {
	want := fmt.Sprintf("ROBOREV=%q", roborevPath)
	for line := range strings.Lines(content) {
		if strings.TrimSpace(stripShellComment(line)) == want {
			return true
		}
	}
	return false
}

func hookHasVersionMarker(content, versionMarker string) bool {
	if versionMarker == "" {
		return false
	}
	for line := range strings.Lines(content) {
		if isRoborevMarker(line) && strings.Contains(line, versionMarker) {
			return true
		}
	}
	return false
}

func renderUpdatedHookContent(
	hookPath, hookName, roborevPath string,
) (string, error) {
	if rmErr := Uninstall(hookPath); rmErr != nil {
		return "", fmt.Errorf("upgrade %s: %w", hookName, rmErr)
	}
	updated, readErr := ReadFile(hookPath)
	if readErr != nil && !os.IsNotExist(readErr) {
		return "", fmt.Errorf(
			"re-read %s after cleanup: %w",
			hookName, readErr,
		)
	}
	if readErr == nil {
		return embedSnippet(
			string(updated),
			generateEmbeddableWithBinary(hookName, roborevPath),
		), nil
	}
	// If the old roborev block was the whole file, Uninstall removes it.
	return generateContentWithBinary(hookName, roborevPath), nil
}

// InstallAllWithOptions installs all roborev hooks.
// It attempts all hooks and returns a joined error if any fail.
func InstallAllWithOptions(hooksDir string, opts InstallOptions) error {
	var errs []error
	for _, name := range HookNames {
		if err := InstallWithOptions(hooksDir, name, opts); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Uninstall removes the roborev block from a hook file, or
// deletes it entirely if nothing else remains.
func Uninstall(hookPath string) error {
	content, err := os.ReadFile(hookPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf(
			"read %s: %w", filepath.Base(hookPath), err,
		)
	}

	hookStr := string(content)
	if !strings.Contains(strings.ToLower(hookStr), "roborev") {
		return nil
	}

	lines := strings.Split(hookStr, "\n")

	blockStart := -1
	for i, line := range lines {
		if isRoborevMarker(line) {
			blockStart = i
			break
		}
	}
	if blockStart < 0 {
		return nil
	}

	blockEnd := -1
	for i := blockStart + 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == roborevHookEndMarker {
			blockEnd = i
			break
		}
	}
	if blockEnd >= 0 {
		return removeRoborevHookBlock(hookPath, lines, blockStart, blockEnd)
	}

	blockEnd = blockStart
	inIfBlock := false
	inFuncBlock := false
	for i := blockStart + 1; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			if i+1 < len(lines) &&
				isRoborevSnippetLine(lines[i+1]) {
				blockEnd = i
				continue
			}
			break
		}
		if isRoborevSnippetLine(trimmed) {
			blockEnd = i
			// Legacy hooks end with the call, even if user lines look like ours.
			if trimmed == "_roborev_hook" || trimmed == "_roborev_remap" || trimmed == "_roborev_flush" || !inFuncBlock && trimmed == `"$ROBOREV" remap --quiet 2>/dev/null` {
				break
			}
			if strings.HasPrefix(trimmed, "if ") {
				inIfBlock = true
			}
			if strings.HasSuffix(trimmed, "() {") {
				inFuncBlock = true
			}
			continue
		}
		if trimmed == "fi" && inIfBlock {
			blockEnd = i
			inIfBlock = false
			continue
		}
		if trimmed == "}" && inFuncBlock {
			blockEnd = i
			inFuncBlock = false
			continue
		}
		break
	}

	return removeRoborevHookBlock(hookPath, lines, blockStart, blockEnd)
}

func removeRoborevHookBlock(
	hookPath string, lines []string, blockStart, blockEnd int,
) error {
	remaining := make([]string, 0, len(lines))
	remaining = append(remaining, lines[:blockStart]...)
	remaining = append(remaining, lines[blockEnd+1:]...)

	hasContent := false
	for _, line := range remaining {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#!") {
			hasContent = true
			break
		}
	}

	hookName := filepath.Base(hookPath)
	if hasContent {
		newContent := strings.Join(remaining, "\n")
		if !strings.HasSuffix(newContent, "\n") {
			newContent += "\n"
		}
		if err := os.WriteFile(
			hookPath, []byte(newContent), 0o755,
		); err != nil {
			return fmt.Errorf("write %s: %w", hookName, err)
		}
		fmt.Printf("Removed roborev from %s\n", hookName)
	} else {
		if err := os.Remove(hookPath); err != nil {
			return fmt.Errorf("remove %s: %w", hookName, err)
		}
		fmt.Printf("Removed %s hook\n", hookName)
	}
	return nil
}

// NonShellHook reports whether an existing hook needs manual integration.
func NonShellHook(ctx context.Context, repoPath, hookName string) bool {
	hooksDir, err := HooksDir(ctx, repoPath)
	if err != nil {
		return false
	}
	content, err := os.ReadFile(filepath.Join(hooksDir, hookName))
	return err == nil && !shellHookInDir(hooksDir, string(content))
}

// isShellHook returns true if the hook content starts with a
// POSIX-compatible shell shebang.
func isShellHook(content string) bool {
	first, _, _ := strings.Cut(content, "\n")
	line, ok := strings.CutPrefix(first, "#!")
	fields := strings.Fields(line)
	if !ok || len(fields) == 0 {
		return false
	}
	envShell := ""
	if fields[0] == "/usr/bin/env" && len(fields) > 1 {
		envShell = fields[1]
		if envShell == "-S" && len(fields) > 2 {
			envShell = fields[2]
		}
	}
	for _, sh := range []string{"sh", "bash", "zsh", "ksh", "dash"} {
		if fields[0] == "/bin/"+sh || fields[0] == "/usr/bin/"+sh ||
			envShell == sh {
			return true
		}
	}
	return false
}

// A linked post-applypatch hook can share another hook's roborev block.
// Upgrading it would remove that block.
func sharedApplypatchHook(hookName, content string) bool {
	if hookName != "post-applypatch" {
		return false
	}
	otherMarker := false
	for line := range strings.Lines(content) {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "# roborev post-applypatch hook") {
			return false
		}
		otherMarker = otherMarker || isRoborevMarker(line)
	}
	return otherMarker
}

// isRoborevMarker returns true if the line is a generated
// roborev hook marker comment.
func isRoborevMarker(line string) bool {
	trimmed := strings.TrimSpace(strings.ToLower(line))
	return strings.HasPrefix(
		trimmed, "# roborev post-commit hook",
	) || strings.HasPrefix(
		trimmed, "# roborev post-rewrite hook",
	) || strings.HasPrefix(
		trimmed, "# roborev post-applypatch hook",
	) || strings.HasPrefix(
		trimmed, "# roborev pre-push hook",
	)
}

// hasCommandPrefix checks if line starts with prefix and the
// prefix is followed by end-of-string, whitespace, or a shell
// operator. Prevents "enqueue --quiet" from matching
// "enqueue --quietly".
func hasCommandPrefix(line, prefix string) bool {
	if !strings.HasPrefix(line, prefix) {
		return false
	}
	if len(line) == len(prefix) {
		return true
	}
	next := line[len(prefix)]
	return next == ' ' || next == '\t' || next == '>' ||
		next == '|' || next == '&' || next == ';'
}

// isRoborevSnippetLine returns true if the line is part of a
// generated roborev hook snippet (current or legacy versions).
func isRoborevSnippetLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	return strings.HasPrefix(trimmed, "ROBOREV=") ||
		strings.HasPrefix(trimmed, "ROBOREV=$(") ||
		hasCommandPrefix(
			trimmed, "\"$ROBOREV\" post-commit",
		) ||
		hasCommandPrefix(
			trimmed, "\"$ROBOREV\" enqueue --quiet",
		) ||
		hasCommandPrefix(
			trimmed, "\"$ROBOREV\" remap --quiet",
		) ||
		hasCommandPrefix(
			trimmed, "\"$ROBOREV\" post-commit --flush",
		) ||
		hasCommandPrefix(trimmed, "roborev post-commit") ||
		hasCommandPrefix(trimmed, "roborev enqueue") ||
		hasCommandPrefix(trimmed, "roborev remap") ||
		hasCommandPrefix(trimmed, "roborev post-commit --flush") ||
		strings.HasPrefix(
			trimmed, "if [ ! -x \"$ROBOREV\"",
		) ||
		strings.HasPrefix(
			trimmed, "if [ -z \"$ROBOREV\"",
		) ||
		strings.HasPrefix(trimmed, "[ -z \"$ROBOREV\"") ||
		strings.HasPrefix(trimmed, "[ ! -x \"$ROBOREV\"") ||
		trimmed == "return 0" ||
		strings.HasPrefix(trimmed, "_roborev_input=$(mktemp ") ||
		trimmed == `cat > "$_roborev_input"` ||
		trimmed == `exec 0< "$_roborev_input"` ||
		trimmed == `rm -f "$_roborev_input"` ||
		strings.HasPrefix(trimmed, "_roborev_hook") ||
		strings.HasPrefix(trimmed, "_roborev_remap") ||
		strings.HasPrefix(trimmed, "_roborev_flush")
}

// HooksDir returns the user hooks that survive Husky regenerating its wrappers.
func HooksDir(ctx context.Context, root string) (string, error) {
	dir, err := gitrepo.HooksPath(ctx, root)
	if err == nil && isHuskyWrapperDir(dir) {
		return filepath.Dir(dir), nil
	}
	return dir, err
}

func isHuskyWrapperDir(dir string) bool {
	if filepath.Base(dir) != "_" || filepath.Base(filepath.Dir(dir)) != ".husky" {
		return false
	}
	wrapper, err := os.ReadFile(filepath.Join(dir, "post-commit"))
	return err == nil && strings.HasSuffix(strings.TrimSpace(string(wrapper)), `/h"`)
}

func shellHookInDir(dir, content string) bool {
	// Husky invokes user scripts with sh, even without a shebang.
	return isShellHook(content) || (!strings.HasPrefix(content, "#!") && isHuskyWrapperDir(filepath.Join(dir, "_")))
}

func referencesRoborev(content string) bool {
	for line := range strings.Lines(content) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		if strings.Contains(strings.ToLower(line), "roborev") {
			return true
		}
	}
	return false
}

// stripShellComment removes an unquoted # comment from a POSIX shell line.
func stripShellComment(line string) string {
	var inSingle, inDouble, escaped bool
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if !inSingle && c == '\\' {
			escaped = true
			continue
		}
		if !inDouble && c == '\'' {
			inSingle = !inSingle
			continue
		}
		if !inSingle && c == '"' {
			inDouble = !inDouble
			continue
		}
		if !inSingle && !inDouble && c == '#' &&
			(i == 0 || strings.ContainsRune(" \t;&|({", rune(line[i-1]))) {
			return line[:i]
		}
	}
	return line
}

var roborevFuncNames = []string{
	"_roborev_hook",
	"_roborev_remap",
	"_roborev_applypatch",
	"_roborev_flush",
}

func hasRoborevMarker(content string) bool {
	for line := range strings.Lines(content) {
		if isRoborevMarker(line) {
			return true
		}
	}
	return false
}

// hookInvokesRoborevInDir reports whether content actually runs roborev for
// hookName, rather than only containing comments, ROBOREV= assignments, or
// disabled helper definitions.
func hookInvokesRoborevInDir(hooksDir, hookName, content string) bool {
	if !shellHookInDir(hooksDir, content) {
		return referencesRoborev(content)
	}
	managed := hasRoborevMarker(content)
	invokedDirect := false
	invokedInFunc := map[string]bool{}
	calledFuncs := map[string]bool{}
	currentFunc := ""

	for line := range strings.Lines(content) {
		code := strings.TrimSpace(stripShellComment(line))
		if code == "" {
			continue
		}
		if currentFunc != "" && code == "}" {
			currentFunc = ""
			continue
		}
		matchedFuncLine := false
		for _, fn := range roborevFuncNames {
			if strings.HasPrefix(code, fn+"()") {
				currentFunc = fn
				matchedFuncLine = true
				break
			}
			if hasCommandPrefix(code, fn) {
				calledFuncs[fn] = true
				matchedFuncLine = true
				break
			}
		}
		if matchedFuncLine {
			continue
		}

		invokes := false
		if managed {
			invokes = invokesManagedCommand(hookName, code)
		} else if !isRoborevBoilerplateLine(code) && strings.Contains(strings.ToLower(code), "roborev") {
			invokes = true
		}
		if invokes {
			if currentFunc != "" {
				invokedInFunc[currentFunc] = true
			} else {
				invokedDirect = true
			}
		}
	}
	if invokedDirect {
		return true
	}
	for fn := range invokedInFunc {
		if calledFuncs[fn] {
			return true
		}
	}
	return false
}

func invokesManagedCommand(hookName, code string) bool {
	switch hookName {
	case "post-commit", "post-applypatch":
		return containsRoborevSubcommand(code, "post-commit", "enqueue")
	case "post-rewrite":
		return containsRoborevSubcommand(code, "remap")
	case "pre-push":
		return containsRoborevSubcommand(code, "post-commit")
	default:
		return !isRoborevBoilerplateLine(code) && strings.Contains(strings.ToLower(code), "roborev")
	}
}

func containsRoborevSubcommand(code string, subcommands ...string) bool {
	lower := strings.ToLower(code)
	if isRoborevBoilerplateLine(code) || !strings.Contains(lower, "roborev") {
		return false
	}
	fields := strings.Fields(code)
	for i := 0; i < len(fields)-1; i++ {
		tok := strings.Trim(fields[i], `"'`)
		if !strings.Contains(strings.ToLower(tok), "roborev") {
			continue
		}
		next := strings.TrimRight(fields[i+1], ";&|")
		if slices.Contains(subcommands, next) {
			return true
		}
	}
	return false
}

func isRoborevBoilerplateLine(code string) bool {
	if strings.HasPrefix(code, "ROBOREV=") ||
		strings.HasPrefix(code, "if [ ! -x \"$ROBOREV\"") ||
		strings.HasPrefix(code, "if [ -z \"$ROBOREV\"") ||
		strings.HasPrefix(code, "[ -z \"$ROBOREV\"") ||
		strings.HasPrefix(code, "[ ! -x \"$ROBOREV\"") ||
		strings.HasPrefix(code, "if ! _roborev_git_dir=") ||
		strings.HasPrefix(code, "{ [ ! -d \"$_roborev_git_dir/") ||
		strings.HasPrefix(code, "_roborev_input=$(mktemp ") ||
		code == `cat > "$_roborev_input"` ||
		code == `exec 0< "$_roborev_input"` ||
		code == `rm -f "$_roborev_input"` {
		return true
	}
	return false
}
