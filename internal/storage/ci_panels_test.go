package storage

import (
	"database/sql"
	"sort"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCIPanelHistoryLookupsUseIndex(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	for _, tc := range []struct {
		name  string
		query string
		args  []any
	}{
		{"unposted", getUnpostedPanelsForPRQuery, []any{"acme/api", 7}},
		{"head", getCIPanelByPRSHAQuery, []any{"acme/api", 7, "head"}},
		{"posted", hasPostedCIReviewQuery, []any{"acme/api", 7, "head", PanelOutcomeReviewPosted, PanelOutcomeReviewSuppressed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := queryPlan(t, db, tc.query, tc.args...)
			assert.Contains(t, plan, "idx_ci_panels_pr_head")
		})
	}
}

// boolCount returns how many elements of s equal v. Used by the race test to
// assert that exactly one concurrent CreateCIPanelRun caller wins.
func boolCount(s []bool, v bool) int {
	n := 0
	for _, b := range s {
		if b == v {
			n++
		}
	}
	return n
}

// countRepoJobs returns the number of review_jobs rows for a repo.
func countRepoJobs(t *testing.T, db *DB, repoID int64) int {
	t.Helper()
	var n int
	err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM review_jobs WHERE repo_id = ?`, repoID).Scan(&n)
	require.NoError(t, err, "count review_jobs")
	return n
}

// countCIPanels returns the number of ci_pr_panels rows for a (repo, pr).
func countCIPanels(t *testing.T, db *DB, githubRepo string, prNumber int) int {
	t.Helper()
	var n int
	err := db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM ci_pr_panels WHERE github_repo = ? AND pr_number = ?`,
		githubRepo, prNumber).Scan(&n)
	require.NoError(t, err, "count ci_pr_panels")
	return n
}

// insertTestCIPanel inserts a ci_pr_panels row via raw SQL and returns its id.
// Production creation is owned by CreateCIPanelRun (task A3); this helper only
// seeds rows so the read queries can be exercised in isolation.
func insertTestCIPanel(t *testing.T, db *DB, githubRepo string, prNumber int, headSHA string, panelRunUUID uuid.UUID, synthesisJobID int64) int64 {
	t.Helper()
	res, err := db.ExecContext(t.Context(),
		`INSERT INTO ci_pr_panels (github_repo, pr_number, head_sha, panel_run_uuid, synthesis_job_id) VALUES (?,?,?,?,?)`,
		githubRepo, prNumber, headSHA, panelRunUUID, synthesisJobID)
	require.NoError(t, err, "insert ci_pr_panels row")
	id, err := res.LastInsertId()
	require.NoError(t, err, "get inserted ci_pr_panels id")
	return id
}

// seedPanelRow inserts a bare ci_pr_panels row (no jobs needed for posting-claim
// tests) and returns its id.
func seedPanelRow(t *testing.T, db *DB, githubRepo string, pr int, headSHA string) int64 {
	t.Helper()
	res, err := db.ExecContext(t.Context(), `INSERT INTO ci_pr_panels (github_repo, pr_number, head_sha, panel_run_uuid, created_at)
		VALUES (?, ?, ?, ?, datetime('now'))`, githubRepo, pr, headSHA, testUUID("run-"+headSHA))
	require.NoError(t, err)
	id, err := res.LastInsertId()
	require.NoError(t, err)
	return id
}

func TestClaimPanelForPosting(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	id := seedPanelRow(t, db, "o/r", 7, "h")
	staleWindow := 5 * time.Minute

	got1, err := db.ClaimPanelForPosting(id, staleWindow)
	require.NoError(t, err)
	assert.True(t, got1, "first claim wins")
	got2, err := db.ClaimPanelForPosting(id, staleWindow)
	require.NoError(t, err)
	assert.False(t, got2, "fresh existing claim is not reclaimable")

	require.NoError(t, db.ReleasePanelPostClaim(id))
	got3, err := db.ClaimPanelForPosting(id, staleWindow)
	require.NoError(t, err)
	assert.True(t, got3, "re-claimable after release")

	require.NoError(t, db.MarkPanelPosted(id, PanelOutcomeReviewPosted, "", ""))
	got4, err := db.ClaimPanelForPosting(id, staleWindow)
	require.NoError(t, err)
	assert.False(t, got4, "posted row never claims again")
}

func TestFinalStatusAcknowledgmentKeepsPublicationClaim(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		outcome string
		skip    bool
	}{
		{"final status", PanelOutcomeReviewPosted, false},
		{"skip review", PanelOutcomeReviewPosted, true},
		{"skip failure", PanelOutcomeNoReviewPosted, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			db := openTestDB(t)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			id := seedPanelRow(t, db, "acme/api", 7, "head-a")
			require.NoError(t, db.MarkPanelPosted(id, tc.outcome, "error", "Review failed"))

			func() {
				if !tc.skip {
					claimed, err := db.ClaimPanelFinalStatus(id, PanelPostingStaleWindow)
					require.NoError(t, err)
					require.True(t, claimed)
				} else {
					claimed, err := db.ClaimPanelForSkip("acme/api", 7, "head-a", nil)
					require.NoError(t, err)
					require.Equal(t, id, claimed)
				}
				defer func() { require.NoError(t, db.ReleasePanelPostClaim(id)) }()
				if tc.skip {
					require.NoError(t, db.DeleteReviewAttempt("acme/api", 7, "head-a"))
				}
				require.NoError(t, db.MarkCIPanelFinalStatusSent(id))

				// Try to start another publisher after acknowledgment but before
				// deferred cleanup. It must not acquire a lease cleanup could erase.
				competingSkip := make(chan error, 1)
				go func() {
					_, err := db.ClaimPanelForSkip("acme/api", 7, "head-a", nil)
					competingSkip <- err
				}()
				assert.ErrorIs(<-competingSkip, ErrCIPanelActive)
			}()

			claimed, err := db.ClaimPanelForSkip("acme/api", 7, "head-a", nil)
			require.NoError(t, err, "the next publisher can claim after cleanup")
			assert.Equal(id, claimed)
			pending, err := db.GetCIPanelFinalStatuses("acme/api")
			require.NoError(t, err)
			assert.Empty(pending, "acknowledgment still clears the delivery intent")
		})
	}
}

// TestClaimPanelForPostingStaleReclaim proves the stale-window reclaim works,
// which directly guards timestamp-format correctness: backdating the claim to be
// older than staleWindow makes it reclaimable, while a fresh claim does not.
func TestClaimPanelForPostingStaleReclaim(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	id := seedPanelRow(t, db, "o/r", 8, "stale")
	staleWindow := 5 * time.Minute

	got1, err := db.ClaimPanelForPosting(id, staleWindow)
	require.NoError(t, err)
	assert.True(got1, "first claim wins")

	// A fresh claim (no backdating) is not reclaimable.
	gotFresh, err := db.ClaimPanelForPosting(id, staleWindow)
	require.NoError(t, err)
	assert.False(gotFresh, "fresh claim is not reclaimable")

	// Force the claim to be older than the stale window: a crashed poster's
	// lease becomes reclaimable.
	_, err = db.ExecContext(t.Context(), "UPDATE ci_pr_panels SET posting_claimed_at = datetime('now','-10 minutes') WHERE id = ?", id)
	require.NoError(t, err)
	gotStale, err := db.ClaimPanelForPosting(id, staleWindow)
	require.NoError(t, err)
	assert.True(gotStale, "stale lease is reclaimed")
}

// TestClaimPanelForPostingRace covers F3: N concurrent posters for one panel row
// produce exactly one winner, guaranteeing a single PR comment per run.
func TestClaimPanelForPostingRace(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	id := seedPanelRow(t, db, "o/r", 9, "race")

	const n = 8
	results := make([]bool, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // release all goroutines together to maximize contention
			results[i], errs[i] = db.ClaimPanelForPosting(id, 5*time.Minute)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "goroutine %d", i)
	}
	assert.Equal(t, 1, boolCount(results, true), "exactly one poster wins")
}

// GetPendingPanelPRs returns distinct PRs with unposted panels for one repo.
// Results have no guaranteed order.
func TestGetPendingPanelPRs(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	// PR 1 posted (excluded), PR 2 + PR 3 pending (included). A row under a
	// different repo proves the github_repo filter excludes it.
	postedID := seedPanelRow(t, db, "o/r", 1, "sha1")
	require.NoError(t, db.MarkPanelPosted(postedID, PanelOutcomeReviewPosted, "", ""))
	seedPanelRow(t, db, "o/r", 2, "sha2")
	seedPanelRow(t, db, "o/r", 3, "sha3")
	seedPanelRow(t, db, "x/y", 9, "sha9")

	refs, err := db.GetPendingPanelPRs("o/r")
	require.NoError(t, err)

	got := make([]int, 0, len(refs))
	for _, r := range refs {
		assert.Equal("o/r", r.GithubRepo, "only the queried repo is returned")
		got = append(got, r.PRNumber)
	}
	sort.Ints(got)
	assert.Equal([]int{2, 3}, got, "only pending PRs for o/r")
}

// TestGetActivePanelsForPR covers supersede + closed-PR cleanup support: the
// query returns only the un-posted (posted_at IS NULL) rows for the given
// (github_repo, pr_number), excluding posted rows and rows for other PRs/repos.
func TestGetActivePanelsForPR(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	// Two rows for PR 7: one posted (excluded), one pending (included). Rows for
	// a different PR and a different repo prove the filters.
	postedID := seedPanelRow(t, db, "o/r", 7, "posted")
	require.NoError(t, db.MarkPanelPosted(postedID, PanelOutcomeReviewPosted, "", ""))
	seedPanelRow(t, db, "o/r", 7, "pending")
	seedPanelRow(t, db, "o/r", 8, "other-pr")
	seedPanelRow(t, db, "x/y", 7, "other-repo")

	rows, err := db.GetActivePanelsForPR("o/r", 7)
	require.NoError(t, err)
	require.Len(t, rows, 1, "only the pending row for o/r#7")
	assert.Equal("pending", rows[0].HeadSHA)
	assert.Equal(testUUID("run-pending"), rows[0].PanelRunUUID)
}

// TestGetTimedOutPanels covers the timeout sweep selection: only un-posted runs
// with a running member older than maxAge are returned. Panel created_at is not
// the timeout clock because CI throttling uses it as the immutable review-attempt
// time. A recent running member, an old posted run, and an old queued member are
// all excluded.
func TestGetTimedOutPanels(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo := createRepo(t, db, "/tmp/ci-panel-timeouts")
	seedRun := func(pr int, head string, startedAt string) (*CIPanel, *ReviewJob) {
		t.Helper()
		members := []EnqueueOpts{{
			RepoID: repo.ID, GitRef: "base..head", Agent: "test",
			PanelMemberIndex: 0,
		}}
		synthesis := EnqueueOpts{RepoID: repo.ID, GitRef: "base..head", Agent: "test"}
		created, memberJobs, _, err := db.CreateCIPanelRun("o/r", pr, head, members, synthesis)
		require.NoError(t, err)
		require.True(t, created)
		require.Len(t, memberJobs, 1)
		_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running', started_at = ? WHERE id = ?`,
			startedAt, memberJobs[0].ID)
		require.NoError(t, err)
		panel, err := db.GetCIPanelByPRSHA("o/r", pr, head)
		require.NoError(t, err)
		return panel, memberJobs[0]
	}

	oldUnposted, _ := seedRun(1, "old-unposted", time.Now().Add(-1*time.Hour).Format(time.RFC3339))
	recentUnposted, _ := seedRun(2, "recent-unposted", time.Now().Format(time.RFC3339))
	oldPosted, _ := seedRun(3, "old-posted", time.Now().Add(-1*time.Hour).Format(time.RFC3339))
	queuedOld, queuedMember := seedRun(4, "queued-old", time.Now().Add(-1*time.Hour).Format(time.RFC3339))
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'queued', started_at = NULL WHERE id = ?`, queuedMember.ID)
	require.NoError(t, err)
	require.NoError(t, db.MarkPanelPosted(oldPosted.ID, PanelOutcomeReviewPosted, "", ""))
	_ = recentUnposted
	_ = queuedOld

	rows, err := db.GetTimedOutPanels("o/r", 5*time.Minute)
	require.NoError(t, err)
	require.Len(t, rows, 1, "only the old un-posted run times out")
	assert.Equal(oldUnposted.PanelRunUUID, rows[0].PanelRunUUID,
		"the recent, posted, and queued runs are excluded")
}

func TestResetStaleJobsPreservesCIPanelCreatedAtAndClearsTimeoutRuntime(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo := createRepo(t, db, "/tmp/ci-panel-restart")
	members := []EnqueueOpts{{
		RepoID: repo.ID, GitRef: "base..head", Agent: "test",
		PanelMemberIndex: 0,
	}}
	synthesis := EnqueueOpts{RepoID: repo.ID, GitRef: "base..head", Agent: "test"}
	created, memberJobs, _, err := db.CreateCIPanelRun("o/r", 12, "head", members, synthesis)
	require.NoError(t, err)
	require.True(t, created)
	require.Len(t, memberJobs, 1)

	_, err = db.ExecContext(t.Context(), "UPDATE ci_pr_panels SET created_at = datetime('now','-1 hour') WHERE github_repo = 'o/r' AND pr_number = 12")
	require.NoError(t, err)
	createdBefore, err := db.LatestPanelTimeForPR("o/r", 12)
	require.NoError(t, err)

	claimed, err := db.ClaimJob("worker-before-restart")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(memberJobs[0].ID, claimed.ID)
	assert.Equal(JobStatusRunning, claimed.Status)
	_, err = db.ExecContext(t.Context(), "UPDATE review_jobs SET started_at = datetime('now','-1 hour') WHERE id = ?", memberJobs[0].ID)
	require.NoError(t, err)

	rows, err := db.GetTimedOutPanels("o/r", 5*time.Minute)
	require.NoError(t, err)
	require.Len(t, rows, 1, "old active panel is timed out before restart recovery")

	require.NoError(t, db.ResetStaleJobs())

	recovered, err := db.GetJobByID(memberJobs[0].ID)
	require.NoError(t, err)
	assert.Equal(JobStatusQueued, recovered.Status)
	assert.Nil(recovered.StartedAt)
	createdAfter, err := db.LatestPanelTimeForPR("o/r", 12)
	require.NoError(t, err)
	assert.Equal(createdBefore, createdAfter, "restart recovery must not extend CI throttle time")

	rows, err = db.GetTimedOutPanels("o/r", 5*time.Minute)
	require.NoError(t, err)
	assert.Empty(rows, "restart recovery clears running-member timeout clock")
}

func TestGetCIPanelByPRSHAAndSynthesisJobID(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo := createRepo(t, db, "/tmp/ci-panels-lookup")

	// Seed a real panel run so synthesis_job_id references a real job.
	runUUID := testUUID("run-1")
	members := []EnqueueOpts{{
		RepoID: repo.ID, GitRef: "b..h", Agent: "test",
		PanelRunUUID: &runUUID, PanelMemberIndex: 0,
	}}
	synthesis := EnqueueOpts{
		RepoID: repo.ID, GitRef: "b..h", Agent: "test", PanelRunUUID: &runUUID,
	}
	_, synthJob, err := db.EnqueuePanelRun(members, synthesis)
	require.NoError(t, err)
	require.NotNil(t, synthJob)

	insertTestCIPanel(t, db, "o/r", 7, "headsha", runUUID, synthJob.ID)

	// Lookup by (github_repo, pr_number, head_sha).
	byPR, err := db.GetCIPanelByPRSHA("o/r", 7, "headsha")
	require.NoError(t, err)
	require.NotNil(t, byPR)
	assert.Equal(runUUID, byPR.PanelRunUUID)
	assert.Equal("o/r", byPR.GithubRepo)
	assert.Equal(7, byPR.PRNumber)
	assert.Equal("headsha", byPR.HeadSHA)
	require.NotNil(t, byPR.SynthesisJobID)
	assert.Equal(synthJob.ID, *byPR.SynthesisJobID)

	// Lookup by synthesis_job_id.
	byJob, err := db.GetCIPanelBySynthesisJobID(synthJob.ID)
	require.NoError(t, err)
	require.NotNil(t, byJob)
	assert.Equal("headsha", byJob.HeadSHA)
	assert.Equal(runUUID, byJob.PanelRunUUID)
}

func TestGetCIPanelByPRSHANotFound(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	got, err := db.GetCIPanelByPRSHA("o/r", 999, "missing")
	require.ErrorIs(t, err, sql.ErrNoRows)
	assert.Nil(t, got)
}

func TestGetCIPanelBySynthesisJobIDNotFound(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	got, err := db.GetCIPanelBySynthesisJobID(123456)
	require.ErrorIs(t, err, sql.ErrNoRows)
	assert.Nil(t, got)
}

// TestLatestPanelTimeForPR covers the throttle helper: it returns the most
// recent run's created_at across SHAs, the zero time when no run exists, and
// honors the github_repo + pr_number filter.
func TestLatestPanelTimeForPR(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	// No runs yet: zero time, no error.
	got, err := db.LatestPanelTimeForPR("o/r", 7)
	require.NoError(t, err)
	assert.True(got.IsZero(), "no panel run yields zero time")

	// Seed two runs for PR 7 at distinct created_at, plus an unrelated PR/repo.
	older := seedPanelRow(t, db, "o/r", 7, "old")
	newer := seedPanelRow(t, db, "o/r", 7, "new")
	seedPanelRow(t, db, "o/r", 8, "other-pr")
	seedPanelRow(t, db, "x/y", 7, "other-repo")
	_, err = db.ExecContext(t.Context(), "UPDATE ci_pr_panels SET created_at = datetime('now','-10 minutes') WHERE id = ?", older)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "UPDATE ci_pr_panels SET created_at = datetime('now','-1 minutes') WHERE id = ?", newer)
	require.NoError(t, err)

	got, err = db.LatestPanelTimeForPR("o/r", 7)
	require.NoError(t, err)
	require.False(t, got.IsZero(), "expected a non-zero time")
	// The returned time must be the newer run's (~1 min ago), not the older.
	assert.WithinDuration(time.Now().Add(-1*time.Minute), got, 30*time.Second,
		"returns the most recent run's created_at")
}

func TestLatestPanelTimeForPRHandlesMixedTimestampFormats(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	older := seedPanelRow(t, db, "o/r", 7, "old-rfc3339")
	newer := seedPanelRow(t, db, "o/r", 7, "new-sqlite")
	_, err := db.ExecContext(t.Context(), "UPDATE ci_pr_panels SET created_at = ? WHERE id = ?",
		"2026-06-01T18:16:42Z", older)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), "UPDATE ci_pr_panels SET created_at = ? WHERE id = ?",
		"2026-06-01 18:51:02", newer)
	require.NoError(t, err)

	got, err := db.LatestPanelTimeForPR("o/r", 7)
	require.NoError(t, err)
	assert.Equal(time.Date(2026, 6, 1, 18, 51, 2, 0, time.UTC), got)
}

// seedPanelRunForRepo creates a real panel run (one member + synthesis) for
// (githubRepo, pr, headSHA) via CreateCIPanelRun and returns the panel row plus
// its synthesis job, so recovery-set tests can drive the synthesis status and
// posted_at independently.
func seedPanelRunForRepo(t *testing.T, db *DB, repoID int64, githubRepo string, pr int, headSHA string) (*CIPanel, *ReviewJob) {
	t.Helper()
	members := []EnqueueOpts{{
		RepoID: repoID, GitRef: "b..h", Agent: "test", PanelMemberIndex: 0,
	}}
	synthesis := EnqueueOpts{RepoID: repoID, GitRef: "b..h", Agent: "test"}
	created, _, synth, err := db.CreateCIPanelRun(githubRepo, pr, headSHA, members, synthesis)
	require.NoError(t, err)
	require.True(t, created, "panel run should be created")
	panel, err := db.GetCIPanelByPRSHA(githubRepo, pr, headSHA)
	require.NoError(t, err)
	return panel, synth
}

// TestGetUnpostedTerminalPanels covers the spec §10 dropped-event recovery set:
// a panel whose synthesis is terminal (done OR failed) but posted_at is NULL is
// returned, while a non-terminal synthesis or an already-posted row is excluded,
// and the github_repo filter scopes the result. The failed-unposted case proves
// raw-fallback runs (synthesis crashed, no review) still get a recovery pass.
func TestGetUnpostedTerminalPanels(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	repo := createRepo(t, db, "/tmp/ci-panels-recover")

	// (a) synthesis done, posted_at NULL -> INCLUDED.
	aPanel, aSynth := seedPanelRunForRepo(t, db, repo.ID, "o/r", 1, "done-unposted")
	setStatus(t, db, aSynth.ID, JobStatusDone)
	// (b) synthesis running, posted_at NULL -> EXCLUDED (non-terminal).
	_, bSynth := seedPanelRunForRepo(t, db, repo.ID, "o/r", 2, "running-unposted")
	setStatus(t, db, bSynth.ID, JobStatusRunning)
	// (c) synthesis failed, posted_at SET -> EXCLUDED (already posted).
	cPanel, cSynth := seedPanelRunForRepo(t, db, repo.ID, "o/r", 3, "failed-posted")
	setStatus(t, db, cSynth.ID, JobStatusFailed)
	require.NoError(t, db.MarkPanelPosted(cPanel.ID, PanelOutcomeReviewPosted, "", ""))
	// (d) synthesis failed, posted_at NULL -> INCLUDED (raw-fallback must post).
	dPanel, dSynth := seedPanelRunForRepo(t, db, repo.ID, "o/r", 4, "failed-unposted")
	setStatus(t, db, dSynth.ID, JobStatusFailed)
	// Different repo, terminal + unposted -> EXCLUDED by github_repo scoping.
	_, otherSynth := seedPanelRunForRepo(t, db, repo.ID, "x/y", 5, "other-repo")
	setStatus(t, db, otherSynth.ID, JobStatusDone)

	rows, err := db.GetUnpostedTerminalPanels("o/r")
	require.NoError(t, err)

	got := make(map[uuid.UUID]bool, len(rows))
	for _, r := range rows {
		got[r.PanelRunUUID] = true
	}
	assert.Len(rows, 2, "exactly the done-unposted and failed-unposted runs")
	assert.True(got[aPanel.PanelRunUUID], "done-unposted included")
	assert.True(got[dPanel.PanelRunUUID], "failed-unposted included (raw fallback)")
	assert.False(got[cPanel.PanelRunUUID], "already-posted excluded")
}

// TestCreateCIPanelRunHappyPath covers F9: the generated run uuid is stamped on
// every member and the synthesis job, the mapping records that uuid, and
// synthesis_job_id is backfilled to the synthesis job's id.
func TestCreateCIPanelRunHappyPath(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo := createRepo(t, db, "/tmp/ci-panels-create")
	members := []EnqueueOpts{
		{RepoID: repo.ID, GitRef: "b..h", Agent: "test", PanelMemberIndex: 0},
		{RepoID: repo.ID, GitRef: "b..h", Agent: "test", PanelMemberIndex: 1},
	}
	synthesis := EnqueueOpts{RepoID: repo.ID, GitRef: "b..h", Agent: "test"}

	created, mems, syn, err := db.CreateCIPanelRun("o/r", 5, "headsha", members, synthesis)
	require.NoError(t, err)
	assert.True(created, "first creator should win")
	require.Len(t, mems, 2)
	require.NotNil(t, syn)

	panel, err := db.GetCIPanelByPRSHA("o/r", 5, "headsha")
	require.NoError(t, err)
	require.NotNil(t, panel)
	assert.NotEmpty(panel.PanelRunUUID, "mapping must record the run uuid")
	require.NotNil(t, panel.SynthesisJobID)
	assert.Equal(syn.ID, *panel.SynthesisJobID, "synthesis_job_id backfilled")

	// F9: every job shares the mapping's run uuid.
	for i, m := range mems {
		require.NotNil(t, m.PanelRunUUID)
		assert.Equal(panel.PanelRunUUID, *m.PanelRunUUID, "member %d run uuid", i)
		assert.Equal(PanelRoleMember, m.PanelRole, "member %d role", i)
	}
	require.NotNil(t, syn.PanelRunUUID)
	assert.Equal(panel.PanelRunUUID, *syn.PanelRunUUID, "synthesis run uuid")
	assert.Equal(PanelRoleSynthesis, syn.PanelRole, "synthesis role")
	assert.True(syn.ClaimBlocked, "synthesis gated until members finish")
}

func TestCreateCIPanelRunReclaimsRetiredSameHead(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo := createRepo(t, db, "/tmp/ci-panels-retired-reclaim")
	members := []EnqueueOpts{{RepoID: repo.ID, GitRef: "b..h", Agent: "test", PanelMemberIndex: 0}}
	synthesis := EnqueueOpts{RepoID: repo.ID, GitRef: "b..h", Agent: "test"}

	created, _, _, err := db.CreateCIPanelRun("o/r", 6, "headsha", members, synthesis)
	require.NoError(t, err)
	require.True(t, created, "first create")
	firstPanel, err := db.GetCIPanelByPRSHA("o/r", 6, "headsha")
	require.NoError(t, err)
	require.NoError(t, db.MarkPanelRetired(firstPanel.ID, PanelRetireReasonCanceled))

	created, mems, syn, err := db.CreateCIPanelRun("o/r", 6, "headsha", members, synthesis)
	require.NoError(t, err)
	assert.True(created, "retired same-head row must not block a new panel")
	require.Len(t, mems, 1)
	require.NotNil(t, syn)
	secondPanel, err := db.GetActiveCIPanelByPRSHA("o/r", 6, "headsha")
	require.NoError(t, err)
	assert.NotEqual(firstPanel.PanelRunUUID, secondPanel.PanelRunUUID)
	assert.Equal(2, countCIPanels(t, db, "o/r", 6), "retired mapping retains review history")
}

func TestMarkPanelRetiredDoesNotRetirePostedPanel(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	id := seedPanelRow(t, db, "o/r", 6, "posted-head")
	require.NoError(t, db.MarkPanelPosted(id, PanelOutcomeReviewPosted, "", ""))
	require.NoError(t, db.MarkPanelRetired(id, PanelRetireReasonCanceled))

	panel, err := db.GetActiveCIPanelByPRSHA("o/r", 6, "posted-head")
	require.NoError(t, err)
	require.NotNil(t, panel.PostedAt)
	assert.Nil(panel.RetiredAt, "posted mapping must keep counting as reviewed")
}

// TestCreateCIPanelRunRace covers F2: two concurrent creators for the same
// (repo, pr, sha) produce exactly one winner, and the loser creates no jobs.
func TestCreateCIPanelRunRace(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo := createRepo(t, db, "/tmp/ci-panels-race")
	makeRun := func() (bool, error) {
		members := []EnqueueOpts{
			{RepoID: repo.ID, GitRef: "b..h", Agent: "test", PanelMemberIndex: 0},
			{RepoID: repo.ID, GitRef: "b..h", Agent: "test", PanelMemberIndex: 1},
		}
		synthesis := EnqueueOpts{RepoID: repo.ID, GitRef: "b..h", Agent: "test"}
		created, _, _, err := db.CreateCIPanelRun("o/r", 9, "racesha", members, synthesis)
		return created, err
	}

	const n = 2
	results := make([]bool, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // release both goroutines together to maximize contention
			results[i], errs[i] = makeRun()
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "goroutine %d", i)
	}
	assert.Equal(1, boolCount(results, true), "exactly one creator wins")
	assert.Equal(1, boolCount(results, false), "exactly one creator loses")
	// Loser created no jobs: only the winner's 2 members + 1 synthesis persist.
	assert.Equal(3, countRepoJobs(t, db, repo.ID), "only winner's jobs persist")
	assert.Equal(1, countCIPanels(t, db, "o/r", 9), "single mapping row")
}

func TestCIPanelTerminalMetricsRoundTrip(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	id := seedPanelRow(t, db, "o/r", 42, "headsha42")
	_, err := db.ExecContext(t.Context(), `UPDATE ci_pr_panels
		SET outcome = ?, first_attempt_at = '2026-07-01T00:00:00Z', attempt_count = 3
		WHERE id = ?`, PanelOutcomeReviewPosted, id)
	require.NoError(t, err)

	p, err := db.GetCIPanelByPRSHA("o/r", 42, "headsha42")
	require.NoError(t, err)
	require.NotNil(t, p.Outcome)
	assert.Equal(t, PanelOutcomeReviewPosted, *p.Outcome)
	require.NotNil(t, p.FirstAttemptAt)
	assert.True(t, p.FirstAttemptAt.Equal(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)))
	require.NotNil(t, p.AttemptCount)
	assert.Equal(t, int64(3), *p.AttemptCount)
}

func TestCIPanelTerminalMetricsNullForLegacyRows(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	seedPanelRow(t, db, "o/r", 43, "headsha43")
	p, err := db.GetCIPanelByPRSHA("o/r", 43, "headsha43")
	require.NoError(t, err)
	assert.Nil(t, p.Outcome)
	assert.Nil(t, p.FirstAttemptAt)
	assert.Nil(t, p.AttemptCount)
}

// TestCreateCIPanelRunAtomicity covers F2: a failure inside createCIPanelRunTx
// (after the mapping INSERT) rolls back fully — no orphan mapping, no orphan
// jobs. The failure is injected with failingExecer rather than a foreign-key
// violation: modernc.org/sqlite enforces foreign_keys per connection and the
// pool's later connections have it OFF, so an FK-based trigger is a false pass.
// failingExecer is pragma-independent — it forces the synthesis insert to fail.
func TestCreateCIPanelRunAtomicity(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo := createRepo(t, db, "/tmp/ci-panels-atomic")
	members := []EnqueueOpts{
		{RepoID: repo.ID, GitRef: "b..h", Agent: "test", PanelMemberIndex: 0},
		{RepoID: repo.ID, GitRef: "b..h", Agent: "test", PanelMemberIndex: 1},
	}
	synthesis := EnqueueOpts{RepoID: repo.ID, GitRef: "b..h", Agent: "test"}

	ctx := t.Context()
	// Resolve the machine id before opening the write transaction: GetMachineID
	// writes on a pooled connection, which would deadlock against the dedicated
	// BEGIN IMMEDIATE lock until the busy timeout fires.
	machineID, _ := db.GetMachineID()

	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()

	_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err)

	// Call sequence: call 1 = INSERT OR IGNORE mapping, call 2 = reserve attempt,
	// calls 3..len+2 = member inserts, call len+3 = synthesis insert. Failing on
	// the synthesis insert proves the mapping row, the reserved attempt row, AND
	// every member job row roll back together.
	failing := &failingExecer{inner: conn, failAt: len(members) + 3}
	_, _, _, err = db.createCIPanelRunTx(ctx, failing, "o/r", 11, "atomicsha", members, synthesis, machineID, time.Now())
	require.Error(t, err)
	require.ErrorContains(t, err, "insert panel synthesis")

	_, rbErr := conn.ExecContext(ctx, "ROLLBACK")
	require.NoError(t, rbErr)

	// Full rollback: no mapping row, no attempt row, and no job rows for the repo.
	assert.Equal(0, countCIPanels(t, db, "o/r", 11), "no orphan mapping")
	assert.Equal(0, countRepoJobs(t, db, repo.ID), "no orphan jobs")
	_, err = db.GetCIPanelByPRSHA("o/r", 11, "atomicsha")
	require.ErrorIs(t, err, sql.ErrNoRows)
	attempt, err := db.GetReviewAttempt("o/r", 11, "atomicsha")
	require.NoError(t, err)
	assert.Nil(attempt, "reserved attempt row rolls back with the failed run")
}

func TestMarkPanelPostedSnapshotsAttemptMetrics(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	created, err := db.ReserveReviewAttempt("o/r", 7, "headsha7", now)
	require.NoError(t, err)
	require.True(t, created)

	id := seedPanelRow(t, db, "o/r", 7, "headsha7")
	require.NoError(t, db.MarkPanelPosted(id, PanelOutcomeReviewPosted, "", ""))

	// MarkPanelPosted finalizes the attempt row and the panel row in the same
	// transaction; the attempt must be terminal before it is ever deleted.
	attempt, err := db.GetReviewAttempt("o/r", 7, "headsha7")
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.Equal(t, "done", attempt.State)

	// Closed-PR cleanup deletes attempt rows; the snapshot must survive it.
	_, err = db.DeleteReviewAttemptsForPR("o/r", 7)
	require.NoError(t, err)

	p, err := db.GetCIPanelByPRSHA("o/r", 7, "headsha7")
	require.NoError(t, err)
	require.NotNil(t, p.PostedAt)
	require.NotNil(t, p.Outcome)
	assert.Equal(t, PanelOutcomeReviewPosted, *p.Outcome)
	require.NotNil(t, p.FirstAttemptAt)
	assert.True(t, p.FirstAttemptAt.Equal(now), "got %v want %v", p.FirstAttemptAt, now)
	require.NotNil(t, p.AttemptCount)
	assert.Equal(t, int64(1), *p.AttemptCount)
}

func TestMarkPanelPostedWithoutAttemptRow(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	id := seedPanelRow(t, db, "o/r", 8, "headsha8")
	require.NoError(t, db.MarkPanelPosted(id, PanelOutcomeAbandoned, "", ""))

	p, err := db.GetCIPanelByPRSHA("o/r", 8, "headsha8")
	require.NoError(t, err)
	require.NotNil(t, p.Outcome)
	assert.Equal(t, PanelOutcomeAbandoned, *p.Outcome)
	assert.Nil(t, p.FirstAttemptAt)
	assert.Nil(t, p.AttemptCount)
}

// TestMarkPanelPostedTwiceErrorsAndPreservesFirstResult covers a stale
// posting lease (or any other double call) racing a prior successful
// MarkPanelPosted: the guarded panel UPDATE must not match a second time, so
// the second call errors instead of overwriting the already-stamped outcome/
// first_attempt_at/attempt_count/posted_at, and the attempt row set 'done' by
// the first call must stay 'done' rather than being touched again.
func TestMarkPanelPostedTwiceErrorsAndPreservesFirstResult(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	created, err := db.ReserveReviewAttempt("o/r", 9, "headsha9", now)
	require.NoError(t, err)
	require.True(t, created)

	id := seedPanelRow(t, db, "o/r", 9, "headsha9")
	require.NoError(t, db.MarkPanelPosted(id, PanelOutcomeReviewPosted, "", ""))

	first, err := db.GetCIPanelByPRSHA("o/r", 9, "headsha9")
	require.NoError(t, err)

	err = db.MarkPanelPosted(id, PanelOutcomeAbandoned, "", "")
	require.Error(t, err)
	require.ErrorContains(t, err, "not finalizable")

	second, err := db.GetCIPanelByPRSHA("o/r", 9, "headsha9")
	require.NoError(t, err)
	require.NotNil(t, second.Outcome)
	assert.Equal(t, PanelOutcomeReviewPosted, *second.Outcome, "outcome from first call survives")
	require.NotNil(t, second.FirstAttemptAt)
	require.NotNil(t, first.FirstAttemptAt)
	assert.True(t, second.FirstAttemptAt.Equal(*first.FirstAttemptAt))
	require.NotNil(t, second.AttemptCount)
	require.NotNil(t, first.AttemptCount)
	assert.Equal(t, *first.AttemptCount, *second.AttemptCount)
	require.NotNil(t, second.PostedAt)
	require.NotNil(t, first.PostedAt)
	assert.True(t, second.PostedAt.Equal(*first.PostedAt), "posted_at must not be overwritten")

	attempt, err := db.GetReviewAttempt("o/r", 9, "headsha9")
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.Equal(t, "done", attempt.State, "attempt row stays done from the first call")
}

// TestMarkPanelPostedRetiredPanelErrors covers a concurrently retired panel: a
// posting lease that finishes after MarkPanelRetired must not finalize the
// row (it has no outcome to protect its own metrics from a stale caller) and
// must not mark the attempt row done, since the panel run was abandoned by
// the retire, not completed.
func TestMarkPanelPostedRetiredPanelErrors(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	created, err := db.ReserveReviewAttempt("o/r", 10, "headsha10", now)
	require.NoError(t, err)
	require.True(t, created)

	id := seedPanelRow(t, db, "o/r", 10, "headsha10")
	require.NoError(t, db.MarkPanelRetired(id, PanelRetireReasonCanceled))

	err = db.MarkPanelPosted(id, PanelOutcomeReviewPosted, "", "")
	require.Error(t, err)
	require.ErrorContains(t, err, "not finalizable")

	panel, err := db.GetCIPanelByPRSHA("o/r", 10, "headsha10")
	require.NoError(t, err)
	assert.Nil(t, panel.Outcome, "retired panel must not be finalized")
	assert.NotNil(t, panel.RetiredAt)

	attempt, err := db.GetReviewAttempt("o/r", 10, "headsha10")
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.NotEqual(t, "done", attempt.State, "attempt must not be marked done for a retired panel")
}

// TestMarkPanelsAllowStalePost covers the quiet-hours retention flag: only
// still-active runs at other HEADs are flagged; same-HEAD, posted, retired,
// other-PR, and other-repo rows are untouched.
func TestMarkPanelsAllowStalePost(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	activeID := seedPanelRow(t, db, "o/r", 7, "old-head")
	sameHeadID := seedPanelRow(t, db, "o/r", 7, "new-head")
	postedID := seedPanelRow(t, db, "o/r", 7, "posted-head")
	require.NoError(t, db.MarkPanelPosted(postedID, PanelOutcomeReviewPosted, "", ""))
	retiredID := seedPanelRow(t, db, "o/r", 7, "retired-head")
	require.NoError(t, db.MarkPanelRetired(retiredID, PanelRetireReasonCanceled))
	otherPRID := seedPanelRow(t, db, "o/r", 8, "old-head")
	otherRepoID := seedPanelRow(t, db, "x/y", 7, "old-head")

	marked, err := db.MarkPanelsAllowStalePost("o/r", 7, "new-head")
	require.NoError(t, err)
	assert.Equal(int64(1), marked, "exactly the active other-HEAD row is flagged")

	flagged := func(id int64) bool {
		var v bool
		require.NoError(t, db.QueryRowContext(t.Context(),
			`SELECT allow_stale_post FROM ci_pr_panels WHERE id = ?`, id).Scan(&v))
		return v
	}
	assert.True(flagged(activeID), "active run at the old HEAD is flagged")
	assert.False(flagged(sameHeadID), "run at the new HEAD is untouched")
	assert.False(flagged(postedID), "posted run is untouched")
	assert.False(flagged(retiredID), "retired run is untouched")
	assert.False(flagged(otherPRID), "other PR is untouched")
	assert.False(flagged(otherRepoID), "other repo is untouched")

	row, err := db.GetCIPanelByPRSHA("o/r", 7, "old-head")
	require.NoError(t, err)
	assert.True(row.AllowStalePost, "flag round-trips through the scanner")
}

// TestMarkPanelRetiredIfStalePostDisallowed covers the atomic
// retire-unless-flagged CAS used by the stale-head posting guard.
func TestMarkPanelRetiredIfStalePostDisallowed(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	unflaggedID := seedPanelRow(t, db, "o/r", 7, "unflagged")
	retired, err := db.MarkPanelRetiredIfStalePostDisallowed(unflaggedID, PanelRetireReasonStaleHead)
	require.NoError(t, err)
	assert.True(retired, "unflagged active row is retired")
	row, err := db.GetCIPanelByPRSHA("o/r", 7, "unflagged")
	require.NoError(t, err)
	assert.NotNil(row.RetiredAt, "retired_at is set")

	flaggedID := seedPanelRow(t, db, "o/r", 7, "flagged")
	_, err = db.MarkPanelsAllowStalePost("o/r", 7, "other-head")
	require.NoError(t, err)
	retired, err = db.MarkPanelRetiredIfStalePostDisallowed(flaggedID, PanelRetireReasonStaleHead)
	require.NoError(t, err)
	assert.False(retired, "flagged row is not retired")
	row, err = db.GetCIPanelByPRSHA("o/r", 7, "flagged")
	require.NoError(t, err)
	assert.Nil(row.RetiredAt, "flagged row stays active")

	retired, err = db.MarkPanelRetiredIfStalePostDisallowed(unflaggedID, PanelRetireReasonStaleHead)
	require.NoError(t, err)
	assert.False(retired, "already-retired row is not retired again")

	postedID := seedPanelRow(t, db, "o/r", 8, "posted")
	require.NoError(t, db.MarkPanelPosted(postedID, PanelOutcomeReviewPosted, "", ""))
	retired, err = db.MarkPanelRetiredIfStalePostDisallowed(postedID, PanelRetireReasonStaleHead)
	require.NoError(t, err)
	assert.False(retired, "posted row is not retired")
}

func TestSplitPanelMemberJobKeepsSynthesisBlockedUntilHalvesFinish(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo := createRepo(t, db, "/tmp/ci-panels-split")
	members := []EnqueueOpts{{
		RepoID: repo.ID, GitRef: "b..h", Branch: "feature", CIBaseBranch: "main",
		Agent: "test", Model: "m1", ReviewType: "security", MinSeverity: "medium",
		BackupAgent: "backup", PanelName: "ci", PanelMemberName: "sec", PanelMemberIndex: 0,
		PanelMemberConfigJSON: `{"name":"sec"}`, Prompt: "whole-range prompt", PromptPrebuilt: true,
		JobType: JobTypeRange,
	}}
	synthesis := EnqueueOpts{RepoID: repo.ID, GitRef: "b..h", Agent: "test"}
	created, _, synth, err := db.CreateCIPanelRun("o/r", 9, "h", members, synthesis)
	require.NoError(t, err)
	require.True(t, created)

	claimed, err := db.ClaimJob("w1")
	require.NoError(t, err)
	require.NotNil(t, claimed)

	_, _, err = db.SplitPanelMemberJob(t.Context(), claimed, "w2", []string{"part one", "part two"}, "split reason")
	require.NoError(t, err, "a worker that does not own the job is refused without error")
	unchanged, err := db.GetJobByID(claimed.ID)
	require.NoError(t, err)
	assert.Equal(JobStatusRunning, unchanged.Status)

	split, halves, err := db.SplitPanelMemberJob(t.Context(), claimed, "w1", []string{"part one", "part two"}, "split reason")
	require.NoError(t, err)
	require.True(t, split)
	require.Len(t, halves, 2)

	original, err := db.GetJobByID(claimed.ID)
	require.NoError(t, err)
	assert.Equal(JobStatusSkipped, original.Status)
	assert.Equal("split reason", original.SkipReason)

	for i, part := range []string{"part one", "part two"} {
		half, err := db.GetJobByID(halves[i].ID)
		require.NoError(t, err)
		assert.Equal("b..h", half.GitRef)
		assert.Equal(part, half.Prompt)
		assert.True(half.PromptPrebuilt, "a half runs its part of the prompt as-is")
		assert.Equal(JobStatusQueued, half.Status)
		assert.Equal(JobTypeRange, half.JobType)
		assert.Equal(JobSourceCI, half.Source)
		assert.Equal(PanelRoleMember, half.PanelRole)
		assert.Equal(*claimed.PanelRunUUID, *half.PanelRunUUID)
		assert.Equal("sec", half.PanelMemberName)
		assert.Equal("security", half.ReviewType)
		assert.Equal("medium", half.MinSeverity)
		assert.Equal("m1", half.Model)
		assert.Equal("backup", half.BackupAgent)
		assert.Equal("feature", half.Branch)
		assert.Equal("main", half.CIBaseBranch)
	}

	require.NoError(t, db.MaybeReleasePanelSynthesis(*claimed.PanelRunUUID))
	blocked, err := db.GetJobByID(synth.ID)
	require.NoError(t, err)
	assert.True(blocked.ClaimBlocked, "synthesis waits for the halves")

	for range halves {
		half, err := db.ClaimJob("w1")
		require.NoError(t, err)
		require.NotNil(t, half)
		_, err = db.FailJob(half.ID, "w1", "done elsewhere")
		require.NoError(t, err)
	}
	require.NoError(t, db.MaybeReleasePanelSynthesis(*claimed.PanelRunUUID))
	released, err := db.GetJobByID(synth.ID)
	require.NoError(t, err)
	assert.False(released.ClaimBlocked, "synthesis runs once the halves are terminal")
}

func TestSplitPanelMemberJobRefusesCanceledRun(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		end  func(t *testing.T, db *DB, synthID int64)
	}{
		{name: "canceled synthesis", end: func(t *testing.T, db *DB, synthID int64) {
			require.NoError(t, db.CancelJob(synthID))
		}},
		{name: "retired run with finished synthesis", end: func(t *testing.T, db *DB, synthID int64) {
			_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done' WHERE id = ?`, synthID)
			require.NoError(t, err)
			panel, err := db.GetCIPanelByPRSHA("o/r", 10, "h")
			require.NoError(t, err)
			require.NoError(t, db.MarkPanelRetired(panel.ID, PanelRetireReasonSuperseded))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			testSplitPanelMemberJobRefusesEndedRun(t, tt.end)
		})
	}
}

func testSplitPanelMemberJobRefusesEndedRun(t *testing.T, end func(t *testing.T, db *DB, synthID int64)) {
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })

	repo := createRepo(t, db, "/tmp/ci-panels-split-canceled")
	created, _, synth, err := db.CreateCIPanelRun("o/r", 10, "h",
		[]EnqueueOpts{{RepoID: repo.ID, GitRef: "b..h", Agent: "test", JobType: JobTypeRange}},
		EnqueueOpts{RepoID: repo.ID, GitRef: "b..h", Agent: "test"})
	require.NoError(t, err)
	require.True(t, created)
	member, err := db.ClaimJob("w1")
	require.NoError(t, err)
	require.NotNil(t, member)
	end(t, db, synth.ID)

	split, parts, err := db.SplitPanelMemberJob(t.Context(), member, "w1", []string{"one", "two"}, "split reason")
	require.ErrorIs(t, err, ErrPanelRunCanceled)
	assert.False(split)
	assert.Empty(parts)
	still, err := db.GetJobByID(member.ID)
	require.NoError(t, err)
	assert.Equal(JobStatusRunning, still.Status, "the member's attempt is left for the worker to end")
	next, err := db.ClaimJob("w1")
	require.NoError(t, err)
	assert.Nil(next, "a canceled run gets no new members")
}
