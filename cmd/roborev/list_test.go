//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

type repoSetupResult struct {
	workingDir string
	repo       *TestGitRepo
	extraArgs  []string
}

func TestNormalizeListFile(t *testing.T) {
	repoRoot := filepath.Join(t.TempDir(), "repo")
	for _, tc := range []struct {
		name string
		file string
		want string
	}{
		{name: "native separator", file: filepath.Join("pkg", "a.go"), want: "pkg/a.go"},
		{name: "literal backslash", file: `pkg\a.go`, want: filepath.ToSlash(`pkg\a.go`)},
		{name: "repo relative from subdirectory", file: "pkg/a.go", want: "pkg/a.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizeListFile(repoRoot, tc.file))
		})
	}
}

type listTestCase struct {
	registeredRepo string
	name           string
	args           []string
	handler        http.HandlerFunc
	repoSetup      func(t *testing.T) repoSetupResult
	check          func(t *testing.T, output string, query string, repo *TestGitRepo, wd string)
	wantOutput     []string
	notWantOutput  []string
	wantError      string
	wantQuery      []string
	notWantQuery   []string
	wantStderr     []string
	notWantStderr  []string
}

func assertListContainsAll(t *testing.T, name, subject string, wants []string) {
	t.Helper()
	for _, want := range wants {
		assert.Contains(t, subject, want, "expected %s to contain %q", name, want)
	}
}

func assertListNotContainsAny(t *testing.T, name, subject string, notWants []string) {
	t.Helper()
	for _, notWant := range notWants {
		assert.NotContains(t, subject, notWant, "expected %s NOT to contain %q", name, notWant)
	}
}

func TestListCommand(t *testing.T) {
	otherRepo, err := filepath.Abs("/some/other/repo")
	require.NoError(t, err)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	started := now.Add(-10 * time.Second)
	finished := now.Add(-5 * time.Second)
	passVerdict := "P"
	failVerdict := "F"
	testJobs := []storage.ReviewJob{
		{
			ID:         1,
			WebURL:     "https://reviews.example/team/reviews/1",
			GitRef:     "abc1234567890",
			RepoName:   "myrepo",
			Agent:      "test",
			Status:     storage.JobStatusDone,
			Verdict:    &passVerdict,
			StartedAt:  &started,
			FinishedAt: &finished,
		},
		{
			ID:       2,
			GitRef:   "def4567890123",
			RepoName: "myrepo",
			Agent:    "codex",
			Status:   storage.JobStatusQueued,
			Verdict:  &failVerdict,
		},
	}

	// Helper to create a handler that returns a specific list of jobs
	jobsHandler := func(jobs []storage.ReviewJob, hasMore bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/jobs" {
				json.NewEncoder(w).Encode(map[string]any{
					"jobs":     jobs,
					"has_more": hasMore,
				})
			}
		}
	}

	// Helper to create a handler that returns an error
	errorHandler := func(code int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/jobs" {
				w.WriteHeader(code)
				w.Write([]byte(body))
			}
		}
	}

	tests := []listTestCase{
		{
			name:       "tabular output shows jobs",
			args:       []string{},
			handler:    jobsHandler(testJobs, false),
			wantOutput: []string{"Verdict", "abc1234", "myrepo", "test", "done", "P", "F"},
			check: func(t *testing.T, output string, query string, repo *TestGitRepo, wd string) {
				lines := strings.Split(strings.TrimSpace(output), "\n")
				require.Len(t, lines, 3)
				assert.Equal(t, []string{"ID", "SHA", "Repo", "Agent", "Status", "Verdict", "Time"}, strings.Fields(lines[0]))
				assert.Equal(t, "P", strings.Fields(lines[1])[5])
				assert.Equal(t, "F", strings.Fields(lines[2])[5])
			},
		},
		{
			name:    "json output passes through raw response",
			args:    []string{"--json"},
			handler: jobsHandler(testJobs, true),
			check: func(t *testing.T, output string, query string, repo *TestGitRepo, wd string) {
				var parsed []storage.ReviewJob
				require.NoError(t, json.Unmarshal([]byte(output), &parsed), "json output not valid JSON\noutput: %s", output)
				require.Len(t, parsed, 2)
				assert.Equal(t, "https://reviews.example/team/reviews/1", parsed[0].WebURL)
				require.NotNil(t, parsed[0].Verdict)
				assert.Equal(t, "P", *parsed[0].Verdict)
				require.NotNil(t, parsed[1].Verdict)
				assert.Equal(t, "F", *parsed[1].Verdict)
			},
		},
		{
			name:       "has_more shows hint in tabular mode",
			args:       []string{},
			handler:    jobsHandler(testJobs, true),
			wantOutput: []string{"more results available"},
		},
		{
			name:       "empty results shows message",
			args:       []string{},
			handler:    jobsHandler([]storage.ReviewJob{}, false),
			wantOutput: []string{"No jobs found"},
		},
		{
			name:      "non-2xx response returns error",
			args:      []string{},
			handler:   errorHandler(http.StatusInternalServerError, "database locked"),
			wantError: "500",
		},
		{
			name:      "non-2xx response returns error with --json",
			args:      []string{"--json"},
			handler:   errorHandler(http.StatusBadRequest, "invalid status filter"),
			wantError: "400",
		},
		{
			name:      "query params pass through correctly",
			args:      []string{"--status", "done", "--limit", "10"},
			handler:   jobsHandler([]storage.ReviewJob{}, false),
			wantQuery: []string{"status=done", "limit=10"},
		},
		{
			name:      "canceled status passes through",
			args:      []string{"--status", "canceled"},
			handler:   jobsHandler([]storage.ReviewJob{}, false),
			wantQuery: []string{"status=canceled"},
		},
		{
			name:      "analysis filters normalize and pass through",
			args:      []string{"--analysis-type", "refactor", "--file", filepath.Join("pkg", "a.go")},
			handler:   jobsHandler([]storage.ReviewJob{}, false),
			wantQuery: []string{"analysis_type=refactor", "analysis_file=pkg%2Fa.go"},
		},
		{
			name: "absolute file with repo subdirectory",
			repoSetup: func(t *testing.T) repoSetupResult {
				repo := newTestGitRepo(t)
				dir := filepath.Join(repo.Dir, "pkg")
				require.NoError(t, os.Mkdir(dir, 0o755))
				return repoSetupResult{workingDir: t.TempDir(), repo: repo, extraArgs: []string{"--repo", dir, "--file", filepath.Join(dir, "rule.go")}}
			},
			handler:   jobsHandler([]storage.ReviewJob{}, false),
			wantQuery: []string{"analysis_file=pkg%2Frule.go"},
		},
		{
			name: "files column appears for recorded metadata",
			args: []string{"--all-branches"},
			handler: jobsHandler([]storage.ReviewJob{
				{
					ID:            1,
					GitRef:        "refactor",
					RepoName:      "myrepo",
					Agent:         "test",
					Status:        storage.JobStatusDone,
					Verdict:       &passVerdict,
					AnalysisFiles: []string{"pkg/a.go", "cmd/b.go"},
				},
				{
					ID:            2,
					GitRef:        "fix",
					RepoName:      "myrepo",
					Agent:         "codex",
					Status:        storage.JobStatusRunning,
					Verdict:       &failVerdict,
					AnalysisFiles: []string{"internal/c.go"},
				},
				{
					ID:            3,
					GitRef:        "queued",
					RepoName:      "myrepo",
					Agent:         "test",
					Status:        storage.JobStatusQueued,
					AnalysisFiles: []string{"pkg/d.go"},
				},
				{
					ID:            4,
					GitRef:        "failed",
					RepoName:      "myrepo",
					Agent:         "test",
					Status:        storage.JobStatusFailed,
					Verdict:       new(string),
					AnalysisFiles: []string{"pkg/e.go"},
				},
			}, false),
			wantOutput: []string{"Files", "P", "F", "-", "pkg/a.go", "cmd/b.go", "internal/c.go", "pkg/d.go", "pkg/e.go"},
			check: func(t *testing.T, output string, query string, repo *TestGitRepo, wd string) {
				lines := strings.Split(strings.TrimSpace(output), "\n")
				t.Logf("Files-layout list output:\n%s", output)
				require.Len(t, lines, 5)
				assert.Equal(t, []string{"ID", "SHA", "Repo", "Agent", "Status", "Verdict", "Time", "Files"}, strings.Fields(lines[0]))
				for row, want := range []struct {
					verdict string
					files   string
				}{
					{verdict: "P", files: "pkg/a.go, cmd/b.go"},
					{verdict: "F", files: "internal/c.go"},
					{verdict: "-", files: "pkg/d.go"},
					{verdict: "-", files: "pkg/e.go"},
				} {
					line := strings.TrimSpace(lines[row+1])
					fields := strings.Fields(line)
					require.GreaterOrEqual(t, len(fields), 6)
					assert.Equal(t, want.verdict, fields[5])
					require.GreaterOrEqual(t, len(line), len(want.files))
					assert.Equal(t, want.files, line[len(line)-len(want.files):])
				}
			},
		},
		{
			name:           "explicit --repo to non-git path sends no branch",
			registeredRepo: otherRepo,
			args:           []string{"--repo", "/some/other/repo"},
			handler:        jobsHandler([]storage.ReviewJob{}, false),
			wantQuery: []string{
				"repo=" + url.QueryEscape(otherRepo),
			},
			notWantQuery: []string{"branch="},
		},
		{
			name: "explicit --repo to cwd repo still auto-resolves branch",
			repoSetup: func(t *testing.T) repoSetupResult {
				repo := newTestGitRepo(t)
				repo.CommitFile("file.txt", "content", "initial")
				// We want to pass repo.Dir as --repo arg
				return repoSetupResult{workingDir: repo.Dir, repo: repo, extraArgs: []string{"--repo", repo.Dir}}
			},
			handler:   jobsHandler([]storage.ReviewJob{}, false),
			wantQuery: []string{"branch="},
		},
		{
			name:         "--all-branches omits branch filter",
			args:         []string{"--all-branches"},
			handler:      jobsHandler([]storage.ReviewJob{}, false),
			notWantQuery: []string{"branch="},
		},
		{
			name:      "--all-branches and --branch conflict",
			args:      []string{"--all-branches", "--branch", "main"},
			handler:   jobsHandler([]storage.ReviewJob{}, false),
			wantError: "--branch and --all-branches are mutually exclusive",
		},
		{
			name: "worktree sends main repo path as repo param",
			repoSetup: func(t *testing.T) repoSetupResult {
				repo := newTestGitRepo(t)
				repo.CommitFile("file.txt", "content", "initial")
				worktreeDir := t.TempDir()
				os.Remove(worktreeDir)
				repo.Run("worktree", "add", "-b", "wt-branch", worktreeDir)
				return repoSetupResult{workingDir: worktreeDir, repo: repo, extraArgs: nil}
			},
			handler: jobsHandler([]storage.ReviewJob{}, false),
			check: func(t *testing.T, output string, query string, repo *TestGitRepo, wd string) {
				assert.Contains(t, query, url.QueryEscape(repo.Dir), "expected main repo path in query")
				assert.Contains(t, query, "branch=wt-branch", "expected branch in query")
				assert.NotContains(t, query, url.QueryEscape(wd), "expected worktree path NOT in query")
			},
		},
		{
			name:      "--open sends closed=false query param",
			args:      []string{"--open"},
			handler:   jobsHandler([]storage.ReviewJob{}, false),
			wantQuery: []string{"closed=false"},
		},
		{
			name:      "--closed sends closed=true query param",
			args:      []string{"--closed"},
			handler:   jobsHandler([]storage.ReviewJob{}, false),
			wantQuery: []string{"closed=true"},
		},
		{
			name:      "--unaddressed alias sends closed=false query param",
			args:      []string{"--unaddressed"},
			handler:   jobsHandler([]storage.ReviewJob{}, false),
			wantQuery: []string{"closed=false"},
		},
		{
			name:      "--closed and --open conflict",
			args:      []string{"--closed", "--open"},
			handler:   jobsHandler([]storage.ReviewJob{}, false),
			wantError: "if any flags in the group",
		},
		{
			name:      "--closed and --unaddressed conflict",
			args:      []string{"--closed", "--unaddressed"},
			handler:   jobsHandler([]storage.ReviewJob{}, false),
			wantError: "if any flags in the group",
		},
		{
			name: "workspace mode suppresses auto-detected branch",
			repoSetup: func(t *testing.T) repoSetupResult {
				// Create a non-git parent dir (workspace mode)
				parent := t.TempDir()
				return repoSetupResult{
					workingDir: parent,
					repo:       nil,
					extraArgs:  nil,
				}
			},
			handler:      jobsHandler([]storage.ReviewJob{}, false),
			wantQuery:    []string{"repo_prefix="},
			notWantQuery: []string{"branch="},
		},
		{
			name: "workspace mode honors explicit --branch",
			repoSetup: func(t *testing.T) repoSetupResult {
				parent := t.TempDir()
				return repoSetupResult{
					workingDir: parent,
					repo:       nil,
					extraArgs:  []string{"--branch", "main"},
				}
			},
			handler:   jobsHandler([]storage.ReviewJob{}, false),
			wantQuery: []string{"repo_prefix=", "branch=main", "branch_include_empty=true"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runListTest(t, tc)
		})
	}
}

func runListTest(t *testing.T, tc listTestCase) {
	// Setup repo and cwd
	var extraArgs []string
	var wd string
	var repo *TestGitRepo
	if tc.repoSetup != nil {
		res := tc.repoSetup(t)
		wd, repo, extraArgs = res.workingDir, res.repo, res.extraArgs
	} else {
		repo = newTestGitRepo(t)
		repo.CommitFile("file.txt", "content", "initial")
		wd = repo.Dir
	}
	chdir(t, wd)

	// Setup mock daemon to capture query and handle request
	var capturedQuery string
	registered := tc.registeredRepo
	if registered == "" && repo != nil {
		registered = repo.Dir
	}
	detail := testutil.RegisteredPath(registered, registered)
	wrapperHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/repos/detail" {
			detail(w, r)
			return
		}
		if r.URL.Path == "/api/jobs" && capturedQuery == "" {
			capturedQuery = r.URL.RawQuery
		}
		if tc.handler != nil {
			tc.handler(w, r)
		}
	})
	daemonFromHandler(t, wrapperHandler)

	// Execute command
	var cmdErr error
	var stderr bytes.Buffer
	output := captureStdout(t, func() {
		cmd := listCmd()
		cmd.SetErr(&stderr)
		args := append(tc.args, extraArgs...)
		cmd.SetArgs(args)
		cmdErr = cmd.Execute()
	})

	// Verify error
	if tc.wantError != "" {
		require.Error(t, cmdErr, "expected error but got none")
		assert.Contains(t, cmdErr.Error(), tc.wantError)
	} else {
		require.NoError(t, cmdErr)
	}

	// Verify string output
	assertListContainsAll(t, "output", output, tc.wantOutput)
	assertListNotContainsAny(t, "output", output, tc.notWantOutput)

	assertListContainsAll(t, "stderr", stderr.String(), tc.wantStderr)
	assertListNotContainsAny(t, "stderr", stderr.String(), tc.notWantStderr)

	// Verify query parameters
	assertListContainsAll(t, "query", capturedQuery, tc.wantQuery)
	assertListNotContainsAny(t, "query", capturedQuery, tc.notWantQuery)

	// Custom checks
	if tc.check != nil {
		tc.check(t, output, capturedQuery, repo, wd)
	}
}

func TestListHints(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		workspace bool
		probe     string
		wantHint  string
		wantCalls int32
	}{
		{name: "workspace singular text", workspace: true, probe: "singular", wantHint: "the daemon has 3 matching jobs in 1 repo;", wantCalls: 2},
		{name: "workspace keeps filters", workspace: true, wantHint: "the daemon has 3 matching jobs in 2 repos", wantCalls: 2},
		{name: "no jobs anywhere", workspace: true, probe: "empty", wantCalls: 2},
		{name: "probe failure", workspace: true, probe: "fail", wantCalls: 2},
		{name: "auto branch", wantHint: "other branches have matching jobs; run again with --all-branches", wantCalls: 2},
		{name: "explicit branch", args: []string{"--branch", "main"}, wantCalls: 1},
		{name: "JSON pagination", args: []string{"--json", "--limit", "1"}, wantHint: "hint: more jobs exist; raise --limit", wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			handler := func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/jobs" {
					return
				}
				call := calls.Add(1)
				jobs, stats := []storage.ReviewJob{}, storage.JobStats{Total: new(0), RepoCount: new(0)}
				if call == 2 {
					q := r.URL.Query()
					assert.Equal(t, "true", q.Get("omit_prompt"))
					if tc.workspace {
						assert.Empty(t, q.Get("repo_prefix"))
						assert.Empty(t, q.Get("omit_stats"))
						assert.Equal(t, "true", q.Get("include_totals"))
						assert.Equal(t, "failed", q.Get("status"))
					} else {
						assert.NotEmpty(t, q.Get("repo"))
						assert.Empty(t, q.Get("branch"))
						assert.Empty(t, q.Get("branch_include_empty"))
					}
					if tc.probe == "fail" {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
				}
				hasMore := r.URL.Query().Get("limit") == "1" && tc.probe != "empty"
				if hasMore {
					jobs, stats = []storage.ReviewJob{{ID: 1, RepoPath: "/repos/a"}}, storage.JobStats{Total: new(3), RepoCount: new(2)}
				}
				if tc.probe == "singular" {
					stats.RepoCount = new(1)
				}
				response := map[string]any{"jobs": jobs, "has_more": hasMore}
				if q := r.URL.Query(); q.Get("omit_stats") != "true" && q.Get("include_totals") == "true" {
					response["stats"] = stats
				}
				writeJSON(w, response)
			}
			lt := listTestCase{args: tc.args, handler: handler}
			if tc.workspace {
				lt.args = []string{"--json", "--status", "failed"}
				if tc.probe == "singular" {
					lt.args, lt.wantOutput = []string{"--status", "failed"}, []string{"No jobs found."}
				}
				lt.repoSetup = func(t *testing.T) repoSetupResult { return repoSetupResult{workingDir: t.TempDir()} }
			}
			if tc.wantHint != "" {
				lt.wantStderr = []string{tc.wantHint}
			} else {
				lt.notWantStderr = []string{"hint:"}
			}
			lt.check = func(t *testing.T, output, query string, repo *TestGitRepo, wd string) {
				assert.Equal(t, tc.wantCalls, calls.Load())
				if tc.workspace && tc.probe != "singular" {
					assert.Equal(t, "[]\n", output)
				}
			}
			runListTest(t, lt)
		})
	}
}

func TestOutsideRepoHintListsCompletedFixJobs(t *testing.T) {
	db := testutil.OpenTestDB(t)
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	daemonFromHandler(t, server.Handler())
	var seeds []storage.ReviewJob
	for range 2 {
		repo, err := db.GetOrCreateRepo(t.TempDir())
		require.NoError(t, err)
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "main", Agent: "test", JobType: storage.JobTypeFix})
		require.NoError(t, err)
		_, err = db.ClaimJob("worker")
		require.NoError(t, err)
		require.NoError(t, db.CompleteFixJob(job.ID, "test", "fix output", "patch"))
		job.RepoPath = repo.RootPath
		seeds = append(seeds, *job)
	}
	outside := t.TempDir()
	for _, mode := range []string{"fix", "compact"} {
		var stderr bytes.Buffer
		out, err := runWithOutput(t, outside, func(cmd *cobra.Command) error {
			cmd.SetErr(&stderr)
			if mode == "fix" {
				return runFixList(cmd, "", true, false, false, false)
			}
			return runCompact(cmd, compactOptions{allBranches: true})
		})
		require.NoError(t, err)
		assert.Contains(t, out, "No open jobs found.")
		assert.Contains(t, stderr.String(), "in 2 repos;")
	}
	for _, seed := range seeds {
		var err error
		out := captureStdout(t, func() {
			cmd := listCmd()
			cmd.SetArgs([]string{"--repo", seed.RepoPath, "--all-branches", "--json"})
			err = cmd.Execute()
		})
		require.NoError(t, err)
		var jobs []storage.ReviewJob
		require.NoError(t, json.Unmarshal([]byte(out), &jobs))
		require.Len(t, jobs, 1)
		assert.Equal(t, seed.ID, jobs[0].ID)
	}
}

func TestExplicitRepoFilters(t *testing.T) {
	db := testutil.OpenTestDB(t)
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	daemonFromHandler(t, server.Handler())
	repo := testutil.InitTestRepo(t)
	t.Run("job list through link", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(repo.Root)
		require.NoError(t, err)
		nested := filepath.Join(root, "component")
		require.NoError(t, os.Mkdir(nested, 0o755))
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(nested, alias); err != nil {
			t.Skip(err)
		}
		for _, path := range []string{root, nested} {
			_, err := db.GetOrCreateRepo(path)
			require.NoError(t, err)
		}
		cmd := newRootCmd()
		cmd.SetArgs([]string{"job", "list", "--repo", alias})
		require.ErrorContains(t, cmd.Execute(), "inside registered repository")
	})
	const synced = "github.com/org/synced"
	_, err := db.GetOrCreateRepoByIdentity(synced, "")
	require.NoError(t, err)
	gone := t.TempDir()
	for _, path := range []string{gone, "C:/archives/project"} {
		_, err := db.GetOrCreateRepo(path)
		require.NoError(t, err)
	}
	require.NoError(t, os.Remove(gone))
	unknown := testutil.NewGitRepo(t)
	for _, cmd := range [][]string{{"report", "cost"}, {"report", "summary"}, {"job", "list"}} {
		for _, tc := range []struct {
			name, path string
			code       int
		}{
			{"missing", filepath.Join(repo.Root, "missing"), 4},
			{"unknown", unknown.Root, 4},
			{"removed", gone, 0},
			{"synced", synced, 0},
			{"windows", "C:/archives/project", 0},
		} {
			t.Run(strings.Join(cmd, " ")+"/"+tc.name, func(t *testing.T) {
				root := newRootCmd()
				var stderr, stdout bytes.Buffer
				root.SetErr(&stderr)
				root.SetOut(&stdout)
				out := captureStdout(t, func() {
					assert.Equal(t, tc.code, executeCLI(root, append(cmd, "--json", "--repo", tc.path)), stderr.String())
				})
				if tc.code != 0 {
					assert.Empty(t, out+stdout.String())
					var failure struct {
						Error struct {
							Message string `json:"message"`
							Hint    string `json:"hint"`
						} `json:"error"`
					}
					require.NoError(t, json.Unmarshal(stderr.Bytes(), &failure), stderr.String())
					assert.Contains(t, failure.Error.Message, tc.path)
					assert.Contains(t, failure.Error.Hint, "roborev repo list")
				}
			})
		}
	}
}

func TestLinkedOnlyRepoFilters(t *testing.T) {
	db := testutil.OpenTestDB(t)
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	daemonFromHandler(t, server.Handler())
	_, linked := setupWorktree(t)
	linked, err := filepath.EvalSymlinks(linked)
	require.NoError(t, err)
	repo, err := db.GetOrCreateRepo(linked)
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "HEAD", Branch: "wt-branch", Agent: "test"})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, db.MarkJobAgentInvoked(job.ID, "worker", "test"))
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "review"))
	t.Chdir(linked)
	for _, cmd := range [][]string{{"report", "cost"}, {"report", "summary"}, {"job", "list"}} {
		for _, path := range []string{linked, "."} {
			root := newRootCmd()
			var stderr bytes.Buffer
			root.SetErr(&stderr)
			out := captureStdout(t, func() {
				assert.Zero(t, executeCLI(root, append(cmd, "--json", "--repo", path)), stderr.String())
			})
			switch cmd[1] {
			case "cost":
				var cost storage.CostAggregate
				require.NoError(t, json.Unmarshal([]byte(out), &cost))
				assert.Equal(t, 1, cost.JobsTotal)
			case "summary":
				var summary storage.Summary
				require.NoError(t, json.Unmarshal([]byte(out), &summary))
				assert.Equal(t, 1, summary.Overview.Total)
			case "list":
				var jobs []storage.ReviewJob
				require.NoError(t, json.Unmarshal([]byte(out), &jobs))
				require.Len(t, jobs, 1)
				assert.Equal(t, job.ID, jobs[0].ID)
			}
		}
	}
}

func TestRepoSymlinkParent(t *testing.T) {
	db := testutil.OpenTestDB(t)
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	daemonFromHandler(t, server.Handler())
	target, err := filepath.EvalSymlinks(testutil.InitTestRepo(t).Root)
	require.NoError(t, err)
	outer, err := filepath.EvalSymlinks(testutil.InitTestRepo(t).Root)
	require.NoError(t, err)
	sub := filepath.Join(target, "src")
	require.NoError(t, os.Mkdir(sub, 0o755))
	link := filepath.Join(outer, "link")
	if err := os.Symlink(sub, link); err != nil {
		t.Skip(err)
	}
	for ref, path := range map[string]string{"target": target, "outer": outer} {
		repo, err := db.GetOrCreateRepo(path)
		require.NoError(t, err)
		_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: ref, Agent: "test"})
		require.NoError(t, err)
	}
	parent, err := os.Stat(link + "/..")
	require.NoError(t, err)
	root, err := os.Stat(target)
	require.NoError(t, err)
	if !os.SameFile(parent, root) {
		t.Skip("filesystem cleans .. before following links")
	}
	t.Chdir(outer)
	t.Run("list", func(t *testing.T) {
		cmd := listCmd()
		cmd.SetArgs([]string{"--repo", "link/..", "--all-branches", "--json"})
		out := captureStdout(t, func() { assert.NoError(t, cmd.Execute()) })
		var jobs []storage.ReviewJob
		require.NoError(t, json.Unmarshal([]byte(out), &jobs))
		require.Len(t, jobs, 1)
		assert.Equal(t, "target", jobs[0].GitRef)
	})
	t.Run("delete", func(t *testing.T) {
		cmd := repoCmd()
		cmd.SetArgs([]string{"delete", "--cascade", "--yes", link + "/.."})
		assert.ErrorContains(t, cmd.Execute(), "pass the resolved path")
		for _, path := range []string{target, outer} {
			_, err := db.GetRepoByPath(path)
			assert.NoError(t, err)
		}
	})
	for _, path := range []string{outer + "/missing/..", link + "/../removed"} {
		clean := filepath.Clean(path)
		_, err := db.GetOrCreateRepo(clean)
		require.NoError(t, err)
		cmd := repoCmd()
		cmd.SetArgs([]string{"delete", "--cascade", "--yes", path})
		assert.ErrorContains(t, cmd.Execute(), "pass the resolved path")
		_, err = db.GetRepoByPath(clean)
		assert.NoError(t, err)
	}
}
