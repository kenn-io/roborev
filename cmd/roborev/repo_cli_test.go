package main_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cli "go.kenn.io/roborev/cmd/roborev"
	"go.kenn.io/roborev/cmd/roborev/internal/repopath"
	"go.kenn.io/roborev/internal/testutil"
)

func TestExplicitRepoPathNativeSeparators(t *testing.T) {
	for _, path := range []string{"./src", "../linked"} {
		assert.True(t, repopath.IsExplicit(filepath.FromSlash(path)), path)
	}
}

func TestRepoLinkedWorktreePaths(t *testing.T) {
	repo, worktree := cli.SetupWorktree(t)
	t.Chdir(worktree)
	t.Setenv("PWD", worktree)

	assert.Equal(t, repo.Dir, mustRepoIdentifier(t, "."))
	canonical, err := filepath.EvalSymlinks(worktree)
	require.NoError(t, err)
	assert.Equal(t, canonical, mustRepoIdentifier(t, worktree))
	cli.NewMockDaemon(t, cli.MockRefineHooks{Routes: map[string]http.HandlerFunc{
		"/api/repos/detail": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("identifier") == repo.Dir {
				fmt.Fprint(w, `{"repo":{"id":2,"name":"main"},"review_counts":true}`)
				return
			}
			assert.Equal(t, canonical, r.URL.Query().Get("identifier"))
			fmt.Fprint(w, `{"repo":{"id":1,"name":"linked"},"review_counts":true}`)
		},
	}})
	cmd := cli.RepoCmd()
	cmd.SetArgs([]string{"show", canonical})
	assert.Contains(t, cli.CaptureOutput(t, cmd.Execute), "Repository: linked\n")
	t.Chdir(canonical)
	cmd = cli.RepoCmd()
	cmd.SetArgs([]string{"delete", "--cascade", "--yes", "."})
	require.ErrorContains(t, cmd.Execute(), "pass the full path")
	target, err := repopath.MoveTarget(t.Context(), ".")
	require.NoError(t, err)
	assert.Equal(t, filepath.ToSlash(repo.Dir), target)
}

func TestRepoSymlinkedSubdirectory(t *testing.T) {
	repo := cli.NewTestGitRepo(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(repo.Dir, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	sub := filepath.Join(link, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	t.Chdir(sub)
	t.Setenv("PWD", sub)

	assert.Equal(t, repo.Dir, mustRepoIdentifier(t, "."))
	target, err := repopath.MoveTarget(t.Context(), sub)
	require.NoError(t, err)
	assert.Equal(t, filepath.ToSlash(repo.Dir), target)
}

func TestRepoMoveRejectsEmptyPath(t *testing.T) {
	t.Chdir(cli.NewTestGitRepo(t).Dir)
	_, err := repopath.MoveTarget(t.Context(), "")
	require.Error(t, err)
}

func TestRepoRejectsInvalidMainCheckout(t *testing.T) {
	repo := cli.NewTestGitRepo(t)
	repo.Run("init", "--separate-git-dir", filepath.Join(t.TempDir(), "metadata"))
	repo.CommitFile("file.txt", "content", "initial")
	worktree := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "--detach", worktree)
	t.Chdir(worktree)
	cli.NewMockDaemon(t, cli.MockRefineHooks{Routes: map[string]http.HandlerFunc{
		"/api/repos/detail": func(w http.ResponseWriter, r *http.Request) {
			t.Error("unexpected repository lookup")
			w.WriteHeader(http.StatusNotFound)
		},
	}})
	for _, args := range [][]string{
		{"show", "."},
		{"rename", ".", "new"},
		{"move", ".", repo.Dir},
		{"delete", "--cascade", "--yes", "."},
		{"merge", "--yes", "other", "."},
	} {
		cmd := cli.RepoCmd()
		cmd.SetArgs(args)
		require.ErrorContains(t, cmd.Execute(), "resolve main checkout")
	}
	canonical, err := filepath.EvalSymlinks(worktree)
	require.NoError(t, err)
	assert.Equal(t, canonical, mustRepoIdentifier(t, worktree))

	main := filepath.Join(t.TempDir(), "missing")
	repo.Run("config", "core.worktree", main)

	_, err = repopath.MoveTarget(t.Context(), worktree)
	require.ErrorIs(t, err, os.ErrNotExist)

	_, err = repopath.MoveTarget(t.Context(), repo.Dir)
	require.ErrorContains(t, err, "missing")
	t.Chdir(repo.Dir)
	_, err = repopath.Root(t.Context(), ".")
	require.ErrorContains(t, err, "missing")
}

func TestRepoMoveRejectsInvalidDirectory(t *testing.T) {
	dir := t.TempDir()
	_, err := repopath.MoveTarget(t.Context(), dir)
	require.Error(t, err)

	_, err = repopath.MoveTarget(t.Context(), filepath.Join(dir, "missing"))
	require.ErrorIs(t, err, os.ErrNotExist)

	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, err = repopath.MoveTarget(t.Context(), file)
	require.ErrorContains(t, err, "not a directory")
}

func mustRepoIdentifier(t *testing.T, arg string) string {
	t.Helper()
	id, err := repopath.Root(t.Context(), arg)
	require.NoError(t, err)
	return id
}

func TestSearchRepoNameMatchesLocalPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.WriteFile("widgets", nil, 0o600))
	require.NoError(t, os.Mkdir("src", 0o755))
	for _, name := range []string{"widgets", "src", filepath.Join(dir, "project.git")} {
		t.Run(name, func(t *testing.T) {
			cli.NewMockDaemon(t, cli.MockRefineHooks{Routes: map[string]http.HandlerFunc{
				"/api/repos/detail": testutil.RegisteredPath("unused", ""),
				"/api/search": func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, name, r.URL.Query().Get("repo"))
					cli.WriteSearchResponse(t, w, cli.EmptySearchResponse("issues", "lexical"))
				},
			}})
			_, _, err := cli.ExecuteSearchCmd(t, "--repo", name, "issues")
			require.NoError(t, err)
		})
	}
}

func TestRepoFilterCheckout(t *testing.T) {
	repo, linked := cli.SetupWorktree(t)
	main, err := filepath.EvalSymlinks(repo.Dir)
	require.NoError(t, err)
	linked, err = filepath.EvalSymlinks(linked)
	require.NoError(t, err)
	t.Chdir(linked)
	src := filepath.Join(linked, "src")
	require.NoError(t, os.Mkdir(src, 0o755))
	old := filepath.Join(t.TempDir(), "old", filepath.Base(main))
	both := []string{main, linked}
	for _, tc := range []struct {
		name, path string
		registered []string
		want       string
	}{
		{"dot", ".", both, main},
		{"dot conflict", ".", []string{src, main, linked}, ""},
		{"redirected checkout", old, []string{old, main}, ""},
		{"dot fallback", ".", []string{linked}, linked},
		{"exact", linked, both, linked},
		{"relative", "./src", both, linked},
		{"subfolder", src, both, linked},
		{"main fallback", src, []string{main}, main},
		{"stored only", src, []string{src}, src},
		{"conflict", src, []string{src, linked}, ""},
		{"daemon relative", "./other", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "dot conflict" {
				t.Chdir(src)
			}
			if tc.name == "redirected checkout" {
				if err := os.Symlink(filepath.Dir(main), filepath.Dir(old)); err != nil {
					t.Skip(err)
				}
			}
			cli.NewMockDaemon(t, cli.MockRefineHooks{Routes: map[string]http.HandlerFunc{
				"/api/repos/detail": func(w http.ResponseWriter, r *http.Request) {
					for i, path := range tc.registered {
						if r.URL.Query().Get("identifier") == path {
							fmt.Fprintf(w, `{"repo":{"id":%d,"name":%q,"root_path":%q}}`, i+1, filepath.Base(path), path)
							return
						}
					}
					testutil.RegisteredPath("./other", main)(w, r)
				},
				"/api/search": func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, tc.want, r.URL.Query().Get("repo"))
					cli.WriteSearchResponse(t, w, cli.EmptySearchResponse("issues", "lexical"))
				},
			}})
			got, err := cli.KnownRepo(t, tc.path)
			if tc.want == "" {
				require.Error(t, err)
				if tc.name == "conflict" {
					require.ErrorContains(t, err, fmt.Sprintf("%q", src))
					require.ErrorContains(t, err, fmt.Sprintf("%q", linked))
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			_, _, err = cli.ExecuteSearchCmd(t, "--repo", tc.path, "issues")
			require.NoError(t, err)
		})
	}
}

func TestRepoHistoryFromLinkedWorktree(t *testing.T) {
	repo := cli.NewTestGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "--detach", linked)
	linked, err := filepath.EvalSymlinks(linked)
	require.NoError(t, err)
	src := filepath.Join(linked, "src")
	require.NoError(t, os.Mkdir(src, 0o755))
	t.Chdir(linked)

	var named bool
	cli.NewMockDaemon(t, cli.MockRefineHooks{
		Routes: map[string]http.HandlerFunc{
			"/api/search": func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, repo.Dir, r.URL.Query().Get("repo"))
				cli.WriteSearchResponse(t, w, cli.EmptySearchResponse("issues", "lexical"))
			},
			"/api/repos/detail": func(w http.ResponseWriter, r *http.Request) {
				path := r.URL.Query().Get("identifier")
				if path == "linked" && named {
					fmt.Fprint(w, `{"repo":{"id":2,"name":"linked","root_path":"/other"},"review_counts":true}`)
					return
				}
				if path == src || path == linked || path == "linked" {
					w.Header().Set("Content-Type", "application/problem+json")
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `{"status":404,"detail":"repository not found"}`)
					return
				}
				assert.Equal(t, repo.Dir, r.URL.Query().Get("identifier"))
				assert.Equal(t, "true", r.URL.Query().Get("by_path"))
				fmt.Fprintf(w, `{"repo":{"id":1,"name":"project","root_path":%q},"review_counts":true}`, repo.Dir)
			},
		},
	})
	for _, path := range []string{".", "./src", linked, src} {
		_, _, err := cli.ExecuteSearchCmd(t, "--repo", path, "issues")
		require.NoError(t, err)
	}
	t.Chdir(src)
	_, _, err = cli.ExecuteSearchCmd(t, "--repo", "..", "issues")
	require.NoError(t, err)
	cmd := cli.RepoCmd()
	cmd.SetArgs([]string{"show", src})
	require.NoError(t, cmd.Execute())
	t.Chdir(linked)
	for _, path := range []string{linked, "../linked", "../linked/src"} {
		cmd := cli.RepoCmd()
		cmd.SetArgs([]string{"show", path})
		require.NoError(t, cmd.Execute())
	}
	t.Chdir(filepath.Dir(linked))
	cmd = cli.RepoCmd()
	cmd.SetArgs([]string{"show", "linked"})
	assert.Contains(t, cli.CaptureOutput(t, cmd.Execute), "Repository: project\n")
	named = true
	cmd = cli.RepoCmd()
	cmd.SetArgs([]string{"show", "linked"})
	require.ErrorContains(t, cmd.Execute(), "matches both a name and a local repository path")
}

func TestRepoDeleteFromLinkedSubdirectory(t *testing.T) {
	repo, linked := cli.SetupWorktree(t)
	linked, err := filepath.EvalSymlinks(linked)
	require.NoError(t, err)
	sub := filepath.Join(linked, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	t.Chdir(sub)
	cli.NewMockDaemon(t, cli.MockRefineHooks{Routes: map[string]http.HandlerFunc{
		"/api/repos/detail": func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Query().Get("identifier")
			if path == sub {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			id := map[string]int{repo.Dir: 1, linked: 2}[path]
			assert.NotZero(t, id)
			fmt.Fprintf(w, `{"repo":{"id":%d,"root_path":%q},"review_counts":true}`, id, path)
		},
		"/api/repos/delete": func(w http.ResponseWriter, r *http.Request) {
			t.Error("unexpected delete")
		},
	}})
	cmd := cli.RepoCmd()
	cmd.SetArgs([]string{"delete", ".", "--cascade", "--yes"})
	require.ErrorContains(t, cmd.Execute(), "pass the full path to select one: "+linked+" or "+repo.Dir)
}

func TestRepoDeleteRedirectedBarePath(t *testing.T) {
	root, err := filepath.EvalSymlinks(cli.NewTestGitRepo(t).Dir)
	require.NoError(t, err)
	t.Chdir(t.TempDir())
	old, err := filepath.Abs("old")
	require.NoError(t, err)
	if err := os.Symlink(root, old); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	cli.NewMockDaemon(t, cli.MockRefineHooks{Routes: map[string]http.HandlerFunc{
		"/api/repos/detail": func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("identifier") {
			case old:
				fmt.Fprintf(w, `{"repo":{"id":1,"name":"retired","root_path":%q}}`, old)
			case root:
				fmt.Fprintf(w, `{"repo":{"id":2,"name":"current","root_path":%q}}`, root)
			default:
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"status":404,"detail":"repository not found"}`)
			}
		},
		"/api/repos/delete": func(w http.ResponseWriter, r *http.Request) {
			t.Error("unexpected repository deletion")
			w.WriteHeader(http.StatusBadRequest)
		},
	}})
	command := cli.RepoCmd()
	command.SetArgs([]string{"delete", "old", "--cascade", "--yes"})
	require.ErrorContains(t, command.Execute(), "is stored as repository \"retired\", but Git now resolves it to repository \"current\"")
}

func TestRepoNestedStoredPathInLinkedWorktree(t *testing.T) {
	repo, linked := cli.SetupWorktree(t)
	linked, err := filepath.EvalSymlinks(linked)
	require.NoError(t, err)
	nested := filepath.Join(linked, "component")
	require.NoError(t, os.Mkdir(nested, 0o755))
	t.Chdir(nested)
	for missing, enclosing := range map[string]string{linked: repo.Dir, repo.Dir: linked} {
		t.Run(filepath.Base(missing), func(t *testing.T) {
			cli.NewMockDaemon(t, cli.MockRefineHooks{Routes: map[string]http.HandlerFunc{
				"/api/repos/detail": func(w http.ResponseWriter, r *http.Request) {
					path := r.URL.Query().Get("identifier")
					if path == missing {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					id := map[string]int{repo.Dir: 1, nested: 2, linked: 3}[path]
					assert.NotZero(t, id)
					fmt.Fprintf(w, `{"repo":{"id":%d,"root_path":%q},"review_counts":true}`, id, path)
				},
				"/api/repos/delete": func(w http.ResponseWriter, r *http.Request) {
					t.Error("unexpected delete")
				},
			}})
			for _, args := range [][]string{{"delete", "--cascade", "--yes", "."}, {"show", nested}} {
				cmd := cli.RepoCmd()
				cmd.SetArgs(args)
				assert.ErrorContains(t, cmd.Execute(), "pass its name. If both repositories share that name, first run `roborev repo rename "+enclosing+" <new-name>`")
			}
		})
	}
}

func TestRepoNestedStoredPath(t *testing.T) {
	root, err := filepath.EvalSymlinks(cli.NewTestGitRepo(t).Dir)
	require.NoError(t, err)
	nested := filepath.Join(root, "component")
	require.NoError(t, os.Mkdir(nested, 0o755))
	t.Chdir(root)
	alias := filepath.Join(t.TempDir(), "alias")
	linkErr := os.Symlink(nested, alias)
	for _, tc := range []struct {
		name, missing, want string
		args                []string
	}{
		{"link delete", alias, "", []string{"delete", alias, "--cascade", "--yes"}},
		{"conflict", "", "", []string{"rename", nested, "retired"}},
		{"relative rename", "", "", []string{"rename", "./component", "retired"}},
		{"move", "", "", []string{"move", "./component", root}},
		{"delete", "", "", []string{"delete", "--cascade", "--yes", "."}},
		{"merge", "", "", []string{"merge", "--yes", nested, root}},
		{"subdirectory", nested, root, []string{"rename", nested, "retired"}},
		{"untracked parent", root, nested, []string{"rename", nested, "retired"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "link delete" && linkErr != nil {
				t.Skip(linkErr)
			}
			if tc.name == "delete" {
				t.Chdir(nested)
			}
			var renamed string
			unexpected := func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected mutation: %s", r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
			}
			cli.NewMockDaemon(t, cli.MockRefineHooks{Routes: map[string]http.HandlerFunc{
				"/api/repos/move":   unexpected,
				"/api/repos/delete": unexpected,
				"/api/repos/merge":  unexpected,
				"/api/repos/detail": func(w http.ResponseWriter, r *http.Request) {
					path := r.URL.Query().Get("identifier")
					if tc.missing == nested {
						assert.Equal(t, nested, path)
					}
					assert.Equal(t, "true", r.URL.Query().Get("by_path"))
					if path == tc.missing {
						w.Header().Set("Content-Type", "application/problem+json")
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprint(w, `{"status":404,"detail":"repository not found"}`)
						return
					}
					id := 1
					if path == nested {
						id = 2
					}
					w.Header().Set("Content-Type", "application/json")
					json.NewEncoder(w).Encode(map[string]any{"repo": map[string]any{"id": id, "name": filepath.Base(path), "root_path": path, "created_at": "2026-01-01T00:00:00Z"}})
				},
				"/api/repos/rename": func(w http.ResponseWriter, r *http.Request) {
					var body struct{ Identifier string }
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					renamed = body.Identifier
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{}`)
				},
			}})
			command := cli.RepoCmd()
			command.SetArgs(tc.args)
			err := command.Execute()
			if tc.want == "" {
				require.ErrorContains(t, err, fmt.Sprintf("To select \"component\", pass its name. If both repositories share that name, first run `roborev repo rename %s <new-name>`", root))
				assert.True(t, strings.HasSuffix(err.Error(), "pass "+root), err.Error())
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, renamed)
		})
	}
}

func TestMoveOutsideMainCheckout(t *testing.T) {
	repo := cli.NewTestGitRepo(t)
	repo.Run("init", "--separate-git-dir", filepath.Join(t.TempDir(), "metadata"))
	repo.CommitFile("file.txt", "content", "initial")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "--detach", linked)
	repo.Run("config", "core.worktree", t.TempDir())
	_, err := repopath.MoveTarget(t.Context(), linked)
	require.Error(t, err)
}

func TestDoctorExplicitRepo(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	outside := t.TempDir()
	for _, path := range []string{"", outside, filepath.Join(repo.Root, "missing")} {
		root := cli.NewRootCmd()
		var stderr, stdout bytes.Buffer
		root.SetErr(&stderr)
		root.SetOut(&stdout)
		require.Equal(t, 4, cli.ExecuteCLI(root, []string{"doctor", "--json", "--repo", path}), stderr.String())
		assert.Empty(t, stdout.String())
		var failure struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(stderr.Bytes(), &failure))
		assert.Contains(t, failure.Error.Message, path)
	}
	cmd := cli.DoctorCmd()
	require.NoError(t, cmd.Flags().Set("repo", repo.Root))
	path, err := cli.DoctorRepoRoot(cmd)
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(repo.Root)
	require.NoError(t, err)
	assert.Equal(t, want, path)
}

func TestRepoRenameSyncedName(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("project", 0o755))
	var body struct {
		Identifier string
		ByPath     bool `json:"by_path"`
	}
	cli.NewMockDaemon(t, cli.MockRefineHooks{Routes: map[string]http.HandlerFunc{
		"/api/repos/detail": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("by_path") == "true" {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"status":404,"detail":"repository not found"}`)
				return
			}
			assert.Equal(t, "project", r.URL.Query().Get("identifier"))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"repo":{"id":1,"name":"project","root_path":"example.org/team/project","created_at":"2026-01-01T00:00:00Z"}}`)
		},
		"/api/repos/rename": func(w http.ResponseWriter, r *http.Request) {
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{}`)
		},
	}})
	cmd := cli.RepoCmd()
	cmd.SetArgs([]string{"rename", "project", "renamed"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "project", body.Identifier)
	assert.False(t, body.ByPath)
}

func TestDoctorExplicitRepoSymlinks(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	sub := filepath.Join(repo.Root, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	outside := t.TempDir()
	alias := filepath.Join(outside, "alias")
	escape := filepath.Join(repo.Root, "escape")
	if err := os.Symlink(sub, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(outside, escape))
	cmd := cli.DoctorCmd()
	require.NoError(t, cmd.Flags().Set("repo", escape))
	_, err := cli.DoctorRepoRoot(cmd)
	require.Error(t, err)
	require.NoError(t, cmd.Flags().Set("repo", alias))
	want, err := filepath.EvalSymlinks(repo.Root)
	require.NoError(t, err)
	got, err := cli.DoctorRepoRoot(cmd)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}
