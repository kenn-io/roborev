package daemon

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/pgsync"
	"go.kenn.io/roborev/internal/testutil"
)

func TestSharedRepositoryHistory(t *testing.T) {
	server, db, _ := newTestServer(t)
	ctx := t.Context()
	const origin = "https://example.com/team/widgets.git"
	a, err := db.GetOrCreateRepo(t.TempDir(), origin, "remote")
	require.NoError(t, err)
	fresh := testutil.NewGitRepo(t)
	fresh.Run("remote", "add", "origin", "git@example.com:team/widgets.git")
	sha := fresh.CommitFile("shared.txt", "text", "shared")
	first := testutil.CreateCompletedReview(t, db, a.ID, sha, "test", "first attempt")
	fallback := false
	lookup := func(path string, want int64) {
		t.Helper()
		result, err := server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: sha, Repo: path, RangeFallback: fallback})
		require.NoError(t, err)
		assert.Equal(t, want, result.Body.JobID)
		list, err := server.humaListJobs(ctx, &daemonapi.ListJobsInput{ID: -1, Repo: []string{path}, SharedHistory: true, GitRef: sha, RangeFallback: fallback})
		require.NoError(t, err)
		require.NotEmpty(t, list.Body.Jobs)
		assert.Equal(t, want, list.Body.Jobs[0].ID)
	}
	lookup(fresh.Root, first.ID)
	b, err := db.GetOrCreateRepo(fresh.Root, "git@example.com:team/widgets.git", "remote")
	require.NoError(t, err)
	_, duplicate, err := db.EnqueuePostCommitJob(ctx, storage.EnqueueOpts{RepoID: b.ID, GitRef: sha, JobType: storage.JobTypeReview, Agent: "test"})
	require.NoError(t, err)
	require.True(t, duplicate)
	second := testutil.CreateCompletedReview(t, db, b.ID, sha, "test", "second attempt")
	fork, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/fork/widgets.git", "remote")
	require.NoError(t, err)
	third := testutil.CreateCompletedReview(t, db, fork.ID, sha, "test", "fork attempt")
	lookup(a.RootPath, second.ID)
	lookup(b.RootPath, second.ID)
	lookup(fork.RootPath, third.ID)
	localA, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	localB, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	localJob := testutil.CreateCompletedReview(t, db, localA.ID, sha, "test", "only in the first local repository")
	lookup(localA.RootPath, localJob.ID)
	_, err = server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: sha, Repo: localB.RootPath})
	require.Error(t, err)
	lookup(b.RootPath, second.ID)
	byID, err := server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: first.ID, Repo: fork.RootPath})
	require.NoError(t, err)
	assert.Equal(t, first.ID, byID.Body.JobID)

	rangeReview := func() int64 {
		t.Helper()
		ranged, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: a.ID, GitRef: "base.." + sha, JobType: storage.JobTypeRange, Agent: "test"})
		require.NoError(t, err)
		_, err = db.ClaimJob("worker")
		require.NoError(t, err)
		require.NoError(t, testutil.CompleteReviewFixture(db, ranged.ID, "worker", "prompt", "range review"))
		return ranged.ID
	}
	rangeReview()
	fallback = true
	lookup(b.RootPath, second.ID)
	lookup(fork.RootPath, third.ID)

	sha = fresh.CommitFile("next.txt", "next", "next")
	testutil.CreateCompletedReview(t, db, fork.ID, sha, "test", "fork only")
	lookup(b.RootPath, rangeReview())
	_, err = server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: sha, Repo: b.RootPath})
	require.Error(t, err)
	list, err := server.humaListJobs(ctx, &daemonapi.ListJobsInput{ID: -1, Repo: []string{b.RootPath}, SharedHistory: true, GitRef: sha})
	require.NoError(t, err)
	assert.Empty(t, list.Body.Jobs)
}

func TestFreshCloneFindsExactLegacyHistory(t *testing.T) {
	server, db, _ := newTestServer(t)
	ctx := t.Context()
	const origin = "https://example.com/team/widgets.git"
	fresh := testutil.NewGitRepo(t)
	fresh.AddRemote("origin", origin)
	sha := fresh.CommitFile("shared.txt", "text", "shared")

	legacy, err := pgsync.GetOrCreateRepoByIdentity(db, origin, "")
	require.NoError(t, err)
	want := testutil.CreateCompletedReview(t, db, legacy, sha, "test", "synced")
	other, err := pgsync.GetOrCreateRepoByIdentity(db, "git@example.com:team/widgets.git", "")
	require.NoError(t, err)
	testutil.CreateCompletedReview(t, db, other, sha, "test", "unknown SSH identity")
	explicit, err := db.GetOrCreateRepo(t.TempDir(), origin, "explicit")
	require.NoError(t, err)
	testutil.CreateCompletedReview(t, db, explicit.ID, sha, "test", "explicit identity")

	lookup := func() {
		t.Helper()
		list, err := server.humaListJobs(ctx, &daemonapi.ListJobsInput{ID: -1, Repo: []string{fresh.Root}, SharedHistory: true, GitRef: sha})
		require.NoError(t, err)
		if assert.Len(t, list.Body.Jobs, 1) {
			assert.Equal(t, want.ID, list.Body.Jobs[0].ID)
		}
		review, err := server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: sha, Repo: fresh.Root})
		if assert.NoError(t, err) {
			assert.Equal(t, want.ID, review.Body.JobID)
		}
	}
	lookup()
	_, err = db.GetRepoByPath(fresh.Root)
	require.ErrorIs(t, err, sql.ErrNoRows)
	owner, err := db.GetRepoByID(legacy)
	require.NoError(t, err)
	assert.Empty(t, owner.IdentitySource)

	_, err = db.GetOrCreateRepo(fresh.Root, origin, "remote")
	require.NoError(t, err)
	lookup()
}

func TestPatchIDFallbackLookupAcrossClonesAndReset(t *testing.T) {
	server, db, _ := newTestServer(t)
	ctx := t.Context()
	const origin = "https://example.com/team/widgets.git"

	// Create two clones sharing the same origin identity and starting history.
	cloneA := testutil.NewGitRepo(t)
	cloneA.AddRemote("origin", origin)
	cloneA.CommitFile("base.txt", "base\n", "base")
	cloneA.Run("checkout", "-b", "feature")
	oldSHA := cloneA.CommitFile("feature.txt", "feature change\n", "add feature")
	patchID := git.GetPatchID(cloneA.Root, oldSHA)
	require.NotEmpty(t, patchID)

	cloneB := testutil.NewGitRepo(t)
	cloneB.AddRemote("origin", origin)
	cloneB.CommitFile("base.txt", "base\n", "base")
	cloneB.CommitFile("main2.txt", "advance main\n", "advance main")
	cloneB.Run("checkout", "-b", "feature")
	rebasedSHA := cloneB.CommitFile("feature.txt", "feature change\n", "add feature")
	require.NotEqual(t, oldSHA, rebasedSHA)
	require.Equal(t, patchID, git.GetPatchID(cloneB.Root, rebasedSHA))

	repoA, err := db.GetOrCreateRepo(cloneA.Root, origin, "remote")
	require.NoError(t, err)
	_, err = db.GetOrCreateRepo(cloneB.Root, origin, "remote")
	require.NoError(t, err)

	// Fork with different identity must not match via patch-id fallback.
	fork := testutil.NewGitRepo(t)
	fork.AddRemote("origin", "https://example.com/fork/widgets.git")
	fork.CommitFile("base.txt", "base\n", "base")
	forkSHA := fork.CommitFile("feature.txt", "feature change\n", "add feature")
	require.Equal(t, patchID, git.GetPatchID(fork.Root, forkSHA))
	_, err = db.GetOrCreateRepo(fork.Root, "https://example.com/fork/widgets.git", "remote")
	require.NoError(t, err)

	// Seed a completed review on cloneA for oldSHA with its patch-id.
	jobA, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:  repoA.ID,
		GitRef:  oldSHA,
		Branch:  "feature",
		JobType: storage.JobTypeReview,
		Agent:   "test",
		PatchID: patchID,
	})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, jobA.ID, "worker", "prompt", "review output"))

	// cloneB (rebased onto main2 -> rebasedSHA) finds cloneA's review via patch-id fallback.
	revB, err := server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: rebasedSHA, Repo: cloneB.Root})
	require.NoError(t, err)
	assert.Equal(t, jobA.ID, revB.Body.JobID)

	listB, err := server.humaListJobs(ctx, &daemonapi.ListJobsInput{ID: -1, Repo: []string{cloneB.Root}, SharedHistory: true, GitRef: rebasedSHA})
	require.NoError(t, err)
	require.Len(t, listB.Body.Jobs, 1)
	assert.Equal(t, jobA.ID, listB.Body.Jobs[0].ID)

	// Fork with a different repository identity must not find cloneA's review.
	_, err = server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: forkSHA, Repo: fork.Root})
	require.Error(t, err)

	// If rebasedSHA gets its own queued (unreviewed) job, lookup must NOT
	// return oldSHA's review behind the pending job.
	repoB, err := db.GetRepoByPath(cloneB.Root)
	require.NoError(t, err)
	_, err = db.EnqueueJob(storage.EnqueueOpts{
		RepoID:  repoB.ID,
		GitRef:  rebasedSHA,
		Branch:  "feature",
		JobType: storage.JobTypeReview,
		Agent:   "test",
		PatchID: patchID,
	})
	require.NoError(t, err)
	_, err = server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: rebasedSHA, Repo: cloneB.Root})
	require.Error(t, err)
}

func TestPatchIDLookupRejectsOptionShapedRef(t *testing.T) {
	server, db, _ := newTestServer(t)
	ctx := t.Context()

	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a\n", "base")
	_, err := db.GetOrCreateRepo(repo.Root, "", "")
	require.NoError(t, err)

	sentinel := filepath.Join(t.TempDir(), "should-not-exist")
	optionRef := "--output=" + sentinel

	assert.Empty(t, git.GetPatchID(repo.Root, optionRef))
	_, err = server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: optionRef, Repo: repo.Root})
	require.Error(t, err)

	listResp, err := server.humaListJobs(ctx, &daemonapi.ListJobsInput{
		ID:            -1,
		Repo:          []string{repo.Root},
		SharedHistory: true,
		GitRef:        optionRef,
	})
	require.NoError(t, err)
	assert.Empty(t, listResp.Body.Jobs)

	_, statErr := os.Stat(sentinel)
	assert.True(t, os.IsNotExist(statErr), "option-shaped ref must not create %s", sentinel)
}

func TestPatchIDFallbackExcludesCustomPromptAndRespectsExactFilters(t *testing.T) {
	server, db, _ := newTestServer(t)
	ctx := t.Context()

	repo := testutil.NewGitRepo(t)
	repo.CommitFile("base.txt", "base\n", "base")
	repo.Run("checkout", "-b", "feature")
	oldSHA := repo.CommitFile("feature.txt", "feature change\n", "add feature")
	patchID := git.GetPatchID(repo.Root, oldSHA)
	require.NotEmpty(t, patchID)

	repo.Run("checkout", "main")
	repo.CommitFile("main2.txt", "advance\n", "advance main")
	repo.Run("checkout", "feature")
	repo.Run("rebase", "main")
	rebasedSHA := repo.HeadSHA()
	require.NotEqual(t, oldSHA, rebasedSHA)
	require.Equal(t, patchID, git.GetPatchID(repo.Root, rebasedSHA))

	dbRepo, err := db.GetOrCreateRepo(repo.Root, "", "")
	require.NoError(t, err)

	// Seed a custom-prompt review on oldSHA with matching patch_id.
	promptJob, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:  dbRepo.ID,
		GitRef:  oldSHA,
		Branch:  "feature",
		JobType: storage.JobTypeReview,
		Source:  storage.JobSourceReviewPrompt,
		Agent:   "test",
		PatchID: patchID,
	})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, promptJob.ID, "worker", "custom prompt", "custom output"))

	// Exact SHA still finds the custom-prompt review.
	exactRev, err := server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: oldSHA, Repo: repo.Root})
	require.NoError(t, err)
	assert.Equal(t, promptJob.ID, exactRev.Body.JobID)

	// Patch-id fallback must NOT return the custom-prompt review for rebasedSHA.
	_, err = server.humaGetReview(ctx, &daemonapi.GetReviewInput{JobID: -1, SHA: rebasedSHA, Repo: repo.Root})
	require.Error(t, err)
	listPrompt, err := server.humaListJobs(ctx, &daemonapi.ListJobsInput{
		ID:            -1,
		Repo:          []string{repo.Root},
		SharedHistory: true,
		GitRef:        rebasedSHA,
	})
	require.NoError(t, err)
	assert.Empty(t, listPrompt.Body.Jobs)

	// Now seed a normal completed review on oldSHA, plus a queued job on rebasedSHA.
	normalJob, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:  dbRepo.ID,
		GitRef:  oldSHA,
		Branch:  "feature",
		JobType: storage.JobTypeReview,
		Agent:   "test",
		PatchID: patchID,
	})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, normalJob.ID, "worker", "prompt", "normal output"))

	_, err = db.EnqueueJob(storage.EnqueueOpts{
		RepoID:  dbRepo.ID,
		GitRef:  rebasedSHA,
		Branch:  "feature",
		JobType: storage.JobTypeReview,
		Agent:   "test",
		PatchID: patchID,
	})
	require.NoError(t, err)

	// Filtering exact rebasedSHA by status=done must NOT fall back to oldSHA's done review.
	filteredDone, err := server.humaListJobs(ctx, &daemonapi.ListJobsInput{
		ID:            -1,
		Repo:          []string{repo.Root},
		SharedHistory: true,
		GitRef:        rebasedSHA,
		Status:        "done",
	})
	require.NoError(t, err)
	assert.Empty(t, filteredDone.Body.Jobs)

	// Exhausted offset on exact rebasedSHA must NOT fall back to oldSHA either.
	pastOffset, err := server.humaListJobs(ctx, &daemonapi.ListJobsInput{
		ID:            -1,
		Repo:          []string{repo.Root},
		SharedHistory: true,
		GitRef:        rebasedSHA,
		Limit:         10,
		Offset:        1,
	})
	require.NoError(t, err)
	assert.Empty(t, pastOffset.Body.Jobs)
}

func TestRemapUpgradesLegacyStablePatchIDAndRejectsWhitespaceEdit(t *testing.T) {
	server, db, _ := newTestServer(t)
	ctx := t.Context()

	repo := testutil.NewGitRepo(t)
	repo.CommitFile("base.txt", "base\n", "base")
	repo.Run("checkout", "-b", "feature")
	oldSHA := repo.CommitFile("code.py", "def f():\n    return 1\n", "add python")
	stablePatchID := git.GetStablePatchID(repo.Root, oldSHA)
	verbatimPatchID := git.GetPatchID(repo.Root, oldSHA)
	require.NotEmpty(t, stablePatchID)
	require.NotEmpty(t, verbatimPatchID)

	dbRepo, err := db.GetOrCreateRepo(repo.Root, "", "")
	require.NoError(t, err)

	// Seed a legacy review whose stored patch_id used --stable.
	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:  dbRepo.ID,
		GitRef:  oldSHA,
		Branch:  "feature",
		JobType: storage.JobTypeReview,
		Agent:   "test",
		PatchID: stablePatchID,
	})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "worker", "prompt", "LGTM"))

	// Create a whitespace-changed rewrite first (same --stable, different --verbatim on Git 2.39+).
	if git.UsesVerbatimPatchID() {
		repo.Run("checkout", "-b", "ws-edit", "main")
		wsSHA := repo.CommitFile("code.py", "def f():\n  return 1\n", "add python indent")
		require.Equal(t, stablePatchID, git.GetStablePatchID(repo.Root, wsSHA))
		require.NotEqual(t, verbatimPatchID, git.GetPatchID(repo.Root, wsSHA))

		wsResp, err := server.humaRemap(ctx, &daemonapi.RemapInput{
			Body: daemonapi.RemapRequest{
				RepoPath: repo.Root,
				Mappings: []daemonapi.RemapMapping{{
					OldSHA:    oldSHA,
					NewSHA:    wsSHA,
					PatchID:   stablePatchID,
					Author:    "Test Author",
					Subject:   "add python indent",
					Timestamp: "2026-01-01T00:00:00Z",
				}},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, 0, wsResp.Body.Remapped)
		assert.Equal(t, 1, wsResp.Body.Skipped)
	}

	// Now do a clean rebase and remap with verbatim patch_id: legacy --stable row must remap and upgrade.
	repo.Run("checkout", "main")
	repo.CommitFile("main2.txt", "main2\n", "advance main")
	repo.Run("checkout", "feature")
	repo.Run("rebase", "main")
	newSHA := repo.HeadSHA()
	require.Equal(t, verbatimPatchID, git.GetPatchID(repo.Root, newSHA))

	resp, err := server.humaRemap(ctx, &daemonapi.RemapInput{
		Body: daemonapi.RemapRequest{
			RepoPath: repo.Root,
			Mappings: []daemonapi.RemapMapping{{
				OldSHA:    oldSHA,
				NewSHA:    newSHA,
				PatchID:   verbatimPatchID,
				Author:    "Test Author",
				Subject:   "add python",
				Timestamp: "2026-01-01T00:00:00Z",
			}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, resp.Body.Remapped)

	updated, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, newSHA, updated.GitRef)
	assert.Equal(t, verbatimPatchID, updated.PatchID)
}
