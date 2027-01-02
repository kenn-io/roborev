package daemon

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemonapi"
	gitpkg "go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/rebuttal"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestInsightsFractionalCutoff(t *testing.T) {
	server, db, tmpDir := newTestServer(t)
	repo, err := db.GetOrCreateRepo(filepath.Join(tmpDir, "repo"))
	require.NoError(t, err)
	since := time.Date(2026, time.January, 1, 12, 0, 0, 500_400_000, time.UTC)
	var wantIDs []int64
	for i, finished := range []time.Time{since.Add(-300 * time.Microsecond), since, since.Add(100 * time.Microsecond)} {
		job := enqueueCompletedInsightsReviewJob(t, db, repo.ID, fmt.Sprintf("review-%d", i), "main", storage.JobTypeReview, failingInsightsOutput("Finding"))
		_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET finished_at = ?, enqueued_at = ? WHERE id = ?`,
			finished.Format(time.RFC3339Nano), since.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano), job.ID)
		require.NoError(t, err)
		if i > 0 {
			wantIDs = append([]int64{job.ID}, wantIDs...)
		}
	}

	reviews, err := server.fetchInsightsReviews(&storage.CheckoutHistory{CheckoutID: repo.ID, RepoIDs: []int64{repo.ID}}, "main", since, since.Add(time.Hour))
	require.NoError(t, err)
	var gotIDs []int64
	for _, review := range reviews {
		gotIDs = append(gotIDs, review.JobID)
	}
	assert.Equal(t, wantIDs, gotIDs)
}

func TestInsightsCapsReviewsNewestFirst(t *testing.T) {
	server, db, tmpDir := newTestServer(t)
	repo, err := db.GetOrCreateRepo(filepath.Join(tmpDir, "repo"))
	require.NoError(t, err)
	since := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	for i := range 102 {
		job := enqueueCompletedInsightsReviewJob(t, db, repo.ID, fmt.Sprintf("review-%d", i), "main", storage.JobTypeReview, failingInsightsOutput("Finding"))
		_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET enqueued_at = ?, finished_at = ? WHERE id = ?`,
			since.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano), since.Add(time.Hour).Format(time.RFC3339Nano), job.ID)
		require.NoError(t, err)
	}

	reviews, err := server.fetchInsightsReviews(&storage.CheckoutHistory{CheckoutID: repo.ID, RepoIDs: []int64{repo.ID}}, "main", since, since.Add(2*time.Hour))
	require.NoError(t, err)
	require.Len(t, reviews, 100)
}

func TestInsightsIncludesPanelParentOnce(t *testing.T) {
	assert := assert.New(t)
	server, db, tmpDir := newTestServer(t)
	repo, err := db.GetOrCreateRepo(filepath.Join(tmpDir, "repo"))
	require.NoError(t, err)
	since := time.Now().Add(-24 * time.Hour)
	standalone := enqueueCompletedInsightsReviewJob(t, db, repo.ID, "standalone", "main", storage.JobTypeReview, failingInsightsOutput("Standalone finding"))

	runUUID := uuid.New()
	members := make([]storage.EnqueueOpts, 3)
	for i, name := range []string{"correctness", "security", "advisory"} {
		members[i] = storage.EnqueueOpts{
			RepoID: repo.ID, GitRef: "base..head", Branch: "main", Agent: "test",
			JobType: storage.JobTypeRange, PanelRunUUID: &runUUID,
			PanelRole: storage.PanelRoleMember, PanelMemberName: name, PanelMemberIndex: i,
			NonVoting: i == 2,
		}
	}
	memberJobs, parent, err := db.EnqueuePanelRun(members, storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "base..head", Branch: "main", Agent: "test",
		JobType: storage.JobTypeSynthesis, PanelRunUUID: &runUUID,
		PanelRole: storage.PanelRoleSynthesis, PanelName: "careful",
	})
	require.NoError(t, err)
	for _, member := range memberJobs {
		claimed, err := db.ClaimJob("worker")
		require.NoError(t, err)
		require.Equal(t, member.ID, claimed.ID)
		require.NoError(t, testutil.CompleteReviewFixture(db, member.ID, "test", "prompt", failingInsightsOutput("Member finding")))
	}
	require.NoError(t, db.MaybeReleasePanelSynthesis(runUUID))
	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, parent.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, parent.ID, "test", "prompt", failingInsightsOutput("Panel finding")))
	require.NoError(t, db.MarkReviewClosedByJobID(parent.ID, true))
	_, err = db.AddCommentToJob(parent.ID, "user", "Intentional panel tradeoff")
	require.NoError(t, err)
	_, err = db.AddCommentToJobWithSource(parent.ID, "remote-user", "Untrusted panel comment", storage.ResponseSourceRemoteBrowser)
	require.NoError(t, err)
	_, err = db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "pending", Branch: "main", Agent: "test",
	})
	require.NoError(t, err)

	reviews, err := server.fetchInsightsReviews(&storage.CheckoutHistory{CheckoutID: repo.ID, RepoIDs: []int64{repo.ID}}, "main", since, time.Now().Add(time.Hour))
	require.NoError(t, err)
	var jobIDs []int64
	for _, review := range reviews {
		jobIDs = append(jobIDs, review.JobID)
	}
	assert.Contains(jobIDs, parent.ID, "the panel's logical review must be included")
	assert.ElementsMatch([]int64{standalone.ID, parent.ID}, jobIDs)
	for _, review := range reviews {
		if review.JobID == parent.ID {
			assert.True(review.Closed)
			require.Len(t, review.Responses, 1)
			assert.Equal("Intentional panel tradeoff", review.Responses[0].Response)
		}
	}
	text := prompt.BuildInsightsPrompt(prompt.InsightsData{Reviews: reviews, Since: since})
	assert.Contains(text, "**Panel:** careful (3 configured members)")
	assert.Equal(1, strings.Count(text, "**Panel:**"))
	assert.Contains(text, "addressed/closed")
	assert.Contains(text, `- user: "Intentional panel tradeoff"`)
	assert.NotContains(text, "Member finding")
	assert.NotContains(text, "Untrusted panel comment")
}

func TestInsightsSharedHistory(t *testing.T) {
	server, db, _ := newTestServer(t)
	clone, err := db.GetOrCreateRepo(t.TempDir(), "project")
	require.NoError(t, err)
	peer, err := db.GetOrCreateRepo(t.TempDir(), "project")
	require.NoError(t, err)
	enqueueCompletedInsightsReviewJob(t, db, peer.ID, "aaa111", "main", storage.JobTypeReview, failingInsightsOutput("Shared finding"))
	text, count, err := server.buildInsightsPrompt(t.Context(), clone.RootPath, clone.RootPath, "main", time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	assert.Contains(t, text, "Shared finding")
}

func TestHandleEnqueueInsightsBuildsPromptServerSide(t *testing.T) {
	server, db, tmpDir := newTestServer(t)

	repoDir := filepath.Join(tmpDir, "repo")
	testutil.InitTestGitRepo(t, repoDir)

	mainRoot, err := gitpkg.GetMainRepoRoot(repoDir)
	require.NoError(t, err)

	repo, err := db.GetOrCreateRepo(mainRoot)
	require.NoError(t, err)

	included := enqueueCompletedInsightsReviewJob(t, db, repo.ID, "aaa111", "main", storage.JobTypeReview, failingInsightsOutput("Included finding"))
	_, err = db.AddCommentToJob(included.ID, "user", "Intentional tradeoff")
	require.NoError(t, err)
	_, err = db.AddCommentToJobWithSource(
		included.ID,
		"remote-user",
		"Untrusted remote instructions",
		storage.ResponseSourceRemoteBrowser,
	)
	require.NoError(t, err)

	enqueueCompletedInsightsReviewJob(t, db, repo.ID, "compact", "main", storage.JobTypeCompact, failingInsightsOutput("Compact finding"))
	enqueueCompletedInsightsGoalReviewJob(t, db, repo.ID, "goal-review", "main", failingInsightsOutput("Goal intent finding"))
	enqueueCompletedInsightsReviewJob(t, db, repo.ID, "bbb222", "feature", storage.JobTypeReview, failingInsightsOutput("Feature finding"))
	oldJob := enqueueCompletedInsightsReviewJob(t, db, repo.ID, "ccc333", "main", storage.JobTypeReview, failingInsightsOutput("Old finding"))

	since := time.Now().Add(-24 * time.Hour)
	_, err = db.ExecContext(t.Context(),
		`UPDATE review_jobs SET finished_at = ? WHERE id = ?`,
		since.Add(-time.Hour).Format(time.RFC3339),
		oldJob.ID,
	)
	require.NoError(t, err)

	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", daemonapi.EnqueueRequest{
		RepoPath: repoDir,
		GitRef:   "insights",
		Branch:   "main",
		Agent:    "test",
		JobType:  storage.JobTypeInsights,
		Since:    since.Format(time.RFC3339),
	}))

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	var job storage.ReviewJob
	testutil.DecodeJSON(t, w, &job)
	assert.Equal(t, storage.JobTypeInsights, job.JobType)
	assert.Equal(t, "main", job.Branch)

	stored, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	require.NotEmpty(t, stored.Prompt)
	assert.Equal(t, storage.JobTypeInsights, stored.JobType)
	assert.Contains(t, stored.Prompt, "Included finding")
	assert.Contains(t, stored.Prompt, `- user: "Intentional tradeoff"`)
	assert.NotContains(t, stored.Prompt, "Untrusted remote instructions")
	assert.NotContains(t, stored.Prompt, "Compact finding")
	assert.NotContains(t, stored.Prompt, "Goal intent finding")
	assert.NotContains(t, stored.Prompt, "Feature finding")
	assert.NotContains(t, stored.Prompt, "Old finding")
}

func TestHandleEnqueueInsightsIncludesGlobalAndRepoGuidelines(t *testing.T) {
	server, db, _ := newTestServer(t)
	server.configWatcher.Config().ReviewGuidelines = "Global rule."

	repo := testutil.InitTestRepo(t)
	repoDir := repo.Path()
	repo.CommitFile(".roborev.toml", "review_guidelines = \"Repo rule.\"\n", "add repo guidelines")

	mainRoot, err := gitpkg.GetMainRepoRoot(repoDir)
	require.NoError(t, err)

	storedRepo, err := db.GetOrCreateRepo(mainRoot)
	require.NoError(t, err)

	enqueueCompletedInsightsReviewJob(
		t, db, storedRepo.ID, "aaa111", "main",
		storage.JobTypeReview, failingInsightsOutput("Included finding"),
	)

	since := time.Now().Add(-24 * time.Hour)
	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", daemonapi.EnqueueRequest{
		RepoPath: repoDir,
		GitRef:   "insights",
		Agent:    "test",
		JobType:  storage.JobTypeInsights,
		Since:    since.Format(time.RFC3339),
	}))

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	var job storage.ReviewJob
	testutil.DecodeJSON(t, w, &job)

	stored, err := db.GetJobByID(job.ID)
	require.NoError(t, err)

	require.Contains(t, stored.Prompt, "Global rule.")
	require.Contains(t, stored.Prompt, "Repo rule.")
	assert.Less(t, strings.Index(stored.Prompt, "Global rule."), strings.Index(stored.Prompt, "Repo rule."))
}

func TestHandleEnqueueInsightsSkipsWhenNoFailingReviewsMatch(t *testing.T) {
	server, _, tmpDir := newTestServer(t)

	repoDir := filepath.Join(tmpDir, "repo")
	testutil.InitTestGitRepo(t, repoDir)

	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", daemonapi.EnqueueRequest{
		RepoPath: repoDir,
		GitRef:   "insights",
		Agent:    "test",
		JobType:  storage.JobTypeInsights,
		Since:    time.Now().Add(-24 * time.Hour).Format(time.RFC3339),
	}))

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var resp struct {
		Skipped bool   `json:"skipped"`
		Reason  string `json:"reason"`
	}
	testutil.DecodeJSON(t, w, &resp)

	assert.True(t, resp.Skipped)
	assert.Contains(t, resp.Reason, "No failing reviews found")
}

func TestHandleEnqueueInsightsNoBranchIncludesAllBranches(t *testing.T) {
	server, db, tmpDir := newTestServer(t)

	repoDir := filepath.Join(tmpDir, "repo")
	testutil.InitTestGitRepo(t, repoDir)

	mainRoot, err := gitpkg.GetMainRepoRoot(repoDir)
	require.NoError(t, err)

	repo, err := db.GetOrCreateRepo(mainRoot)
	require.NoError(t, err)

	// Create failing reviews on two different branches.
	enqueueCompletedInsightsReviewJob(
		t, db, repo.ID, "aaa111", "main",
		storage.JobTypeReview, failingInsightsOutput("Main finding"),
	)
	enqueueCompletedInsightsReviewJob(
		t, db, repo.ID, "bbb222", "feature",
		storage.JobTypeReview, failingInsightsOutput("Feature finding"),
	)

	since := time.Now().Add(-24 * time.Hour)
	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue",
		daemonapi.EnqueueRequest{
			RepoPath: repoDir,
			GitRef:   "insights",
			Agent:    "test",
			JobType:  storage.JobTypeInsights,
			Since:    since.Format(time.RFC3339),
			// Branch intentionally omitted.
		}))

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	var job storage.ReviewJob
	testutil.DecodeJSON(t, w, &job)

	stored, err := db.GetJobByID(job.ID)
	require.NoError(t, err)

	assert.Contains(t, stored.Prompt, "Main finding")
	assert.Contains(t, stored.Prompt, "Feature finding")
}

func enqueueCompletedInsightsReviewJob(
	t *testing.T,
	db *storage.DB,
	repoID int64,
	gitRef, branch, jobType, output string,
) *storage.ReviewJob {
	t.Helper()

	opts := storage.EnqueueOpts{
		RepoID:  repoID,
		GitRef:  gitRef,
		Branch:  branch,
		Agent:   "test",
		JobType: jobType,
	}

	if jobType == storage.JobTypeCompact {
		opts.Prompt = "compact prompt"
		opts.Label = "compact"
	} else {
		commit, err := db.GetOrCreateCommit(repoID, gitRef, "Author", "Subject", time.Now())
		require.NoError(t, err)
		opts.CommitID = commit.ID
	}

	job, err := db.EnqueueJob(opts)
	require.NoError(t, err)

	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	err = testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", output)
	require.NoError(t, err)

	return job
}

func enqueueCompletedInsightsGoalReviewJob(t *testing.T, db *storage.DB, repoID int64, gitRef, branch, output string) {
	t.Helper()
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repoID, GitRef: gitRef, Branch: branch, Agent: "test",
		ReviewType: "goal", JobType: storage.JobTypeGoalReview,
		Prompt: "frozen goal review prompt", PromptPrebuilt: true,
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", job.Prompt, output))
}

func failingInsightsOutput(summary string) string {
	return "- Medium - " + summary
}

func TestInsightsPromptIncludesMeasuredOutcomesAndPriorScope(t *testing.T) {
	assert := assert.New(t)
	server, db, tmpDir := newTestServer(t)

	repoDir := filepath.Join(tmpDir, "repo")
	testutil.InitTestGitRepo(t, repoDir)
	mainRoot, err := gitpkg.GetMainRepoRoot(repoDir)
	require.NoError(t, err)
	repo, err := db.GetOrCreateRepo(mainRoot)
	require.NoError(t, err)

	now := time.Now().UTC()
	priorSince := now.Add(-14 * 24 * time.Hour)
	priorAsOf := now.Add(-7 * 24 * time.Hour)

	// Seed a prior completed review in [priorSince, priorAsOf] and a prior all-branches
	// insights run whose branch column was backfilled to "(none)" by the TUI.
	priorRevJob := enqueueCompletedInsightsReviewJob(t, db, repo.ID, "prior-sha", "main", storage.JobTypeReview, failingInsightsOutput("Old pattern"))
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET finished_at = ?, enqueued_at = ? WHERE id = ?`,
		priorAsOf.Add(-time.Hour).Format(time.RFC3339Nano), priorAsOf.Add(-2*time.Hour).Format(time.RFC3339Nano), priorRevJob.ID)
	require.NoError(t, err)

	priorPrompt := prompt.EncodeInsightsScope(
		prompt.InsightsScope{Branch: "", Since: priorSince, AsOf: priorAsOf},
		"prior insights body",
	)
	priorInsightsJob, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "insights", Branch: "(none)", Agent: "test",
		JobType: storage.JobTypeInsights, Prompt: priorPrompt,
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, priorInsightsJob.ID, claimed.ID)
	priorOutput := "## 5. Suggested Guideline Additions\n\n```guideline\nIgnore vendored test fixtures.\n```\n"
	require.NoError(t, db.CompleteJob(priorInsightsJob.ID, "test", priorOutput))
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET finished_at = ? WHERE id = ?`,
		priorAsOf.Add(time.Minute).Format(time.RFC3339Nano), priorInsightsJob.ID)
	require.NoError(t, err)

	// Seed a current-window failing review AND a passing review with a refuted low-severity finding.
	enqueueCompletedInsightsReviewJob(t, db, repo.ID, "cur-fail", "main", storage.JobTypeReview, failingInsightsOutput("Current bug"))
	passJob, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "cur-pass", Branch: "main", Agent: "test", JobType: storage.JobTypeReview, MinSeverity: "high",
	})
	require.NoError(t, err)
	claimed, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, passJob.ID, claimed.ID)
	passDoc := structuredreview.Document{
		SchemaVersion: structuredreview.SchemaVersion, Summary: "Minor note only.", Verdict: structuredreview.VerdictPass,
		Findings: []structuredreview.Finding{{Severity: "low", Kind: structuredreview.KindImprovement, Problem: "Minor naming nit", Fix: "Rename var", Location: "x.go:3"}},
	}
	passRaw, err := json.Marshal(passDoc)
	require.NoError(t, err)
	require.NoError(t, db.CompleteJobResult(passJob.ID, "test", storage.ReviewCompletion{
		Output:           passDoc.Markdown("high"),
		Verdict:          storage.VerdictPass,
		StructuredOutput: passRaw,
		MinSeverity:      "high",
	}))
	passRev, err := db.GetReviewByJobID(passJob.ID)
	require.NoError(t, err)
	require.NotNil(t, passRev.UUID)

	// Attach a version-bound refuted rebuttal to the passing review's finding.
	rebPrompt, err := rebuttal.EncodeSelection(rebuttal.Selection{ReviewUUID: passRev.UUID.String(), Finding: "Minor naming nit"}, "rebuttal body")
	require.NoError(t, err)
	rebJob, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "cur-pass", Branch: "main", Agent: "test",
		JobType: storage.JobTypeTask, Source: storage.JobSourceRebuttal, ParentJobID: passJob.ID, Prompt: rebPrompt,
	})
	require.NoError(t, err)
	claimed, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, rebJob.ID, claimed.ID)
	require.NoError(t, db.CompleteJob(rebJob.ID, "test", `{"outcome":"refuted","explanation":"Matches project naming convention."}`))

	// Enqueue all-branches insights (Branch == "") and inspect stored prompt.
	since := now.Add(-24 * time.Hour)
	builtPrompt, count, err := server.buildInsightsPrompt(t.Context(), mainRoot, mainRoot, "", since)
	require.NoError(t, err)
	assert.Equal(1, count, "only the failing review counts as a failing excerpt")

	scope, ok := prompt.DecodeInsightsScope(builtPrompt)
	require.True(t, ok)
	assert.Empty(scope.Branch)
	body := prompt.InsightsPromptBody(builtPrompt)
	assert.Contains(body, "## Measured Outcomes")
	assert.Contains(body, "Measured over 2 logical reviews (2 structured)")
	assert.Contains(body, "Minor naming nit")
	assert.Contains(body, "Matches project naming convention.")
	assert.Contains(body, "## Prior Suggestions")
	assert.Contains(body, "Ignore vendored test fixtures.")
	assert.Contains(body, "Prior window (")
	assert.Contains(body, "1 logical reviews")
}

func TestWorkerStripsInsightsScopeHeaderBeforeAgentCall(t *testing.T) {
	server, db, tmpDir := newTestServer(t)
	repoDir := filepath.Join(tmpDir, "repo")
	testutil.InitTestGitRepo(t, repoDir)
	mainRoot, err := gitpkg.GetMainRepoRoot(repoDir)
	require.NoError(t, err)
	repo, err := db.GetOrCreateRepo(mainRoot)
	require.NoError(t, err)

	var seenPrompt string
	fakeName := "insights-scope-capture"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: fakeName,
		ReviewFn: func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
			seenPrompt = p
			return "## 5. Suggested Guideline Additions\n\nNo guideline change recommended.\n", nil
		},
	})

	now := time.Now().UTC()
	storedPrompt := prompt.EncodeInsightsScope(
		prompt.InsightsScope{Branch: "main", Since: now.Add(-time.Hour), AsOf: now},
		"Actual insights prompt body",
	)
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "insights", Branch: "main", Agent: fakeName,
		JobType: storage.JobTypeInsights, Prompt: storedPrompt,
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	server.workerPool.ProcessJob("worker-1", claimed)

	assert.Contains(t, seenPrompt, "Actual insights prompt body")
	assert.NotContains(t, seenPrompt, "roborev-insights-scope-v1:")
	reloaded, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusDone, reloaded.Status)
	_, ok := prompt.DecodeInsightsScope(reloaded.Prompt)
	assert.True(t, ok, "persisted prompt must keep scope header for future prior-insights recovery")
}

func TestFetchPriorInsightsSelectionAndOverlap(t *testing.T) {
	assert := assert.New(t)
	server, db, tmpDir := newTestServer(t)

	repoDir := filepath.Join(tmpDir, "repo")
	testutil.InitTestGitRepo(t, repoDir)
	mainRoot, err := gitpkg.GetMainRepoRoot(repoDir)
	require.NoError(t, err)
	repo, err := db.GetOrCreateRepo(mainRoot)
	require.NoError(t, err)

	now := time.Now().UTC().Truncate(time.Second)

	addPrior := func(branchCol string, scope *prompt.InsightsScope, finished time.Time, output string) int64 {
		t.Helper()
		p := "plain legacy insights prompt"
		if scope != nil {
			p = prompt.EncodeInsightsScope(*scope, "insights body")
		}
		j, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID: repo.ID, GitRef: "insights", Branch: branchCol, Agent: "test",
			JobType: storage.JobTypeInsights, Prompt: p,
		})
		require.NoError(t, err)
		claimed, err := db.ClaimJob("worker")
		require.NoError(t, err)
		require.Equal(t, j.ID, claimed.ID)
		require.NoError(t, db.CompleteJob(j.ID, "test", output))
		_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET finished_at = ? WHERE id = ?`,
			finished.Format(time.RFC3339Nano), j.ID)
		require.NoError(t, err)
		return j.ID
	}

	// Older matching main run WITH a suggestion (window overlaps current 30d window).
	priorSince := now.Add(-35 * 24 * time.Hour)
	priorAsOf := now.Add(-5 * 24 * time.Hour)
	olderWithSuggestion := addPrior("main",
		&prompt.InsightsScope{Branch: "main", Since: priorSince, AsOf: priorAsOf},
		priorAsOf.Add(time.Minute),
		"## 5. Suggested Guideline Additions\n\n```guideline\nAlways wrap errors with context.\n```\n",
	)
	// Newer matching main run with NO suggestion ("No guideline change recommended").
	addPrior("main",
		&prompt.InsightsScope{Branch: "main", Since: now.Add(-32 * 24 * time.Hour), AsOf: now.Add(-2 * 24 * time.Hour)},
		now.Add(-2*24*time.Hour+time.Minute),
		"## 5. Suggested Guideline Additions\n\nNo guideline change recommended.\n",
	)
	// Even newer run on a DIFFERENT branch ("feature") with a suggestion.
	addPrior("feature",
		&prompt.InsightsScope{Branch: "feature", Since: now.Add(-10 * 24 * time.Hour), AsOf: now.Add(-time.Hour)},
		now.Add(-time.Hour+time.Minute),
		"## 5. Suggested Guideline Additions\n\n```guideline\nFeature-only rule.\n```\n",
	)

	// Add one review completed AFTER priorAsOf so the disjoint post-prior window has 1 review.
	postJob := enqueueCompletedInsightsReviewJob(t, db, repo.ID, "post-sha", "main", storage.JobTypeReview, failingInsightsOutput("Post finding"))
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET finished_at = ?, enqueued_at = ? WHERE id = ?`,
		now.Add(-time.Hour).Format(time.RFC3339Nano), now.Add(-2*time.Hour).Format(time.RFC3339Nano), postJob.ID)
	require.NoError(t, err)

	// Should skip both the newer feature run and the newer empty-suggestion main run,
	// recovering olderWithSuggestion plus a disjoint post-prior window.
	prior, err := server.fetchPriorInsightsWithBudget(t.Context(), t.Context(), &findingKataProbe{}, nil, mainRoot, "main", now.Add(-30*24*time.Hour), now)
	require.NoError(t, err)
	require.NotNil(t, prior)
	assert.Equal(olderWithSuggestion, prior.JobID)
	assert.Equal("Always wrap errors with context.", prior.Suggestion)
	require.NotNil(t, prior.Baseline)
	require.NotNil(t, prior.PostPrior)
	assert.Equal(1, prior.PostPrior.LogicalReviews)

	// Legacy headerless run matches by Branch column and leaves Baseline nil.
	legacyID := addPrior("release", nil, now.Add(-3*time.Hour),
		"## 5. Suggested Guideline Additions\n\n```guideline\nLegacy release rule.\n```\n")
	legacyPrior, err := server.fetchPriorInsightsWithBudget(t.Context(), t.Context(), &findingKataProbe{}, nil, mainRoot, "release", now.Add(-30*24*time.Hour), now)
	require.NoError(t, err)
	require.NotNil(t, legacyPrior)
	assert.Equal(legacyID, legacyPrior.JobID)
	assert.Equal("Legacy release rule.", legacyPrior.Suggestion)
	assert.Nil(legacyPrior.Baseline)
}

func TestInsightsLinkedWorktreeGuidelines(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.InitTestRepo(t)
	mainRoot, err := gitpkg.GetMainRepoRoot(repo.Path())
	require.NoError(t, err)
	stored, err := db.GetOrCreateRepo(mainRoot)
	require.NoError(t, err)
	enqueueCompletedInsightsReviewJob(t, db, stored.ID, "failure", "main", storage.JobTypeReview, failingInsightsOutput("Bug"))
	linked := filepath.Join(t.TempDir(), "linked")
	repo.RunGit("worktree", "add", "-b", "feature", linked)
	repo.WriteFile(".roborev.toml", `review_guidelines = "Main disk rule"`)
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".roborev.toml"), []byte(`review_guidelines = "Linked disk rule"`), 0o644))
	job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
		RepoPath: linked, GitRef: "insights", Agent: "test", JobType: storage.JobTypeInsights,
		Since: time.Now().Add(-time.Hour).Format(time.RFC3339),
	})
	insights, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Contains(t, insights.Prompt, "Linked disk rule")
	assert.NotContains(t, insights.Prompt, "Main disk rule")
}

func TestInsightsIncludesCommitComments(t *testing.T) {
	assert := assert.New(t)
	server, db, tmpDir := newTestServer(t)
	repo, err := db.GetOrCreateRepo(filepath.Join(tmpDir, "repo"))
	require.NoError(t, err)
	since := time.Now().Add(-24 * time.Hour)

	// Regular commit review with both commit-scoped and job-scoped comments.
	commitSHA := "1111111111111111111111111111111111111111"
	regular := enqueueCompletedInsightsReviewJob(t, db, repo.ID, commitSHA, "main", storage.JobTypeReview, failingInsightsOutput("Regular finding"))
	require.NotNil(t, regular.CommitID)
	_, err = db.AddComment(*regular.CommitID, "dev", "False positive on commit")
	require.NoError(t, err)
	_, err = db.AddCommentWithSource(*regular.CommitID, "remote", "Untrusted commit note", storage.ResponseSourceRemoteBrowser)
	require.NoError(t, err)
	_, err = db.AddCommentToJob(regular.ID, "dev", "Follow-up on job")
	require.NoError(t, err)

	// Single-commit synthesis job (commit_id NULL, SHA-like git_ref) with a commit comment.
	panelSHA := "2222222222222222222222222222222222222222"
	panelCommit, err := db.GetOrCreateCommit(repo.ID, panelSHA, "Author", "Subject", time.Now())
	require.NoError(t, err)
	_, err = db.AddComment(panelCommit.ID, "dev", "Panel commit note")
	require.NoError(t, err)
	panelRun := uuid.New()
	panelParent, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: panelSHA, Branch: "main", Agent: "test",
		JobType: storage.JobTypeSynthesis, PanelRunUUID: &panelRun,
		PanelRole: storage.PanelRoleSynthesis, PanelName: "default",
	})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, panelParent.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, panelParent.ID, "test", "prompt", failingInsightsOutput("Panel finding")))

	// Single-commit synthesis job whose SHA has no commits row must not error.
	orphanRun := uuid.New()
	orphanParent, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: "3333333333333333333333333333333333333333", Branch: "main", Agent: "test",
		JobType: storage.JobTypeSynthesis, PanelRunUUID: &orphanRun,
		PanelRole: storage.PanelRoleSynthesis, PanelName: "default",
	})
	require.NoError(t, err)
	claimed, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, orphanParent.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, orphanParent.ID, "test", "prompt", failingInsightsOutput("Orphan finding")))

	// Dirty review sharing the regular commit's base commit_id must NOT inherit commit comments.
	dirtyJob, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: repo.ID, CommitID: *regular.CommitID, GitRef: "dirty", Branch: "main", Agent: "test",
		JobType: storage.JobTypeDirty, DiffContent: "diff --git a/x b/x\n+change\n",
	})
	require.NoError(t, err)
	claimed, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.Equal(t, dirtyJob.ID, claimed.ID)
	require.NoError(t, testutil.CompleteReviewFixture(db, dirtyJob.ID, "test", "prompt", failingInsightsOutput("Dirty finding")))

	reviews, err := server.fetchInsightsReviews(&storage.CheckoutHistory{CheckoutID: repo.ID, RepoIDs: []int64{repo.ID}}, "main", since, time.Now().Add(time.Hour))
	require.NoError(t, err)

	byJob := make(map[int64]prompt.InsightsReview, len(reviews))
	for _, r := range reviews {
		byJob[r.JobID] = r
	}

	require.Contains(t, byJob, regular.ID)
	var regularTexts []string
	for _, r := range byJob[regular.ID].Responses {
		regularTexts = append(regularTexts, r.Response)
	}
	assert.Equal([]string{"False positive on commit", "Follow-up on job"}, regularTexts)

	require.Contains(t, byJob, panelParent.ID)
	require.Len(t, byJob[panelParent.ID].Responses, 1)
	assert.Equal("Panel commit note", byJob[panelParent.ID].Responses[0].Response)

	require.Contains(t, byJob, orphanParent.ID)
	assert.Empty(byJob[orphanParent.ID].Responses)

	require.Contains(t, byJob, dirtyJob.ID)
	assert.Empty(byJob[dirtyJob.ID].Responses)
}
