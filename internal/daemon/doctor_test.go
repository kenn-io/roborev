package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/testutil"
)

func TestDoctorAgentsReportsDaemonView(t *testing.T) {
	binDir := t.TempDir()
	gooseBin := filepath.Join(binDir, "goose-acp")
	script := "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		gooseBin += ".cmd"
		script = "@echo off\r\nexit /b 0\r\n"
	}
	require.NoError(t, os.WriteFile(gooseBin, []byte(script), 0o755))
	t.Setenv("PATH", binDir)

	server, _, _ := newTestServer(t)
	get := func(repo string, agents ...string) (int, DoctorAgentsOutput) {
		query := url.Values{"repo": {repo}, "agent": agents}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/doctor/agents?"+query.Encode(), nil)
		w := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(w, req)
		var out DoctorAgentsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out.Body))
		return w.Code, out
	}

	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"),
		[]byte("[acp.goose]\ncommand = \"goose-acp\"\n\n[[hooks]]\nevent = \"review.failed\"\ntype = \"kata\"\n"), 0o600))
	code, out := get(repo, "acp.goose", "no-such-agent")
	require.Equal(t, http.StatusOK, code)
	assert := assert.New(t)
	assert.Equal(binDir, out.Body.PathEnv)
	assert.Empty(out.Body.RepoConfigError)
	byName := map[string]agent.Diagnosis{}
	for _, d := range out.Body.Agents {
		byName[d.Name] = d
	}
	assert.True(byName["acp.goose"].Available, "repo ACP agent resolves on the daemon PATH")
	assert.False(byName["codex"].Available, "codex is not on the daemon PATH")

	require.Len(t, out.Body.Requested, 2)
	assert.True(out.Body.Requested[0].Available)
	assert.Equal("no-such-agent", out.Body.Requested[1].Name)
	assert.Contains(out.Body.Requested[1].Error, "unknown agent")

	require.Len(t, out.Body.HookTools, 1)
	assert.Equal("kata", out.Body.HookTools[0].Name)
	assert.False(out.Body.HookTools[0].Available, "kata is not on the daemon PATH")

	broken := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(broken, ".roborev.toml"), []byte("agent = [\n"), 0o600))
	code, out = get(broken)
	require.Equal(t, http.StatusOK, code)
	assert.NotEmpty(out.Body.RepoConfigError)
}

func TestResolveDoctorPanels(t *testing.T) {
	const base = `
[review]
hook_review_panel = "guard"
default_panel = "guard"

[review.subagents.ok]
agent = "test"

[review.subagents.second]
agent = "test"

[review.panels.guard]
members = ["ok", "second"]
synthesis_agent = "test"

[review.panels.alt]
members = ["ok", "second"]
synthesis_agent = "test"
`
	const experiment = `
[experiments.try]
enabled = true
ratio = 0.5
workflows = [%q]

[experiments.try.config%s]
%s
`
	type want struct {
		name        string
		experiment  string
		usedFor     []string
		errContains string
	}
	both := []string{"post_commit", "manual"}
	tests := []struct {
		name   string
		config string
		want   []want
	}{
		{
			name:   "default config only",
			config: base,
			want:   []want{{name: "guard", usedFor: both}},
		},
		{
			name:   "experiment selecting a different panel is listed separately",
			config: base + fmt.Sprintf(experiment, "review", ".review", `hook_review_panel = "alt"`),
			want: []want{
				{name: "guard", usedFor: both},
				{name: "alt", experiment: "try", usedFor: []string{"post_commit"}},
			},
		},
		{
			name:   "experiment changing a member under the same panel name is listed separately",
			config: base + fmt.Sprintf(experiment, "review", ".review.subagents.ok", `agent = "codex"`),
			want: []want{
				{name: "guard", usedFor: both},
				{name: "guard", experiment: "try", usedFor: both, errContains: `panel member "ok"`},
			},
		},
		{
			name:   "experiment that does not change the panel is merged",
			config: base + fmt.Sprintf(experiment, "review", "", `review_reasoning = "fast"`),
			want:   []want{{name: "guard", usedFor: both}},
		},
		{
			name:   "experiment for the CI workflow does not affect local reviews",
			config: base + fmt.Sprintf(experiment, "ci", ".review", `hook_review_panel = "alt"`),
			want:   []want{{name: "guard", usedFor: both}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			repo := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte(tt.config), 0o600))
			repoCfg, rawRepo, err := config.LoadRepoConfigWithRaw(repo)
			require.NoError(t, err)

			panels, err := ResolveDoctorPanels(repo, repoCfg, rawRepo, config.DefaultConfig())
			require.NoError(t, err)
			require.Len(t, panels, len(tt.want), "%+v", panels)
			for i, w := range tt.want {
				assert := assert.New(t)
				p := panels[i]
				assert.Equal(w.name, p.Name)
				assert.Equal(w.experiment, p.Experiment)
				assert.Equal(w.usedFor, p.UsedFor)
				if w.errContains == "" {
					assert.Empty(p.Error)
					assert.True(p.Synthesis.Available)
				} else {
					assert.Contains(p.Error, w.errContains)
				}
			}
		})
	}
}

func TestResolveDoctorPanelsRejectsUnselectableMember(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte(`
[review]
hook_review_panel = "guard"

[review.subagents.ok]
agent = "test"

[review.subagents.missing]
agent = "codex"
allow_failure = true

[review.panels.guard]
members = ["ok", "missing"]
synthesis_agent = "test"
`), 0o600))
	repoCfg, rawRepo, err := config.LoadRepoConfigWithRaw(repo)
	require.NoError(t, err)

	panels, err := ResolveDoctorPanels(repo, repoCfg, rawRepo, config.DefaultConfig())
	require.NoError(t, err)
	require.Len(t, panels, 1)
	assert.Contains(t, panels[0].Error, `panel member "missing"`,
		"queueing selects every member's agent, so allow_failure does not help")
}

func TestResolveDoctorPanelsReportsSignedOutMember(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte(`
[review]
hook_review_panel = "solo"

[review.subagents.only]
agent = "test"

[review.panels.solo]
members = ["only"]
synthesis_agent = "test"
`), 0o600))
	repoCfg, rawRepo, err := config.LoadRepoConfigWithRaw(repo)
	require.NoError(t, err)
	agent.MarkSignInNeeded("test", "", "")
	t.Cleanup(func() { agent.ClearSignInNeeded("test", "") })

	panels, err := ResolveDoctorPanels(repo, repoCfg, rawRepo, config.DefaultConfig())
	require.NoError(t, err)
	require.Len(t, panels, 1)
	assert.Contains(t, panels[0].Error, "sign-in needed")
}

func TestResolveDoctorPanelsProbesGemini(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "agy")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho 'not signed in; run agy login'; exit 1\n"), 0o755))
	cfg := config.DefaultConfig()
	cfg.GeminiCmd = path
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte(`
[review]
hook_review_panel = "solo"
[review.subagents.only]
agent = "gemini"
[review.panels.solo]
members = ["only"]
`), 0o600))
	repoCfg, rawRepo, err := config.LoadRepoConfigWithRaw(repo)
	require.NoError(t, err)
	agent.ClearSignInNeeded("gemini", "")
	t.Cleanup(func() { agent.ClearSignInNeeded("gemini", "") })
	panels, err := ResolveDoctorPanels(repo, repoCfg, rawRepo, cfg)
	require.NoError(t, err)
	require.Len(t, panels, 1)
	assert.Contains(t, panels[0].Error, "sign-in needed")
}

func TestResolveDoctorPanelsInconclusiveProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "agy")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho unexpected; exit 1\n"), 0o755))
	cfg := config.DefaultConfig()
	cfg.GeminiCmd = path
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte(`
[review]
hook_review_panel = "solo"
[review.subagents.only]
agent = "gemini"
[review.panels.solo]
members = ["only"]
`), 0o600))
	repoCfg, rawRepo, err := config.LoadRepoConfigWithRaw(repo)
	require.NoError(t, err)
	agent.ClearSignInNeeded("gemini", "")
	t.Cleanup(func() { agent.ClearSignInNeeded("gemini", "") })
	panels, err := ResolveDoctorPanels(repo, repoCfg, rawRepo, cfg)
	require.NoError(t, err)
	require.Len(t, panels, 1)
	assert.Contains(t, panels[0].Error, "could not check")
	assert.NotContains(t, panels[0].Error, "sign-in needed")
}

func TestDoctorPanelInconclusiveSignedOutAgentWithBackup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "agy")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho unexpected; exit 1\n"), 0o755))
	t.Setenv("PATH", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.GeminiCmd = path
	t.Cleanup(func() {
		agent.ClearSignInNeeded("gemini", "")
	})
	for _, tc := range []struct {
		name, members, synthesis string
		signedOut, backupOut     bool
		wantError                string
	}{
		{"member backup works", `["primary"]`, "", true, false, ""},
		{"member backup missing", `["primary"]`, "", true, true, "sign-in needed"},
		{"member sign-in unknown", `["primary"]`, "", false, false, "could not check"},
		{"synthesis backup works", `["one", "two"]`, "synthesis_agent = \"gemini\"", true, false, ""},
		{"synthesis backup missing", `["one", "two"]`, "synthesis_agent = \"gemini\"", true, true, "sign-in needed"},
		{"synthesis sign-in unknown", `["one", "two"]`, "synthesis_agent = \"gemini\"", false, false, "could not check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent.ClearSignInNeeded("gemini", "")
			if tc.signedOut {
				agent.MarkSignInNeeded("gemini", "agy", "")
			}
			backup := "test"
			if tc.backupOut {
				backup = "codex"
			}
			repo := t.TempDir()
			contents := fmt.Sprintf(`
review_backup_agent = %q
[review.subagents.primary]
agent = "gemini"
[review.subagents.one]
agent = "test"
[review.subagents.two]
agent = "test"
[review.panels.panel]
members = %s
%s
synthesis_backup_agent = %q
`, backup, tc.members, tc.synthesis, backup)
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte(contents), 0o600))
			repoCfg, _, err := config.LoadRepoConfigWithRaw(repo)
			require.NoError(t, err)
			p := planDoctorPanel(withSignInProbe(t.Context()), repo, "panel", repoCfg, cfg)
			problem := p.Error
			if tc.synthesis != "" {
				assert.Empty(t, p.Error)
				problem = p.Synthesis.Error
				assert.Equal(t, tc.wantError == "", p.Synthesis.Available)
			}
			if tc.wantError == "" {
				assert.Empty(t, problem)
			} else {
				assert.Contains(t, problem, tc.wantError)
			}
		})
	}
}

func TestResolveDoctorPanelsClaudeProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "claude")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho 'not signed in'; exit 1\n"), 0o755))
	cfg := config.DefaultConfig()
	cfg.ClaudeCodeCmd = path
	t.Cleanup(func() { agent.ClearSignInNeeded("claude-code", "") })
	for _, tc := range []struct {
		name, members, model, synthesis string
		checkSynthesis                  bool
	}{
		{"member", `members = ["claude"]`, `model = "model@http://127.0.0.1:1234"`, `synthesis_agent = "test"`, false},
		{"synthesis", `members = ["one", "two"]`, "", "synthesis_agent = \"claude-code\"\nsynthesis_model = \"model@http://127.0.0.1:1234\"", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent.MarkSignInNeeded("claude-code", "claude", "")
			repo := t.TempDir()
			contents := fmt.Sprintf(`
[review]
hook_review_panel = "panel"
[review.subagents.claude]
agent = "claude-code"
%s
[review.subagents.one]
agent = "test"
[review.subagents.two]
agent = "test"
[review.panels.panel]
%s
%s
`, tc.model, tc.members, tc.synthesis)
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte(contents), 0o600))
			repoCfg, rawRepo, err := config.LoadRepoConfigWithRaw(repo)
			require.NoError(t, err)
			panels, err := ResolveDoctorPanels(repo, repoCfg, rawRepo, cfg)
			require.NoError(t, err)
			require.Len(t, panels, 1)
			assert.Empty(t, panels[0].Error)
			if tc.checkSynthesis {
				assert.True(t, panels[0].Synthesis.Available)
			}
		})
	}
}

func TestDoctorAgentsUsageProvider(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		missingToken bool
	}{
		{name: "authenticated", status: 200}, {name: "rejected", status: 401}, {name: "file error", missingToken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTSVIEW_SERVER_TOKEN", "daemon-token")
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				assert.Equal(t, "/base/api/ping", r.URL.Path)
				assert.Equal(t, "Bearer daemon-token", r.Header.Get("Authorization"))
				w.WriteHeader(tc.status)
				fmt.Fprint(w, `{"ok":true,"service":"agentsview","detail":"private-server-body"}`)
			}))
			defer srv.Close()
			server, _, _ := newTestServer(t)
			cfg := config.DefaultConfig()
			cfg.AgentsView.URL = srv.URL + "/base"
			if tc.missingToken {
				cfg.AgentsView.TokenFile = filepath.Join(t.TempDir(), "missing")
			}
			server.configWatcher.cfgMu.Lock()
			server.configWatcher.cfg = cfg
			server.configWatcher.cfgMu.Unlock()
			w := httptest.NewRecorder()
			server.httpServer.Handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/doctor/agents", nil))
			require.Equal(t, http.StatusOK, w.Code)
			var out struct {
				UsageProvider *struct {
					Provider string `json:"provider"`
					URL      string `json:"url"`
					Error    string `json:"error"`
				} `json:"usage_provider"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
			require.NotNil(t, out.UsageProvider)
			assert.Equal(t, "agentsview", out.UsageProvider.Provider)
			assert.Equal(t, cfg.AgentsView.URL, out.UsageProvider.URL)
			if tc.missingToken {
				assert.Contains(t, out.UsageProvider.Error, "token_file")
				assert.Zero(t, calls)
			} else if tc.status == 401 {
				assert.Contains(t, out.UsageProvider.Error, "rejected the token")
			} else {
				assert.Empty(t, out.UsageProvider.Error)
			}
			assert.NotContains(t, w.Body.String(), "daemon-token")
			assert.NotContains(t, w.Body.String(), "private-server-body")
		})
	}
}

func TestResolveDoctorPanelsSynthesisOnlyForSeveralVotingMembers(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	const panel = `
[review]
hook_review_panel = "guard"

[review.subagents.one]
agent = "test"

[review.subagents.two]
agent = "test"

[review.subagents.watcher]
agent = "test"
non_voting = true

[review.panels.guard]
members = %s
synthesis_agent = "codex"
synthesis_instructions = %q
`
	for _, tt := range []struct {
		name          string
		members       string
		instructions  string
		synthesisName string
		available     bool
	}{
		{"one voting member passes its result through", `["one"]`, "", "", false},
		{"one voting member with an observer", `["one", "watcher"]`, "", "", false},
		{"several voting members need synthesis", `["one", "two"]`, "", "codex", false},
		{"synthesis instructions require an agent", `["one"]`, "Check the findings", "codex", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte(fmt.Sprintf(panel, tt.members, tt.instructions)), 0o600))
			repoCfg, rawRepo, err := config.LoadRepoConfigWithRaw(repo)
			require.NoError(t, err)

			panels, err := ResolveDoctorPanels(repo, repoCfg, rawRepo, config.DefaultConfig())
			require.NoError(t, err)
			require.Len(t, panels, 1)
			assert.Empty(t, panels[0].Error)
			assert.Equal(t, tt.synthesisName, panels[0].Synthesis.Name)
			assert.Equal(t, tt.available, panels[0].Synthesis.Available)
			if tt.instructions != "" {
				assert.NotEmpty(t, panels[0].Synthesis.Error)
			}
		})
	}
}

func TestDoctorSynthesisRejectsSameAgentBackup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "claude")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	cfg := config.DefaultConfig()
	cfg.ClaudeCodeCmd = path
	agent.MarkSignInNeeded("claude-code", "claude", "")
	t.Cleanup(func() { agent.ClearSignInNeeded("claude-code", "") })
	ctx := withSignInProbe(t.Context())
	d := doctorSynthesis(ctx, "", "claude-code", "", "claude", "model@http://127.0.0.1:1234", cfg)
	assert.False(t, d.Available)
	assert.Contains(t, d.Error, "isn't signed in")
}

// With the connection on, the daemon files through the API, so a kata hook
// does not need the kata CLI on its PATH.
func TestDoctorAgentsSkipsTheKataCLIWhenTheConnectionIsOn(t *testing.T) {
	server, _ := kataAPIServer(t)
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"),
		[]byte("[[hooks]]\nevent = \"review.failed\"\ntype = \"kata\"\n"), 0o600))
	get := func() DoctorAgentsOutput {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/doctor/agents?"+url.Values{"repo": {repo}}.Encode(), nil)
		w := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var out DoctorAgentsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out.Body))
		return out
	}

	assert.Empty(t, get().Body.HookTools)

	server.configWatcher.Config().Integrations.Kata.Enabled = false
	out := get()
	require.Len(t, out.Body.HookTools, 1, "with the connection off a kata hook still needs the CLI")
	assert.Equal(t, "kata", out.Body.HookTools[0].Name)
}

// Doctor asks the daemon for its Kata connection because the daemon holds the
// credential and files the hook issues. The answer names the project a hook
// would file into for the repository, and never the endpoint or credential.
func TestDoctorAgentsReportsTheKataConnection(t *testing.T) {
	get := func(t *testing.T, server *Server, repo string) (DoctorKataConnection, string) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/doctor/agents?"+url.Values{"repo": {repo}}.Encode(), nil)
		w := httptest.NewRecorder()
		server.httpServer.Handler.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var out DoctorAgentsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out.Body))
		require.NotNil(t, out.Body.KataConnection)
		return *out.Body.KataConnection, w.Body.String()
	}

	t.Run("bound repository", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		fake.AddProject(9, "feature")
		repo := testutil.NewGitRepo(t)
		repo.RunGit("remote", "add", "origin", "https://code.example/team/feature.git")
		repo.WriteFile(".kata.toml", "version = 1\n[project]\nname = \"feature\"\n")
		fake.RegisterAlias("code.example/team/feature", 9)

		got, body := get(t, server, repo.Path())
		assert.Equal(t, DoctorKataConnection{
			Enabled: true, State: "ready", Project: "feature", DefaultProject: "reviews",
			ServerVersion: "v0.19.0", APISchemaVersion: "0.28.0", Message: "The Kata connection is ready.",
		}, got)
		assert.NotContains(t, body, "synthetic-kata-credential")
		assert.NotContains(t, body, fake.URL(), "the endpoint stays on the daemon")
	})
	t.Run("unbound repository files into the default project", func(t *testing.T) {
		server, _ := kataAPIServer(t)
		got, _ := get(t, server, t.TempDir())
		assert.Equal(t, "ready", got.State, got.Message)
		assert.Equal(t, "reviews", got.Project)
	})
	t.Run("no repository", func(t *testing.T) {
		server, _ := kataAPIServer(t)
		got, _ := get(t, server, "")
		assert.Equal(t, "ready", got.State, got.Message)
		assert.Equal(t, "reviews", got.Project, "the daemon's own directory does not select a project")
	})
	// A hook's own project is a destination too, and an unbound repository
	// with no default project is only a problem for a hook that relies on one.
	for _, tc := range []struct {
		name, defaultProject, hooks string
		wantState, wantProject      string
	}{
		{"hook names a missing project", "reviews", "[[hooks]]\nevent = \"review.failed\"\ntype = \"kata\"\nproject = \"ghost\"\n", "project_not_found", "ghost"},
		{"hook names an existing project", "", "[[hooks]]\nevent = \"review.failed\"\ntype = \"kata\"\nproject = \"other\"\n", "ready", ""},
		{"no default and no kata hook", "", "", "ready", ""},
		{"no default and a hook without a project", "", "[[hooks]]\nevent = \"review.failed\"\ntype = \"kata\"\n", "project_not_found", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := kataAPIServer(t)
			server.configWatcher.Config().Integrations.Kata.DefaultProject = tc.defaultProject
			repo := t.TempDir()
			if tc.hooks != "" {
				require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte(tc.hooks), 0o600))
			}
			got, _ := get(t, server, repo)
			assert.Equal(t, tc.wantState, got.State, got.Message)
			assert.Equal(t, tc.wantProject, got.Project)
		})
	}
	t.Run("credential rejected", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		fake.Token = "a-different-credential"
		got, _ := get(t, server, t.TempDir())
		assert.Equal(t, "authentication_required", got.State)
	})
	t.Run("disabled", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		server.configWatcher.Config().Integrations.Kata.Enabled = false
		got, _ := get(t, server, t.TempDir())
		assert.False(t, got.Enabled)
		assert.Equal(t, "disabled", got.State)
		assert.Empty(t, fake.AllRequests())
	})
}

func TestDoctorRubricSetupDaemonProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a shell script")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "kata"), []byte("#!/bin/sh\nprintf '%s' '{\"docbank\":{\"credential\":\"ok\"}}'\n"), 0o755))
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".kata.toml"), []byte("[project]\nname = \"example\"\n"), 0o600))
	server, _, _ := newTestServer(t)
	cfg := config.DefaultConfig()
	cfg.KataRubrics.Mode = "current"
	cfg.Hooks = []config.HookConfig{{Event: "review.*", Type: "kata"}}
	server.configWatcher.cfgMu.Lock()
	server.configWatcher.cfg = cfg
	server.configWatcher.cfgMu.Unlock()
	get := func() DoctorAgentsOutput {
		w := httptest.NewRecorder()
		query := url.Values{"repo": {repo}}
		server.httpServer.Handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/doctor/agents?"+query.Encode(), nil))
		require.Equal(t, http.StatusOK, w.Code)
		var out DoctorAgentsOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out.Body))
		return out
	}
	out := get()
	require.NotNil(t, out.Body.RubricSetup)
	assert.Equal(t, "ok", out.Body.RubricSetup.State)
	assert.Equal(t, "example", out.Body.RubricSetup.Project)
	require.Len(t, out.Body.HookTools, 1, "kata hook plus rubric archiving should not duplicate kata in hook_tools")
	assert.Equal(t, "kata", out.Body.HookTools[0].Name)
	assert.True(t, out.Body.HookTools[0].Available)

	for _, tc := range []struct {
		name, script, state, detail string
	}{
		{name: "missing", script: `printf '%s' '{"docbank":{"credential":"missing"}}'`, state: "missing"},
		{name: "omitted", script: `printf '%s' '{}'`, state: "unknown"},
		{name: "unavailable", script: `echo secret >&2; exit 1`, state: "unknown", detail: "Kata health could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(bin, "kata"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755))
			out := get()
			require.NotNil(t, out.Body.RubricSetup)
			assert.Equal(t, tc.state, out.Body.RubricSetup.State)
			assert.Equal(t, "example", out.Body.RubricSetup.Project)
			assert.Equal(t, tc.detail, out.Body.RubricSetup.Error)
			assert.NotEmpty(t, out.Body.Agents)
			assert.NotNil(t, out.Body.UsageProvider)
		})
	}
	t.Run("timeout", func(t *testing.T) {
		server.doctorKataHealth = func(ctx context.Context, _ string) (kata.DocbankHealth, error) {
			<-ctx.Done()
			return kata.DocbankHealth{}, ctx.Err()
		}
		t.Cleanup(func() { server.doctorKataHealth = nil })
		synctest.Test(t, func(t *testing.T) {
			out := get()
			require.NotNil(t, out.Body.RubricSetup)
			assert.Equal(t, "unknown", out.Body.RubricSetup.State)
			assert.Equal(t, "example", out.Body.RubricSetup.Project)
			assert.Equal(t, "Kata health timed out after 10s", out.Body.RubricSetup.Error)
			assert.NotEmpty(t, out.Body.Agents)
			assert.NotNil(t, out.Body.UsageProvider)
		})
	})
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte("[kata_rubrics]\nmode = \"off\"\n"), 0o600))
	out = get()
	require.NotNil(t, out.Body.RubricSetup)
	assert.Equal(t, "off", out.Body.RubricSetup.State)
	require.NoError(t, os.Remove(filepath.Join(repo, ".roborev.toml")))

	require.NoError(t, os.Remove(filepath.Join(bin, "kata")))
	out = get()
	require.NotNil(t, out.Body.RubricSetup)
	assert.Equal(t, "kata_missing", out.Body.RubricSetup.State)
	assert.Equal(t, "example", out.Body.RubricSetup.Project)

	require.NoError(t, os.WriteFile(filepath.Join(repo, ".kata.toml"), []byte("[project\n"), 0o600))
	out = get()
	require.NotNil(t, out.Body.RubricSetup)
	assert.Equal(t, "binding_error", out.Body.RubricSetup.State)
	assert.Contains(t, out.Body.RubricSetup.Error, "parse")

	// Unbound repos report binding_missing even when kata is absent from PATH.
	require.NoError(t, os.Remove(filepath.Join(repo, ".kata.toml")))
	out = get()
	require.NotNil(t, out.Body.RubricSetup)
	assert.Equal(t, "binding_missing", out.Body.RubricSetup.State)
}
