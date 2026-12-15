package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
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
			name:        "experiment arm with a broken single agent",
			checkHealth: true,
			config:      `default_agent = "test"` + fmt.Sprintf(experiment, "0.5"),
			problem:     `"codex"`,
			manual:      `"codex"`,
			automatic:   `"codex"`,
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

			problems, manual, automatic, _ := reviewAgentProblems(t.Context(), cfg)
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
				if tt.name == "experiment arm with a broken single agent" {
					assert.Empty(t, availability.automaticAgent)
				}
			}
		})
	}
}

func TestStatusReusesAvailableAgents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newAgentHealthCache()
		t.Cleanup(c.stop)
		cfg := config.DefaultConfig()
		assert := assert.New(t)
		var runs int
		c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
			runs++
			return storage.ComponentHealth{Healthy: true}, agentAvailability{manual: true, automatic: true}
		}
		c.start(cfg)
		c.wait()
		for range 3 {
			time.Sleep(30 * time.Second)
			c.observeAvailability(cfg)
			c.wait()
		}
		assert.Equal(1, runs)
		time.Sleep(30 * time.Second)
		c.observeAvailability(cfg)
		c.wait()
		assert.Equal(2, runs)
		c.refresh(cfg)
		c.wait()
		assert.Equal(3, runs)
		c.observeAvailability(config.DefaultConfig())
		c.wait()
		assert.Equal(4, runs)
	})
}

func TestStatusRechecksAvailableAgentsAfterSignOut(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "test"
	c := newAgentHealthCache()
	t.Cleanup(func() { agent.ClearSignInNeeded("test", "") })
	t.Cleanup(c.stop)
	c.start(cfg)
	c.wait()
	require.True(t, c.observeAvailability(cfg).manual)
	c.wait()

	agent.MarkSignInNeeded("test", "", "")
	c.observeAvailability(cfg)
	c.wait()
	assert.False(t, c.observeAvailability(cfg).manual)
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
		synctest.Test(t, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			var runs atomic.Int32
			c := newCache(t, func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
				if runs.Add(1) == 1 {
					close(started)
					<-release
				}
				return unhealthy, agentAvailability{manual: true, automaticSignIn: "sign in"}
			})
			var firsts []storage.ComponentHealth
			c.onFirst = func(h storage.ComponentHealth, _ []string) { firsts = append(firsts, h) }
			c.start(cfg)
			<-started
			start := time.Now()
			pending := make(chan storage.ComponentHealth, 5)
			for range 5 {
				go func() { pending <- c.observe(cfg) }()
			}
			for range 5 {
				h := <-pending
				assert.False(t, h.Healthy)
				assert.Contains(t, h.Message, "still running")
			}
			assert.Less(t, time.Since(start), time.Second)
			assert.EqualValues(t, 1, runs.Load())
			assert.Equal(t, agentAvailability{checking: true}, c.observeAvailability(cfg))
			result := make(chan agentAvailability, 1)
			go func() { result <- c.observeAvailability(cfg) }()
			synctest.Wait()
			assert.Empty(t, result)
			c.mu.Lock()
			assert.False(t, c.dirty)
			c.mu.Unlock()
			close(release)
			availability := <-result
			assert.False(t, availability.automatic)
			assert.Equal(t, "sign in", availability.automaticSignIn)
			c.wait()
			assert.Equal(t, unhealthy, c.observe(cfg))
			assert.Equal(t, []storage.ComponentHealth{unhealthy}, firsts)
		})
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
		assert.False(t, pending.Healthy, "a result that finished after stop is discarded")
		assert.Contains(t, pending.Message, "still running")
		assert.EqualValues(t, 1, runs.Load(), "no check starts after stop")
	})
}

type pausedHealthContext struct {
	context.Context //nolint:containedctx // test wrapper pauses the cache's context check
	entered         chan struct{}
	release         chan struct{}
	once            atomic.Bool
}

func (c *pausedHealthContext) Err() error {
	err := c.Context.Err()
	if c.once.CompareAndSwap(false, true) {
		close(c.entered)
		<-c.release
	}
	return err
}

func TestAgentHealthStopWaitsForStartingRecheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newAgentHealthCache()
		gate := &pausedHealthContext{Context: c.ctx, entered: make(chan struct{}), release: make(chan struct{})}
		c.ctx = gate
		cancelled := c.ctx.Done()
		probeStarted, releaseProbe := make(chan struct{}), make(chan struct{})
		c.probePATH = func(ctx context.Context) (string, error) {
			close(probeStarted)
			<-releaseProbe
			return "", ctx.Err()
		}
		c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
			return storage.ComponentHealth{}, agentAvailability{}
		}
		started := make(chan bool, 1)
		go func() { _, ok := c.startRecheck(config.DefaultConfig); started <- ok }()
		<-gate.entered
		stopped := make(chan struct{})
		go func() { c.stop(); close(stopped) }()
		<-cancelled
		// If registration does not hold the mutex, let stop finish before the
		// paused context check resumes. This forces the old shutdown race.
		if c.mu.TryLock() {
			c.mu.Unlock()
			<-stopped
		}
		close(gate.release)
		require.True(t, <-started)
		<-probeStarted
		synctest.Wait()
		returnedEarly := false
		select {
		case <-stopped:
			returnedEarly = true
		default:
		}
		close(releaseProbe)
		<-stopped
		c.wg.Wait()
		require.False(t, returnedEarly, "stop returned before the accepted recheck finished")
	})
}

func TestReviewAgentProblemsStopsWhenCancelled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "codex"
	problems, _, _, _ := reviewAgentProblems(t.Context(), cfg)
	require.NotEmpty(t, problems, "codex is unavailable")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	problems, _, _, _ = reviewAgentProblems(ctx, cfg)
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
			c.repos = func(context.Context) ([]watchedRepo, error) {
				// Skip hook discovery, which also runs rev-parse --git-dir
				// before the worktree and synthesis settings lookups.
				return []watchedRepo{{RootPath: dir, Identity: tc.identity, Paused: true}}, nil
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

func TestReviewAgentProblemsReportSignedOutAgent(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "test"
	problems, _, _, _ := reviewAgentProblems(t.Context(), cfg)
	require.Empty(t, problems)

	agent.MarkSignInNeeded("test", "", "")
	t.Cleanup(func() { agent.ClearSignInNeeded("test", "") })
	problems, manual, automatic, _ := reviewAgentProblems(t.Context(), cfg)
	want := "(sign-in needed) test isn't signed in. Sign in to its CLI."
	assert.Equal(t, []string{want}, problems)
	assert.Equal(t, problems, manual)
	assert.Equal(t, problems, automatic)

	agent.ClearSignInNeeded("test", "")
	problems, _, _, _ = reviewAgentProblems(t.Context(), cfg)
	assert.Empty(t, problems)
}

func TestReviewAgentHealthShowsDaemonPathOnlyWhenItExplainsTheProblem(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "test"
	t.Setenv("PATH", "/daemon/only/bin")

	agent.MarkSignInNeeded("test", "", "")
	t.Cleanup(func() { agent.ClearSignInNeeded("test", "") })
	health, _ := reviewAgentHealth(t.Context(), cfg)
	assert.False(t, health.Healthy)
	assert.Contains(t, health.Message, "sign-in needed")
	assert.NotContains(t, health.Message, "/daemon/only/bin", "sign-in problems don't depend on PATH")
	agent.ClearSignInNeeded("test", "")

	cfg.DefaultAgent = "codex"
	health, _ = reviewAgentHealth(t.Context(), cfg)
	assert.False(t, health.Healthy)
	assert.Contains(t, health.Message, "daemon PATH=/daemon/only/bin", "a missing agent depends on PATH")
}

// A review that fails for lack of sign-in marks its agent signed out. The next
// health request must report it, rather than the result cached before the
// failure.
func TestAgentHealthCacheReportsSignOutAtOnce(t *testing.T) {
	cfg := config.DefaultConfig()
	const name = "signout-health-agent"
	t.Cleanup(func() { agent.ClearSignInNeeded(name, "") })
	c := newAgentHealthCache()
	var runs atomic.Int32
	preflightSignedOut := false
	c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
		runs.Add(1)
		agent.SetProbedSignOut("codex", "codex", preflightSignedOut)
		if preflightSignedOut {
			return storage.ComponentHealth{Name: "agents", Message: "signed out"}, agentAvailability{automaticSignIn: "sign in"}
		}
		if agent.SignInNeeded(name) {
			return storage.ComponentHealth{Name: "agents", Message: "signed out"}, agentAvailability{manualSignIn: "sign in"}
		}
		return storage.ComponentHealth{Name: "agents", Healthy: true}, agentAvailability{manual: true, automatic: true}
	}
	t.Cleanup(c.stop)

	c.start(cfg)
	c.wait()
	require.True(t, c.observe(cfg).Healthy)

	agent.MarkSignInNeeded(name, "", "")
	assert.False(t, c.observe(cfg).Healthy, "status right after the failed review must report the sign-out")
	c.wait()
	checks := runs.Load()
	c.settleSignIn(cfg)
	assert.Equal(t, checks, runs.Load(), "a failed run's sign-out is not rechecked before each request")

	agent.ClearSignInNeeded(name, "")
	assert.True(t, c.observe(cfg).Healthy, "status right after a successful review must clear it")
	c.wait()

	t.Cleanup(func() { agent.SetProbedSignOut("codex", "", false) })
	preflightSignedOut = true
	c.refresh(cfg)
	c.wait()
	require.Equal(t, "sign in", c.availability.automaticSignIn)
	preflightSignedOut = false
	availability := c.observeAvailability(cfg)
	assert.True(t, availability.automatic)
	assert.Empty(t, availability.automaticSignIn)
}

// A sign-in change that lands while a check is running may have been missed by
// that check, so the request waits for the follow-up check. Overlapping
// requests must not panic or hang.
func TestAgentHealthCacheSettlesSignInChangeDuringRunningCheck(t *testing.T) {
	cfg := config.DefaultConfig()
	const name = "signout-overlap-agent"
	t.Cleanup(func() { agent.ClearSignInNeeded(name, "") })
	c := newAgentHealthCache()
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var runs atomic.Int32
	c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
		out := storage.ComponentHealth{Name: "agents", Healthy: !agent.SignInNeeded(name)}
		if runs.Add(1) == 2 {
			started <- struct{}{}
			<-release // the check that began before the sign-out
		}
		return out, agentAvailability{}
	}
	t.Cleanup(c.stop)
	c.start(cfg)
	c.wait()
	require.True(t, c.observe(cfg).Healthy)

	c.refresh(cfg) // run 2 reads the signed-in state, then blocks
	<-started
	agent.MarkSignInNeeded(name, "", "")
	var wg sync.WaitGroup
	results := make(chan bool, 4)
	for range 4 {
		wg.Go(func() { results <- c.observe(cfg).Healthy })
	}
	close(release)
	wg.Wait()
	close(results)
	for healthy := range results {
		assert.False(t, healthy)
	}
}

func TestStatusReportsSignInInstructions(t *testing.T) {
	server, _ := repositoriesTestServer(t)
	server.agentHealth.wait()
	server.agentHealth.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
		return storage.ComponentHealth{Name: "agents"}, agentAvailability{
			manualSignIn: "sign in for manual", automaticSignIn: "sign in for automatic", automaticAgent: "codex",
		}
	}
	server.agentHealth.refresh(server.configWatcher.Config())
	server.agentHealth.wait()

	status, err := server.humaGetStatus(t.Context(), &GetStatusInput{})
	server.agentHealth.wait()
	require.NoError(t, err)

	assert.Equal(t, "sign in for manual", status.Body.ReviewAgentSignIn)
	assert.Equal(t, "sign in for automatic", status.Body.AutomaticReviewAgentSignIn)
	assert.Equal(t, "codex", status.Body.AutomaticReviewAgent)
}

func TestReviewAgentHealthSignIn(t *testing.T) {
	codex := "codex"
	if runtime.GOOS == "windows" {
		codex += ".exe"
	}
	const instruction = "test isn't signed in. Sign in to its CLI."
	// Both members run "test", the one agent the cases sign out.
	const memberPanel = `
default_agent = "test"
[review]
default_panel = "guard"
hook_review_panel = "guard"
[review.subagents.one]
agent = "test"
[review.panels.guard]
members = ["one"]
synthesis_agent = "codex"
`
	const synthesisPanel = `
default_agent = "codex"
[review]
default_panel = "guard"
hook_review_panel = "guard"
[review.subagents.one]
agent = "codex"
[review.subagents.two]
agent = "codex"
[review.panels.guard]
members = ["one", "two"]
synthesis_agent = "test"
`
	// One kind of review needs a sign-in, the other an agent that isn't
	// installed.
	mixedPanels := func(manual, automatic string) string {
		return fmt.Sprintf(`
default_agent = "codex"
[review]
default_panel = %q
hook_review_panel = %q
[review.subagents.out]
agent = "test"
[review.subagents.missing]
agent = "gemini"
[review.panels.out]
members = ["out"]
synthesis_agent = "codex"
[review.panels.missing]
members = ["missing"]
synthesis_agent = "codex"
`, manual, automatic)
	}
	withBackup := func(toml string) string { return "review_backup_agent = \"codex\"\n" + toml }
	tests := []struct {
		name            string
		config          string
		signedOut       []string
		manualDown      bool
		automaticDown   bool
		manualSignIn    string
		automaticSignIn string
	}{
		{
			name: "backup runs the review", config: withBackup(`default_agent = "test"`),
			signedOut: []string{"test"},
		},
		{
			name: "backup is signed out too", config: withBackup(`default_agent = "test"`),
			signedOut:  []string{"test", "codex"},
			manualDown: true, automaticDown: true, manualSignIn: instruction, automaticSignIn: instruction,
		},
		{
			name: "backup is not installed", config: "default_agent = \"test\"\nreview_backup_agent = \"gemini\"",
			signedOut:  []string{"test"},
			manualDown: true, automaticDown: true, manualSignIn: instruction, automaticSignIn: instruction,
		},
		{
			name: "panel member backup runs the review", config: withBackup(memberPanel),
			signedOut: []string{"test"},
		},
		{
			name: "panel member backup is signed out too", config: withBackup(memberPanel),
			signedOut:  []string{"test", "codex"},
			manualDown: true, automaticDown: true,
			manualSignIn: instruction, automaticSignIn: instruction,
		},
		{
			name: "colon in the agent name stays in the instruction",
			config: `default_agent = "acp.team: reviewer"
[acp."team: reviewer"]
command = "codex"
`,
			signedOut: []string{"acp.team: reviewer"}, manualDown: true, automaticDown: true,
			manualSignIn:    "acp.team: reviewer isn't signed in. Sign in to its CLI.",
			automaticSignIn: "acp.team: reviewer isn't signed in. Sign in to its CLI.",
		},
		{
			name: "synthesis without a backup", config: synthesisPanel, signedOut: []string{"test"},
			manualDown: true, automaticDown: true,
			manualSignIn: instruction, automaticSignIn: instruction,
		},
		{
			name: "synthesis backup runs the review", config: synthesisPanel + "synthesis_backup_agent = \"codex\"\n",
			signedOut: []string{"test"},
		},
		{
			name: "manual needs sign-in, automatic an install", config: mixedPanels("out", "missing"),
			signedOut: []string{"test"}, manualDown: true, automaticDown: true, manualSignIn: instruction,
		},
		{
			name: "automatic needs sign-in, manual an install", config: mixedPanels("missing", "out"),
			signedOut: []string{"test"}, manualDown: true, automaticDown: true, automaticSignIn: instruction,
		},
		{
			name: "experiment arm needs sign-in, default arm an install",
			config: `default_agent = "gemini"
[experiments.try]
enabled = true
ratio = 0.5
workflows = ["review"]

[experiments.try.config]
agent = "test"
`,
			signedOut: []string{"test"}, manualDown: true, automaticDown: true,
			manualSignIn: instruction, automaticSignIn: instruction,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PATH", filepath.Dir(writeFakeBinary(t, codex)))
			for _, name := range tt.signedOut {
				agent.MarkSignInNeeded(name, "", "")
				t.Cleanup(func() { agent.ClearSignInNeeded(name, "") })
			}
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tt.config), 0o600))
			cfg, err := config.LoadGlobalFrom(path)
			require.NoError(t, err)

			health, availability := reviewAgentHealth(t.Context(), cfg)

			assert.Equal(t, !tt.manualDown, availability.manual, health.Message)
			assert.Equal(t, !tt.automaticDown, availability.automatic, health.Message)
			assert.Equal(t, tt.manualSignIn, availability.manualSignIn)
			assert.Equal(t, tt.automaticSignIn, availability.automaticSignIn)
			if tt.name == "backup runs the review" {
				assert.Equal(t, "codex", availability.automaticAgent)
			}
		})
	}
}

func TestRepoReviewAvailabilityCarriesSignIn(t *testing.T) {
	const instruction = "test isn't signed in. Sign in to its CLI."
	signedOutRepo := testutil.NewGitRepo(t)
	signedOutRepo.CommitFile(".roborev.toml", `agent = "test"`, "use test")
	missingRepo := testutil.NewGitRepo(t)
	missingRepo.CommitFile(".roborev.toml", `agent = "codex"`, "use codex")
	require.NoError(t, os.WriteFile(filepath.Join(missingRepo.Path(), ".git", "hooks", "post-commit"),
		[]byte("#!/bin/sh\n# roborev\n"), 0o755))
	unhookedRepo := testutil.NewGitRepo(t)
	unhookedRepo.CommitFile(".roborev.toml", `agent = "codex"`, "use codex")
	agent.MarkSignInNeeded("test", "", "")
	t.Cleanup(func() { agent.ClearSignInNeeded("test", "") })
	cfg := config.DefaultConfig()
	cfg.CodexCmd = filepath.Join(t.TempDir(), "no-codex")
	signedOut := watchedRepo{RootPath: signedOutRepo.Path()}
	missing := watchedRepo{RootPath: missingRepo.Path()}
	global := agentAvailability{manualSignIn: "global manual", automaticSignIn: "global automatic"}

	tests := []struct {
		name  string
		repos []watchedRepo
		want  agentAvailability
	}{
		{
			name: "watched checkout", repos: []watchedRepo{signedOut},
			want: agentAvailability{manualSignIn: instruction, automaticSignIn: instruction, automaticAgent: "test"},
		},
		{
			name: "checkout without a hook does not explain an eligible one", repos: []watchedRepo{signedOut, missing},
			want: agentAvailability{manualSignIn: instruction, automaticAgent: "codex"},
		},
		{
			name:  "checkouts with different agents name none",
			repos: []watchedRepo{signedOut, {RootPath: unhookedRepo.Path()}},
			want:  agentAvailability{manualSignIn: instruction, automaticSignIn: instruction},
		},
		{
			name: "no valid checkout", repos: []watchedRepo{{RootPath: t.TempDir()}},
			want: global,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := repoReviewAvailability(t.Context(), cfg, tt.repos, global)
			got.problems = nil // covered by TestAgentHealthCacheRepositorySignIn
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestAgentHealthCacheRepositorySignIn(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "test"
	t.Cleanup(func() {
		agent.ClearSignInNeeded("test", "")
		agent.ClearSignInNeeded("codex", "")
		agent.SetProbedSignOut("codex", "", false)
	})
	cache := newAgentHealthCache()
	t.Cleanup(cache.stop)
	cache.repos = func(context.Context) ([]watchedRepo, error) { return []watchedRepo{{RootPath: repo.Path()}}, nil }

	repo.CommitFile(".roborev.toml", `agent = "test"`, "configure")
	cfg.DefaultAgent = "codex"
	agent.MarkSignInNeeded("codex", "codex", "")
	cache.start(cfg)
	cache.wait()
	assert.True(t, cache.latest.Healthy, cache.latest.Message)
	assert.Empty(t, cache.latest.Message)

	cfg.DefaultAgent = "test"
	repo.CommitFile(".roborev.toml", `agent = "codex"`, "configure")
	cache.refresh(cfg)
	cache.wait()
	assert.False(t, cache.latest.Healthy)
	assert.Contains(t, cache.latest.Message, "codex isn't signed in")
	working := testutil.NewGitRepo(t)
	working.CommitFile(".roborev.toml", `agent = "test"`, "configure")
	cache.repos = func(context.Context) ([]watchedRepo, error) {
		return []watchedRepo{{RootPath: repo.Path()}, {RootPath: working.Path()}}, nil
	}
	cache.refresh(cfg)
	cache.wait()
	assert.True(t, cache.availability.manual)
	assert.True(t, cache.availability.automatic)
	assert.False(t, cache.latest.Healthy)
	assert.Equal(t, 1, strings.Count(cache.latest.Message, "codex isn't signed in"))
	cache.repos = func(context.Context) ([]watchedRepo, error) { return []watchedRepo{{RootPath: repo.Path()}}, nil }

	// A repo's other errors show while the default agent is signed out.
	cfg.DefaultAgent = "codex"
	cfg.GeminiCmd = filepath.Join(t.TempDir(), "no-gemini")
	repo.CommitFile(".roborev.toml", `agent = "gemini"`, "configure")
	cache.refresh(cfg)
	cache.wait()
	assert.False(t, cache.latest.Healthy)
	assert.Contains(t, cache.latest.Message, "gemini")
}

func TestCodexHealthRefreshAndProbeCount(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	command := filepath.Join(dir, "codex")
	account := filepath.Join(dir, "account")
	count := filepath.Join(dir, "count")
	script := `#!/bin/sh
if [ "$1" = exec ]; then echo --ignore-user-config; exit 0; fi
echo probe >> "$COUNT_FILE"
while IFS= read -r line; do
 case "$line" in
 *'"id":2'*) cat "$ACCOUNT_FILE" ;;
 *'"id":3'*) echo '{"id":3,"result":{"config":{"openai_base_url":null},"origins":{}}}' ;;
 esac
done
`
	require.NoError(t, os.WriteFile(command, []byte(script), 0o755))
	require.NoError(t, os.WriteFile(account, []byte(`{"id":2,"result":{"requiresOpenaiAuth":true,"account":null}}`+"\n"), 0o600))
	t.Setenv("ACCOUNT_FILE", account)
	t.Setenv("COUNT_FILE", count)
	t.Setenv("CODEX_API_KEY", "")
	t.Cleanup(func() { agent.SetProbedSignOut("codex", "", false) })
	cfg := config.DefaultConfig()
	cfg.CodexCmd = command

	health, direct := reviewAgentHealth(t.Context(), cfg)
	const instruction = "codex isn't signed in. Run `codex login`."
	assert.False(t, health.Healthy)
	assert.Contains(t, health.Message, instruction)
	assert.False(t, direct.manual)
	assert.False(t, direct.automatic)
	assert.Equal(t, instruction, direct.automaticSignIn)
	assert.Equal(t, "codex", direct.automaticAgent)
	require.NoError(t, os.Remove(count))
	agent.SetProbedSignOut("codex", "", false)

	cfg.DefaultAgent = "test"
	first := testutil.NewGitRepo(t)
	second := testutil.NewGitRepo(t)
	first.CommitFile(".roborev.toml", `agent = "test"`, "configure")
	second.CommitFile(".roborev.toml", `agent = "test"`, "configure")
	repos := []watchedRepo{{RootPath: first.Path()}, {RootPath: second.Path()}}
	cache := newAgentHealthCache()
	t.Cleanup(cache.stop)
	cache.repos = func(context.Context) ([]watchedRepo, error) { return repos, nil }
	cache.start(cfg)
	cache.wait()
	assert.NoFileExists(t, count)
	first.CommitFile(".roborev.toml", `agent = "codex"`, "configure")
	second.CommitFile(".roborev.toml", `agent = "codex"`, "configure")
	cache.refresh(cfg)
	cache.wait()
	data, err := os.ReadFile(count)
	require.NoError(t, err)
	assert.Equal(t, "probe\n", string(data))
	assert.NotEmpty(t, cache.availability.automaticSignIn)
}

func TestAgentHealthClaudeSignInProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "claude")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho 'Not logged in. Run claude auth login'; exit 1\n"), 0o755))
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "claude-code"
	cfg.ClaudeCodeCmd = path
	t.Cleanup(func() { agent.ClearSignInNeeded("claude-code", "") })
	health, availability := reviewAgentHealth(t.Context(), cfg)
	assert.False(t, health.Healthy)
	assert.NotEmpty(t, availability.automaticSignIn)
	cfg.DefaultModel = "model@http://127.0.0.1:1234"
	_, err := singleReviewAgentError(withSignInProbe(t.Context()), nil, cfg)
	require.NoError(t, err)
	cfg.DefaultModel = "model"
	_, err = singleReviewAgentError(withSignInProbe(t.Context()), nil, cfg)
	require.ErrorContains(t, err, "isn't signed in")
}

func TestReviewAgentInconclusiveProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "claude")
	cfg := config.DefaultConfig()
	cfg.ClaudeCodeCmd = path
	cfg.ReviewAgent = "claude-code"
	agent.ClearSignInNeeded("claude-code", "")
	t.Cleanup(func() { agent.ClearSignInNeeded("claude-code", "") })
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho unexpected; exit 1\n"), 0o755))
	health, availability := reviewAgentHealth(t.Context(), cfg)
	assert.False(t, health.Healthy)
	assert.Contains(t, health.Message, "could not check")
	assert.True(t, SignInUnchecked(availability.automaticSignIn), availability.automaticSignIn)
	assert.NotContains(t, health.Message, "sign-in needed")
	assert.Contains(t, availability.automaticSignIn, "could not check whether claude-code is signed in")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	health, _ = reviewAgentHealth(t.Context(), cfg)
	assert.True(t, health.Healthy, health.Message)
}

func TestInitialAgentHealthLogsOnlyConfirmedFailures(t *testing.T) {
	errors, _ := createTestErrorLog(t)
	s := &Server{errorLog: errors}
	unchecked := signInNeededMarker + "Roborev could not check whether claude-code is signed in."
	s.logInitialAgentHealth(storage.ComponentHealth{}, []string{unchecked})
	assert.Empty(t, errors.Recent())
	s.logInitialAgentHealth(storage.ComponentHealth{}, []string{unchecked, "agent codex unavailable"})
	entries := errors.Recent()
	require.Len(t, entries, 1)
	assert.Contains(t, entries[0].Message, "agent codex unavailable")
	assert.NotContains(t, entries[0].Message, "could not check")

	if runtime.GOOS != "windows" {
		path := filepath.Join(t.TempDir(), "claude")
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho unexpected; exit 1\n"), 0o755))
		cfg := config.DefaultConfig()
		cfg.DefaultAgent = "test"
		cfg.ClaudeCodeCmd = path
		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", `agent = "claude-code"`, "configure")
		agent.ClearSignInNeeded("claude-code", "")
		t.Cleanup(func() { agent.ClearSignInNeeded("claude-code", "") })
		cache := newAgentHealthCache()
		t.Cleanup(cache.stop)
		cache.repos = func(context.Context) ([]watchedRepo, error) { return []watchedRepo{{RootPath: repo.Path()}}, nil }
		var problems []string
		cache.onFirst = func(health storage.ComponentHealth, got []string) {
			problems = got
			s.logInitialAgentHealth(health, got)
		}
		cache.start(cfg)
		cache.wait()
		assert.Contains(t, strings.Join(problems, " "), "could not check whether claude-code is signed in")
		assert.Len(t, errors.Recent(), 1)
	}
}

func TestBackgroundSignInProbeOutlastsForegroundDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "claude")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nsleep 6\necho 'Not logged in'; exit 1\n"), 0o755))
	cfg := config.DefaultConfig()
	cfg.ClaudeCodeCmd = path
	agent.ClearSignInNeeded("claude-code", "")
	t.Cleanup(func() { agent.ClearSignInNeeded("claude-code", "") })
	ctx := context.WithValue(t.Context(), signInProbeKey{}, &signInProbeState{done: make(map[signInProbeTarget]agent.ProbeResult), background: true})

	probeSignInIfRelevant(ctx, nil, cfg, signInProbeTarget{"claude-code", ""})

	assert.True(t, agent.SignInNeeded("claude-code"))
}

func TestAgentHealthProbesBackupOnlyWhenNeeded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "claude")
	count := filepath.Join(t.TempDir(), "probes")
	script := "#!/bin/sh\necho probe >> '" + count + "'\necho 'Not logged in'; exit 1\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "test"
	cfg.DefaultBackupAgent = "claude-code"
	cfg.ClaudeCodeCmd = path
	t.Cleanup(func() { agent.ClearSignInNeeded("test", ""); agent.ClearSignInNeeded("claude-code", "") })
	_, err := singleReviewAgentError(withSignInProbe(t.Context()), nil, cfg)
	require.NoError(t, err)
	assert.NoFileExists(t, count)
	agent.MarkSignInNeeded("test", "", "")
	_, err = singleReviewAgentError(withSignInProbe(t.Context()), nil, cfg)
	require.ErrorContains(t, err, "isn't signed in")
	assert.True(t, agent.SignInNeeded("claude-code"))
	data, err := os.ReadFile(count)
	require.NoError(t, err)
	assert.Equal(t, "probe\n", string(data))
}
