package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

func TestReviewAgentProblems(t *testing.T) {
	// Only the built-in test agent runs; codex is unavailable.
	t.Setenv("PATH", t.TempDir())

	const panels = `
[review.subagents.ok]
agent = "test"

[review.panels.guard]
members = ["ok"]
synthesis_agent = "test"
`
	const experiment = `
[experiments.try]
enabled = true
ratio = %s
workflows = ["review"]

[experiments.try.config]
agent = "codex"
`
	panel := func(member string) string {
		return fmt.Sprintf(`
[review.subagents.one]
agent = "test"
[review.subagents.two]
agent = %q
[review.panels.guard]
members = ["one", "two"]
synthesis_agent = "test"
`, member)
	}
	tests := []struct {
		name        string
		config      string
		problem     string
		manual      string
		automatic   string
		checkHealth bool
	}{
		{
			name:   "single agent that runs",
			config: `default_agent = "test"`,
		},
		{
			name:      "single agent that cannot run",
			config:    `default_agent = "codex"`,
			problem:   `"codex"`,
			manual:    `"codex"`,
			automatic: `"codex"`,
		},
		{
			name: "agent chosen by the default reasoning level",
			config: `default_agent = "test"
review_agent_thorough = "codex"`,
			problem:   `"codex"`,
			manual:    `"codex"`,
			automatic: `"codex"`,
		},
		{
			name: "agent chosen by another reasoning level is not used",
			config: `default_agent = "test"
review_agent_fast = "codex"`,
		},
		{
			name: "post-commit panel does not hide a broken manual single agent",
			config: `default_agent = "codex"
[review]
hook_review_panel = "guard"
` + panels,
			problem:     `"codex"`,
			manual:      `"codex"`,
			checkHealth: true,
		},
		{
			name: "manual panel does not hide a broken post-commit single agent",
			config: `default_agent = "codex"
[review]
default_panel = "guard"
` + panels,
			problem:     `"codex"`,
			automatic:   `"codex"`,
			checkHealth: true,
		},
		{
			name: "panels for both kinds of review",
			config: `default_agent = "codex"
[review]
default_panel = "guard"
hook_review_panel = "guard"
` + panels,
		},
		{
			name:        "working manual panel with a missing single agent",
			config:      "default_agent = \"codex\"\n[review]\ndefault_panel = \"guard\"\n" + panel("test"),
			problem:     `"codex"`,
			automatic:   `"codex"`,
			checkHealth: true,
		},
		{
			name:        "manual panel with an uninstalled member and a working single agent",
			config:      "default_agent = \"test\"\n[review]\ndefault_panel = \"guard\"\n" + panel("codex"),
			problem:     "panel member",
			manual:      "panel member",
			checkHealth: true,
		},
		{
			name:        "broken post-commit panel alone",
			config:      "default_agent = \"test\"\n[review]\nhook_review_panel = \"guard\"\n" + panel("codex"),
			problem:     "panel member",
			automatic:   "panel member",
			checkHealth: true,
		},
		{
			name:      "experiment arm with a broken single agent",
			config:    `default_agent = "test"` + fmt.Sprintf(experiment, "0.5"),
			problem:   `"codex"`,
			manual:    `"codex"`,
			automatic: `"codex"`,
		},
		{
			name:   "experiment arm that no review is assigned to is not checked",
			config: `default_agent = "test"` + fmt.Sprintf(experiment, "0"),
		},
		{
			name:      "experiment arm that every review is assigned to is checked",
			config:    `default_agent = "test"` + fmt.Sprintf(experiment, "1"),
			problem:   `"codex"`,
			manual:    `"codex"`,
			automatic: `"codex"`,
		},
		{
			name: "default arm is checked at ratio 1 because unenrolled reviews use it",
			config: `default_agent = "codex"
[experiments.try]
enabled = true
ratio = 1
workflows = ["review"]

[experiments.try.config]
agent = "test"
`,
			problem:   `"codex"`,
			manual:    `"codex"`,
			automatic: `"codex"`,
		},
		{
			name: "panel with one voting member needs no synthesis agent",
			config: `default_agent = "test"
[review]
default_panel = "guard"
hook_review_panel = "guard"
[review.subagents.ok]
agent = "test"
[review.panels.guard]
members = ["ok"]
synthesis_agent = "codex"
`,
		},
		{
			name: "non-voting observers do not make a panel need a synthesis agent",
			config: `default_agent = "test"
[review]
default_panel = "guard"
hook_review_panel = "guard"
[review.subagents.ok]
agent = "test"
[review.subagents.watcher]
agent = "test"
non_voting = true
[review.panels.guard]
members = ["ok", "watcher"]
synthesis_agent = "codex"
`,
		},
		{
			name: "panel with several voting members needs its synthesis agent",
			config: `default_agent = "test"
[review]
default_panel = "guard"
hook_review_panel = "guard"
[review.subagents.one]
agent = "test"
[review.subagents.two]
agent = "test"
[review.panels.guard]
members = ["one", "two"]
synthesis_agent = "codex"
`,
			problem:   "synthesis",
			manual:    "synthesis",
			automatic: "synthesis",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tt.config), 0o600))
			cfg, err := config.LoadGlobalFrom(path)
			require.NoError(t, err)

			problems, manual, automatic := reviewAgentProblems(t.Context(), cfg)
			for _, check := range []struct {
				got  []string
				want string
			}{{problems, tt.problem}, {manual, tt.manual}, {automatic, tt.automatic}} {
				if check.want == "" {
					assert.Empty(t, check.got)
				} else if assert.NotEmpty(t, check.got) {
					assert.Contains(t, check.got[0], check.want)
				}
			}
			if tt.checkHealth {
				_, availability := reviewAgentHealth(t.Context(), cfg)
				assert.Equal(t, tt.manual == "", availability.manual)
				assert.Equal(t, tt.automatic == "", availability.automatic)
			}
		})
	}
}

func TestAgentHealthCache(t *testing.T) {
	cfg := config.DefaultConfig()
	unhealthy := storage.ComponentHealth{Name: "agents", Message: "no agent"}
	newCache := func(t *testing.T, run func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability)) *agentHealthCache {
		c := newAgentHealthCache()
		c.run = run
		t.Cleanup(c.stop)
		return c
	}

	t.Run("requests share one check and see a pending result until it finishes", func(t *testing.T) {
		started := make(chan struct{}, 10)
		release := make(chan struct{})
		var runs atomic.Int32
		c := newCache(t, func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
			runs.Add(1)
			started <- struct{}{}
			<-release
			return unhealthy, agentAvailability{manual: true, automatic: false}
		})
		var firsts []storage.ComponentHealth
		c.onFirst = func(h storage.ComponentHealth) { firsts = append(firsts, h) }

		for range 5 {
			pending := c.observe(cfg)
			assert.True(t, pending.Healthy)
			assert.Contains(t, pending.Message, "still running")
			assert.Equal(t, agentAvailability{manual: true, automatic: true}, c.observeAvailability(cfg), "reviews read as available until the first check ends")
		}
		<-started
		assert.EqualValues(t, 1, runs.Load(), "concurrent requests start one check")

		close(release)
		c.wait()
		assert.Equal(t, unhealthy, c.observe(cfg))
		assert.Equal(t, agentAvailability{manual: true, automatic: false}, c.observeAvailability(cfg))
		c.wait()
		assert.Equal(t, []storage.ComponentHealth{unhealthy}, firsts, "only the first result is reported at startup")
	})

	t.Run("refresh queues one follow-up check when a check is in flight", func(t *testing.T) {
		started := make(chan int32, 10)
		releaseFirst := make(chan struct{})
		var runs atomic.Int32
		c := newCache(t, func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
			n := runs.Add(1)
			started <- n
			if n == 1 {
				<-releaseFirst
				return unhealthy, agentAvailability{manual: false, automatic: false}
			}
			return storage.ComponentHealth{Name: "agents", Healthy: true}, agentAvailability{manual: true, automatic: true}
		})

		c.start(cfg)
		assert.EqualValues(t, 1, <-started)
		c.refresh(cfg)
		c.refresh(cfg)
		close(releaseFirst)
		assert.EqualValues(t, 2, <-started)
		c.wait()
		assert.EqualValues(t, 2, runs.Load())
		assert.Equal(t, agentAvailability{manual: true, automatic: true}, c.observeAvailability(cfg))
	})

	t.Run("stop cancels a running check, waits for it, and starts no more", func(t *testing.T) {
		started := make(chan struct{}, 10)
		var runs atomic.Int32
		c := newCache(t, func(ctx context.Context, _ *config.Config) (storage.ComponentHealth, agentAvailability) {
			runs.Add(1)
			started <- struct{}{}
			<-ctx.Done()
			return unhealthy, agentAvailability{}
		})

		c.observe(cfg)
		<-started
		c.stop()

		pending := c.observe(cfg)
		assert.True(t, pending.Healthy, "a result that finished after stop is discarded")
		assert.Contains(t, pending.Message, "still running")
		assert.EqualValues(t, 1, runs.Load(), "no check starts after stop")
	})
}

func TestStatusFindsAgentInstalledAfterNoAgentCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the agent")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	server, _, _ := newTestServer(t)
	server.configWatcher.Config().DefaultAgent = "codex"
	server.agentHealth.wait()
	_, err := server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	server.agentHealth.wait()
	status, err := server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	server.agentHealth.wait()
	require.False(t, status.Body.ReviewAgentsAvailable, "no agent is installed yet")

	require.NoError(t, os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	status, err = server.humaGetStatus(t.Context(), &GetStatusInput{})
	require.NoError(t, err)
	server.agentHealth.wait()
	assert.True(t, status.Body.ReviewAgentsAvailable, "the first answer after the install sees the agent")
}

func TestAgentHealthCacheBoundsWaitAfterNoAgent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.DefaultConfig()
		release := make(chan struct{})
		var runs atomic.Int32
		c := newAgentHealthCache()
		c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
			if runs.Add(1) > 1 {
				<-release
				return storage.ComponentHealth{Name: "agents", Healthy: true}, agentAvailability{manual: true, automatic: true}
			}
			return storage.ComponentHealth{Name: "agents", Message: "no agent"}, agentAvailability{}
		}
		c.start(cfg)
		c.wait()

		start := time.Now()
		assert.Equal(t, agentAvailability{}, c.observeAvailability(cfg), "a hung check leaves the saved result")
		assert.Equal(t, unavailableRefreshWait, time.Since(start))

		close(release)
		c.wait()
		assert.Equal(t, agentAvailability{manual: true, automatic: true}, c.observeAvailability(cfg))
		c.stop()
	})
}

func TestReviewAgentProblemsStopsWhenCancelled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "codex"
	problems, _, _ := reviewAgentProblems(t.Context(), cfg)
	require.NotEmpty(t, problems, "codex is unavailable")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	problems, _, _ = reviewAgentProblems(ctx, cfg)
	assert.Empty(t, problems, "a cancelled check does not run its probes")
}

func TestAgentHealthStopsDuringRepositoryLookups(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a shell script as git")
	}
	for _, tc := range []struct {
		name, command, identity string
		projects, synthesis     bool
	}{
		{"branch", "symbolic-ref HEAD", "test", false, false},
		{"detached HEAD", "rev-parse HEAD", "test", false, false},
		{"identity", "remote get-url origin", "", false, false},
		{"project settings", "remote get-url origin", "test", true, false},
		{"worktree settings", "rev-parse --git-dir", "test", false, false},
		{"synthesis settings", "rev-parse --git-dir", "test", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "started")
			release := filepath.Join(dir, "release")
			require.NoError(t, exec.CommandContext(t.Context(), "mkfifo", release).Run())
			pipe, err := os.OpenFile(release, os.O_RDWR, 0)
			require.NoError(t, err)
			t.Cleanup(func() { _ = pipe.Close() })
			block := fmt.Sprintf(": > %q; read -r signal < %q", marker, release)
			if tc.synthesis {
				block = fmt.Sprintf("if [ -f %q ]; then %s; else : > %q; fi", filepath.Join(dir, "loaded"), block, filepath.Join(dir, "loaded"))
			}
			script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  "rev-parse --show-toplevel") printf '%%s\n' %q ;;
  %q) %s ;;
  "symbolic-ref HEAD") exit 1 ;;
esac
`, dir, tc.command, block)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700))
			t.Setenv("PATH", dir)
			c := newAgentHealthCache()
			c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
				return storage.ComponentHealth{}, agentAvailability{manual: true, automatic: true}
			}
			c.repos = func(context.Context) []watchedRepo {
				return []watchedRepo{{RootPath: dir, Identity: tc.identity, PostCommitHook: true}}
			}
			t.Cleanup(func() { _, _ = pipe.WriteString("release\n"); c.stop() })
			cfg := config.DefaultConfig()
			if tc.projects {
				cfg.Projects = map[string]config.ProjectConfig{"example.com/team/project": {}}
			}
			if tc.synthesis {
				path := filepath.Join(dir, "config.toml")
				require.NoError(t, os.WriteFile(path, []byte(`
[review]
default_panel = "guard"
[review.subagents.one]
agent = "test"
[review.subagents.two]
agent = "test"
[review.panels.guard]
members = ["one", "two"]
synthesis_agent = "test"
`), 0o600))
				var err error
				cfg, err = config.LoadGlobalFrom(path)
				require.NoError(t, err)
			}
			c.start(cfg)
			// The marker comes from the external git process.
			require.Eventually(t, func() bool { _, err := os.Stat(marker); return err == nil }, 5*time.Second, 10*time.Millisecond)
			done := make(chan struct{})
			go func() { c.stop(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				assert.Fail(t, "stopping the health check waited for git")
				_, _ = pipe.WriteString("release\n")
				<-done
			}
		})
	}
}
