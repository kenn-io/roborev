package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/internal/repopath"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/testutil"
)

func TestResolveRepoIdentifier(t *testing.T) {
	resolve := func(t *testing.T, arg string) repopath.Identifier {
		t.Helper()
		id, err := repopath.Resolve(t.Context(), arg)
		require.NoError(t, err)
		assert.Equal(t, arg, id.Arg)
		id.Arg = ""
		return id
	}
	// 1. Simple identifiers (no disk interaction or simple non-path)
	t.Run("simple identifiers", func(t *testing.T) {
		tests := []struct {
			name  string
			input string
			want  repopath.Identifier
		}{
			{"name unchanged", "my-project", repopath.Identifier{Root: "my-project"}},
			{"name with slash unchanged", "org/project", repopath.Identifier{Root: "org/project"}},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, tt.want, resolve(t, tt.input))
			})
		}
	})

	// 2. Permission test (isolated)
	t.Run("inaccessible path", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("skipping permission test on Windows")
		}
		if os.Getuid() == 0 {
			t.Skip("skipping permission test when running as root")
		}

		tmpDir := t.TempDir()
		orgDir := filepath.Join(tmpDir, "org")
		require.NoError(t, os.Mkdir(orgDir, 0o755), "Failed to create org dir")

		// Ensure we are in a safe directory (tmpDir) before modifying permissions of orgDir
		clitest.Chdir(t, tmpDir)

		require.NoError(t, os.Chmod(orgDir, 0o000), "Failed to chmod")
		defer func() { _ = os.Chmod(orgDir, 0o755) }()

		// The test expects "org/project" because it can't stat "org" to see if it's a repo,
		// so it treats it as a name string.
		assert.Equal(t, repopath.Identifier{Root: "org/project"}, resolve(t, "org/project"))
	})

	// 3. Git repo resolution
	t.Run("git repo resolution", func(t *testing.T) {
		root := clitest.NewGitRepo(t).Dir
		otherRoot := clitest.NewGitRepo(t).Dir
		// Create common structure: root/sub/dir and a regular file root/web
		subDir := filepath.Join(root, "sub", "dir")
		require.NoError(t, os.MkdirAll(subDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "web"), []byte("file"), 0o644))

		// Also create a non-git temp dir with a plain folder inside it
		nonGitDir := t.TempDir()
		resolvedNonGit, err := filepath.EvalSymlinks(nonGitDir)
		require.NoError(t, err, "Failed to resolve symlinks")
		require.NoError(t, os.Mkdir(filepath.Join(resolvedNonGit, "plain"), 0o755))

		tests := []struct {
			name  string
			dir   string // directory to execute from
			input string
			want  repopath.Identifier
		}{
			{
				name:  "dot in subdir",
				dir:   filepath.Join(root, "sub", "dir"),
				input: ".",
				want:  repopath.Identifier{Root: root},
			},
			{
				name:  "relative path",
				dir:   filepath.Join(root, "sub"),
				input: "./",
				want:  repopath.Identifier{Root: root},
			},
			{
				name:  "explicit relative subdir resolves to enclosing repo",
				dir:   root,
				input: "./sub",
				want:  repopath.Identifier{Root: root},
			},
			{
				name:  "bare relative subdirectory stays a name",
				dir:   root,
				input: "sub",
				want:  repopath.Identifier{Root: "sub"},
			},
			{
				name:  "bare nested subdirectory stays a name",
				dir:   root,
				input: filepath.Join("sub", "dir"),
				want:  repopath.Identifier{Root: filepath.Join("sub", "dir")},
			},
			{
				name:  "bare regular file stays a name",
				dir:   root,
				input: "web",
				want:  repopath.Identifier{Root: "web"},
			},
			{
				name:  "bare non-git directory carries path candidate",
				dir:   resolvedNonGit,
				input: "plain",
				want:  repopath.Identifier{Root: "plain", PathCandidate: filepath.Join(resolvedNonGit, "plain")},
			},
			{
				name:  "bare local git repo root carries path candidate",
				dir:   filepath.Dir(root),
				input: filepath.Base(root),
				want:  repopath.Identifier{Root: filepath.Base(root), PathCandidate: root},
			},
			{
				name:  "absolute path",
				dir:   root,
				input: subDir,
				want:  repopath.Identifier{Root: root},
			},
			{
				name:  "parent traversal",
				dir:   filepath.Join(root, "sub", "dir"),
				input: "..",
				want:  repopath.Identifier{Root: root},
			},
			{
				name:  "non-git path returns absolute path",
				dir:   resolvedNonGit,
				input: ".",
				want:  repopath.Identifier{Root: resolvedNonGit},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				clitest.Chdir(t, tt.dir)
				got := resolve(t, tt.input)
				assert.Equal(t, tt.want, got)
			})
		}

		t.Run("symlinks", func(t *testing.T) {
			subLink := filepath.Join(root, "sub-link")
			if err := os.Symlink(filepath.Join(root, "sub"), subLink); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			otherLink := filepath.Join(root, "other-link")
			require.NoError(t, os.Symlink(otherRoot, otherLink))

			clitest.Chdir(t, root)
			assert.Equal(t, repopath.Identifier{Root: "sub-link"}, resolve(t, "sub-link"))
			assert.Equal(t, repopath.Identifier{Root: "other-link", PathCandidate: otherRoot}, resolve(t, "other-link"))
		})
	})
}

func TestRepoCommandsUseDaemonAPI(t *testing.T) {
	for _, action := range []string{"list", "show", "rename", "move", "delete", "merge"} {
		t.Run(action, func(t *testing.T) {
			root := filepath.ToSlash(t.TempDir())
			newPath := repoCommandTarget(t, action)
			source := map[string]any{"id": 11, "name": "source", "root_path": root, "created_at": "2026-01-01T00:00:00Z"}
			target := map[string]any{"id": 22, "name": "target", "root_path": newPath, "created_at": "2026-01-01T00:00:00Z"}
			var calls []string
			clitest.NewMockDaemon(t, clitest.MockRefineHooks{
				OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *clitest.MockRefineState) bool {
					if !strings.HasPrefix(r.URL.Path, "/api/repos") {
						return false
					}
					calls = append(calls, r.Method+" "+r.URL.Path)
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/api/repos":
						assert.Equal(t, "true", r.URL.Query().Get("review_counts"))
						require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"repos": []map[string]any{{"name": "source", "root_path": root, "count": 3, "review_count": 1}}, "total_count": 3}))
					case "/api/repos/detail":
						assert.Equal(t, "false", r.URL.Query().Get("by_path"))
						identifier := r.URL.Query().Get("identifier")
						repo := source
						if identifier == "target" {
							repo = target
						} else {
							assert.Equal(t, "source", identifier)
						}
						require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"repo": repo, "review_counts": true, "total_jobs": 3, "queued_jobs": 1, "completed_jobs": 2, "open_reviews": 1, "closed_reviews": 1}))
					default:
						var body map[string]any
						require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
						switch r.URL.Path {
						case "/api/repos/rename":
							assert.Equal(t, map[string]any{"identifier": "source", "name": "friendly", "by_path": false}, body)
							require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"repo": source}))
						case "/api/repos/move":
							assert.Equal(t, map[string]any{"repo_id": float64(11), "path": newPath, "identity": "local://" + filepath.FromSlash(newPath)}, body)
							w.WriteHeader(http.StatusNoContent)
						case "/api/repos/delete":
							assert.Equal(t, map[string]any{"repo_id": float64(11), "cascade": true}, body)
							w.WriteHeader(http.StatusNoContent)
						case "/api/repos/merge":
							assert.Equal(t, map[string]any{"source_id": float64(11), "target_id": float64(22)}, body)
							require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"moved": 3}))
						}
					}
					return true
				},
			})
			cases := map[string]struct {
				args   []string
				want   []string
				output []string
			}{
				"list":   {[]string{"list"}, []string{"GET /api/repos"}, []string{"Total: 1 repositories, 1 reviews", root + "  1"}},
				"show":   {[]string{"show", "source"}, []string{"GET /api/repos/detail"}, []string{"Jobs:       3 total", "Reviews:    2 total"}},
				"rename": {[]string{"rename", "source", "friendly"}, []string{"POST /api/repos/rename"}, []string{`Renamed repository to "friendly"`}},
				"move":   {[]string{"move", "source", newPath}, []string{"GET /api/repos/detail", "POST /api/repos/move"}, []string{`Moved repository "source" to ` + newPath}},
				"delete": {[]string{"delete", "--cascade", "--yes", "source"}, []string{"GET /api/repos/detail", "POST /api/repos/delete"}, []string{`Deleted repository "source" and 3 jobs`}},
				"merge":  {[]string{"merge", "--yes", "source", "target"}, []string{"GET /api/repos/detail", "GET /api/repos/detail", "POST /api/repos/merge"}, []string{`Merged 3 jobs from "source" into "target"`}},
			}
			tc := cases[action]
			command := repoCmd()
			command.SetArgs(tc.args)
			output := clitest.CaptureStdout(t, func() { require.NoError(t, command.Execute()) })
			assert.Equal(t, tc.want, calls)
			for _, want := range tc.output {
				assert.Contains(t, output, want)
			}
		})
	}
}

func repoCommandTarget(t *testing.T, action string) string {
	t.Helper()
	if action == "move" {
		return filepath.ToSlash(clitest.NewGitRepo(t).Dir)
	}
	return "/target"
}

func TestRepoCommandsRejectMissingReviewCounts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		path     string
		response map[string]any
	}{
		{"list", []string{"list"}, "/api/repos", map[string]any{"repos": []map[string]any{{"name": "source", "root_path": "/source", "count": 3}, {"name": "other", "root_path": "/other", "count": 2}}, "total_count": 5}},
		{"show", []string{"show", "source"}, "/api/repos/detail", map[string]any{"repo": map[string]any{"id": 11, "name": "source", "root_path": "/source", "created_at": "2026-01-01T00:00:00Z"}, "open_reviews": 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.NewMockDaemon(t, clitest.MockRefineHooks{
				OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *clitest.MockRefineState) bool {
					if r.URL.Path != tc.path {
						return false
					}
					w.Header().Set("Content-Type", "application/json")
					require.NoError(t, json.NewEncoder(w).Encode(tc.response))
					return true
				},
			})
			cmd := repoCmd()
			cmd.SetArgs(tc.args)
			output := clitest.CaptureStdout(t, func() {
				err := cmd.Execute()
				require.ErrorContains(t, err, "upgrade the daemon")
			})
			assert.Empty(t, output)
		})
	}
}

func TestRepoListAlignsWideNames(t *testing.T) {
	clitest.NewMockDaemon(t, clitest.MockRefineHooks{Routes: map[string]http.HandlerFunc{
		"/api/repos": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"repos": []map[string]any{
				{"name": "日本語レビュー", "root_path": "/src/japanese", "review_count": 3},
				{"name": "app", "root_path": "/src/app", "review_count": 2},
			}}))
		},
	}})
	cmd := repoCmd()
	cmd.SetArgs([]string{"list"})

	output := clitest.CaptureStdout(t, func() { require.NoError(t, cmd.Execute()) })

	// Each Japanese character fills two terminal columns, so the name fills 14.
	assert.Contains(t, output, "NAME            PATH           REVIEWS\n"+
		"日本語レビュー  /src/japanese  3\n"+
		"app             /src/app       2\n")
}

func setTestStdin(t *testing.T, data string) {
	t.Helper()
	input, err := os.CreateTemp(t.TempDir(), "stdin")
	require.NoError(t, err)
	t.Cleanup(func() { _ = input.Close() })
	_, err = input.WriteString(data)
	require.NoError(t, err)
	_, err = input.Seek(0, 0)
	require.NoError(t, err)
	original := os.Stdin
	os.Stdin = input
	t.Cleanup(func() { os.Stdin = original })
}

func TestRepoCommandsCancelBeforeMutation(t *testing.T) {
	for _, action := range []string{"delete", "merge"} {
		t.Run(action, func(t *testing.T) {
			var mutations int
			clitest.NewMockDaemon(t, clitest.MockRefineHooks{
				OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *clitest.MockRefineState) bool {
					if !strings.HasPrefix(r.URL.Path, "/api/repos") {
						return false
					}
					if r.Method != http.MethodGet {
						mutations++
						return true
					}
					identifier := r.URL.Query().Get("identifier")
					id := 11
					if identifier == "target" {
						id = 22
					}
					w.Header().Set("Content-Type", "application/json")
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"repo": map[string]any{"id": id, "name": identifier, "root_path": "/src/" + identifier, "created_at": "2026-01-01T00:00:00Z"}, "total_jobs": 3}))
					return true
				},
			})
			setTestStdin(t, "n\n")
			command := repoCmd()
			args := []string{action, "source"}
			if action == "merge" {
				args = append(args, "target")
			}
			command.SetArgs(args)
			output := clitest.CaptureStdout(t, func() { require.NoError(t, command.Execute()) })
			assert.Contains(t, output, "Cancelled")
			if action == "merge" {
				assert.Contains(t, output, "Source: source (/src/source)")
				assert.Contains(t, output, "Target: target (/src/target)")
			}
			assert.Zero(t, mutations)
		})
	}
}

func TestRepoCommandShowsDaemonError(t *testing.T) {
	clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		Routes: map[string]http.HandlerFunc{"/api/repos/detail": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"status": 404, "detail": "repository not found: missing"}))
		}},
	})
	command := repoShowCmd()
	command.SetArgs([]string{"missing"})
	err := command.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "repository not found: missing")
}

func TestRepoCommandsSendResolvedPathKind(t *testing.T) {
	for _, action := range []string{"show", "rename"} {
		t.Run(action, func(t *testing.T) {
			root := clitest.NewGitRepo(t).Dir
			clitest.Chdir(t, filepath.Dir(root))
			var calls int
			clitest.NewMockDaemon(t, clitest.MockRefineHooks{
				OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *clitest.MockRefineState) bool {
					if !strings.HasPrefix(r.URL.Path, "/api/repos/") {
						return false
					}
					calls++
					if action == "show" {
						assert.Equal(t, "/api/repos/detail", r.URL.Path)
						assert.Equal(t, root, r.URL.Query().Get("identifier"))
						assert.Equal(t, "true", r.URL.Query().Get("by_path"))
					} else {
						assert.Equal(t, "/api/repos/rename", r.URL.Path)
						var body map[string]any
						require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
						assert.Equal(t, map[string]any{"identifier": root, "name": "friendly", "by_path": true}, body)
					}
					w.Header().Set("Content-Type", "application/json")
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"repo": map[string]any{"id": 11, "name": "friendly", "root_path": root, "created_at": "2026-01-01T00:00:00+09:00"}, "review_counts": true}))
					return true
				},
			})
			command := repoCmd()
			args := []string{action, "./" + filepath.Base(root)}
			if action == "rename" {
				args = append(args, "friendly")
			}
			command.SetArgs(args)
			out := clitest.CaptureStdout(t, func() { require.NoError(t, command.Execute()) })
			if action == "show" {
				created := time.Date(2025, 12, 31, 15, 0, 0, 0, time.UTC)
				assert.Contains(t, out, "Created:    "+created.Local().Format(time.DateTime))
			}
			assert.Equal(t, 1, calls)
		})
	}
}

func TestRepoCommandExplicitServerDoesNotManageLocalDaemon(t *testing.T) {
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	origTransport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = origTransport })
	clitest.PatchServerAddr(t, "http://127.0.0.1:7373")
	origGet, origStart, origCleanup := lifecycle.GetAnyRunningDaemon, lifecycle.StartDaemonForEnsure, lifecycle.CleanupZombieDaemons
	origService := lifecycle.FindDaemonService
	t.Cleanup(func() {
		lifecycle.GetAnyRunningDaemon, lifecycle.StartDaemonForEnsure, lifecycle.CleanupZombieDaemons = origGet, origStart, origCleanup
		lifecycle.FindDaemonService = origService
	})
	var localCalls int
	lifecycle.GetAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { localCalls++; return nil, lifecycle.ErrDaemonNotRunning }
	lifecycle.StartDaemonForEnsure = func() error { localCalls++; return nil }
	lifecycle.CleanupZombieDaemons = func() int { localCalls++; return 0 }
	lifecycle.FindDaemonService = func(context.Context, int) (*lifecycle.DaemonService, error) { localCalls++; return nil, nil }
	command := repoCmd()
	command.SetArgs([]string{"rename", "project-a", "friendly"})
	command.SilenceUsage = true
	require.Error(t, command.Execute())
	assert.Zero(t, localCalls)
	command = daemonCmd()
	command.SetArgs([]string{"start"})
	command.SilenceUsage = true
	require.Error(t, command.Execute(), "daemon start must check the selected endpoint")
	assert.Zero(t, localCalls)
}

func TestRepoCommandWaitsForMutation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/ping" {
				clitest.NewMockRefineState().HandlePing(w, r)
				return
			}
			time.Sleep(31 * time.Second)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"repo":{"id":1,"name":"friendly","root_path":"/repo","created_at":"2026-01-01T00:00:00Z"}}`)
		}))
		origTransport := http.DefaultTransport
		http.DefaultTransport = server.Client().Transport
		t.Cleanup(func() { http.DefaultTransport = origTransport })
		clitest.PatchServerAddr(t, "http://127.0.0.1:7373")
		command := repoCmd()
		command.SetArgs([]string{"rename", "project-a", "friendly"})
		command.SilenceUsage = true
		require.NoError(t, command.Execute())
	})
}

func TestRepoCommandsRejectAmbiguousNames(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"show", []string{"show", "widgets"}},
		{"rename", []string{"rename", "widgets", "friendly"}},
		{"move", []string{"move", "widgets", clitest.NewGitRepo(t).Dir}},
		{"delete", []string{"delete", "--yes", "--cascade", "widgets"}},
		{"merge source", []string{"merge", "--yes", "widgets", "unique"}},
		{"merge target", []string{"merge", "--yes", "unique", "widgets"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mutations []string
			clitest.NewMockDaemon(t, clitest.MockRefineHooks{OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *clitest.MockRefineState) bool {
				if !strings.HasPrefix(r.URL.Path, "/api/repos/") {
					return false
				}
				if r.URL.Path != "/api/repos/detail" && r.URL.Path != "/api/repos/rename" {
					mutations = append(mutations, r.URL.Path)
					w.WriteHeader(http.StatusNoContent)
					return true
				}
				if r.URL.Query().Get("identifier") == "unique" {
					w.Header().Set("Content-Type", "application/json")
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"repo": map[string]any{"id": 1, "name": "unique", "root_path": "/src/unique", "created_at": "2026-01-01T00:00:00Z"}}))
					return true
				}
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusConflict)
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"status": 409, "detail": "repository name widgets is ambiguous; use a repository path:\n  /src/main\n  /src/worktree"}))
				return true
			}})
			command := repoCmd()
			command.SetArgs(tc.args)
			err := command.Execute()
			require.Error(t, err)
			require.ErrorContains(t, err, "ambiguous")
			require.ErrorContains(t, err, "/src/main")
			require.ErrorContains(t, err, "/src/worktree")
			assert.Empty(t, mutations)
		})
	}
}

func TestRepoRenameRecoveryHintUsesStoredPath(t *testing.T) {
	stalePath := filepath.Join(t.TempDir(), "removed-checkout")
	clitest.NewMockDaemon(t, clitest.MockRefineHooks{Routes: map[string]http.HandlerFunc{"/api/repos/rename": func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"repo": map[string]any{"id": 1, "name": "widgets", "root_path": stalePath, "created_at": "2026-01-01T00:00:00Z"}}))
	}}})
	command := repoCmd()
	command.SetArgs([]string{"rename", "unique", "widgets"})
	_, output := clitest.CaptureStdoutStderr(t, func() { require.NoError(t, command.Execute()) })
	assert.Contains(t, output, fmt.Sprintf("roborev repo move %q <new-path>", stalePath))
}

type fakeTrackedRepo struct {
	ID       int64
	Name     string
	RootPath string
	Jobs     int
}

func mountFakeRepoDaemon(t *testing.T, repos []*fakeTrackedRepo) *[]string {
	t.Helper()
	var mutations []string
	findByPath := func(path string) *fakeTrackedRepo {
		norm := filepath.ToSlash(path)
		for _, r := range repos {
			if filepath.ToSlash(r.RootPath) == norm {
				return r
			}
		}
		return nil
	}
	findByName := func(name string) []*fakeTrackedRepo {
		var matches []*fakeTrackedRepo
		for _, r := range repos {
			if r.Name == name {
				matches = append(matches, r)
			}
		}
		return matches
	}
	findByID := func(id int64) *fakeTrackedRepo {
		for _, r := range repos {
			if r.ID == id {
				return r
			}
		}
		return nil
	}
	writeJSON := func(w http.ResponseWriter, payload any) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(payload))
	}
	writeRepoJSON := func(w http.ResponseWriter, r *fakeTrackedRepo) {
		writeJSON(w, map[string]any{
			"repo":          map[string]any{"id": r.ID, "name": r.Name, "root_path": r.RootPath, "created_at": "2026-01-01T00:00:00Z"},
			"review_counts": true,
			"total_jobs":    r.Jobs,
		})
	}
	writeProblem := func(w http.ResponseWriter, status int, detail string) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"status": status, "detail": detail}))
	}

	clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		OnUnhandled: func(w http.ResponseWriter, r *http.Request, _ *clitest.MockRefineState) bool {
			if !strings.HasPrefix(r.URL.Path, "/api/repos/") {
				return false
			}
			switch r.URL.Path {
			case "/api/repos/detail":
				ident := r.URL.Query().Get("identifier")
				if r.URL.Query().Get("by_path") == "true" {
					repo := findByPath(ident)
					if repo == nil {
						writeProblem(w, http.StatusNotFound, "repository not found: "+ident)
						return true
					}
					writeRepoJSON(w, repo)
					return true
				}
				matches := findByName(ident)
				switch len(matches) {
				case 0:
					writeProblem(w, http.StatusNotFound, "repository not found: "+ident)
				case 1:
					writeRepoJSON(w, matches[0])
				default:
					var paths []string
					for _, m := range matches {
						paths = append(paths, m.RootPath)
					}
					writeProblem(w, http.StatusConflict, fmt.Sprintf("repository name %q is ambiguous; use a repository path:\n  %s", ident, strings.Join(paths, "\n  ")))
				}
				return true
			case "/api/repos/rename":
				var body struct {
					Identifier string `json:"identifier"`
					Name       string `json:"name"`
					ByPath     bool   `json:"by_path"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return true
				}
				var target *fakeTrackedRepo
				if body.ByPath {
					target = findByPath(body.Identifier)
					if target == nil {
						writeProblem(w, http.StatusNotFound, fmt.Sprintf("no repository found matching %q", body.Identifier))
						return true
					}
				} else {
					matches := findByName(body.Identifier)
					if len(matches) == 0 {
						writeProblem(w, http.StatusNotFound, fmt.Sprintf("no repository found matching %q", body.Identifier))
						return true
					}
					if len(matches) > 1 {
						var paths []string
						for _, m := range matches {
							paths = append(paths, m.RootPath)
						}
						writeProblem(w, http.StatusConflict, fmt.Sprintf("repository name %q is ambiguous; use a repository path:\n  %s", body.Identifier, strings.Join(paths, "\n  ")))
						return true
					}
					target = matches[0]
				}
				mutations = append(mutations, fmt.Sprintf("rename:%d:%s", target.ID, body.Name))
				target.Name = body.Name
				writeJSON(w, map[string]any{
					"repo": map[string]any{"id": target.ID, "name": target.Name, "root_path": target.RootPath, "created_at": "2026-01-01T00:00:00Z"},
				})
				return true
			case "/api/repos/move":
				var body struct {
					RepoID int64  `json:"repo_id"`
					Path   string `json:"path"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return true
				}
				target := findByID(body.RepoID)
				if !assert.NotNil(t, target) {
					w.WriteHeader(http.StatusNotFound)
					return true
				}
				mutations = append(mutations, fmt.Sprintf("move:%d", target.ID))
				w.WriteHeader(http.StatusNoContent)
				return true
			case "/api/repos/delete":
				var body struct {
					RepoID  int64 `json:"repo_id"`
					Cascade bool  `json:"cascade"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return true
				}
				target := findByID(body.RepoID)
				if !assert.NotNil(t, target) {
					w.WriteHeader(http.StatusNotFound)
					return true
				}
				mutations = append(mutations, fmt.Sprintf("delete:%d", target.ID))
				w.WriteHeader(http.StatusNoContent)
				return true
			case "/api/repos/merge":
				var body struct {
					SourceID int64 `json:"source_id"`
					TargetID int64 `json:"target_id"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return true
				}
				mutations = append(mutations, fmt.Sprintf("merge:%d->%d", body.SourceID, body.TargetID))
				writeJSON(w, map[string]any{"moved": 1})
				return true
			default:
				return false
			}
		},
	})
	return &mutations
}

func TestRepoCommandsBareSubdirUsesNameNotEnclosingRepo(t *testing.T) {
	appRepo := clitest.NewGitRepo(t).Dir
	webSubdir := filepath.Join(appRepo, "web")
	require.NoError(t, os.Mkdir(webSubdir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(appRepo, "notes"), []byte("hi"), 0o644))
	webRepo := filepath.ToSlash(t.TempDir())
	otherRepo := filepath.ToSlash(t.TempDir())
	moveTarget := repoCommandTarget(t, "move")

	t.Run("bare folder name selects tracked repo by name across all subcommands", func(t *testing.T) {
		cases := []struct {
			name         string
			args         []string
			wantOutput   string
			wantMutation []string
		}{
			{"show", []string{"show", "web"}, "Repository: web\n", nil},
			{"rename", []string{"rename", "web", "web-renamed"}, `Renamed repository to "web-renamed"`, []string{"rename:2:web-renamed"}},
			{"move", []string{"move", "web", moveTarget}, `Moved repository "web" to `, []string{"move:2"}},
			{"delete", []string{"delete", "--cascade", "--yes", "web"}, `Deleted repository "web" and 1 jobs`, []string{"delete:2"}},
			{"merge source", []string{"merge", "--yes", "web", "other"}, `Merged 1 jobs from "web" into "other"`, []string{"merge:2->3"}},
			{"merge target", []string{"merge", "--yes", "other", "web"}, `Merged 1 jobs from "other" into "web"`, []string{"merge:3->2"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clitest.Chdir(t, appRepo)
				mutations := mountFakeRepoDaemon(t, []*fakeTrackedRepo{
					{ID: 1, Name: "app", RootPath: filepath.ToSlash(appRepo), Jobs: 5},
					{ID: 2, Name: "web", RootPath: webRepo, Jobs: 1},
					{ID: 3, Name: "other", RootPath: otherRepo, Jobs: 2},
				})
				cmd := repoCmd()
				cmd.SetArgs(tc.args)
				output := clitest.CaptureStdout(t, func() { require.NoError(t, cmd.Execute()) })
				assert.Contains(t, output, tc.wantOutput)
				assert.Equal(t, tc.wantMutation, *mutations)
			})
		}
	})

	t.Run("bare folder name does not fall back to enclosing repo when name is untracked", func(t *testing.T) {
		cases := []struct {
			name    string
			args    []string
			wantErr string
		}{
			{"show", []string{"show", "web"}, "repository not found: web"},
			{"rename", []string{"rename", "web", "renamed"}, `no repository found matching "web"`},
			{"move", []string{"move", "web", moveTarget}, "repository not found: web"},
			{"delete", []string{"delete", "--cascade", "--yes", "web"}, "repository not found: web"},
			{"merge source", []string{"merge", "--yes", "web", "other"}, "repository not found: web"},
			{"merge target", []string{"merge", "--yes", "other", "web"}, "repository not found: web"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clitest.Chdir(t, appRepo)
				mutations := mountFakeRepoDaemon(t, []*fakeTrackedRepo{
					{ID: 1, Name: "app", RootPath: filepath.ToSlash(appRepo), Jobs: 5},
					{ID: 3, Name: "other", RootPath: otherRepo, Jobs: 2},
				})
				cmd := repoCmd()
				cmd.SetArgs(tc.args)
				err := cmd.Execute()
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Empty(t, *mutations)
			})
		}
	})

	t.Run("explicit relative or absolute path still resolves to enclosing repo", func(t *testing.T) {
		for _, target := range []string{"./web", webSubdir} {
			t.Run(target, func(t *testing.T) {
				clitest.Chdir(t, appRepo)
				mutations := mountFakeRepoDaemon(t, []*fakeTrackedRepo{
					{ID: 1, Name: "app", RootPath: filepath.ToSlash(appRepo), Jobs: 5},
					{ID: 2, Name: "web", RootPath: webRepo, Jobs: 1},
				})
				cmd := repoCmd()
				cmd.SetArgs([]string{"delete", "--cascade", "--yes", target})
				output := clitest.CaptureStdout(t, func() { require.NoError(t, cmd.Execute()) })
				assert.Contains(t, output, `Deleted repository "app" and 5 jobs`)
				assert.Equal(t, []string{"delete:1"}, *mutations)
			})
		}
	})

	t.Run("bare regular file does not shadow tracked repo name", func(t *testing.T) {
		clitest.Chdir(t, appRepo)
		mutations := mountFakeRepoDaemon(t, []*fakeTrackedRepo{
			{ID: 1, Name: "app", RootPath: filepath.ToSlash(appRepo), Jobs: 5},
			{ID: 2, Name: "notes", RootPath: webRepo, Jobs: 1},
		})
		cmd := repoCmd()
		cmd.SetArgs([]string{"delete", "--cascade", "--yes", "notes"})
		output := clitest.CaptureStdout(t, func() { require.NoError(t, cmd.Execute()) })
		assert.Contains(t, output, `Deleted repository "notes" and 1 jobs`)
		assert.Equal(t, []string{"delete:2"}, *mutations)
	})
}

func TestRepoCommandsBareLocalGitRepoDisambiguation(t *testing.T) {
	// The daemon tracks real paths. The macOS temp directory is a link.
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	localRepoDir := filepath.Join(parent, "web")
	require.NoError(t, os.Mkdir(localRepoDir, 0o755))
	localRepo := testutil.InitTestGitRepo(t, localRepoDir).Path()
	otherWeb := filepath.ToSlash(t.TempDir())
	extraRepo := filepath.ToSlash(t.TempDir())
	moveTarget := repoCommandTarget(t, "move")

	t.Run("resolves when name and local git repo refer to the same repo", func(t *testing.T) {
		clitest.Chdir(t, filepath.Dir(localRepo))
		mutations := mountFakeRepoDaemon(t, []*fakeTrackedRepo{
			{ID: 1, Name: "web", RootPath: filepath.ToSlash(localRepo), Jobs: 2},
		})
		cmd := repoCmd()
		cmd.SetArgs([]string{"delete", "--cascade", "--yes", "web"})
		output := clitest.CaptureStdout(t, func() { require.NoError(t, cmd.Execute()) })
		assert.Contains(t, output, `Deleted repository "web" and 2 jobs`)
		assert.Equal(t, []string{"delete:1"}, *mutations)
	})

	t.Run("resolves by path when local git repo has a different display name and no name matches", func(t *testing.T) {
		cases := []struct {
			name         string
			args         []string
			wantOutput   string
			wantMutation []string
		}{
			{"show", []string{"show", "web"}, "Repository: acme-web\n", nil},
			{"rename", []string{"rename", "web", "renamed"}, `Renamed repository to "renamed"`, []string{"rename:1:renamed"}},
			{"move", []string{"move", "web", moveTarget}, `Moved repository "acme-web" to `, []string{"move:1"}},
			{"delete", []string{"delete", "--cascade", "--yes", "web"}, `Deleted repository "acme-web" and 2 jobs`, []string{"delete:1"}},
			{"merge", []string{"merge", "--yes", "web", "extra"}, `Merged 1 jobs from "acme-web" into "extra"`, []string{"merge:1->3"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clitest.Chdir(t, filepath.Dir(localRepo))
				mutations := mountFakeRepoDaemon(t, []*fakeTrackedRepo{
					{ID: 1, Name: "acme-web", RootPath: filepath.ToSlash(localRepo), Jobs: 2},
					{ID: 3, Name: "extra", RootPath: extraRepo, Jobs: 1},
				})
				cmd := repoCmd()
				cmd.SetArgs(tc.args)
				output := clitest.CaptureStdout(t, func() { require.NoError(t, cmd.Execute()) })
				assert.Contains(t, output, tc.wantOutput)
				assert.Equal(t, tc.wantMutation, *mutations)
			})
		}
	})

	t.Run("resolves tracked non-git directory by path when no name matches", func(t *testing.T) {
		nonGitParent := t.TempDir()
		plainDir := filepath.Join(nonGitParent, "plain")
		require.NoError(t, os.Mkdir(plainDir, 0o755))
		resolvedPlain, err := filepath.EvalSymlinks(plainDir)
		require.NoError(t, err)
		clitest.Chdir(t, filepath.Dir(resolvedPlain))
		mutations := mountFakeRepoDaemon(t, []*fakeTrackedRepo{
			{ID: 1, Name: "acme-plain", RootPath: filepath.ToSlash(resolvedPlain), Jobs: 1},
		})
		cmd := repoCmd()
		cmd.SetArgs([]string{"delete", "--cascade", "--yes", "plain"})
		output := clitest.CaptureStdout(t, func() { require.NoError(t, cmd.Execute()) })
		assert.Contains(t, output, `Deleted repository "acme-plain" and 1 jobs`)
		assert.Equal(t, []string{"delete:1"}, *mutations)
	})

	t.Run("resolves by name when local git repo is untracked", func(t *testing.T) {
		clitest.Chdir(t, filepath.Dir(localRepo))
		mutations := mountFakeRepoDaemon(t, []*fakeTrackedRepo{
			{ID: 2, Name: "web", RootPath: otherWeb, Jobs: 3},
		})
		cmd := repoCmd()
		cmd.SetArgs([]string{"delete", "--cascade", "--yes", "web"})
		output := clitest.CaptureStdout(t, func() { require.NoError(t, cmd.Execute()) })
		assert.Contains(t, output, `Deleted repository "web" and 3 jobs`)
		assert.Equal(t, []string{"delete:2"}, *mutations)
	})

	t.Run("rejects ambiguity when bare local git repo and tracked name refer to different repos", func(t *testing.T) {
		cases := []struct {
			name string
			args []string
		}{
			{"show", []string{"show", "web"}},
			{"rename", []string{"rename", "web", "renamed"}},
			{"move", []string{"move", "web", moveTarget}},
			{"delete", []string{"delete", "--cascade", "--yes", "web"}},
			{"merge source", []string{"merge", "--yes", "web", "extra"}},
			{"merge target", []string{"merge", "--yes", "extra", "web"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clitest.Chdir(t, filepath.Dir(localRepo))
				mutations := mountFakeRepoDaemon(t, []*fakeTrackedRepo{
					{ID: 1, Name: "acme-web", RootPath: filepath.ToSlash(localRepo), Jobs: 2},
					{ID: 2, Name: "web", RootPath: otherWeb, Jobs: 3},
					{ID: 3, Name: "extra", RootPath: extraRepo, Jobs: 1},
				})
				cmd := repoCmd()
				cmd.SetArgs(tc.args)
				err := cmd.Execute()
				require.Error(t, err)
				assert.Contains(t, err.Error(), "ambiguous")
				assert.Contains(t, err.Error(), otherWeb)
				assert.Contains(t, err.Error(), filepath.ToSlash(localRepo))
				assert.Empty(t, *mutations)
			})
		}
	})

	t.Run("rejects duplicate-name ambiguity even when a matching local git repo exists", func(t *testing.T) {
		clitest.Chdir(t, filepath.Dir(localRepo))
		mutations := mountFakeRepoDaemon(t, []*fakeTrackedRepo{
			{ID: 1, Name: "web", RootPath: filepath.ToSlash(localRepo), Jobs: 2},
			{ID: 2, Name: "web", RootPath: otherWeb, Jobs: 3},
		})
		cmd := repoCmd()
		cmd.SetArgs([]string{"delete", "--cascade", "--yes", "web"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ambiguous")
		assert.Contains(t, err.Error(), otherWeb)
		assert.Contains(t, err.Error(), filepath.ToSlash(localRepo))
		assert.Empty(t, *mutations)
	})

	t.Run("reports not found using the input name when neither name nor path is tracked", func(t *testing.T) {
		clitest.Chdir(t, filepath.Dir(localRepo))
		mutations := mountFakeRepoDaemon(t, nil)
		cmd := repoCmd()
		cmd.SetArgs([]string{"delete", "--cascade", "--yes", "web"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "repository not found: web")
		assert.Empty(t, *mutations)
	})

	t.Run("propagates non-404 daemon error from name lookup", func(t *testing.T) {
		clitest.Chdir(t, filepath.Dir(localRepo))
		var pathChecks int
		clitest.NewMockDaemon(t, clitest.MockRefineHooks{
			Routes: map[string]http.HandlerFunc{
				"/api/repos/detail": func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("by_path") == "true" {
						pathChecks++
					}
					w.Header().Set("Content-Type", "application/problem+json")
					w.WriteHeader(http.StatusInternalServerError)
					assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"status": 500, "detail": "database unavailable"}))
				},
			},
		})
		cmd := repoCmd()
		cmd.SetArgs([]string{"show", "web"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "database unavailable")
		assert.Zero(t, pathChecks)
	})

	t.Run("propagates non-404 daemon error from path lookup", func(t *testing.T) {
		clitest.Chdir(t, filepath.Dir(localRepo))
		clitest.NewMockDaemon(t, clitest.MockRefineHooks{
			Routes: map[string]http.HandlerFunc{
				"/api/repos/detail": func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/problem+json")
					if r.URL.Query().Get("by_path") == "false" {
						w.WriteHeader(http.StatusNotFound)
						assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"status": 404, "detail": "repository not found: web"}))
						return
					}
					w.WriteHeader(http.StatusInternalServerError)
					assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"status": 500, "detail": "database unavailable"}))
				},
			},
		})
		cmd := repoCmd()
		cmd.SetArgs([]string{"show", "web"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "database unavailable")
	})
}
