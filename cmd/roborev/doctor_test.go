package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/client/generated"
)

// fakeDoctorDaemon serves canned daemon responses. A nil ping means the
// daemon is down.
type fakeDoctorDaemon struct {
	ping           *daemon.PingInfo
	agents         *doctorDaemonAgents
	jobs           []generated.ReviewJob
	summary        *generated.Summary
	summaryErr     error
	summaryCalls   *int
	pingFn         func() (*daemon.PingInfo, error)
	untracked      bool
	registered     *generated.Repo
	registeredErr  error
	registeredPath *string
}

func (f fakeDoctorDaemon) Ping() (*daemon.PingInfo, error) {
	if f.pingFn != nil {
		return f.pingFn()
	}
	if f.ping == nil {
		return nil, errors.New("connection refused")
	}
	return f.ping, nil
}

func (f fakeDoctorDaemon) Agents(context.Context, string, []string) (*doctorDaemonAgents, error) {
	return f.agents, nil
}

func (f fakeDoctorDaemon) Status(context.Context) (*generated.DaemonStatus, error) {
	return &generated.DaemonStatus{}, nil
}

func (f fakeDoctorDaemon) Health(context.Context) (*generated.HealthStatus, error) {
	return &generated.HealthStatus{Healthy: true}, nil
}

func (f fakeDoctorDaemon) FailedJobs(context.Context, time.Time) ([]generated.ReviewJob, error) {
	return f.jobs, nil
}

func (f fakeDoctorDaemon) Summary(context.Context) (*generated.Summary, error) {
	if f.summaryCalls != nil {
		*f.summaryCalls++
	}
	return f.summary, f.summaryErr
}

func (f fakeDoctorDaemon) RegisteredRepo(_ context.Context, path string) (*generated.Repo, error) {
	if f.registeredPath != nil {
		*f.registeredPath = path
	}
	return f.registered, f.registeredErr
}

func (f fakeDoctorDaemon) RepoTracked(context.Context, string) (bool, error) {
	return !f.untracked, nil
}

func TestDoctorChangedRepository(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.AddRemote("origin", "https://user:secret@localhost/team/new.git")
	registered := &generated.Repo{RootPath: repo.Root, Identity: new("git@localhost:team/old.git")}
	d := fakeDoctorDaemon{untracked: true, registered: registered}
	env := &doctorEnv{ctx: t.Context(), repoPath: repo.Root, daemon: d}
	check := findDoctorCheck(t, checkDoctorRepo(env), "repo.registered")
	assert.Equal(t, doctorWarn, check.Status)
	assert.Equal(t, "registered as localhost/team/old, but origin is now localhost/team/new", check.Summary)
	assert.Contains(t, check.Fix, repo.Path())
	assert.Contains(t, check.Fix, "run roborev repo move . . from the main checkout")
	assert.Contains(t, check.Fix, "on this machine")
	assert.Contains(t, check.Fix, "different repository")
	assert.NotContains(t, check.Summary, "secret")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Root, ".roborev-id"), []byte("new-id"), 0o644))
	check = findDoctorCheck(t, checkDoctorRepo(env), "repo.registered")
	assert.Contains(t, check.Summary, "its identity is now new-id")
	d.registered = nil
	env.daemon = d
	check = findDoctorCheck(t, checkDoctorRepo(env), "repo.registered")
	assert.Equal(t, doctorInfo, check.Status)
	d.registeredErr = errors.New("lookup failed")
	env.daemon = d
	check = findDoctorCheck(t, checkDoctorRepo(env), "repo.registered")
	assert.Equal(t, doctorWarn, check.Status)
	assert.Contains(t, check.Details, "lookup failed")

	for _, tc := range []struct {
		name, registered, remote string
		want                     []string
	}{
		{"malformed remote", "https://user:secret/part@example.com/team/old.git", "https://user:secret/part@example.com/team/new.git", []string{"an address roborev can't read"}},
		{"same short name", "http://example.com/team/project.git", "https://example.com/team/project.git", []string{"http://example.com/team/project.git", "https://example.com/team/project.git"}},
		{"absolute SCP path", "git@example.com:/team/old.git", "https://example.com/team/new.git", []string{"example.com/team/old", "example.com/team/new"}},
		{"absolute SCP same short name", "git@example.com:/team/project.git", "https://example.com/team/project.git", []string{"git@example.com:/team/project.git", "https://example.com/team/project.git"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.NewGitRepo(t)
			repo.AddRemote("origin", tc.remote)
			d := fakeDoctorDaemon{untracked: true, registered: &generated.Repo{RootPath: repo.Root, Identity: new(tc.registered)}}
			env := &doctorEnv{ctx: t.Context(), repoPath: repo.Root, daemon: d}
			check := findDoctorCheck(t, checkDoctorRepo(env), "repo.registered")
			for _, want := range tc.want {
				assert.Contains(t, check.Summary, want)
			}
			assert.NotContains(t, check.Summary, "secret")
		})
	}
}

func TestDoctorChangedRepositoryWorktree(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	worktree := filepath.Join(t.TempDir(), "worktree")
	repo.RunGit("worktree", "add", "-b", "other", worktree)
	var lookupPath string
	d := fakeDoctorDaemon{untracked: true, registered: &generated.Repo{RootPath: repo.Root, Identity: new("old")}, registeredPath: &lookupPath}
	env := &doctorEnv{ctx: t.Context(), repoPath: worktree, daemon: d}
	check := findDoctorCheck(t, checkDoctorRepo(env), "repo.registered")
	assert.Equal(t, repo.Path(), lookupPath)
	assert.Contains(t, check.Fix, "run roborev repo move . . from the main checkout at "+repo.Path())
}

func TestDoctorRemoteQueryCredentials(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.AddRemote("origin", "https://example.com/team/project.git?token=current#current-fragment")
	d := fakeDoctorDaemon{untracked: true, registered: &generated.Repo{RootPath: repo.Root, Identity: new("https://example.com/team/project.git?token=stored#stored-fragment")}}
	env := &doctorEnv{ctx: t.Context(), repoPath: repo.Root, daemon: d}
	check := findDoctorCheck(t, checkDoctorRepo(env), "repo.registered")
	assert.Equal(t, doctorWarn, check.Status)
	assert.NotContains(t, check.Summary, "token=")
	assert.NotContains(t, check.Summary, "fragment")
}

func findDoctorCheck(t *testing.T, checks []doctorCheck, id string) doctorCheck {
	t.Helper()
	idx := slices.IndexFunc(checks, func(c doctorCheck) bool { return c.ID == id })
	require.GreaterOrEqual(t, idx, 0, "no check %q in %+v", id, checks)
	return checks[idx]
}

// writeFakeAgentBinary puts an executable named name in a fresh directory
// and returns that directory, for use as PATH.
func writeFakeAgentBinary(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	script := "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		path += ".cmd"
		script = "@echo off\r\nexit /b 0\r\n"
	}
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	return dir
}

func TestDoctorAgentsDaemonPathMismatch(t *testing.T) {
	t.Setenv("PATH", writeFakeAgentBinary(t, "claude"))

	env := &doctorEnv{
		ctx:    t.Context(),
		global: &config.Config{DefaultAgent: "claude-code"},
		ping:   &daemon.PingInfo{OK: true},
		daemonAgents: &doctorDaemonAgents{
			PathEnv: "/usr/bin:/bin",
			Agents: []agent.Diagnosis{
				{Name: "claude-code", Command: "claude", Error: `agent "claude-code" unavailable`},
				{Name: "codex", Command: "codex", Error: `agent "codex" unavailable`},
			},
			Requested: []agent.Diagnosis{
				{Name: "claude-code", Command: "claude", Error: `agent "claude-code" unavailable`},
			},
		},
	}
	checks := checkDoctorAgents(env)

	assert := assert.New(t)
	installed := findDoctorCheck(t, checks, "agents.installed")
	assert.Equal(doctorFail, installed.Status)
	assert.Contains(installed.Summary, "the daemon")

	mismatch := findDoctorCheck(t, checks, "agents.daemon_path")
	assert.Equal(doctorWarn, mismatch.Status)
	require.Len(t, mismatch.Details, 2)
	assert.Contains(mismatch.Details[0], "claude-code: found at ")
	assert.Equal("daemon PATH: /usr/bin:/bin", mismatch.Details[1])

	review := findDoctorCheck(t, checks, "agents.review")
	assert.Equal(doctorFail, review.Status)
	assert.Contains(review.Fix, "roborev daemon restart")

	// The review agent is already reported; the configured-agents check must
	// not repeat it.
	assert.False(slices.ContainsFunc(checks, func(c doctorCheck) bool { return c.ID == "agents.configured" }), "%+v", checks)
}

func TestDoctorAgentsTrustsDaemonOverShell(t *testing.T) {
	// The shell can run claude, but a daemon that did not resolve the name
	// (for example an older daemon that predates the agent) must not be
	// reported as able to run it.
	t.Setenv("PATH", writeFakeAgentBinary(t, "claude"))
	env := &doctorEnv{
		ctx:          t.Context(),
		global:       &config.Config{DefaultAgent: "claude-code"},
		ping:         &daemon.PingInfo{OK: true},
		daemonAgents: &doctorDaemonAgents{},
	}
	review, _ := checkDoctorReviewAgent(env, "reviews")
	assert.Equal(t, doctorFail, review.Status)
	assert.Contains(t, review.Details[0], "did not resolve this agent")
}

func TestDoctorHookToolsUseDaemonView(t *testing.T) {
	t.Setenv("PATH", writeFakeAgentBinary(t, "kata"))
	hooks := []config.HookConfig{{Event: "review.failed", Type: "kata"}}
	env := &doctorEnv{
		ctx:    t.Context(),
		global: &config.Config{Hooks: hooks},
		ping:   &daemon.PingInfo{OK: true},
		daemonAgents: &doctorDaemonAgents{HookTools: []agent.Diagnosis{
			{Name: "kata", Command: "kata", Error: "not found"},
		}},
	}
	got := findDoctorCheck(t, checkDoctorIntegrations(env), "integrations.hooks")
	assert.Equal(t, doctorWarn, got.Status)
	assert.Equal(t, []string{`hook 1 (event "review.failed"): the kata CLI is not on the daemon's PATH`}, got.Details)

	env.daemonAgents.HookTools[0] = agent.Diagnosis{Name: "kata", Available: true}
	checks := checkDoctorIntegrations(env)
	assert.Len(t, checks, 1)
	assert.Equal(t, "integrations.usage", checks[0].ID)
}

func TestDoctorHooksReportSourceThatMatchesNoReview(t *testing.T) {
	env := &doctorEnv{
		ctx: t.Context(),
		global: &config.Config{Hooks: []config.HookConfig{
			{Event: "review.completed", Sources: []string{"ci_branch", "scheduled", "ci-branch"}, Command: "true"},
		}},
		ping: &daemon.PingInfo{OK: true},
	}
	got := findDoctorCheck(t, checkDoctorIntegrations(env), "integrations.hooks")
	assert.Equal(t, doctorWarn, got.Status)
	assert.Equal(t, []string{
		`hook 1 (event "review.completed"): source "ci-branch" matches no review; use one of ci, ci_branch, post_commit, auto_design, review_prompt, scheduled`,
	}, got.Details)
}

func TestDoctorAgentsUnknownPreferredIgnoresBackup(t *testing.T) {
	t.Setenv("PATH", writeFakeAgentBinary(t, "gemini"))

	env := &doctorEnv{
		ctx:    t.Context(),
		global: &config.Config{DefaultAgent: "acp.missing", ReviewBackupAgent: "gemini"},
	}
	review, _ := checkDoctorReviewAgent(env, "reviews")
	assert.Equal(t, doctorFail, review.Status)
	assert.Equal(t, "reviews will fail: agent acp.missing is not a known agent", review.Summary)
}

func TestDoctorAgentsBackupFallback(t *testing.T) {
	t.Setenv("PATH", writeFakeAgentBinary(t, "gemini"))

	env := &doctorEnv{
		ctx:    t.Context(),
		global: &config.Config{DefaultAgent: "codex", ReviewBackupAgent: "gemini", CodexCmd: "codex"},
	}
	review, _ := checkDoctorReviewAgent(env, "reviews")
	assert.Equal(t, doctorWarn, review.Status)
	assert.Contains(t, review.Summary, "backup agent gemini")
}

const securityPanelRepoConfig = `
[review]
hook_review_panel = "guard"

[review.subagents.sec]
agent = "codex"
review_type = "security"

[review.panels.guard]
members = ["sec"]
`

func TestDoctorGuidelines(t *testing.T) {
	tests := []struct {
		name       string
		files      map[string]string
		globalCfg  string
		wantStatus doctorStatus
		wantInSum  string
	}{
		{
			name:       "security panel without guidelines is critical",
			files:      map[string]string{".roborev.toml": securityPanelRepoConfig},
			wantStatus: doctorFail,
			wantInSum:  "security reviews are enabled",
		},
		{
			name: "security panel with guidelines that skip security",
			files: map[string]string{
				".roborev.toml": securityPanelRepoConfig,
				"REVIEW.md":     "Prefer small functions.\n",
			},
			wantStatus: doctorWarn,
			wantInSum:  "do not describe security",
		},
		{
			name: "security panel with a threat model",
			files: map[string]string{
				".roborev.toml": securityPanelRepoConfig,
				"REVIEW.md":     "## Threat model\nRequest bodies are untrusted.\n",
			},
			wantStatus: doctorOK,
		},
		{
			name:       "no security reviews and no guidelines",
			files:      map[string]string{"main.go": "package main\n"},
			wantStatus: doctorWarn,
			wantInSum:  "no review guidelines",
		},
		{
			name:       "guidelines without security reviews",
			files:      map[string]string{"REVIEW.md": "Prefer small functions.\n"},
			wantStatus: doctorOK,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := t.TempDir()
			t.Setenv("ROBOREV_DATA_DIR", dataDir)
			require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(tt.globalCfg), 0o600))

			repo := testutil.NewTestRepo(t)
			for name, content := range tt.files {
				repo.CommitFile(name, content, "add "+name)
			}

			t.Setenv("PATH", t.TempDir())
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			t.Setenv("CODEX_HOME", t.TempDir())
			env := loadDoctorEnv(t.Context(), repo.Root, fakeDoctorDaemon{})
			require.NoError(t, env.globalErr)
			require.NoError(t, env.repoErr)
			got := findDoctorCheck(t, checkDoctorGuidelines(env), "repo.guidelines")
			assert.Equal(t, tt.wantStatus, got.Status, "%+v", got)
			assert.Contains(t, got.Summary, tt.wantInSum)
		})
	}
}

func TestDoctorFailedJobs(t *testing.T) {
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-time.Hour)
	old := now.Add(-8 * 24 * time.Hour)
	job := func(agentName, errMsg string, enqueued time.Time) generated.ReviewJob {
		return generated.ReviewJob{Agent: agentName, ErrorData: &errMsg, EnqueuedAt: enqueued}
	}

	tests := []struct {
		name       string
		jobs       []generated.ReviewJob
		wantStatus doctorStatus
		wantFirst  string
	}{
		{
			name: "repeated failures for one agent warn",
			jobs: []generated.ReviewJob{
				job("codex", "quota exceeded\nretry later", recent),
				job("codex", "quota exceeded", recent),
				job("codex", "timeout", recent),
				job("gemini", "auth expired", recent),
				job("codex", "quota exceeded", old),
			},
			wantStatus: doctorWarn,
			wantFirst:  "codex: 3 failures; most common (2x): quota exceeded",
		},
		{
			name:       "occasional failures are informational",
			jobs:       []generated.ReviewJob{job("gemini", "auth expired", recent)},
			wantStatus: doctorInfo,
			wantFirst:  "gemini: 1 failure; most common (1x): auth expired",
		},
		{
			name:       "only old failures",
			jobs:       []generated.ReviewJob{job("codex", "boom", old)},
			wantStatus: doctorOK,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := &doctorEnv{
				ctx:    t.Context(),
				now:    now,
				ping:   &daemon.PingInfo{OK: true},
				daemon: fakeDoctorDaemon{ping: &daemon.PingInfo{OK: true}, jobs: tt.jobs},
			}
			got := findDoctorCheck(t, checkDoctorFailedJobs(env), "jobs.failed")
			assert.Equal(t, tt.wantStatus, got.Status)
			if tt.wantFirst != "" {
				require.NotEmpty(t, got.Details)
				assert.Equal(t, tt.wantFirst, got.Details[0])
			}
		})
	}
}

func TestDoctorEnqueueFailures(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	ts := func(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339) }
	entry := func(ago time.Duration, repo, outcome, msg string) string {
		data, err := json.Marshal(postCommitLogEntry{TS: ts(ago), Repo: repo, Outcome: outcome, Message: msg})
		require.NoError(t, err)
		return string(data) + "\n"
	}

	tests := []struct {
		name            string
		log             string
		wantStatus      doctorStatus
		wantDetail      string
		wantExtraDetail string
		wantSummary     string
	}{
		{
			name: "latest commit in this repo was not queued",
			log: entry(10*24*time.Hour, "/repo", "fail", "old failure") +
				entry(2*time.Hour, "/repo", "ok", "enqueued ref=abc branch=main") +
				"not json\n" +
				entry(time.Hour, "/repo", "fail", "daemon not running"),
			wantStatus: doctorWarn,
			wantDetail: "the most recent commit in this repository was not queued",
		},
		{
			name: "one failure elsewhere is informational",
			log: entry(time.Hour, "/other", "fail", "daemon not running") +
				entry(time.Minute, "/repo", "ok", "enqueued ref=abc branch=main"),
			wantStatus: doctorInfo,
			wantDetail: "most common (1x): daemon not running",
		},
		{
			name: "failure and skip without queued reviews",
			log: entry(2*time.Hour, "/repo", "fail", "daemon not running") +
				entry(time.Hour, "/repo", "skip", "rebase in progress"),
			wantStatus:      doctorInfo,
			wantDetail:      "post-commit hook log recorded no queued reviews in the last 7 days; most recent skip: rebase in progress",
			wantExtraDetail: "most common (1x): daemon not running",
			wantSummary:     "post-commit hook failed to queue 1 review in the last 7 days",
		},
		{
			name: "skips without recent queued reviews",
			log: entry(10*24*time.Hour, "/repo", "ok", "enqueued ref=abc branch=main") +
				entry(time.Hour, "/repo", "skip", "batch pending branch=main commits=3 threshold=5"),
			wantStatus:  doctorInfo,
			wantSummary: "post-commit hook log recorded no queued reviews in the last 7 days; most recent skip: batch pending branch=main commits=3 threshold=5",
		},
		{
			name: "skip timestamps out of order",
			log: entry(time.Hour, "/repo", "skip", "most recent skip") +
				entry(2*time.Hour, "/repo", "skip", "older skip"),
			wantStatus:  doctorInfo,
			wantSummary: "post-commit hook log recorded no queued reviews in the last 7 days; most recent skip: most recent skip",
		},
		{
			name: "skip timestamps tied",
			log: entry(time.Hour, "/repo", "skip", "first skip") +
				entry(time.Hour, "/repo", "skip", "last skip"),
			wantStatus:  doctorInfo,
			wantSummary: "post-commit hook log recorded no queued reviews in the last 7 days; most recent skip: last skip",
		},
		{
			name: "worktree selection is not an enqueue",
			log: entry(2*time.Hour, "/repo", "ok", "batch flush using pushing worktree for branch=main") +
				entry(time.Hour, "/repo", "skip", "rebase in progress"),
			wantStatus:  doctorInfo,
			wantSummary: "post-commit hook log recorded no queued reviews in the last 7 days; most recent skip: rebase in progress",
		},
		{
			name:        "worktree selection without a skip",
			log:         entry(time.Hour, "/repo", "ok", "batch flush using pushing worktree for branch=main"),
			wantStatus:  doctorOK,
			wantSummary: "post-commit hook log recorded no failed enqueues in the last 7 days",
		},
		{
			name: "queued review and skip",
			log: entry(2*time.Hour, "/repo", "ok", "enqueued ref=abc branch=main") +
				entry(time.Hour, "/repo", "skip", "rebase in progress"),
			wantStatus:  doctorOK,
			wantSummary: "post-commit hook log recorded no failed enqueues in the last 7 days",
		},
		{
			name: "future enqueue does not hide a recent skip",
			log: entry(time.Hour, "/repo", "skip", "rebase in progress") +
				entry(-time.Hour, "/repo", "ok", "enqueued ref=abc branch=main") +
				entry(-time.Hour, "/repo", "skip", "future skip"),
			wantStatus:  doctorInfo,
			wantSummary: "post-commit hook log recorded no queued reviews in the last 7 days; most recent skip: rebase in progress",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "post-commit.log")
			require.NoError(t, os.WriteFile(path, []byte(tt.log), 0o600))
			env := &doctorEnv{now: now, repoPath: "/repo", postCommitLog: path}
			got := findDoctorCheck(t, checkDoctorEnqueueFailures(env), "jobs.enqueue_failures")
			assert.Equal(t, tt.wantStatus, got.Status)
			if tt.wantSummary != "" {
				assert.Equal(t, tt.wantSummary, got.Summary)
			}
			if tt.wantDetail != "" {
				assert.Contains(t, got.Details, tt.wantDetail)
			}
			if tt.wantExtraDetail != "" {
				assert.Contains(t, got.Details, tt.wantExtraDetail)
			}
		})
	}
}

func TestDoctorCommandJSONFailsOnBrokenConfig(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte("default_agent = [\n"), 0o600))

	// Point at a port nothing listens on so the doctor never reaches a real
	// daemon.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	patchServerAddr(t, addr)

	cmd := doctorCmd()
	cmd.SilenceUsage = true // the root command sets this in production
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--json", "--repo", t.TempDir()})
	err = cmd.Execute()

	exitErr, ok := errors.AsType[*exitError](err)
	require.True(t, ok, "want exitError, got %v", err)
	assert.Equal(t, 1, exitErr.code)

	var report doctorReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	assert.Equal(t, doctorFail, findDoctorCheck(t, report.Checks, "config.global").Status)
	assert.Equal(t, doctorWarn, findDoctorCheck(t, report.Checks, "daemon.running").Status)
	assert.Positive(t, report.Summary.Fail)
}

func TestLiveDoctorDaemonFailedJobsPagesToCutoff(t *testing.T) {
	cutoff := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	recent := cutoff.Add(time.Hour)
	jobs := func(n int, at time.Time) []storage.ReviewJob {
		out := make([]storage.ReviewJob, n)
		for i := range out {
			out[i] = storage.ReviewJob{Agent: "codex", EnqueuedAt: at}
		}
		return out
	}
	pages := map[string]map[string]any{
		"":   {"jobs": jobs(doctorFailedJobPage, recent), "has_more": true, "next_cursor": "c1"},
		"c1": {"jobs": append(jobs(50, recent), jobs(1, cutoff.Add(-time.Hour))...), "has_more": true, "next_cursor": "c2"},
	}
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cursor := r.URL.Query().Get("cursor")
		requested = append(requested, cursor)
		assert.Equal(t, "true", r.URL.Query().Get("include_panel_members"), "failed panel members must be listed")
		assert.Equal(t, "true", r.URL.Query().Get("omit_stats"))
		page, ok := pages[cursor]
		if !ok {
			http.NotFound(w, r)
			return
		}
		assert.NoError(t, json.MarshalWrite(w, page))
	}))
	t.Cleanup(srv.Close)

	got, err := newDoctorDaemon(mustParseEndpoint(t, srv.URL)).FailedJobs(t.Context(), cutoff)
	require.NoError(t, err)
	assert.Len(t, got, doctorFailedJobPage+50)
	assert.Equal(t, []string{"", "c1"}, requested, "paging stops at the first job older than the cutoff")
}

func TestDoctorSnapshotDirSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs extra privileges on Windows")
	}
	repo := testutil.NewTestRepo(t)
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(repo.Root, ".roborev")))

	env := &doctorEnv{repoPath: repo.Root}
	got := findDoctorCheck(t, checkDoctorSnapshotDir(env), "repo.snapshot_dir")
	assert.Equal(t, doctorFail, got.Status)
	require.Len(t, got.Details, 1)
	assert.Contains(t, got.Details[0], "must not contain symlinks")
}

func TestDoctorDefaultBranchConfig(t *testing.T) {
	repo := testutil.NewTestRepo(t)
	repo.CommitFile(".roborev.toml", "agent = [\n", "broken config")
	branch := strings.TrimSpace(repo.Run("branch", "--show-current"))

	env := &doctorEnv{repoPath: repo.Root, repoBranch: branch}
	got, ok := checkDoctorDefaultBranchConfig(env)
	require.True(t, ok)
	assert.Equal(t, doctorFail, got.Status)
	assert.Equal(t, ".roborev.toml on "+branch+" is invalid", got.Summary)

	env.repoBranch = "no-such-branch"
	got, ok = checkDoctorDefaultBranchConfig(env)
	require.True(t, ok)
	assert.Equal(t, doctorWarn, got.Status)
}

func TestDoctorReviewPanels(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	okPanel := daemon.DoctorPanel{
		Name: "guard", UsedFor: []string{"post_commit", "manual"},
		Members:   []daemon.DoctorPanelMember{{Name: "sec", Agent: "claude-code"}},
		Synthesis: agent.Diagnosis{Name: "claude-code", Available: true},
	}

	t.Run("a working panel for every review replaces the single-agent check", func(t *testing.T) {
		env := &doctorEnv{
			ctx:          t.Context(),
			global:       &config.Config{DefaultAgent: "codex"},
			daemonAgents: &doctorDaemonAgents{Panels: []daemon.DoctorPanel{okPanel}},
		}
		checks, _ := checkDoctorReviewAgents(env)
		require.Len(t, checks, 1)
		assert.Equal(t, "agents.review_panel", checks[0].ID)
		assert.Equal(t, doctorOK, checks[0].Status)
	})

	t.Run("the single agent still covers reviews without a panel", func(t *testing.T) {
		post := okPanel
		post.UsedFor = []string{"post_commit"}
		env := &doctorEnv{
			ctx:          t.Context(),
			global:       &config.Config{DefaultAgent: "codex"},
			daemonAgents: &doctorDaemonAgents{Panels: []daemon.DoctorPanel{post}},
		}
		checks, _ := checkDoctorReviewAgents(env)
		single := findDoctorCheck(t, checks, "agents.review")
		assert.Equal(t, doctorFail, single.Status)
		assert.Equal(t, "manual reviews will fail: agent codex is not available", single.Summary)
	})

	t.Run("a panel that cannot be queued fails", func(t *testing.T) {
		broken := okPanel
		broken.Members = nil
		broken.Error = `panel member "style": agent "gemini" unavailable`
		env := &doctorEnv{
			ctx:          t.Context(),
			global:       &config.Config{},
			daemonAgents: &doctorDaemonAgents{Panels: []daemon.DoctorPanel{broken}},
		}
		checks, _ := checkDoctorReviewAgents(env)
		require.Len(t, checks, 1)
		assert.Equal(t, doctorFail, checks[0].Status)
		assert.Equal(t, []string{broken.Error}, checks[0].Details)
	})

	t.Run("a missing synthesis agent fails the panel", func(t *testing.T) {
		noSynth := okPanel
		noSynth.Synthesis = agent.Diagnosis{Name: "claude-code", Error: `agent "claude-code" unavailable`}
		env := &doctorEnv{
			ctx:          t.Context(),
			global:       &config.Config{},
			daemonAgents: &doctorDaemonAgents{Panels: []daemon.DoctorPanel{noSynth}},
		}
		checks, _ := checkDoctorReviewAgents(env)
		require.Len(t, checks, 1)
		assert.Equal(t, doctorFail, checks[0].Status)
	})

	t.Run("a panel with no synthesis agent passes", func(t *testing.T) {
		lone := okPanel
		lone.Synthesis = agent.Diagnosis{}
		env := &doctorEnv{
			ctx:          t.Context(),
			global:       &config.Config{},
			daemonAgents: &doctorDaemonAgents{Panels: []daemon.DoctorPanel{lone}},
		}
		checks, _ := checkDoctorReviewAgents(env)
		require.Len(t, checks, 1)
		assert.Equal(t, doctorOK, checks[0].Status)
		assert.Contains(t, checks[0].Summary, "no synthesis agent runs for one voting member")
	})

	t.Run("an experimental-arm panel does not replace the single agent", func(t *testing.T) {
		armPanel := okPanel
		armPanel.Experiment = "try"
		env := &doctorEnv{
			ctx:          t.Context(),
			global:       &config.Config{DefaultAgent: "codex"},
			daemonAgents: &doctorDaemonAgents{Panels: []daemon.DoctorPanel{armPanel}},
		}
		checks, _ := checkDoctorReviewAgents(env)
		single := findDoctorCheck(t, checks, "agents.review")
		assert.Equal(t, "reviews will fail: agent codex is not available", single.Summary)
		panel := findDoctorCheck(t, checks, "agents.review_panel")
		assert.Contains(t, panel.Summary, "experimental arm of try")
	})
}

func TestDoctorConfiguredAgentsIncludeEnabledExperiments(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("ROBOREV_DATA_DIR", dataDir)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte("default_agent = \"claude-code\"\n"), 0o600))

	repo := testutil.NewTestRepo(t)
	repo.CommitFile(".roborev.toml", `
[experiments.try-gemini]
enabled = true
ratio = 0.5
workflows = ["review"]

[experiments.try-gemini.config]
review_agent = "gemini"
`, "add experiment")

	// Narrow PATH only after the repository exists: building it runs git.
	t.Setenv("PATH", writeFakeAgentBinary(t, "claude"))
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	env := loadDoctorEnv(t.Context(), repo.Root, fakeDoctorDaemon{})
	require.NoError(t, env.repoErr)
	got := findDoctorCheck(t, checkDoctorConfiguredAgents(env, nil), "agents.configured")
	assert.Equal(t, doctorWarn, got.Status)
	require.Len(t, got.Details, 1)
	assert.Contains(t, got.Details[0], "gemini (set by experiments.try-gemini: review_agent)")
}

func TestDoctorGuidelinesCountExperimentSecurityPanels(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := testutil.NewTestRepo(t)
	repo.CommitFile(".roborev.toml", `
[review.subagents.sec]
agent = "codex"
review_type = "security"

[review.panels.guard]
members = ["sec"]

[experiments.try-guard]
enabled = true
ratio = 0.5
workflows = ["review"]

[experiments.try-guard.config.review]
hook_review_panel = "guard"
`, "add experiment")

	t.Setenv("PATH", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	env := loadDoctorEnv(t.Context(), repo.Root, fakeDoctorDaemon{})
	require.NoError(t, env.repoErr)
	got := findDoctorCheck(t, checkDoctorGuidelines(env), "repo.guidelines")
	assert.Equal(t, doctorFail, got.Status)
	assert.Contains(t, got.Details, `experiments.try-guard: review.hook_review_panel = "guard" includes a security reviewer`)
}

func TestDoctorDaemonTLS(t *testing.T) {
	assert.Empty(t, checkDoctorDaemonTLS(&doctorEnv{global: &config.Config{}}), "no check without [daemon_tls]")

	dir := t.TempDir()
	env := &doctorEnv{global: &config.Config{DaemonTLS: config.DaemonTLSConfig{
		CAFile:         filepath.Join(dir, "ca.pem"),
		ClientCertFile: filepath.Join(dir, "client.pem"),
		ClientKeyFile:  filepath.Join(dir, "client-key.pem"),
	}}}
	checks := checkDoctorDaemonTLS(env)
	require.Len(t, checks, 1)
	assert.Equal(t, doctorFail, checks[0].Status)
	assert.Equal(t, "config.daemon_tls", checks[0].ID)
	assert.Contains(t, checks[0].Details[0], "load daemon_tls client certificate")
}

func TestDoctorCICommentSilenceAdvice(t *testing.T) {
	clean := false
	env := &doctorEnv{ctx: t.Context(), global: config.DefaultConfig(), pingErr: errors.New("connection refused")}
	env.global.CI.Enabled = true
	env.global.CI.Repos = []string{"example/project"}
	env.global.CI.CommentWhenClean = &clean
	got := findDoctorCheck(t, checkDoctorIntegrations(env), "integrations.ci_comments")
	assert.Equal(t, doctorInfo, got.Status)
	assert.Equal(t, []string{"Requires commit status-write permission for your GitHub App or personal token."}, got.Details)
	assert.NotContains(t, got.Summary, "App required")
}

func TestDoctorAgentHookFlowAndRepositoryGuidelines(t *testing.T) {
	repo := testutil.InitTestRepo(t)
	repo.CommitFile(".roborev.toml", "[agent_hook]\nreview_flow = 'digraph { a -> b }'\n", "flow")
	global := config.DefaultConfig()
	global.ReviewGuidelines = "Global guidance"
	global.AgentHook.Instruction = "Custom guidance"
	cfg, raw, err := config.LoadRepoConfigWithRaw(repo.Root)
	require.NoError(t, err)
	env := &doctorEnv{ctx: t.Context(), repoPath: repo.Root, repoBranch: "main", repoCfg: cfg, repoRaw: raw, global: global}
	flow := findDoctorCheck(t, checkDoctorAgentHookFlow(env), "repo.agent_hook_flow")
	assert.Equal(t, doctorWarn, flow.Status)
	assert.Contains(t, strings.Join(flow.Details, " "),
		"agent_hook.instruction in global config or ROBOREV_AGENT_HOOK_INSTRUCTION is a custom instruction",
		"doctor names only the sources it can see, not installed hook flags")
	guidelines := findDoctorCheck(t, checkDoctorGuidelines(env), "repo.guidelines")
	assert.Equal(t, doctorOK, guidelines.Status, "a hook-only note must not downgrade the check")
	assert.Contains(t, guidelines.Summary, "review guidelines are configured")
	var out bytes.Buffer
	renderDoctorReport(&out, doctorReport{Checks: []doctorCheck{guidelines}})
	assert.Contains(t, out.String(), "Agent Hook reminders stay off", "the OK row must show why reminders are off")
}

func TestDoctorAgentHookFlowStates(t *testing.T) {
	const flowA, flowB = "digraph { inspect -> fix }", "digraph { inspect -> defer }"
	for _, tc := range []struct {
		name, committed, working       string
		status                         doctorStatus
		summary, details, notInSummary string
	}{
		{name: "neither", committed: "review_guidelines = 'g'\n", status: doctorOK, summary: "not set"},
		{name: "effective from default branch", committed: "[agent_hook]\nreview_flow = '" + flowA + "'\n", status: doctorOK, summary: "from main"},
		{name: "working tree differs", committed: "[agent_hook]\nreview_flow = '" + flowA + "'\n", working: "[agent_hook]\nreview_flow = '" + flowB + "'\n", status: doctorWarn, summary: "from main", details: "differs"},
		{name: "pending default branch push", committed: "review_guidelines = 'g'\n", working: "[agent_hook]\nreview_flow = '" + flowA + "'\n", status: doctorWarn, summary: "no repository review flow", details: "merged into main", notInSummary: "from main"},
		{name: "invalid working flow without trusted flow", committed: "review_guidelines = 'g'\n", working: "[agent_hook]\nreview_flow = ['bad']\n", status: doctorWarn, summary: "no repository review flow", details: "working tree agent_hook.review_flow is invalid"},
		{name: "invalid working flow beside trusted flow", committed: "[agent_hook]\nreview_flow = '" + flowA + "'\n", working: "[agent_hook]\nreview_flow = 17\n", status: doctorWarn, summary: "from main", details: "working tree agent_hook.review_flow is invalid"},
		{name: "working tree fallback", working: "[agent_hook]\nreview_flow = '" + flowA + "'\n", status: doctorOK, summary: "from the working tree"},
		{name: "invalid trusted flow", committed: "[agent_hook]\nreview_flow = 17\n", status: doctorWarn, summary: "could not be loaded", details: "must be a string"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.InitTestRepo(t)
			if tc.committed != "" {
				repo.CommitFile(".roborev.toml", tc.committed, "config")
			}
			if tc.working != "" {
				require.NoError(t, os.WriteFile(filepath.Join(repo.Root, ".roborev.toml"), []byte(tc.working), 0o600))
			}
			cfg, raw, err := config.LoadRepoConfigWithRaw(repo.Root)
			require.NoError(t, err)
			env := &doctorEnv{ctx: t.Context(), repoPath: repo.Root, repoBranch: "main", repoCfg: cfg, repoRaw: raw, global: config.DefaultConfig()}

			got := findDoctorCheck(t, checkDoctorAgentHookFlow(env), "repo.agent_hook_flow")

			assert.Equal(t, tc.status, got.Status, got.Summary)
			assert.Contains(t, got.Summary, tc.summary)
			if tc.notInSummary != "" {
				assert.NotContains(t, got.Summary, tc.notInSummary)
			}
			assert.Contains(t, strings.Join(got.Details, " "), tc.details)
		})
	}
}

// A linked worktree's hook flow comes only from the default branch or its own
// .roborev.toml, so doctor must not report the main checkout's untracked file,
// which ordinary config loading still inherits.
func TestDoctorAgentHookFlowIgnoresMainCheckoutConfigInWorktree(t *testing.T) {
	for _, tc := range []struct{ name, mainFlow string }{
		{"flow", "'digraph { main_only }'"},
		{"wrong type", "17"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.InitTestRepo(t)
			repo.CommitFile(".roborev.toml", "review_guidelines = 'g'\n", "config")
			repo.RunGit("checkout", "-b", "untracked-config")
			repo.RunGit("rm", "-q", ".roborev.toml")
			repo.RunGit("commit", "-q", "-m", "drop config")
			worktree := filepath.Join(t.TempDir(), "wt")
			repo.RunGit("worktree", "add", "-b", "feature", worktree, "untracked-config")
			worktree, err := filepath.EvalSymlinks(worktree)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(repo.Root, ".roborev.toml"),
				[]byte("review_guidelines = 'g'\n[agent_hook]\nreview_flow = "+tc.mainFlow+"\n"), 0o600))
			cfg, raw, err := config.LoadRepoConfigWithRaw(worktree)
			require.NoError(t, err)
			require.NotNil(t, cfg, "ordinary loading still inherits the main checkout's untracked config")
			require.NotNil(t, cfg.AgentHook.ReviewFlow)
			env := &doctorEnv{ctx: t.Context(), repoPath: worktree, repoBranch: "main", repoCfg: cfg, repoRaw: raw, global: config.DefaultConfig()}

			got := findDoctorCheck(t, checkDoctorAgentHookFlow(env), "repo.agent_hook_flow")

			assert.Equal(t, doctorOK, got.Status, got.Details)
			assert.Contains(t, got.Summary, "not set")
			assert.Empty(t, got.Details)
		})
	}
}

// A warning about missing guidelines must also explain why reminders stay off.
func TestDoctorAgentHookFlowWithoutAnyGuidelines(t *testing.T) {
	repo := testutil.InitTestRepo(t)
	repo.CommitFile(".roborev.toml", "[agent_hook]\nreview_flow = 'digraph { a -> b }'\n", "flow")
	cfg, raw, err := config.LoadRepoConfigWithRaw(repo.Root)
	require.NoError(t, err)
	env := &doctorEnv{ctx: t.Context(), repoPath: repo.Root, repoBranch: "main", repoCfg: cfg, repoRaw: raw, global: config.DefaultConfig()}

	guidelines := findDoctorCheck(t, checkDoctorGuidelines(env), "repo.guidelines")
	assert.Equal(t, doctorWarn, guidelines.Status)
	assert.Contains(t, guidelines.Summary, "Agent Hook reminders stay off here")
}

// The reminder gate reads guidelines at the tracked main checkout, so a
// linked worktree's note must too, whichever checkout has the guidance.
func TestDoctorReminderGuidelinesFollowTrackedRootInLinkedWorktree(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mainOnly      bool
		wantRemindOff bool
	}{
		{name: "worktree only", wantRemindOff: true},
		{name: "main checkout only", mainOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.InitTestRepo(t)
			worktree := filepath.Join(t.TempDir(), "wt")
			repo.RunGit("worktree", "add", "-b", "feature", worktree, "main")
			worktree, err := filepath.EvalSymlinks(worktree)
			require.NoError(t, err)
			if tc.mainOnly {
				repo.RunGit("checkout", "-q", "-b", "guidance")
				repo.CommitFile(".roborev.toml", "review_guidelines = 'main guidance'\n", "guidance")
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(worktree, ".roborev.toml"),
					[]byte("review_guidelines = 'worktree guidance'\n"), 0o600))
			}
			env := &doctorEnv{ctx: t.Context(), repoPath: worktree, repoBranch: "main", global: config.DefaultConfig()}

			got := findDoctorCheck(t, checkDoctorGuidelines(env), "repo.guidelines")

			if tc.wantRemindOff {
				assert.Contains(t, got.Summary, "Agent Hook reminders stay off")
			} else {
				assert.NotContains(t, got.Summary, "Agent Hook reminders stay off")
			}
		})
	}
}

// The flow row reports the qualified trusted read, whatever a local branch
// shadowing origin/main contains.
func TestDoctorAgentHookFlowReadsQualifiedRemoteWhenLocalBranchShadows(t *testing.T) {
	const valid = "review_guidelines = 'g'\n[agent_hook]\nreview_flow = 'digraph { a -> b }'\n"
	const broken = "[agent_hook\n"
	for _, tc := range []struct{ name, remote, local, summary string }{
		{"valid remote, invalid local", valid, broken, "from origin/main"},
		{"invalid remote, valid local", broken, valid, "could not be loaded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote := testutil.InitTestRepo(t)
			remote.CommitFile(".roborev.toml", tc.remote, "remote config")
			clone := filepath.Join(t.TempDir(), "clone")
			remote.RunGit("clone", "-q", remote.Root, clone)
			git := func(args ...string) {
				remote.RunGit(append([]string{"-C", clone, "-c", "user.name=Test", "-c", "user.email=test@example.invalid"}, args...)...)
			}
			git("checkout", "-q", "-b", "origin/main")
			require.NoError(t, os.WriteFile(filepath.Join(clone, ".roborev.toml"), []byte(tc.local), 0o600))
			git("commit", "-q", "-am", "shadow config")
			env := &doctorEnv{ctx: t.Context(), repoPath: clone, repoBranch: "origin/main", global: config.DefaultConfig()}

			got := findDoctorCheck(t, checkDoctorAgentHookFlow(env), "repo.agent_hook_flow")

			assert.Contains(t, got.Summary, tc.summary)
		})
	}
}

// Broken working-tree TOML must not hide a trusted flow, and a broken disk
// fallback or broken trusted config must be reported as an unloadable flow.
func TestDoctorAgentHookFlowWithBrokenWorkingConfig(t *testing.T) {
	const broken = "[agent_hook\nreview_flow = 'digraph { x }'\n"
	for _, tc := range []struct{ name, committed, summary string }{
		{"trusted flow", "review_guidelines = 'g'\n[agent_hook]\nreview_flow = 'digraph { a -> b }'\n", "from main"},
		{"broken fallback", "", "could not be loaded"},
		{"broken trusted config", broken, "could not be loaded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.InitTestRepo(t)
			if tc.committed != "" {
				repo.CommitFile(".roborev.toml", tc.committed, "config")
			}
			require.NoError(t, os.WriteFile(filepath.Join(repo.Root, ".roborev.toml"), []byte(broken), 0o600))
			cfg, raw, repoErr := config.LoadRepoConfigWithRaw(repo.Root)
			require.Error(t, repoErr)
			env := &doctorEnv{ctx: t.Context(), repoPath: repo.Root, repoBranch: "main", repoCfg: cfg, repoRaw: raw, repoErr: repoErr, global: config.DefaultConfig()}

			flow := findDoctorCheck(t, checkDoctorAgentHookFlow(env), "repo.agent_hook_flow")

			assert.Contains(t, flow.Summary, tc.summary)
		})
	}
}
