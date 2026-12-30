package storage

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJobCounts(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repo := createRepo(t, db, "/tmp/test-repo")

	for i := range 3 {
		sha := fmt.Sprintf("queued%d", i)
		commit := createCommit(t, db, repo.ID, sha)
		enqueueJob(t, db, repo.ID, commit.ID, sha)
	}

	commit := createCommit(t, db, repo.ID, "done1")
	job := enqueueJob(t, db, repo.ID, commit.ID, "done1")
	_, _ = db.ClaimJob("drain1")
	_, _ = db.ClaimJob("drain2")
	_, _ = db.ClaimJob("drain3")
	claimed, _ := db.ClaimJob("w1")
	if claimed != nil {
		assert.Equal(t, claimed.ID, job.ID)
		completeReviewFixture(db, claimed.ID, "codex", "p", "o")
	}

	commit2 := createCommit(t, db, repo.ID, "fail1")
	enqueueJob(t, db, repo.ID, commit2.ID, "fail1")
	claimed2, _ := db.ClaimJob("w2")
	if claimed2 != nil {
		db.FailJob(claimed2.ID, "", "err")
	}

	queued, running, done, failed, _, _, _, _, err := db.GetJobCounts()
	require.NoError(t, err, "GetJobCounts failed: %v")

	assert.Equal(t, 0, queued)
	assert.Equal(t, 3, running)
	assert.Equal(t, 1, done)
	assert.Equal(t, 1, failed)
}

func TestListStalledJobIDs(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	repo, _, _ := createJobChain(t, db, "/tmp/test-repo", "recent1")
	_, _ = db.ClaimJob("worker-1")

	ids, err := db.ListStalledJobIDs(30 * time.Minute)
	require.NoError(t, err, "ListStalledJobIDs failed: %v")

	assert.Empty(t, ids)

	commit2 := createCommit(t, db, repo.ID, "stalled1")
	job2 := enqueueJob(t, db, repo.ID, commit2.ID, "stalled1")
	backdateJobStart(t, db, job2.ID, 1*time.Hour)

	ids, err = db.ListStalledJobIDs(30 * time.Minute)
	require.NoError(t, err, "ListStalledJobIDs failed: %v")

	assert.Equal(t, []int64{job2.ID}, ids)

	commit3 := createCommit(t, db, repo.ID, "stalled2")
	job3 := enqueueJob(t, db, repo.ID, commit3.ID, "stalled2")

	tzMinus7 := time.FixedZone("UTC-7", -7*60*60)
	backdateJobStartWithOffset(t, db, job3.ID, 1*time.Hour, tzMinus7)

	ids, err = db.ListStalledJobIDs(30 * time.Minute)
	require.NoError(t, err, "ListStalledJobIDs failed: %v")

	assert.Equal(t, []int64{job2.ID, job3.ID}, ids)

	ids, err = db.ListStalledJobIDs(2 * time.Hour)
	require.NoError(t, err, "ListStalledJobIDs failed: %v")

	assert.Empty(t, ids)
}

func TestEscapeLike(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input string
		want  string
	}{
		{"plain", "plain"},
		{"100%", "100!%"},
		{"under_score", "under!_score"},
		{"has!bang", "has!!bang"},
		{`C:\Users\foo`, `C:\Users\foo`},
		{"combo!_%", "combo!!!_!%"},
	}
	for _, tt := range tests {
		got := EscapeLike(tt.input)
		assert.Equal(t, tt.want, got, "escapeLike(%q) = %q, want %q", tt.input, got, tt.want)

	}
}
