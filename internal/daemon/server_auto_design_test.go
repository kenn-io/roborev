package daemon

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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

// resetAutoDesignMetrics zeroes the package-global counters.
func resetAutoDesignMetrics() {
	autoDesignMetrics.triggeredHeuristic.Store(0)
	autoDesignMetrics.skippedHeuristic.Store(0)
	autoDesignMetrics.triggeredClassifier.Store(0)
	autoDesignMetrics.skippedClassifier.Store(0)
	autoDesignMetrics.classifierFailed.Store(0)
}

func newAutoDesignTestServer(t *testing.T) (*Server, *storage.Repo) {
	t.Helper()
	db, repoPath := testutil.OpenTestDBWithDir(t)
	testutil.InitTestGitRepo(t, repoPath)

	cfg := config.DefaultConfig()
	srv := NewServer(db, cfg, "")

	repo, err := db.GetOrCreateRepo(repoPath)
	require.NoError(t, err)
	return srv, repo
}

func enableAutoDesignReviewForRepo(t *testing.T, repoPath string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(repoPath, ".roborev.toml"),
		[]byte(`[auto_design_review]
enabled = true
`), 0o644))
}

func enableHookAutoDesignReviewForRepo(t *testing.T, repoPath string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(repoPath, ".roborev.toml"),
		[]byte(`[auto_design_review]
hook_enabled = true
`), 0o644))
}

func TestResolveDesignAgentGenericDefaultAgentCanAutoDetect(t *testing.T) {
	t.Setenv("PATH", "")
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "local-auto-design"})

	cfg := config.DefaultConfig()
	cfg.DefaultAgent = "claude-code"
	designAgent, designModel := resolveDesignAgent(t.TempDir(), cfg)

	assert.Equal(t, "local-auto-design", designAgent)
	assert.Empty(t, designModel)
}

func TestResolveDesignAgentUnavailableNamedACPStoresNamespacedIdentity(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.DesignAgent = "acp.goose"
	cfg.ACP = config.ACPAgentConfigs{
		"goose": {Command: "missing-goose-design-acp"},
	}

	designAgent, _ := resolveDesignAgent(t.TempDir(), cfg)
	assert.Equal(t, "acp.goose", designAgent)
}

func TestMaybeDispatchAutoDesign_HeuristicUsesThoroughDesignAgentConfig(t *testing.T) {
	srv, repo := newAutoDesignTestServer(t)

	const primaryAgent = "local-design-thorough-primary"
	agent.RegisterForTest(t, &unavailableSynthesisCommandAgent{
		name:    primaryAgent,
		command: "roborev-missing-local-design-thorough-primary",
	})
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "local-design-auto-detect"})
	t.Setenv("PATH", "")

	require.NoError(t, os.WriteFile(filepath.Join(repo.RootPath, ".roborev.toml"), []byte(`
design_agent_thorough = "local-design-thorough-primary"
design_model_thorough = "local-thorough-model"

[auto_design_review]
enabled = true
`), 0o644))

	commit, err := srv.db.GetOrCreateCommit(repo.ID, "decafbad", "Author", "refactor: rework api", time.Now())
	require.NoError(t, err)
	diff := "+x\n+y\n+a\n+b\n+c\n+d\n+e\n+f\n+g\n+h\n+i\n+j\n+k\n+l\n"
	parent := &storage.ReviewJob{
		ID:            1000,
		RepoID:        repo.ID,
		CommitID:      &commit.ID,
		GitRef:        "decafbad",
		Agent:         "test",
		JobType:       storage.JobTypeReview,
		Status:        storage.JobStatusQueued,
		EnqueuedAt:    time.Now(),
		RepoPath:      repo.RootPath,
		CommitSubject: "refactor: rework api",
		DiffContent:   &diff,
	}

	require.NoError(t, srv.maybeDispatchAutoDesign(t.Context(), parent))

	queued, err := srv.db.ListJobsByStatus(repo.ID, storage.JobStatusQueued)
	require.NoError(t, err)
	var found *storage.ReviewJob
	for i := range queued {
		j := queued[i]
		if j.GitRef == "decafbad" && j.ReviewType == "design" && j.Source == "auto_design" {
			found = &j
			break
		}
	}
	require.NotNil(t, found, "expected an auto_design design row")
	full, err := srv.db.GetJobByID(found.ID)
	require.NoError(t, err)
	assert := assert.New(t)
	assert.Equal(primaryAgent, full.Agent)
	assert.Equal("local-thorough-model", full.Model)
	assert.Equal("thorough", full.Reasoning)
}

func TestMaybeDispatchAutoDesign_HookEnabledRequiresPostCommitSource(t *testing.T) {
	srv, repo := newAutoDesignTestServer(t)
	enableHookAutoDesignReviewForRepo(t, repo.RootPath)

	commit, err := srv.db.GetOrCreateCommit(repo.ID, "cafebabe", "Author", "refactor: manual", time.Now())
	require.NoError(t, err)
	diff := "+x\n+y\n+a\n+b\n+c\n+d\n+e\n+f\n+g\n+h\n+i\n+j\n"
	parent := &storage.ReviewJob{
		ID:            999,
		RepoID:        repo.ID,
		CommitID:      &commit.ID,
		GitRef:        "cafebabe",
		Agent:         "test",
		JobType:       storage.JobTypeReview,
		Status:        storage.JobStatusQueued,
		EnqueuedAt:    time.Now(),
		RepoPath:      repo.RootPath,
		CommitSubject: "refactor: manual",
		DiffContent:   &diff,
	}

	require.NoError(t, srv.maybeDispatchAutoDesign(t.Context(), parent))

	for _, s := range []storage.JobStatus{storage.JobStatusQueued, storage.JobStatusSkipped} {
		jobs, err := srv.db.ListJobsByStatus(repo.ID, s)
		require.NoError(t, err)
		for _, j := range jobs {
			assert.NotEqual(t, "auto_design", j.Source,
				"manual enqueue must not create auto-design rows when only hook_enabled is set")
		}
	}
}

func TestMaybeDispatchAutoDesign_HookEnabledRunsForPostCommitSource(t *testing.T) {
	srv, repo := newAutoDesignTestServer(t)
	enableHookAutoDesignReviewForRepo(t, repo.RootPath)

	commit, err := srv.db.GetOrCreateCommit(repo.ID, "feedbabe", "Author", "refactor: hook", time.Now())
	require.NoError(t, err)
	diff := "+x\n+y\n+a\n+b\n+c\n+d\n+e\n+f\n+g\n+h\n+i\n+j\n"
	parent := &storage.ReviewJob{
		ID:            999,
		RepoID:        repo.ID,
		CommitID:      &commit.ID,
		GitRef:        "feedbabe",
		Agent:         "test",
		JobType:       storage.JobTypeReview,
		Status:        storage.JobStatusQueued,
		EnqueuedAt:    time.Now(),
		RepoPath:      repo.RootPath,
		CommitSubject: "refactor: hook",
		DiffContent:   &diff,
		Source:        "post_commit",
	}

	require.NoError(t, srv.maybeDispatchAutoDesign(t.Context(), parent))

	queued, err := srv.db.ListJobsByStatus(repo.ID, storage.JobStatusQueued)
	require.NoError(t, err)
	var found *storage.ReviewJob
	for i := range queued {
		j := queued[i]
		if j.GitRef == "feedbabe" && j.ReviewType == "design" && j.Source == "auto_design" {
			found = &j
			break
		}
	}
	require.NotNil(t, found, "expected hook-enabled auto-design row for post_commit source")
	assert.Equal(t, storage.JobTypeReview, found.JobType)
}

func TestPostCommitHookAutoDesignUsesActiveConfig(t *testing.T) {
	assert := assert.New(t)
	resetAutoDesignMetrics()
	t.Cleanup(resetAutoDesignMetrics)

	db, tmpDir := testutil.OpenTestDBWithDir(t)
	configPath := filepath.Join(tmpDir, "custom-config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
[auto_design_review]
hook_enabled = true
trigger_paths = ["migrations/**"]
`), 0o644))
	cfg, err := config.LoadGlobalFrom(configPath)
	require.NoError(t, err)
	require.True(t, cfg.AutoDesignReview.HookEnabled)

	srv := NewServer(db, cfg, configPath)
	t.Cleanup(func() { _ = srv.Close() })

	repo := testutil.NewGitRepo(t)
	repo.CommitFile("base.txt", "base", "base")
	sha := repo.CommitFile("migrations/001.sql", "create table t(id integer);\n", "feat: add migration")

	job := enqueueViaHTTP(t, srv, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   sha,
		Agent:    "test",
		Source:   "post_commit",
	})
	assert.Equal("post_commit", job.Source)

	storedRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	assert.Equal(1, autoDesignRowsForSHA(t, db, storedRepo.ID, sha),
		"hook-only auto-design should use the daemon's active config, not the default global path")
	assert.EqualValues(1, autoDesignMetrics.Snapshot().TriggeredHeuristic)
}

func TestAutoDesignMetrics_RecordHeuristic(t *testing.T) {
	resetAutoDesignMetrics()
	t.Cleanup(resetAutoDesignMetrics)

	srv, repo := newAutoDesignTestServer(t)
	enableAutoDesignReviewForRepo(t, repo.RootPath)

	commit, err := srv.db.GetOrCreateCommit(repo.ID, "feedcafe", "Author", "refactor: rework", time.Now())
	require.NoError(t, err)
	bigDiff := "+x\n+y\n+a\n+b\n+c\n+d\n+e\n+f\n+g\n+h\n+i\n+j\n+k\n+l\n"
	parent := &storage.ReviewJob{
		RepoID: repo.ID, CommitID: &commit.ID, GitRef: "feedcafe",
		JobType: storage.JobTypeReview, Status: storage.JobStatusQueued,
		EnqueuedAt: time.Now(), RepoPath: repo.RootPath,
		CommitSubject: "refactor: rework", DiffContent: &bigDiff,
	}
	require.NoError(t, srv.maybeDispatchAutoDesign(t.Context(), parent))

	snap := autoDesignMetrics.Snapshot()
	assert.EqualValues(t, 1, snap.TriggeredHeuristic)
	assert.EqualValues(t, 0, snap.SkippedHeuristic)
}

func TestAutoDesignStatusForResponse_DisabledOmitted(t *testing.T) {
	resetAutoDesignMetrics()
	srv, _ := newAutoDesignTestServer(t)
	// No repo enables auto_design_review.
	srv.autoDesignStatusForResponse()
	waitForAutoDesignRepoScan(t, srv)
	got := srv.autoDesignStatusForResponse()
	assert.Nil(t, got)
}

func TestAutoDesignStatusForResponse_DisabledRegularRepoDoesNotSpawnGit(t *testing.T) {
	resetAutoDesignMetrics()
	db := testutil.OpenTestDB(t)
	repo := testutil.NewGitRepo(t)
	_, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)

	srv := NewServer(db, config.DefaultConfig(), "")
	marker := filepath.Join(t.TempDir(), "git-invoked")
	t.Setenv("ROBOREV_GIT_MARKER", marker)

	fakeGit := "#!/bin/sh\n: > \"$ROBOREV_GIT_MARKER\"\nexit 1\n"
	if runtime.GOOS == "windows" {
		fakeGit = "@echo git > \"%ROBOREV_GIT_MARKER%\"\r\n@exit /b 1\r\n"
	}
	restore := testutil.MockBinaryInPath(t, "git", fakeGit)
	defer restore()

	srv.autoDesignStatusForResponse()
	waitForAutoDesignRepoScan(t, srv)
	got := srv.autoDesignStatusForResponse()
	assert.Nil(t, got)
	_, err = os.Stat(marker)
	assert.True(t, os.IsNotExist(err), "disabled status path must not shell out to git for regular repos without config")
}

func waitForAutoDesignRepoScan(t *testing.T, srv *Server) {
	t.Helper()
	// The scan waits on external SQLite queries and git subprocesses.
	require.Eventually(t, func() bool {
		srv.autoDesignScanMu.Lock()
		defer srv.autoDesignScanMu.Unlock()
		return !srv.autoDesignScanRunning
	}, 5*time.Second, time.Millisecond)
}

func TestAutoDesignStatus_FirstRequestReturnsWhileGitStalls(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake git uses a shell script")
	}
	srv, db, _ := newTestServer(t)
	_, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	marker := filepath.Join(t.TempDir(), "git-invoked")
	release := filepath.Join(t.TempDir(), "release-git")
	t.Setenv("ROBOREV_GIT_MARKER", marker)
	t.Setenv("ROBOREV_GIT_RELEASE", release)
	restore := testutil.MockBinaryInPath(t, "git", `#!/bin/sh
: > "$ROBOREV_GIT_MARKER"
while [ ! -f "$ROBOREV_GIT_RELEASE" ]; do sleep 0.01; done
exit 1
`)
	t.Cleanup(restore)
	done := make(chan struct{})
	t.Cleanup(func() {
		assert.NoError(t, os.WriteFile(release, nil, 0o600))
		<-done
		waitForAutoDesignRepoScan(t, srv)
	})
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status", nil)
	go func() {
		srv.httpServer.Handler.ServeHTTP(w, r)
		close(done)
	}()
	// Wait for the external fake git process to stall before checking the response.
	require.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 5*time.Second, time.Millisecond)
	// HTTP status must finish while the external git process remains blocked.
	require.Eventually(t, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}, 5*time.Second, time.Millisecond)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.NotContains(t, w.Body.String(), `"auto_design"`)
	// Shutdown must finish while the external git process remains blocked.
	require.NoError(t, srv.Stop())
}

func TestAutoDesignStatusForResponse_StaleRequestsShareRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, db, _ := newTestServer(t)
		db.SetMaxOpenConns(1)
		require.Nil(t, srv.autoDesignStatusForResponse())
		waitForAutoDesignRepoScan(t, srv)
		time.Sleep(autoDesignRepoScanTTL + time.Second)
		// A newly registered repo must also appear after a refresh.
		repoPath := t.TempDir()
		enableAutoDesignReviewForRepo(t, repoPath)
		_, err := db.GetOrCreateRepo(repoPath)
		require.NoError(t, err)
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		defer conn.Close()
		waits := db.Stats().WaitCount

		assert.Nil(t, srv.autoDesignStatusForResponse())
		assert.Nil(t, srv.autoDesignStatusForResponse())
		synctest.Wait()
		assert.Equal(t, waits+1, db.Stats().WaitCount, "both requests share one blocked scan")
		require.NoError(t, conn.Close())
		waitForAutoDesignRepoScan(t, srv)
		got := srv.autoDesignStatusForResponse()
		require.NotNil(t, got)
		assert.True(t, got.Enabled)
	})
}

func TestAutoDesignRepoScanShutdownWaitsForDatabase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, db, _ := newTestServer(t)
		db.SetMaxOpenConns(1)
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		defer conn.Close()
		waits := db.Stats().WaitCount

		srv.startAutoDesignRepoScan()
		synctest.Wait()
		require.Equal(t, waits+1, db.Stats().WaitCount)
		done := make(chan struct{})
		go func() {
			srv.stopAutoDesignRepoScan()
			close(done)
		}()
		synctest.Wait()
		var stopped bool
		select {
		case <-done:
			stopped = true
		default:
		}
		assert.False(t, stopped, "scan shutdown must wait for its database query")

		require.NoError(t, conn.Close())
		<-done
	})
}

func TestAutoDesignStatusAfterStopDoesNotStartRepoScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv, db, _ := newTestServer(t)
		require.NoError(t, srv.Stop())
		db.SetMaxOpenConns(1)
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		defer conn.Close()
		waits := db.Stats().WaitCount

		assert.Nil(t, srv.autoDesignStatusForResponse())
		synctest.Wait()
		assert.Equal(t, waits, db.Stats().WaitCount,
			"a stopped server must not start another database query")
	})
}

func TestAutoDesignStatusForResponse_WorktreeInheritedConfigSurfacesAfterTTL(t *testing.T) {
	db := testutil.OpenTestDB(t)
	repo := testutil.NewTestRepoWithCommit(t)
	repo.WriteFile(".gitignore", ".roborev.toml\n")
	worktree := filepath.Join(t.TempDir(), "worktree")
	repo.Run("worktree", "add", "--detach", worktree, "HEAD")
	_, err := db.GetOrCreateRepo(worktree)
	require.NoError(t, err)

	srv := NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { _ = srv.Close() })
	require.Nil(t, srv.autoDesignStatusForResponse())
	waitForAutoDesignRepoScan(t, srv)

	enableAutoDesignReviewForRepo(t, repo.Path())
	assert.Nil(t, srv.autoDesignStatusForResponse())
	srv.autoDesignScanAt = time.Now().Add(-autoDesignRepoScanTTL - time.Second)
	assert.Nil(t, srv.autoDesignStatusForResponse())
	waitForAutoDesignRepoScan(t, srv)
	got := srv.autoDesignStatusForResponse()
	require.NotNil(t, got)
	assert.True(t, got.Enabled)

	require.NoError(t, os.Remove(filepath.Join(repo.Path(), ".roborev.toml")))
	srv.autoDesignScanAt = time.Now().Add(-autoDesignRepoScanTTL - time.Second)
	srv.startAutoDesignRepoScan()
	waitForAutoDesignRepoScan(t, srv)
	assert.Nil(t, srv.autoDesignStatusForResponse())
}

func TestAutoDesignStatusForResponse_GlobalEnableBypassesCache(t *testing.T) {
	srv, _ := newAutoDesignTestServer(t)
	require.Nil(t, srv.autoDesignStatusForResponse())
	waitForAutoDesignRepoScan(t, srv)

	srv.configWatcher.Config().AutoDesignReview.Enabled = true
	got := srv.autoDesignStatusForResponse()
	require.NotNil(t, got)
	assert.True(t, got.Enabled)
}

func TestAutoDesignStatusForResponse_EnabledRepoSurfaces(t *testing.T) {
	for name, enable := range map[string]func(*testing.T, string){
		"review":      enableAutoDesignReviewForRepo,
		"post-commit": enableHookAutoDesignReviewForRepo,
	} {
		t.Run(name, func(t *testing.T) {
			resetAutoDesignMetrics()
			srv, repo := newAutoDesignTestServer(t)
			enable(t, repo.RootPath)

			srv.autoDesignStatusForResponse()
			waitForAutoDesignRepoScan(t, srv)
			got := srv.autoDesignStatusForResponse()
			require.NotNil(t, got)
			assert.True(t, got.Enabled)
		})
	}
}

func TestMaybeDispatchAutoDesign_InvalidConfig_NoRow(t *testing.T) {
	srv, repo := newAutoDesignTestServer(t)
	// Enable auto-design but poison the heuristics with an invalid glob.
	// An unvalidated typo previously silently inserted a skipped row with
	// reason "auto-design: heuristic error" — this confirms the new
	// validation path logs and no-ops instead.
	require.NoError(t, os.WriteFile(filepath.Join(repo.RootPath, ".roborev.toml"),
		[]byte("[auto_design_review]\nenabled = true\ntrigger_paths = [\"[\"]\n"), 0o644))

	commit, err := srv.db.GetOrCreateCommit(repo.ID, "deadbeef", "Author", "feat: x", time.Now())
	require.NoError(t, err)
	d := "+x\n+y\n+a\n+b\n+c\n+d\n+e\n+f\n+g\n+h\n+i\n+j\n"
	parent := &storage.ReviewJob{
		RepoID: repo.ID, CommitID: &commit.ID, GitRef: "deadbeef",
		JobType: storage.JobTypeReview, Status: storage.JobStatusQueued,
		EnqueuedAt: time.Now(), RepoPath: repo.RootPath,
		CommitSubject: "feat: x", DiffContent: &d,
	}

	require.NoError(t, srv.maybeDispatchAutoDesign(t.Context(), parent))

	for _, s := range []storage.JobStatus{storage.JobStatusQueued, storage.JobStatusSkipped} {
		jobs, err := srv.db.ListJobsByStatus(repo.ID, s)
		require.NoError(t, err)
		for _, j := range jobs {
			assert.NotEqual(t, "auto_design", j.Source,
				"invalid config must not create an auto_design row (status=%s, reason=%q)",
				s, j.SkipReason)
		}
	}
}

func TestAutoDesignLinkedWorktree(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("linked=%t", enabled), func(t *testing.T) {
			srv, db, _ := newTestServer(t)
			repo := testutil.InitTestRepo(t)
			sha := repo.CommitFile("migrations/001.sql", "create table t(id integer);", "add migration")
			linked := filepath.Join(t.TempDir(), "linked")
			repo.RunGit("worktree", "add", "-b", "feature", linked)
			repo.WriteFile(".roborev.toml", fmt.Sprintf("[auto_design_review]\nenabled = %t", !enabled))
			require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"), fmt.Appendf(nil, `design_agent = "test"
design_model = "linked-model"
[auto_design_review]
enabled = %t
trigger_paths = ["migrations/**"]
`, enabled), 0o644))

			job := enqueueViaHTTP(t, srv, EnqueueRequest{RepoPath: linked, GitRef: sha, Agent: "test", Source: "post_commit"})
			count := autoDesignRowsForSHA(t, db, job.RepoID, sha)
			if !enabled {
				assert.Zero(t, count)
				return
			}
			require.Equal(t, 1, count)
			var id int64
			require.NoError(t, db.QueryRowContext(t.Context(), "SELECT id FROM review_jobs WHERE source = 'auto_design'").Scan(&id))
			design, err := db.GetJobByID(id)
			require.NoError(t, err)
			assert.Equal(t, "test", design.Agent)
			assert.Equal(t, "linked-model", design.Model)
			path := design.WorktreePath
			assert.DirExists(t, path)
			assert.Equal(t, job.WorktreePath, path)
		})
	}
}

func TestAutoDesignLinkedWorktreeRemoved(t *testing.T) {
	srv, db, _ := newTestServer(t)
	repo := testutil.InitTestRepo(t)
	sha := repo.CommitFile("migrations/001.sql", "create table t(id integer);", "add migration")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.RunGit("worktree", "add", "--detach", linked)
	job := enqueueViaHTTP(t, srv, EnqueueRequest{RepoPath: linked, GitRef: sha, Agent: "test", Source: "post_commit"})
	require.NotEmpty(t, job.WorktreePath)
	repo.RunGit("worktree", "remove", linked)
	repo.WriteFile(".roborev.toml", `[auto_design_review]
enabled = true
trigger_paths = ["migrations/**"]
`)

	require.NoError(t, srv.maybeDispatchAutoDesign(t.Context(), &job))
	assert.Equal(t, 1, autoDesignRowsForSHA(t, db, job.RepoID, sha))
}

func TestAutoDesignLinkedWorktreeSkipped(t *testing.T) {
	srv, db, _ := newTestServer(t)
	repo := testutil.InitTestRepo(t)
	sha := repo.CommitFile("README.md", "docs", "update docs")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.RunGit("worktree", "add", "--detach", linked)
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"), []byte(`[auto_design_review]
enabled = true
skip_paths = ["README.md"]
`), 0o644))

	job := enqueueViaHTTP(t, srv, EnqueueRequest{RepoPath: linked, GitRef: sha, Agent: "test", Source: "post_commit"})
	skipped, err := db.ListJobsByStatus(job.RepoID, storage.JobStatusSkipped)
	require.NoError(t, err)
	require.Len(t, skipped, 1)
	design, err := db.GetJobByID(skipped[0].ID)
	require.NoError(t, err)
	require.NotEmpty(t, job.WorktreePath)
	assert.Equal(t, job.WorktreePath, design.WorktreePath)
}

func TestAutoDesignLinkedWorktreeBackup(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	linked := filepath.Join(t.TempDir(), "linked")
	repo.Run("worktree", "add", "--detach", linked)
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"), []byte(`design_backup_agent = "test"
design_backup_model = "linked-backup"
`), 0o644))
	pool := NewWorkerPool(nil, NewStaticConfig(config.DefaultConfig()), 1, NewBroadcaster(), nil, nil)
	job := &storage.ReviewJob{RepoPath: repo.Path(), WorktreePath: linked, Source: "auto_design", ReviewType: "design", Agent: "codex"}
	assert.Equal(t, "test", pool.resolveBackupAgent(job))
	assert.Equal(t, "linked-backup", pool.resolveBackupModel(job))
}
