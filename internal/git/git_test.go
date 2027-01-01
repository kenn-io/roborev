package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/testenv"
)

func TestMain(m *testing.M) {
	if os.Getenv("ROBOREV_GIT_HOOK_PWD_HELPER") == "1" {
		os.Exit(runGitHookPWDHelper())
	}
	os.Exit(testenv.RunIsolatedMain(m))
}

func TestReadPolicyFileErrors(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	dir := t.TempDir()
	_, err := ReadPolicyFile(t.Context(), dir, "HEAD", "REVIEW.md")
	require.ErrorContains(t, err, "not a git repository")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = ReadPolicyFile(ctx, dir, "HEAD", "REVIEW.md")
	require.Equal(t, context.Canceled, err)
}

func TestReadPolicyFileCancelsMissingLookup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a shell script")
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(`#!/bin/sh
case "$*" in
*ls-tree*) touch started; exec sleep 3 ;;
*) read spec; echo "$spec missing" ;;
esac
`), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := ReadPolicyFile(ctx, dir, "HEAD", "absent")
		done <- err
	}()
	// Wait for the external ls-tree process before canceling.
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "started"))
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestReadPolicyFileMissing(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	_, err := ReadPolicyFile(t.Context(), repo.Dir, "HEAD", "absent")
	require.ErrorIs(t, err, ErrNotFile)

	_, err = ReadPolicyFile(t.Context(), repo.Dir, "unknown", "initial.txt")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotFile)

	oid := strings.TrimSpace(repo.Run("rev-parse", "HEAD:initial.txt"))
	require.NoError(t, os.Remove(filepath.Join(repo.Dir, ".git", "objects", oid[:2], oid[2:])))
	_, err = ReadPolicyFile(t.Context(), repo.Dir, "HEAD", "initial.txt")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNotFile)
}

func TestReadFileCancelledContext(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := ReadFile(ctx, repo.Dir, "HEAD", "initial.txt")
	require.ErrorIs(t, err, context.Canceled)
}

func TestGetRemoteURLCtx(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	repo.AddRemote("upstream", "https://example.com/team/upstream.git")
	assert.Equal(t, "https://example.com/team/upstream.git", GetRemoteURLCtx(t.Context(), repo.Dir, ""))
	repo.AddRemote("origin", "https://example.com/team/origin.git")
	assert.Equal(t, "https://example.com/team/origin.git", GetRemoteURLCtx(t.Context(), repo.Dir, ""))
	assert.Equal(t, "https://example.com/team/upstream.git", GetRemoteURLCtx(t.Context(), repo.Dir, "upstream"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.Empty(t, GetRemoteURLCtx(ctx, repo.Dir, ""))
}

func runGitHookPWDHelper() int {
	cwd, err := os.Getwd()
	if err != nil {
		_, _ = os.Stderr.WriteString("get cwd: " + err.Error() + "\n")
		return 1
	}
	pwd := os.Getenv("PWD")
	pwd = cleanHookPWDPath(pwd)
	cwd = cleanHookPWDPath(cwd)
	if pwd != cwd {
		_, _ = os.Stderr.WriteString("PWD mismatch: " + pwd + " != " + cwd + "\n")
		return 1
	}
	return 0
}

func cleanHookPWDPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return filepath.Clean(path)
}

type TestRepo struct {
	T      *testing.T
	Dir    string
	Author string
}

var (
	testRepoTemplateMu   sync.Mutex
	testRepoTemplateDirs = map[string]string{}
)

func instantiateTestRepoTemplate(t *testing.T, key string, build func(string), dst string) {
	t.Helper()
	src := testRepoTemplate(t, key, build)
	require.NoError(t, copyTestRepoTree(dst, src), "copy git template %s", key)
}

func testRepoTemplate(t *testing.T, key string, build func(string)) string {
	t.Helper()
	testRepoTemplateMu.Lock()
	defer testRepoTemplateMu.Unlock()
	if dir, ok := testRepoTemplateDirs[key]; ok {
		return dir
	}
	dir, err := os.MkdirTemp("", "roborev-git-test-"+key+"-*")
	require.NoError(t, err, "create git template")
	testenv.RemoveAfterMain(dir)
	build(dir)
	testRepoTemplateDirs[key] = dir
	return dir
}

func copyTestRepoTree(dst, src string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func mustTemplateGit(ctx context.Context, dir string, args ...string) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		panic(fmt.Sprintf("git template %v failed: %v\n%s", args, err, out))
	}
}

func NewTestRepo(t *testing.T) *TestRepo {
	t.Helper()
	return NewTestRepoWithAuthor(t, "Test")
}

func NewTestRepoWithAuthor(t *testing.T, author string) *TestRepo {
	t.Helper()
	dir := t.TempDir()
	instantiateTestRepoTemplate(t, "init", func(d string) {
		mustTemplateGit(t.Context(), d, "init")
	}, dir)
	r := &TestRepo{T: t, Dir: dir, Author: author}
	r.writeConfig(author)
	return r
}

func NewTestRepoWithCommit(t *testing.T) *TestRepo {
	t.Helper()
	repo := NewTestRepo(t)
	repo.CommitFile("initial.txt", "initial content", "initial commit")
	return repo
}

// newMainRepo creates a repository on branch main with one commit.
func newMainRepo(t *testing.T) *TestRepo {
	t.Helper()
	repo := NewTestRepo(t)
	repo.SetHeadBranch("main")
	repo.CommitFile("file.txt", "content", "initial")
	return repo
}

func NewBareTestRepo(t *testing.T) *TestRepo {
	t.Helper()
	dir := t.TempDir()
	instantiateTestRepoTemplate(t, "bare", func(d string) {
		mustTemplateGit(t.Context(), d, "init", "--bare")
	}, dir)
	return &TestRepo{T: t, Dir: dir, Author: "Test"}
}

func (r *TestRepo) Run(args ...string) string {
	r.T.Helper()
	return runGit(r.T, r.Dir, args...)
}

func (r *TestRepo) SetHeadBranch(branch string) {
	r.T.Helper()
	repo, err := gogit.PlainOpen(r.Dir)
	require.NoError(r.T, err, "open repo")
	ref := plumbing.NewBranchReferenceName(branch)
	err = repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, ref))
	require.NoError(r.T, err, "set HEAD branch %q", branch)
}

func (r *TestRepo) SetRef(ref, sha string) {
	r.T.Helper()
	repo, err := gogit.PlainOpen(r.Dir)
	require.NoError(r.T, err, "open repo")
	err = repo.Storer.SetReference(plumbing.NewHashReference(
		plumbing.ReferenceName(ref),
		plumbing.NewHash(sha),
	))
	require.NoError(r.T, err, "set ref %q", ref)
}

func (r *TestRepo) SetSymbolicRef(ref, target string) {
	r.T.Helper()
	repo, err := gogit.PlainOpen(r.Dir)
	require.NoError(r.T, err, "open repo")
	err = repo.Storer.SetReference(plumbing.NewSymbolicReference(
		plumbing.ReferenceName(ref),
		plumbing.ReferenceName(target),
	))
	require.NoError(r.T, err, "set symbolic ref %q", ref)
}

func (r *TestRepo) CheckoutNewBranch(branch string, start ...string) {
	r.T.Helper()
	require.LessOrEqual(r.T, len(start), 1, "CheckoutNewBranch accepts at most one start ref")
	repo, err := gogit.PlainOpen(r.Dir)
	require.NoError(r.T, err, "open repo")
	var hash plumbing.Hash
	if len(start) == 1 {
		resolved, err := repo.ResolveRevision(plumbing.Revision(start[0]))
		require.NoError(r.T, err, "resolve start ref %q", start[0])
		hash = *resolved
	} else {
		head, err := repo.Head()
		require.NoError(r.T, err, "read HEAD")
		hash = head.Hash()
	}
	wt, err := repo.Worktree()
	require.NoError(r.T, err, "open worktree")
	err = wt.Checkout(&gogit.CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName(branch),
		Create: true,
		Hash:   hash,
	})
	require.NoError(r.T, err, "checkout new branch %q", branch)
}

func (r *TestRepo) CheckoutBranch(branch string) {
	r.T.Helper()
	repo, err := gogit.PlainOpen(r.Dir)
	require.NoError(r.T, err, "open repo")
	wt, err := repo.Worktree()
	require.NoError(r.T, err, "open worktree")
	err = wt.Checkout(&gogit.CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName(branch),
		Force:  true,
	})
	require.NoError(r.T, err, "checkout branch %q", branch)
}

func (r *TestRepo) AddRemote(name, url string) {
	r.T.Helper()
	r.appendConfig("remote", name,
		"url", url,
		"fetch", "+refs/heads/*:refs/remotes/"+name+"/*",
	)
}

func (r *TestRepo) SetBranchUpstream(branch, remote, mergeBranch string) {
	r.T.Helper()
	r.appendConfig("branch", branch,
		"remote", remote,
		"merge", "refs/heads/"+mergeBranch,
	)
}

func (r *TestRepo) SetBranchBase(branch, base string) {
	r.T.Helper()
	r.appendConfig("branch", branch, "base", base)
}

func (r *TestRepo) appendConfig(section, subsection string, keyValues ...string) {
	r.T.Helper()
	require.Zero(r.T, len(keyValues)%2, "config key/value arguments must be paired")
	configPath := filepath.Join(r.Dir, ".git", "config")
	f, err := os.OpenFile(configPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(r.T, err, "open git config")
	defer f.Close()
	_, err = fmt.Fprintf(f, "\n[%s %s]\n", section, quoteGitConfigSubsection(subsection))
	require.NoError(r.T, err, "write config section")
	for i := 0; i < len(keyValues); i += 2 {
		_, err = fmt.Fprintf(f, "\t%s = %s\n", keyValues[i], keyValues[i+1])
		require.NoError(r.T, err, "write config value")
	}
}

func quoteGitConfigSubsection(subsection string) string {
	escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(subsection)
	return `"` + escaped + `"`
}

func (r *TestRepo) writeConfig(author string) {
	r.T.Helper()
	configPath := filepath.Join(r.Dir, ".git", "config")
	f, err := os.OpenFile(configPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(r.T, err, "open git config")
	defer f.Close()
	_, err = f.WriteString("\n[user]\n\temail = test@test.com\n\tname = " + author + "\n")
	require.NoError(r.T, err, "write git config")
}

func TestIsTransientGitError(t *testing.T) {
	assert := assert.New(t)
	// The exact MSYS sh.exe fork failure observed on Windows CI.
	winFork := "0 [main] sh (4236) C:\\Program Files\\Git\\usr\\bin\\sh.exe: " +
		"*** fatal error - add_item (\"\\??\\C:\\Program Files\\Git\", \"/\", ...) " +
		"failed, errno 1\nfatal: Could not read from remote repository."
	transient := []string{
		winFork,
		"git: fork: retry: Resource temporarily unavailable",
		"error: cannot fork() for fetch-pack",
		"DLL initialization failed",
	}
	for _, out := range transient {
		assert.True(isTransientGitError([]byte(out)), "should retry: %q", out)
	}
	durable := []string{
		"",
		"CONFLICT (content): Merge conflict in file.txt",
		"nothing to commit, working tree clean",
		"fatal: not a git repository",
		// A generic remote-read failure without the MSYS fork signature must
		// not be retried -- it is a real, durable error.
		"fatal: Could not read from remote repository.",
	}
	for _, out := range durable {
		assert.False(isTransientGitError([]byte(out)), "should not retry: %q", out)
	}
}

func (r *TestRepo) CommitFile(filename, content, msg string) {
	r.T.Helper()
	r.WriteFile(filename, content)
	if !r.canCommitInProcess() {
		r.Run("add", filename)
		r.Run("commit", "-m", msg)
		return
	}
	r.commitPaths(msg, filename)
}

func (r *TestRepo) CommitAll(msg string) {
	r.T.Helper()
	if !r.canCommitInProcess() {
		r.Run("add", ".")
		r.Run("commit", "-m", msg)
		return
	}
	repo, err := gogit.PlainOpen(r.Dir)
	require.NoError(r.T, err, "open repo")
	wt, err := repo.Worktree()
	require.NoError(r.T, err, "open worktree")
	require.NoError(r.T, wt.AddGlob("."), "git add .")
	r.commitWorktree(wt, msg)
}

func (r *TestRepo) canCommitInProcess() bool {
	info, err := os.Stat(filepath.Join(r.Dir, ".git"))
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(filepath.Join(r.Dir, ".git", "hooks"))
	if err != nil {
		return true
	}
	for _, entry := range entries {
		if entry.IsDir() || strings.HasSuffix(entry.Name(), ".sample") {
			continue
		}
		return false
	}
	return true
}

func (r *TestRepo) commitPaths(msg string, paths ...string) {
	r.T.Helper()
	repo, err := gogit.PlainOpen(r.Dir)
	require.NoError(r.T, err, "open repo")
	wt, err := repo.Worktree()
	require.NoError(r.T, err, "open worktree")
	for _, path := range paths {
		_, err = wt.Add(filepath.ToSlash(path))
		require.NoError(r.T, err, "git add %s", path)
	}
	r.commitWorktree(wt, msg)
}

func (r *TestRepo) commitWorktree(wt *gogit.Worktree, msg string) {
	r.T.Helper()
	_, err := wt.Commit(msg, &gogit.CommitOptions{
		Author: &object.Signature{Name: r.Author, Email: "test@test.com", When: time.Now()},
	})
	require.NoError(r.T, err, "commit")
}

func (r *TestRepo) WriteFile(filename, content string) {
	r.T.Helper()
	path := filepath.Join(r.Dir, filename)
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	require.NoError(r.T, err)
	err = os.WriteFile(path, []byte(content), 0o644)
	require.NoError(r.T, err)
}

func (r *TestRepo) HeadSHA() string {
	r.T.Helper()
	return r.Run("rev-parse", "HEAD")
}

func (r *TestRepo) AddWorktree(branchName string) *TestRepo {
	r.T.Helper()
	wtDir := r.T.TempDir()
	r.Run("worktree", "add", wtDir, "-b", branchName)
	r.T.Cleanup(func() {
		// T.Context is already canceled when cleanups run.
		cmd := exec.CommandContext(context.WithoutCancel(r.T.Context()), "git", "worktree", "remove", wtDir)
		cmd.Dir = r.Dir
		_ = cmd.Run()
	})
	return &TestRepo{T: r.T, Dir: wtDir, Author: r.Author}
}

func (r *TestRepo) InstallHook(name, script string) {
	r.T.Helper()
	hooksDir := filepath.Join(r.Dir, ".git", "hooks")
	err := os.MkdirAll(hooksDir, 0o755)
	require.NoError(r.T, err)
	hookPath := filepath.Join(hooksDir, name)
	err = os.WriteFile(hookPath, []byte(script), 0o755)
	require.NoError(r.T, err)
}

func TestFirstParentDistance(t *testing.T) {
	t.Run("counts linear commits", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.CommitFile("base.txt", "base", "base")
		base := repo.HeadSHA()
		repo.CommitFile("one.txt", "one", "one")
		repo.CommitFile("two.txt", "two", "two")

		distance, onChain, err := FirstParentDistance(
			t.Context(), repo.Dir, base, "HEAD",
		)
		require.NoError(t, err)
		assert.True(t, onChain)
		assert.Equal(t, 2, distance)
	})

	t.Run("rejects second parent ancestry", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.CommitFile("base.txt", "base", "base")
		defaultBranch := repo.Run("rev-parse", "--abbrev-ref", "HEAD")
		repo.Run("checkout", "-b", "side")
		repo.CommitFile("side.txt", "side", "side")
		sideTip := repo.HeadSHA()
		repo.Run("checkout", defaultBranch)
		repo.CommitFile("main.txt", "main", "main")
		repo.Run("merge", "--no-ff", "side", "-m", "merge side")

		_, onChain, err := FirstParentDistance(
			t.Context(), repo.Dir, sideTip, "HEAD",
		)
		require.NoError(t, err)
		assert.False(t, onChain)
	})

	t.Run("returns invalid ref error", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.CommitFile("base.txt", "base", "base")

		_, _, err := FirstParentDistance(
			t.Context(), repo.Dir, "missing-ref", "HEAD",
		)
		require.Error(t, err)
	})
}

const (
	gitTransientRetries   = 4
	gitTransientRetryWait = 250 * time.Millisecond
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	var out []byte
	var err error
	for attempt := 0; ; attempt++ {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		out, err = cmd.CombinedOutput()
		if err == nil || attempt >= gitTransientRetries || !isTransientGitError(out) {
			break
		}
		time.Sleep(gitTransientRetryWait) //nolint:kennlint // sleeptest: retries a git subprocess after a transient Windows fork failure
	}
	require.NoError(t, err, "git %v failed: %v\n%s", args, err, out)
	return strings.TrimSpace(string(out))
}

// isTransientGitError reports whether git output matches the intermittent
// MSYS2/Cygwin process-spawn failures seen on Windows CI runners. git's
// local transport (clone/fetch/push to a filesystem path) forks sh.exe, and
// that fork sporadically aborts before doing any work -- e.g. "fatal error -
// add_item ... failed" or "Resource temporarily unavailable". The command
// performed no partial work, so retrying it is safe.
func isTransientGitError(out []byte) bool {
	s := string(out)
	for _, sig := range []string{
		"fatal error - add_item",
		"Resource temporarily unavailable",
		"fork: retry",
		"cannot fork",
		"unable to fork",
		"DLL initialization failed",
	} {
		if strings.Contains(s, sig) {
			return true
		}
	}
	return false
}

func TestNormalizeMSYSPath(t *testing.T) {
	expectedCUsers := "/c/Users/test"
	expectedCapCUsers := "/C/Users/test"
	expectedUnix := "/home/user/repo"

	if runtime.GOOS == "windows" {
		expectedCUsers = "C:\\Users\\test"
		expectedCapCUsers = "C:\\Users\\test"
		expectedUnix = "\\home\\user\\repo"
	}

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"forward slash path", "C:/Users/test", "C:" + string(filepath.Separator) + "Users" + string(filepath.Separator) + "test"},
		{"MSYS lowercase drive", "/c/Users/test", expectedCUsers},
		{"MSYS uppercase drive", "/C/Users/test", expectedCapCUsers},
		{"Unix absolute path", "/home/user/repo", expectedUnix},
		{"relative path", "some/path", "some" + string(filepath.Separator) + "path"},
		{"with trailing newline", "C:/Users/test\n", "C:" + string(filepath.Separator) + "Users" + string(filepath.Separator) + "test"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := normalizeMSYSPath(tt.input)
			assert.Equal(t, tt.expected, result, "Expected %s, got %s", tt.expected, result)
		})
	}
}

// Exercise the production runner after TestMain selects fixture configuration.
func TestGitFixtureHostileHome(t *testing.T) {
	if os.Getenv("ROBOREV_TEST_HOSTILE_HOME") == "1" {
		repo := NewTestRepo(t)
		got, err := GetHooksPath(repo.Dir)
		require.NoError(t, err)
		resolved, err := filepath.EvalSymlinks(repo.Dir)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(resolved, ".git", "hooks"), got)
		return
	}
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, ".gitconfig"),
		[]byte("[core]\n hooksPath = hostile-hooks\n"), 0o600))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	repo := NewTestRepo(t)
	got, err := GetHooksPath(repo.Dir)
	require.NoError(t, err)
	resolved, err := filepath.EvalSymlinks(repo.Dir)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(resolved, "hostile-hooks"), got)
	t.Setenv("ROBOREV_TEST_HOSTILE_HOME", "1")
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestGitFixtureHostileHome$", "-test.v")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestGetHooksPath(t *testing.T) {
	t.Run("default hooks path", func(t *testing.T) {
		repo := NewTestRepo(t)

		hooksPath, err := GetHooksPath(repo.Dir)
		require.NoError(t, err, "GetHooksPath failed: %v", err)
		assert.True(t, filepath.IsAbs(hooksPath),
			"hooks path should be absolute, got: %s", hooksPath)

		cleanPath := filepath.Clean(hooksPath)
		expectedSuffix := filepath.Join(".git", "hooks")
		assert.True(t, strings.HasSuffix(cleanPath, expectedSuffix),
			"hooks path should end with %s, got: %s",
			expectedSuffix, cleanPath)
	})

	t.Run("custom core.hooksPath absolute", func(t *testing.T) {
		repo := NewTestRepo(t)
		customHooksDir := filepath.Join(repo.Dir, "my-hooks")
		err := os.MkdirAll(customHooksDir, 0o755)
		require.NoError(t, err)

		repo.Run("config", "core.hooksPath", customHooksDir)

		hooksPath, err := GetHooksPath(repo.Dir)
		require.NoError(t, err, "GetHooksPath failed: %v", err)

		assert.Equal(t, customHooksDir, hooksPath, "expected hooksPath=%s, got %s", customHooksDir, hooksPath)
	})

	t.Run("custom core.hooksPath relative", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.Run("config", "core.hooksPath", "custom-hooks")

		hooksPath, err := GetHooksPath(repo.Dir)
		require.NoError(t, err, "GetHooksPath failed: %v", err)

		assert.True(t, filepath.IsAbs(hooksPath),
			"hooks path should be absolute, got: %s", hooksPath)
		// GetMainRepoRoot resolves symlinks, so compare
		// against the resolved dir.
		resolvedDir, err := filepath.EvalSymlinks(repo.Dir)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(resolvedDir, "custom-hooks"),
			hooksPath)
	})

	t.Run("relative hooksPath resolves to main repo from worktree",
		func(t *testing.T) {
			repo := NewTestRepo(t)
			repo.Run("commit", "--allow-empty", "-m", "init")
			repo.Run("config", "core.hooksPath", ".githooks")

			wtDir := t.TempDir()
			resolved, err := filepath.EvalSymlinks(wtDir)
			require.NoError(t, err)
			repo.Run("worktree", "add", resolved, "-b", "wt")

			hooksPath, err := GetHooksPath(resolved)
			require.NoError(t, err)

			resolvedMain, err := filepath.EvalSymlinks(repo.Dir)
			require.NoError(t, err)
			assert.Equal(t,
				filepath.Join(resolvedMain, ".githooks"),
				hooksPath,
				"should resolve against main repo, not worktree",
			)
		})

	t.Run("default hooksPath resolves to main repo from worktree",
		func(t *testing.T) {
			repo := NewTestRepo(t)
			repo.Run("commit", "--allow-empty", "-m", "init")

			wtDir := t.TempDir()
			resolved, err := filepath.EvalSymlinks(wtDir)
			require.NoError(t, err)
			repo.Run("worktree", "add", resolved, "-b", "wt")

			hooksPath, err := GetHooksPath(resolved)
			require.NoError(t, err)

			resolvedMain, err := filepath.EvalSymlinks(repo.Dir)
			require.NoError(t, err)
			assert.Equal(t,
				filepath.Join(resolvedMain, ".git", "hooks"),
				hooksPath,
				"default hooks path from worktree should point "+
					"at main repo .git/hooks",
			)
		})
}

func TestIsRebaseInProgress(t *testing.T) {
	t.Run("no rebase", func(t *testing.T) {
		repo := NewTestRepo(t)
		assert.False(t, IsRebaseInProgress(repo.Dir), "expected no rebase in progress")
	})

	t.Run("rebase-merge directory", func(t *testing.T) {
		repo := NewTestRepo(t)
		rebaseMerge := filepath.Join(repo.Dir, ".git", "rebase-merge")
		err := os.MkdirAll(rebaseMerge, 0o755)
		require.NoError(t, err)
		assert.True(t, IsRebaseInProgress(repo.Dir), "should detect rebase-merge")
	})

	t.Run("rebase-apply directory", func(t *testing.T) {
		repo := NewTestRepo(t)
		rebaseApply := filepath.Join(repo.Dir, ".git", "rebase-apply")
		err := os.MkdirAll(rebaseApply, 0o755)
		require.NoError(t, err)
		assert.True(t, IsRebaseInProgress(repo.Dir), "should detect rebase-apply")
		assert.False(t, IsApplyingPatches(repo.Dir))
		require.NoError(t, os.WriteFile(filepath.Join(rebaseApply, "applying"), nil, 0o644))
		assert.True(t, IsApplyingPatches(repo.Dir))
	})

	t.Run("non-repo returns false", func(t *testing.T) {
		nonRepo := t.TempDir()
		assert.False(t, IsRebaseInProgress(nonRepo), "non-repo should not be in rebase")
	})

	t.Run("worktree with rebase", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		wt := repo.AddWorktree("test-branch")

		gitPath := filepath.Join(wt.Dir, ".git")
		info, err := os.Stat(gitPath)
		require.NoError(t, err, "worktree .git not found: %v", err)
		if info.IsDir() {
			t.Skip("worktree has .git directory instead of file - older git version")
		}
		require.False(t, IsRebaseInProgress(wt.Dir), "worktree should not be in rebase")

		worktreeGitDir := strings.TrimSpace(wt.Run("rev-parse", "--git-dir"))
		if !filepath.IsAbs(worktreeGitDir) {
			worktreeGitDir = filepath.Join(wt.Dir, worktreeGitDir)
		}

		rebaseMerge := filepath.Join(worktreeGitDir, "rebase-merge")
		err = os.MkdirAll(rebaseMerge, 0o755)
		require.NoError(t, err)
		require.True(t, IsRebaseInProgress(wt.Dir), "worktree should detect rebase")
	})
}

func TestGetMainRepoRootForBareBackedWorktree(t *testing.T) {
	bareRepo := NewBareTestRepo(t)
	seedRepo := NewTestRepoWithCommit(t)
	seedRepo.Run("remote", "add", "origin", bareRepo.Dir)
	seedRepo.Run("push", "origin", "HEAD:main")

	worktreeDir := t.TempDir()
	bareRepo.Run("worktree", "add", worktreeDir, "main")
	t.Cleanup(func() {
		// t.Context is already canceled when cleanups run.
		cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "git", "-C", bareRepo.Dir, "worktree", "remove", worktreeDir)
		_ = cmd.Run()
	})

	got, err := GetMainRepoRoot(worktreeDir)
	require.NoError(t, err)

	want, err := GetRepoRoot(worktreeDir)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestGetMainRepoRootForBareBackedWorktreeWithWorktreeConfig(t *testing.T) {
	// Bare common repo with extensions.worktreeConfig=true and core.bare set
	// only in <commonDir>/config.worktree, not in <commonDir>/config.
	bareRepo := NewBareTestRepo(t)
	seedRepo := NewTestRepoWithCommit(t)
	seedRepo.Run("remote", "add", "origin", bareRepo.Dir)
	seedRepo.Run("push", "origin", "HEAD:main")
	bareRepo.Run("config", "extensions.worktreeConfig", "true")
	bareRepo.Run("config", "--worktree", "core.bare", "true")
	bareRepo.Run("config", "--file", "config", "--unset", "core.bare")

	worktreeDir := t.TempDir()
	bareRepo.Run("worktree", "add", worktreeDir, "main")
	t.Cleanup(func() {
		// t.Context is already canceled when cleanups run.
		cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "git", "-C", bareRepo.Dir, "worktree", "remove", worktreeDir)
		_ = cmd.Run()
	})

	got, err := GetMainRepoRoot(worktreeDir)
	require.NoError(t, err)

	want, err := GetRepoRoot(worktreeDir)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestGetCommitInfo(t *testing.T) {
	t.Run("commit with subject only", func(t *testing.T) {
		repo := NewTestRepoWithAuthor(t, "Test Author")

		repo.CommitFile("file1.txt", "content", "Simple subject")

		commitSHA := repo.HeadSHA()

		info, err := GetCommitInfo(repo.Dir, commitSHA)
		require.NoError(t, err, "GetCommitInfo failed: %v", err)
		assert.Equal(t, "Simple subject", info.Subject, "expected subject 'Simple subject', got '%s'", info.Subject)

		assert.Empty(t, info.Body, "expected empty body, got '%s'", info.Body)
		assert.Equal(t, "Test Author", info.Author, "expected author 'Test Author', got '%s'", info.Author)
	})

	t.Run("commit with subject and body", func(t *testing.T) {
		repo := NewTestRepoWithAuthor(t, "Test Author")
		repo.WriteFile("file2.txt", "content2")
		repo.Run("add", ".")

		commitMsg := "Subject line\n\nThis is the body.\nIt has multiple lines.\n\nAnd paragraphs."
		repo.Run("commit", "-m", commitMsg)

		commitSHA := repo.HeadSHA()

		info, err := GetCommitInfo(repo.Dir, commitSHA)
		require.NoError(t, err, "GetCommitInfo failed: %v", err)
		assert.Equal(t, "Subject line", info.Subject, "expected subject 'Subject line', got '%s'", info.Subject)

		assert.Contains(t, info.Body, "This is the body", "expected body to contain 'This is the body', got '%s'", info.Body)
		assert.Contains(t, info.Body, "multiple lines", "expected body to contain 'multiple lines', got '%s'", info.Body)
	})

	t.Run("commit with pipe in message", func(t *testing.T) {
		repo := NewTestRepoWithAuthor(t, "Test Author")
		repo.WriteFile("file3.txt", "content3")
		repo.Run("add", ".")

		commitMsg := "Fix bug | important\n\nDetails: foo | bar | baz"
		repo.Run("commit", "-m", commitMsg)

		commitSHA := repo.HeadSHA()

		info, err := GetCommitInfo(repo.Dir, commitSHA)
		require.NoError(t, err, "GetCommitInfo failed: %v", err)

		assert.Contains(t, info.Subject, "|", "expected subject to contain pipe, got '%s'", info.Subject)
		assert.Contains(t, info.Body, "foo | bar", "expected body to contain 'foo | bar', got '%s'", info.Body)
	})
}

func TestOpenEnqueueMetadataReaderGoGitMatchesGit(t *testing.T) {
	assert := assert.New(t)
	repo := NewTestRepo(t)
	repo.CommitFile("base.txt", "base", "base")
	repo.Run("checkout", "-b", "feature/enqueue")
	repo.WriteFile("feature.txt", "feature")
	repo.Run("add", ".")
	repo.Run("commit", "-m", "Feature subject", "-m", "Feature body line 1\n\nFeature body line 2")

	reader := OpenEnqueueMetadataReader(t.Context(), repo.Dir)

	root, err := reader.Root()
	require.NoError(t, err)
	wantRoot, err := GetRepoRoot(repo.Dir)
	require.NoError(t, err)
	assert.Equal(wantRoot, root)

	assert.Equal(GetCurrentBranch(repo.Dir), reader.CurrentBranch())

	head, err := reader.Resolve("HEAD")
	require.NoError(t, err)
	wantHead, err := ResolveSHA(repo.Dir, "HEAD")
	require.NoError(t, err)
	assert.Equal(wantHead, head)

	headParent, err := reader.Resolve("HEAD~1")
	require.NoError(t, err)
	wantParent, err := ResolveSHA(repo.Dir, "HEAD~1")
	require.NoError(t, err)
	assert.Equal(wantParent, headParent)

	branchHead, err := reader.Resolve("feature/enqueue")
	require.NoError(t, err)
	assert.Equal(wantHead, branchHead)

	commitSyntax, err := reader.Resolve("HEAD^{commit}")
	require.NoError(t, err)
	assert.Equal(wantHead, commitSyntax)

	abbrev, err := reader.Resolve(wantHead[:12])
	require.NoError(t, err)
	assert.Equal(wantHead, abbrev)

	gotInfo, err := reader.CommitInfo("HEAD")
	require.NoError(t, err)
	wantInfo, err := GetCommitInfo(repo.Dir, "HEAD")
	require.NoError(t, err)
	assert.Equal(wantInfo.SHA, gotInfo.SHA)
	assert.Equal(wantInfo.Author, gotInfo.Author)
	assert.Equal(wantInfo.Subject, gotInfo.Subject)
	assert.Equal(wantInfo.Body, gotInfo.Body)
	assert.True(wantInfo.Timestamp.Equal(gotInfo.Timestamp),
		"timestamp mismatch: want %s got %s", wantInfo.Timestamp, gotInfo.Timestamp)

	gotRange, err := reader.RangeCommits("HEAD~1..HEAD")
	require.NoError(t, err)
	wantRange, err := GetRangeCommits(repo.Dir, "HEAD~1..HEAD")
	require.NoError(t, err)
	assert.Equal(wantRange, gotRange)
}

func TestOpenEnqueueMetadataReaderRangeCommitsUsesCancellableGitLog(t *testing.T) {
	repo := NewTestRepo(t)
	repo.CommitFile("base.txt", "base", "base")
	repo.CommitFile("feature.txt", "feature", "feature")

	ctx, cancel := context.WithCancel(t.Context())
	reader := OpenEnqueueMetadataReader(ctx, repo.Dir)
	cancel()

	_, err := reader.RangeCommits("HEAD~1..HEAD")
	require.Error(t, err)
}

func TestOpenEnqueueMetadataReaderGoGitUsesWorktreeRootAndBranch(t *testing.T) {
	assert := assert.New(t)
	repo := NewTestRepo(t)
	repo.CommitFile("base.txt", "base", "base")
	wt := repo.AddWorktree("feature/worktree")

	reader := OpenEnqueueMetadataReader(t.Context(), wt.Dir)

	root, err := reader.Root()
	require.NoError(t, err)
	assert.Equal(cleanEvalPath(wt.Dir), cleanEvalPath(root))
	assert.Equal("feature/worktree", reader.CurrentBranch())

	head, err := reader.Resolve("HEAD")
	require.NoError(t, err)
	assert.Equal(strings.TrimSpace(wt.Run("rev-parse", "HEAD")), head)

	wt.Run("tag", "-a", "v1", "-m", "release")
	tagCommit, err := reader.Resolve("v1")
	require.NoError(t, err)
	assert.Equal(head, tagCommit)
	emptyTree, err := reader.Resolve(EmptyTreeSHA)
	require.NoError(t, err)
	assert.Equal(EmptyTreeSHA, emptyTree)
}

func TestOpenEnqueueMetadataReaderFallsBackWhenGoGitOpenFails(t *testing.T) {
	repo := NewTestRepo(t)
	repo.CommitFile("base.txt", "base", "base")

	oldOpen := openGoGitRepository
	openGoGitRepository = func(string) (*gogit.Repository, error) {
		return nil, errors.New("forced go-git open failure")
	}
	t.Cleanup(func() { openGoGitRepository = oldOpen })

	reader := OpenEnqueueMetadataReader(t.Context(), repo.Dir)

	root, err := reader.Root()
	require.NoError(t, err)
	assert.Equal(t, cleanEvalPath(repo.Dir), cleanEvalPath(root))

	sha, err := reader.Resolve("HEAD")
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSpace(repo.Run("rev-parse", "HEAD")), sha)

	info, err := reader.CommitInfo("HEAD")
	require.NoError(t, err)
	assert.Equal(t, "base", info.Subject)
}

func TestGetCommitParents(t *testing.T) {
	repo := NewTestRepo(t)
	repo.CommitFile("base.txt", "base", "base")
	baseSHA := repo.HeadSHA()
	defaultBranch := repo.Run("rev-parse", "--abbrev-ref", "HEAD")

	repo.Run("checkout", "-b", "feature")
	repo.CommitFile("feature.txt", "feature", "feature")
	featureSHA := repo.HeadSHA()

	repo.Run("checkout", defaultBranch)
	repo.Run("merge", "--no-ff", "feature", "-m", "merge feature")
	mergeSHA := repo.HeadSHA()

	parents, err := GetCommitParents(repo.Dir, mergeSHA)
	require.NoError(t, err, "GetCommitParents failed")
	assert.Equal(t, []string{baseSHA, featureSHA}, parents)

	rootParents, err := GetCommitParents(repo.Dir, baseSHA)
	require.NoError(t, err, "GetCommitParents root failed")
	assert.Empty(t, rootParents)

	mergeBase, err := CommitBaseCtx(t.Context(), repo.Dir, mergeSHA)
	require.NoError(t, err)
	assert.Equal(t, baseSHA, mergeBase)

	rootBase, err := CommitBaseCtx(t.Context(), repo.Dir, baseSHA)
	require.NoError(t, err)
	assert.Equal(t, "4b825dc642cb6eb9a060e54bf8d69288fbee4904", rootBase, "a root commit compares with the empty tree")

	_, err = CommitBaseCtx(t.Context(), repo.Dir, "missing")
	require.Error(t, err)
}

func TestGetBranchName(t *testing.T) {
	t.Run("valid commit on branch", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		commitSHA := repo.HeadSHA()
		expectedBranch := repo.Run("rev-parse", "--abbrev-ref", "HEAD")

		branch := GetBranchName(repo.Dir, commitSHA)
		assert.Equal(t, expectedBranch, branch, "expected %s, got %s", expectedBranch, branch)
	})

	t.Run("commit behind branch head", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		commitSHA := repo.HeadSHA()
		expectedBranch := repo.Run("rev-parse", "--abbrev-ref", "HEAD")

		repo.CommitFile("file2.txt", "content2", "second")

		branch := GetBranchName(repo.Dir, commitSHA)
		assert.Equal(t, expectedBranch, branch, "expected %s (suffix stripped), got %s", expectedBranch, branch)
	})

	t.Run("non-existent repo returns empty", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		commitSHA := repo.HeadSHA()

		nonRepo := t.TempDir()
		branch := GetBranchName(nonRepo, commitSHA)
		assert.Empty(t, branch, "expected empty string, got %s", branch)
	})

	t.Run("invalid SHA returns empty", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		branch := GetBranchName(repo.Dir, "0000000000000000000000000000000000000000")
		assert.Empty(t, branch, "expected empty string, got %s", branch)
	})
}

func TestGetCurrentBranch(t *testing.T) {
	t.Run("returns current branch", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		branch := GetCurrentBranch(repo.Dir)
		assert.NotEmpty(t, branch)
		assert.NotContains(t, branch, "heads/",
			"branch should not have heads/ prefix")
	})

	t.Run("returns branch after checkout", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		repo.Run("checkout", "-b", "feature-branch")

		branch := GetCurrentBranch(repo.Dir)
		assert.Equal(t, "feature-branch", branch)
	})

	t.Run("returns empty for detached HEAD", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		sha := repo.HeadSHA()
		repo.Run("checkout", sha)

		branch := GetCurrentBranch(repo.Dir)
		assert.Empty(t, branch)
	})

	t.Run("returns empty for non-repo", func(t *testing.T) {
		nonRepo := t.TempDir()
		branch := GetCurrentBranch(nonRepo)
		assert.Empty(t, branch)
	})

	t.Run("no heads prefix with ambiguous remote ref", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		// Create a branch and a remote-tracking ref that share
		// the same suffix. rev-parse --abbrev-ref and symbolic-ref
		// --short both add "heads/" to disambiguate.
		repo.Run("checkout", "-b", "user/feat")
		sha := repo.HeadSHA()
		repo.Run("update-ref", "refs/remotes/user/feat", sha)

		branch := GetCurrentBranch(repo.Dir)
		assert.Equal(t, "user/feat", branch,
			"should return clean branch name with ambiguous remote ref")
	})

	t.Run("no heads prefix with ambiguous tag", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		// A tag with the same name as the branch causes
		// symbolic-ref --short to return "heads/user/feat".
		repo.Run("checkout", "-b", "user/feat")
		repo.Run("tag", "user/feat")

		branch := GetCurrentBranch(repo.Dir)
		assert.Equal(t, "user/feat", branch,
			"should return clean branch name with ambiguous tag")
	})

	t.Run("no heads prefix in linked worktree with ambiguous refs", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		// Create a worktree on "user/feat/view", then add a remote
		// ref that shares the suffix. Both rev-parse --abbrev-ref
		// and symbolic-ref --short return "heads/user/feat/view"
		// in linked worktrees to disambiguate.
		wt := repo.AddWorktree("user/feat/view")
		sha := repo.HeadSHA()
		repo.Run(
			"update-ref",
			"refs/remotes/user/feat/view",
			sha,
		)

		branch := GetCurrentBranch(wt.Dir)
		assert.Equal(t, "user/feat/view", branch,
			"linked worktree should return clean branch name")
	})
}

func TestInferBranchForCommit(t *testing.T) {
	ctx := t.Context()

	t.Run("exact tip match", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("f.txt", "content", "feature commit")
		sha := repo.HeadSHA()
		repo.Run("checkout", "--detach")

		assert.Equal(t, "feature", InferBranchForCommit(ctx, repo.Dir, sha))
	})

	t.Run("one-behind ancestor (detached worktree shape)", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("f.txt", "content", "feature commit")
		repo.Run("checkout", "--detach")
		repo.CommitFile("g.txt", "content", "detached commit")
		sha := repo.HeadSHA()

		// feature tip is 1 behind sha; the default branch is 2 behind.
		assert.Equal(t, "feature", InferBranchForCommit(ctx, repo.Dir, sha))
	})

	t.Run("nearest of several ancestor branches", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.CheckoutNewBranch("far")
		repo.CommitFile("a.txt", "a", "far commit")
		repo.CheckoutNewBranch("near")
		repo.CommitFile("b.txt", "b", "near commit")
		repo.Run("checkout", "--detach")
		repo.CommitFile("c.txt", "c", "detached commit")
		sha := repo.HeadSHA()

		assert.Equal(t, "near", InferBranchForCommit(ctx, repo.Dir, sha))
	})

	t.Run("distance tie returns empty", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("f.txt", "content", "shared tip")
		repo.Run("branch", "twin") // second branch at the same tip
		repo.Run("checkout", "--detach")
		repo.CommitFile("g.txt", "content", "detached commit")
		sha := repo.HeadSHA()

		assert.Empty(t, InferBranchForCommit(ctx, repo.Dir, sha))
	})

	t.Run("merge ranks by first-parent distance, not history size", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		def := GetCurrentBranch(repo.Dir)
		repo.CheckoutNewBranch("side")
		repo.CommitFile("s1.txt", "1", "side 1")
		repo.CommitFile("s2.txt", "2", "side 2")
		repo.CommitFile("s3.txt", "3", "side 3")
		repo.CheckoutBranch(def)
		repo.CheckoutNewBranch("mainline")
		repo.CommitFile("m1.txt", "1", "mainline 1")
		repo.Run("checkout", "--detach")
		repo.Run("merge", "--no-ff", "side", "-m", "merge side")
		sha := repo.HeadSHA()

		// The merge's first parent is mainline's tip (1 first-parent step
		// away); side's tip is a merge parent with a 3-commit history. A
		// reachable-set count would score side closer (2 vs 4) purely
		// because of history size; first-parent distance attributes the
		// merge to the mainline it was made on.
		assert.Equal(t, "mainline", InferBranchForCommit(ctx, repo.Dir, sha))
	})

	t.Run("off-mainline merge parent does not tie the first-parent branch", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.CheckoutNewBranch("mainline")
		repo.CommitFile("m1.txt", "1", "mainline 1")
		repo.CheckoutNewBranch("side") // forked at mainline's tip
		repo.CommitFile("s1.txt", "1", "side 1")
		repo.CheckoutBranch("mainline")
		repo.Run("checkout", "--detach")
		repo.Run("merge", "--no-ff", "side", "-m", "merge side")
		sha := repo.HeadSHA()

		// side's tip is reachable only through the merge's second parent,
		// yet its first-parent count matches mainline's (both exclude
		// everything but the merge commit). Only branches on the target's
		// first-parent chain may rank, so mainline wins instead of tying.
		assert.Equal(t, "mainline", InferBranchForCommit(ctx, repo.Dir, sha))
	})

	t.Run("candidate-specific git failure aborts inference", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		def := GetCurrentBranch(repo.Dir)
		defTip := strings.TrimSpace(repo.Run("rev-parse", def))
		repo.Run("checkout", "--detach")
		repo.CommitFile("f.txt", "content", "detached commit")
		sha := repo.HeadSHA()

		// A candidate whose distance lookup fails must abort the whole
		// ranking: skipping it like an off-chain tip could crown a farther
		// branch that the failed candidate would have beaten or tied.
		candidates := []string{"broken", def}
		tips := map[string]string{
			"broken": "0000000000000000000000000000000000000000",
			def:      defTip,
		}
		assert.Empty(t, nearestBranch(ctx, repo.Dir, sha, candidates, tips))
	})

	t.Run("two exact tips returns empty", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("f.txt", "content", "shared tip")
		repo.Run("branch", "twin")
		sha := repo.HeadSHA()
		repo.Run("checkout", "--detach")

		assert.Empty(t, InferBranchForCommit(ctx, repo.Dir, sha))
	})

	t.Run("no ancestor branch returns empty", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		branch := GetCurrentBranch(repo.Dir)
		repo.Run("checkout", "--detach")
		repo.CommitFile("f.txt", "content", "detached commit")
		sha := repo.HeadSHA()
		repo.Run("branch", "-D", branch)

		assert.Empty(t, InferBranchForCommit(ctx, repo.Dir, sha))
	})

	t.Run("more than 20 candidates fails closed", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		// 21 ancestor branches at increasing depth; nearest would be b21.
		for i := 1; i <= 21; i++ {
			repo.CommitFile("f.txt", fmt.Sprintf("v%d", i), fmt.Sprintf("c%d", i))
			repo.Run("branch", fmt.Sprintf("b%d", i))
		}
		repo.Run("checkout", "--detach")
		repo.CommitFile("g.txt", "content", "detached commit")
		sha := repo.HeadSHA()

		// b21 is distance 1 and would win, but 21 non-exact candidates
		// (plus the default branch, 22 total) exceed the cap: fail closed
		// rather than rank a truncated subset.
		assert.Empty(t, InferBranchForCommit(ctx, repo.Dir, sha))
	})

	t.Run("unique exact match wins above the cap", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		for i := 1; i <= 21; i++ {
			repo.CommitFile("f.txt", fmt.Sprintf("v%d", i), fmt.Sprintf("c%d", i))
			repo.Run("branch", fmt.Sprintf("b%d", i))
		}
		repo.Run("checkout", "--detach")
		repo.CommitFile("g.txt", "content", "detached commit")
		sha := repo.HeadSHA()
		repo.Run("branch", "exact-tip")

		assert.Equal(t, "exact-tip", InferBranchForCommit(ctx, repo.Dir, sha))
	})

	t.Run("non-repo returns empty", func(t *testing.T) {
		assert.Empty(t, InferBranchForCommit(ctx, t.TempDir(), "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"))
	})
}

func TestGetUpstream(t *testing.T) {
	t.Run("returns empty when no upstream configured", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		upstream, err := GetUpstream(repo.Dir, "HEAD")
		require.NoError(t, err)
		assert.Empty(t, upstream)
	})

	t.Run("returns upstream tracking branch", func(t *testing.T) {
		repo := newMainRepo(t)
		head := repo.HeadSHA()

		// Name the remote "upstream" to match the user's fork-style setup.
		repo.AddRemote("upstream", "/dev/null")
		repo.SetRef("refs/remotes/upstream/main", head)
		repo.CheckoutNewBranch("feature", head)
		repo.SetBranchUpstream("feature", "upstream", "main")

		upstream, err := GetUpstream(repo.Dir, "HEAD")
		require.NoError(t, err)
		assert.Equal(t, "upstream/main", upstream)
	})

	t.Run("returns upstream for named ref", func(t *testing.T) {
		repo := newMainRepo(t)
		head := repo.HeadSHA()

		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", head)
		repo.SetBranchUpstream("main", "origin", "main")
		repo.CheckoutNewBranch("feature")

		// feature has no upstream, but main does.
		upstream, err := GetUpstream(repo.Dir, "main")
		require.NoError(t, err)
		assert.Equal(t, "origin/main", upstream)

		upstream, err = GetUpstream(repo.Dir, "feature")
		require.NoError(t, err)
		assert.Empty(t, upstream)
	})

	t.Run("returns upstream for fully qualified branch ref", func(t *testing.T) {
		repo := newMainRepo(t)
		head := repo.HeadSHA()

		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", head)
		repo.SetBranchUpstream("main", "origin", "main")
		repo.CheckoutNewBranch("feature")

		upstream, err := GetUpstream(repo.Dir, "refs/heads/main")

		require.NoError(t, err)
		assert.Equal(t, "origin/main", upstream)
	})

	t.Run("empty ref defaults to HEAD", func(t *testing.T) {
		repo := newMainRepo(t)
		head := repo.HeadSHA()

		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", head)
		repo.SetBranchUpstream("main", "origin", "main")

		upstream, err := GetUpstream(repo.Dir, "")
		require.NoError(t, err)
		assert.Equal(t, "origin/main", upstream)
	})

	t.Run("accepts local-branch upstream", func(t *testing.T) {
		// `git branch -u <local-branch>` sets tracking against a local ref
		// under refs/heads/... (no remote involved). GetUpstream must not
		// reject this as "missing" just because refs/remotes/<upstream>
		// doesn't exist.
		repo := newMainRepo(t)
		repo.CheckoutNewBranch("dev")
		repo.SetBranchUpstream("dev", ".", "main")

		upstream, err := GetUpstream(repo.Dir, "HEAD")
		require.NoError(t, err)
		assert.Equal(t, "main", upstream,
			"local-branch upstream should be returned, not dropped")
	})

	t.Run("errors when tracking ref is missing locally", func(t *testing.T) {
		// Tracking config set but refs/remotes/<upstream> does not resolve
		// (e.g., never fetched, or was manually removed). Callers must be
		// able to distinguish this from "no upstream configured" so the
		// user isn't silently switched to a different base branch that
		// could yield the wrong commit range.
		repo := newMainRepo(t)
		repo.AddRemote("upstream", "/dev/null")
		repo.SetBranchUpstream("main", "upstream", "main")

		upstream, err := GetUpstream(repo.Dir, "HEAD")
		assert.Empty(t, upstream)
		var missing *UpstreamMissingError
		require.ErrorAs(t, err, &missing, "expected UpstreamMissingError, got %T: %v", err, err)
		assert.Equal(t, "upstream/main", missing.Upstream)
	})

	t.Run("errors when tracking is configured but never fetched", func(t *testing.T) {
		// Fresh repo with manual tracking config against a ref that has
		// never been fetched. rev-parse @{upstream} fails with exit 128,
		// but branch.<name>.remote/merge are set, so callers must still
		// see UpstreamMissingError, not ("", nil).
		repo := newMainRepo(t)
		repo.SetBranchUpstream("main", "upstream", "main")

		upstream, err := GetUpstream(repo.Dir, "HEAD")
		assert.Empty(t, upstream)
		var missing *UpstreamMissingError
		require.ErrorAs(t, err, &missing, "expected UpstreamMissingError, got %T: %v", err, err)
		assert.Equal(t, "upstream/main", missing.Upstream)
	})

	t.Run("errors for missing slash-named remote tracking config", func(t *testing.T) {
		repo := newMainRepo(t)
		repo.SetBranchUpstream("main", "company/fork", "main")

		upstream, err := GetUpstream(repo.Dir, "HEAD")
		assert.Empty(t, upstream)
		var missing *UpstreamMissingError
		require.ErrorAs(t, err, &missing, "expected UpstreamMissingError, got %T: %v", err, err)
		assert.Equal(t, "company/fork/main", missing.Upstream)
	})

	t.Run("ignores url remote tracking config", func(t *testing.T) {
		repo := newMainRepo(t)
		repo.CheckoutNewBranch("feature")
		repo.SetBranchUpstream("feature", "https://example.com/fork.git", "feature")

		upstream, err := GetUpstream(repo.Dir, "HEAD")
		require.NoError(t, err)
		assert.Empty(t, upstream)
	})

	t.Run("handles branch names containing dots", func(t *testing.T) {
		// Regression: git parses section/subsection/key by splitting on the
		// first and last dots, so "branch.release/1.2.3.remote" correctly
		// extracts subsection "release/1.2.3" and key "remote". Confirm
		// GetUpstream returns UpstreamMissingError for a dotted branch name
		// whose tracking ref has been removed.
		repo := newMainRepo(t)
		repo.AddRemote("upstream", "/dev/null")
		repo.CheckoutNewBranch("release/1.2.3")
		repo.SetBranchUpstream("release/1.2.3", "upstream", "main")

		upstream, err := GetUpstream(repo.Dir, "HEAD")
		assert.Empty(t, upstream)
		var missing *UpstreamMissingError
		require.ErrorAs(t, err, &missing,
			"dotted branch name must not silently fall back to default")
		assert.Equal(t, "upstream/main", missing.Upstream)
	})

	t.Run("errors when remote ref missing despite a colliding local ref", func(t *testing.T) {
		// Regression: an unqualified refExists check can pass for a local
		// branch whose short name equals the upstream short name, masking
		// a missing refs/remotes/<upstream>/... and causing downstream
		// merge-base to use the wrong ref. Verify the tracking config's
		// qualified ref explicitly.
		repo := newMainRepo(t)
		repo.AddRemote("upstream", "/dev/null")
		repo.SetBranchUpstream("main", "upstream", "main")
		// Create a local ref with the identical short name so an
		// unqualified rev-parse would succeed.
		head := repo.HeadSHA()
		repo.SetRef("refs/heads/upstream/main", head)

		upstream, err := GetUpstream(repo.Dir, "HEAD")
		assert.Empty(t, upstream)
		var missing *UpstreamMissingError
		require.ErrorAs(t, err, &missing,
			"lookalike local ref must not satisfy the remote upstream check")
		assert.Equal(t, "upstream/main", missing.Upstream)
	})
}

func collectReviewDiffs(t *testing.T, repo *TestRepo, base string) map[string]string {
	t.Helper()
	ctx := t.Context()
	dirty, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)

	repo.CommitAll("change notes")
	head := repo.HeadSHA()

	commit, err := GetDiffCtx(ctx, repo.Dir, head)
	require.NoError(t, err)
	rangeDiff, err := GetRangeDiffCtx(ctx, repo.Dir, base+".."+head)
	require.NoError(t, err)

	return map[string]string{
		"dirty":  dirty,
		"commit": commit,
		"range":  rangeDiff,
	}
}

func TestReviewDiffsIgnoreUserDiffConfig(t *testing.T) {
	repo := NewTestRepo(t)
	repo.Run("config", "diff.external", "echo external")
	repo.Run("config", "color.diff", "always")
	repo.Run("config", "diff.noprefix", "true")
	repo.WriteFile("notes.txt", "old note\n")
	repo.CommitAll("base")
	repo.WriteFile("notes.txt", "new note\n")

	for name, diff := range collectReviewDiffs(t, repo, repo.HeadSHA()) {
		assert.Contains(t, diff, "--- a/notes.txt\n+++ b/notes.txt\n", name)
		assert.Contains(t, diff, "-old note\n+new note\n", name)
		assert.NotContains(t, diff, "\x1b", name)
	}
}

func TestGetDirtyDiff(t *testing.T) {
	t.Run("includes tracked file changes", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		repo.WriteFile("initial.txt", "modified\n")

		diff, err := GetDirtyDiff(repo.Dir)
		require.NoError(t, err, "GetDirtyDiff failed: %v", err)
		assert.Contains(t, diff, "initial.txt", "expected dirty diff to include initial.txt")
		assert.Contains(t, diff, "+modified", "expected diff to contain +modified")
	})

	t.Run("includes untracked files", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		repo.WriteFile("newfile.txt", "new content\n")

		diff, err := GetDirtyDiff(repo.Dir)
		require.NoError(t, err, "GetDirtyDiff failed: %v", err)
		assert.Contains(t, diff, "newfile.txt", "expected dirty diff to include newfile.txt")
		assert.Contains(t, diff, "+new content", "expected diff to contain +new content")
		assert.Contains(t, diff, "new file mode", "expected diff to contain 'new file mode' header")
	})

	t.Run("includes both tracked and untracked", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		repo.WriteFile("initial.txt", "changed\n")
		repo.WriteFile("another.txt", "another\n")

		diff, err := GetDirtyDiff(repo.Dir)
		require.NoError(t, err, "GetDirtyDiff failed: %v", err)
		assert.Contains(t, diff, "initial.txt", "expected dirty diff to include initial.txt")
		assert.Contains(t, diff, "another.txt", "expected dirty diff to include another.txt")
	})

	t.Run("handles binary files", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		repo.WriteFile("binary.bin", "hello\x00world")

		diff, err := GetDirtyDiff(repo.Dir)
		require.NoError(t, err, "GetDirtyDiff failed: %v", err)
		assert.Contains(t, diff, "binary.bin", "expected dirty diff to include binary.bin")
		assert.Contains(t, diff, "Binary file", "expected dirty diff to include binary file marker")
	})
}

func TestGetDirtyDiffUnreadableUntrackedFile(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	repo.WriteFile("blocked", "hidden\n")
	repo.WriteFile("readable", "visible\n")
	path := filepath.Join(repo.Dir, "blocked")
	require.NoError(t, os.Chmod(path, 0))
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("current user can read files with mode 000")
	} else {
		require.ErrorIs(t, err, fs.ErrPermission)
	}

	diff, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	assert.NotContains(t, diff, "blocked")
	assert.Contains(t, diff, "+visible")
}

func TestGetDirtyDiffUntrackedPaths(t *testing.T) {
	for _, name := range []string{"-", " script", "script ", "café", "tab\tname", "line\nbreak", "a\\b", "a\"b", "bad\xff", ":(glob)*"} {
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS == "windows" && name != "-" && name != " script" && name != "café" {
				t.Skip("invalid Windows filename")
			}
			repo := NewTestRepoWithCommit(t)
			err := os.WriteFile(filepath.Join(repo.Dir, name), []byte("exact"), 0o644)
			if !utf8.ValidString(name) && errors.Is(err, syscall.EILSEQ) {
				t.Skipf("filesystem rejects invalid UTF-8 filenames: %v", err)
			}
			require.NoError(t, err)
			diff, err := GetDirtyDiff(repo.Dir)
			require.NoError(t, err)
			repo.Run("add", ".")
			assert.Equal(t, repo.Run("diff", "--cached")+"\n", diff)

			repo.Run("reset", "--quiet")
			repo.WriteFile("ordinary", "ordinary\n")
			diff, err = GetDirtyDiff(repo.Dir)
			require.NoError(t, err)
			repo.Run("add", ".")
			assert.Equal(t, repo.Run("diff", "--cached")+"\n", diff)
		})
	}
	if runtime.GOOS != "windows" {
		repo := NewTestRepoWithCommit(t)
		repo.WriteFile("script", "plain\n")
		repo.WriteFile("script ", "spaced")
		diff, err := GetDirtyDiff(repo.Dir)
		require.NoError(t, err)
		repo.Run("add", ".")
		assert.Equal(t, repo.Run("diff", "--cached")+"\n", diff)
	}
}

func TestGetDirtyDiffSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires symlinks")
	}
	repo := NewTestRepoWithCommit(t)
	repo.CommitFile("target", "private contents\n", "add target")
	require.NoError(t, os.Symlink("target", filepath.Join(repo.Dir, "link")))
	diff, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, diff, "new file mode 120000\n")
	assert.Contains(t, diff, "+target\n")
	assert.NotContains(t, diff, "private contents")
}

func TestGetDirtyDiffSymlinkToDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires symlinks")
	}
	repo := NewTestRepoWithCommit(t)
	target := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(target, "null"), []byte("private contents\n"), 0o644))
	require.NoError(t, os.Symlink(target, filepath.Join(repo.Dir, "link")))

	diff, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, diff, "diff --git a/link b/link\nnew file mode 120000\n")
	assert.Contains(t, diff, "+"+target+"\n")
	assert.NotContains(t, diff, "private contents")
}

func TestGetDirtyDiffSparseCheckout(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	repo.Run("sparse-checkout", "set", "kept")
	repo.WriteFile("outside/new.txt", "outside cone\n")

	diff, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, diff, "+outside cone")
}

func TestGetDirtyDiffLinkedWorktree(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			repo := &TestRepo{T: t, Dir: t.TempDir()}
			repo.Run("init", "--object-format="+format)
			repo.Run("-c", "user.name=Test", "-c", "user.email=test@example.com",
				"commit", "--allow-empty", "-m", "initial")
			worktree := repo.AddWorktree("linked")
			worktree.WriteFile("new.txt", "from worktree\n")

			diff, err := GetDirtyDiff(worktree.Dir)
			require.NoError(t, err)
			assert.Contains(t, diff, "+from worktree")
			assert.Equal(t, "?? new.txt", strings.TrimSpace(worktree.Run("status", "--porcelain")))
		})
	}
}

func TestGetDirtyDiffReadOnlyObjects(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix modes")
	}
	repo := NewTestRepoWithCommit(t)
	repo.WriteFile("new.txt", "content\n")
	// Staging uses a temporary object directory backed by alternates, so a
	// read-only .git/objects directory never blocks dirty diffs or gets written.
	objects := filepath.Join(repo.Dir, ".git", "objects", "e6")
	require.NoError(t, os.MkdirAll(objects, 0o755))
	require.NoError(t, os.Chmod(objects, 0o555))
	t.Cleanup(func() { assert.NoError(t, os.Chmod(objects, 0o755)) })
	if f, err := os.CreateTemp(objects, "probe"); err == nil {
		require.NoError(t, f.Close())
		require.NoError(t, os.Remove(f.Name()))
		t.Skip("current user can write to read-only directories")
	}

	diff, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, diff, "+content")
}

func TestGetDirtyDiffModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix modes and symlinks")
	}
	for _, mode := range []string{"true", "false"} {
		t.Run(mode, func(t *testing.T) {
			repo := NewTestRepoWithCommit(t)
			repo.Run("config", "core.filemode", mode)
			repo.WriteFile("empty", "")
			repo.WriteFile("script", "run\n")
			repo.WriteFile("binary", "a\x00b")
			for _, name := range []string{"script", "binary"} {
				require.NoError(t, os.Chmod(filepath.Join(repo.Dir, name), 0o755))
			}
			require.NoError(t, os.Symlink("script", filepath.Join(repo.Dir, "link")))
			diff, err := GetDirtyDiff(repo.Dir)
			require.NoError(t, err)
			repo.Run("add", ".")
			assert.Equal(t, repo.Run("diff", "--cached")+"\n", diff)
		})
	}
}

func TestGetDirtyDiffSHA256NoCommits(t *testing.T) {
	repo := &TestRepo{T: t, Dir: t.TempDir()}
	repo.Run("init", "--object-format=sha256")
	repo.WriteFile("new.txt", "staged content\n")
	repo.Run("add", "new.txt")

	diff, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	assert.Contains(t, diff, "+staged content")
}

func TestGetDirtyDiffNoCommits(t *testing.T) {
	repo := NewTestRepo(t)

	repo.WriteFile("newfile.txt", "content\n")
	repo.Run("add", ".")

	repo.WriteFile("untracked.txt", "untracked\n")

	diff, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err, "GetDirtyDiff failed on repo with no commits: %v", err)
	assert.Contains(t, diff, "newfile.txt", "expected diff to contain newfile.txt (staged)")
	assert.Contains(t, diff, "untracked.txt", "expected diff to contain untracked file marker")
}

func TestGetDirtyDiffStagedThenDeleted(t *testing.T) {
	repo := NewTestRepo(t)

	repo.WriteFile("staged.txt", "staged content\n")
	repo.Run("add", "staged.txt")

	err := os.Remove(filepath.Join(repo.Dir, "staged.txt"))
	require.NoError(t, err, "failed to remove staged.txt")

	diff, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err, "GetDirtyDiff failed: %v", err)
	assert.Contains(t, diff, "staged.txt", "expected diff to contain staged.txt (staged but deleted from working tree)")
	assert.Contains(t, diff, "staged content", "expected staged diff to include content")
}

func TestGetDirtyFilesChanged(t *testing.T) {
	t.Run("includes excluded dependency metadata", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.WriteFile("package-lock.json", "lock\n")
		repo.WriteFile("go.sum", "sum\n")

		files, err := GetDirtyFilesChanged(repo.Dir)
		require.NoError(t, err)
		assert.Contains(t, files, "go.sum")
		assert.Contains(t, files, "package-lock.json")
	})

	t.Run("expands untracked directories", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.WriteFile("frontend/package-lock.json", "lock\n")
		repo.WriteFile("frontend/src/index.js", "console.log('x')\n")

		files, err := GetDirtyFilesChanged(repo.Dir)
		require.NoError(t, err)
		assert.Contains(t, files, "frontend/package-lock.json")
		assert.Contains(t, files, "frontend/src/index.js")
		assert.NotContains(t, files, "frontend/")
	})

	t.Run("preserves literal paths", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.Run("config", "core.quotepath", "true")
		repo.WriteFile("café/old.go", "package example\n")
		repo.WriteFile("café/modified.go", "package example\n")
		repo.CommitAll("add source")
		repo.Run("mv", "café/old.go", "café/new.go")
		repo.WriteFile("café/modified.go", "package example\nvar Changed = true\n")
		repo.WriteFile("café/untracked.go", "package example\n")

		files, err := GetDirtyFilesChanged(repo.Dir)
		require.NoError(t, err)
		assert.Equal(t, []string{
			"café/modified.go", "café/new.go", "café/old.go", "café/untracked.go",
		}, files)
	})

	t.Run("preserves special characters", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows filenames cannot contain quotes or newlines")
		}
		repo := NewTestRepoWithCommit(t)
		names := []string{" leading.go", "arrow -> name.go", "line\nbreak.go", "quote\".go", "trailing.go "}
		for _, name := range names {
			repo.WriteFile(name, "package example\n")
		}

		files, err := GetDirtyFilesChanged(repo.Dir)
		require.NoError(t, err)
		assert.Equal(t, names, files)
	})
}

func TestFormatExcludeArgs(t *testing.T) {
	assert.Nil(t, FormatExcludeArgs(nil))
	assert.Nil(t, FormatExcludeArgs([]string{}))

	// Plain names get both file and directory forms
	assert.Equal(t,
		[]string{
			":(exclude,glob)**/foo.lock",
			":(exclude,glob)**/foo.lock/**",
			":(exclude,glob)**/*.min.js",
			":(exclude,glob)**/*.min.js/**",
		},
		FormatExcludeArgs([]string{"foo.lock", "*.min.js"}),
	)

	// Patterns with path separators get both exact and subtree forms
	assert.Equal(t,
		[]string{
			":(exclude,glob)vendor/dist",
			":(exclude,glob)vendor/dist/**",
		},
		FormatExcludeArgs([]string{"vendor/dist"}),
	)

	// Whitespace-only patterns are skipped
	assert.Equal(t,
		[]string{
			":(exclude,glob)**/keep",
			":(exclude,glob)**/keep/**",
		},
		FormatExcludeArgs([]string{" ", "keep", "  "}),
	)

	// Leading slash = root-anchored (no **/ prefix)
	assert.Equal(t,
		[]string{
			":(exclude,glob)vendor",
			":(exclude,glob)vendor/**",
		},
		FormatExcludeArgs([]string{"/vendor"}),
	)

	// Trailing slash = directory only, so no exact-name form
	assert.Equal(t,
		[]string{
			":(exclude,glob)build/",
			":(exclude,glob)**/build/**",
			":(exclude,glob)vendor/",
			":(exclude,glob)vendor/**",
			":(exclude,glob)vendor/dist/",
			":(exclude,glob)vendor/dist/**",
		},
		FormatExcludeArgs([]string{"build/", "/vendor/", "vendor/dist/"}),
	)
}

func TestTrailingSlashExcludesSubmodule(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	first := repo.HeadSHA()
	repo.Run("update-index", "--add", "--cacheinfo", "160000,"+first+",vendor/dep")
	repo.Run("commit", "-m", "add submodule")
	second := repo.HeadSHA()
	repo.Run("update-index", "--cacheinfo", "160000,"+second+",vendor/dep")
	repo.WriteFile("x", "x\n")
	repo.Run("add", "x")
	repo.Run("commit", "-m", "bump submodule")

	for _, pattern := range []string{"vendor/dep/", "/vendor/dep/", "vendor/"} {
		paths, err := DiffPathsCtx(t.Context(), repo.Dir, repo.HeadSHA(), ReviewPathspecArgs(pattern))
		require.NoError(t, err)
		assert.Equal(t, []string{"x"}, paths, "pattern %q", pattern)
	}
}

func TestReviewDiffsIgnoreForcedColor(t *testing.T) {
	repo := NewTestRepo(t)
	repo.Run("config", "color.diff", "always")
	repo.WriteFile("notes.txt", "old\n")
	repo.CommitAll("base")
	repo.WriteFile("notes.txt", "new\n")

	dirty, err := GetDirtyDiff(repo.Dir)
	require.NoError(t, err)
	repo.CommitAll("change notes")
	commit, err := GetDiffCtx(t.Context(), repo.Dir, "HEAD")
	require.NoError(t, err)
	rangeDiff, err := GetRangeDiffCtx(t.Context(), repo.Dir, "HEAD~1..HEAD")
	require.NoError(t, err)

	for _, diff := range []string{dirty, commit, rangeDiff} {
		assert.NotContains(t, diff, "\x1b")
		assert.Contains(t, diff, "\n-old\n+new\n")
	}

	patchID := GetPatchID(repo.Dir, "HEAD")
	require.NotEmpty(t, patchID)
	repo.Run("config", "color.diff", "never")
	assert.Equal(t, GetPatchID(repo.Dir, "HEAD"), patchID)
}

func TestGetDiffExcludes(t *testing.T) {
	tests := []struct {
		name        string
		files       map[string]string
		secondFiles map[string]string
		extra       []string
		checkCommit bool
		checkRange  bool
		contains    []string
		notContains []string
	}{
		{
			name: "extra excludes",
			files: map[string]string{
				"keep.txt":    "keep\n",
				"custom.lock": "lockdata\n",
			},
			extra:       []string{"custom.lock"},
			checkCommit: true,
			contains:    []string{"keep.txt"},
			notContains: []string{"custom.lock"},
		},
		{
			name: "dependency metadata bodies in range",
			files: map[string]string{
				"frontend/package.json":      `{"dependencies":{"react":"18.2.0"}}` + "\n",
				"frontend/package-lock.json": `{"packages":{"":{"dependencies":{"react":"18.2.0"}}}}` + "\n",
				"go.mod":                     "module example.com/app\n\nrequire github.com/jackc/pgx/v5 v5.9.0\n",
				"go.sum":                     "github.com/jackc/pgx/v5 v5.9.0 h1:old\n",
			},
			secondFiles: map[string]string{
				"frontend/package.json":      `{"dependencies":{"react":"18.3.1"}}` + "\n",
				"frontend/package-lock.json": `{"packages":{"":{"dependencies":{"react":"18.3.1"}}}}` + "\n",
				"go.mod":                     "module example.com/app\n\nrequire github.com/jackc/pgx/v5 v5.10.0\n",
				"go.sum":                     "github.com/jackc/pgx/v5 v5.10.0 h1:new\n",
			},
			checkRange:  true,
			contains:    []string{"frontend/package.json", "go.mod"},
			notContains: []string{"frontend/package-lock.json", "go.sum"},
		},
		{
			name: "nested files",
			files: map[string]string{
				"keep.txt":                 "keep\n",
				"sub/.cache/generated.txt": "nested builtin\n",
				"sub/deep/custom.lock":     "nested custom\n",
			},
			extra:       []string{"custom.lock"},
			checkCommit: true,
			contains:    []string{"keep.txt"},
			notContains: []string{".cache/generated.txt", "custom.lock"},
		},
		{
			name: "generated files retain kata bindings",
			files: map[string]string{
				".beads/notes.md":  "beads\n",
				".gocache/object":  "cache\n",
				".cache/object":    "cache\n",
				".kata.local.toml": "[server]\nurl = \"http://x\"\n",
				".kata.toml":       "[project]\nname = \"demo\"\n",
				"keep.txt":         "keep\n",
			},
			checkCommit: true,
			checkRange:  true,
			contains:    []string{"keep.txt", ".kata.toml", ".kata.local.toml"},
			notContains: []string{".beads/", ".gocache/", ".cache/"},
		},
		{
			name: "slashed directory",
			files: map[string]string{
				"keep.txt":                 "keep\n",
				"vendor/dist/bundle.js":    "bundled\n",
				"vendor/dist/deep/util.js": "util\n",
			},
			extra:       []string{"vendor/dist"},
			checkCommit: true,
			checkRange:  true,
			contains:    []string{"keep.txt"},
			notContains: []string{"bundle.js", "util.js"},
		},
	}

	assertDiff := func(t *testing.T, diff string, contains, notContains []string) {
		t.Helper()
		for _, want := range contains {
			assert.Contains(t, diff, want)
		}
		for _, unwanted := range notContains {
			assert.NotContains(t, diff, unwanted)
		}
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := NewTestRepoWithCommit(t)
			for p, content := range tt.files {
				repo.WriteFile(p, content)
			}
			repo.CommitAll("add files")
			if len(tt.secondFiles) > 0 {
				for p, content := range tt.secondFiles {
					repo.WriteFile(p, content)
				}
				repo.CommitAll("update files")
			}

			if tt.checkCommit {
				diff, err := GetDiff(repo.Dir, repo.HeadSHA(), tt.extra...)
				require.NoError(t, err)
				assertDiff(t, diff, tt.contains, tt.notContains)
			}
			if tt.checkRange {
				diff, err := GetRangeDiffCtx(t.Context(), repo.Dir, "HEAD~1..HEAD", tt.extra...)
				require.NoError(t, err)
				assertDiff(t, diff, tt.contains, tt.notContains)
			}
		})
	}
}

func TestGetDirtyDiffExcludesUntrackedFiles(t *testing.T) {
	t.Run("plain directory exclude", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.WriteFile("new.go", "package main\n")
		repo.WriteFile("vendor/dep.go", "vendored\n")
		repo.WriteFile("vendor/sub/util.go", "util\n")

		diff, err := GetDirtyDiff(repo.Dir, "vendor")
		require.NoError(t, err)
		assert.Contains(t, diff, "new.go")
		assert.NotContains(t, diff, "vendor/dep.go")
		assert.NotContains(t, diff, "vendor/sub/util.go")
	})

	t.Run("dependency metadata bodies are excluded", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.WriteFile("keep.go", "package main\n")
		repo.WriteFile("sub/uv.lock", "lock\n")
		repo.WriteFile("package-lock.json", "lock\n")
		repo.WriteFile("deep/Cargo.lock", "lock\n")
		repo.WriteFile("sub/cargo.lock", "lock\n")
		repo.WriteFile("go.sum", "sum\n")

		diff, err := GetDirtyDiff(repo.Dir)
		require.NoError(t, err)
		assert.Contains(t, diff, "keep.go")
		assert.NotContains(t, diff, "uv.lock")
		assert.NotContains(t, diff, "package-lock.json")
		assert.NotContains(t, diff, "Cargo.lock")
		assert.NotContains(t, diff, "cargo.lock")
		assert.NotContains(t, diff, "go.sum")
	})

	t.Run("basename glob pattern", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.WriteFile("keep.js", "ok\n")
		repo.WriteFile("app.min.js", "minified\n")
		repo.WriteFile("sub/lib.min.js", "nested\n")

		diff, err := GetDirtyDiff(repo.Dir, "*.min.js")
		require.NoError(t, err)
		assert.Contains(t, diff, "keep.js")
		assert.NotContains(t, diff, "app.min.js")
		assert.NotContains(t, diff, "lib.min.js")
	})

	t.Run("slashed rooted pattern", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.WriteFile("keep.txt", "ok\n")
		repo.WriteFile("vendor/dist/bundle.js", "bundled\n")
		repo.WriteFile("vendor/dist/deep/util.js", "util\n")

		diff, err := GetDirtyDiff(repo.Dir, "vendor/dist")
		require.NoError(t, err)
		assert.Contains(t, diff, "keep.txt")
		assert.NotContains(t, diff, "bundle.js")
		assert.NotContains(t, diff, "util.js")
	})
}

func TestIsWorkingTreeClean(t *testing.T) {
	t.Run("clean tree returns true", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		require.True(t, IsWorkingTreeClean(repo.Dir), "expected clean tree for clean tree case")
	})

	t.Run("dirty tree with modified file returns false", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		repo.WriteFile("initial.txt", "modified")

		require.False(t, IsWorkingTreeClean(repo.Dir), "expected modified file to make tree dirty")
	})

	t.Run("dirty tree with untracked file returns false", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		repo.WriteFile("untracked.txt", "untracked")

		require.False(t, IsWorkingTreeClean(repo.Dir), "expected untracked file to make tree dirty")
	})
}

func TestResetWorkingTree(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	repo.WriteFile("staged.txt", "staged")
	repo.Run("add", ".")
	repo.WriteFile("initial.txt", "modified")
	repo.WriteFile("untracked.txt", "untracked")

	require.NoError(t, ResetWorkingTree(repo.Dir))

	assert.True(t, IsWorkingTreeClean(repo.Dir))
	content, err := os.ReadFile(filepath.Join(repo.Dir, "initial.txt"))
	require.NoError(t, err)
	assert.Equal(t, "initial content", string(content))
	assert.NoFileExists(t, filepath.Join(repo.Dir, "staged.txt"))
	assert.NoFileExists(t, filepath.Join(repo.Dir, "untracked.txt"))
}

func TestUpstreamIsTrunk(t *testing.T) {
	t.Run("trunk-named upstream matches", func(t *testing.T) {
		repo := newMainRepo(t)
		head := repo.HeadSHA()
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", head)
		repo.SetSymbolicRef("refs/remotes/origin/HEAD", "refs/remotes/origin/main")
		repo.SetBranchUpstream("main", "origin", "main")

		assert.True(t, UpstreamIsTrunk(repo.Dir, "HEAD"))
	})

	t.Run("self-counterpart upstream does not match", func(t *testing.T) {
		repo := newMainRepo(t)
		mainHead := repo.HeadSHA()
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", mainHead)
		repo.SetSymbolicRef("refs/remotes/origin/HEAD", "refs/remotes/origin/main")
		repo.CheckoutNewBranch("feature")
		featureHead := repo.HeadSHA()
		repo.SetRef("refs/remotes/origin/feature", featureHead)
		repo.SetBranchUpstream("feature", "origin", "feature")

		// feature tracks origin/feature (its own remote counterpart) — not trunk.
		assert.False(t, UpstreamIsTrunk(repo.Dir, "HEAD"))
	})

	t.Run("multi-remote trunk matches", func(t *testing.T) {
		// Fork workflow: local main tracks upstream/main while the default
		// branch is origin/main. Both refs strip to "main" → trunk.
		repo := newMainRepo(t)
		head := repo.HeadSHA()
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", head)
		repo.SetSymbolicRef("refs/remotes/origin/HEAD", "refs/remotes/origin/main")
		repo.AddRemote("upstream", "/dev/null")
		repo.SetRef("refs/remotes/upstream/main", head)
		repo.SetBranchUpstream("main", "upstream", "main")

		assert.True(t, UpstreamIsTrunk(repo.Dir, "HEAD"))
	})

	t.Run("missing trunk ref remains a trunk candidate without a configured remote", func(t *testing.T) {
		repo := newMainRepo(t)
		repo.CheckoutNewBranch("feature")
		// The remote may have been removed as well as the tracking ref.
		repo.SetBranchUpstream("feature", "upstream", "main")

		assert.True(t, UpstreamIsTrunk(repo.Dir, "HEAD"))
	})

	t.Run("missing PR head is not a trunk candidate", func(t *testing.T) {
		repo := newMainRepo(t)
		repo.CheckoutNewBranch("feature")
		repo.SetBranchUpstream("feature", "origin", "feature")
		repo.Run("config", "branch.feature.merge", "refs/pull/123/head")

		assert.False(t, UpstreamIsTrunk(repo.Dir, "HEAD"))
	})

	t.Run("returns false when no upstream is configured", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		assert.False(t, UpstreamIsTrunk(repo.Dir, "HEAD"))
	})

	t.Run("returns false when default branch cannot be detected", func(t *testing.T) {
		// Branch tracks some upstream, but origin/HEAD and main/master are
		// all missing so GetDefaultBranch fails.
		repo := NewTestRepo(t)
		repo.SetHeadBranch("trunk")
		repo.CommitFile("file.txt", "content", "initial")
		head := repo.HeadSHA()
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/trunk", head)
		repo.SetBranchUpstream("trunk", "origin", "trunk")

		assert.False(t, UpstreamIsTrunk(repo.Dir, "HEAD"))
	})

	t.Run("feature branch whose leaf matches default is not trunk", func(t *testing.T) {
		// Regression: a feature branch tracking e.g. origin/team/main has
		// last path segment "main" and would wrongly match the default
		// leaf. UpstreamIsTrunk must compare the full branch name after
		// stripping the configured remote prefix, not just the leaf.
		repo := newMainRepo(t)
		head := repo.HeadSHA()
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", head)
		repo.SetSymbolicRef("refs/remotes/origin/HEAD", "refs/remotes/origin/main")
		// Simulate a feature branch whose remote-tracking ref ends in "main"
		// but isn't trunk.
		repo.SetRef("refs/remotes/origin/team/main", head)
		repo.CheckoutNewBranch("team/main")
		repo.SetBranchUpstream("team/main", "origin", "team/main")

		assert.False(t, UpstreamIsTrunk(repo.Dir, "HEAD"),
			"branch tracking origin/team/main is not trunk — its branch part is team/main, not main")
	})

	t.Run("accepts refs/heads/-qualified branch refs", func(t *testing.T) {
		// Regression: callers that pass a fully-qualified ref (e.g.,
		// "refs/heads/feature" or output of ResolveSHA) must still hit
		// the branch.<name>.* config keys after the prefix is stripped.
		repo := newMainRepo(t)
		head := repo.HeadSHA()
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", head)
		repo.SetSymbolicRef("refs/remotes/origin/HEAD", "refs/remotes/origin/main")
		repo.SetBranchUpstream("main", "origin", "main")

		assert.True(t, UpstreamIsTrunk(repo.Dir, "refs/heads/main"),
			"refs/heads/-qualified ref should resolve to the same branch config as 'HEAD'")
	})

	t.Run("local-branch upstream is not trunk even if its name matches default", func(t *testing.T) {
		// Regression: a branch can track a local branch via
		// branch.<name>.remote = ".". If the tracked local branch is
		// literally named "origin/main" in a repo whose default is
		// origin/main, stripRemotePrefix would normalize both to "main"
		// and misclassify the local upstream as trunk. The namespace
		// check (refs/heads/... vs refs/remotes/...) must reject the
		// local-branch upstream.
		repo := newMainRepo(t)
		head := repo.HeadSHA()
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", head)
		repo.SetSymbolicRef("refs/remotes/origin/HEAD", "refs/remotes/origin/main")
		// Local branch literally named "origin/main".
		repo.SetRef("refs/heads/origin/main", head)
		// New branch whose upstream is the LOCAL "origin/main", via remote=".".
		repo.CheckoutNewBranch("pinned", head)
		repo.SetBranchUpstream("pinned", ".", "origin/main")

		assert.False(t, UpstreamIsTrunk(repo.Dir, "HEAD"),
			"local-branch upstream named origin/main must not be classified as trunk")
	})
}

func TestIsOnBaseBranch(t *testing.T) {
	t.Run("matches bare local name", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		assert.True(t, IsOnBaseBranch(repo.Dir, "main", "main"))
		assert.False(t, IsOnBaseBranch(repo.Dir, "feature", "main"))
	})

	t.Run("matches origin-prefixed ref", func(t *testing.T) {
		repo := newMainRepo(t)
		head := repo.HeadSHA()
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", head)

		assert.True(t, IsOnBaseBranch(repo.Dir, "main", "origin/main"))
		assert.False(t, IsOnBaseBranch(repo.Dir, "feature", "origin/main"))
	})

	t.Run("matches non-origin remote prefix", func(t *testing.T) {
		repo := newMainRepo(t)
		head := repo.HeadSHA()
		repo.AddRemote("upstream", "/dev/null")
		repo.SetRef("refs/remotes/upstream/main", head)

		assert.True(t, IsOnBaseBranch(repo.Dir, "main", "upstream/main"))
		assert.False(t, IsOnBaseBranch(repo.Dir, "feature", "upstream/main"))
	})

	t.Run("does not strip slash when no matching remote-tracking ref", func(t *testing.T) {
		// feature/foo is a local branch, not origin/main style. Even when a
		// remote named "feature" is configured, we must not treat base
		// "feature/foo" as if it were a remote-tracking ref and strip the
		// prefix — that would falsely match a local branch named "foo".
		repo := newMainRepo(t)
		repo.AddRemote("feature", "/dev/null")
		repo.CheckoutNewBranch("feature/foo")
		repo.CommitFile("b.txt", "b", "work")
		repo.CheckoutNewBranch("foo", "main")

		// Current branch "foo" vs base "feature/foo" — refs/remotes/feature/foo
		// does not exist, so the prefix must not be stripped.
		assert.False(t, IsOnBaseBranch(repo.Dir, "foo", "feature/foo"))
		// And the real "on-base" case for a local branch with a slash still works.
		assert.True(t, IsOnBaseBranch(repo.Dir, "feature/foo", "feature/foo"))
	})

	t.Run("empty current branch does not match", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		assert.False(t, IsOnBaseBranch(repo.Dir, "", "main"))
	})

	t.Run("multi-slash remote name strips full prefix", func(t *testing.T) {
		// A remote named "company/fork" produces tracking refs under
		// refs/remotes/company/fork/<branch>. Stripping only the first
		// slash ("company/") would leave "fork/main" and wrongly match
		// a local branch of that name. The full remote prefix
		// "company/fork/" must be stripped to yield "main".
		repo := newMainRepo(t)
		head := repo.HeadSHA()
		repo.AddRemote("company/fork", "/dev/null")
		repo.SetRef("refs/remotes/company/fork/main", head)

		assert.True(t, IsOnBaseBranch(repo.Dir, "main", "company/fork/main"),
			"current=main on base=company/fork/main must strip full remote prefix")
		assert.False(t, IsOnBaseBranch(repo.Dir, "fork/main", "company/fork/main"),
			"current=fork/main must not falsely match after a single-slash strip")
	})

	t.Run("pathological local branch named like remote tracking does not equality-match", func(t *testing.T) {
		// Regression: the raw equality fast-path would treat a local branch
		// named "origin/main" as "already on base" when base was the
		// remote-tracking ref of the same short name. The two are distinct
		// refs in different namespaces; when both exist, the guardrail
		// must refuse to match rather than assume they're the same.
		repo := newMainRepo(t)
		head := repo.HeadSHA()
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", head)
		// Create a local branch literally named "origin/main" so both
		// refs/heads/origin/main AND refs/remotes/origin/main resolve.
		repo.SetRef("refs/heads/origin/main", head)

		assert.False(t, IsOnBaseBranch(repo.Dir, "origin/main", "origin/main"),
			"ambiguous name in both refs/heads and refs/remotes must not match")
	})

	t.Run("origin-prefixed local branch without remote ref is not base", func(t *testing.T) {
		// Regression: the legacy LocalBranchName shortcut stripped "origin/"
		// unconditionally, so a local branch literally named "origin/foo"
		// (no refs/remotes/origin/foo) made currentBranch "foo" appear
		// "already on base origin/foo". That would wrongly block
		// review --branch / refine on a perfectly valid feature branch.
		repo := newMainRepo(t)
		// Create a local branch literally named "origin/foo" — no remote involved.
		repo.SetRef("refs/heads/origin/foo", repo.HeadSHA())

		assert.False(t, IsOnBaseBranch(repo.Dir, "foo", "origin/foo"),
			"local branch origin/foo without a remote-tracking ref must not match 'foo'")
		assert.True(t, IsOnBaseBranch(repo.Dir, "origin/foo", "origin/foo"),
			"exact-name match still works")
	})

	t.Run("ambiguous slash-containing base refuses to match", func(t *testing.T) {
		// Pathological case: both refs/heads/feature/foo and
		// refs/remotes/feature/foo exist. The caller's intent is unclear
		// (local branch or remote-tracking?), so the safe response is to
		// refuse to match either way. The downstream merge-base / range
		// check will surface any real "nothing to review" condition.
		repo := newMainRepo(t)
		head := repo.HeadSHA()
		repo.AddRemote("feature", "/dev/null")
		repo.SetRef("refs/heads/feature/foo", head)
		repo.SetRef("refs/remotes/feature/foo", head)

		assert.False(t, IsOnBaseBranch(repo.Dir, "foo", "feature/foo"),
			"ambiguous ref must not be stripped")
		assert.False(t, IsOnBaseBranch(repo.Dir, "feature/foo", "feature/foo"),
			"ambiguous ref must not equality-match either")
	})
}

func TestGetRangeFilesChanged(t *testing.T) {
	repo := NewTestRepo(t)
	repo.Run("symbolic-ref", "HEAD", "refs/heads/main")
	repo.CommitFile("base.txt", "base", "base commit")
	baseSHA := repo.HeadSHA()

	repo.Run("checkout", "-b", "feature")
	repo.CommitFile("new.go", "package main", "add go file")
	repo.CommitFile("docs.md", "# Docs", "add docs")
	repo.CommitFile("config.yml", "key: val", "add config")

	t.Run("returns changed files in range", func(t *testing.T) {
		files, err := GetRangeFilesChangedCtx(t.Context(), repo.Dir, baseSHA+"..HEAD")
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"new.go", "docs.md", "config.yml"}, files)
	})

	t.Run("empty range returns nil", func(t *testing.T) {
		files, err := GetRangeFilesChangedCtx(t.Context(), repo.Dir, "HEAD..HEAD")
		require.NoError(t, err)
		assert.Empty(t, files)
	})
}

func TestCreateCommitWithOptions(t *testing.T) {
	t.Run("author", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.WriteFile("new.txt", "content")

		sha, err := CreateCommitWithOptions(t.Context(), repo.Dir, "commit with author", CommitOptions{
			Author: "Fix Author <fix-author@example.com>",
		})
		require.NoError(t, err)
		assert.NotEmpty(t, sha)
		assert.Equal(t, "Fix Author <fix-author@example.com>", repo.Run("show", "-s", "--format=%an <%ae>", "HEAD"))
	})

	t.Run("co-authors", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.WriteFile("new.txt", "content")

		_, err := CreateCommitWithOptions(t.Context(), repo.Dir, "commit with trailers", CommitOptions{
			CoAuthors: []string{
				"Reviewer One <one@example.com>",
				"Reviewer Two <two@example.com>",
			},
		})
		require.NoError(t, err)

		body := repo.Run("show", "-s", "--format=%B", "HEAD")
		assert.Contains(t, body, "Co-authored-by: Reviewer One <one@example.com>")
		assert.Contains(t, body, "Co-authored-by: Reviewer Two <two@example.com>")
	})

	t.Run("unsupported trailer error", func(t *testing.T) {
		stderr := "error: unknown option `trailer'\nusage: git commit [<options>] [--] <pathspec>..."
		assert.True(t, IsUnsupportedCommitTrailerError(stderr))
		assert.False(t, IsUnsupportedCommitTrailerError("error: bad revision 'trailer'"))
	})

	t.Run("executable hook receives repo PWD", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("direct binary hooks without .exe are not portable on Windows")
		}
		repo := NewTestRepoWithCommit(t)
		t.Setenv("PWD", t.TempDir())
		t.Setenv("ROBOREV_GIT_HOOK_PWD_HELPER", "1")
		installSelfAsHook(t, repo.Dir, "pre-commit")

		repo.WriteFile("pwd.txt", "content")
		sha, err := CreateCommitWithOptions(t.Context(), repo.Dir, "commit with pwd hook", CommitOptions{})
		require.NoError(t, err)
		assert.Equal(t, sha, repo.HeadSHA())
	})
}

func TestCreateCommitErrors(t *testing.T) {
	tests := []struct {
		name           string
		setup          func(t *testing.T, repo *TestRepo)
		opts           CommitOptions
		wantHookFailed bool
		wantErrContain string
	}{
		{
			name: "pre-commit hook output",
			setup: func(_ *testing.T, repo *TestRepo) {
				repo.InstallHook("pre-commit", "#!/bin/sh\necho 'error: trailing whitespace on line 42' >&2\nexit 1\n")
				repo.WriteFile("new.txt", "content")
				repo.Run("add", "new.txt")
			},
			wantHookFailed: true,
			wantErrContain: "trailing whitespace on line 42",
		},
		{
			name: "pre-commit hook failure with options",
			setup: func(_ *testing.T, repo *TestRepo) {
				repo.InstallHook("pre-commit", "#!/bin/sh\necho 'hook failed with options' >&2\nexit 1\n")
				repo.WriteFile("new.txt", "content")
			},
			opts:           CommitOptions{Author: "Fix Author <fix-author@example.com>"},
			wantHookFailed: true,
		},
		{
			name: "nothing to commit is not hook failure",
			setup: func(_ *testing.T, repo *TestRepo) {
				repo.InstallHook("pre-commit", "#!/bin/sh\nexit 0\n")
			},
			wantHookFailed: false,
		},
		{
			name: "commit-msg hook rejection",
			setup: func(_ *testing.T, repo *TestRepo) {
				repo.InstallHook("commit-msg", "#!/bin/sh\necho 'bad commit message format' >&2\nexit 1\n")
				repo.WriteFile("new.txt", "content")
				repo.Run("add", "new.txt")
			},
			wantHookFailed: true,
		},
		{
			name: "GPG signing failure is not hook failure",
			setup: func(t *testing.T, repo *TestRepo) {
				repo.Run("config", "commit.gpgsign", "true")
				dummyGPG := filepath.Join(repo.Dir, "fail-gpg")
				if runtime.GOOS == "windows" {
					dummyGPG += ".bat"
					repo.WriteFile("fail-gpg.bat", "@echo off\nexit /b 1\n")
				} else {
					repo.WriteFile("fail-gpg", "#!/bin/sh\nexit 1\n")
					require.NoError(t, os.Chmod(dummyGPG, 0o755))
				}
				repo.Run("config", "gpg.program", dummyGPG)
				repo.Run("config", "user.signingkey", "DEADBEEF00000000")
				repo.WriteFile("new.txt", "content")
				repo.Run("add", "new.txt")
			},
			wantHookFailed: false,
		},
		{
			name: "hook failed probe preserves env-only identity",
			setup: func(t *testing.T, repo *TestRepo) {
				repo.Run("config", "--unset", "user.name")
				repo.Run("config", "--unset", "user.email")
				realGit, err := exec.LookPath("git")
				require.NoError(t, err, "locate real git")
				wrapperDir := t.TempDir()
				writeGitDryRunIdentityProbeWrapper(t, wrapperDir)
				t.Setenv("REAL_GIT", realGit)
				t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				t.Setenv("HOME", t.TempDir())
				t.Setenv("USERPROFILE", t.TempDir())
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				t.Setenv("GIT_AUTHOR_NAME", "Env Author")
				t.Setenv("GIT_AUTHOR_EMAIL", "env-author@example.com")
				t.Setenv("GIT_COMMITTER_NAME", "Env Committer")
				t.Setenv("GIT_COMMITTER_EMAIL", "env-committer@example.com")
				repo.InstallHook("pre-commit", "#!/bin/sh\necho 'blocked by env-only identity hook' >&2\nexit 1\n")
				repo.WriteFile("new.txt", "content")
			},
			wantHookFailed: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := NewTestRepoWithCommit(t)
			tt.setup(t, repo)

			_, err := CreateCommitWithOptions(t.Context(), repo.Dir, "should fail", tt.opts)
			require.Error(t, err)
			if tt.wantErrContain != "" {
				assert.Contains(t, err.Error(), tt.wantErrContain)
			}
			var commitErr *CommitError
			require.ErrorAs(t, err, &commitErr)
			assert.Equal(t, tt.wantHookFailed, commitErr.HookFailed)
		})
	}
}

func installSelfAsHook(t *testing.T, repoDir, name string) {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(exe)
	require.NoError(t, err)

	hooksDir := filepath.Join(repoDir, ".git", "hooks")
	err = os.MkdirAll(hooksDir, 0o755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(hooksDir, name), data, 0o755)
	require.NoError(t, err)
}

func writeGitDryRunIdentityProbeWrapper(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		path := filepath.Join(dir, "git.bat")
		script := `@echo off
setlocal EnableExtensions
set is_commit=0
set is_dry_run=0
for %%A in (%*) do (
  if "%%~A"=="commit" set is_commit=1
  if "%%~A"=="--dry-run" set is_dry_run=1
)
if "%is_commit%%is_dry_run%"=="11" (
  if not "%GIT_AUTHOR_NAME%"=="" exit /b 0
  echo missing env identity in dry-run 1>&2
  exit /b 1
)
"%REAL_GIT%" %*
`
		require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
		return
	}

	path := filepath.Join(dir, "git")
	script := `#!/bin/sh
is_commit=0
is_dry_run=0
for arg do
	if [ "$arg" = "commit" ]; then
		is_commit=1
	fi
	if [ "$arg" = "--dry-run" ]; then
		is_dry_run=1
	fi
done
if [ "$is_commit$is_dry_run" = "11" ]; then
	if [ -n "$GIT_AUTHOR_NAME" ]; then
		exit 0
	fi
	echo "missing env identity in dry-run" >&2
	exit 1
fi
exec "$REAL_GIT" "$@"
`
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
}

func TestCreateCommitPreservesIdentityEnvWhileIgnoringRepoEnv(t *testing.T) {
	tests := []struct {
		name          string
		env           func(leakedDir string) map[string]string
		wantAuthor    string
		wantCommitter string
	}{
		{
			name: "GIT_AUTHOR/COMMITTER while ignoring leaked repo env",
			env: func(leakedDir string) map[string]string {
				return map[string]string{
					"GIT_DIR":                filepath.Join(leakedDir, ".git"),
					"GIT_WORK_TREE":          leakedDir,
					"GIT_INDEX_FILE":         filepath.Join(leakedDir, ".git", "index"),
					"GIT_IMPLICIT_WORK_TREE": "0",
					"GIT_AUTHOR_NAME":        "Env Author",
					"GIT_AUTHOR_EMAIL":       "env-author@example.com",
					"GIT_COMMITTER_NAME":     "Env Committer",
					"GIT_COMMITTER_EMAIL":    "env-committer@example.com",
				}
			},
			wantAuthor:    "Env Author <env-author@example.com>",
			wantCommitter: "Env Committer <env-committer@example.com>",
		},
		{
			name: "GIT_CONFIG_COUNT while ignoring leaked repo env",
			env: func(leakedDir string) map[string]string {
				return map[string]string{
					"GIT_DIR":                filepath.Join(leakedDir, ".git"),
					"GIT_WORK_TREE":          leakedDir,
					"GIT_INDEX_FILE":         filepath.Join(leakedDir, ".git", "index"),
					"GIT_IMPLICIT_WORK_TREE": "0",
					"GIT_CONFIG_COUNT":       "3",
					"GIT_CONFIG_KEY_0":       "core.worktree",
					"GIT_CONFIG_VALUE_0":     leakedDir,
					"GIT_CONFIG_KEY_1":       "user.name",
					"GIT_CONFIG_VALUE_1":     "Config Author",
					"GIT_CONFIG_KEY_2":       "user.email",
					"GIT_CONFIG_VALUE_2":     "config-author@example.com",
				}
			},
			wantAuthor: "Config Author <config-author@example.com>",
		},
		{
			name: "GIT_CONFIG_PARAMETERS identity",
			env: func(leakedDir string) map[string]string {
				return map[string]string{
					"GIT_DIR":                filepath.Join(leakedDir, ".git"),
					"GIT_WORK_TREE":          leakedDir,
					"GIT_IMPLICIT_WORK_TREE": "0",
					"GIT_CONFIG_PARAMETERS":  "'core.worktree'='" + leakedDir + "' 'core.fileMode'= 'color.ui' 'user.name'='Param O'\\''Connor' 'user.email'='param@example.com'",
				}
			},
			wantAuthor: "Param O'Connor <param@example.com>",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := NewTestRepoWithCommit(t)
			leaked := NewTestRepoWithCommit(t)
			leakedHead := leaked.HeadSHA()

			env := tt.env(leaked.Dir)
			for k, v := range env {
				t.Setenv(k, v)
			}

			target.WriteFile("created.txt", "content")
			sha, err := CreateCommitWithOptions(t.Context(), target.Dir, "commit with env", CommitOptions{})
			require.NoError(t, err)

			// Drop the repo-redirecting variables so the assertions below
			// inspect each repository directly.
			for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_IMPLICIT_WORK_TREE"} {
				if _, ok := env[k]; ok {
					os.Unsetenv(k)
				}
			}

			assert.Equal(t, sha, target.HeadSHA())
			assert.Equal(t, leakedHead, leaked.HeadSHA(), "leaked repo env must not redirect the commit")
			assert.Equal(t, tt.wantAuthor, target.Run("show", "-s", "--format=%an <%ae>", sha))
			if tt.wantCommitter != "" {
				assert.Equal(t, tt.wantCommitter, target.Run("show", "-s", "--format=%cn <%ce>", sha))
			}
		})
	}
}

func TestCreateCommitPreservesGlobalConfigEnv(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	repo.Run("config", "--unset", "user.name")
	repo.Run("config", "--unset", "user.email")

	globalCfg := filepath.Join(t.TempDir(), "global.gitconfig")
	require.NoError(t, os.WriteFile(globalCfg, []byte("[user]\n\tname = Global Author\n\temail = global@example.com\n"), 0o644))
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	repo.WriteFile("created.txt", "content")
	sha, err := CreateCommitWithOptions(t.Context(), repo.Dir, "commit with global identity", CommitOptions{})
	require.NoError(t, err)

	assert.Equal(t, "Global Author <global@example.com>", repo.Run("show", "-s", "--format=%an <%ae>", sha))
}

func TestFilterGitCommitEnvStripsLocalEnvAndPreservesCommitIdentity(t *testing.T) {
	assert := assert.New(t)
	got := filterGitCommitEnv([]string{
		"PATH=/usr/bin",
		"GIT_DIR=/leaked/.git",
		"GIT_WORK_TREE=/leaked",
		"GIT_INDEX_FILE=/leaked/.git/index",
		"GIT_IMPLICIT_WORK_TREE=0",
		"GIT_GRAFT_FILE=/leaked/info/grafts",
		"GIT_REPLACE_REF_BASE=refs/replace/leaked",
		"GIT_INTERNAL_SUPER_PREFIX=leaked/",
		"GIT_SHALLOW_FILE=/leaked/shallow",
		"GIT_CONFIG_PARAMETERS='core.worktree'='/leaked' 'core.fileMode'= 'color.ui' 'committer.name'='Param Committer' 'committer.email'='param-committer@example.com'",
		"GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=core.worktree",
		"GIT_CONFIG_VALUE_0=/leaked",
		"GIT_CONFIG_KEY_1=user.name",
		"GIT_CONFIG_VALUE_1=Config Author",
		"GIT_CONFIG_KEY_2=user.email",
		"GIT_CONFIG_VALUE_2=config-author@example.com",
		"GIT_CONFIG_GLOBAL=/tmp/global.gitconfig",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_SSH_COMMAND=ssh -i /tmp/key",
		"GIT_AUTHOR_NAME=Env Author",
		"GIT_AUTHOR_EMAIL=env-author@example.com",
		"GIT_COMMITTER_NAME=Env Committer",
		"GIT_COMMITTER_EMAIL=env-committer@example.com",
	})
	joined := strings.Join(got, "\n")

	assert.NotContains(joined, "GIT_DIR=")
	assert.NotContains(joined, "GIT_WORK_TREE=")
	assert.NotContains(joined, "GIT_INDEX_FILE=")
	assert.NotContains(joined, "GIT_IMPLICIT_WORK_TREE=")
	assert.NotContains(joined, "GIT_GRAFT_FILE=")
	assert.NotContains(joined, "GIT_REPLACE_REF_BASE=")
	assert.NotContains(joined, "GIT_INTERNAL_SUPER_PREFIX=")
	assert.NotContains(joined, "GIT_SHALLOW_FILE=")
	assert.NotContains(joined, "GIT_CONFIG_PARAMETERS=")
	assert.NotContains(joined, "core.worktree")
	assert.Contains(joined, "GIT_AUTHOR_NAME=Env Author")
	assert.Contains(joined, "GIT_AUTHOR_EMAIL=env-author@example.com")
	assert.Contains(joined, "GIT_COMMITTER_NAME=Env Committer")
	assert.Contains(joined, "GIT_COMMITTER_EMAIL=env-committer@example.com")
	assert.Contains(joined, "GIT_CONFIG_KEY_0=user.name")
	assert.Contains(joined, "GIT_CONFIG_VALUE_0=Config Author")
	assert.Contains(joined, "GIT_CONFIG_KEY_1=user.email")
	assert.Contains(joined, "GIT_CONFIG_VALUE_1=config-author@example.com")
	assert.Contains(joined, "GIT_CONFIG_KEY_2=committer.name")
	assert.Contains(joined, "GIT_CONFIG_VALUE_2=Param Committer")
	assert.Contains(joined, "GIT_CONFIG_KEY_3=committer.email")
	assert.Contains(joined, "GIT_CONFIG_VALUE_3=param-committer@example.com")
	assert.Contains(joined, "GIT_CONFIG_COUNT=4")
	assert.Contains(joined, "GIT_CONFIG_GLOBAL=/tmp/global.gitconfig")
	assert.Contains(joined, "GIT_CONFIG_NOSYSTEM=1")
	assert.Contains(joined, "GIT_SSH_COMMAND=ssh -i /tmp/key")
}

func TestHasCommitHooksDetectsInstalledHooks(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	require.False(t, hasCommitHooks(repo.Dir), "expected pre-commit hook to be detected after install")

	repo.InstallHook("pre-commit", "#!/bin/sh\nexit 0\n")
	assert.True(t, hasCommitHooks(repo.Dir), "expected hasCommitHooks=true after installing pre-commit")
}

func TestHasCommitHooksIgnoresDirectories(t *testing.T) {
	repo := NewTestRepoWithCommit(t)

	hooksDir, err := GetHooksPath(repo.Dir)
	require.NoError(t, err)
	err = os.MkdirAll(filepath.Join(hooksDir, "pre-commit"), 0o755)
	require.NoError(t, err, "failed to create pre-commit directory")
	require.False(t, hasCommitHooks(repo.Dir), "expected directory named pre-commit not to be treated as hook file")
}

func TestIsAncestor(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	baseSHA := repo.HeadSHA()
	repo.CommitFile("second.txt", "second", "second commit")
	secondSHA := repo.HeadSHA()

	isAnc, err := IsAncestor(repo.Dir, baseSHA, secondSHA)
	require.NoError(t, err)
	assert.True(t, isAnc)

	// Git exits 1 for "no", which must not surface as an error.
	isAnc, err = IsAncestor(repo.Dir, secondSHA, baseSHA)
	require.NoError(t, err)
	assert.False(t, isAnc)

	_, err = IsAncestor(repo.Dir, strings.Repeat("bad", 13), "HEAD")
	require.Error(t, err, "a bad object must not read as \"not an ancestor\"")
}

func TestRefMatchesBranchLineage(t *testing.T) {
	matchesLineage := func(t *testing.T, repoDir, branch, headRef, ref string) bool {
		t.Helper()
		matcher, err := NewBranchLineageMatcherCtx(t.Context(), repoDir, branch, headRef)
		if err != nil {
			return false
		}
		return matcher.Matches(ref)
	}

	t.Run("feature branch excludes trunk refs and includes feature refs", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.Run("symbolic-ref", "HEAD", "refs/heads/main")
		repo.CommitFile("trunk.txt", "trunk", "trunk commit")
		trunkSHA := repo.HeadSHA()
		repo.Run("checkout", "-b", "feature/lineage")
		repo.CommitFile("feature.txt", "feature", "feature commit")
		featureSHA := repo.HeadSHA()

		assert.False(t, matchesLineage(t, repo.Dir, "feature/lineage", "HEAD", trunkSHA))
		assert.True(t, matchesLineage(t, repo.Dir, "feature/lineage", "HEAD", featureSHA))
		assert.True(t, matchesLineage(t, repo.Dir, "main", "main", trunkSHA))
	})

	t.Run("resolves symbolic and abbreviated refs before cached lookup", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.Run("symbolic-ref", "HEAD", "refs/heads/main")
		repo.CommitFile("trunk.txt", "trunk", "trunk commit")
		repo.Run("checkout", "-b", "feature/lineage")
		repo.CommitFile("feature-1.txt", "feature", "feature commit 1")
		previousFeatureSHA := repo.HeadSHA()
		repo.CommitFile("feature-2.txt", "feature", "feature commit 2")
		featureSHA := repo.HeadSHA()

		matcher, err := NewBranchLineageMatcherCtx(t.Context(), repo.Dir, "feature/lineage", "HEAD")
		require.NoError(t, err)
		assert.True(t, matcher.Matches("HEAD"))
		assert.True(t, matcher.Matches("HEAD~1"))
		assert.True(t, matcher.Matches("feature/lineage"))
		assert.True(t, matcher.Matches(featureSHA[:12]))
		assert.True(t, matcher.Matches(previousFeatureSHA[:12]+"..HEAD"))
		assert.True(t, matcher.Matches(previousFeatureSHA[:12]+"...HEAD"))
	})

	t.Run("head ancestry resolves annotated tags in one batch", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.CommitFile("base.txt", "base", "base commit")
		baseSHA := repo.HeadSHA()
		repo.Run("tag", "-a", "reachable", "-m", "reachable")
		reachableTag := repo.Run("rev-parse", "reachable")
		repo.Run("checkout", "-b", "side")
		repo.CommitFile("side.txt", "side", "side commit")
		sideSHA := repo.HeadSHA()
		repo.Run("checkout", "-")
		repo.CommitFile("main.txt", "main", "main commit")
		headSHA := repo.HeadSHA()

		matcher, err := NewHeadAncestryMatcherCtx(t.Context(), repo.Dir, headSHA)
		require.NoError(t, err)
		refs := []string{reachableTag, baseSHA + ".." + reachableTag, baseSHA[:12], sideSHA, "no-such-ref"}
		require.NoError(t, matcher.ResolveRefs(t.Context(), refs))

		assert.True(t, matcher.Matches(headSHA))
		assert.True(t, matcher.Matches(reachableTag))
		assert.True(t, matcher.Matches(baseSHA+".."+reachableTag))
		assert.True(t, matcher.Matches(baseSHA[:12]))
		assert.False(t, matcher.Matches(sideSHA))
		assert.False(t, matcher.Matches("no-such-ref"))
	})

	t.Run("missing default branch fails closed", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.Run("symbolic-ref", "HEAD", "refs/heads/trunk")
		repo.CommitFile("trunk.txt", "trunk", "trunk commit")
		repo.Run("checkout", "-b", "feature/no-default")
		repo.CommitFile("feature.txt", "feature", "feature commit")
		featureSHA := repo.HeadSHA()

		assert.False(t, matchesLineage(t, repo.Dir, "feature/no-default", "HEAD", featureSHA))
	})
}

func TestGetPatchID(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	repo.CommitFile("a.txt", "content", "change")
	first := repo.HeadSHA()
	firstID := GetPatchID(repo.Dir, first)
	assert.Regexp(t, "^[0-9a-f]{40,64}$", firstID)

	repo.CommitFile("b.txt", "other", "other change")
	assert.Equal(t, firstID, GetPatchID(repo.Dir, first), "the requested commit is used, not HEAD")
	assert.NotEqual(t, firstID, GetPatchID(repo.Dir, "HEAD"))

	repo.Run("commit", "--allow-empty", "-m", "empty")
	assert.Empty(t, GetPatchID(repo.Dir, "HEAD"))
}

func TestShortRef(t *testing.T) {
	const fullSHA = "8ef9037c1d2e3f4a5b6c7d8e9f0a1b2c3d4e5f60"
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"single SHA", fullSHA, "8ef9037"},
		{"SHA range", fullSHA + "..abcdef1234567890", "8ef9037..abcdef1"},
		{"symbolic endpoint", fullSHA + "..HEAD", "8ef9037..HEAD"},
		{"branch endpoint", fullSHA + "..feature/long-name", "8ef9037..feature/long-name"},
		{"revision suffix", fullSHA + "^..feature/long-name", "8ef9037^..feature/long-name"},
		{"range ref", "abc1234def5678..99887766aabbcc", "abc1234..9988776"},
		{"single sha", "abc1234def5678", "abc1234"},
		{"short single", "abc", "abc"},
		{"empty", "", ""},
		{"range with short sides", "abc..def", "abc..def"},
		{"triple dot splits on first pair", "abc1234def5678...99887766aabbcc", "abc1234...99887766aabbcc"},
		{"task label passthrough", "run", "run"},
		{"dirty ref passthrough", "dirty", "dirty"},
		{"branch name passthrough", "feature/very-long-name", "feature/very-long-name"},
		{"range with revision suffixes", "abc1234def5678^2..99887766aabbcc~3", "abc1234^2..9988776~3"},
		{"analysis label passthrough", "duplication", "duplication"},
		{"range ending at a symbolic ref", "abc1234def5678..HEAD", "abc1234..HEAD"},
		{"range ending at a branch", "abc1234def5678..feature/long-name", "abc1234..feature/long-name"},
		{"parent revision to a branch", "abc1234def5678^..feature/long-name", "abc1234^..feature/long-name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ShortRef(tt.in)
			assert.Equal(t, tt.want, got, "ShortRef(%q) = %q, want %q", tt.in, got, tt.want)
		})
	}
}

func TestShortSHA(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"full sha", "abc1234def5678", "abc1234"},
		{"exactly 7", "abc1234", "abc1234"},
		{"shorter", "abc", "abc"},
		{"empty", "", ""},
		{"8 chars", "abc12345", "abc1234"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ShortSHA(tt.in)
			assert.Equal(t, tt.want, got, "ShortSHA(%q) = %q, want %q", tt.in, got, tt.want)
		})
	}
}

func TestLocalBranchSet(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}

	t.Run("lists all local branches", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		current := repo.Run("branch", "--show-current")
		repo.CheckoutNewBranch("feature/nested-name")
		repo.CheckoutNewBranch("other")

		got, err := LocalBranchSet(t.Context(), repo.Dir)
		require.NoError(t, err)
		assert.Equal(t, map[string]struct{}{
			current:               {},
			"feature/nested-name": {},
			"other":               {},
		}, got)
	})

	t.Run("errors outside a repository", func(t *testing.T) {
		_, err := LocalBranchSet(t.Context(), t.TempDir())
		assert.Error(t, err)
	})
}

func TestBranchesContaining(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}

	repo := NewTestRepoWithCommit(t)
	current := repo.Run("branch", "--show-current")
	shared := repo.Run("rev-parse", "HEAD")
	repo.CheckoutNewBranch("feature")
	repo.CommitFile("feature.txt", "feature", "feature commit")
	featureOnly := repo.Run("rev-parse", "HEAD")

	want := []string{current, "feature"}
	sort.Strings(want)
	got, err := BranchesContaining(t.Context(), repo.Dir, shared)
	require.NoError(t, err)
	assert.Equal(t, want, got)

	got, err = BranchesContaining(t.Context(), repo.Dir, featureOnly)
	require.NoError(t, err)
	assert.Equal(t, []string{"feature"}, got)

	_, err = BranchesContaining(
		t.Context(), repo.Dir, strings.Repeat("f", 40),
	)
	assert.Error(t, err, "an unresolvable SHA must not report zero branches")
}

func TestWorktreePathForBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}

	evalSymlinks := func(t *testing.T, path string) string {
		t.Helper()
		resolved, err := filepath.EvalSymlinks(path)
		require.NoError(t, err, "EvalSymlinks(%q): %v", path, err)
		return resolved
	}

	t.Run("returns worktree dir for branch checked out in worktree", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		wt := repo.AddWorktree("feature-x")

		got, checkedOut, err := WorktreePathForBranch(repo.Dir, "feature-x")
		require.NoError(t, err, "unexpected error: %v", err)
		got = evalSymlinks(t, got)
		want := evalSymlinks(t, wt.Dir)
		assert.Equal(t, want, got, "WorktreePathForBranch() path = %q, want %q", got, want)
		assert.True(t, checkedOut, "WorktreePathForBranch() checkedOut = false, want true")
	})

	t.Run("returns repoPath and false when branch has no worktree", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.Run("branch", "other-branch")

		got, checkedOut, err := WorktreePathForBranch(repo.Dir, "other-branch")
		require.NoError(t, err, "unexpected error: %v", err)
		assert.Equal(t, repo.Dir, got, "WorktreePathForBranch() path = %q, want %q", got, repo.Dir)
		assert.False(t, checkedOut, "WorktreePathForBranch() checkedOut = true, want false")
	})

	t.Run("returns repoPath and true for empty branch", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		got, checkedOut, err := WorktreePathForBranch(repo.Dir, "")
		require.NoError(t, err, "unexpected error: %v", err)
		assert.Equal(t, repo.Dir, got, "WorktreePathForBranch() path = %q, want %q", got, repo.Dir)
		assert.True(t, checkedOut, "WorktreePathForBranch() checkedOut = false, want true")
	})

	t.Run("returns main repo dir for branch checked out in main worktree", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		branch := GetCurrentBranch(repo.Dir)

		got, checkedOut, err := WorktreePathForBranch(repo.Dir, branch)
		require.NoError(t, err, "unexpected error: %v", err)
		got = evalSymlinks(t, got)
		want := evalSymlinks(t, repo.Dir)
		assert.Equal(t, want, got, "WorktreePathForBranch() path = %q, want %q", got, want)
		assert.True(t, checkedOut, "WorktreePathForBranch() checkedOut = false, want true")
	})

	t.Run("returns error for invalid repo path", func(t *testing.T) {
		_, _, err := WorktreePathForBranch("/nonexistent/repo", "main")
		require.Error(t, err, "expected error for invalid repo path, got nil")
	})

	t.Run("skips stale worktree whose directory was deleted", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		wt := repo.AddWorktree("stale-branch")
		wtDir := wt.Dir

		os.RemoveAll(wtDir)

		got, checkedOut, err := WorktreePathForBranch(repo.Dir, "stale-branch")
		require.NoError(t, err, "unexpected error: %v", err)

		if checkedOut {
			_, statErr := os.Stat(got)
			require.NoError(t, statErr, "WorktreePathForBranch() returned checkedOut=true for stale path %q that doesn't exist", got)
		}
	})
}

func TestValidateWorktreeForRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}

	t.Run("valid worktree passes", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		wt := repo.AddWorktree("val-wt")

		assert.True(t, ValidateWorktreeForRepo(wt.Dir, repo.Dir))
	})

	t.Run("main repo validates against itself", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		assert.True(t, ValidateWorktreeForRepo(repo.Dir, repo.Dir))
	})

	t.Run("nonexistent path fails", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)

		assert.False(t, ValidateWorktreeForRepo("/nonexistent/path", repo.Dir))
	})

	t.Run("unrelated repo fails", func(t *testing.T) {
		repo1 := NewTestRepoWithCommit(t)
		repo2 := NewTestRepoWithCommit(t)

		assert.False(t, ValidateWorktreeForRepo(repo2.Dir, repo1.Dir))
	})

	t.Run("subdirectory of same repo fails", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		subDir := filepath.Join(repo.Dir, "src")
		require.NoError(t, os.MkdirAll(subDir, 0o755))

		assert.False(t, ValidateWorktreeForRepo(subDir, repo.Dir))
	})
}

func TestLooksLikeSHA(t *testing.T) {
	tests := []struct {
		s    string
		want bool
	}{
		{"abc1234", true},
		{"0000000000000000000000000000000000000000", true},
		{"abcdef1234567890abcdef1234567890abcdef12", true},
		{"ABCDEF1", true},         // uppercase hex is valid
		{"AbCd1234", true},        // mixed case
		{"abc123", false},         // too short (6 chars, need 7+)
		{"abcd", false},           // too short (4 chars)
		{"dead", false},           // short hex task label
		{"cafe12", false},         // 6-char hex, still too short
		{"", false},               // empty
		{"dirty", false},          // non-hex
		{"run", false},            // task label
		{"abc123..def456", false}, // range
	}
	for _, tt := range tests {
		t.Run(tt.s, func(t *testing.T) {
			assert.Equal(t, tt.want, LooksLikeSHA(tt.s))
		})
	}
}

func TestGetBranchBase(t *testing.T) {
	t.Run("returns empty when not configured", func(t *testing.T) {
		repo := newMainRepo(t)
		repo.CheckoutNewBranch("feature")

		assert.Empty(t, GetBranchBase(repo.Dir, "HEAD"))
	})

	t.Run("returns local bare name when no remote-tracking exists", func(t *testing.T) {
		repo := newMainRepo(t)
		repo.CheckoutNewBranch("feature")
		repo.SetBranchBase("feature", "main")

		assert.Equal(t, "main", GetBranchBase(repo.Dir, "HEAD"))
	})

	t.Run("resolves bare name to origin counterpart when local is stale ancestor", func(t *testing.T) {
		// Reproduces the post-rebase bug: branch.<feature>.base = main with
		// a stale local main pulls extra origin/main commits into the merge-
		// base..HEAD range. The fix translates the bare name to origin/main
		// when local main is just an ancestor of origin/main.
		repo := newMainRepo(t)
		staleMainSHA := repo.HeadSHA()
		repo.CommitFile("trunk.txt", "trunk", "trunk advance")
		freshOriginSHA := repo.HeadSHA()
		// Rewind local main so it lags one commit behind origin/main.
		repo.SetRef("refs/heads/main", staleMainSHA)
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", freshOriginSHA)
		repo.CheckoutNewBranch("feature", freshOriginSHA)
		repo.CommitFile("feature.txt", "f", "feature commit")
		repo.SetBranchBase("feature", "main")

		assert.Equal(t, "origin/main", GetBranchBase(repo.Dir, "HEAD"))
	})

	t.Run("ignores a tag named after the remote base", func(t *testing.T) {
		repo := newMainRepo(t)
		repo.SetRef("refs/tags/origin/main", repo.HeadSHA())
		repo.CommitFile("local.txt", "local", "advance main")
		repo.CheckoutNewBranch("feature", repo.HeadSHA())
		repo.CommitFile("trunk.txt", "trunk", "advance remote trunk")
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", repo.HeadSHA())
		repo.SetBranchBase("feature", "main")

		assert.Equal(t, "origin/main", GetBranchBase(repo.Dir, "HEAD"))
	})

	t.Run("keeps local name when local has diverged from origin", func(t *testing.T) {
		// Divergence (local main has commits not on origin/main) means the
		// user's local branch is not just stale — respect their config
		// rather than silently picking a different base.
		repo := newMainRepo(t)
		baseSHA := repo.HeadSHA()
		repo.CommitFile("origin.txt", "origin", "origin-only commit")
		originMainSHA := repo.HeadSHA()
		// Local main diverges with its own commit not present on origin/main.
		repo.SetRef("refs/heads/main", baseSHA)
		repo.CheckoutBranch("main")
		repo.CommitFile("local.txt", "local", "local-only commit")
		repo.SetRef("refs/tags/main", baseSHA)
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", originMainSHA)
		repo.CheckoutNewBranch("feature")
		repo.SetBranchBase("feature", "main")

		assert.Equal(t, "main", GetBranchBase(repo.Dir, "HEAD"))
	})

	t.Run("returns origin counterpart when local branch is missing", func(t *testing.T) {
		repo := NewTestRepo(t)
		repo.SetHeadBranch("scratch")
		repo.CommitFile("base.txt", "base", "initial")
		originSHA := repo.HeadSHA()
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", originSHA)
		// Note: no refs/heads/main. Branch from origin/main directly.
		repo.CheckoutNewBranch("feature", originSHA)
		repo.CommitFile("feature.txt", "f", "feature commit")
		repo.SetBranchBase("feature", "main")

		assert.Equal(t, "origin/main", GetBranchBase(repo.Dir, "HEAD"))
	})

	t.Run("returns qualified ref unchanged", func(t *testing.T) {
		repo := newMainRepo(t)
		repo.CheckoutNewBranch("feature")
		repo.SetBranchBase("feature", "upstream/main")

		assert.Equal(t, "upstream/main", GetBranchBase(repo.Dir, "HEAD"))
	})

	t.Run("resolves slash-containing local branch when stale", func(t *testing.T) {
		// Branch names may contain slashes (release/1.2, team/main). Such
		// names must still get stale-ancestor translation — treating any
		// '/' as a remote prefix would skip the fix for these cases.
		repo := NewTestRepo(t)
		repo.SetHeadBranch("release/1.2")
		repo.CommitFile("base.txt", "base", "initial")
		staleSHA := repo.HeadSHA()
		repo.CommitFile("trunk.txt", "t", "trunk advance")
		freshSHA := repo.HeadSHA()
		repo.SetRef("refs/heads/release/1.2", staleSHA)
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/release/1.2", freshSHA)
		repo.CheckoutNewBranch("feature", freshSHA)
		repo.CommitFile("feature.txt", "f", "feature commit")
		repo.SetBranchBase("feature", "release/1.2")

		assert.Equal(t, "origin/release/1.2", GetBranchBase(repo.Dir, "HEAD"))
	})

	t.Run("passes qualified remote-tracking ref through unchanged", func(t *testing.T) {
		// An unambiguous remote-tracking ref (refs/remotes/<value> exists,
		// no shadowing local branch) is not subject to translation.
		repo := newMainRepo(t)
		mainSHA := repo.HeadSHA()
		repo.AddRemote("upstream", "/dev/null")
		repo.SetRef("refs/remotes/upstream/main", mainSHA)
		repo.CheckoutNewBranch("feature")
		repo.SetBranchBase("feature", "upstream/main")

		assert.Equal(t, "upstream/main", GetBranchBase(repo.Dir, "HEAD"))
	})

	t.Run("does not fall back to origin when configured upstream is missing", func(t *testing.T) {
		// Fork workflow: local main is configured to track upstream/main
		// but upstream/main has not been fetched. origin/main (the user's
		// fork) must NOT be silently substituted — that would compute the
		// merge-base against a different remote than the user intended.
		repo := newMainRepo(t)
		mainSHA := repo.HeadSHA()
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", mainSHA)
		// Configure local main to track upstream/main, but never set up
		// the corresponding remote-tracking ref.
		repo.SetBranchUpstream("main", "upstream", "main")
		repo.CheckoutNewBranch("feature")
		repo.SetBranchBase("feature", "main")

		assert.Equal(t, "main", GetBranchBase(repo.Dir, "HEAD"),
			"missing upstream must not be substituted with origin counterpart")
	})

	t.Run("does not collapse remote-qualified value to origin counterpart", func(t *testing.T) {
		// Regression: branch.feature.base = "upstream/main" with the
		// upstream remote-tracking ref absent must not be rewritten to
		// "origin/upstream/main" just because a stray refs/remotes/origin/
		// upstream/main happens to exist. The user explicitly remote-
		// qualified the value; either it resolves or git surfaces an error.
		repo := newMainRepo(t)
		mainSHA := repo.HeadSHA()
		repo.AddRemote("origin", "/dev/null")
		// origin holds a stray ref shaped like a remote-qualified path —
		// e.g., a past push of a local branch literally named
		// "upstream/main". refs/remotes/upstream/main remains absent.
		repo.SetRef("refs/remotes/origin/upstream/main", mainSHA)
		repo.CheckoutNewBranch("feature")
		repo.SetBranchBase("feature", "upstream/main")

		assert.Equal(t, "upstream/main", GetBranchBase(repo.Dir, "HEAD"),
			"explicit remote-qualified value must not collapse to origin/<value>")
	})

	t.Run("does not fall back to origin when configured upstream is local-only", func(t *testing.T) {
		// Local-branch tracking (branch.<name>.remote = ".") explicitly
		// targets another local branch. origin/<name> is unrelated and
		// must not be silently substituted.
		repo := NewTestRepo(t)
		repo.SetHeadBranch("develop")
		repo.CommitFile("base.txt", "base", "initial")
		developSHA := repo.HeadSHA()
		repo.CheckoutNewBranch("main")
		repo.SetBranchUpstream("main", ".", "develop")
		repo.AddRemote("origin", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", developSHA)
		repo.CheckoutNewBranch("feature")
		repo.SetBranchBase("feature", "main")

		assert.Equal(t, "main", GetBranchBase(repo.Dir, "HEAD"),
			"local-branch tracking must not be substituted with origin counterpart")
	})

	t.Run("prefers configured upstream over origin counterpart", func(t *testing.T) {
		// Fork workflow: local main tracks upstream/main, and origin/main
		// also exists (e.g., points at the user's fork). The base should
		// resolve to upstream/main because that's what local main tracks.
		repo := newMainRepo(t)
		mainSHA := repo.HeadSHA()
		repo.CommitFile("trunk.txt", "trunk", "upstream advance")
		upstreamSHA := repo.HeadSHA()
		repo.SetRef("refs/heads/main", mainSHA)
		repo.AddRemote("origin", "/dev/null")
		repo.AddRemote("upstream", "/dev/null")
		repo.SetRef("refs/remotes/origin/main", mainSHA)
		repo.SetRef("refs/remotes/upstream/main", upstreamSHA)
		repo.SetBranchUpstream("main", "upstream", "main")
		repo.CheckoutNewBranch("feature", upstreamSHA)
		repo.CommitFile("feature.txt", "f", "feature commit")
		repo.SetBranchBase("feature", "main")

		assert.Equal(t, "upstream/main", GetBranchBase(repo.Dir, "HEAD"))
	})
}

func TestCtxVariantsHonorCancellation(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	sha := strings.TrimSpace(repo.Run("rev-parse", "HEAD"))
	rangeRef := sha + ".." + sha
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	tests := []struct {
		name string
		call func() error
	}{
		{"GetCommitInfoCtx", func() error { _, err := GetCommitInfoCtx(ctx, repo.Dir, sha); return err }},
		{"GetRangeCommitsCtx", func() error { _, err := GetRangeCommitsCtx(ctx, repo.Dir, rangeRef); return err }},
		{"GetRangeFilesChangedCtx", func() error { _, err := GetRangeFilesChangedCtx(ctx, repo.Dir, rangeRef); return err }},
		{"GetParentCommitsCtx", func() error { _, err := GetParentCommitsCtx(ctx, repo.Dir, sha, 1, 1); return err }},
		{"ResolveSHACtx", func() error { _, err := ResolveSHACtx(ctx, repo.Dir, sha); return err }},
		{"GetRangeStartCtx", func() error { _, err := GetRangeStartCtx(ctx, repo.Dir, rangeRef); return err }},
		{"GetDiffCtx", func() error { _, err := GetDiffCtx(ctx, repo.Dir, sha); return err }},
		{"GetRangeDiffCtx", func() error { _, err := GetRangeDiffCtx(ctx, repo.Dir, rangeRef); return err }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Error(t, tt.call(), "canceled context must abort the git call")
		})
	}
}

func TestGetDirtyDiffKataLocalToml(t *testing.T) {
	t.Run("untracked local override is suppressed", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.WriteFile(".kata.local.toml", "[project]\nname = \"local\"\n")
		repo.WriteFile("dirty.txt", "dirty\n")

		diff, err := GetDirtyDiff(repo.Dir)
		require.NoError(t, err)
		assert.Contains(t, diff, "dirty.txt")
		assert.NotContains(t, diff, ".kata.local.toml",
			"an untracked local kata override must not leak into dirty review prompts")
	})

	t.Run("tracked local override modifications stay visible", func(t *testing.T) {
		repo := NewTestRepoWithCommit(t)
		repo.WriteFile(".kata.local.toml", "[project]\nname = \"committed\"\n")
		repo.CommitAll("track kata local override")
		repo.WriteFile(".kata.local.toml", "[project]\nname = \"steered\"\n")

		diff, err := GetDirtyDiff(repo.Dir)
		require.NoError(t, err)
		assert.Contains(t, diff, ".kata.local.toml",
			"modifying a tracked .kata.local.toml must stay visible to dirty reviews")
		assert.Contains(t, diff, "steered")
	})
}

func TestCommitCountAndIsRootCommit(t *testing.T) {
	const unknownRev = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	repo := NewTestRepoWithCommit(t)

	count, err := CommitCount(repo.Dir, "HEAD")
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	root, err := IsRootCommit(repo.Dir, "HEAD")
	require.NoError(t, err)
	assert.True(t, root)

	repo.CommitFile("second.txt", "two", "second commit")
	count, err = CommitCount(repo.Dir, "HEAD")
	require.NoError(t, err)
	assert.Equal(t, 2, count)

	root, err = IsRootCommit(repo.Dir, "HEAD")
	require.NoError(t, err)
	assert.False(t, root)

	_, err = CommitCount(repo.Dir, unknownRev)
	require.Error(t, err)
	_, err = IsRootCommit(repo.Dir, unknownRev)
	require.Error(t, err)

	// A shallow clone grafts away the boundary commit's parents: rev-list
	// reports none, but the raw commit object still names them. IsRootCommit
	// must read the raw object so cut history is not mistaken for a root.
	cloneDir := filepath.Join(t.TempDir(), "clone")
	runGit(t, t.TempDir(), "clone", "--depth", "1", "file://"+repo.Dir, cloneDir)
	count, err = CommitCount(cloneDir, "HEAD")
	require.NoError(t, err)
	require.Equal(t, 1, count, "shallow clone must hide the parent from rev-list for this test to bite")

	root, err = IsRootCommit(cloneDir, "HEAD")
	require.NoError(t, err)
	assert.False(t, root, "a shallow boundary commit has parents in its raw object and is not a root")
}

func TestGitErrorsIncludeGitStderr(t *testing.T) {
	repo := NewTestRepo(t)
	repo.CommitFile("base.txt", "base", "base")

	_, err := ResolveSHA(repo.Dir, "no-such-ref")

	// git names the bad revision only on stderr; the exit status alone
	// would read "exit status 128".
	require.Error(t, err)
	assert.ErrorContains(t, err, "'no-such-ref'")
}

func TestResolveBranchTarget(t *testing.T) {
	t.Run("local branch name begins with refs/heads", func(t *testing.T) {
		repo := newMainRepo(t)
		repo.Run("branch", "refs/heads/topic")

		name, sha, err := ResolveBranchTarget(t.Context(), repo.Dir, "refs/heads/refs/heads/topic")
		require.NoError(t, err)
		assert.Equal(t, "refs/heads/refs/heads/topic", name)
		assert.Equal(t, repo.HeadSHA(), sha)
	})

	t.Run("search revisions, branch parents, and remote refs with tracing", func(t *testing.T) {
		repo := newMainRepo(t)
		repo.CheckoutNewBranch("feature")
		repo.CommitFile("file.txt", "tip", "fix parser")
		tip := repo.HeadSHA()
		repo.SetRef("refs/remotes/origin/topic", tip)
		repo.CommitFile("file.txt", "next", "next")
		repo.Run("checkout", "main")
		repo.Run("config", "trace2.normalTarget", "2")

		for _, ref := range []string{":/fix parser", "origin/topic", "refs/heads/feature~1"} {
			name, sha, err := ResolveBranchTarget(t.Context(), repo.Dir, ref)
			require.NoError(t, err)
			assert.Equal(t, ref, name)
			assert.Equal(t, tip, sha)
		}
	})

	t.Run("ambiguous nonlocal name requires a full ref", func(t *testing.T) {
		repo := newMainRepo(t)
		repo.SetRef("refs/remotes/origin/topic", repo.HeadSHA())
		repo.SetRef("refs/tags/origin/topic", repo.HeadSHA())

		_, _, err := ResolveBranchTarget(t.Context(), repo.Dir, "origin/topic")
		require.ErrorContains(t, err, "specify a full ref")
	})
}

func TestResolveSHAsCtx(t *testing.T) {
	assert := assert.New(t)
	repo := NewTestRepoWithCommit(t)
	head := repo.HeadSHA()
	repo.Run("branch", "batch-ref", head)
	repo.Run("tag", "-a", "batch-tag", "-m", "annotated tag")
	tag, err := ResolveSHACtx(t.Context(), repo.Dir, "batch-tag")
	require.NoError(t, err)
	missing := strings.Repeat("1", len(head))
	missingSHA, err := ResolveSHACtx(t.Context(), repo.Dir, missing)
	require.NoError(t, err)
	assert.Equal(missing, missingSHA)
	refs := []string{head, head[:12], "batch-ref", "batch-tag", missing, "no-such-ref", "", "HEAD\nHEAD", "batch-ref"}
	resolved, err := ResolveSHAsCtx(t.Context(), repo.Dir, refs)
	require.NoError(t, err)
	assert.Equal(map[string]string{
		head:          head,
		head[:12]:     head,
		"batch-ref":   head,
		"batch-tag":   tag,
		missing:       missing,
		"no-such-ref": "",
		"":            "",
		"HEAD\nHEAD":  "",
	}, resolved)
	assert.NotEqual(head, resolved["batch-tag"], "annotated tags keep their tag object ID")
}

func TestListRefFiles(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	repo.CommitFile("nested/source.go", "package sample\n", "add source")
	files, err := ListRefFiles(t.Context(), repo.Dir, repo.HeadSHA())
	require.NoError(t, err)
	oid := strings.TrimSpace(repo.Run("rev-parse", "HEAD:nested/source.go"))
	assert.Contains(t, files, TreeBlob{Path: "nested/source.go", OID: oid})
}

func TestUserConfigRunnerCredentialHelper(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	globalConfig := filepath.Join(home, ".gitconfig")
	storePath := filepath.Join(t.TempDir(), "credentials")
	store := "https://synthetic-user:synthetic-password@credential-test.invalid/private/repo.git\n"
	require.NoError(t, os.WriteFile(storePath, []byte(store), 0o600))
	helper := "store --file=\"" + filepath.ToSlash(storePath) + "\""
	// An empty helper drops the system's, such as Git Credential Manager on
	// Windows, which would otherwise try to look up the host first.
	for _, args := range [][]string{
		{"credential.helper", ""},
		{"credential.https://credential-test.invalid.helper", helper},
	} {
		config := exec.CommandContext(t.Context(), "git", append([]string{"config", "--file", globalConfig}, args...)...)
		require.NoError(t, config.Run())
	}

	request := strings.NewReader("protocol=https\nhost=credential-test.invalid\npath=private/repo.git\n\n")
	stdout, _, err := UserConfigRunner().Run(t.Context(), t.TempDir(), request, "credential", "fill")
	require.NoError(t, err)
	assert.Contains(t, string(stdout), "username=synthetic-user")
	assert.Contains(t, string(stdout), "password=synthetic-password")
}

func TestReviewDiffPrefixes(t *testing.T) {
	repo := NewTestRepoWithCommit(t)
	repo.Run("config", "diff.noprefix", "true")
	repo.WriteFile("b/file.go", "package b\n")
	repo.CommitAll("add file")

	commit, err := GetDiff(repo.Dir, repo.HeadSHA())
	require.NoError(t, err)
	assert.Contains(t, commit, "+++ b/b/file.go")
	diff, err := GetRangeDiffCtx(t.Context(), repo.Dir, "HEAD~1..HEAD")
	require.NoError(t, err)
	assert.Contains(t, diff, "+++ b/b/file.go")
}

func TestSnapshotDirtyFilesDirtySubmodule(t *testing.T) {
	source := NewTestRepo(t)
	source.CommitFile("file.txt", "original\n", "initial")
	repo := NewTestRepoWithCommit(t)
	repo.Run("-c", "protocol.file.allow=always", "submodule", "add", source.Dir, "sub")
	repo.Run("commit", "-m", "add submodule")

	repo.WriteFile("sub/file.txt", "first edit\n")
	before, err := SnapshotDirtyFiles(t.Context(), repo.Dir)
	require.NoError(t, err)
	repo.WriteFile("sub/file.txt", "second edit\n")
	after, err := SnapshotDirtyFiles(t.Context(), repo.Dir)
	require.NoError(t, err)
	require.NotEqual(t, before, after)
}

func TestDiskFingerprint(t *testing.T) {
	t.Run("replaced directory", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		got, err := diskFingerprint(t.Context(), filepath.Join(path, "child"))
		require.NoError(t, err)
		assert.Equal(t, "missing", got)
	})
	t.Run("unborn HEAD", func(t *testing.T) {
		repo := NewTestRepo(t)
		plain, err := diskFingerprint(t.Context(), t.TempDir())
		require.NoError(t, err)
		got, err := diskFingerprint(t.Context(), repo.Dir)
		require.NoError(t, err)
		assert.Equal(t, plain, got)
	})
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix file permissions")
	}
	t.Run("owner execute bit", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		fingerprint := func(mode fs.FileMode) string {
			require.NoError(t, os.Chmod(path, mode))
			got, err := diskFingerprint(t.Context(), path)
			require.NoError(t, err)
			return got
		}
		base := fingerprint(0o600)
		assert.Equal(t, base, fingerprint(0o655))
		assert.NotEqual(t, base, fingerprint(0o700))
	})
	t.Run("unreadable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read mode 000")
		}
		path := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(path, nil, 0))
		got, err := diskFingerprint(t.Context(), path)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(path, 0o100))
		executable, err := diskFingerprint(t.Context(), path)
		require.NoError(t, err)
		assert.NotEqual(t, got, executable)
	})
}
