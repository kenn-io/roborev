package daemon

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/testutil"
)

func TestScheduledAnalysis(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFiles(map[string]string{"a.go": "package a\n", "b.go": "package b\n"}, "add sources")
	registered, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	no := false
	interval := "1h"
	maxFiles := 1
	server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &no, Interval: &interval, MaxFiles: &maxFiles, Types: []string{"refactor"}}
	watcher := &analysisScheduler{server: server, lastRun: map[int64]time.Time{}}
	now := time.Now()
	watcher.poll(t.Context(), now)
	jobs, err := listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
	require.NoError(t, err)
	require.Empty(t, jobs)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), ".roborev.toml"), []byte("analyze_agent = 'test'\nanalyze_model = 'cheap'\n[schedule]\nenabled = true\n"), 0o644))
	watcher.poll(t.Context(), now)
	jobs, err = listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, []string{"a.go"}, jobs[0].AnalysisFiles)
	assert.Equal(t, repo.HeadSHA(), jobs[0].AnalysisCommitSHA)
	assert.Equal(t, storage.JobSourceScheduled, jobs[0].Source)
}

func TestScheduledAnalysisRespectsRepositoryState(t *testing.T) {
	for _, tc := range repositoryStateCases() {
		t.Run(tc.name, func(t *testing.T) {
			state := tc.state
			server, db, _ := newTestServer(t)
			repo := testutil.NewGitRepo(t)
			repo.CommitFile("a.go", "package a\n", "source")
			registered := registerStateTestRepo(t, db, repo, tc.remote)
			require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), ".roborev.toml"), []byte("analyze_agent = 'test'\n[schedule]\nenabled = true\ninterval = '1h'\ntypes = ['refactor']\n"), 0o644))
			watcher := &analysisScheduler{server: server, lastRun: map[int64]time.Time{}}
			require.NoError(t, db.SetRepoReviewState(t.Context(), repo.Path(), state))
			watcher.poll(t.Context(), time.Now())
			jobs, err := listing.ListJobs(db, "", "", 0, 0)
			require.NoError(t, err)
			if state == storage.RepoReviewsPaused {
				require.Len(t, jobs, 1)
				return
			}
			require.Empty(t, jobs)
			// A removed repository is skipped before scheduling, so no
			// refused work is queued for retry.
			retry, err := db.AnalysisScheduleRetry(t.Context(), registered.ID)
			require.NoError(t, err)
			require.Empty(t, retry)
			require.NoError(t, db.SetRepoReviewState(t.Context(), repo.Path(), ""))
			watcher.poll(t.Context(), time.Now())
			jobs, err = listing.ListJobs(db, "", "", 0, 0)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
		})
	}
}

func TestScheduledAnalysisDeletedRepo(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.go", "package a\n", "add source")
	registered, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	require.NoError(t, db.DeleteRepo(registered.ID, true))
	watcher := &analysisScheduler{server: server}
	_, err = watcher.enqueueType(t.Context(), *registered, "refactor", []string{"a.go"}, repo.HeadSHA(), map[string]string{"a.go": "package a\n"})
	require.Error(t, err)
	jobs, err := listing.ListJobs(db, "", "", 0, 0)
	require.NoError(t, err)
	assert.Empty(t, jobs)
	repos, err := db.ListRepos()
	require.NoError(t, err)
	assert.Empty(t, repos)
}

func TestScheduledAnalysisMovedRepo(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.go", "package a\n", "add source")
	registered, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	moved := filepath.Join(t.TempDir(), "moved")
	require.NoError(t, db.MoveRepo(registered.ID, moved, ""))
	watcher := &analysisScheduler{server: server}
	_, err = watcher.enqueueType(t.Context(), *registered, "refactor", []string{"a.go"}, repo.HeadSHA(), map[string]string{"a.go": "package a\n"})
	require.Error(t, err)
	jobs, err := listing.ListJobs(db, "", "", 0, 0)
	require.NoError(t, err)
	assert.Empty(t, jobs)
	repos, err := db.ListRepos()
	require.NoError(t, err)
	require.Len(t, repos, 1)
	assert.Equal(t, registered.ID, repos[0].ID)
	assert.Equal(t, filepath.ToSlash(moved), repos[0].RootPath)
}

func TestScheduledAnalysisInvalidRepoDoesNotBlockOtherRepos(t *testing.T) {
	server, db, _ := newTestServer(t)
	bad, good := testutil.NewGitRepo(t), testutil.NewGitRepo(t)
	bad.CommitFile("a.go", "package a\n", "add source")
	good.CommitFile("b.go", "package b\n", "add source")
	_, err := db.GetOrCreateRepo(bad.Path())
	require.NoError(t, err)
	registered, err := db.GetOrCreateRepo(good.Path())
	require.NoError(t, err)
	yes := true
	interval := "1h"
	budget := 2
	server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
	require.NoError(t, os.WriteFile(filepath.Join(bad.Path(), ".roborev.toml"), []byte("[schedule]\nenabled = true\ninterval = 'invalid'\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(good.Path(), ".roborev.toml"), []byte("[schedule]\nenabled = true\n[analyze.refactor]\nagent = 'test'\n"), 0o644))
	watcher := &analysisScheduler{server: server, lastRun: map[int64]time.Time{}}
	watcher.poll(t.Context(), time.Now())
	jobs, err := listing.ListJobs(db, "", "", 0, 0)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, registered.ID, jobs[0].RepoID)
}

func TestScheduledAnalysisShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		repo.CommitFile("a.go", "package a\n", "add file")
		_, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		yes, interval, budget := true, "1s", 1
		server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
		require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), ".roborev.toml"), []byte("[schedule]\nenabled = true\n[analyze.refactor]\nagent = 'test'\n"), 0o644))
		server.startAnalysisScheduler(t.Context())
		require.Eventually(t, func() bool { jobs, err := listing.ListJobs(db, "", "", 0, 0); return err == nil && len(jobs) == 1 }, jobtest.WorkerStartTimeout, 10*time.Millisecond)
		server.stopAnalysisScheduler()
		server.scheduleMu.Lock()
		assert.Nil(t, server.scheduleCancel)
		assert.Nil(t, server.scheduleDone)
		server.scheduleMu.Unlock()
	})
}

func TestScheduledAnalysisTrackedFilesAndDirectories(t *testing.T) {
	t.Run("paths and directories", func(t *testing.T) {
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		repo.CommitFiles(map[string]string{"Dockerfile": "FROM scratch\n", "Makefile": "all:\n", "root.go": "package root\n", "internal/a.go": "package a\n", "internal/data.bin": "binary\xffbytes"}, "add files")
		registered, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		yes, interval, budget := true, "1h", 10
		server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
		require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), ".roborev.toml"), []byte("[schedule]\nenabled = true\n[analyze.refactor]\nagent = 'test'\n"), 0o644))
		watcher := &analysisScheduler{server: server, lastRun: map[int64]time.Time{}}
		watcher.poll(t.Context(), time.Now())
		jobs, err := listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.Equal(t, []string{"internal/a.go", "root.go"}, jobs[0].AnalysisFiles)
		assert.Contains(t, jobs[0].Prompt, "package a")
		jobtest.SetJobStatus(t, db, jobs[0].ID, storage.JobStatusDone)
		server.configWatcher.Config().Schedule.Paths = []string{"internal/"}
		repo.CommitFiles(map[string]string{"internal/a.go": "package changed\n", "root.go": "package changedroot\n"}, "change files")
		watcher.poll(t.Context(), time.Now().Add(time.Hour))
		jobs, err = listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.Equal(t, []string{"internal/a.go"}, jobs[0].AnalysisFiles)
	})
	t.Run("AnalysisOldestBaselineFirst", func(t *testing.T) {
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		base := repo.CommitFiles(map[string]string{"a.go": "package a\n", "b.go": "package b\n", "c.go": "package c\n"}, "add sources")
		registered, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		for _, file := range []string{"a.go", "b.go"} {
			job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "refactor", Agent: "test", Prompt: "old", AnalysisType: "refactor", AnalysisFiles: []string{file}, AnalysisCommitSHA: base})
			require.NoError(t, err)
			jobtest.SetJobStatus(t, db, job.ID, storage.JobStatusDone)
			date := "2026-01-02 00:00:00"
			if file == "b.go" {
				date = "2026-01-01 00:00:00"
			}
			_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET enqueued_at = ? WHERE id = ?", date, job.ID)
			require.NoError(t, err)
		}
		repo.CommitFiles(map[string]string{"a.go": "package changedA\n", "b.go": "package changedB\n"}, "change sources")
		yes := true
		interval := "1h"
		budget := 2
		server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
		require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), ".roborev.toml"), []byte("[schedule]\nenabled = true\n[analyze.refactor]\nagent = 'test'\n"), 0o644))
		watcher := &analysisScheduler{server: server, lastRun: map[int64]time.Time{}}
		watcher.poll(t.Context(), time.Now())
		jobs, err := listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.Equal(t, []string{"b.go", "c.go"}, jobs[0].AnalysisFiles)
	})
	t.Run("AnalysisBundlesTypesAndMissingBaseline", func(t *testing.T) {
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		head := repo.CommitFiles(map[string]string{"a.go": "original\n", "normal.go": "package normal\n"}, "add files")
		registered, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), ".roborev.toml"), []byte("analyze_agent = 'test'\n[schedule]\nenabled = true\ninterval = '1h'\nmax_files = 10\ntypes = ['refactor', 'complexity']\n"), 0o644))
		watcher := &analysisScheduler{server: server, lastRun: map[int64]time.Time{}}
		now := time.Now()
		watcher.poll(t.Context(), now)
		jobs, err := listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		for _, job := range jobs {
			assert.Equal(t, []string{"a.go", "normal.go"}, job.AnalysisFiles)
			assert.Equal(t, head, job.AnalysisCommitSHA)
			jobtest.SetJobStatus(t, db, job.ID, storage.JobStatusDone)
		}
		repo.CommitFile("a.go", "changed\n", "change a")
		watcher.poll(t.Context(), now.Add(time.Hour))
		jobs, err = listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		for _, job := range jobs {
			assert.Equal(t, []string{"a.go"}, job.AnalysisFiles)
			jobtest.SetJobStatus(t, db, job.ID, storage.JobStatusDone)
		}
		_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET analysis_commit_sha = ? WHERE repo_id = ?`, "0000000000000000000000000000000000000001", registered.ID)
		require.NoError(t, err)
		watcher.poll(t.Context(), now.Add(2*time.Hour))
		jobs, err = listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		for _, job := range jobs {
			assert.Equal(t, []string{"a.go", "normal.go"}, job.AnalysisFiles)
		}
	})
	t.Run("AnalysisIncludesDeletedTrackedFile", func(t *testing.T) {
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		repo.CommitFiles(map[string]string{"a.go": "package committedA\n", "b.go": "package committedB\n"}, "add sources")
		registered, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		require.NoError(t, os.Remove(filepath.Join(repo.Path(), "a.go")))
		repo.WriteFile("b.go", "dirty edit\n")
		yes, interval, budget := true, "1h", 2
		server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
		server.configWatcher.Config().AnalyzeAgent = "test"
		watcher := &analysisScheduler{server: server, lastRun: map[int64]time.Time{}}
		watcher.poll(t.Context(), time.Now())
		jobs, err := listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.Equal(t, []string{"a.go", "b.go"}, jobs[0].AnalysisFiles)
		assert.Contains(t, jobs[0].Prompt, "package committedA")
		assert.Contains(t, jobs[0].Prompt, "package committedB")
		assert.NotContains(t, jobs[0].Prompt, "dirty edit")
	})
}

// memoryCommit is a commit of small text files, for tests about when the
// scheduler runs. A file's name is its object ID.
type memoryCommit struct {
	sha   string
	files map[string]string
}

func (c memoryCommit) SHA() string { return c.sha }

func (c memoryCommit) List(context.Context) ([]git.TreeBlob, error) {
	var tree []git.TreeBlob
	for _, name := range slices.Sorted(maps.Keys(c.files)) {
		tree = append(tree, git.TreeBlob{Path: name, OID: name})
	}
	return tree, nil
}

func (c memoryCommit) Check(context.Context, []string, int) (missing, large map[string]bool, err error) {
	return nil, nil, nil
}

func (c memoryCommit) Binary(context.Context, []string) (map[string]bool, error) { return nil, nil }

func (c memoryCommit) Contents(context.Context) (blobContents, error) { return c, nil }

func (c memoryCommit) Read(oid string) ([]byte, error) { return []byte(c.files[oid]), nil }

func (c memoryCommit) Close() error { return nil }

func TestScheduledAnalysisRetryAfterIntervalChange(t *testing.T) {
	setup := func(t *testing.T, files ...map[string]string) (*Server, *storage.DB, *testutil.TestRepo, *storage.Repo, *analysisScheduler) {
		t.Helper()
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		sources := map[string]string{"a.go": "package a\n", "b.go": "package b\n"}
		if len(files) > 0 {
			sources = files[0]
		}
		commit := memoryCommit{files: sources}
		commit.sha = repo.CommitFiles(sources, "add sources")
		registered, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		return server, db, repo, registered, &analysisScheduler{
			server: server, lastRun: map[int64]time.Time{},
			openCommit: func(context.Context, string) (scheduledCommit, error) {
				return commit, nil
			},
		}
	}
	t.Run("failed job waits for interval", func(t *testing.T) {
		server, db, _, registered, watcher := setup(t, map[string]string{"a.go": "package a\n"})
		yes, interval, budget := true, "1h", 10
		server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
		server.configWatcher.Config().AnalyzeAgent = "test"
		now := time.Now()
		watcher.poll(t.Context(), now)
		jobs, err := listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		jobtest.SetJobStatus(t, db, jobs[0].ID, storage.JobStatusFailed)
		watcher = &analysisScheduler{server: server, lastRun: map[int64]time.Time{}, openCommit: watcher.openCommit}
		for _, elapsed := range []time.Duration{30 * time.Second, time.Minute, 5 * time.Minute} {
			watcher.poll(t.Context(), now.Add(elapsed))
			jobs, err = listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
			require.NoError(t, err)
			require.Len(t, jobs, 1)
		}
		watcher.poll(t.Context(), now.Add(time.Hour))
		jobs, err = listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		assert.Equal(t, storage.JobStatusQueued, jobs[0].Status)
	})
	t.Run("interval change", func(t *testing.T) {
		server, db, repo, registered, watcher := setup(t)
		var err error
		yes := true
		interval := "1h"
		budget := 2
		server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
		require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), ".roborev.toml"), []byte("[schedule]\nenabled = true\n[analyze.refactor]\nagent = 'test'\n"), 0o644))
		pending, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "refactor", Agent: "test", Prompt: "pending", AnalysisType: "refactor", AnalysisFiles: []string{"b.go"}, AnalysisCommitSHA: repo.HeadSHA()})
		require.NoError(t, err)
		now := time.Now()
		watcher.poll(t.Context(), now)
		jobs, err := listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		assert.Equal(t, []string{"a.go"}, jobs[0].AnalysisFiles)
		jobtest.SetJobStatus(t, db, pending.ID, storage.JobStatusFailed)
		interval = "2h"
		watcher.poll(t.Context(), now.Add(time.Hour))
		jobs, err = listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		interval = "30m"
		watcher.poll(t.Context(), now.Add(time.Hour))
		jobs, err = listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 3)
		assert.Equal(t, []string{"b.go"}, jobs[0].AnalysisFiles)
	})
	t.Run("partial enqueue retries or clears after schedule change", func(t *testing.T) {
		for _, change := range []string{"unchanged", "disabled", "removed type"} {
			t.Run(change, func(t *testing.T) {
				server, db, _, registered, watcher := setup(t)
				yes, interval, budget := true, "1h", 10
				cfg := server.configWatcher.Config()
				cfg.Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor", "complexity"}}
				cfg.AnalyzeAgent = "test"
				_, err := db.ExecContext(t.Context(), `CREATE TRIGGER fail_complexity BEFORE INSERT ON review_jobs WHEN NEW.analysis_type = 'complexity' BEGIN SELECT RAISE(FAIL, 'temporary'); END`)
				require.NoError(t, err)
				now := time.Now()
				watcher.poll(t.Context(), now)
				jobs, err := listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
				require.NoError(t, err)
				require.Len(t, jobs, 1)
				jobtest.SetJobStatus(t, db, jobs[0].ID, storage.JobStatusDone)
				_, err = db.ExecContext(t.Context(), `DROP TRIGGER fail_complexity`)
				require.NoError(t, err)
				switch change {
				case "unchanged":
					watcher = &analysisScheduler{server: server, lastRun: map[int64]time.Time{}, openCommit: watcher.openCommit}
				case "disabled":
					yes = false
				case "removed type":
					cfg.Schedule.Types = []string{"refactor"}
				}
				watcher.poll(t.Context(), now.Add(30*time.Second))
				if change == "unchanged" {
					jobs, err = listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
					require.NoError(t, err)
					require.Len(t, jobs, 2)
					assert.Equal(t, "complexity", jobs[0].AnalysisType)
					assert.Equal(t, "refactor", jobs[1].AnalysisType)
					assert.Equal(t, []string{"a.go", "b.go"}, jobs[0].AnalysisFiles)
					assert.Equal(t, []string{"a.go", "b.go"}, jobs[1].AnalysisFiles)
					return
				}
				retry, err := db.AnalysisScheduleRetry(t.Context(), registered.ID)
				require.NoError(t, err)
				assert.Empty(t, retry)
				yes = true
				cfg.Schedule.Types = []string{"refactor", "complexity"}
				watcher.poll(t.Context(), now.Add(time.Minute))
				jobs, err = listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
				require.NoError(t, err)
				assert.Len(t, jobs, 1)
			})
		}
	})
	t.Run("AnalysisTypeFailureDoesNotBlockOtherType", func(t *testing.T) {
		server, db, _, registered, watcher := setup(t)
		var err error
		yes, interval, budget := true, "1h", 1
		server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor", "complexity"}}
		server.configWatcher.Config().AnalyzeAgent = "no-such-agent"
		server.configWatcher.Config().Analyze = map[string]config.AnalyzeConfig{"complexity": {Agent: "test"}}
		now := time.Now()
		watcher.poll(t.Context(), now)
		jobs, err := listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.Equal(t, "complexity", jobs[0].AnalysisType)
		assert.Equal(t, []string{"a.go"}, jobs[0].AnalysisFiles)
		jobtest.SetJobStatus(t, db, jobs[0].ID, storage.JobStatusDone)
		watcher.poll(t.Context(), now.Add(time.Hour))
		jobs, err = listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.Equal(t, []string{"b.go"}, jobs[0].AnalysisFiles)
	})
	t.Run("AnalysisFailedTypeDoesNotStarveOtherFiles", func(t *testing.T) {
		server, db, _, registered, watcher := setup(t)
		var err error
		yes, interval, budget := true, "1h", 1
		server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor", "complexity"}}
		server.configWatcher.Config().AnalyzeAgent = "test"
		now := time.Now()
		watcher.poll(t.Context(), now)
		jobs, err := listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		for _, job := range jobs {
			require.Equal(t, []string{"a.go"}, job.AnalysisFiles)
			status := storage.JobStatusDone
			if job.AnalysisType == "refactor" {
				status = storage.JobStatusFailed
			}
			jobtest.SetJobStatus(t, db, job.ID, status)
		}
		watcher.poll(t.Context(), now.Add(time.Hour))
		jobs, err = listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		assert.Equal(t, []string{"b.go"}, jobs[0].AnalysisFiles)
		assert.Equal(t, []string{"b.go"}, jobs[1].AnalysisFiles)
		for _, job := range jobs {
			jobtest.SetJobStatus(t, db, job.ID, storage.JobStatusDone)
		}
		watcher.poll(t.Context(), now.Add(2*time.Hour))
		jobs, err = listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.Equal(t, []string{"a.go"}, jobs[0].AnalysisFiles)
	})
	t.Run("failed attempts rotate behind unattempted files", func(t *testing.T) {
		server, db, _, registered, watcher := setup(t, map[string]string{"a.go": "package a\n", "b.go": "package b\n", "c.go": "package c\n"})
		yes, interval, budget := true, "1h", 1
		server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
		server.configWatcher.Config().AnalyzeAgent = "test"
		now := time.Now()
		watcher.poll(t.Context(), now)
		watcher.poll(t.Context(), now.Add(time.Hour))
		jobs, err := listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		for _, job := range jobs {
			jobtest.SetJobStatus(t, db, job.ID, storage.JobStatusFailed)
		}
		watcher.poll(t.Context(), now.Add(2*time.Hour))
		jobs, err = listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.Equal(t, []string{"c.go"}, jobs[0].AnalysisFiles)
		watcher.poll(t.Context(), now.Add(3*time.Hour))
		jobs, err = listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 2)
		assert.Equal(t, []string{"a.go"}, jobs[0].AnalysisFiles)
		watcher.poll(t.Context(), now.Add(4*time.Hour))
		jobs, err = listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
		require.NoError(t, err)
		require.Len(t, jobs, 3)
		assert.Equal(t, []string{"b.go"}, jobs[0].AnalysisFiles)
	})
	t.Run("pending manual analysis retains failed retry", func(t *testing.T) {
		for _, rerun := range []bool{false, true} {
			t.Run(fmt.Sprintf("rerun=%t", rerun), func(t *testing.T) {
				server, db, repo, registered, watcher := setup(t, map[string]string{"a.go": "package a\n"})
				yes, interval, budget := true, "1h", 1
				server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
				server.configWatcher.Config().AnalyzeAgent = "test"
				now := time.Now()
				watcher.poll(t.Context(), now)
				jobs, err := listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
				require.NoError(t, err)
				require.Len(t, jobs, 1)
				jobtest.SetJobStatus(t, db, jobs[0].ID, storage.JobStatusFailed)
				manual, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "refactor", Agent: "test", Prompt: "manual", AnalysisType: "refactor", AnalysisFiles: []string{"a.go"}, AnalysisCommitSHA: repo.HeadSHA()})
				require.NoError(t, err)
				watcher.poll(t.Context(), now.Add(time.Hour))
				if rerun {
					rerunOut, err := server.humaRerunJob(t.Context(), &daemonapi.RerunJobInput{Body: daemonapi.RerunJobRequest{JobID: jobs[0].ID}})
					require.NoError(t, err)
					jobtest.SetJobStatus(t, db, rerunOut.Body.JobID, storage.JobStatusFailed)
					watcher = &analysisScheduler{server: server, lastRun: map[int64]time.Time{}, openCommit: watcher.openCommit}
				}
				jobtest.SetJobStatus(t, db, manual.ID, storage.JobStatusFailed)
				watcher.poll(t.Context(), now.Add(time.Hour+30*time.Second))
				jobs, err = listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
				require.NoError(t, err)
				if rerun {
					assert.Empty(t, jobs)
				} else {
					require.Len(t, jobs, 1)
					assert.Equal(t, []string{"a.go"}, jobs[0].AnalysisFiles)
				}
			})
		}
	})
	t.Run("scheduled rerun retry follows schedule", func(t *testing.T) {
		for _, change := range []string{"enabled", "disabled", "removed type"} {
			t.Run(change, func(t *testing.T) {
				server, db, _, registered, watcher := setup(t, map[string]string{"a.go": "package a\n"})
				yes, interval, budget := true, "1h", 1
				cfg := server.configWatcher.Config()
				cfg.Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
				cfg.AnalyzeAgent = "test"
				now := time.Now()
				watcher.poll(t.Context(), now)
				jobs, err := listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
				require.NoError(t, err)
				require.Len(t, jobs, 1)
				jobtest.SetJobStatus(t, db, jobs[0].ID, storage.JobStatusDone)
				watcher.poll(t.Context(), now.Add(30*time.Second))
				switch change {
				case "disabled":
					yes = false
				case "removed type":
					cfg.Schedule.Types = []string{"complexity"}
				}
				rerunOut, err := server.humaRerunJob(t.Context(), &daemonapi.RerunJobInput{Body: daemonapi.RerunJobRequest{JobID: jobs[0].ID}})
				require.NoError(t, err)
				retry, err := db.AnalysisScheduleRetry(t.Context(), registered.ID)
				require.NoError(t, err)
				if change == "enabled" {
					assert.Equal(t, []storage.AnalysisScheduleEntry{{Type: "refactor", Files: []string{"a.go"}, Job: rerunOut.Body.JobID}}, retry)
				} else {
					assert.Empty(t, retry)
				}
			})
		}
	})
	t.Run("skipped file becomes eligible", func(t *testing.T) {
		for _, scenario := range []string{"oversized", "binary content"} {
			t.Run(scenario, func(t *testing.T) {
				initial := strings.Repeat("a", 101)
				if scenario == "binary content" {
					initial = "\x00binary"
				}
				server, db, repo, registered, watcher := setup(t, map[string]string{"a.go": initial})
				watcher.openCommit = nil // Git decides what is oversized or binary
				yes, interval, budget := true, "1h", 1
				cfg := server.configWatcher.Config()
				cfg.Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
				cfg.AnalyzeAgent = "test"
				cfg.DefaultMaxPromptSize = 100
				now := time.Now()
				watcher.poll(t.Context(), now)
				jobs, err := listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
				require.NoError(t, err)
				require.Empty(t, jobs)
				repo.CommitFile("a.go", "package changed\n", "restore source")
				watcher.poll(t.Context(), now.Add(30*time.Second))
				jobs, err = listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
				require.NoError(t, err)
				require.Len(t, jobs, 1)
				assert.Equal(t, []string{"a.go"}, jobs[0].AnalysisFiles)
			})
		}
	})
}

func TestScheduledCancellationMatchesReviewDemand(t *testing.T) {
	t.Run("review demand", func(t *testing.T) {
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		registered, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		for i := range 3 {
			job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "analysis", Agent: "test", Prompt: "analysis", Source: storage.JobSourceScheduled})
			require.NoError(t, err)
			claimed, err := db.ClaimJob(fmt.Sprintf("worker-%d", i))
			require.NoError(t, err)
			require.Equal(t, job.ID, claimed.ID)
			server.workerPool.WorkerJobs[fmt.Sprintf("worker-%d", i)] = job.ID
		}
		server.workerPool.SetMaxWorkers(3)
		_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "HEAD", Agent: "test", JobType: storage.JobTypeReview, Source: storage.JobSourceCI})
		require.NoError(t, err)
		for range 5 {
			server.workerPool.Wake()
		}
		canceled, err := listing.ListJobs(db, "canceled", "", 0, 0)
		require.NoError(t, err)
		assert.Len(t, canceled, 1)
		_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "HEAD", Agent: "test", JobType: storage.JobTypeReview})
		require.NoError(t, err)
		server.workerPool.Wake()
		canceled, err = listing.ListJobs(db, "canceled", "", 0, 0)
		require.NoError(t, err)
		assert.Len(t, canceled, 2)
	})
	t.Run("WakeDoesNotCancelAnotherWorkersClaim", func(t *testing.T) {
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		registered, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "analysis", Agent: "test", Prompt: "analysis", Source: storage.JobSourceScheduled})
		require.NoError(t, err)
		_, err = db.ClaimJob("worker-1")
		require.NoError(t, err)
		_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "HEAD", Agent: "test", JobType: storage.JobTypeReview})
		require.NoError(t, err)
		server.workerPool.SetMaxWorkers(2)
		server.workerPool.RunningJobsMu.Lock()
		server.workerPool.WorkerJobs["worker-1"] = job.ID
		server.workerPool.WorkerJobs["worker-0"] = workerpool.WorkerClaimingJobID
		server.workerPool.RunningJobsMu.Unlock()
		server.workerPool.Wake()
		current, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusRunning, current.Status)
	})
	t.Run("YieldIgnoresRetiringWorker", func(t *testing.T) {
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		registered, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		busy, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "task", Agent: "test", Prompt: "task", JobType: storage.JobTypeTask})
		require.NoError(t, err)
		_, err = db.ClaimJob("worker-0")
		require.NoError(t, err)
		scheduled, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "analysis", Agent: "test", Prompt: "analysis", Source: storage.JobSourceScheduled})
		require.NoError(t, err)
		_, err = db.ClaimJob("worker-1")
		require.NoError(t, err)
		server.workerPool.SetMaxWorkers(2)
		server.workerPool.RunningJobsMu.Lock()
		server.workerPool.WorkerJobs["worker-0"] = busy.ID
		server.workerPool.WorkerJobs["worker-1"] = scheduled.ID
		server.workerPool.RunningJobsMu.Unlock()
		_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "HEAD", Agent: "test", JobType: storage.JobTypeReview})
		require.NoError(t, err)
		server.workerPool.SetMaxWorkers(1)
		job, err := db.GetJobByID(scheduled.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusRunning, job.Status)
	})
}

func TestScheduledAnalysisYieldsWorkerToReview(t *testing.T) {
	t.Run("PreemptionInterruptsScheduledAgent", func(t *testing.T) {
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		repo.CommitFile("a.go", "package a\n", "add file")
		registered, err := db.GetOrCreateRepo(repo.Path())
		require.NoError(t, err)
		started := make(chan struct{})
		foreground := make(chan struct{}, 1)
		interrupted := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "scheduled-order-check", ReviewFn: func(ctx context.Context, _, _, prompt string, _ io.Writer) (string, error) {
			if strings.Contains(prompt, "## Analysis Request") {
				close(started)
				<-ctx.Done()
				close(interrupted)
				return "", ctx.Err()
			}
			foreground <- struct{}{}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-release:
				return "done", nil
			}
		}})
		server.workerPool.SetMaxWorkers(1)
		scheduled, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "refactor", Agent: "scheduled-order-check", Prompt: "## Analysis Request", Source: storage.JobSourceScheduled})
		require.NoError(t, err)
		server.workerPool.Start()
		testutil.ReceiveWithTimeout(t, started, jobtest.WorkerStartTimeout)
		review, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: repo.HeadSHA(), Agent: "scheduled-order-check", JobType: storage.JobTypeReview})
		require.NoError(t, err)
		server.workerPool.Wake()
		testutil.ReceiveWithTimeout(t, interrupted, jobtest.WorkerStartTimeout)
		testutil.ReceiveWithTimeout(t, foreground, jobtest.WorkerStartTimeout)
		currentAnalysis, err := db.GetJobByID(scheduled.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusCanceled, currentAnalysis.Status)
		currentReview, err := db.GetJobByID(review.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusRunning, currentReview.Status)
	})
	t.Run("YieldAfterReviewRetryDelay", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server, db, _ := newTestServer(t)
			repo := testutil.NewGitRepo(t)
			repo.CommitFile("a.go", "package a\n", "add file")
			registered, err := db.GetOrCreateRepo(repo.Path())
			require.NoError(t, err)
			started := make(chan struct{})
			interrupted := make(chan struct{})
			reviewStarted := make(chan struct{})
			releaseReview := make(chan struct{})
			t.Cleanup(func() { close(releaseReview) })
			agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "delayed-review-start", ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
				close(reviewStarted)
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-releaseReview:
					return "done", nil
				}
			}})
			agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "scheduled-retry-yield", ReviewFn: func(ctx context.Context, _, _, _ string, _ io.Writer) (string, error) {
				close(started)
				<-ctx.Done()
				close(interrupted)
				return "", ctx.Err()
			}})
			_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: "refactor", Agent: "scheduled-retry-yield", Prompt: "analysis", Source: storage.JobSourceScheduled})
			require.NoError(t, err)
			server.workerPool.SetMaxWorkers(1)
			server.workerPool.Start()
			testutil.ReceiveWithTimeout(t, started, jobtest.WorkerStartTimeout)
			review, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: registered.ID, GitRef: repo.HeadSHA(), Agent: "delayed-review-start", JobType: storage.JobTypeReview})
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET retry_not_before = ? WHERE id = ?`, time.Now().Add(500*time.Millisecond).UTC().Format("2006-01-02T15:04:05.000000000Z"), review.ID)
			require.NoError(t, err)
			server.workerPool.Wake()
			testutil.ReceiveWithTimeout(t, interrupted, jobtest.WorkerStartTimeout)
			testutil.ReceiveWithTimeout(t, reviewStarted, jobtest.WorkerStartTimeout)
			current, err := db.GetJobByID(review.ID)
			require.NoError(t, err)
			assert.Equal(t, storage.JobStatusRunning, current.Status)
		})
	})
}

func TestScheduledAnalysisRestartRespectsInterval(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFiles(map[string]string{"a.go": "package a\n", "b.go": "package b\n"}, "add files")
	registered, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	yes, interval, budget := true, "1h", 1
	server.configWatcher.Config().Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path(), ".roborev.toml"), []byte("[analyze.refactor]\nagent = 'test'\n"), 0o644))

	now := time.Now().Add(time.Second)
	watcher := &analysisScheduler{server: server, lastRun: map[int64]time.Time{}}
	watcher.poll(t.Context(), now)
	jobs, err := listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, []string{"a.go"}, jobs[0].AnalysisFiles)

	restarted := &analysisScheduler{server: server, lastRun: map[int64]time.Time{}}
	restarted.poll(t.Context(), now.Add(5*time.Minute))
	jobs, err = listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	restarted.poll(t.Context(), now.Add(time.Hour))
	jobs, err = listing.ListJobs(db, "", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	assert.Equal(t, []string{"b.go"}, jobs[0].AnalysisFiles)
}

func TestScheduledAnalysisUsesBackupAgent(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.go", "package a\n", "add source")
	registered, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	cfg := server.configWatcher.Config()
	yes, interval, budget := true, "1h", 1
	cfg.Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, MaxFiles: &budget, Types: []string{"refactor"}}
	cfg.AnalyzeAgent = "codex"
	cfg.CodexCmd = "missing-codex-command"
	cfg.ReviewBackupAgent = "test"
	watcher := &analysisScheduler{server: server, lastRun: map[int64]time.Time{}}
	watcher.poll(t.Context(), time.Now())
	jobs, err := listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, "test", jobs[0].Agent)
}

func TestScheduledAnalysisPromptBudget(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	files := map[string]string{
		".gitattributes": "marked.go binary\n", "marked.go": "ordinary text\n",
		"a.go": strings.Repeat("a", 3500), "a.js": "const a = '\x01';\n", "latin.go": "// caf\xe9\npackage latin\n",
		"large.go": strings.Repeat("x", 3501), "pdf.go": "%PDF-1.4\n", "invalid.go": "\xff", "mixed.go": "\x01\xffx", "nullbyte.go": "a\x00b", "z.go": "package z\n",
	}
	// More binary files than the default file limit: none may use a place in it.
	for i := range config.DefaultScheduleMaxFiles + 5 {
		files[fmt.Sprintf("binary/%04d.go", i)] = "\x00binary"
	}
	repo.CommitFiles(files, "add files")
	registered, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	cfg := server.configWatcher.Config()
	yes, interval := true, "1h"
	cfg.Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, Types: []string{"refactor"}}
	cfg.AnalyzeAgent = "test"
	cfg.DefaultMaxPromptSize = 3500
	watcher := &analysisScheduler{server: server, lastRun: map[int64]time.Time{}}
	watcher.poll(t.Context(), time.Now())
	jobs, err := listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, []string{"a.go", "a.js", "latin.go", "z.go"}, jobs[0].AnalysisFiles)
	assert.Contains(t, jobs[0].Prompt, strings.Repeat("a", 3500))
}

func TestScheduledAnalysisPartialClone(t *testing.T) {
	server, db, _ := newTestServer(t)
	source := testutil.NewGitRepo(t)
	source.CommitFiles(map[string]string{"a.go": "package a\n", "b.go": "package b\n", "excluded.go": "package excluded\n", "nested/.gitattributes": "a.go binary\n", "nested/a.go": "package nested\n"}, "add files")
	clone := partialClone(t, source)
	excluded := strings.TrimSpace(source.Run("rev-parse", "HEAD:excluded.go"))
	attribute := strings.TrimSpace(source.Run("rev-parse", "HEAD:nested/.gitattributes"))
	for _, name := range []string{"a.go", "b.go", "nested/a.go"} {
		runGit(t, clone, "show", "HEAD:"+name)
	}
	before := runGit(t, clone, "rev-list", "--objects", "--missing=print", "HEAD")
	require.Contains(t, before, "?"+excluded)
	require.Contains(t, before, "?"+attribute)
	registered, err := db.GetOrCreateRepo(clone)
	require.NoError(t, err)
	cfg := server.configWatcher.Config()
	yes, interval := true, "1h"
	cfg.Schedule = config.ScheduleConfig{Enabled: &yes, Interval: &interval, Types: []string{"refactor"}}
	cfg.AnalyzeAgent = "test"
	watcher := &analysisScheduler{server: server, lastRun: map[int64]time.Time{}}
	now := time.Now()
	watcher.poll(t.Context(), now)
	jobs, err := listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, []string{"a.go", "b.go"}, jobs[0].AnalysisFiles)
	after := runGit(t, clone, "rev-list", "--objects", "--missing=print", "HEAD")
	assert.Contains(t, after, "?"+excluded)
	assert.Contains(t, after, "?"+attribute)
	jobtest.SetJobStatus(t, db, jobs[0].ID, storage.JobStatusDone)
	runGit(t, clone, "show", "HEAD:excluded.go")
	runGit(t, clone, "show", "HEAD:nested/.gitattributes")
	watcher.poll(t.Context(), now.Add(30*time.Second))
	jobs, err = listing.ListJobs(db, "queued", "", 0, 0, storage.WithRepoIDs([]int64{registered.ID}))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, []string{"excluded.go"}, jobs[0].AnalysisFiles)
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	return string(out)
}

// partialClone clones source without blobs so tests control which are available.
func partialClone(t *testing.T, source *testutil.TestRepo) string {
	t.Helper()
	source.Run("config", "uploadpack.allowFilter", "true")
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	clone := filepath.Join(dir, "clone")
	runGit(t, t.TempDir(), "clone", "--no-checkout", "--filter=blob:none", "file://"+source.Path(), clone)
	return clone
}

type repositoryStateCase struct {
	name   string
	state  string
	remote bool
}

func repositoryStateCases() []repositoryStateCase {
	var cases []repositoryStateCase
	for _, state := range []string{storage.RepoReviewsRemoved, storage.RepoReviewsPaused} {
		cases = append(cases,
			repositoryStateCase{name: state, state: state},
			repositoryStateCase{name: state + "/remote", state: state, remote: true})
	}
	return cases
}

// registerStateTestRepo registers repo; with a remote its review state is
// stored under the remote origin instead of the checkout path.
func registerStateTestRepo(t *testing.T, db *storage.DB, repo *testutil.TestRepo, remote bool) storage.Repo {
	t.Helper()
	if remote {
		repo.AddRemote("origin", "https://example.com/team/app.git")
	}
	identity, source := config.ResolveRepoIdentitySource(repo.Path(), nil)
	registered, err := db.GetOrCreateRepo(repo.Path(), identity, source)
	require.NoError(t, err)
	if remote {
		require.NotEqual(t, registered.RootPath, registered.ReviewOrigin())
	}
	return *registered
}
