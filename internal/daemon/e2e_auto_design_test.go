package daemon

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// autoDesignE2E wraps a real git repo, a DB, and a Server for
// end-to-end testing of the auto-design path. Mirrors what a user
// would do in a throwaway repo (git init, enable auto-design in
// .roborev.toml, commit, enqueue).
type autoDesignE2E struct {
	t    *testing.T
	repo *testutil.TestRepo
	db   *storage.DB
	srv  *Server
	row  *storage.Repo // the registered repo row
}

func newAutoDesignE2E(t *testing.T) *autoDesignE2E {
	t.Helper()
	resetAutoDesignMetrics()
	t.Cleanup(resetAutoDesignMetrics)

	// A real git repo on disk, with an initial commit so later commits
	// resolve against a non-empty base.
	repo := testutil.NewTestRepoWithCommit(t)

	// Per-repo .roborev.toml — this is how a user opts in per the user
	// docs. Pin agent="test" so the primary review doesn't try to spin
	// up a real CLI. Commit it separately so subsequent `git add .`
	// doesn't sweep it into the tests' commits (which would poison
	// path-based heuristics).
	repo.CommitFile(".roborev.toml", `agent = "test"

[auto_design_review]
enabled = true
`, "chore: enable auto design review")

	db, _ := testutil.OpenTestDBWithDir(t)
	// Match the root Git reports to HTTP enqueue when TMPDIR is a symlink.
	root, err := filepath.EvalSymlinks(repo.Path())
	require.NoError(t, err)
	row, err := db.GetOrCreateRepo(root)
	require.NoError(t, err)

	cfg := config.DefaultConfig()
	cfg.MaxWorkers = 1
	srv := NewServer(db, cfg, "")

	return &autoDesignE2E{t: t, repo: repo, db: db, srv: srv, row: row}
}

// runWorkersUntilEvent starts the worker pool and waits for its first event
// about the auto_design row for sha: the classifier's terminal event, or the
// promoted design review starting.
func (e *autoDesignE2E) runWorkersUntilEvent(sha string) daemonapi.Event {
	e.t.Helper()
	jobID := e.requireAutoDesign(sha).ID
	subID, events := e.srv.broadcaster.Subscribe("")
	e.t.Cleanup(func() { e.srv.broadcaster.Unsubscribe(subID) })
	e.srv.workerPool.Start()
	e.t.Cleanup(func() { e.srv.workerPool.Stop() })
	for {
		event := testutil.ReceiveWithTimeout(e.t, events, 10*time.Second)
		if event.JobID == jobID {
			return event
		}
	}
}

func (e *autoDesignE2E) completeParentReview(job *storage.ReviewJob) {
	e.t.Helper()
	_, err := e.db.ExecContext(e.t.Context(), `UPDATE review_jobs SET status = ? WHERE id = ?`, storage.JobStatusDone, job.ID)
	require.NoError(e.t, err)
}

// enqueueReviewFor creates a primary review job the way the HTTP
// enqueue handler does and runs maybeDispatchAutoDesign against it.
// Returns the primary job so callers can assert on it if needed.
func (e *autoDesignE2E) enqueueReviewFor(sha, subject string) *storage.ReviewJob {
	e.t.Helper()
	commit, err := e.db.GetOrCreateCommit(e.row.ID, sha, "Author", subject, time.Now())
	require.NoError(e.t, err)
	job, err := e.db.EnqueueJob(storage.EnqueueOpts{
		RepoID:   e.row.ID,
		CommitID: commit.ID,
		GitRef:   sha,
		Agent:    "test",
	})
	require.NoError(e.t, err)
	job.RepoPath = e.row.RootPath
	job.CommitSubject = subject

	// Run the auto-design dispatch the way server.go does it after the
	// primary job is enqueued.
	require.NoError(e.t, e.srv.maybeDispatchAutoDesign(context.Background(), job))
	return job
}

// requireAutoDesign returns the auto-design outcome row
// (source='auto_design', review_type='design', matching git_ref).
func (e *autoDesignE2E) requireAutoDesign(sha string) *storage.ReviewJob {
	e.t.Helper()
	row := e.findAutoDesign(sha, func(*storage.ReviewJob) bool { return true })
	require.NotNil(e.t, row, "no auto_design row for %s", sha)
	return row
}

// requireAutoDesignMatches returns the auto_design row for sha that
// satisfies pred.
func (e *autoDesignE2E) requireAutoDesignMatches(sha, desc string, pred func(*storage.ReviewJob) bool) *storage.ReviewJob {
	e.t.Helper()
	row := e.findAutoDesign(sha, pred)
	require.NotNil(e.t, row, "auto_design row for %s never matched %s", sha, desc)
	return row
}

func (e *autoDesignE2E) findAutoDesign(sha string, pred func(*storage.ReviewJob) bool) *storage.ReviewJob {
	e.t.Helper()
	for _, st := range []storage.JobStatus{
		storage.JobStatusQueued,
		storage.JobStatusRunning,
		storage.JobStatusDone,
		storage.JobStatusFailed,
		storage.JobStatusSkipped,
	} {
		jobs, err := e.db.ListJobsByStatus(e.row.ID, st)
		require.NoError(e.t, err)
		for i := range jobs {
			j := jobs[i]
			if j.GitRef == sha && j.ReviewType == "design" && j.Source == "auto_design" && pred(&j) {
				return &j
			}
		}
	}
	return nil
}

// TestE2EAutoDesignHeuristics commits real files and checks the heuristic
// decision recorded on the auto_design row. Each case is chosen so that only
// the named heuristic can decide it.
func TestE2EAutoDesignHeuristics(t *testing.T) {
	lines := func(n int, line string) string { return strings.Repeat(line, n) }
	manyPackages := make(map[string]string, 12)
	for i := range 12 {
		manyPackages[fmt.Sprintf("src/pkg%02d.go", i)] = fmt.Sprintf("package pkg%02d\n", i)
	}
	for _, tc := range []struct {
		name    string
		files   map[string]string
		subject string
		// skipReason is empty when the heuristic triggers a design review.
		skipReason string
	}{
		{
			name:    "migration path triggers",
			files:   map[string]string{"db/migrations/001_users.sql": "CREATE TABLE users (id INT);\n"},
			subject: "feat: add users table",
		},
		{
			// The diff stays above MinDiffLines so the trivial-diff skip
			// cannot fire first.
			name:    "refactor subject triggers",
			files:   map[string]string{"src/auth.go": "package auth\n\n" + lines(20, "line\n")},
			subject: "refactor: rework auth layer",
		},
		{
			// At least LargeDiffLines, with a neutral path and subject.
			name:    "large diff triggers",
			files:   map[string]string{"src/big.go": "package src\n\n" + lines(600, "x\n")},
			subject: "feat: expand helper",
		},
		{
			// At least LargeFileCount files, each too small for the
			// large-diff trigger.
			name:    "large file count triggers",
			files:   manyPackages,
			subject: "feat: spread across packages",
		},
		{
			// The subject avoids skip_message_patterns so the path-based
			// doc/test-only branch decides.
			name: "docs-only change skips",
			files: map[string]string{
				"README.md":    lines(20, "## heading\n"),
				"CHANGELOG.md": lines(20, "## heading\n"),
			},
			subject:    "update readme and changelog",
			skipReason: "doc/test-only",
		},
		{
			name:       "conventional prefix skips",
			files:      map[string]string{"src/dep.go": "package main\n\n" + lines(20, "line\n")},
			subject:    "chore: bump go.mod",
			skipReason: "conventional marker",
		},
		{
			name:       "trivial diff skips",
			files:      map[string]string{"a.txt": "x\n"},
			subject:    "fix: oneliner",
			skipReason: "trivial",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAutoDesignE2E(t)
			sha := e.repo.CommitFiles(tc.files, tc.subject)
			e.enqueueReviewFor(sha, tc.subject)

			got := e.requireAutoDesign(sha)
			snap := workerpool.DesignMetrics.Snapshot()
			assert := assert.New(t)
			assert.Equal("review", got.JobType, "heuristic rows are design reviews, not classify rows")
			if tc.skipReason == "" {
				assert.NotEqual(storage.JobStatusSkipped, got.Status)
				assert.Empty(got.SkipReason)
				assert.EqualValues(1, snap.TriggeredHeuristic)
				assert.EqualValues(0, snap.SkippedHeuristic)
				return
			}
			assert.Equal(storage.JobStatusSkipped, got.Status)
			assert.Contains(got.SkipReason, tc.skipReason)
			assert.EqualValues(0, snap.TriggeredHeuristic)
			assert.EqualValues(1, snap.SkippedHeuristic)
		})
	}
}

func TestE2EAutoDesign_ClassifierPath_PromotesToDesignReview(t *testing.T) {
	e := newAutoDesignE2E(t)

	// Ambiguous change: not doc-only, not a migration, not a trigger
	// message, moderate size — hits the classifier fallback.
	var body strings.Builder
	for range 40 {
		body.WriteString("\tline\n")
	}
	sha := e.repo.CommitFile("src/helper.go", "package src\n\nfunc Helper() {\n"+body.String()+"}\n",
		"feat: small helper")

	// Pin the classifier verdict so we don't need a real agent CLI.
	SetTestClassifierVerdict(true, "new package detected")
	t.Cleanup(func() { SetTestClassifierVerdict(false, "") })

	parent := e.enqueueReviewFor(sha, "feat: small helper")
	e.completeParentReview(parent)
	require.Equal(t, "review.started", e.runWorkersUntilEvent(sha).Type)

	// The worker promotes the classify row in place to a real review
	// row. The initial row appears with job_type='classify'.
	got := e.requireAutoDesignMatches(sha, "job_type='review' (promoted)",
		func(j *storage.ReviewJob) bool { return j.JobType == storage.JobTypeReview })
	assert := assert.New(t)
	assert.NotEqual(storage.JobStatusSkipped, got.Status,
		"yes verdict must produce a runnable design row")
	assert.Equal("auto_design", got.Source)

	// Exactly one auto_design row for this commit — a bug would have
	// left both a classify and a design row behind.
	var rowCount int
	require.NoError(t, e.db.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM review_jobs rj
		JOIN commits c ON rj.commit_id = c.id
		WHERE rj.repo_id = ? AND c.sha = ? AND rj.source = 'auto_design'
	`, e.row.ID, sha).Scan(&rowCount))
	assert.Equal(1, rowCount)

	// RecordClassifier runs before the promotion checked above.
	assert.EqualValues(1, workerpool.DesignMetrics.Snapshot().TriggeredClassifier)
}

func TestE2EAutoDesign_ClassifierPath_SkipsAmbiguous(t *testing.T) {
	e := newAutoDesignE2E(t)

	var body strings.Builder
	for range 40 {
		body.WriteString("\tfoo()\n")
	}
	sha := e.repo.CommitFile("src/rename.go", "package src\n\nfunc a() {\n"+body.String()+"}\n",
		"feat: rename var")

	SetTestClassifierVerdict(false, "local rename only")
	t.Cleanup(func() { SetTestClassifierVerdict(false, "") })

	parent := e.enqueueReviewFor(sha, "feat: rename var")
	e.completeParentReview(parent)
	require.Equal(t, "review.completed", e.runWorkersUntilEvent(sha).Type)

	// The worker transitions the classify row to skipped.
	got := e.requireAutoDesignMatches(sha, "status=skipped",
		func(j *storage.ReviewJob) bool { return j.Status == storage.JobStatusSkipped })
	assert := assert.New(t)
	assert.Equal(storage.JobStatusSkipped, got.Status)
	assert.Equal("review", got.JobType)
	assert.Contains(got.SkipReason, "local rename")

	// RecordClassifier runs before the skip checked above.
	snap := workerpool.DesignMetrics.Snapshot()
	assert.EqualValues(1, snap.SkippedClassifier)
	assert.EqualValues(0, snap.ClassifierFailed)
}

func TestE2EAutoDesign_Dedup_SecondDispatchNoOp(t *testing.T) {
	e := newAutoDesignE2E(t)

	sha := e.repo.CommitFile("db/migrations/007_foo.sql",
		"CREATE TABLE foo(id INT);\n",
		"feat: add foo table")

	// First dispatch — produces the auto_design row.
	e.enqueueReviewFor(sha, "feat: add foo table")
	_ = e.requireAutoDesign(sha)

	// Second dispatch for the same commit — the HasAutoDesignSlotForCommit
	// early-return short-circuits, and the partial unique index would
	// reject a duplicate anyway. Either way: exactly one auto_design row
	// ends up in the db.
	e.enqueueReviewFor(sha, "feat: add foo table")

	var n int
	require.NoError(t, e.db.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM review_jobs rj
		JOIN commits c ON rj.commit_id = c.id
		WHERE rj.repo_id = ? AND c.sha = ?
		  AND rj.review_type = 'design' AND rj.source = 'auto_design'
	`, e.row.ID, sha).Scan(&n))
	assert.Equal(t, 1, n, "dedup must cap auto_design rows at one per commit")

	// Metrics: the second dispatch short-circuits before the heuristic
	// fires, so TriggeredHeuristic still shows 1, not 2.
	assert.EqualValues(t, 1, workerpool.DesignMetrics.Snapshot().TriggeredHeuristic)
}

func TestE2EAutoDesign_ClassifierFailed_MarksSkipped(t *testing.T) {
	// Classifier config fails because the selected Codex adapter does not
	// implement SchemaAgent. The worker converts the classify row to
	// status=skipped via completeClassifyAsSkip and bumps ClassifierFailed.
	e := newAutoDesignE2E(t)

	// Force an ambiguous commit that reaches the classifier fallback.
	var body strings.Builder
	for range 40 {
		body.WriteString("\tdo()\n")
	}
	sha := e.repo.CommitFile("src/noop.go", "package src\n\nfunc a() {\n"+body.String()+"}\n",
		"feat: tweak")

	// Select a registered agent without the required classifier capability.
	require.NoError(t, os.WriteFile(filepath.Join(e.repo.Path(), ".roborev.toml"),
		[]byte(`agent = "test"
classify_agent = "codex"

[auto_design_review]
enabled = true
classifier_timeout_seconds = 1
`), 0o644))

	// Don't set test verdict — let the real path fire, which will hit
	// config.ResolveClassifyAgent's validator and fail.
	parent := e.enqueueReviewFor(sha, "feat: tweak")
	e.completeParentReview(parent)
	require.Equal(t, "review.completed", e.runWorkersUntilEvent(sha).Type)

	got := e.requireAutoDesignMatches(sha, "status=skipped (classifier failed)",
		func(j *storage.ReviewJob) bool { return j.Status == storage.JobStatusSkipped })
	assert := assert.New(t)
	assert.Equal("review", got.JobType)
	assert.NotEmpty(got.SkipReason)

	// RecordClassifier runs before the skip checked above.
	assert.EqualValues(1, workerpool.DesignMetrics.Snapshot().ClassifierFailed)
}

// e2eAutoDesignAgentCols returns the (agent, model) pair persisted on
// the auto_design row for sha. Used to verify callers resolve and pass
// the real design-workflow agent/model through EnqueueAutoDesignJob /
// PromoteClassifyToDesignReview — otherwise the sentinel "auto-design"
// would end up on the row and the worker would fail to run it.
func e2eAutoDesignAgentCols(t *testing.T, db *storage.DB, repoID int64, sha string) (string, string) {
	t.Helper()
	var ag, model string
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT COALESCE(rj.agent,''), COALESCE(rj.model,'')
		FROM review_jobs rj JOIN commits c ON rj.commit_id = c.id
		WHERE rj.repo_id = ? AND c.sha = ?
		  AND rj.review_type = 'design' AND rj.source = 'auto_design'
		LIMIT 1
	`, repoID, sha).Scan(&ag, &model))
	return ag, model
}

func TestE2EAutoDesign_HeuristicTriggerPersistsAgentModel(t *testing.T) {
	// Configure a design agent + model; heuristic trigger path must
	// enqueue with those values, not with the AutoDesignAgentSentinel.
	resetAutoDesignMetrics()
	t.Cleanup(resetAutoDesignMetrics)

	repo := testutil.NewTestRepoWithCommit(t)
	repo.CommitFile(".roborev.toml", `agent = "test"
design_agent = "test"
design_model = "mock-design-model"

[auto_design_review]
enabled = true
`, "chore: enable auto design review")

	db, _ := testutil.OpenTestDBWithDir(t)
	row, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	srv := NewServer(db, cfg, "")

	sha := repo.CommitFile("db/migrations/001.sql",
		"CREATE TABLE t(id INT);\n",
		"feat: t table")

	commit, err := db.GetOrCreateCommit(row.ID, sha, "Author", "feat: t table", time.Now())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: row.ID, CommitID: commit.ID, GitRef: sha, Agent: "test",
	})
	require.NoError(t, err)
	job.RepoPath = row.RootPath
	job.CommitSubject = "feat: t table"

	require.NoError(t, srv.maybeDispatchAutoDesign(t.Context(), job))

	ag, model := e2eAutoDesignAgentCols(t, db, row.ID, sha)
	assert := assert.New(t)
	assert.Equal("test", ag, "auto_design row must persist the resolved design agent, not the sentinel")
	assert.Equal("mock-design-model", model, "auto_design row must persist the resolved design model")
}

func TestE2EAutoDesign_HTTP_ExplicitDesignBypasses(t *testing.T) {
	// An explicit `roborev review --type design` must bypass the
	// auto-design path — the caller already asked for design, so the
	// HTTP handler's gate skips maybeDispatchAutoDesign. Only the one
	// explicitly-typed design row should exist (source NULL, not
	// "auto_design").
	resetAutoDesignMetrics()
	t.Cleanup(resetAutoDesignMetrics)

	server, db, tmpDir := newTestServer(t)
	repoDir := filepath.Join(tmpDir, "repo")
	testutil.InitTestGitRepo(t, repoDir)

	// Enable auto-design in the test repo so if the bypass WEREN'T in
	// place this test would fail by observing an auto_design row.
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".roborev.toml"),
		[]byte("[auto_design_review]\nenabled = true\n"), 0o644))

	sha := testutil.GetHeadSHA(t, repoDir)

	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", daemonapi.EnqueueRequest{
		RepoPath:   repoDir,
		GitRef:     sha,
		Agent:      "test",
		ReviewType: "design",
	}))
	require.Equal(t, http.StatusCreated, w.Code)

	// The only row for this commit should be the explicit design review
	// the caller asked for — source empty, NOT auto_design. Sweep EVERY
	// state (including skipped and failed) so a mistaken dispatch that
	// inserted a skipped row can't sneak past the sweep.
	dbRepo, err := db.GetOrCreateRepo(repoDir)
	require.NoError(t, err)
	var autoCount int
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM review_jobs WHERE repo_id = ? AND source = 'auto_design'
	`, dbRepo.ID).Scan(&autoCount))
	assert.Equal(t, 0, autoCount,
		"explicit --type design must bypass auto-design path (including skipped rows)")
	assert.EqualValues(t, 0, workerpool.DesignMetrics.Snapshot().TriggeredHeuristic)
}

func enqueueAutoDesignHTTP(t *testing.T, server *Server, repo *testutil.TestRepo, ref, diff string, files []string) {
	t.Helper()
	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", daemonapi.EnqueueRequest{
		RepoPath: repo.Path(), GitRef: ref, Agent: "test", DiffContent: diff, DirtyFiles: files,
	}))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
}

func TestE2EAutoDesign_HTTP_Subjects(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", `[auto_design_review]
enabled = true
trigger_paths = ["file.txt", "other.txt"]
trigger_message_patterns = ["^refactor: split parser"]
`)
	root := repo.CommitFile("file.txt", "a", "initial")
	repo.CommitFile("b.txt", "b", "small")
	body := strings.Repeat("line\n", 30)
	head := repo.CommitFile("file.txt", body, "update")
	tip := repo.CommitFile("c.txt", "c", "refactor: split\nparser")
	patch := strings.Repeat("+line\n", 30)
	t.Run("dirty", func(t *testing.T) {
		server, db, _ := newTestServer(t)
		enqueueAutoDesignHTTP(t, server, repo, tip, "", nil)
		changes := []struct{ diff, file string }{
			{patch, "file.txt"},
			{patch + "+more\n", "other.txt"},
		}
		for _, change := range changes {
			enqueueAutoDesignHTTP(t, server, repo, "dirty", change.diff, []string{change.file})
		}

		var ids [2]int64
		var count int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*), MIN(id), MAX(id) FROM review_jobs
			WHERE source = 'auto_design' AND git_ref = 'dirty'`).Scan(&count, &ids[0], &ids[1]))
		require.Equal(t, len(changes), count)
		for i, change := range changes {
			job, err := db.GetJobByID(ids[i])
			require.NoError(t, err)
			assert.Equal(t, "dirty", job.JobType)
			assert.Equal(t, storage.JobStatusQueued, job.Status)
			require.NotNil(t, job.CommitID)
			commit, err := db.GetCommitByID(*job.CommitID)
			require.NoError(t, err)
			assert.Equal(t, tip, commit.SHA)
			diff, err := db.GetJobDiffContent(job.ID)
			require.NoError(t, err)
			assert.Equal(t, change.diff, diff)
			files, err := db.GetJobDirtyFiles(job.ID)
			require.NoError(t, err)
			assert.Equal(t, []string{change.file}, files)
		}
	})

	for _, tc := range []struct {
		name, ref, diff, file, kind, status string
	}{
		{"small dirty", "dirty", "+b\n", "b.txt", "dirty", "skipped"},
		{"range", root + ".." + tip, "", "", "range", "queued"},
		{"message", head + ".." + tip, "", "", "range", "queued"},
		{"patch only", "dirty", "--- a/file.txt\n+++ b/file.txt\n@@ -1 +1 @@\n-a\n+b\n", "", "dirty", "skipped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, db, _ := newTestServer(t)
			var files []string
			if tc.file != "" {
				files = []string{tc.file}
			}
			enqueueAutoDesignHTTP(t, server, repo, tc.ref, tc.diff, files)
			var id int64
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT id FROM review_jobs
				WHERE source = 'auto_design' AND git_ref = ?`, tc.ref).Scan(&id))
			job, err := db.GetJobByID(id)
			require.NoError(t, err)
			assert := assert.New(t)
			assert.Equal(tc.ref, job.GitRef)
			assert.Equal(tc.kind, job.JobType)
			assert.Equal(tc.status, string(job.Status))
			if tc.status == "skipped" {
				assert.Contains(job.SkipReason, "trivial")
			}
			if tc.ref == "dirty" {
				assert.NotNil(job.CommitID)
				got, err := db.GetJobDiffContent(id)
				require.NoError(t, err)
				assert.Equal(tc.diff, got)
				paths, err := db.GetJobDirtyFiles(id)
				require.NoError(t, err)
				assert.Equal(files, paths)
			}
		})
	}
}

func TestE2EAutoDesign_HTTP_ClassifierSubjects(t *testing.T) {
	SetTestClassifierVerdict(true, "new package")
	t.Cleanup(func() { SetTestClassifierVerdict(false, "") })
	for _, kind := range []string{"dirty", "range"} {
		t.Run(kind, func(t *testing.T) {
			e := newAutoDesignE2E(t)
			ref, diff := "dirty", "@@ -0,0 +1,30 @@\n"+strings.Repeat("+line\n", 30)
			var files []string
			if kind == "range" {
				base := e.repo.HeadSHA()
				ref = base + ".." + e.repo.CommitFile("helper.go", strings.Repeat("line\n", 30), "add helper")
				diff = ""
			} else {
				files = []string{"helper.go"}
			}
			enqueueAutoDesignHTTP(t, e.srv, e.repo, ref, diff, files)
			job := e.requireAutoDesign(ref)
			require.Equal(t, storage.JobTypeClassify, job.JobType)
			base := e.repo.HeadSHA()
			e.repo.CommitFile("later.txt", "later", "later")
			require.Equal(t, "review.started", e.runWorkersUntilEvent(ref).Type)
			promoted, err := e.db.GetJobByID(job.ID)
			require.NoError(t, err)
			assert.Equal(t, kind, promoted.JobType)
			if kind == "dirty" {
				require.NotNil(t, promoted.CommitID)
				commit, err := e.db.GetCommitByID(*promoted.CommitID)
				require.NoError(t, err)
				assert.Equal(t, base, commit.SHA)
			}
			got, err := e.db.GetJobDiffContent(job.ID)
			require.NoError(t, err)
			assert.Equal(t, diff, got)
		})
	}
}

func TestE2EAutoDesign_HTTP_SecurityReviewBypasses(t *testing.T) {
	// Non-default review_type (security) must also bypass auto-design.
	resetAutoDesignMetrics()
	t.Cleanup(resetAutoDesignMetrics)

	server, db, tmpDir := newTestServer(t)
	repoDir := filepath.Join(tmpDir, "repo")
	testutil.InitTestGitRepo(t, repoDir)
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".roborev.toml"),
		[]byte("[auto_design_review]\nenabled = true\n"), 0o644))
	sha := testutil.GetHeadSHA(t, repoDir)

	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", daemonapi.EnqueueRequest{
		RepoPath:   repoDir,
		GitRef:     sha,
		Agent:      "test",
		ReviewType: "security",
	}))
	require.Equal(t, http.StatusCreated, w.Code)

	dbRepo, err := db.GetOrCreateRepo(repoDir)
	require.NoError(t, err)
	var autoCount int
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM review_jobs WHERE repo_id = ? AND source = 'auto_design'
	`, dbRepo.ID).Scan(&autoCount))
	assert.Equal(t, 0, autoCount,
		"non-default review_type must bypass auto-design (including skipped rows)")
}

func TestE2EAutoDesign_Disabled_NoOp(t *testing.T) {
	// Repo exists and has commits but .roborev.toml doesn't enable
	// auto-design. No auto_design row should appear for any commit.
	resetAutoDesignMetrics()
	t.Cleanup(resetAutoDesignMetrics)

	repo := testutil.NewTestRepoWithCommit(t)
	db, _ := testutil.OpenTestDBWithDir(t)
	row, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	srv := NewServer(db, cfg, "")

	// Deliberately no .roborev.toml — the feature is off everywhere.
	sha := repo.CommitFile("db/migrations/001.sql", "CREATE TABLE x(id INT);",
		"feat: add x table") // this WOULD trigger if enabled

	commit, err := db.GetOrCreateCommit(row.ID, sha, "Author", "feat: add x table", time.Now())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: row.ID, CommitID: commit.ID, GitRef: sha, Agent: "test",
	})
	require.NoError(t, err)
	job.RepoPath = row.RootPath
	job.CommitSubject = "feat: add x table"

	require.NoError(t, srv.maybeDispatchAutoDesign(t.Context(), job))

	// Sweep every status — no auto_design rows must exist for this repo.
	for _, st := range []storage.JobStatus{
		storage.JobStatusQueued, storage.JobStatusRunning,
		storage.JobStatusDone, storage.JobStatusFailed,
		storage.JobStatusSkipped,
	} {
		jobs, err := db.ListJobsByStatus(row.ID, st)
		require.NoError(t, err)
		for _, j := range jobs {
			assert.NotEqual(t, "auto_design", j.Source, "no auto_design rows allowed when feature disabled")
		}
	}
	// Counters don't tick for disabled.
	snap := workerpool.DesignMetrics.Snapshot()
	assert.EqualValues(t, 0, snap.TriggeredHeuristic)
	assert.EqualValues(t, 0, snap.SkippedHeuristic)
}

func TestAutoDesignLinkedWorktreeRouting(t *testing.T) {
	repo := testutil.InitTestRepo(t)
	base := repo.CommitFile("start.txt", "start", "base")
	head := repo.CommitFile("parser.go", strings.Repeat("line\n", 30), "update")
	linked := filepath.Join(t.TempDir(), "linked")
	repo.RunGit("worktree", "add", "-b", "feature", linked)
	repo.WriteFile(".roborev.toml", `exclude_patterns = ["parser.go"]`)
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"), []byte(`[auto_design_review]
enabled = true
large_diff_lines = 30
`), 0o644))

	for name, ref := range map[string]string{"commit": head, "range": base + ".." + head} {
		t.Run(name, func(t *testing.T) {
			srv, db, _ := newTestServer(t)
			enqueueViaHTTP(t, srv, daemonapi.EnqueueRequest{RepoPath: linked, GitRef: ref, Agent: "test"})
			var id int64
			require.NoError(t, db.QueryRowContext(t.Context(), "SELECT id FROM review_jobs WHERE source = 'auto_design'").Scan(&id))
			design, err := db.GetJobByID(id)
			require.NoError(t, err)
			assert.Equal(t, storage.JobStatusQueued, design.Status)
		})
	}
}
