package git

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"go.kenn.io/kit/fslink"
	gitcmd "go.kenn.io/kit/git/cmd"
	gitrepo "go.kenn.io/kit/git/repo"
	"go.kenn.io/kit/pathresolve"
	"go.kenn.io/kit/textcut"

	"go.kenn.io/roborev/internal/procutil"
)

// gitRunner builds git commands through kit, which sets CREATE_NO_WINDOW on
// Windows so a detached daemon's git children never flash a console.
//
// StripEnv removes inherited GIT_* variables (GIT_DIR, GIT_WORK_TREE,
// GIT_INDEX_FILE, GIT_AUTHOR_*, GIT_CONFIG_*, ...). roborev runs from git hooks
// whose environment binds git to the triggering repository and index, so a
// child git invocation with cmd.Dir set elsewhere could otherwise operate on
// the wrong repository. CreateCommit intentionally uses newGitCommitCmd instead
// because it must preserve commit identity environment.
//
// We deliberately do NOT enable kit's NullGlobalConfig/NoSystemConfig (the
// gitcmd.New() defaults): the user's ~/.gitconfig and /etc/gitconfig must stay
// readable so CreateCommit picks up user.name/user.email and
// GetHooksPath/EnsureAbsoluteHooksPath still see a globally configured
// core.hooksPath. Stripping the env is enough to prevent inherited-repository
// pollution without hiding the persistent config. With the global config
// readable, safe.directory entries are read natively, so forwarding them as
// command-scope config would only add a redundant subprocess.
var gitRunner = gitcmd.Runner{
	StripEnv:                    true,
	DisableSafeDirectoryForward: true,
	// Signature reports on stdout corrupt parsed log and show output.
	Config: []gitcmd.Config{{Key: "log.showSignature", Value: "false"}},
}

// UserConfigRunner returns the git runner for setting up a temporary checkout
// of the user's own repository, such as refine's worktree or an isolated
// review checkout, including its submodules and Git LFS files.
//
// Like gitRunner, it strips inherited GIT_* variables but leaves the user's
// global and system git config readable. Submodule clones and LFS pulls resolve
// credential helpers, url.insteadOf rewrites, and proxy settings from that
// config, so hiding it (the gitcmd.New default) makes a private HTTPS
// submodule unclonable while terminal prompts are disabled.
//
// Hooks stay disabled for every command, including submodule checkouts, where
// a relative core.hooksPath could run tracked scripts. core.askPass is cleared
// and TerminalPrompt stays false, so nothing can wait for input.
//
// Checkouts of code the user did not write, such as CI checkouts of pull
// request heads, keep gitcmd.New's isolated config instead.
//
// Env must be non-nil: gitworktree.Create replaces a runner whose Env is nil
// with gitcmd.New().
func UserConfigRunner() gitcmd.Runner {
	return gitcmd.Runner{
		Env:      os.Environ(),
		StripEnv: true,
		Config: []gitcmd.Config{
			{Key: "core.askPass", Value: ""},
			{Key: "core.hooksPath", Value: os.DevNull},
		},
		DisableSafeDirectoryForward: true,
	}
}

// newGitCmd builds a "git" command that does not open a console window on
// Windows. All git invocations in this package must go through newGitCmd or
// newGitCmdContext so a detached daemon's git children never flash a console.
//
// The empty dir is intentional: callers set cmd.Dir (or pass "-C") themselves,
// and because safe.directory forwarding is disabled the runner never uses dir
// to compute the environment, so threading it here would be dead weight.
func newGitCmd(args ...string) *exec.Cmd {
	return gitRunner.Command(context.Background(), "", args...)
}

func newGitCmdContext(ctx context.Context, args ...string) *exec.Cmd {
	return gitRunner.Command(ctx, "", args...)
}

// gitOutput runs cmd and returns its stdout. When git fails, the error carries
// git's stderr instead of only the exit status.
func gitOutput(cmd *exec.Cmd) ([]byte, error) {
	out, err := cmd.Output()
	return out, procutil.WithStderr(err)
}

// GitUnavailable diagnoses a failed repository lookup without running Git again.
func GitUnavailable(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return nil
	}
	var gitErr *gitcmd.GitError
	if errors.As(err, &gitErr) && gitErr.Dir != "" {
		if _, statErr := os.Stat(gitErr.Dir + string(filepath.Separator) + "."); statErr != nil {
			return nil
		}
	}
	if !errors.Is(err, exec.ErrNotFound) {
		if gitErr == nil {
			return nil
		}
		if code, ok := gitErr.ExitCode(); (ok && (code <= 0 || code == 128)) ||
			(!ok && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrPermission) && !errors.Is(err, syscall.ENOEXEC)) {
			return nil
		}
	}
	hint := "install Git from https://git-scm.com/downloads"
	if runtime.GOOS == "darwin" {
		hint = "install Apple's command line developer tools with 'xcode-select --install', or " + hint
	}
	return fmt.Errorf("RoboRev can't run Git: %s", hint)
}

// gitLocalEnvKeys matches the local repository environment reported by
// `git rev-parse --local-env-vars` for current Git releases, plus
// GIT_INTERNAL_SUPER_PREFIX which Git uses internally for submodule context.
// These variables can make a git command ignore cmd.Dir or read repository
// state from the caller's checkout.
var gitLocalEnvKeys = map[string]struct{}{
	"GIT_DIR":                          {},
	"GIT_WORK_TREE":                    {},
	"GIT_INDEX_FILE":                   {},
	"GIT_OBJECT_DIRECTORY":             {},
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": {},
	"GIT_COMMON_DIR":                   {},
	"GIT_CONFIG":                       {},
	"GIT_CONFIG_COUNT":                 {},
	"GIT_CONFIG_PARAMETERS":            {},
	"GIT_GRAFT_FILE":                   {},
	"GIT_IMPLICIT_WORK_TREE":           {},
	"GIT_INTERNAL_SUPER_PREFIX":        {},
	"GIT_NAMESPACE":                    {},
	"GIT_NO_REPLACE_OBJECTS":           {},
	"GIT_PREFIX":                       {},
	"GIT_REPLACE_REF_BASE":             {},
	"GIT_QUARANTINE_PATH":              {},
	"GIT_SHALLOW_FILE":                 {},
}

var gitCommandConfigEnvPrefixes = []string{
	"GIT_CONFIG_KEY_",
	"GIT_CONFIG_VALUE_",
	"GIT_CONFIG_SCOPE_",
}

var gitCommitIdentityConfigKeys = map[string]struct{}{
	"author.email":    {},
	"author.name":     {},
	"committer.email": {},
	"committer.name":  {},
	"user.email":      {},
	"user.name":       {},
}

type gitConfigEntry struct {
	key   string
	value string
}

func newGitCommitCmd(ctx context.Context, repoPath string, args ...string) *exec.Cmd {
	cmd := procutil.CommandContext(ctx, "git", args...)
	cmd.Dir = repoPath
	procutil.HideConsole(cmd)
	cmd.Env = append(filterGitCommitEnv(cmd.Environ()), "GIT_TERMINAL_PROMPT=0")
	return cmd
}

func filterGitCommitEnv(env []string) []string {
	result := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(key)
		if isGitLocalEnvKey(upper) || isGitCommandConfigEnvKey(upper) {
			continue
		}
		result = append(result, entry)
	}
	return appendGitCommitIdentityConfig(result, env)
}

func isGitLocalEnvKey(upper string) bool {
	_, ok := gitLocalEnvKeys[upper]
	return ok
}

func isGitCommandConfigEnvKey(upper string) bool {
	for _, prefix := range gitCommandConfigEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

func appendGitCommitIdentityConfig(result, env []string) []string {
	config := gitCommitIdentityConfig(env)
	for i, entry := range config {
		result = append(result,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, entry.key),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, entry.value),
		)
	}
	if len(config) > 0 {
		result = append(result, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(config)))
	}
	return result
}

func gitCommitIdentityConfig(env []string) []gitConfigEntry {
	config := gitCommitIdentityConfigFromCount(env)
	config = append(config, gitCommitIdentityConfigFromParameters(env)...)
	return config
}

func gitCommitIdentityConfigFromCount(env []string) []gitConfigEntry {
	countValue, ok := envLastValue(env, "GIT_CONFIG_COUNT")
	if !ok {
		return nil
	}
	count, err := strconv.Atoi(countValue)
	if err != nil || count <= 0 {
		return nil
	}

	var config []gitConfigEntry
	for i := range count {
		key, keyOK := envLastValue(env, fmt.Sprintf("GIT_CONFIG_KEY_%d", i))
		value, valueOK := envLastValue(env, fmt.Sprintf("GIT_CONFIG_VALUE_%d", i))
		if !keyOK || !valueOK {
			continue
		}
		if _, ok := gitCommitIdentityConfigKeys[strings.ToLower(key)]; !ok {
			continue
		}
		config = append(config, gitConfigEntry{key: key, value: value})
	}
	return config
}

func gitCommitIdentityConfigFromParameters(env []string) []gitConfigEntry {
	parameters, ok := envLastValue(env, "GIT_CONFIG_PARAMETERS")
	if !ok {
		return nil
	}
	entries, ok := parseGitConfigParameters(parameters)
	if !ok {
		return nil
	}
	config := make([]gitConfigEntry, 0, len(entries))
	for _, entry := range entries {
		if _, ok := gitCommitIdentityConfigKeys[strings.ToLower(entry.key)]; ok {
			config = append(config, entry)
		}
	}
	return config
}

func parseGitConfigParameters(parameters string) ([]gitConfigEntry, bool) {
	var entries []gitConfigEntry
	for i := 0; ; {
		i = skipASCIISpaces(parameters, i)
		if i == len(parameters) {
			return entries, true
		}
		key, next, ok := parseGitSQToken(parameters, i)
		if !ok {
			return nil, false
		}
		i = next
		if i < len(parameters) && parameters[i] == '=' {
			if i+1 == len(parameters) || isASCIISpace(parameters[i+1]) {
				entries = append(entries, gitConfigEntry{key: key})
				i++
				continue
			}
			value, next, ok := parseGitSQToken(parameters, i+1)
			if !ok {
				return nil, false
			}
			entries = append(entries, gitConfigEntry{key: key, value: value})
			i = next
			continue
		}
		if cutKey, value, ok := strings.Cut(key, "="); ok {
			entries = append(entries, gitConfigEntry{key: cutKey, value: value})
			continue
		}
		entries = append(entries, gitConfigEntry{key: key})
	}
}

func parseGitSQToken(s string, start int) (string, int, bool) {
	if start >= len(s) || s[start] != '\'' {
		return "", start, false
	}
	var b strings.Builder
	for i := start + 1; i < len(s); {
		if s[i] != '\'' {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+3 < len(s) && s[i+1] == '\\' && s[i+2] == '\'' && s[i+3] == '\'' {
			b.WriteByte('\'')
			i += 4
			continue
		}
		return b.String(), i + 1, true
	}
	return "", start, false
}

func skipASCIISpaces(s string, i int) int {
	for i < len(s) && isASCIISpace(s[i]) {
		i++
	}
	return i
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func envLastValue(env []string, key string) (string, bool) {
	for _, v := range slices.Backward(env) {
		k, v, ok := strings.Cut(v, "=")
		if ok && strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

// normalizeMSYSPath converts MSYS-style paths (e.g., /c/Users/...) to Windows paths (C:\Users\...).
// On non-Windows systems, it just applies filepath.FromSlash.
func normalizeMSYSPath(path string) string {
	path = strings.TrimSpace(path)
	// On Windows, MSYS paths like /c/Users/... need to be converted to C:\Users\...
	// Regular paths like C:/Users/... just need slash conversion
	if runtime.GOOS == "windows" && len(path) >= 3 && path[0] == '/' {
		// Check for MSYS-style drive letter: /c/ or /C/
		if (path[1] >= 'a' && path[1] <= 'z' || path[1] >= 'A' && path[1] <= 'Z') && path[2] == '/' {
			// Convert /c/... to C:/...
			path = strings.ToUpper(string(path[1])) + ":" + path[2:]
		}
	}
	return filepath.FromSlash(path)
}

// CommitInfo holds metadata about a commit
type CommitInfo struct {
	SHA       string
	Author    string
	Subject   string
	Body      string // Full commit message body (excluding subject)
	Timestamp time.Time
}

// GetCommitInfo retrieves commit metadata
func GetCommitInfo(repoPath, sha string) (*CommitInfo, error) {
	return GetCommitInfoCtx(context.Background(), repoPath, sha)
}

// GetCommitInfoCtx is GetCommitInfo with a cancellable context.
func GetCommitInfoCtx(ctx context.Context, repoPath, sha string) (*CommitInfo, error) {
	// Use record separator (ASCII 30) to delimit fields - won't appear in commit messages
	const rs = "\x1e"
	cmd := newGitCmdContext(ctx, "log", "-1", "--encoding=UTF-8", "--format=%H"+rs+"%an"+rs+"%s"+rs+"%aI"+rs+"%b", sha)
	cmd.Dir = repoPath

	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git log: %w", err)
	}

	parts := strings.SplitN(strings.TrimSuffix(string(out), "\n"), rs, 5)
	if len(parts) < 4 {
		return nil, fmt.Errorf("unexpected git log output: %s", out)
	}

	ts, err := time.Parse(time.RFC3339, parts[3])
	if err != nil {
		ts = time.Now() // Fallback
	}

	var body string
	if len(parts) >= 5 {
		body = strings.TrimSpace(parts[4])
	}

	return &CommitInfo{
		SHA:       parts[0],
		Author:    parts[1],
		Subject:   parts[2],
		Body:      body,
		Timestamp: ts,
	}, nil
}

// GetCurrentBranch returns the current branch name, or empty string if detached HEAD.
// Uses symbolic-ref (without --short) and strips refs/heads/ directly, because both
// rev-parse --abbrev-ref and symbolic-ref --short can return "heads/branch" when the
// name is ambiguous with another ref (remote tracking branch, tag, etc.).
func GetCurrentBranch(repoPath string) string {
	return GetCurrentBranchCtx(context.Background(), repoPath)
}

// GetCurrentBranchCtx is GetCurrentBranch with a cancellable context.
func GetCurrentBranchCtx(ctx context.Context, repoPath string) string {
	cmd := newGitCmdContext(ctx, "symbolic-ref", "HEAD")
	cmd.Dir = repoPath

	out, err := cmd.Output()
	if err != nil {
		// Detached HEAD or not a git repo
		return ""
	}

	ref := strings.TrimSpace(string(out))
	return strings.TrimPrefix(ref, "refs/heads/")
}

// LocalBranchSet returns the names of all local branches.
func LocalBranchSet(
	ctx context.Context, repoPath string,
) (map[string]struct{}, error) {
	names, err := localBranchNames(ctx, repoPath, "")
	if err != nil {
		return nil, err
	}
	branches := make(map[string]struct{}, len(names))
	for _, name := range names {
		branches[name] = struct{}{}
	}
	return branches, nil
}

// OldestFirstParentCommit returns the first pending commit, or the tip if the range is empty or unreadable.
func OldestFirstParentCommit(ctx context.Context, repoPath, checkpoint, tip string) string {
	if !isFullObjectID(checkpoint) || !isFullObjectID(tip) || checkpoint == tip {
		return tip
	}
	cmd := newGitCmdContext(ctx, "rev-list", "--first-parent", "--reverse", checkpoint+".."+tip)
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil || len(out) == 0 {
		return tip
	}
	first, _, _ := strings.Cut(string(out), "\n")
	return first
}

// UnheldCommits reports missing commits and commits unreachable from worktree HEADs and local refs other than remote-tracking refs.
func UnheldCommits(ctx context.Context, repoPath string, commits []string) (map[string]bool, error) {
	// Identify garbage-collected commits before walking the remaining commits.
	refs := make([]string, 0, len(commits))
	for _, commit := range commits {
		if !isFullObjectID(commit) {
			return nil, fmt.Errorf("invalid commit %q", commit)
		}
		refs = append(refs, commit+"^{commit}")
	}
	if len(refs) == 0 {
		return nil, nil
	}
	ids, err := resolveObjectIDsCtx(ctx, repoPath, refs)
	if err != nil {
		return nil, err
	}
	unheld := make(map[string]bool, len(refs))
	var existing []string
	for i, id := range ids {
		unheld[commits[i]] = id == ""
		if id != "" {
			existing = append(existing, id)
		}
	}
	if len(existing) == 0 {
		return unheld, nil
	}
	matcher, err := unheldCommitMatcher(ctx, repoPath, existing)
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		if id != "" {
			unheld[commits[i]] = matcher.Matches(id)
		}
	}
	return unheld, nil
}

func unheldCommitMatcher(ctx context.Context, repoPath string, existing []string) (*BranchLineageMatcher, error) {
	cmd := newGitCmdContext(ctx, "rev-list", "--stdin", "--not", "--exclude=refs/remotes/*", "--all")
	cmd.Stdin = strings.NewReader(strings.Join(existing, "\n") + "\n")
	return runRevListMatcher(cmd, repoPath, "unheld commits")
}

// BranchesContaining returns the names of local branches whose history
// contains sha, sorted by name.
func BranchesContaining(
	ctx context.Context, repoPath, sha string,
) ([]string, error) {
	return localBranchNames(ctx, repoPath, sha)
}

func localBranchNames(
	ctx context.Context, repoPath, containsSHA string,
) ([]string, error) {
	args := []string{"for-each-ref", "--format=%(refname)"}
	if containsSHA != "" {
		args = append(args, "--contains="+containsSHA)
	}
	args = append(args, "refs/heads")
	cmd := newGitCmdContext(ctx, args...)
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("list local branches: %w", err)
	}
	var branches []string
	for line := range strings.SplitSeq(string(out), "\n") {
		branch := strings.TrimPrefix(strings.TrimSpace(line), "refs/heads/")
		if branch != "" {
			branches = append(branches, branch)
		}
	}
	sort.Strings(branches)
	return branches, nil
}

// inferBranchMaxCandidates bounds how many non-exact ancestor branches
// InferBranchForCommit will rank by distance. Above this it fails closed:
// committer-date or listing order does not bound distance, so ranking a
// truncated subset could miss a closer or tied branch.
const inferBranchMaxCandidates = 20

// InferBranchForCommit returns the local branch a detached-HEAD commit most
// likely belongs to: the unique branch whose tip equals the commit, or
// failing that the unique ancestor branch nearest along the commit's
// first-parent history (the mainline a detached worktree grew from).
// sha must be a full commit SHA. It returns "" when no unambiguous
// candidate exists (ties, more than inferBranchMaxCandidates ancestor
// branches, git errors, non-repos), in which case the job keeps an empty
// branch exactly as before inference existed.
func InferBranchForCommit(ctx context.Context, repoPath, sha string) string {
	cmd := newGitCmdContext(ctx, "for-each-ref", "--merged="+sha,
		"--format=%(objectname) %(refname)", "refs/heads")
	cmd.Dir = repoPath
	out, err := cmd.Output()
	if err != nil {
		return ""
	}

	exact, candidates, tips := parseMergedBranches(string(out), sha)
	if len(exact) == 1 {
		return exact[0]
	}
	if len(exact) > 1 || len(candidates) == 0 {
		return ""
	}
	if len(candidates) > inferBranchMaxCandidates {
		log.Printf(
			"infer branch: %d ancestor branches of %s exceed cap %d, skipping inference",
			len(candidates), sha, inferBranchMaxCandidates,
		)
		return ""
	}
	return nearestBranch(ctx, repoPath, sha, candidates, tips)
}

// parseMergedBranches splits "objectname refname" lines from for-each-ref
// into branches whose tip equals sha (exact) and ancestor branches
// (candidates), returning each candidate's tip SHA keyed by branch name.
func parseMergedBranches(out, sha string) (exact, candidates []string, tips map[string]string) {
	tips = make(map[string]string)
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		tip, ref, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		branch := strings.TrimPrefix(ref, "refs/heads/")
		if tip == sha {
			exact = append(exact, branch)
			continue
		}
		candidates = append(candidates, branch)
		tips[branch] = tip
	}
	return exact, candidates, tips
}

// nearestBranch returns the candidate branch whose tip is the fewest
// first-parent steps behind sha, or "" when the nearest distance ties, no
// candidate tip lies on sha's first-parent chain, or any distance lookup
// fails. Tips reachable only through merged-in side histories are skipped
// rather than ranked: their counts are not path lengths and can spuriously
// tie the true mainline branch (e.g. a merge whose second parent forked
// from its first parent). Git failures abort the whole ranking instead —
// skipping a failed candidate could crown a farther branch it would have
// beaten or tied.
func nearestBranch(ctx context.Context, repoPath, sha string, candidates []string, tips map[string]string) string {
	best := ""
	bestDist := -1
	for _, branch := range candidates {
		dist, onChain, err := FirstParentDistance(ctx, repoPath, tips[branch], sha)
		if err != nil {
			return ""
		}
		if !onChain {
			continue
		}
		switch {
		case bestDist == -1 || dist < bestDist:
			best, bestDist = branch, dist
		case dist == bestDist:
			best = "" // tie: ambiguous unless a closer branch follows
		}
	}
	return best
}

// FirstParentDistance returns the number of first-parent steps from sha back
// to tip. onChain is false when tip does not lie on sha's first-parent
// chain; err is non-nil for git or parsing failures, which callers must
// treat as aborting inference, never as an off-chain candidate. rev-list
// counts sha's first-parent chain above the point where it becomes
// reachable from tip; tip is on the chain only if that point is tip itself,
// which sha~n (n first-parent steps) verifies. sha~n can also fail for an
// ancestor reachable only through an orphan root; reporting that as an
// error fails closed, the conservative choice.
func FirstParentDistance(ctx context.Context, repoPath, tip, sha string) (dist int, onChain bool, err error) {
	cmd := newGitCmdContext(ctx, "rev-list", "--count", "--first-parent", tip+".."+sha)
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		return 0, false, fmt.Errorf("count first-parent range %s..%s: %w", tip, sha, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, false, fmt.Errorf("parse first-parent count: %w", err)
	}

	cmd = newGitCmdContext(ctx, "rev-parse", "--verify", fmt.Sprintf("%s~%d", sha, n))
	cmd.Dir = repoPath
	out, err = gitOutput(cmd)
	if err != nil {
		return 0, false, fmt.Errorf("resolve %s~%d: %w", sha, n, err)
	}
	if strings.TrimSpace(string(out)) != tip {
		return 0, false, nil
	}
	return n, true, nil
}

// IgnorePatternForDir returns the root-anchored ignore pattern for dir and a
// probe path that can be passed to git check-ignore.
func IgnorePatternForDir(repoPath, dir string) (pattern string, probe string, err error) {
	rel, err := filepath.Rel(repoPath, dir)
	if err != nil {
		return "", "", err
	}
	rel = filepath.Clean(rel)
	if rel == "." || !filepath.IsLocal(rel) {
		return "", "", fmt.Errorf("ignore directory must be under the repo root: %s", dir)
	}
	slashRel := filepath.ToSlash(rel)
	return "/" + slashRel + "/", filepath.ToSlash(filepath.Join(rel, ".roborev-ignore-check")), nil
}

// CheckIgnoreNoIndex reports whether path is ignored by git without requiring
// the path to exist or be tracked in the index.
func CheckIgnoreNoIndex(repoPath, path string) (bool, error) {
	cmd := newGitCmd("-C", repoPath, "check-ignore", "--quiet", "--no-index", path)
	_, err := gitOutput(cmd)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// EnsureLocalExcludePattern appends pattern to .git/info/exclude when the repo
// does not already ignore a path via tracked ignore files.
func EnsureLocalExcludePattern(repoPath, pattern string) error {
	excludePath, err := infoExcludePath(repoPath)
	if err != nil {
		return err
	}
	return AppendIgnorePatternFile(excludePath, pattern)
}

// HasTrackedFilesUnder reports whether git tracks any file at or under path.
func HasTrackedFilesUnder(repoPath, path string) (bool, error) {
	return HasTrackedFilesUnderCtx(context.Background(), repoPath, path)
}

// HasTrackedFilesUnderCtx reports whether git tracks any file at or under path.
func HasTrackedFilesUnderCtx(ctx context.Context, repoPath, path string) (bool, error) {
	rel, err := filepath.Rel(repoPath, path)
	if err != nil {
		return false, err
	}
	rel = filepath.Clean(rel)
	if rel == "." || !filepath.IsLocal(rel) {
		return false, fmt.Errorf("path must be under the repo root: %s", path)
	}
	cmd := newGitCmdContext(ctx, "-C", repoPath, "ls-files", "--", filepath.ToSlash(rel))
	out, err := gitOutput(cmd)
	if err != nil {
		return false, fmt.Errorf("git ls-files: %w", err)
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// EnsureNoTrackedFilesUnder rejects paths that already contain tracked files.
func EnsureNoTrackedFilesUnder(repoPath, path string) error {
	hasTrackedFiles, err := HasTrackedFilesUnder(repoPath, path)
	if err != nil {
		return err
	}
	if hasTrackedFiles {
		return fmt.Errorf("snapshot_dir must not contain tracked files: %s", path)
	}
	return nil
}

// ValidateRepoLocalPathNoSymlinks rejects repo-local paths whose existing path
// components contain symlinks or Windows junctions, or resolve outside the
// repository root.
func ValidateRepoLocalPathNoSymlinks(repoPath, path string) error {
	absRepo, err := filepath.Abs(repoPath)
	if err != nil {
		return err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(absRepo, absPath)
	if err != nil {
		return err
	}
	rel = filepath.Clean(rel)
	if rel == "." || !filepath.IsLocal(rel) {
		return fmt.Errorf("path must be under the repo root: %s", path)
	}
	resolvedRepo, err := pathresolve.EvalSymlinks(absRepo)
	if err != nil {
		return fmt.Errorf("resolve repo root: %w", err)
	}
	current := absRepo
	for part := range strings.SplitSeq(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		isLink, err := fslink.IsLink(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if isLink {
			return fmt.Errorf("snapshot_dir must not contain symlinks or junctions: %s", current)
		}
		resolvedCurrent, err := pathresolve.EvalSymlinks(current)
		if err != nil {
			return err
		}
		resolvedRel, err := filepath.Rel(resolvedRepo, resolvedCurrent)
		if err != nil {
			return err
		}
		if resolvedRel == "." || !filepath.IsLocal(resolvedRel) {
			return fmt.Errorf("snapshot_dir must stay under the repo root: %s", path)
		}
	}
	return nil
}

func infoExcludePath(repoPath string) (string, error) {
	cmd := newGitCmd("-C", repoPath, "rev-parse", "--git-path", "info/exclude")
	out, err := gitOutput(cmd)
	if err != nil {
		return "", fmt.Errorf("git rev-parse info/exclude: %w", err)
	}
	path := strings.TrimSpace(string(out))
	if path == "" {
		return "", fmt.Errorf("git rev-parse info/exclude returned an empty path")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(repoPath, path)
	}
	return path, nil
}

// AppendIgnorePatternFile appends roborev's snapshot ignore pattern to an
// ignore file, refusing symlinks and non-regular files.
func AppendIgnorePatternFile(path, pattern string) error {
	var prefix string
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink; refusing to update it", path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file; refusing to update it", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if data, err := os.ReadFile(path); err == nil {
		text := string(data)
		for line := range strings.SplitSeq(text, "\n") {
			if strings.TrimSpace(line) == pattern {
				return nil
			}
		}
		if len(text) > 0 && !strings.HasSuffix(text, "\n") {
			prefix = "\n"
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "%s# roborev snapshots\n%s\n", prefix, pattern)
	return err
}

// IsOnBaseBranch returns true if currentBranch is equivalent to base for the
// purpose of "already on the base branch" guardrails. Bare local names
// ("main") match directly. Slash-containing bases are classified by
// namespace: an unambiguous remote-tracking ref (refs/remotes/<base> exists,
// refs/heads/<base> does not) is stripped of its configured-remote prefix
// before comparison; an unambiguous local branch (only refs/heads/<base>
// exists) is compared verbatim; and an ambiguous name (both exist) is
// refused so neither the pathological local "origin/main" nor a shadowed
// remote-tracking ref is treated as "already on base".
func IsOnBaseBranch(repoPath, currentBranch, base string) bool {
	if currentBranch == "" {
		return false
	}
	if !strings.Contains(base, "/") {
		return currentBranch == base
	}
	remoteExists := refExists(repoPath, "refs/remotes/"+base)
	localExists := refExists(repoPath, "refs/heads/"+base)
	if !remoteExists && !localExists {
		return false
	}
	if localExists && !remoteExists {
		return currentBranch == base
	}
	if localExists && remoteExists {
		return false
	}
	// remoteExists && !localExists — unambiguously remote-tracking.
	stripped := stripRemotePrefix(repoPath, base)
	if stripped == base {
		// The prefix did not match any configured remote name; bail out
		// rather than matching against an unstripped slashy name.
		return false
	}
	return currentBranch == stripped
}

// UpstreamIsTrunk reports whether ref's @{upstream} points to the
// repository's trunk. Only remote-tracking upstreams can be trunk: a
// local-branch upstream (configured via branch.<name>.remote = ".") is
// rejected even if its short name coincidentally matches the default
// branch. For remote-tracking upstreams, the configured merge branch must
// exactly match the branch part of GetDefaultBranch. This comparison works
// even if the upstream ref or remote has gone missing. Returns false if ref
// has no upstream configured or the default branch cannot be detected.
func UpstreamIsTrunk(repoPath, ref string) bool {
	cfg, ok := readUpstreamConfig(repoPath, ref)
	if !ok {
		return false
	}
	if !strings.HasPrefix(cfg.qualified, "refs/remotes/") {
		return false
	}
	defaultBranch, err := GetDefaultBranch(repoPath)
	if err != nil {
		return false
	}
	return cfg.mergeBranch == strings.TrimPrefix(defaultBranch, "origin/")
}

// stripRemotePrefix removes the longest configured-remote prefix from ref.
// "origin/main" → "main", "company/fork/main" → "main" (when "company/fork" is
// a remote), "origin/team/main" → "team/main" (when only "origin" is a remote
// — "origin/team" is not), and bare "main" → "main".
func stripRemotePrefix(repoPath, ref string) string {
	if !strings.Contains(ref, "/") {
		return ref
	}
	remotes, err := listRemotes(repoPath)
	if err != nil {
		return ref
	}
	// Longest match first so multi-slash remote names (e.g. "company/fork") are
	// tested before shorter prefixes that happen to overlap.
	sort.Slice(remotes, func(i, j int) bool { return len(remotes[i]) > len(remotes[j]) })
	for _, r := range remotes {
		if stripped, ok := strings.CutPrefix(ref, r+"/"); ok {
			return stripped
		}
	}
	return ref
}

// refExists reports whether the given fully-qualified ref resolves in the repo.
func refExists(repoPath, fullRef string) bool {
	cmd := newGitCmd("rev-parse", "--verify", "--quiet", fullRef)
	cmd.Dir = repoPath
	return cmd.Run() == nil
}

// listRemotes returns the names of configured remotes (e.g. ["origin", "upstream"]).
// Uses strings.Fields so CRLF-terminated output on Windows doesn't leave stray
// "\r" on remote names (which would break prefix matching downstream).
func listRemotes(repoPath string) ([]string, error) {
	cmd := newGitCmd("remote")
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git remote: %w", err)
	}
	return strings.Fields(string(out)), nil
}

// DiffOptions controls how review diffs are generated.
type DiffOptions struct {
	// IgnoreAttributes ignores all .gitattributes files (including those on
	// the base commit) by sourcing attributes from the empty tree. Security
	// reviews enable this so repository attributes cannot suppress text diffs.
	IgnoreAttributes bool
}

// attrSourceSupport caches whether the git binary accepts --attr-source:
// 0 = unchecked, 1 = unsupported, 2 = supported.
var attrSourceSupport atomic.Int32

// gitSupportsAttrSource reports whether the installed git binary accepts
// --attr-source=<tree> (Git 2.42+). Canceled contexts and transient execution
// errors are never cached so a temporary failure cannot permanently disable
// attribute isolation.
func gitSupportsAttrSource(ctx context.Context) bool {
	switch attrSourceSupport.Load() {
	case 2:
		return true
	case 1:
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	cmd := newGitCmdContext(ctx, "--attr-source="+EmptyTreeSHA, "--version")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return false
	}
	if err == nil {
		attrSourceSupport.Store(2)
		return true
	}
	if _, ok := errors.AsType[*exec.ExitError](err); ok && strings.Contains(strings.ToLower(string(out)), "attr-source") {
		if attrSourceSupport.CompareAndSwap(0, 1) {
			log.Printf("git does not support --attr-source (requires Git 2.42+); .gitattributes isolation is disabled")
		}
	}
	return false
}

func resolveAttrSource(ctx context.Context, repoPath string, opts DiffOptions, fallback func() string) string {
	if !gitSupportsAttrSource(ctx) {
		return ""
	}
	if opts.IgnoreAttributes {
		if empty, err := EmptyTree(ctx, repoPath); err == nil {
			return empty
		}
		return EmptyTreeSHA
	}
	if fallback != nil {
		if ref := strings.TrimSpace(fallback()); ref != "" {
			return ref
		}
	}
	if empty, err := EmptyTree(ctx, repoPath); err == nil {
		return empty
	}
	return EmptyTreeSHA
}

func rangeAttrSource(ctx context.Context, repoPath, rangeRef string) string {
	start, end, ok := ParseRange(rangeRef)
	if !ok {
		return ""
	}
	start = strings.TrimSpace(start)
	if rest, ok := strings.CutPrefix(end, "."); ok {
		// Three-dot range "base...head": source attributes from the merge-base.
		if mb, err := GetMergeBaseCtx(ctx, repoPath, start, strings.TrimSpace(rest)); err == nil && mb != "" {
			return mb
		}
	}
	return start
}

// GetDiff returns the full diff for a commit, excluding generated
// files like lock files. Extra exclude patterns (filenames or globs)
// are appended to the built-in exclusion list.
func GetDiff(
	repoPath, sha string, extraExcludes ...string,
) (string, error) {
	return GetDiffCtx(context.Background(), repoPath, sha, extraExcludes...)
}

// GetDiffCtx is GetDiff with a cancellable context.
func GetDiffCtx(
	ctx context.Context, repoPath, sha string, extraExcludes ...string,
) (string, error) {
	return GetDiffWithOptionsCtx(ctx, repoPath, sha, DiffOptions{}, extraExcludes...)
}

// GetDiffWithOptionsCtx returns the full diff for a commit with explicit diff options.
// By default, .gitattributes are read from the commit's base rather than the
// reviewed commit or working tree so a commit cannot hide its own changes with -diff.
func GetDiffWithOptionsCtx(
	ctx context.Context, repoPath, sha string, opts DiffOptions, extraExcludes ...string,
) (string, error) {
	args := []string{"show", "--root", "--src-prefix=a/", "--dst-prefix=b/", sha, "--format=", "--"}
	args = append(args, ReviewPathspecArgs(extraExcludes...)...)
	attrSource := resolveAttrSource(ctx, repoPath, opts, func() string {
		base, err := CommitBaseCtx(ctx, repoPath, sha)
		if err != nil {
			return ""
		}
		return base
	})

	out, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, args)
	if err != nil {
		return "", fmt.Errorf("git show: %w", err)
	}

	return string(out), nil
}

// ResolveSHA resolves a ref (like HEAD) to a full SHA
func ResolveSHA(repoPath, ref string) (string, error) {
	return ResolveSHACtx(context.Background(), repoPath, ref)
}

// ResolveBranchTarget prefers an exact local branch and returns its full
// name for branch configuration and history, plus the commit to review.
func ResolveBranchTarget(ctx context.Context, repoPath, name string) (string, string, error) {
	ref := name
	if !strings.HasPrefix(name, "refs/") {
		ref = "refs/heads/" + name
	}
	if strings.HasPrefix(ref, "refs/heads/") {
		_, err := gitRunner.Output(ctx, repoPath, "show-ref", "--verify", "--quiet", ref)
		if err == nil {
			out, err := gitRunner.Output(ctx, repoPath, "show-ref", "--verify", "--hash", ref)
			return ref, strings.TrimSpace(string(out)), err
		}
		if !gitcmd.IsExitCode(err, 1) {
			return "", "", err
		}
	}

	// Preserve other revisions, but don't accept Git's choice when it
	// warns about competing refs and still exits successfully.
	runner := gitRunner
	runner.Env = append(os.Environ(), "LC_ALL=C")
	out, stderr, err := runner.Run(ctx, repoPath, nil, "-c", "core.warnAmbiguousRefs=true",
		"rev-parse", "--verify", "--end-of-options", name)
	if err != nil {
		return "", "", err
	}
	for line := range bytes.Lines(stderr) {
		if !bytes.HasPrefix(line, []byte("warning: refname ")) || !bytes.HasSuffix(bytes.TrimSpace(line), []byte(" is ambiguous.")) {
			continue
		}
		return "", "", fmt.Errorf("%s To choose one, specify a full ref such as refs/remotes/origin/main, or a commit SHA", bytes.TrimSpace(line))
	}
	commit, err := PeelCommit(ctx, repoPath, string(out))
	if err != nil {
		return "", "", err
	}
	full, err := gitRunner.Output(ctx, repoPath, "rev-parse", "--symbolic-full-name", "--verify", "--end-of-options", name)
	if err != nil {
		return "", "", err
	}
	if resolved := strings.TrimSpace(string(full)); strings.HasPrefix(resolved, "refs/heads/") {
		name = resolved
	}
	return name, commit, nil
}

// ResolveSHACtx is ResolveSHA with a cancellable context.
func ResolveSHACtx(ctx context.Context, repoPath, ref string) (string, error) {
	cmd := newGitCmdContext(ctx, "rev-parse", ref)
	cmd.Dir = repoPath

	out, err := gitOutput(cmd)
	if err != nil {
		return "", fmt.Errorf("git rev-parse: %w", err)
	}

	return strings.TrimSpace(string(out)), nil
}

// ResolveSHAsCtx resolves refs to object IDs in at most one git process, without peeling
// annotated tags. Empty, newline-containing, and unresolved refs map to "".
func ResolveSHAsCtx(ctx context.Context, repoPath string, refs []string) (map[string]string, error) {
	resolved := make(map[string]string, len(refs))
	pending := make([]string, 0, len(refs))
	for _, ref := range refs {
		if _, ok := resolved[ref]; ok {
			continue
		}
		resolved[ref] = ""
		if ref == "" || strings.Contains(ref, "\n") {
			continue
		}
		// Like rev-parse, accept full IDs without checking the object store.
		// In partial clones, cat-file can fetch missing objects one at a time.
		if isFullObjectID(ref) {
			resolved[ref] = ref
			continue
		}
		pending = append(pending, ref)
	}
	if len(pending) == 0 {
		return resolved, nil
	}
	ids, err := resolveObjectIDsCtx(ctx, repoPath, pending)
	if err != nil {
		return nil, err
	}
	for i, ref := range pending {
		resolved[ref] = ids[i]
	}
	return resolved, nil
}

func resolveObjectIDsCtx(ctx context.Context, repoPath string, refs []string) ([]string, error) {
	var input strings.Builder
	for _, ref := range refs {
		input.WriteString(ref)
		input.WriteByte('\n')
	}
	cmd := newGitCmdContext(ctx, "cat-file", "--batch-check=%(objectname)")
	cmd.Dir = repoPath
	cmd.Stdin = strings.NewReader(input.String())
	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git cat-file resolve refs: %w", err)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\r\n"), "\n")
	if len(lines) != len(refs) {
		return nil, fmt.Errorf("git cat-file resolve refs: got %d results for %d refs", len(lines), len(refs))
	}
	for i, line := range lines {
		// Missing or ambiguous names are unresolved.
		sha := strings.TrimSpace(line)
		if !isFullObjectID(sha) {
			sha = ""
		}
		lines[i] = sha
	}
	return lines, nil
}

// ResolveCommitCtx resolves ref to the SHA of the commit it names, peeling
// an annotated tag. It resolves ref as written before peeling, because in a
// message-search ref such as ":/fix login" git reads a ^{commit} suffix as
// part of the search text.
func ResolveCommitCtx(ctx context.Context, repoPath, ref string) (string, error) {
	sha, err := gitRunner.Output(ctx, repoPath, "rev-parse", "--verify", "--end-of-options", ref)
	if err != nil {
		return "", err
	}
	return PeelCommit(ctx, repoPath, string(sha))
}

// PeelCommit resolves an object SHA to the commit it points to.
func PeelCommit(ctx context.Context, repoPath, sha string) (string, error) {
	out, err := gitRunner.Output(ctx, repoPath, "rev-parse", "--verify", "--end-of-options", strings.TrimSpace(sha)+"^{commit}")
	return strings.TrimSpace(string(out)), err
}

// IsAncestor checks if ancestor is an ancestor of descendant.
// Returns (true, nil) if ancestor is reachable from descendant via the commit graph.
// Returns (false, nil) if ancestor is not an ancestor (git exits with status 1).
// Returns (false, error) for git errors (e.g., bad object, repo issues).
func IsAncestor(repoPath, ancestor, descendant string) (bool, error) {
	cmd := newGitCmd("merge-base", "--is-ancestor", ancestor, descendant)
	cmd.Dir = repoPath
	_, err := gitOutput(cmd)
	if err == nil {
		return true, nil
	}
	// Exit code 1 means "not ancestor", which is not an error
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	// Any other error (exit code 128, etc.) is a real git error
	return false, fmt.Errorf("git merge-base --is-ancestor: %w", err)
}

// BranchLineageMatcher caches the current branch lineage as a commit set so a
// batch of branchless concrete review refs can be checked without repeatedly
// spawning git processes. For non-default branches, the set contains commits
// reachable from head and not reachable from the repository default branch. For
// the default branch itself, the set contains commits reachable from head.
type BranchLineageMatcher struct {
	repoPath       string
	commits        map[string]struct{}
	resolvedCommit map[string]string
}

// NewBranchLineageMatcherCtx builds a reusable matcher for currentBranch's
// current lineage. A matching ref must be reachable from head. For non-default
// branches, refs already reachable from the default branch are excluded so
// branchless reviews from trunk history do not follow every feature branch. If
// the default branch cannot be identified, it returns an error, so concrete
// branchless refs fail closed because there is no trunk boundary to compare
// against.
func NewBranchLineageMatcherCtx(ctx context.Context, repoPath, currentBranch, head string) (*BranchLineageMatcher, error) {
	currentBranch = strings.TrimSpace(currentBranch)
	head = strings.TrimSpace(head)
	if repoPath == "" || currentBranch == "" || head == "" {
		return nil, fmt.Errorf("repo path, current branch, and head are required")
	}
	defaultBranch, err := GetDefaultBranch(repoPath)
	if err != nil {
		return nil, err
	}
	args := []string{"rev-list", head}
	if !IsOnBaseBranch(repoPath, currentBranch, defaultBranch) {
		args = append(args, "--not", defaultBranch)
	}
	return newRevListMatcher(ctx, repoPath, "branch lineage", args)
}

// NewHeadAncestryMatcherCtx builds a matcher whose commit set is every commit
// reachable from head, so Matches reports whether a ref is head or one of its
// ancestors. It answers IsAncestor for a batch of refs with one git process
// instead of one process per ref.
func NewHeadAncestryMatcherCtx(ctx context.Context, repoPath, head string) (*BranchLineageMatcher, error) {
	head = strings.TrimSpace(head)
	if repoPath == "" || head == "" {
		return nil, fmt.Errorf("repo path and head are required")
	}
	return newRevListMatcher(ctx, repoPath, "head ancestry", []string{"rev-list", head})
}

func newRevListMatcher(ctx context.Context, repoPath, what string, args []string) (*BranchLineageMatcher, error) {
	return runRevListMatcher(newGitCmdContext(ctx, args...), repoPath, what)
}

func runRevListMatcher(cmd *exec.Cmd, repoPath, what string) (*BranchLineageMatcher, error) {
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git rev-list %s: %w", what, err)
	}
	commits := make(map[string]struct{})
	for commit := range strings.FieldsSeq(string(out)) {
		commits[commit] = struct{}{}
	}
	return &BranchLineageMatcher{
		repoPath:       repoPath,
		commits:        commits,
		resolvedCommit: make(map[string]string),
	}, nil
}

// ResolveRefs peels refs to commit IDs with one git process and caches the
// results for Matches. Without it, Matches starts one git process for each
// abbreviated or symbolic ref, and rejects full object IDs outside the commit
// set, such as the object ID of an annotated tag. Range refs use their end ref.
func (m *BranchLineageMatcher) ResolveRefs(ctx context.Context, refs []string) error {
	if m == nil {
		return nil
	}
	pending := make([]string, 0, len(refs))
	queued := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		ref = lineageMatchRef(ref)
		// cat-file reads one name per line, so a ref containing a newline
		// cannot be sent; Matches resolves any such ref on its own. The -Z
		// option would lift this, but it needs a newer Git than roborev requires.
		if ref == "" || strings.Contains(ref, "\n") {
			continue
		}
		if _, ok := m.commits[ref]; ok {
			continue
		}
		if _, ok := m.resolvedCommit[ref]; ok {
			continue
		}
		if _, ok := queued[ref]; ok {
			continue
		}
		queued[ref] = struct{}{}
		pending = append(pending, ref)
	}
	if len(pending) == 0 {
		return nil
	}
	names := make([]string, len(pending))
	for i, ref := range pending {
		names[i] = ref + "^{commit}"
	}
	resolved, err := resolveObjectIDsCtx(ctx, m.repoPath, names)
	if err != nil {
		return err
	}
	for i, ref := range pending {
		m.resolvedCommit[ref] = resolved[i]
	}
	return nil
}

// Matches reports whether ref belongs to the cached branch lineage. Range refs
// are matched by their end ref.
func (m *BranchLineageMatcher) Matches(ref string) bool {
	if m == nil {
		return false
	}
	ref = lineageMatchRef(ref)
	if ref == "" {
		return false
	}
	if _, ok := m.commits[ref]; ok {
		return true
	}
	commit, ok := m.resolvedCommit[ref]
	if !ok {
		if isFullObjectID(ref) {
			return false
		}
		var err error
		commit, err = ResolveSHA(m.repoPath, ref)
		if err != nil {
			m.resolvedCommit[ref] = ""
			return false
		}
		m.resolvedCommit[ref] = commit
	}
	if commit == "" {
		return false
	}
	_, ok = m.commits[commit]
	return ok
}

func lineageMatchRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if _, end, ok := ParseRange(ref); ok {
		// ParseRange splits a...b into a and ".b".
		ref = strings.TrimSpace(strings.TrimPrefix(end, "."))
	}
	return ref
}

func isFullObjectID(ref string) bool {
	if len(ref) != 40 && len(ref) != 64 {
		return false
	}
	for _, r := range ref {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			continue
		}
		return false
	}
	return true
}

// GetRepoRoot returns the root directory of the git repository
func GetRepoRoot(path string) (string, error) {
	return GetRepoRootCtx(context.Background(), path)
}

// GetRepoRootCtx returns the root directory of the git repository.
func GetRepoRootCtx(ctx context.Context, path string) (string, error) {
	// A linked worktree has a .git file that names its worktree-specific
	// administrative directory. Prefer that local binding over
	// --show-toplevel: a shared core.worktree setting can make Git report a
	// sibling checkout even while HEAD and --git-dir still belong to the
	// worktree containing path.
	if root, found, err := linkedWorktreeRoot(path); found {
		if err != nil {
			return "", err
		}
		return root, nil
	}

	cmd := newGitCmdContext(ctx, "rev-parse", "--show-toplevel")
	cmd.Dir = path

	out, err := gitOutput(cmd)
	if err != nil {
		return "", fmt.Errorf("git rev-parse --show-toplevel: %w", err)
	}

	// Git on Windows can return MSYS-style paths (/c/Users/...) or forward-slash paths (C:/...).
	// Convert to native Windows paths for consistency with Go's filepath.
	return normalizeMSYSPath(string(out)), nil
}

func linkedWorktreeRoot(path string) (string, bool, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false, nil
	}
	if info, statErr := os.Stat(abs); statErr == nil && !info.IsDir() {
		abs = filepath.Dir(abs)
	}

	for dir := abs; ; dir = filepath.Dir(dir) {
		marker := filepath.Join(dir, ".git")
		info, err := os.Lstat(marker)
		if err == nil && info.Mode().IsRegular() {
			data, readErr := os.ReadFile(marker)
			if readErr != nil {
				return "", true, fmt.Errorf("read linked worktree marker: %w", readErr)
			}
			gitDir, found := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
			if !found {
				return "", true, fmt.Errorf("invalid linked worktree marker %s", marker)
			}
			gitDir = strings.TrimSpace(gitDir)
			if !filepath.IsAbs(gitDir) {
				gitDir = filepath.Join(dir, gitDir)
			}

			resolved, resolveErr := ResolveGitDir(path)
			if resolveErr != nil {
				return "", true, resolveErr
			}
			if cleanEvalPath(gitDir) != cleanEvalPath(resolved) {
				return "", true, fmt.Errorf("linked worktree marker does not match git directory")
			}
			return cleanEvalPath(dir), true, nil
		}
		if err == nil {
			return "", false, nil
		}
		if !os.IsNotExist(err) {
			return "", true, fmt.Errorf("inspect git marker: %w", err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false, nil
		}
	}
}

// ValidateWorktreeForRepo checks that worktreePath is a git checkout
// whose main repository root matches repoRoot. Returns true if the
// worktree is valid for the given repo. Returns false (without error)
// if the path doesn't exist, isn't a git repo, or belongs to a
// different repository.
func ValidateWorktreeForRepo(worktreePath, repoRoot string) bool {
	// Verify the path is itself a checkout root (not a subdirectory).
	toplevel, err := GetRepoRoot(worktreePath)
	if err != nil {
		return false
	}
	if cleanEvalPath(toplevel) != cleanEvalPath(worktreePath) {
		return false
	}
	// Verify the checkout belongs to the same main repository.
	mainRoot, err := GetMainRepoRoot(worktreePath)
	if err != nil {
		return false
	}
	return cleanEvalPath(mainRoot) == cleanEvalPath(repoRoot)
}

// cleanEvalPath resolves symlinks and cleans the path for comparison.
// Falls back to filepath.Clean if symlink resolution fails.
func cleanEvalPath(p string) string {
	if resolved, err := pathresolve.EvalSymlinks(p); err == nil {
		return resolved
	}
	return filepath.Clean(p)
}

// ResolveGitDir returns the absolute path to the .git directory for a
// repository, correctly handling worktrees and MSYS-style paths on
// Windows.
func ResolveGitDir(repoPath string) (string, error) {
	cmd := newGitCmd("rev-parse", "--git-dir")
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-dir: %w", err)
	}
	gitDir := normalizeMSYSPath(string(out))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoPath, gitDir)
	}
	return filepath.Clean(gitDir), nil
}

// ResolveGitCommonDir returns the repository-wide git metadata directory.
// Linked worktrees therefore resolve to the same path as the main worktree.
func ResolveGitCommonDir(repoPath string) (string, error) {
	cmd := newGitCmd("rev-parse", "--git-common-dir")
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-common-dir: %w", err)
	}
	commonDir := normalizeMSYSPath(string(out))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(repoPath, commonDir)
	}
	return filepath.Clean(commonDir), nil
}

// MainCheckoutRoot resolves the physical checkout first so Git's relative
// common directory is interpreted from the same path Git used.
func MainCheckoutRoot(ctx context.Context, path string) (string, error) {
	root, err := gitrepo.Root(ctx, path)
	if _, statErr := os.Stat(root); err != nil || statErr != nil {
		return "", cmp.Or(err, statErr) // Git can report a folder that is gone.
	}
	return gitrepo.MainRoot(ctx, root)
}

// GetMainRepoRoot returns the main repository root, resolving through worktrees.
// For a regular repository or submodule, this returns the same as GetRepoRoot.
// For a worktree, this returns the main repository's root path.
func GetMainRepoRoot(path string) (string, error) {
	return GetMainRepoRootCtx(context.Background(), path)
}

// GetMainRepoRootCtx returns the main repository root, resolving through worktrees.
func GetMainRepoRootCtx(ctx context.Context, path string) (string, error) {
	// Get both --git-dir and --git-common-dir to detect worktrees
	// For regular repos: both return ".git" (or absolute path)
	// For submodules: both return the same path (e.g., "../.git/modules/sub")
	// For worktrees: --git-dir returns worktree-specific dir, --git-common-dir returns main repo's .git
	gitDirCmd := newGitCmdContext(ctx, "rev-parse", "--git-dir")
	gitDirCmd.Dir = path
	gitDirOut, err := gitOutput(gitDirCmd)
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-dir: %w", err)
	}
	gitDir := normalizeMSYSPath(string(gitDirOut))

	commonDirCmd := newGitCmdContext(ctx, "rev-parse", "--git-common-dir")
	commonDirCmd.Dir = path
	commonDirOut, err := gitOutput(commonDirCmd)
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-common-dir: %w", err)
	}
	commonDir := normalizeMSYSPath(string(commonDirOut))

	// Make paths absolute for comparison
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(path, gitDir)
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(path, commonDir)
	}
	gitDir = filepath.Clean(gitDir)
	commonDir = filepath.Clean(commonDir)

	// Only apply worktree resolution if git-dir differs from common-dir
	// This ensures submodules (where both are the same) use GetRepoRoot
	if gitDir != commonDir {
		// This is a worktree. For regular worktrees, commonDir ends with ".git"
		// and the main repo is its parent. For submodule worktrees, commonDir
		// is inside .git/modules/ and we need to read the core.worktree config.
		//
		// Some workspace managers create linked worktrees from a bare common
		// repository (for example, commonDir=/path/to/repo.git). In that layout
		// there is no main working tree, so the current checkout root is the
		// stable repo-local path to register and use for config resolution.
		// Ask git itself rather than reading <commonDir>/config directly, so a
		// core.bare kept in config.worktree (extensions.worktreeConfig) counts.
		bareCmd := newGitCmdContext(ctx, "--git-dir="+commonDir, "rev-parse", "--is-bare-repository")
		bareCmd.Dir = path
		if out, err := bareCmd.Output(); err == nil && strings.TrimSpace(string(out)) == "true" {
			return GetRepoRootCtx(ctx, path)
		}

		if filepath.Base(commonDir) == ".git" {
			// Regular worktree - parent of .git is the repo root
			return filepath.Dir(commonDir), nil
		}

		// Submodule worktree - read core.worktree from config
		cmd := newGitCmdContext(ctx, "config", "--file", filepath.Join(commonDir, "config"), "core.worktree")
		out, err := gitOutput(cmd)
		if err != nil {
			return "", fmt.Errorf("git config core.worktree for submodule worktree: %w", err)
		}
		worktree := normalizeMSYSPath(string(out))
		if !filepath.IsAbs(worktree) {
			worktree = filepath.Join(commonDir, worktree)
		}
		return filepath.Clean(worktree), nil
	}

	// Regular repo or submodule - use standard resolution
	return GetRepoRootCtx(ctx, path)
}

// ReadFile reads a file at a specific commit
func ReadFile(ctx context.Context, repoPath, sha, filePath string) ([]byte, error) {
	cmd := newGitCmdContext(ctx, "show", fmt.Sprintf("%s:%s", sha, filePath))
	cmd.Dir = repoPath

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("git show %s:%s: %s", sha, filePath, stderr.String())
	}

	return stdout.Bytes(), nil
}

// ErrUnresolvedLink means a policy path does not resolve to a blob in its tree.
var ErrUnresolvedLink = errors.New("must be a file, or a symlink to a file in the same commit")

// ReadPolicyFile follows links inside the commit only. Git distinguishes an
// absent optional file from a dangling, looping, or out-of-tree link.
func ReadPolicyFile(ctx context.Context, repoPath, ref, name string) ([]byte, error) {
	spec := ref + ":" + name
	if strings.ContainsAny(spec, "\r\n") {
		return nil, fmt.Errorf("ref or file path contains a line break: %q", spec)
	}
	cmd := newGitCmdContext(ctx, "cat-file", "--batch", "--follow-symlinks")
	cmd.Dir = repoPath
	cmd.Stdin = strings.NewReader(spec + "\n")
	out, err := gitOutput(cmd)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("git could not read %s: %w", spec, err)
	}
	header, data, ok := bytes.Cut(out, []byte{'\n'})
	if string(header) == spec+" missing" {
		// Batch mode also reports unknown refs and missing objects as missing.
		if _, err := readRefFile(ctx, repoPath, ref, name); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("git could not read %s", spec)
	}
	fields := strings.Fields(string(header))
	if len(fields) == 2 && slices.Contains([]string{"symlink", "dangling", "loop", "notdir"}, fields[0]) {
		return nil, fmt.Errorf("%s: %w (git reports: %s)", spec, ErrUnresolvedLink, fields[0])
	}
	if len(fields) == 3 && fields[1] != "blob" {
		return nil, fmt.Errorf("%s: %w (git object type: %s)", spec, ErrUnresolvedLink, fields[1])
	}
	if !ok || len(fields) != 3 || len(data) == 0 {
		return nil, fmt.Errorf("reading %s: unexpected response from git: %q", spec, header)
	}
	return data[:len(data)-1], nil // --batch appends a newline to each blob.
}

// ErrNotFile reports that a path names no file at a commit: it is missing,
// or it is a directory or submodule.
var ErrNotFile = errors.New("not a file")

// RefFile is a blob read from a commit. Symlink is true when the tree entry
// stores a link target instead of regular file contents.
type RefFile struct {
	Data    []byte
	Symlink bool
}

// ReadRefFile reads a file and its tree mode at a specific commit.
func ReadRefFile(repoPath, sha, filePath string) (RefFile, error) {
	return readRefFile(context.Background(), repoPath, sha, filePath)
}

func readRefFile(ctx context.Context, repoPath, sha, filePath string) (RefFile, error) {
	cmd := newGitCmdContext(ctx, "ls-tree", "-z", sha, "--", filePath)
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		if ctx.Err() != nil {
			return RefFile{}, ctx.Err()
		}
		return RefFile{}, fmt.Errorf("git ls-tree %s:%s: %w", sha, filePath, err)
	}
	entry := bytes.TrimSuffix(out, []byte{0})
	metadata, entryPath, ok := bytes.Cut(entry, []byte{'\t'})
	fields := bytes.Fields(metadata)
	if !ok || len(fields) != 3 || string(entryPath) != filePath ||
		string(fields[1]) != "blob" {
		return RefFile{}, fmt.Errorf(
			"git path %s:%s is %w", sha, filePath, ErrNotFile,
		)
	}
	symlink := string(fields[0]) == "120000"

	cmd = newGitCmdContext(ctx, "cat-file", "blob", string(fields[2]))
	cmd.Dir = repoPath
	data, err := gitOutput(cmd)
	if err != nil {
		if ctx.Err() != nil {
			return RefFile{}, ctx.Err()
		}
		return RefFile{}, fmt.Errorf("git cat-file %s:%s: %w", sha, filePath, err)
	}
	return RefFile{Data: data, Symlink: symlink}, nil
}

// GetParentCommitsCtx returns up to count commits from sha, newest first, after skipping skip commits.
func GetParentCommitsCtx(ctx context.Context, repoPath, sha string, count, skip int) ([]string, error) {
	cmd := newGitCmdContext(ctx, "log", "--format=%H", "-n", fmt.Sprintf("%d", count), fmt.Sprintf("--skip=%d", skip), sha)
	cmd.Dir = repoPath

	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git log: %w", err)
	}

	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var commits []string
	for _, line := range lines {
		if line != "" {
			commits = append(commits, line)
		}
	}

	return commits, nil
}

// GetCommitParents returns the direct parent commits for sha.
func GetCommitParents(repoPath, sha string) ([]string, error) {
	return GetCommitParentsCtx(context.Background(), repoPath, sha)
}

// GetCommitParentsCtx is GetCommitParents with a cancellable context.
func GetCommitParentsCtx(ctx context.Context, repoPath, sha string) ([]string, error) {
	cmd := newGitCmdContext(ctx, "show", "-s", "--format=%P", sha)
	cmd.Dir = repoPath

	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git show parents: %w", err)
	}

	return strings.Fields(string(out)), nil
}

// CommitBaseCtx returns what a review of the single commit sha compares it
// with: its first parent, or the empty tree for a root commit.
func CommitBaseCtx(ctx context.Context, repoPath, sha string) (string, error) {
	parents, err := GetCommitParentsCtx(ctx, repoPath, sha)
	if err != nil {
		return "", err
	}
	if len(parents) == 0 {
		return EmptyTree(ctx, repoPath)
	}
	return parents[0], nil
}

// IsRange returns true if the ref is a range (contains "..")
func IsRange(ref string) bool {
	return strings.Contains(ref, "..")
}

// ParseRange splits a range ref into start and end
func ParseRange(ref string) (start, end string, ok bool) {
	parts := strings.SplitN(ref, "..", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// GetRangeCommits returns all commits in a range (oldest first)
func GetRangeCommits(repoPath, rangeRef string) ([]string, error) {
	return GetRangeCommitsCtx(context.Background(), repoPath, rangeRef)
}

// GetRangeCommitsCtx is GetRangeCommits with a cancellable context.
func GetRangeCommitsCtx(ctx context.Context, repoPath, rangeRef string) ([]string, error) {
	cmd := newGitCmdContext(ctx, "log", "--format=%H", "--reverse", rangeRef)
	cmd.Dir = repoPath

	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git log range: %w", err)
	}

	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var commits []string
	for _, line := range lines {
		if line != "" {
			commits = append(commits, line)
		}
	}

	return commits, nil
}

// GetRangeDiffCtx returns the combined diff for a range, excluding generated
// files like lock files. Extra exclude patterns (filenames or globs) are
// appended to the built-in exclusion list.
func GetRangeDiffCtx(
	ctx context.Context, repoPath, rangeRef string, extraExcludes ...string,
) (string, error) {
	return GetRangeDiffWithOptionsCtx(ctx, repoPath, rangeRef, DiffOptions{}, extraExcludes...)
}

// GetRangeDiffWithOptionsCtx returns the combined diff for a range with explicit diff options.
// By default, .gitattributes are read from the base of the range rather than the
// reviewed branch or working tree so a branch cannot hide its own changes with -diff.
func GetRangeDiffWithOptionsCtx(
	ctx context.Context, repoPath, rangeRef string, opts DiffOptions, extraExcludes ...string,
) (string, error) {
	args := []string{"diff", "--src-prefix=a/", "--dst-prefix=b/", rangeRef, "--"}
	args = append(args, ReviewPathspecArgs(extraExcludes...)...)
	attrSource := resolveAttrSource(ctx, repoPath, opts, func() string {
		return rangeAttrSource(ctx, repoPath, rangeRef)
	})

	out, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, args)
	if err != nil {
		return "", fmt.Errorf("git diff range: %w", err)
	}

	return string(out), nil
}

// ExcludeLocalKataPathspec omits local kata overrides from untracked files.
const ExcludeLocalKataPathspec = ":(exclude,glob)**/.kata.local.toml"

// GetDirtyFilesChanged returns changed file names for staged, unstaged, and
// untracked working-tree changes before review diff exclusions are applied.
func GetDirtyFilesChanged(repoPath string) ([]string, error) {
	return GetDirtyFilesChangedCtx(context.Background(), repoPath)
}

// GetDirtyFilesChangedCtx lists uncommitted paths, including untracked files.
func GetDirtyFilesChangedCtx(ctx context.Context, repoPath string) ([]string, error) {
	return statusFiles(ctx, repoPath, "-uall")
}

// HasReviewableDirtyChanges reports whether any change survives the review
// exclusions. Local kata overrides are excluded only while untracked.
func HasReviewableDirtyChanges(repoPath string, excludes ...string) (bool, error) {
	pathspec := ReviewPathspecArgs(excludes...)
	tracked, err := statusFiles(context.Background(), repoPath, "-uno", pathspec...)
	if err != nil || len(tracked) > 0 {
		return len(tracked) > 0, err
	}
	all, err := statusFiles(context.Background(), repoPath, "-uall", append(pathspec, ExcludeLocalKataPathspec)...)
	return len(all) > 0, err
}

// statusFiles lists the paths git status reports, including rename sources.
func statusFiles(ctx context.Context, repoPath, untracked string, pathspec ...string) ([]string, error) {
	args := []string{"status", "--porcelain=v1", "-z", "--ignore-submodules=none", untracked, "--"}
	cmd := newGitCmdContext(ctx, append(args, pathspec...)...)
	cmd.Dir = repoPath

	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git status: %w", err)
	}

	seen := make(map[string]struct{})
	entries := strings.Split(string(out), "\x00")
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if len(entry) < 4 {
			continue
		}
		seen[entry[3:]] = struct{}{}
		// In -z output, a rename or copy adds the original path as the next field.
		if strings.ContainsAny(entry[:2], "RC") && i+1 < len(entries) {
			i++
			seen[entries[i]] = struct{}{}
		}
	}

	files := make([]string, 0, len(seen))
	for file := range seen {
		if file != "" {
			files = append(files, file)
		}
	}
	slices.Sort(files)
	return files, nil
}

// SnapshotDirtyFiles records uncommitted paths without modifying the index.
func SnapshotDirtyFiles(ctx context.Context, repoPath string) (map[string]string, error) {
	root, err := GetRepoRootCtx(ctx, repoPath)
	if err != nil {
		return nil, err
	}
	paths, err := GetDirtyFilesChangedCtx(ctx, root)
	if err != nil || len(paths) == 0 {
		return nil, err
	}
	files := make(map[string]string, len(paths))
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		disk, err := diskFingerprint(ctx, filepath.Join(root, path))
		if err != nil {
			return nil, fmt.Errorf("snapshot %q: %w", path, err)
		}
		files[strings.TrimSuffix(path, "/")] = disk
	}
	return files, nil
}

// DirtyFilesUnchanged compares working copies, including paths that became
// clean when the agent staged content that already matched HEAD.
func DirtyFilesUnchanged(ctx context.Context, root string, before, after map[string]string) (bool, error) {
	for path, disk := range after {
		if before[path] != disk {
			return false, nil
		}
	}
	for path, old := range before {
		if _, dirty := after[path]; dirty {
			continue
		}
		disk, err := diskFingerprint(ctx, filepath.Join(root, path))
		if err != nil {
			return false, fmt.Errorf("snapshot %q: %w", path, err)
		}
		if disk != old {
			return false, nil
		}
	}
	return true, nil
}

func diskFingerprint(ctx context.Context, path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "missing", nil
	}
	if err != nil {
		return "", err
	}
	switch {
	case info.Mode().IsRegular():
		mode := info.Mode() & 0o100
		f, err := os.Open(path)
		if errors.Is(err, fs.ErrPermission) {
			return fmt.Sprintf("unreadable:%o", mode), nil
		}
		if err != nil {
			return "", err
		}
		defer f.Close()
		hash := sha256.New()
		if _, err := io.Copy(hash, f); err != nil {
			return "", err
		}
		return fmt.Sprintf("%o:%x", mode, hash.Sum(nil)), nil
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(path)
		return "link:" + target, err
	case info.IsDir():
		if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
			head, err := ResolveSHACtx(ctx, path, "HEAD")
			if err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				break
			}
			dirty, err := SnapshotDirtyFiles(ctx, path)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("%s:%q", head, dirty), nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	return info.Mode().Type().String(), nil
}

// EmptyTreeSHA is the empty tree in SHA-1 repositories.
const EmptyTreeSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// IsEmptyTree reports whether a stored range endpoint is Git's empty tree.
func IsEmptyTree(ref string) bool {
	return ref == EmptyTreeSHA || ref == "6ef19b41225c5369f1c104d45d8d85efa9b057b53b14b4b9b939dd74decc5321"
}

// EmptyTree returns the empty tree ID in the repository's object format.
func EmptyTree(ctx context.Context, repoPath string) (string, error) {
	out, err := gitOutput(newGitCmdContext(ctx, "-C", repoPath, "hash-object", "-t", "tree", "--stdin"))
	if err != nil {
		return "", fmt.Errorf("hash empty tree: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// GetDirtyDiff returns a diff of all uncommitted changes including
// untracked files. The diff includes both tracked file changes (via
// git diff HEAD) and untracked files formatted as new-file diff
// entries. Excludes generated files like lock files. Extra exclude
// patterns (filenames or globs) are appended to the built-in list.
func GetDirtyDiff(
	repoPath string, extraExcludes ...string,
) (string, error) {
	return GetDirtyDiffWithOptions(repoPath, DiffOptions{}, extraExcludes...)
}

// GetDirtyDiffWithOptions is GetDirtyDiff with explicit diff options.
// By default, .gitattributes are read from HEAD (or the empty tree on an
// unborn branch) so uncommitted .gitattributes edits cannot hide dirty changes.
func GetDirtyDiffWithOptions(
	repoPath string, opts DiffOptions, extraExcludes ...string,
) (string, error) {
	var result strings.Builder

	extra := FormatExcludeArgs(extraExcludes)

	// Build diff args with exclusions
	diffArgs := func(baseArgs ...string) []string {
		args := append(baseArgs, "--")
		args = append(args, ".")
		args = append(args, excludedPathPatterns...)
		args = append(args, extra...)
		return args
	}

	// 1. Get diff of tracked files (staged + unstaged)
	ctx := context.Background()
	headSHA, headErr := ResolveSHACtx(ctx, repoPath, "HEAD")
	hasHEAD := headErr == nil && headSHA != ""
	attrSource := resolveAttrSource(ctx, repoPath, opts, func() string {
		if hasHEAD {
			return headSHA
		}
		return ""
	})
	if attrSource != "" {
		// Stage working-tree edits into a disposable index + object directory
		// with normal .gitattributes first so clean filters (such as git-crypt,
		// including newly staged rules) and line-ending normalization run
		// before diffing --cached with attrSource. Diffing the working tree
		// directly with --attr-source would bypass clean filters and leak plaintext.
		stagedDiff, err := dirtyTrackedDiffViaTempIndex(ctx, repoPath, attrSource, hasHEAD, extra, diffArgs)
		if err != nil {
			return "", err
		}
		result.Write(stagedDiff)
	} else {
		out, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, diffArgs("diff", "HEAD"))
		if err != nil {
			// If HEAD doesn't exist (no commits yet), we need to combine:
			// - git diff --cached: Git defaults to the empty tree on an unborn branch
			// - git diff: shows unstaged changes (working tree vs index)
			// This covers the edge case where a file is staged but then removed from working tree

			// Get staged changes vs empty tree
			stagedOut, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, diffArgs("diff", "--cached"))
			if err != nil {
				return "", fmt.Errorf("git diff --cached: %w", err)
			}
			if len(stagedOut) > 0 {
				result.Write(stagedOut)
			}

			// Get unstaged changes (working tree vs index)
			unstagedOut, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, diffArgs("diff"))
			if err != nil {
				return "", fmt.Errorf("git diff: %w", err)
			}
			if len(unstagedOut) > 0 {
				result.Write(unstagedOut)
			}
		} else if len(out) > 0 {
			result.Write(out)
		}
	}

	// 2. Get list of untracked files, applying the same pathspec
	// excludes so filtering is consistent with the tracked diff.
	lsArgs := []string{"ls-files", "-z", "--others", "--exclude-standard", "--"}
	lsArgs = append(lsArgs, ".")
	lsArgs = append(lsArgs, excludedPathPatterns...)
	// Suppress a developer's UNTRACKED local kata override from dirty
	// reviews. A tracked .kata.local.toml is deliberately not excluded
	// anywhere (it steers kata binding resolution, so committing or
	// modifying it must stay visible to review).
	lsArgs = append(lsArgs, ExcludeLocalKataPathspec)
	lsArgs = append(lsArgs, extra...)
	cmd := newGitCmd(lsArgs...)
	cmd.Dir = repoPath

	untrackedOut, err := gitOutput(cmd)
	if err != nil {
		return "", fmt.Errorf("git ls-files: %w", err)
	}

	// 3. Let git write the "new file" entries for the untracked files.
	patch, err := untrackedDiff(ctx, repoPath, attrSource, string(untrackedOut))
	if err != nil {
		return "", err
	}
	result.Write(patch)

	return result.String(), nil
}

// inspectStagedIndex reports whether the index in stageEnv has any entries and
// lists any tracked submodule (gitlink, mode 160000) paths in it.
func inspectStagedIndex(ctx context.Context, repoPath string, stageEnv []string) (hasEntries bool, submodules []string, err error) {
	cmd := newGitCmdContext(ctx, "ls-files", "--stage", "-z")
	cmd.Dir = repoPath
	cmd.Env = append(cmd.Environ(), stageEnv...)
	out, err := gitOutput(cmd)
	if err != nil {
		return false, nil, fmt.Errorf("git ls-files --stage: %w", err)
	}
	seen := make(map[string]struct{})
	for entry := range strings.SplitSeq(string(out), "\x00") {
		if entry == "" {
			continue
		}
		hasEntries = true
		meta, p, ok := strings.Cut(entry, "\t")
		if ok && strings.HasPrefix(meta, "160000 ") && p != "" {
			if _, dup := seen[p]; !dup {
				seen[p] = struct{}{}
				submodules = append(submodules, p)
			}
		}
	}
	return hasEntries, submodules, nil
}

// dirtyTrackedDiffViaTempIndex stages tracked working-tree changes into a
// disposable index and temporary object directory using normal .gitattributes
// (preserving clean filters and EOL normalization), then diffs --cached using
// attrSource so -diff attributes cannot hide text changes. Tracked submodules
// are diffed directly with --ignore-submodules=none because clean filters do
// not apply to gitlinks and --cached cannot report dirty submodule worktrees.
func dirtyTrackedDiffViaTempIndex(
	ctx context.Context,
	repoPath, attrSource string,
	hasHEAD bool,
	extra []string,
	diffArgs func(baseArgs ...string) []string,
) ([]byte, error) {
	stageEnv, cleanup, err := tempStagingEnv(ctx, repoPath, true)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	hasEntries, submodules, err := inspectStagedIndex(ctx, repoPath, stageEnv)
	if err != nil {
		return nil, err
	}

	regularDiffArgs := func(baseArgs ...string) []string {
		args := diffArgs(baseArgs...)
		for _, sub := range submodules {
			args = append(args, ":(exclude,literal)"+sub)
		}
		return args
	}

	var buf bytes.Buffer
	if hasHEAD {
		if hasEntries {
			add := newGitCmdContext(ctx, regularDiffArgs("add", "-u", "--sparse")...)
			add.Dir = repoPath
			add.Env = append(add.Environ(), stageEnv...)
			if _, err := gitOutput(add); err != nil {
				return nil, fmt.Errorf("git add -u: %w", err)
			}
		}
		out, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, regularDiffArgs("diff", "--cached", "HEAD"), stageEnv...)
		if err != nil {
			return nil, fmt.Errorf("git diff --cached HEAD: %w", err)
		}
		buf.Write(out)
	} else if hasEntries {
		// Unborn HEAD: capture staged content vs empty tree first, then update
		// the temporary index from the working tree and diff against the staged
		// tree so staged-then-deleted files retain both diffs.
		emptyTree, err := EmptyTree(ctx, repoPath)
		if err != nil {
			return nil, err
		}
		wtCmd := newGitCmdContext(ctx, "write-tree")
		wtCmd.Dir = repoPath
		wtCmd.Env = append(wtCmd.Environ(), stageEnv...)
		wtOut, err := gitOutput(wtCmd)
		if err != nil {
			return nil, fmt.Errorf("git write-tree: %w", err)
		}
		stagedTree := strings.TrimSpace(string(wtOut))

		stagedOut, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, regularDiffArgs("diff", "--cached", emptyTree), stageEnv...)
		if err != nil {
			return nil, fmt.Errorf("git diff --cached: %w", err)
		}
		buf.Write(stagedOut)

		add := newGitCmdContext(ctx, regularDiffArgs("add", "-u", "--sparse")...)
		add.Dir = repoPath
		add.Env = append(add.Environ(), stageEnv...)
		if _, err := gitOutput(add); err != nil {
			return nil, fmt.Errorf("git add -u: %w", err)
		}
		unstagedOut, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, regularDiffArgs("diff", "--cached", stagedTree), stageEnv...)
		if err != nil {
			return nil, fmt.Errorf("git diff: %w", err)
		}
		buf.Write(unstagedOut)
	}

	if len(submodules) > 0 {
		subArgs := func(baseArgs ...string) []string {
			args := append(baseArgs, "--")
			for _, sub := range submodules {
				args = append(args, ":(literal)"+sub)
			}
			args = append(args, excludedPathPatterns...)
			args = append(args, extra...)
			return args
		}
		if hasHEAD {
			subOut, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, subArgs("diff", "HEAD"))
			if err != nil {
				return nil, fmt.Errorf("git diff submodules: %w", err)
			}
			buf.Write(subOut)
		} else {
			subStaged, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, subArgs("diff", "--cached"))
			if err != nil {
				return nil, fmt.Errorf("git diff --cached submodules: %w", err)
			}
			buf.Write(subStaged)
			subUnstaged, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, subArgs("diff"))
			if err != nil {
				return nil, fmt.Errorf("git diff submodules: %w", err)
			}
			buf.Write(subUnstaged)
		}
	}

	return buf.Bytes(), nil
}

// tempStagingEnv creates a temporary index and temporary object directory
// backed by the repository's real object store via GIT_ALTERNATE_OBJECT_DIRECTORIES
// so staging never writes to the user's index or .git/objects.
func tempStagingEnv(ctx context.Context, repoPath string, copyRealIndex bool) ([]string, func(), error) {
	resolveGitPath := func(name string) (string, error) {
		cmd := newGitCmdContext(ctx, "rev-parse", "--git-path", name)
		cmd.Dir = repoPath
		out, err := gitOutput(cmd)
		if err != nil {
			return "", fmt.Errorf("git rev-parse --git-path %s: %w", name, err)
		}
		p := strings.TrimSpace(string(out))
		if !filepath.IsAbs(p) {
			p = filepath.Join(repoPath, p)
		}
		return filepath.Clean(p), nil
	}

	realObjects, err := resolveGitPath("objects")
	if err != nil {
		return nil, nil, err
	}
	dir, err := os.MkdirTemp("", "roborev-stage-")
	if err != nil {
		return nil, nil, fmt.Errorf("create temp staging dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(dir) }

	tmpObjects := filepath.Join(dir, "objects")
	if err := os.MkdirAll(tmpObjects, 0o700); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("create temp object dir: %w", err)
	}
	tmpIndex := filepath.Join(dir, "index")
	if copyRealIndex {
		realIndex, err := resolveGitPath("index")
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		if data, readErr := os.ReadFile(realIndex); readErr == nil {
			if writeErr := os.WriteFile(tmpIndex, data, 0o600); writeErr != nil {
				cleanup()
				return nil, nil, fmt.Errorf("copy temp index: %w", writeErr)
			}
		} else if !errors.Is(readErr, fs.ErrNotExist) {
			cleanup()
			return nil, nil, fmt.Errorf("read git index: %w", readErr)
		}
	}

	env := []string{
		"GIT_INDEX_FILE=" + tmpIndex,
		"GIT_OBJECT_DIRECTORY=" + tmpObjects,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + realObjects,
	}
	return env, cleanup, nil
}

// untrackedDiff returns new-file patches for the NUL-separated paths that
// ls-files reported. When attrSource is non-empty, files are staged into a
// disposable index + object directory with normal .gitattributes first so clean
// filters (such as git-crypt) run before diffing --cached against the empty
// tree with attrSource.
func untrackedDiff(ctx context.Context, repoPath, attrSource, list string) ([]byte, error) {
	var paths strings.Builder
	for file := range strings.SplitSeq(list, "\x00") {
		// A trailing slash marks a nested repository.
		if file == "" || strings.HasSuffix(file, "/") {
			continue
		}
		// One unreadable file would fail the whole diff.
		readable, err := isReadable(filepath.Join(repoPath, file))
		if err != nil {
			return nil, fmt.Errorf("read untracked file %q: %w", file, err)
		}
		if readable {
			paths.WriteString(file)
			paths.WriteByte(0)
		}
	}
	if paths.Len() == 0 {
		return nil, nil
	}

	if attrSource != "" {
		stageEnv, cleanup, err := tempStagingEnv(ctx, repoPath, false)
		if err != nil {
			return nil, err
		}
		defer cleanup()

		add := newGitCmdContext(ctx, "--literal-pathspecs", "add", "--sparse",
			"--pathspec-from-file=-", "--pathspec-file-nul")
		add.Dir = repoPath
		add.Env = append(add.Environ(), stageEnv...)
		add.Stdin = strings.NewReader(paths.String())
		if _, err := gitOutput(add); err != nil {
			return nil, fmt.Errorf("git add untracked files: %w", err)
		}

		emptyTree, err := EmptyTree(ctx, repoPath)
		if err != nil {
			return nil, err
		}
		patch, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, []string{"diff", "--cached", emptyTree}, stageEnv...)
		if err != nil {
			return nil, fmt.Errorf("git diff --cached untracked files: %w", err)
		}
		return patch, nil
	}

	indexEnv, removeIndex, err := tempIndex()
	if err != nil {
		return nil, fmt.Errorf("create temporary index: %w", err)
	}
	defer removeIndex()

	// --sparse admits paths outside a sparse checkout, and the literal
	// pathspecs keep names such as ":(glob)x" from being read as patterns.
	add := newGitCmdContext(ctx, "--literal-pathspecs", "add", "--intent-to-add", "--sparse",
		"--pathspec-from-file=-", "--pathspec-file-nul")
	add.Dir = repoPath
	add.Env = append(add.Environ(), indexEnv)
	add.Stdin = strings.NewReader(paths.String())
	if _, err := gitOutput(add); err != nil {
		return nil, fmt.Errorf("git add --intent-to-add: %w", err)
	}

	patch, err := reviewDiffOutputWithAttrSource(ctx, repoPath, attrSource, []string{"diff"}, indexEnv)
	if err != nil {
		return nil, fmt.Errorf("git diff untracked files: %w", err)
	}
	return patch, nil
}

// isReadable reports whether git can read an untracked path. Only regular
// files are opened: opening another type, such as a FIFO, could block.
func isReadable(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err == nil && info.Mode().IsRegular() {
		var f *os.File
		if f, err = os.Open(path); err == nil {
			err = f.Close()
		}
	}
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// tempIndex returns a GIT_INDEX_FILE entry naming a new, empty index, and the
// function that removes it.
func tempIndex() (env string, remove func(), err error) {
	dir, err := os.MkdirTemp("", "roborev-index-")
	if err != nil {
		return "", nil, err
	}
	return "GIT_INDEX_FILE=" + filepath.Join(dir, "index"), func() { _ = os.RemoveAll(dir) }, nil
}

// excludedPathPatterns contains pathspec patterns for generated or mechanical
// files that add noise to code reviews. Prompt construction summarizes omitted
// dependency metadata separately so reviewers can still verify manifest/lockfile
// consistency without inlining large lockfile bodies.
// Uses :(exclude,glob)**/ form so patterns match at any directory depth.
// Directory patterns use :(exclude) without glob since git recognizes them as trees.
var excludedPathPatterns = []string{
	// JavaScript / Node
	":(exclude,glob)**/package-lock.json",
	":(exclude,glob)**/yarn.lock",
	":(exclude,glob)**/pnpm-lock.yaml",
	":(exclude,glob)**/bun.lockb",
	":(exclude,glob)**/bun.lock",
	// Python
	":(exclude,glob)**/uv.lock",
	":(exclude,glob)**/poetry.lock",
	":(exclude,glob)**/Pipfile.lock",
	":(exclude,glob)**/pdm.lock",
	// Go
	":(exclude,glob)**/go.sum",
	// Rust
	":(exclude,glob)**/Cargo.lock",
	":(exclude,glob)**/cargo.lock", // lowercase for case-insensitive filesystems
	// Ruby
	":(exclude,glob)**/Gemfile.lock",
	// PHP
	":(exclude,glob)**/composer.lock",
	// .NET
	":(exclude,glob)**/packages.lock.json",
	// Dart / Flutter
	":(exclude,glob)**/pubspec.lock",
	// Elixir
	":(exclude,glob)**/mix.lock",
	// Swift
	":(exclude,glob)**/Package.resolved",
	// iOS / macOS
	":(exclude,glob)**/Podfile.lock",
	// Nix
	":(exclude,glob)**/flake.lock",
	":(exclude,glob)**/.beads/**",
	":(exclude,glob)**/.gocache/**",
	":(exclude,glob)**/.cache/**",
}

// FormatExcludeArgs converts user-provided exclude patterns (filenames,
// directory names, or globs) into git pathspec arguments suitable for
// appending after "--". Plain names without path separators get both
// **/name (file match) and **/name/** (directory subtree) so they work
// whether the name is a file or directory. A trailing slash means
// directory only, so it gets the subtree form plus name/, which never
// matches a file. A pattern matching a parent folder (vendor/, v*/)
// also excludes submodules inside it. A pattern naming the submodule
// itself must be its literal path from the repo root (vendor/dep/), not
// a wildcard or bare folder name. Leading-slash patterns (/vendor) are
// root-anchored — no **/ prefix. Patterns containing "/" are not
// prefixed with **/.
func FormatExcludeArgs(patterns []string) []string {
	if len(patterns) == 0 {
		return nil
	}
	args := make([]string, 0, len(patterns))
	for _, raw := range patterns {
		p := strings.TrimSpace(raw)
		dirOnly := strings.HasSuffix(p, "/")
		p = strings.TrimRight(p, "/")

		// Leading slash = root-anchored. Strip the slash for
		// pathspec but don't add **/ prefix.
		rooted := strings.HasPrefix(p, "/")
		p = strings.TrimLeft(p, "/")
		if p == "" {
			continue
		}

		path := p
		if !rooted && !strings.Contains(p, "/") {
			p = "**/" + p
		}
		if dirOnly {
			// A submodule is a single entry, so p/** can't match it.
			args = append(args, ":(exclude,glob)"+path+"/")
		} else {
			args = append(args, ":(exclude,glob)"+p)
		}
		args = append(args, ":(exclude,glob)"+p+"/**")
	}
	return args
}

// ReviewPathspecArgs returns the git pathspec arguments roborev uses for review
// diffs: the repo root plus built-in and configured exclusions.
func ReviewPathspecArgs(extraExcludes ...string) []string {
	args := []string{"."}
	args = append(args, excludedPathPatterns...)
	args = append(args, FormatExcludeArgs(extraExcludes)...)
	return args
}

// DiffPathsCtx returns the distinct repository paths a committed review
// subject changes. Renames are disabled so a rename contributes both paths.
func DiffPathsCtx(ctx context.Context, repoPath, gitRef string, pathspec []string) ([]string, error) {
	var args []string
	if IsRange(gitRef) {
		args = []string{"diff", "--ignore-submodules=none", gitRef, "--name-only", "--no-renames", "-z", "--"}
	} else {
		args = []string{"show", "--ignore-submodules=none", "--root", gitRef, "--format=", "--name-only", "--no-renames", "-z", "--"}
	}
	args = append(args, pathspec...)
	cmd := newGitCmdContext(ctx, args...)
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git diff paths: %w", err)
	}

	seen := make(map[string]struct{})
	for path := range strings.SplitSeq(string(out), "\x00") {
		if path != "" {
			seen[path] = struct{}{}
		}
	}
	paths := make([]string, 0, len(seen))
	for path := range seen {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return paths, nil
}

// BinaryChange is a regular file that Git treats as binary in a committed
// review subject. OID names the committed blob; it is empty for deletions.
type BinaryChange struct {
	Path   string
	Status string // "added", "modified", or "deleted"
	OID    string
}

// ChangedBinaryFiles lists the binary files a commit or range changes, using
// the same refs and pathspec as the review diff. Symlinks and submodules are
// not files and are skipped. A single merge commit is compared with its first
// parent, including changes introduced by conflict resolution.
func ChangedBinaryFiles(ctx context.Context, repoPath, gitRef string, extraExcludes ...string) ([]BinaryChange, error) {
	flags := []string{"--ignore-submodules=none", "--raw", "--numstat", "--no-renames", "--no-abbrev", "-z", "--"}
	var args []string
	var attrSource string
	if IsRange(gitRef) {
		args = append([]string{"diff", gitRef}, flags...)
		attrSource = resolveAttrSource(ctx, repoPath, DiffOptions{}, func() string {
			return rangeAttrSource(ctx, repoPath, gitRef)
		})
	} else {
		// A merge commit is compared with its first parent: the changes the
		// merge brought in, including binary conflict resolutions.
		args = append([]string{"show", "--root", gitRef, "--format=", "--diff-merges=first-parent"}, flags...)
		attrSource = resolveAttrSource(ctx, repoPath, DiffOptions{}, func() string {
			base, err := CommitBaseCtx(ctx, repoPath, gitRef)
			if err != nil {
				return ""
			}
			return base
		})
	}
	args = append(args, ReviewPathspecArgs(extraExcludes...)...)
	if attrSource != "" {
		args = append([]string{"--attr-source=" + attrSource}, args...)
	}
	cmd := newGitCmdContext(ctx, args...)
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git diff binary files: %w", err)
	}

	// Raw records (":<modes> <oids> <status>", path) precede numstat records
	// ("<added>\t<deleted>\t<path>"). Numstat reports binary files as "-\t-".
	raw := make(map[string]BinaryChange)
	var binary []string
	tokens := strings.Split(string(out), "\x00")
	for i := 0; i < len(tokens); i++ {
		token := tokens[i]
		if header, ok := strings.CutPrefix(token, ":"); ok {
			i++
			fields := strings.Fields(header)
			if len(fields) != 5 || i >= len(tokens) {
				continue
			}
			oldMode, newMode, newOID, status := fields[0], fields[1], fields[3], fields[4]
			change := BinaryChange{Path: tokens[i], Status: "modified", OID: newOID}
			mode := newMode
			switch status {
			case "A":
				change.Status = "added"
			case "D":
				change.Status, change.OID, mode = "deleted", "", oldMode
			}
			if mode == "100644" || mode == "100755" {
				raw[change.Path] = change
			}
			continue
		}
		if path, ok := strings.CutPrefix(token, "-\t-\t"); ok {
			binary = append(binary, path)
		}
	}
	var changes []BinaryChange
	for _, path := range binary {
		if change, ok := raw[path]; ok {
			changes = append(changes, change)
		}
	}
	return changes, nil
}

// ReadBlob returns the contents of a blob object.
func ReadBlob(ctx context.Context, repoPath, oid string) ([]byte, error) {
	cmd := newGitCmdContext(ctx, "cat-file", "blob", oid)
	cmd.Dir = repoPath
	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git cat-file blob %s: %w", oid, err)
	}
	return out, nil
}

// runReviewDiff runs a review diff command and, when git exits with code 128,
// retries it once with --no-textconv after the subcommand. A failing textconv
// driver, such as Git for Windows' PDF converter on a file it does not
// recognize, makes git exit 128; without conversion git reports the file as
// binary instead. Working converters never trigger the retry.
func runReviewDiff(args []string, run func(args []string) error) error {
	args = slices.Concat(args[:1], []string{"--no-color"}, args[1:])
	err := run(args)
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 128 {
		err = run(slices.Concat(args[:1], []string{"--no-textconv"}, args[1:]))
	}
	return err
}

func reviewDiffOutputWithAttrSource(ctx context.Context, repoPath, attrSource string, args []string, env ...string) (out []byte, err error) {
	args = slices.Concat(args[:1], []string{"--no-ext-diff", "--no-color", "--ignore-submodules=none", "--src-prefix=a/", "--dst-prefix=b/"}, args[1:])
	err = runReviewDiff(args, func(args []string) error {
		fullArgs := args
		if attrSource != "" {
			fullArgs = append([]string{"--attr-source=" + attrSource}, args...)
		}
		cmd := newGitCmdContext(ctx, fullArgs...)
		cmd.Dir = repoPath
		if len(env) > 0 {
			cmd.Env = append(cmd.Environ(), env...)
		}
		out, err = gitOutput(cmd)
		return err
	})
	return out, err
}

// GetRangeFilesChangedCtx returns changed paths present at the end of the range.
func GetRangeFilesChangedCtx(
	ctx context.Context, repoPath, rangeRef string,
) ([]string, error) {
	cmd := newGitCmdContext(ctx, "diff", "--ignore-submodules=none", "--name-only", "-z", "--diff-filter=d", rangeRef, "--")
	cmd.Dir = repoPath

	out, err := gitOutput(cmd)
	if err != nil {
		return nil, fmt.Errorf("git diff --name-only: %w", err)
	}

	if len(out) == 0 {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
}

// GetRangeStartCtx returns the start commit (first parent before range) for
// context lookup.
func GetRangeStartCtx(ctx context.Context, repoPath, rangeRef string) (string, error) {
	start, _, ok := ParseRange(rangeRef)
	if !ok {
		return "", fmt.Errorf("invalid range: %s", rangeRef)
	}

	// Resolve the start ref
	return ResolveSHACtx(ctx, repoPath, start)
}

// IsApplyingPatches distinguishes git am from git rebase --apply.
func IsApplyingPatches(repoPath string) bool {
	dir, err := ResolveGitDir(repoPath)
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, "rebase-apply", "applying"))
	return err == nil
}

// agentWorktreeMarker is a file in the Git directory of a temporary worktree
// that roborev made for an agent. Git removes it together with the worktree.
const agentWorktreeMarker = "roborev-agent-worktree"

// MarkAgentWorktree records that worktreePath is a temporary agent worktree,
// whose commits reach the user only as a patch.
func MarkAgentWorktree(worktreePath string) error {
	dir, err := ResolveGitDir(worktreePath)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, agentWorktreeMarker), nil, 0o600)
}

// IsAgentWorktree reports whether repoPath was marked by MarkAgentWorktree.
func IsAgentWorktree(repoPath string) bool {
	dir, err := ResolveGitDir(repoPath)
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, agentWorktreeMarker))
	return err == nil
}

// IsRebaseInProgress returns true if a rebase operation is in progress
func IsRebaseInProgress(repoPath string) bool {
	cmd := newGitCmd("rev-parse", "--git-dir")
	cmd.Dir = repoPath

	out, err := cmd.Output()
	if err != nil {
		return false
	}

	gitDir := strings.TrimSpace(string(out))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoPath, gitDir)
	}

	// Check for rebase-merge (interactive rebase) or rebase-apply (git am, regular rebase)
	for _, dir := range []string{"rebase-merge", "rebase-apply"} {
		if info, err := os.Stat(filepath.Join(gitDir, dir)); err == nil && info.IsDir() {
			return true
		}
	}

	return false
}

// GetBranchName returns a human-readable branch reference for a commit.
// Returns something like "main", "feature/foo", or "main~3" depending on
// where the commit is relative to branch heads. Returns empty string on error
// or timeout (2 second limit to avoid blocking UI).
func GetBranchName(repoPath, sha string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	return GetBranchNameCtx(ctx, repoPath, sha)
}

// GetBranchNameCtx returns a human-readable branch reference for a commit.
// It uses the supplied context and returns an empty string on error.
func GetBranchNameCtx(ctx context.Context, repoPath, sha string) string {
	cmd := newGitCmdContext(ctx, "name-rev", "--name-only", "--refs=refs/heads/*", sha)
	cmd.Dir = repoPath

	out, err := cmd.Output()
	if err != nil {
		return ""
	}

	name := strings.TrimSpace(string(out))
	// name-rev returns "undefined" if commit isn't reachable from any branch
	if name == "" || name == "undefined" {
		return ""
	}

	// Strip ~N or ^N suffix (e.g., "main~12" -> "main")
	// These indicate the commit is N commits behind the branch tip
	if idx := strings.IndexAny(name, "~^"); idx != -1 {
		name = name[:idx]
	}

	return name
}

// WorktreePathForBranch returns the worktree directory where branch is checked out.
// If the branch is checked out in any worktree (including the main repo), returns
// that path and true. If the branch is not checked out anywhere, returns repoPath
// and false. Returns a non-nil error if the git command fails.
// An empty branch always returns repoPath, true, nil.
func WorktreePathForBranch(repoPath, branch string) (string, bool, error) {
	if branch == "" {
		return repoPath, true, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := newGitCmdContext(ctx, "-C", repoPath, "worktree", "list", "--porcelain")
	out, err := gitOutput(cmd)
	if err != nil {
		return "", false, fmt.Errorf("git worktree list: %w", err)
	}

	// Parse porcelain output. Each worktree block is separated by blank lines.
	// Format:
	//   worktree /path/to/dir
	//   HEAD <sha>
	//   branch refs/heads/<name>
	//   [prunable ...]
	//   <blank line>
	//
	// We collect path+branch pairs, then verify the path exists before
	// returning it. This avoids returning stale/prunable worktree paths.
	type wtEntry struct {
		path, branch string
	}
	var entries []wtEntry
	var currentPath, currentBranch string
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			currentPath = path
			currentBranch = ""
		} else if ref, ok := strings.CutPrefix(line, "branch "); ok {
			currentBranch = strings.TrimPrefix(ref, "refs/heads/")
		} else if line == "" && currentPath != "" {
			if currentBranch != "" {
				entries = append(entries, wtEntry{currentPath, currentBranch})
			}
			currentPath = ""
			currentBranch = ""
		}
	}
	// Handle last block if output doesn't end with a blank line.
	if currentPath != "" && currentBranch != "" {
		entries = append(entries, wtEntry{currentPath, currentBranch})
	}

	for _, e := range entries {
		if e.branch == branch {
			if _, err := os.Stat(e.path); err == nil {
				return e.path, true, nil
			}
			// Path doesn't exist (stale/prunable worktree) — skip it.
		}
	}
	return repoPath, false, nil
}

// EffectiveHooksPath returns where Git runs hooks in this checkout,
// including global and system configuration.
func EffectiveHooksPath(ctx context.Context, root string) (string, error) {
	path, err := queryHooksPath(ctx, root)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	return path, nil
}

func queryHooksPath(ctx context.Context, repoPath string) (string, error) {
	cmd := newGitCmdContext(ctx, "rev-parse", "--git-path", "hooks")
	cmd.Dir = repoPath

	out, err := gitOutput(cmd)
	if err != nil {
		return "", fmt.Errorf(
			"git rev-parse --git-path hooks: %w", err,
		)
	}

	return normalizeMSYSPath(string(out)), nil
}

// GetHooksPath returns the path to the hooks directory,
// respecting core.hooksPath. Relative paths are resolved
// against the main repository root (not the worktree root)
// so that linked worktrees share the same hooks directory.
func GetHooksPath(repoPath string) (string, error) {
	hooksPath, err := queryHooksPath(context.Background(), repoPath)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(hooksPath) {
		// Resolve against the main repo root so linked
		// worktrees get the same hooks directory.
		root, err := GetMainRepoRoot(repoPath)
		if err != nil {
			return "", fmt.Errorf(
				"resolve main repo root for hooks path: %w",
				err,
			)
		}
		hooksPath = filepath.Join(root, hooksPath)
	}

	return hooksPath, nil
}

// commitHookNames lists the hook scripts that can reject a commit.
var commitHookNames = []string{
	"pre-commit",
	"prepare-commit-msg",
	"commit-msg",
}

// hasCommitHooks returns true if the repo has at least one
// executable commit-related hook installed.
func hasCommitHooks(repoPath string) bool {
	hooksDir, err := GetHooksPath(repoPath)
	if err != nil {
		return false
	}
	for _, name := range commitHookNames {
		p := filepath.Join(hooksDir, name)
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if info.IsDir() {
			continue
		}
		// On Unix, check the execute bit. On Windows every
		// regular file is considered executable.
		if runtime.GOOS == "windows" || info.Mode()&0o111 != 0 {
			return true
		}
	}
	return false
}

// isHookCausingFailure checks whether a commit failure was caused
// by a hook (pre-commit, commit-msg, etc.). It combines two checks:
//  1. At least one commit hook must be installed — if there are no
//     hooks, the failure is definitionally non-hook (e.g., GPG
//     signing, object-write errors).
//  2. A hookless dry-run (`git commit --dry-run --no-verify`) must
//     succeed, confirming the commit is otherwise viable.
//
// Both conditions must hold to classify the failure as hook-caused.
func isHookCausingFailure(ctx context.Context, repoPath string) bool {
	if !hasCommitHooks(repoPath) {
		return false
	}
	cmd := newGitCommitCmd(ctx, repoPath, "commit", "--dry-run", "--no-verify", "-m", "probe")
	return cmd.Run() == nil
}

// GetDefaultBranch detects the default branch (from origin/HEAD, or main/master locally)
func GetDefaultBranch(repoPath string) (string, error) {
	// Prefer origin/HEAD as the authoritative source for the default branch
	cmd := newGitCmd("symbolic-ref", "refs/remotes/origin/HEAD")
	cmd.Dir = repoPath
	out, err := cmd.Output()
	if err == nil {
		// Returns refs/remotes/origin/main -> extract "main"
		ref := strings.TrimSpace(string(out))
		branchName := strings.TrimPrefix(ref, "refs/remotes/origin/")
		if branchName != "" {
			// Verify the remote-tracking ref exists before using it
			checkCmd := newGitCmd("rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branchName)
			checkCmd.Dir = repoPath
			if checkCmd.Run() == nil {
				return "origin/" + branchName, nil
			}
			// Remote-tracking ref doesn't exist, fall back to local branch
			checkCmd = newGitCmd("rev-parse", "--verify", "--quiet", branchName)
			checkCmd.Dir = repoPath
			if checkCmd.Run() == nil {
				return branchName, nil
			}
		}
	}

	// Fall back to common local branch names (for repos without origin)
	for _, branch := range []string{"main", "master"} {
		cmd := newGitCmd("rev-parse", "--verify", "--quiet", branch)
		cmd.Dir = repoPath
		if err := cmd.Run(); err == nil {
			return branch, nil
		}
	}

	return "", fmt.Errorf("could not detect default branch (tried origin/HEAD, main, master)")
}

// UpstreamMissingError reports that a branch's @{upstream} is configured but
// the referenced ref does not resolve locally (e.g., the remote-tracking ref
// has not been fetched or was deleted). Callers selecting a base must not
// fall back to another branch when this upstream could be trunk: the fallback
// could select the wrong commit range in fork workflows.
type UpstreamMissingError struct {
	Ref      string // The branch whose upstream was resolved (e.g., "HEAD" or "feature").
	Upstream string // The configured upstream name (e.g., "upstream/main").
}

func (e *UpstreamMissingError) Error() string {
	return fmt.Sprintf("upstream %q for %s does not resolve locally (try 'git fetch')", e.Upstream, e.Ref)
}

// GetUpstream returns the upstream tracking branch for a ref (e.g., "upstream/main").
// Returns ("", nil) when no @{upstream} is configured, so callers can fall back
// to a default base. Returns ("", *UpstreamMissingError) when @{upstream} is
// configured but the referenced ref does not resolve locally. Callers choosing
// a base should only fall back if the configured upstream cannot be trunk.
// Passing an empty ref is equivalent to HEAD.
func GetUpstream(repoPath, ref string) (string, error) {
	if ref == "" {
		ref = "HEAD"
	}
	revisionRef := strings.TrimPrefix(ref, "refs/heads/")
	cmd := newGitCmd(
		"rev-parse", "--abbrev-ref", "--symbolic-full-name",
		revisionRef+"@{upstream}",
	)
	cmd.Dir = repoPath

	out, err := gitOutput(cmd)
	if err != nil {
		// Exit code 128 covers both "no upstream configured" and "upstream
		// configured but ref not resolvable" (git varies between versions).
		// Distinguish by re-reading branch.<name>.remote/merge.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
			if cfg, ok := readUpstreamConfig(repoPath, ref); ok {
				return "", &UpstreamMissingError{Ref: ref, Upstream: cfg.short}
			}
			return "", nil
		}
		return "", fmt.Errorf("git rev-parse @{upstream}: %w", err)
	}

	upstream := strings.TrimSpace(string(out))
	if upstream == "" {
		return "", nil
	}
	// Verify the exact namespace the tracking config points to so a lookalike
	// ref with the same short name (local branch, tag) can't shadow a missing
	// remote-tracking ref. Fall back to an unqualified check if the config
	// can't be read — e.g., for detached HEAD callers.
	if cfg, ok := readUpstreamConfig(repoPath, ref); ok {
		if !refExists(repoPath, cfg.qualified) {
			return "", &UpstreamMissingError{Ref: ref, Upstream: upstream}
		}
	} else if !refExists(repoPath, upstream) {
		return "", &UpstreamMissingError{Ref: ref, Upstream: upstream}
	}
	return upstream, nil
}

// upstreamConfig captures the resolved short name and fully-qualified ref
// implied by branch.<name>.remote and branch.<name>.merge.
type upstreamConfig struct {
	short       string // e.g. "upstream/main" or "main" for local tracking
	qualified   string // e.g. "refs/remotes/upstream/main" or "refs/heads/main"
	mergeBranch string // configured branch name without refs/heads/, if present
}

// readUpstreamConfig returns the upstream configuration for a ref. Returns
// (cfg, true) when branch.<name>.remote and branch.<name>.merge are set,
// indicating @{upstream} is configured even if rev-parse cannot resolve the
// ref. Returns (zero, false) otherwise.
func readUpstreamConfig(repoPath, ref string) (upstreamConfig, bool) {
	branch := branchNameForConfig(repoPath, ref)
	if branch == "" {
		return upstreamConfig{}, false
	}
	remote := readGitConfig(repoPath, "branch."+branch+".remote")
	merge := readGitConfig(repoPath, "branch."+branch+".merge")
	if remote == "" || merge == "" {
		return upstreamConfig{}, false
	}
	mergeBranch := strings.TrimPrefix(merge, "refs/heads/")
	if remote == "." {
		// Local-branch tracking writes the target verbatim.
		return upstreamConfig{
			short:       mergeBranch,
			qualified:   "refs/heads/" + mergeBranch,
			mergeBranch: mergeBranch,
		}, true
	}
	if remoteValueIsURL(repoPath, remote) {
		return upstreamConfig{}, false
	}
	return upstreamConfig{
		short:       remote + "/" + mergeBranch,
		qualified:   "refs/remotes/" + remote + "/" + mergeBranch,
		mergeBranch: mergeBranch,
	}, true
}

// GetBranchBase returns the base ref derived from ref's branch.<name>.base
// config. Bare names (e.g. "main") are resolved to the remote-tracking ref
// (e.g. "origin/main") that the local branch tracks when local <name> exists
// and is an ancestor of the remote-tracking ref — i.e., local <name> is just
// a stale snapshot of the trunk. Without this, merge-base(local-main, HEAD)
// walks back to the stale pointer and the resulting range pulls in commits
// already merged into the remote trunk after a rebase-onto-origin/main.
// Qualified refs (containing '/') are returned as-is so users can pin to
// e.g. "upstream/main". Passing an empty ref is equivalent to HEAD.
func GetBranchBase(repoPath, ref string) string {
	branch := branchNameForConfig(repoPath, ref)
	if branch == "" {
		return ""
	}
	raw := readGitConfig(repoPath, "branch."+branch+".base")
	return resolveConfiguredBase(repoPath, raw)
}

// resolveConfiguredBase translates a configured base name to the remote-
// tracking ref it should map to, or returns configValue unchanged when no
// translation applies. Values that already name a remote-tracking ref
// unambiguously are passed through; local branch names (including slash-
// containing names like "release/1.2") are subject to stale-ancestor
// translation; divergent local branches are also passed through.
func resolveConfiguredBase(repoPath, configValue string) string {
	if configValue == "" {
		return configValue
	}
	if isQualifiedRemoteRef(repoPath, configValue) {
		return configValue
	}
	remoteTracking := preferredRemoteTracking(repoPath, configValue)
	if remoteTracking == "" {
		return configValue
	}
	if !refExists(repoPath, "refs/heads/"+configValue) {
		return remoteTracking
	}
	isAncestor, err := IsAncestor(repoPath, "refs/heads/"+configValue, "refs/remotes/"+remoteTracking)
	if err != nil || !isAncestor {
		return configValue
	}
	return remoteTracking
}

// isQualifiedRemoteRef reports whether value names a remote-tracking ref
// that is not shadowed by a same-named local branch. Defers to the local
// branch when both exist so stale-ancestor translation still applies, and
// so the resolved base matches git's normal ref lookup precedence
// (refs/heads beats refs/remotes).
func isQualifiedRemoteRef(repoPath, value string) bool {
	if !strings.Contains(value, "/") {
		return false
	}
	if !refExists(repoPath, "refs/remotes/"+value) {
		return false
	}
	if refExists(repoPath, "refs/heads/"+value) {
		return false
	}
	return true
}

// preferredRemoteTracking returns the remote-tracking ref short name for a
// branch name, preferring the branch's configured @{upstream} so fork
// workflows (local main → upstream/main) translate correctly, and falling
// back to origin/<name> only when no upstream is configured. Returns ""
// when no remote-tracking counterpart resolves locally; in particular:
//   - An explicitly configured upstream that does not resolve is NOT
//     silently substituted with origin/<name> — that would override the
//     user's choice of remote in fork workflows.
//   - For slash-containing names, the origin/<name> fallback only applies
//     when a local branch by that name exists. Otherwise a remote-
//     qualified value like "upstream/main" whose configured remote-
//     tracking ref isn't fetched would collapse to "origin/upstream/main",
//     silently switching to a different remote.
func preferredRemoteTracking(repoPath, name string) string {
	if cfg, ok := readUpstreamConfig(repoPath, name); ok {
		if strings.HasPrefix(cfg.qualified, "refs/remotes/") &&
			refExists(repoPath, cfg.qualified) {
			return cfg.short
		}
		return ""
	}
	if !refExists(repoPath, "refs/remotes/origin/"+name) {
		return ""
	}
	if strings.Contains(name, "/") && !refExists(repoPath, "refs/heads/"+name) {
		return ""
	}
	return "origin/" + name
}

func branchNameForConfig(repoPath, ref string) string {
	branch := ref
	if branch == "HEAD" || branch == "" {
		branch = GetCurrentBranch(repoPath)
		if branch == "" {
			return ""
		}
	} else {
		// Accept fully-qualified local branch refs (e.g., "refs/heads/feature")
		// so callers who pass a ResolveSHA-style ref still resolve to the
		// correct branch.<name>.* config keys.
		branch = strings.TrimPrefix(branch, "refs/heads/")
	}
	return branch
}

func remoteValueIsURL(repoPath, remote string) bool {
	if remoteNameExists(repoPath, remote) {
		return false
	}
	return strings.Contains(remote, "://") ||
		strings.Contains(remote, ":") ||
		strings.HasPrefix(remote, "/") ||
		strings.HasPrefix(remote, "./") ||
		strings.HasPrefix(remote, "../") ||
		strings.HasPrefix(remote, "~")
}

func remoteNameExists(repoPath, remote string) bool {
	remotes, err := listRemotes(repoPath)
	if err != nil {
		return false
	}
	return slices.Contains(remotes, remote)
}

// readGitConfig returns the value of a git config key, or "" if missing.
func readGitConfig(repoPath, key string) string {
	cmd := newGitCmd("config", "--get", key)
	cmd.Dir = repoPath
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// BranchMergeBase returns the merge base of tip and the branch that base names.
func BranchMergeBase(ctx context.Context, root, base, tip string) (string, error) {
	_, sha, err := ResolveBranchTarget(ctx, root, base)
	if err != nil {
		return "", err
	}
	return GetMergeBase(root, sha, tip)
}

// GetMergeBase returns the merge-base (common ancestor) between two refs
func GetMergeBase(repoPath, ref1, ref2 string) (string, error) {
	return GetMergeBaseCtx(context.Background(), repoPath, ref1, ref2)
}

// GetMergeBaseCtx is GetMergeBase with a cancellable context.
func GetMergeBaseCtx(ctx context.Context, repoPath, ref1, ref2 string) (string, error) {
	cmd := newGitCmdContext(ctx, "merge-base", ref1, ref2)
	cmd.Dir = repoPath
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("git merge-base: %w: %s", err, msg)
		}
		return "", fmt.Errorf("git merge-base: %w", err)
	}

	return strings.TrimSpace(string(out)), nil
}

// CommitCount returns the number of commits reachable from rev.
func CommitCount(repoPath, rev string) (int, error) {
	cmd := newGitCmd("rev-list", "--count", rev)
	cmd.Dir = repoPath

	out, err := gitOutput(cmd)
	if err != nil {
		return 0, fmt.Errorf("git rev-list --count %s: %w", rev, err)
	}
	count, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("parse rev-list count %q: %w", out, err)
	}
	return count, nil
}

// CheckSingleCommitReview accepts commits with a resolvable parent or no parents.
func CheckSingleCommitReview(ctx context.Context, repoPath, sha string) error {
	if _, err := ResolveSHACtx(ctx, repoPath, sha+"^"); err == nil {
		return nil
	}
	_, err := RootReviewBase(ctx, repoPath, sha)
	return err
}

// ResolveRangeStart resolves the start of a review range. "<first>^" names no
// commit when <first> has no parent to show, so it falls back to RootReviewBase.
func ResolveRangeStart(
	ctx context.Context, repoPath, ref string, resolve func(string) (string, error),
) (string, error) {
	sha, err := resolve(ref)
	if err == nil {
		return sha, nil
	}
	if before, ok := strings.CutSuffix(ref, "^"); ok {
		if first, resolveErr := resolve(before + "^{commit}"); resolveErr == nil {
			return RootReviewBase(ctx, repoPath, first)
		}
	}
	return "", err
}

// RootReviewBase handles a failed parent lookup. Git hides parents at a
// shallow boundary, but only a true root can be reviewed against an empty tree.
func RootReviewBase(ctx context.Context, repoPath, sha string) (string, error) {
	isRoot, err := IsRootCommitCtx(ctx, repoPath, sha)
	if err != nil {
		return "", err
	}
	if !isRoot {
		return "", fmt.Errorf("this clone's history stops at %s, before its parent; fetch more history (for example git fetch --deepen=1) and retry", ShortRef(sha))
	}
	return EmptyTree(ctx, repoPath)
}

// IsRootCommit reports whether rev's commit object records no parents. It
// reads the raw object rather than walking history: a shallow clone grafts
// away the boundary commit's parents, so rev-list-based checks see a parentless
// commit there, while the raw object still names its parents.
func IsRootCommit(repoPath, rev string) (bool, error) {
	return IsRootCommitCtx(context.Background(), repoPath, rev)
}

// IsRootCommitCtx is IsRootCommit with a caller context.
func IsRootCommitCtx(ctx context.Context, repoPath, rev string) (bool, error) {
	cmd := newGitCmdContext(ctx, "cat-file", "commit", rev)
	cmd.Dir = repoPath

	out, err := gitOutput(cmd)
	if err != nil {
		return false, fmt.Errorf("git cat-file commit %s: %w", rev, err)
	}
	header, _, _ := strings.Cut(string(out), "\n\n")
	for line := range strings.SplitSeq(header, "\n") {
		if strings.HasPrefix(line, "parent ") {
			return false, nil
		}
	}
	return true, nil
}

// GetCommitsSince returns all commits from mergeBase to HEAD (exclusive of mergeBase)
// Returns commits in chronological order (oldest first)
func GetCommitsSince(repoPath, mergeBase string) ([]string, error) {
	rangeRef := mergeBase + "..HEAD"
	return GetRangeCommits(repoPath, rangeRef)
}

// CommitError represents a failure during CreateCommit.
// Phase distinguishes "add" failures (lockfile, permissions) from
// "commit" failures (hooks, empty commit, identity issues).
// HookFailed is set by probing whether a hookless commit would
// succeed — true means a hook (pre-commit, commit-msg, etc.)
// caused the failure.
type CommitError struct {
	Phase              string // "add" or "commit"
	HookFailed         bool   // true when a hook caused the failure
	UnsupportedTrailer bool   // true when git commit does not support --trailer
	Stderr             string
	Err                error
}

func (e *CommitError) Error() string {
	if e.UnsupportedTrailer {
		return fmt.Sprintf(
			"git %s: fix_commit_co_authored_by requires git commit --trailer support (Git 2.32 or newer): %v: %s",
			e.Phase, e.Err, e.Stderr,
		)
	}
	return fmt.Sprintf("git %s: %v: %s", e.Phase, e.Err, e.Stderr)
}

func (e *CommitError) Unwrap() error {
	return e.Err
}

// CommitOptions configures optional metadata for commits created by roborev.
type CommitOptions struct {
	Author    string
	CoAuthors []string
}

// CreateCommitWithOptions stages all changes and creates a commit with the
// given message and optional commit metadata. Returns the SHA of the new commit.
func CreateCommitWithOptions(ctx context.Context, repoPath, message string, opts CommitOptions) (string, error) {
	// Stage all changes (respects .gitignore)
	cmd := newGitCommitCmd(ctx, repoPath, "add", "-A")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", &CommitError{
			Phase: "add", Stderr: stderr.String(), Err: err,
		}
	}

	args := []string{"commit"}
	if opts.Author != "" {
		args = append(args, "--author", opts.Author)
	}
	for _, coAuthor := range opts.CoAuthors {
		args = append(args, "--trailer", "Co-authored-by: "+coAuthor)
	}
	args = append(args, "-m", message)
	// Create commit.
	cmd = newGitCommitCmd(ctx, repoPath, args...)
	stderr.Reset()
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		stderrText := stderr.String()
		unsupportedTrailer := len(opts.CoAuthors) > 0 &&
			IsUnsupportedCommitTrailerError(stderrText)
		return "", &CommitError{
			Phase:              "commit",
			HookFailed:         !unsupportedTrailer && isHookCausingFailure(ctx, repoPath),
			UnsupportedTrailer: unsupportedTrailer,
			Stderr:             stderrText,
			Err:                err,
		}
	}

	// Get the SHA of the new commit
	sha, err := ResolveSHACtx(ctx, repoPath, "HEAD")
	if err != nil {
		return "", fmt.Errorf("get new commit SHA: %w", err)
	}

	return sha, nil
}

// IsUnsupportedCommitTrailerError reports whether git rejected the commit
// because the --trailer option is unavailable.
func IsUnsupportedCommitTrailerError(stderr string) bool {
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "unknown option") &&
		strings.Contains(lower, "trailer")
}

// IsWorkingTreeClean returns true if the working tree has no uncommitted or untracked changes
func IsWorkingTreeClean(repoPath string) bool {
	cmd := newGitCmd("-C", repoPath, "status", "--porcelain")
	output, err := cmd.Output()
	if err != nil {
		return false // Assume dirty if we can't check
	}
	return len(strings.TrimSpace(string(output))) == 0
}

// CheckoutBranch switches to the given branch in the repository.
func CheckoutBranch(repoPath, branch string) error {
	cmd := newGitCmd("checkout", branch)
	cmd.Dir = repoPath
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf(
			"git checkout %s: %w: %s",
			branch, err, stderr.String(),
		)
	}
	return nil
}

// ResetWorkingTree discards all uncommitted changes (staged and unstaged)
func ResetWorkingTree(repoPath string) error {
	// Reset staged changes
	resetCmd := newGitCmd("-C", repoPath, "reset", "--hard", "HEAD")
	if _, err := gitOutput(resetCmd); err != nil {
		return fmt.Errorf("git reset --hard: %w", err)
	}
	// Clean untracked files
	cleanCmd := newGitCmd("-C", repoPath, "clean", "-fd")
	if _, err := gitOutput(cleanCmd); err != nil {
		return fmt.Errorf("git clean: %w", err)
	}
	return nil
}

// GetRemoteURL returns the URL for a git remote.
// If remoteName is empty, tries "origin" first, then any other remote.
// Returns empty string if no remotes exist.
func GetRemoteURL(repoPath, remoteName string) string {
	return GetRemoteURLCtx(context.Background(), repoPath, remoteName)
}

// GetRemoteURLCtx is GetRemoteURL with a cancellable context.
func GetRemoteURLCtx(ctx context.Context, repoPath, remoteName string) string {
	if remoteName == "" {
		// Try origin first
		url := getRemoteURLByName(ctx, repoPath, "origin")
		if url != "" {
			return url
		}
		// Fall back to any remote
		return getAnyRemoteURL(ctx, repoPath)
	}
	return getRemoteURLByName(ctx, repoPath, remoteName)
}

func getRemoteURLByName(ctx context.Context, repoPath, name string) string {
	cmd := newGitCmdContext(ctx, "remote", "get-url", name)
	cmd.Dir = repoPath
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// GetPatchID returns the stable patch-id for a commit. Patch-ids are
// content-based hashes of the diff, so two commits with the same code
// change (e.g. before and after a rebase) share the same patch-id.
// Returns "" for merge commits, empty commits, or on any error.
func GetPatchID(repoPath, sha string) string {
	show := newGitCmd("show", "--no-color", sha)
	show.Dir = repoPath

	patchID := newGitCmd("patch-id", "--stable")
	patchID.Dir = repoPath

	pipe, err := show.StdoutPipe()
	if err != nil {
		return ""
	}
	patchID.Stdin = pipe

	var out bytes.Buffer
	patchID.Stdout = &out

	if err := show.Start(); err != nil {
		return ""
	}
	if err := patchID.Start(); err != nil {
		pipe.Close() // unblock show if pipe buffer is full
		_ = show.Wait()
		return ""
	}

	_ = show.Wait() // only patchID's exit status matters
	if err := patchID.Wait(); err != nil {
		return ""
	}

	// Output format: "<patch-id> <commit-sha>\n"
	fields := strings.Fields(out.String())
	if len(fields) < 1 {
		return ""
	}
	return fields[0]
}

func getAnyRemoteURL(ctx context.Context, repoPath string) string {
	// List all remotes
	cmd := newGitCmdContext(ctx, "remote")
	cmd.Dir = repoPath
	out, err := cmd.Output()
	if err != nil {
		return ""
	}

	remotes := strings.SplitSeq(strings.TrimSpace(string(out)), "\n")
	for remote := range remotes {
		if remote == "" {
			continue
		}
		url := getRemoteURLByName(ctx, repoPath, remote)
		if url != "" {
			return url
		}
	}
	return ""
}

// ShortRef abbreviates a git ref for display. SHA-like tokens
// (hex strings longer than 7 chars) are truncated to 7 chars.
// Range refs like "abc123def..xyz789abc" become "abc123d..xyz789a".
// Non-hex refs (branch names, task labels) pass through unchanged.
func ShortRef(ref string) string {
	if before, after, ok := strings.Cut(ref, ".."); ok {
		return shortenIfHex(before) + ".." + shortenIfHex(after)
	}
	return shortenIfHex(ref)
}

// shortenIfHex truncates the object name in s to 7 characters only if it
// looks like a hex SHA. Revision suffixes are preserved. Non-hex strings like
// branch names or task labels are returned unchanged.
func shortenIfHex(s string) string {
	objectName := s
	suffix := ""
	if i := strings.IndexAny(s, "^~"); i >= 0 {
		objectName, suffix = s[:i], s[i:]
	}
	if len(objectName) > 7 && isHex(objectName) {
		return objectName[:7] + suffix
	}
	return s
}

func isHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') &&
			(c < 'a' || c > 'f') &&
			(c < 'A' || c > 'F') {
			return false
		}
	}
	return len(s) > 0
}

// ShortSHA returns the first 7 characters of a SHA hash, or
// the full string if shorter. Matches git's default abbreviation.
func ShortSHA(sha string) string {
	return textcut.PrefixBytes(sha, 7)
}

// LooksLikeSHA returns true if s looks like a git commit SHA (7-40 hex chars,
// case-insensitive). The 7-char minimum matches git's default abbreviation
// length and safely excludes short hex task labels like "dead" or "cafe".
func LooksLikeSHA(s string) bool {
	return len(s) >= 7 && len(s) <= 40 && isHex(s)
}

// TreeBlob describes a regular file in a commit's tree.
type TreeBlob struct {
	Path string
	OID  string
}

// ListRefFiles lists regular files in a commit's tree.
func ListRefFiles(ctx context.Context, repoPath, sha string) ([]TreeBlob, error) {
	cmd := newGitCmdContext(ctx, "ls-tree", "-r", "-z", sha)
	cmd.Dir = repoPath
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list files at %s: %w", sha, err)
	}
	var paths []TreeBlob
	for entry := range bytes.SplitSeq(out, []byte{0}) {
		meta, path, ok := bytes.Cut(entry, []byte{'\t'})
		if !ok {
			continue
		}
		fields := bytes.Fields(meta)
		if len(fields) == 3 && (string(fields[0]) == "100644" || string(fields[0]) == "100755") && string(fields[1]) == "blob" {
			paths = append(paths, TreeBlob{Path: string(path), OID: string(fields[2])})
		}
	}
	return paths, nil
}

// CheckBlobs reports which blobs are missing locally and which are at least
// limit bytes, without fetching missing blobs.
func CheckBlobs(ctx context.Context, repoPath string, oids []string, limit int) (missing, large map[string]bool, err error) {
	cmd := newGitCmdContext(ctx, "rev-list", "--objects", "--no-walk", "--missing=print", "--filter=blob:limit="+strconv.Itoa(limit), "--filter-provided-objects", "--filter-print-omitted", "--stdin")
	cmd.Dir = repoPath
	cmd.Stdin = strings.NewReader(strings.Join(oids, "\n") + "\n")
	out, err := cmd.Output()
	if err != nil {
		return nil, nil, fmt.Errorf("check blobs: %w", err)
	}
	missing, large = map[string]bool{}, map[string]bool{}
	for line := range strings.SplitSeq(string(out), "\n") {
		if oid, ok := strings.CutPrefix(line, "?"); ok {
			missing[oid] = true
		} else if oid, ok := strings.CutPrefix(line, "~"); ok {
			large[oid] = true
		}
	}
	return missing, large, nil
}

// BlobReader reads blobs through one git cat-file --batch process.
type BlobReader struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

// NewBlobReader starts the batch process; Close stops it.
func NewBlobReader(ctx context.Context, repoPath string) (*BlobReader, error) {
	cmd := newGitCmdContext(ctx, "cat-file", "--batch")
	cmd.Dir = repoPath
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &BlobReader{cmd, in, bufio.NewReader(out)}, nil
}

// Read returns a blob's contents.
func (r *BlobReader) Read(oid string) ([]byte, error) {
	if _, err := fmt.Fprintln(r.in, oid); err != nil {
		return nil, err
	}
	header, err := r.out.ReadString('\n')
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(header)
	if len(fields) != 3 || fields[0] != oid || fields[1] != "blob" {
		return nil, fmt.Errorf("read blob %s: %s", oid, strings.TrimSpace(header))
	}
	size, err := strconv.Atoi(fields[2])
	if err != nil {
		return nil, err
	}
	data := make([]byte, size+1)
	if _, err := io.ReadFull(r.out, data); err != nil {
		return nil, err
	}
	return data[:size], nil
}

// Close stops the batch process.
func (r *BlobReader) Close() error {
	return errors.Join(r.in.Close(), r.cmd.Wait())
}

// BinaryAttributes finds paths marked -diff in the selected commit's attributes.
func BinaryAttributes(ctx context.Context, repoPath, sha string, paths []string) (map[string]bool, error) {
	indexEnv, removeIndex, err := tempIndex()
	if err != nil {
		return nil, err
	}
	defer removeIndex()
	readTree := newGitCmdContext(ctx, "read-tree", sha)
	readTree.Dir = repoPath
	readTree.Env = append(readTree.Environ(), indexEnv, "GIT_NO_LAZY_FETCH=1")
	if out, err := readTree.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("read attributes tree: %s: %w", out, err)
	}
	cmd := newGitCmdContext(ctx, "check-attr", "--cached", "-z", "--stdin", "diff")
	cmd.Dir = repoPath
	cmd.Env = append(cmd.Environ(), indexEnv, "GIT_NO_LAZY_FETCH=1")
	cmd.Stdin = strings.NewReader(strings.Join(paths, "\x00") + "\x00")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("check binary attributes: %w", err)
	}
	fields := bytes.Split(out, []byte{0})
	binary := make(map[string]bool)
	for i := 0; i+2 < len(fields); i += 3 {
		if string(fields[i+2]) == "unset" {
			binary[string(fields[i])] = true
		}
	}
	return binary, nil
}
