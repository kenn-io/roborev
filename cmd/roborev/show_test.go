package main

// Tests for the show command

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/version"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestShowOpenFailedReviewHint(t *testing.T) {
	for _, tc := range []struct {
		name     string
		closed   bool
		verdict  *int
		jobType  string
		command  string
		wantNext string
	}{
		{name: "open failed", verdict: new(0), jobType: storage.JobTypeReview, command: "roborev", wantNext: `roborev job comment --job 7 -m "<what changed>" && roborev job close 7`},
		{name: "selected daemon", verdict: new(0), jobType: storage.JobTypeReview, command: "roborev --server '127.0.0.1:7777'", wantNext: `roborev --server '127.0.0.1:7777' job comment --job 7 -m "<what changed>" && roborev --server '127.0.0.1:7777' job close 7`},
		{name: "closed failed", closed: true, verdict: new(0), jobType: storage.JobTypeReview},
		{name: "open passing", verdict: new(1), jobType: storage.JobTypeReview},
		{name: "unknown verdict", jobType: storage.JobTypeReview},
		{name: "fix output", verdict: new(0), jobType: storage.JobTypeFix},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hint := openReviewHint(storage.Review{
				JobID: 7, Closed: tc.closed, VerdictBool: tc.verdict,
				Job: &storage.ReviewJob{ID: 7, JobType: tc.jobType},
			}, nil, tc.command)
			if tc.wantNext == "" {
				assert.Nil(t, hint)
				return
			}
			require.NotNil(t, hint)
			assert.Equal(t, "review_open", hint.Code)
			assert.Equal(t, "review 7 is open. After its findings are fixed or answered, record what changed and close it", hint.Message)
			if runtime.GOOS != "windows" {
				assert.Equal(t, tc.wantNext, hint.Next)
			}
		})
	}
	for _, tc := range []struct {
		name     string
		prompt   bool
		wantHint bool
	}{
		{name: "open failed", wantHint: true},
		{name: "prompt", prompt: true},
	} {
		for _, jsonOutput := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%t", tc.name, jsonOutput), func(t *testing.T) {
				isolateDaemonSelection(t)
				mockReviewDaemon(t, storage.Review{
					JobID: 7, Agent: "test", Output: "Finding", Prompt: "Instructions",
					VerdictBool: new(0),
					Job:         &storage.ReviewJob{ID: 7, JobType: storage.JobTypeReview},
				})
				ep := lifecycle.GetDaemonEndpoint()
				lifecycle.GetAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
					return &daemon.RuntimeInfo{Network: ep.Network, Address: ep.Address, Version: version.Version}, nil
				}
				args := []string{"job", "show", "--job", "7"}
				content := "Finding"
				if tc.prompt {
					args = append(args, "--prompt")
					content = "Instructions"
				}
				if jsonOutput {
					args = append(args, "--json")
				}
				run := runCLI(t, args...)
				require.NoError(t, run.err)
				if jsonOutput {
					assert.Empty(t, run.stderr)
					var result map[string]json.RawMessage
					require.NoError(t, json.Unmarshal([]byte(run.stdout), &result))
					if tc.wantHint {
						var hints []map[string]string
						require.NoError(t, json.Unmarshal(result["hints"], &hints))
						require.Len(t, hints, 1)
						assert.Equal(t, "review_open", hints[0]["code"])
					} else {
						assert.NotContains(t, result, "hints")
					}
					return
				}
				assert.Equal(t, "Review for job 7 (by test)\n------------------------------------------------------------\n"+content+"\n", run.stdout)
				if tc.wantHint {
					assert.Contains(t, run.stderr, "hint: review 7 is open.")
				} else {
					assert.Empty(t, run.stderr)
				}
			})
		}
	}
}

// TestShowPanelMemberHintClosesSynthesis follows the hint from a failing panel
// member against a real daemon: it must close the run's synthesis parent, which
// is what open-review listings report, and stop suggesting a close afterwards.
func TestShowPanelMemberHintClosesSynthesis(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("follows the Unix shell form of the hint")
	}
	isolateDaemonSelection(t)
	db := testutil.OpenTestDB(t)
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	daemonFromHandler(t, server.Handler())
	ep := lifecycle.GetDaemonEndpoint()
	lifecycle.GetAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
		return &daemon.RuntimeInfo{Network: ep.Network, Address: ep.Address, Version: version.Version}, nil
	}

	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	runUUID := testUUID("member-hint-run")
	members, synthesis, err := db.EnqueuePanelRun([]storage.EnqueueOpts{{
		RepoID: repo.ID, GitRef: "base..head", Agent: "test", JobType: storage.JobTypeRange,
		PanelRunUUID: &runUUID, PanelRole: storage.PanelRoleMember, PanelMemberName: "alpha",
	}}, storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "base..head", Agent: "test", JobType: storage.JobTypeSynthesis,
		PanelRunUUID: &runUUID, PanelRole: storage.PanelRoleSynthesis, PanelName: "single",
	})
	require.NoError(t, err)
	require.Len(t, members, 1)
	member := members[0]
	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, member.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, member.ID, "test", "prompt", "- High - Member finding"))
	require.NoError(t, db.MaybeReleasePanelSynthesis(runUUID))
	claimed, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, synthesis.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, synthesis.ID, "test", "prompt", "- High - Member finding"))

	type showOutput struct {
		Panel *showPanelBlock `json:"panel"`
		Hints []cliHint       `json:"hints"`
	}
	showMember := func() showOutput {
		t.Helper()
		run := runCLI(t, "job", "show", "--job", strconv.FormatInt(member.ID, 10), "--json")
		require.NoError(t, run.err, run.stderr)
		var out showOutput
		require.NoError(t, json.Unmarshal([]byte(run.stdout), &out))
		return out
	}

	out := showMember()
	require.NotNil(t, out.Panel)
	assert.Equal(t, synthesis.ID, out.Panel.SynthesisJobID)
	assert.Equal(t, "single", out.Panel.Name)
	require.Len(t, out.Panel.Members, 1)
	assert.Equal(t, member.ID, out.Panel.Members[0].JobID)
	require.Len(t, out.Hints, 1)
	assert.Equal(t, "review_open", out.Hints[0].Code)
	assert.Equal(t, fmt.Sprintf("review %d is a panel member; its combined review %d is open and can hold findings from other reviewers. Read review %d, and after all its findings are fixed or answered, record what changed and close it", member.ID, synthesis.ID, synthesis.ID), out.Hints[0].Message)

	// Run the suggested commands exactly as the hint prints them.
	for command := range strings.SplitSeq(strings.ReplaceAll(out.Hints[0].Next, `"<what changed>"`, "fixed"), " && ") {
		args := strings.Fields(command)
		require.Equal(t, "roborev", args[0])
		run := runCLI(t, args[1:]...)
		require.NoError(t, run.err, run.stderr)
	}

	parent, err := db.GetReviewByJobID(synthesis.ID)
	require.NoError(t, err)
	assert.True(t, parent.Closed, "the hint must close the synthesis parent")
	memberReview, err := db.GetReviewByJobID(member.ID)
	require.NoError(t, err)
	assert.False(t, memberReview.Closed, "the matching member stays as it was")

	out = showMember()
	require.NotNil(t, out.Panel, "the member still identifies its parent once the parent is closed")
	assert.Equal(t, synthesis.ID, out.Panel.SynthesisJobID)
	assert.Empty(t, out.Hints, "no close hint once the parent is closed")
}

func TestShowPanelMemberHintRequiresOpenFailedSynthesis(t *testing.T) {
	member := storage.Review{
		JobID: 5, VerdictBool: new(0),
		Job: &storage.ReviewJob{ID: 5, JobType: storage.JobTypeRange, PanelRole: storage.PanelRoleMember},
	}
	for _, tc := range []struct {
		name      string
		synthesis *storage.ReviewJob
		wantHint  bool
	}{
		{name: "open failed parent", synthesis: &storage.ReviewJob{ID: 9, Closed: new(false), Verdict: new("F")}, wantHint: true},
		{name: "parent not found", synthesis: nil},
		{name: "parent has no review yet", synthesis: &storage.ReviewJob{ID: 9}},
		{name: "closed parent", synthesis: &storage.ReviewJob{ID: 9, Closed: new(true), Verdict: new("F")}},
		{name: "passing parent", synthesis: &storage.ReviewJob{ID: 9, Closed: new(false), Verdict: new("P")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hint := openReviewHint(member, tc.synthesis, "roborev")
			if !tc.wantHint {
				assert.Nil(t, hint)
				return
			}
			require.NotNil(t, hint)
			assert.Contains(t, hint.Next, "job close 9")
			assert.NotContains(t, hint.Next, "job close 5")
		})
	}
}

func TestShowHintPowerShellConditionalClose(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("exercises Windows PowerShell")
	}
	hint := openReviewHint(storage.Review{
		JobID: 7, VerdictBool: new(0), Job: &storage.ReviewJob{ID: 7, JobType: storage.JobTypeReview},
	}, nil, "roborev")
	for _, tc := range []struct {
		name string
		code int
		want string
	}{{"comment succeeds", 0, "comment\nclose"}, {"comment fails", 1, "comment"}} {
		t.Run(tc.name, func(t *testing.T) {
			script := fmt.Sprintf(`function roborev { $args[1]; $global:LASTEXITCODE = %d }; `, tc.code) + hint.Next
			output, err := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
			require.NoError(t, err, "%s", output)
			assert.Equal(t, tc.want, strings.TrimSpace(strings.ReplaceAll(string(output), "\r\n", "\n")))
		})
	}
}

func TestShowHintFollowupTargetsSelectedDaemon(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("commands use the Unix shell on this platform")
	}
	for _, network := range []string{"tcp", "unix"} {
		t.Run(network, func(t *testing.T) {
			isolateDaemonSelection(t)
			selectedWrites, defaultWrites := make(chan string, 2), make(chan string, 2)
			handler := func(name string, writes chan<- string) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/ping":
						writeJSON(w, map[string]any{"ok": true, "service": "roborev", "version": version.Version})
					case "/api/review":
						assert.Equal(t, "7", r.URL.Query().Get("job_id"))
						writeJSON(w, storage.Review{JobID: 7, Output: name, VerdictBool: new(0), Job: &storage.ReviewJob{ID: 7, JobType: storage.JobTypeReview}})
					case "/api/comment", "/api/review/close":
						writes <- r.URL.Path
						if r.URL.Path == "/api/comment" {
							w.WriteHeader(http.StatusCreated)
						}
						writeJSON(w, map[string]any{})
					default:
						writeJSON(w, map[string]any{})
					}
				})
			}
			defaultServer := httptest.NewServer(handler("unrelated review", defaultWrites))
			t.Cleanup(defaultServer.Close)
			lifecycle.GetAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) {
				return &daemon.RuntimeInfo{Network: "tcp", Address: strings.TrimPrefix(defaultServer.URL, "http://"), Version: version.Version}, nil
			}
			selected := httptest.NewUnstartedServer(handler("selected review", selectedWrites))
			addr := ""
			if network == "unix" {
				// Keep the socket below the Unix path length limit on macOS too.
				dir, err := os.MkdirTemp("/tmp", "rr-show-*")
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })
				addr = filepath.Join(dir, "daemon's socket")
				listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", addr)
				require.NoError(t, err)
				require.NoError(t, selected.Listener.Close())
				selected.Listener = listener
				addr = "unix://" + addr
			}
			selected.Start()
			t.Cleanup(selected.Close)
			if network == "tcp" {
				addr = selected.URL
			}
			args := []string{"--server", addr, "job", "show", "--job", "7"}
			run := runCLI(t, args...)
			require.NoError(t, run.err)
			require.Contains(t, run.stdout, "selected review")
			parts := strings.SplitN(run.stderr, ": roborev ", 2)
			require.Len(t, parts, 2)
			next := "roborev " + strings.TrimSpace(parts[1])
			commands := strings.Split(next, " && ")
			require.Len(t, commands, 2)
			for _, command := range commands {
				parsed, err := exec.CommandContext(t.Context(), "sh", "-c", `roborev() { printf '%s\000' "$@"; }; `+command).Output()
				require.NoError(t, err)
				followup := runCLI(t, strings.Split(strings.TrimSuffix(string(parsed), "\x00"), "\x00")...)
				require.NoError(t, followup.err)
			}
			assert.Empty(t, defaultWrites)
			require.Len(t, selectedWrites, 2)
			assert.Equal(t, "/api/comment", <-selectedWrites)
			assert.Equal(t, "/api/review/close", <-selectedWrites)
		})
	}
}

func TestShowCommandArgParsing(t *testing.T) {
	tests := []struct {
		name         string
		args         []string
		setupRepo    func(*TestGitRepo)
		wantQueryHas []string
		wantQueryNot []string
		validate     func(t *testing.T, repo *TestGitRepo, query string)
	}{
		{
			name: "numeric ref resolvable in repo treated as SHA not job ID",
			args: []string{"12345"},
			setupRepo: func(r *TestGitRepo) {
				r.Run("tag", "-a", "12345", "-m", "release")
			},
			wantQueryHas: []string{"sha="},
			wantQueryNot: []string{"job_id="},
			validate: func(t *testing.T, repo *TestGitRepo, query string) {
				tagSHA := repo.Run("rev-parse", "12345^{commit}")
				assert.Contains(t, query, tagSHA[:7])
			},
		},
		{
			name:         "numeric non-resolvable treated as job ID",
			args:         []string{"99999"},
			wantQueryHas: []string{"job_id=99999"},
			wantQueryNot: []string{"sha="},
		},
		{
			name:         "non-numeric argument treated as SHA",
			args:         []string{"abc123def"},
			wantQueryHas: []string{"sha=abc123def"},
			wantQueryNot: []string{"job_id="},
		},
		{
			name: "flag --job forces job ID interpretation even when ref is resolvable",
			args: []string{"--job", "12345"},
			setupRepo: func(r *TestGitRepo) {
				r.Run("tag", "12345")
			},
			wantQueryHas: []string{"job_id=12345"},
			wantQueryNot: []string{"sha="},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newTestGitRepo(t)
			repo.CommitFile("file.txt", "content", "initial commit")
			if tt.setupRepo != nil {
				tt.setupRepo(repo)
			}

			getQuery := mockReviewDaemon(t, storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("LGTM"),
				ID:          1, JobID: 42, Output: "LGTM", Agent: "test",
			})

			chdir(t, repo.Dir)
			_ = runShowCmd(t, tt.args...)

			q := getQuery()
			for _, s := range tt.wantQueryHas {
				assert.Contains(t, q, s)
			}
			for _, s := range tt.wantQueryNot {
				assert.NotContains(t, q, s)
			}

			if tt.validate != nil {
				tt.validate(t, repo, q)
			}
		})
	}
}

func TestShowOutputFormat(t *testing.T) {
	tests := []struct {
		name           string
		argsFunc       func(sha string) []string
		wantOutputFunc func(shortSHA string) string
		notOutput      string
	}{
		{
			name:           "job ID shows 'Review for job X (by agent)'",
			argsFunc:       func(sha string) []string { return []string{"--job", "42"} },
			wantOutputFunc: func(shortSHA string) string { return "Review for job 42 (by codex)" },
			notOutput:      "(job 42, by",
		},
		{
			name:           "SHA shows 'Review for abc123 (job X, by agent)'",
			argsFunc:       func(sha string) []string { return []string{sha} },
			wantOutputFunc: func(shortSHA string) string { return fmt.Sprintf("Review for %s (job 42, by codex)", shortSHA) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newTestGitRepo(t)
			commitSHA := repo.CommitFile("file.txt", "content", "initial commit")
			shortSHA := commitSHA[:7]

			mockReviewDaemon(t, storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Test review output"),
				ID:          1, JobID: 42, Output: "exe\u009b.\u202epng می\u200cروم 👩\u200d💻", Agent: "codex",
			})

			chdir(t, repo.Dir)

			args := tt.argsFunc(commitSHA)
			output := runShowCmd(t, args...)

			expected := tt.wantOutputFunc(shortSHA)

			assert.Contains(t, output, expected)
			assert.Contains(t, output, "exe.png می\u200cروم 👩\u200d💻")
			if tt.notOutput != "" {
				assert.NotContains(t, output, tt.notOutput)
			}
		})
	}
}

func TestShowNamesReviewedRange(t *testing.T) {
	ref := strings.Repeat("a", 40) + ".." + strings.Repeat("b", 40)
	mockReviewDaemon(t, storage.Review{
		ID: 1, JobID: 42, Output: "No issues found.", Agent: "test",
		Job: &storage.ReviewJob{ID: 42, GitRef: ref},
	})

	output := runShowCmd(t, "--job", "42")

	assert.Contains(t, output, "Review for job 42 (by test)\nRange: aaaaaaa..bbbbbbb\n")
}

func TestShowOmitsRangeForTaskLabel(t *testing.T) {
	mockReviewDaemon(t, storage.Review{
		ID: 1, JobID: 42, Output: "Task complete.", Agent: "test",
		Job: &storage.ReviewJob{ID: 42, JobType: storage.JobTypeTask, GitRef: "release-1..release-2"},
	})

	output := runShowCmd(t, "--job", "42")
	assert.Contains(t, output, "Task complete.")
	assert.NotContains(t, output, "Range:")
}

func TestShowTokenUsageSummary(t *testing.T) {
	for _, tc := range []struct {
		name, usage, want string
	}{
		{"sessions only", `{"cost_usd":0,"provider_session_ids":["plan","fix"],"expected_provider_sessions":2}`, ""},
		{"priced", `{"cost_usd":0.42,"has_cost":true}`, "Tokens: ~$0.42"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockReviewDaemon(t, storage.Review{
				ID: 1, JobID: 42, Output: "Fix completed", Agent: "test",
				Job: &storage.ReviewJob{ID: 42, TokenUsage: tc.usage},
			})
			output := runShowCmd(t, "--job", "42")
			if tc.want == "" {
				assert.NotContains(t, output, "Tokens:")
			} else {
				assert.Contains(t, output, tc.want)
			}
		})
	}
}

func TestShowKeepsCharactersWholeInUnresolvedRef(t *testing.T) {
	repo := newTestGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial commit")
	mockReviewDaemon(t, storage.Review{ID: 1, JobID: 42, Output: "LGTM", Agent: "test"})
	chdir(t, repo.Dir)

	assert.Contains(t, runShowCmd(t, "исправление"), "Review for исп (job 42")
}

func TestShowOutsideGitRepo(t *testing.T) {
	t.Run("no args outside git repo returns guidance error", func(t *testing.T) {
		nonGitDir := t.TempDir()
		chdir(t, nonGitDir)

		mockReviewDaemon(t, storage.Review{})

		cmd := showCmd()
		cmd.SetArgs([]string{})
		err := cmd.Execute()
		require.ErrorContains(t, err, "not in a git repository")
		require.ErrorContains(t, err, "job ID")
	})

	t.Run("job ID outside git repo still works", func(t *testing.T) {
		nonGitDir := t.TempDir()
		chdir(t, nonGitDir)

		getQuery := mockReviewDaemon(t, storage.Review{
			VerdictBool: testutil.ReviewFixtureVerdict("LGTM"),
			ID:          1, JobID: 42, Output: "LGTM", Agent: "test",
		})

		output := runShowCmd(t, "--job", "42")
		q := getQuery()
		assert.Contains(t, q, "job_id=42")
		assert.Contains(t, output, "LGTM")
	})
}

func TestShowJSONOutput(t *testing.T) {
	repo := newTestGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial commit")

	mockReviewDaemon(t, storage.Review{
		WebURL:      "https://reviews.example/team/reviews/42",
		VerdictBool: testutil.ReviewFixtureVerdict("LGTM"),
		ID:          1, JobID: 42, Output: "LGTM", Agent: "test",
	})

	chdir(t, repo.Dir)

	output := runShowCmd(t, "--job", "42", "--json")

	t.Run("outputs valid JSON", func(t *testing.T) {
		var parsed storage.Review
		err := json.Unmarshal([]byte(output), &parsed)
		require.NoError(t, err, "invalid JSON output")
		assert.EqualValues(t, 42, parsed.JobID)
		assert.Equal(t, "LGTM", parsed.Output)
		assert.Equal(t, "test", parsed.Agent)
		assert.Equal(t, "https://reviews.example/team/reviews/42", parsed.WebURL)
	})

	t.Run("skips formatted header", func(t *testing.T) {
		assert.NotContains(t, output, "Review for")
		assert.NotContains(t, output, "---")
	})
}

func TestShowIncludesComments(t *testing.T) {
	repo := newTestGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial commit")

	review := storage.Review{
		VerdictBool: testutil.ReviewFixtureVerdict("Found issues"),
		ID:          1, JobID: 42, Output: "Found issues", Agent: "test",
	}
	responses := []storage.Response{
		{
			ID:        1,
			Responder: "alice",
			Response:  "This is expected",
			CreatedAt: time.Date(2025, 6, 1, 10, 30, 0, 0, time.UTC),
		},
	}

	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/review":
			json.NewEncoder(w).Encode(review)
		case "/api/comments":
			json.NewEncoder(w).Encode(map[string]any{
				"responses": responses,
			})
		}
	}))

	chdir(t, repo.Dir)
	output := runShowCmd(t, "--job", "42")

	assert.Contains(t, output, "Found issues")
	assert.Contains(t, output, "--- Comments ---")
	assert.Contains(t, output, "alice")
	assert.Contains(t, output, "This is expected")
}

func TestShowDirtyReviewSkipsBaseCommitLegacyComments(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "text", args: []string{"--job", "42"}},
		{name: "json", args: []string{"--job", "42", "--json"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			repo := newTestGitRepo(t)
			repo.CommitFile("file.txt", "content", "initial commit")
			commitID := int64(42)
			review := storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Dirty review output"),
				ID:          1, JobID: 42, Output: "Dirty review output", Agent: "test",
				Job: &storage.ReviewJob{
					ID:       42,
					CommitID: &commitID,
					GitRef:   "dirty",
					JobType:  storage.JobTypeDirty,
				},
			}
			var sawLegacy bool
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/review":
					assert.NoError(json.NewEncoder(w).Encode(review))
				case "/api/comments":
					switch r.URL.RawQuery {
					case "job_id=42":
						assert.NoError(json.NewEncoder(w).Encode(map[string]any{
							"responses": []storage.Response{{
								ID:        1,
								Responder: "alice",
								Response:  "dirty job comment",
								CreatedAt: time.Date(2026, 6, 1, 10, 30, 0, 0, time.UTC),
							}},
						}))
					case "commit_id=42":
						sawLegacy = true
						assert.NoError(json.NewEncoder(w).Encode(map[string]any{
							"responses": []storage.Response{{
								ID:        2,
								Responder: "bob",
								Response:  "base commit comment",
								CreatedAt: time.Date(2026, 6, 1, 10, 31, 0, 0, time.UTC),
							}},
						}))
					default:
						http.Error(w, "unexpected query: "+r.URL.RawQuery, http.StatusBadRequest)
					}
				}
			}))

			chdir(t, repo.Dir)
			output := runShowCmd(t, tt.args...)

			assert.False(sawLegacy, "dirty show must not fetch legacy comments for the base commit")
			assert.Contains(output, "dirty job comment")
			assert.NotContains(output, "base commit comment")
		})
	}
}

func TestShowPromptForJob(t *testing.T) {
	for _, status := range []storage.JobStatus{storage.JobStatusQueued, storage.JobStatusRunning, storage.JobStatusFailed, storage.JobStatusCanceled} {
		t.Run(string(status), func(t *testing.T) {
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/review":
					http.Error(w, "not found", http.StatusNotFound)
				case "/api/jobs":
					assert.Equal(t, "id=42", r.URL.RawQuery)
					writeJobs(w, []storage.ReviewJob{{ID: 42, Agent: "codex", Status: status, Prompt: "Review this diff please"}})
				default:
					http.Error(w, "unexpected path: "+r.URL.Path, http.StatusBadRequest)
				}
			}))
			output := runShowCmd(t, "--job", "42", "--prompt")
			assert.Contains(t, output, "\nReview this diff please\n")
			assert.Contains(t, output, "codex")
		})
	}

	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/review":
			http.Error(w, "not found", http.StatusNotFound)
		case "/api/jobs":
			writeJobs(w, []storage.ReviewJob{{ID: 42, Agent: "codex", Status: storage.JobStatusFailed, Prompt: "Review this diff please"}})
		default:
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusBadRequest)
		}
	}))
	var review storage.Review
	require.NoError(t, json.Unmarshal([]byte(runShowCmd(t, "--job", "42", "--prompt", "--json")), &review))
	assert.Equal(t, "Review this diff please", review.Prompt)
	cmd := showCmd()
	cmd.SetArgs([]string{"--job", "42"})
	require.ErrorContains(t, cmd.Execute(), "job 42 has no review: it failed")

	t.Run("completed review uses stored review prompt", func(t *testing.T) {
		mockReviewDaemon(t, storage.Review{JobID: 42, Agent: "codex", Prompt: "Completed review instructions", Job: &storage.ReviewJob{ID: 42, Status: storage.JobStatusDone}})
		assert.Contains(t, runShowCmd(t, "--job", "42", "--prompt"), "\nCompleted review instructions\n")
	})

	t.Run("queued job without a stored prompt reports its state", func(t *testing.T) {
		daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/review":
				http.Error(w, "not found", http.StatusNotFound)
			case "/api/jobs":
				writeJobs(w, []storage.ReviewJob{
					{
						ID:     42,
						Agent:  "codex",
						Status: storage.JobStatusQueued,
						Prompt: "",
					},
				})
			}
		}))

		cmd := showCmd()
		cmd.SetArgs([]string{"--job", "42", "--prompt"})
		err := cmd.Execute()
		require.ErrorContains(t, err, "job 42 has no review yet: it is queued")
	})
}

// A skipped job has no review because no agent ran. show reports the skip and
// its reason, in text and JSON, instead of a missing review.
func TestShowSkippedJob(t *testing.T) {
	const reason = "nothing to review in abc1234: the diff is empty"
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/review":
			http.Error(w, "not found", http.StatusNotFound)
		case "/api/jobs":
			writeJobs(w, []storage.ReviewJob{{
				ID: 42, GitRef: "aaaaaaa..bbbbbbb", Agent: "codex", Status: storage.JobStatusSkipped, SkipReason: reason,
			}})
		default:
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusBadRequest)
		}
	}))

	assert.Contains(t, runShowCmd(t, "--job", "42"), "Job 42 was skipped: "+reason+"\nRange: aaaaaaa..bbbbbbb\n")

	var review storage.Review
	require.NoError(t, json.Unmarshal([]byte(runShowCmd(t, "--job", "42", "--json")), &review))
	require.NotNil(t, review.Job)
	assert.Equal(t, storage.JobStatusSkipped, review.Job.Status)
	assert.Equal(t, reason, review.Job.SkipReason)
}

// A job without a review reports why, so a caller can tell whether to keep
// waiting. A missing job ID stays distinguishable from a job without a review.
func TestShowJobWithoutReviewReportsState(t *testing.T) {
	waitHint := "wait for the review: roborev job wait --job 42"
	for _, tc := range []struct {
		name        string
		jobs        []storage.ReviewJob
		wantMessage string
		wantHint    string
	}{
		{name: "queued", jobs: []storage.ReviewJob{{ID: 42, Status: storage.JobStatusQueued}}, wantMessage: "job 42 has no review yet: it is queued", wantHint: waitHint},
		{name: "running", jobs: []storage.ReviewJob{{ID: 42, Status: storage.JobStatusRunning}}, wantMessage: "job 42 has no review yet: it is running", wantHint: waitHint},
		{name: "canceled", jobs: []storage.ReviewJob{{ID: 42, Status: storage.JobStatusCanceled}}, wantMessage: "job 42 has no review: it was canceled", wantHint: "run 'roborev job show --help' for usage and examples"},
		{name: "failed", jobs: []storage.ReviewJob{{ID: 42, Status: storage.JobStatusFailed, Error: "agent exited with status 2"}}, wantMessage: "job 42 has no review: it failed: agent exited with status 2", wantHint: "run 'roborev job show --help' for usage and examples"},
		{name: "failed without reason", jobs: []storage.ReviewJob{{ID: 42, Status: storage.JobStatusFailed}}, wantMessage: "job 42 has no review: it failed", wantHint: "run 'roborev job show --help' for usage and examples"},
		{name: "missing", jobs: []storage.ReviewJob{}, wantMessage: "job 42 not found", wantHint: "run 'roborev job show --help' for usage and examples"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			isolateCLIErrorGlobals(t)
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/review":
					http.Error(w, "not found", http.StatusNotFound)
				case "/api/jobs":
					assert.Equal("42", r.URL.Query().Get("id"))
					writeJobs(w, tc.jobs)
				default:
					http.Error(w, "unexpected path: "+r.URL.Path, http.StatusBadRequest)
				}
			}))

			code, stdout, stderr := executeCLISearch("job", "show", "--job", "42")
			assert.Equal(1, code)
			assert.Empty(stdout)
			assert.Equal("Error: "+tc.wantMessage+"\nhint: "+tc.wantHint+"\n", stderr)

			code, stdout, stderr = executeCLISearch("job", "show", "--job", "42", "--json")
			assert.Equal(1, code)
			assert.Empty(stdout)
			var envelope struct {
				Error struct {
					Code     string `json:"code"`
					Message  string `json:"message"`
					Hint     string `json:"hint"`
					ExitCode int    `json:"exit_code"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(stderr), &envelope), stderr)
			assert.Equal("runtime", envelope.Error.Code)
			assert.Equal(tc.wantMessage, envelope.Error.Message)
			assert.Equal(tc.wantHint, envelope.Error.Hint)
			assert.Equal(1, envelope.Error.ExitCode)
		})
	}
}

func TestShowSkippedCommit(t *testing.T) {
	const reason = "all changed files are excluded by exclude_patterns"
	skippedReview := storage.ReviewJob{ID: 1, Agent: "test", JobType: storage.JobTypeReview, Status: storage.JobStatusSkipped, SkipReason: reason}
	for _, tc := range []struct {
		name    string
		args    []string
		jobs    []storage.ReviewJob
		want    string
		wantErr string
	}{
		{name: "queued prompt", args: []string{"--prompt"}, jobs: []storage.ReviewJob{{ID: 1, JobType: storage.JobTypeReview, Status: storage.JobStatusQueued, Prompt: "Inspect changes"}}, want: "Inspect changes"},
		{name: "head by default", jobs: []storage.ReviewJob{skippedReview}, want: "Job 1 was skipped: " + reason},
		{name: "head ref", args: []string{"HEAD"}, jobs: []storage.ReviewJob{skippedReview}, want: "Job 1 was skipped: " + reason},
		{name: "full sha", args: []string{"<sha>"}, jobs: []storage.ReviewJob{skippedReview}, want: "Job 1 was skipped: " + reason},
		{
			name: "jobs the commit lookup ignores",
			jobs: []storage.ReviewJob{
				{ID: 4, JobType: storage.JobTypeFix, Status: storage.JobStatusDone},
				{ID: 3, JobType: storage.JobTypeClassify, Status: storage.JobStatusSkipped, SkipReason: "no design review needed"},
				{ID: 2, JobType: storage.JobTypeReview, PanelRole: storage.PanelRoleMember, Status: storage.JobStatusSkipped, SkipReason: "member skipped"},
				skippedReview,
			},
			want: "Job 1 was skipped: " + reason,
		},
		{
			name:    "failed",
			jobs:    []storage.ReviewJob{{ID: 1, JobType: storage.JobTypeReview, Status: storage.JobStatusFailed, Error: "agent failed"}},
			wantErr: "job 1 has no review: it failed: agent failed",
		},
		{
			name:    "newer review still running",
			wantErr: "job 2 has no review yet: it is running",
			jobs:    []storage.ReviewJob{{ID: 2, JobType: storage.JobTypeReview, Status: storage.JobStatusRunning}, skippedReview},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newTestGitRepo(t)
			repo.CommitFile("count.txt", "1", "count")
			sha := repo.Run("rev-parse", "HEAD")
			chdir(t, repo.Dir)
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/review":
					assert.Equal(t, sha, r.URL.Query().Get("sha"))
					http.Error(w, "not found", http.StatusNotFound)
				case "/api/jobs":
					assert.Equal(t, sha, r.URL.Query().Get("git_ref"))
					writeJobs(w, tc.jobs)
				default:
					http.Error(w, "unexpected path: "+r.URL.Path, http.StatusBadRequest)
				}
			}))
			args := slices.Clone(tc.args)
			for i, arg := range args {
				if arg == "<sha>" {
					args[i] = sha
				}
			}

			if tc.wantErr != "" {
				cmd := showCmd()
				cmd.SetArgs(args)
				var err error
				captureStdout(t, func() { err = cmd.Execute() })
				require.ErrorContains(t, err, tc.wantErr)
				return
			}

			assert.Contains(t, runShowCmd(t, args...), tc.want)
			if slices.Contains(args, "--prompt") {
				return
			}
			var review storage.Review
			require.NoError(t, json.Unmarshal([]byte(runShowCmd(t, append(args, "--json")...)), &review))
			require.NotNil(t, review.Job)
			assert.Equal(t, int64(1), review.JobID)
			assert.Equal(t, storage.JobStatusSkipped, review.Job.Status)
			assert.Equal(t, reason, review.Job.SkipReason)
			assert.Nil(t, review.Job.Verdict)
		})
	}
}

func TestShowNoComments(t *testing.T) {
	repo := newTestGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial commit")

	mockReviewDaemon(t, storage.Review{
		VerdictBool: testutil.ReviewFixtureVerdict("LGTM"),
		ID:          1, JobID: 42, Output: "LGTM", Agent: "test",
	})

	chdir(t, repo.Dir)
	output := runShowCmd(t, "--job", "42")

	assert.Contains(t, output, "LGTM")
	assert.NotContains(t, output, "Comments")
}

func TestShowNumericRefFallback(t *testing.T) {
	for _, tc := range []struct {
		name          string
		args          []string
		refStatus     int
		metadataError bool
		jobStatus     int
		wantOutput    string
		wantError     string
		wantNote      bool
		wantCalls     []string
	}{
		{name: "commit review takes precedence", args: []string{"12345"}, refStatus: http.StatusOK, wantOutput: "commit review", wantCalls: []string{"sha"}},
		{name: "missing commit review retries job", args: []string{"12345"}, refStatus: http.StatusNotFound, jobStatus: http.StatusOK, wantOutput: "job review", wantNote: true, wantCalls: []string{"sha", "metadata", "job"}},
		{name: "metadata error still retries job", args: []string{"12345"}, refStatus: http.StatusNotFound, metadataError: true, jobStatus: http.StatusOK, wantOutput: "job review", wantNote: true, wantCalls: []string{"sha", "metadata", "job"}},
		{name: "missing both reports job state", args: []string{"12345"}, refStatus: http.StatusNotFound, jobStatus: http.StatusNotFound, wantError: "job 12345 has no review: it failed", wantNote: true, wantCalls: []string{"sha", "metadata", "job"}},
		{name: "server error does not retry", args: []string{"12345"}, refStatus: http.StatusInternalServerError, wantError: "500", wantCalls: []string{"sha"}},
		{name: "prompt falls back to stored job", args: []string{"--prompt", "12345"}, refStatus: http.StatusNotFound, jobStatus: http.StatusNotFound, wantOutput: "stored prompt", wantNote: true, wantCalls: []string{"sha", "metadata", "job"}},
		{name: "explicit job skips ref", args: []string{"--job", "12345"}, jobStatus: http.StatusOK, wantOutput: "job review", wantCalls: []string{"job"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newTestGitRepo(t)
			repo.CommitFile("file.txt", "content", "initial commit")
			repo.Run("tag", "12345")
			sha := repo.Run("rev-parse", "12345")
			chdir(t, repo.Dir)
			var mu sync.Mutex
			var calls []string
			record := func(call string) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, call)
			}
			daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/review":
					if r.URL.Query().Has("sha") {
						record("sha")
						assert.Equal(t, sha, r.URL.Query().Get("sha"))
						if !assert.NotZero(t, tc.refStatus, "unexpected ref lookup") {
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						w.WriteHeader(tc.refStatus)
						if tc.refStatus == http.StatusOK {
							_ = json.NewEncoder(w).Encode(storage.Review{JobID: 1, Output: "commit review"})
						}
					} else {
						record("job")
						assert.Equal(t, "12345", r.URL.Query().Get("job_id"))
						if !assert.NotZero(t, tc.jobStatus, "unexpected job lookup") {
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						w.WriteHeader(tc.jobStatus)
						if tc.jobStatus == http.StatusOK {
							_ = json.NewEncoder(w).Encode(storage.Review{JobID: 12345, Output: "job review"})
						}
					}
				case "/api/jobs":
					record("metadata")
					if tc.metadataError {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					assert.Equal(t, "12345", r.URL.Query().Get("id"))
					writeJobs(w, []storage.ReviewJob{{ID: 12345, Status: storage.JobStatusFailed, Prompt: "stored prompt"}})
				}
			}))
			cmd := showCmd()
			cmd.SetArgs(tc.args)
			var stderr bytes.Buffer
			cmd.SetErr(&stderr)
			var err error
			output := captureStdout(t, func() { err = cmd.Execute() })
			note := "note: no review found for commit " + sha[:7] + "; trying job 12345\n"
			if tc.wantNote {
				assert.Contains(t, stderr.String(), note)
			} else {
				assert.NotContains(t, stderr.String(), "note:")
			}
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
				assert.Contains(t, output, tc.wantOutput)
			}
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tc.wantCalls, calls)
		})
	}
}

func TestShowNumericRefMissingJob(t *testing.T) {
	repo := newTestGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial commit")
	repo.Run("tag", "42")
	chdir(t, repo.Dir)
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/jobs" {
			writeJobs(w, nil)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	cmd := showCmd()
	cmd.SetArgs([]string{"42"})
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	require.ErrorContains(t, cmd.Execute(), "no review found for "+repo.Run("rev-parse", "42")[:7])
	assert.Contains(t, stderr.String(), "; trying job 42\n")
}

func TestShowNumericRefFallbackJSONStderr(t *testing.T) {
	repo := newTestGitRepo(t)
	repo.CommitFile("file.txt", "content", "initial commit")
	repo.Run("tag", "42")
	sha := repo.Run("rev-parse", "42")
	daemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/jobs" {
			if r.URL.Query().Get("git_ref") == sha {
				writeJobs(w, []storage.ReviewJob{{ID: 2, JobType: storage.JobTypeReview, Status: storage.JobStatusQueued}})
				return
			}
			writeJobs(w, nil)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	chdir(t, repo.Dir)

	root := newRootCmd()
	var stderr bytes.Buffer
	root.SetErr(&stderr)
	var code int
	stdout := captureStdout(t, func() {
		code = cli.Execute(root, []string{"job", "show", "--json", "42"})
		waitCLIUse()
	})

	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(stderr.Bytes(), &envelope), "stderr: %s", stderr.String())
	assert.Equal(t, "job 2 has no review yet: it is queued", envelope.Error.Message)
}

func TestShowFoldedFindings(t *testing.T) {
	isolateDaemonSelection(t)
	previousFromSkill := fromSkill
	fromSkill = false
	t.Cleanup(func() { fromSkill = previousFromSkill })
	doc := structuredreview.Document{SchemaVersion: 4, Summary: "Summary", Findings: []structuredreview.Finding{
		{Severity: "low", Nit: true, Problem: "nit problem", Fix: "fix"},
		{Severity: "medium", Unlikely: true, Problem: "rare problem", Fix: "fix"},
	}}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	var structured storage.StructuredOutput
	require.NoError(t, json.Unmarshal(raw, &structured))
	mockReviewDaemon(t, storage.Review{JobID: 7, Agent: "test", Output: doc.Markdown(""), StructuredOutput: structured, Job: &storage.ReviewJob{ID: 7}})
	for _, tc := range []struct {
		name string
		args []string
		full bool
	}{{"folded", nil, false}, {"all", []string{"--all"}, true}, {"skill", []string{"--from-skill"}, true}} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"job", "show", "--job", "7"}, tc.args...)
			run := runCLI(t, args...)
			require.NoError(t, run.err)
			if tc.full {
				assert.Contains(t, run.stdout, "nit problem")
				assert.Contains(t, run.stdout, "rare problem")
			} else {
				assert.NotContains(t, run.stdout, "nit problem")
				assert.NotContains(t, run.stdout, "rare problem")
				assert.Contains(t, run.stdout, "1 nit and 1 unlikely finding hidden.\nTo list them:\n  roborev job show --job 7 --all\n")
			}
		})
	}
}

func TestFoldedReviewFollowupServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("[remote_client]\nexternal_url='https://example.org/history'\n"), 0o600))
	doc := structuredreview.Document{Summary: "Summary", Findings: []structuredreview.Finding{{Severity: "low", Nit: true, Problem: "nit", Fix: "fix"}}}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	var structured storage.StructuredOutput
	require.NoError(t, json.Unmarshal(raw, &structured))
	review := &storage.Review{JobID: 7, Job: &storage.ReviewJob{ID: 7}, Output: doc.Markdown(""), StructuredOutput: structured}
	oldAddr, oldSkill := lifecycle.ServerAddr, fromSkill
	t.Cleanup(func() { lifecycle.ServerAddr, fromSkill = oldAddr, oldSkill })
	fromSkill = false
	for _, addr := range []string{"127.0.0.1:7374", "unix:///tmp/review's socket", "https://example.org/history"} {
		t.Run(addr, func(t *testing.T) {
			ep, err := daemon.ParseEndpoint(addr)
			require.NoError(t, err)
			lifecycle.ServerAddr = addr
			_, command, found := strings.Cut(reviewText(review, false, ep), "\n  ")
			require.True(t, found)
			out, err := exec.CommandContext(t.Context(), "sh", "-c", "roborev() { printf '%s\\n' \"$@\"; }; "+command).Output()
			require.NoError(t, err)
			assert.Equal(t, []string{"--server", addr, "job", "show", "--job", "7", "--all"}, strings.Split(strings.TrimSpace(string(out)), "\n"))
		})
	}
}

// The job wait hint for an active job targets the selected daemon, including a
// remote URL's path, so following it waits on the same job.
func TestActiveJobWaitHintServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("[remote_client]\nexternal_url='https://example.org/history'\n"), 0o600))
	oldAddr := lifecycle.ServerAddr
	t.Cleanup(func() { lifecycle.ServerAddr = oldAddr })
	for _, addr := range []string{"127.0.0.1:7374", "unix:///tmp/review's socket", "https://example.org/history"} {
		t.Run(addr, func(t *testing.T) {
			ep, err := daemon.ParseEndpoint(addr)
			require.NoError(t, err)
			lifecycle.ServerAddr = addr
			exit, ok := errors.AsType[*cli.ExitError](jobWithoutReviewError(&storage.ReviewJob{ID: 7, Status: storage.JobStatusRunning}, followupCommand(ep)))
			require.True(t, ok)
			_, command, found := strings.Cut(exit.Hint, "wait for the review: ")
			require.True(t, found, exit.Hint)
			out, err := exec.CommandContext(t.Context(), "sh", "-c", "roborev() { printf '%s\\n' \"$@\"; }; "+command).Output()
			require.NoError(t, err)
			assert.Equal(t, []string{"--server", addr, "job", "wait", "--job", "7"}, strings.Split(strings.TrimSpace(string(out)), "\n"))
		})
	}
}

func TestShowIncompletePanelHint(t *testing.T) {
	panel := storage.Review{JobID: 42, Job: &storage.ReviewJob{ID: 42, Closed: new(false), Verdict: new("F"), FindingCounts: &storage.FindingCounts{}}}
	markIncompletePanel(&panel)
	member := storage.Review{JobID: 5, VerdictBool: new(0), Job: &storage.ReviewJob{ID: 5, JobType: storage.JobTypeRange, PanelRole: storage.PanelRoleMember}}
	for _, review := range []storage.Review{panel, member} {
		hint := openReviewHint(review, panel.Job, "roborev --server example.test")
		require.NotNil(t, hint)
		assert.Contains(t, hint.Message, "panel 42 has no findings to fix")
		assert.Equal(t, "press r on it in roborev --server example.test tui, then close the old panel after the rerun with roborev --server example.test close 42", hint.Next)
	}
}
