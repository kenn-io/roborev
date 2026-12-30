package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestServerStopKeepsCIEventListenerUntilWorkersFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCIPollerHarness(t, "https://github.com/acme/api.git")
		comments := h.CaptureComments()
		panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 93, "worker-finish-head", "base..worker-finish-head",
			[]jobtest.JobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "Finding A"}})
		h.completeSynthesisWithReview(t, synth.ID, "## Combined findings\nVerified finding A.")

		server := newServerWithLogs(h.DB, h.Cfg, "", events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
		baseSubscribers := server.Broadcaster().SubscriberCount()
		h.Poller.Broadcaster = server.Broadcaster()
		h.Poller.PrPostTargetFn = func(context.Context, string, int) (cipoll.PanelPostTarget, error) {
			return cipoll.PanelPostTarget{Open: true, HeadSHA: "worker-finish-head"}, nil
		}
		require.NoError(t, h.Poller.Start())
		server.SetCIPoller(h.Poller)

		releaseWorker := make(chan struct{})
		server.workerPool.Wg.Add(1)
		close(server.workerPool.ReadyCh)
		go func() {
			<-releaseWorker
			server.Broadcaster().Broadcast(jobtest.CiEvent(synth.ID, "review.completed"))
			server.workerPool.Wg.Done()
		}()

		stopDone := make(chan error, 1)
		go func() { stopDone <- server.Stop() }()
		synctest.Wait()
		healthy, _ := h.Poller.HealthCheck()
		require.False(t, healthy)
		assert.Equal(t, baseSubscribers+1, server.Broadcaster().SubscriberCount())
		require.ErrorContains(t, h.Poller.Start(), "already running or stopping")

		close(releaseWorker)
		require.NoError(t, <-stopDone)
		assert.Len(t, *comments, 1)
		assert.True(t, h.panelPostedAt(t, panel.ID))
		assert.Zero(t, server.Broadcaster().SubscriberCount())
	})
}

// initGitRepoWithOrigin creates a git repo with an initial commit and
// origin pointing to itself, so origin/main and GetDefaultBranch work.
func initGitRepoWithOrigin(t *testing.T) (dir string, runGit func(args ...string) string) {
	t.Helper()
	dir = t.TempDir()
	runGit = func(args ...string) string {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@test.com",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %v\n%s", args, err, out)
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@test.com")
	runGit("config", "user.name", "Test")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("init"), 0o644), "write README.md")
	runGit("add", "-A")
	runGit("commit", "-m", "initial")
	runGit("remote", "add", "origin", dir)
	runGit("fetch", "origin")
	runGit("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	return dir, runGit
}

func TestLoadCIRepoConfig_LoadsFromDefaultBranch(t *testing.T) {
	dir, runGit := initGitRepoWithOrigin(t)

	// Commit .roborev.toml on main with CI agents override
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".roborev.toml"),
		[]byte("[ci]\nagents = [\"claude\"]\n"), 0o644), "write .roborev.toml")
	runGit("add", ".roborev.toml")
	runGit("commit", "-m", "add config")
	runGit("fetch", "origin")

	repoConfig, err := loadCIRepoConfig(dir)
	require.NoError(t, err, "loadCIRepoConfig")
	require.NotNil(t, repoConfig.Config, "expected non-nil config")
	assert.Equal(t, []string{"claude"}, repoConfig.Config.CI.Agents, "agents")
	assert.Equal(t, "refs/remotes/origin/main", repoConfig.Ref)
}

func TestLoadCIRepoConfig_FallsBackWhenNoConfigOnDefaultBranch(t *testing.T) {
	dir, _ := initGitRepoWithOrigin(t)

	// No .roborev.toml on origin/main, but put one in the working tree
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".roborev.toml"),
		[]byte("[ci]\nagents = [\"codex\"]\n"), 0o644), "write .roborev.toml")

	repoConfig, err := loadCIRepoConfig(dir)
	require.NoError(t, err, "loadCIRepoConfig")
	require.NotNil(t, repoConfig.Config, "expected filesystem fallback config")
	assert.Equal(t, []string{"codex"}, repoConfig.Config.CI.Agents, "agents from filesystem fallback")
	assert.Empty(t, repoConfig.Ref)
}

func TestLoadCIRepoConfig_PropagatesParseError(t *testing.T) {
	dir, runGit := initGitRepoWithOrigin(t)

	// Commit invalid TOML on main
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".roborev.toml"),
		[]byte("this is not valid toml [[["), 0o644), "write .roborev.toml")
	runGit("add", ".roborev.toml")
	runGit("commit", "-m", "add bad config")
	runGit("fetch", "origin")

	// Also put valid config in working tree -- should NOT be used
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".roborev.toml"),
		[]byte("[ci]\nagents = [\"codex\"]\n"), 0o644), "write .roborev.toml")

	repoConfig, err := loadCIRepoConfig(dir)
	require.Error(t, err, "expected parse error, got cfg=%+v", repoConfig.Config)
	assert.True(t, config.IsConfigParseError(err), "expected ConfigParseError, got: %v", err)
	assert.Nil(t, repoConfig.Config)
	assert.Equal(t, "refs/remotes/origin/main", repoConfig.Ref)
}

// Note: the former TestCIPollerProcessPR_EmptyMatrixStillCancelsSuperseded was
// deleted in the panel cutover. It asserted that a new push with an empty matrix
// still cancels the superseded prior batch. Panel supersede is deferred to a
// later task, so ProcessPR no longer cancels old-SHA runs here; this scenario
// will be re-covered when panel supersede lands.

func TestBuildPanelOptsSnapshotsEffectiveACPExecutionConfig(t *testing.T) {
	p := &cipoll.CIPoller{}
	p.BuildReviewPromptFn = func(context.Context, string, string, int64, int, string, string, string, string, prompt.PullRequest, *config.RepoConfig, string, *config.Config) (string, error) {
		return "prebuilt prompt", nil
	}
	frozenCommand, err := os.Executable()
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	cfg.ACP = config.ACPAgentConfigs{
		"owl":    {Command: "global-owl"},
		"unused": {Command: "global-unused"},
	}
	repoCfg := &config.RepoConfig{ACP: config.ACPAgentConfigs{
		"extra": {Command: frozenCommand},
		"goose": {Command: "default-branch-goose", Args: []string{"acp"}},
	}}

	memberOpts, synthOpts, err := p.BuildPanelOpts(t.Context(), cipoll.BuildPanelOptsInput{
		Repo:    &storage.Repo{ID: 1, RootPath: t.TempDir()},
		RepoCfg: repoCfg,
		Cfg:     cfg,
		GhRepo:  "acme/widgets",
		GitRef:  "base..head",
		Members: []config.ResolvedMember{{
			Fallbacks: []config.FallbackTarget{{Agent: "acp.extra"}},
			Name:      "reviewer", Agent: "acp.goose",
			BackupAgent: "acp.owl", BackupModel: "owl-backup-model",
		}},
		Synth: config.SynthesisSpec{
			Fallbacks: []config.FallbackTarget{{Agent: "acp.extra"}},
			Agent:     "acp.owl", BackupAgent: "acp.goose",
			Instructions: "Label each finding.",
		},
	})
	require.NoError(t, err)
	require.Len(t, memberOpts, 1)
	assert.Equal(t, "acp.goose", memberOpts[0].Agent)
	assert.Equal(t, "acp.owl", memberOpts[0].BackupAgent)
	assert.Equal(t, "owl-backup-model", memberOpts[0].BackupModel)

	var memberSnapshot struct {
		ACP config.ACPAgentConfigs `json:"acp"`
	}
	require.NoError(t, json.Unmarshal([]byte(memberOpts[0].PanelMemberConfigJSON), &memberSnapshot))
	assert.Equal(t, "default-branch-goose", memberSnapshot.ACP["goose"].Command)
	assert.Equal(t, "global-owl", memberSnapshot.ACP["owl"].Command)
	assert.Equal(t, frozenCommand, memberSnapshot.ACP["extra"].Command)
	assert.NotContains(t, memberSnapshot.ACP, "unused")

	var synthSnapshot struct {
		ACP config.ACPAgentConfigs `json:"acp"`
	}
	require.NoError(t, json.Unmarshal([]byte(synthOpts.PanelMemberConfigJSON), &synthSnapshot))
	assert.Equal(t, "global-owl", synthSnapshot.ACP["owl"].Command)
	assert.Equal(t, "default-branch-goose", synthSnapshot.ACP["goose"].Command)
	assert.Equal(t, frozenCommand, synthSnapshot.ACP["extra"].Command)
	assert.NotContains(t, synthSnapshot.ACP, "unused")
	assert.Equal(t, "acp.owl", synthOpts.Agent)
	assert.Equal(t, "acp.goose", synthOpts.BackupAgent)

	// The synthesis worker reads both parts of the same snapshot.
	synthJob := &storage.ReviewJob{
		JobType: storage.JobTypeSynthesis, Source: storage.JobSourceCI,
		PanelMemberConfigJSON: synthOpts.PanelMemberConfigJSON,
	}
	assert.Equal(t, []config.FallbackTarget{{Agent: "acp.extra"}}, workerpool.JobFallbacks(synthJob).Fallbacks)
	instructions, err := workerpool.SynthesisInstructions(synthJob)
	require.NoError(t, err)
	assert.Equal(t, "Label each finding.", instructions)
	acpRepoCfg, snapshotted, err := workerpool.CiACPRepoConfig(synthJob)
	require.NoError(t, err)
	assert.True(t, snapshotted)
	assert.Equal(t, "global-owl", acpRepoCfg.ACP["owl"].Command)

	for _, opts := range []storage.EnqueueOpts{memberOpts[0], synthOpts} {
		tc := newWorkerTestContext(t, 1)
		opts.RepoID, opts.ClaimBlocked = tc.Repo.ID, false
		job, err := tc.DB.EnqueueJob(opts)
		require.NoError(t, err)
		claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		tc.Pool.FailoverOrFailNonRetryableAgentLocked(jobtest.TestWorkerID, claimed, claimed.Agent, "unavailable")
		next, err := tc.DB.GetJobByID(job.ID)
		require.NoError(t, err)
		require.Equal(t, "acp.extra", next.Agent)
		configured, err := workerpool.ResolveReviewJobAgent(next, config.DefaultConfig())
		require.NoError(t, err)
		acp, ok := configured.(*agent.ACPAgent)
		require.True(t, ok)
		assert.Equal(t, frozenCommand, acp.CommandName())
	}
}

func TestCIPollerReloadFirstEnableUsesConfiguredGitHubAPIURL(t *testing.T) {
	t.Setenv("GITHUB_API_URL", "")
	t.Setenv("GH_TOKEN", "test-token")
	synctest.Test(t, func(t *testing.T) {
		db := testutil.OpenTestDB(t)
		cfg := config.DefaultConfig()
		cfg.CI.Enabled = false
		path := filepath.Join(t.TempDir(), "config.toml")
		server := newServerWithLogs(db, cfg, path, events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		p := cipoll.NewCIPoller(db, server.ConfigWatcher(), server.Broadcaster())
		p.RepoResolver.CanonicalRepoFn = nil
		var requests []string
		p.PrListHTTP.Transport = handlerRoundTripper{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests = append(requests, r.URL.Host+r.URL.Path)
			assert.NoError(t, json.NewEncoder(w).Encode([]any{}))
		})}
		server.SetCIPoller(p)

		daemontest.WriteTestFile(t, path, `[ci]
enabled = true
github_api_url = "https://github.example.com/api/v3"
repos = ["acme/api"]
`)
		require.NoError(t, server.configWatcher.ReloadConfig())
		synctest.Wait()
		require.Equal(t, []string{"github.example.com/api/v3/repos/acme/api/pulls"}, requests)
	})
}

func TestCIPollerReloadEnabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCIPollerHarness(t, "https://github.com/acme/api.git")
		h.Cfg.CI.Enabled = false
		path := filepath.Join(t.TempDir(), "config.toml")
		server := newServerWithLogs(h.DB, h.Cfg, path, events.NewMemoryErrorLog(), events.NewMemoryActivityLog())
		t.Cleanup(func() { require.NoError(t, server.Close()) })
		p := h.Poller
		p.Broadcaster = server.Broadcaster()
		comments := h.CaptureComments()
		p.CfgGetter = server.ConfigWatcher()
		p.RepoResolver.CanonicalRepoFn = nil
		var polls int
		p.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) {
			polls++
			return nil, nil
		}
		server.SetCIPoller(p)
		reload := func(enabled bool) {
			daemontest.WriteTestFile(t, path, fmt.Sprintf(`[ci]
enabled = %t
repos = ["acme/api"]
poll_interval = "30s"
`, enabled))
			require.NoError(t, server.configWatcher.ReloadConfig())
			synctest.Wait()
		}

		reload(true)
		require.Equal(t, 1, polls)
		panel, synth, _ := h.seedCIPanelRun(t, "acme/api", 20, "headrec111", "base..headrec111",
			[]jobtest.JobSpec{{Agent: "test", ReviewType: "review", Status: "done", Output: "Finding R"}})
		reload(false)
		health := decodeHealthStatus(t, executeHealthCheck(t.Context(), server, http.MethodGet))
		for _, component := range health.Components {
			assert.NotEqual(t, "ci", component.Name)
		}
		h.completeSynthesisWithReview(t, synth.ID, "## Combined\nVerified finding R.")
		server.Broadcaster().Broadcast(jobtest.CiEvent(synth.ID, "review.completed"))
		synctest.Wait()
		assert.Len(t, *comments, 1)
		assert.True(t, h.panelPostedAt(t, panel.ID))
		time.Sleep(65 * time.Second)
		synctest.Wait()
		assert.Equal(t, 1, polls)
		reload(true)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		assert.Equal(t, 2, polls)
	})
}
