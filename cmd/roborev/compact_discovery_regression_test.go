package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/structuredreview"
)

type compactDiscoveryAgent struct{ agent.FakeAgent }

func (a *compactDiscoveryAgent) SupportsReadOnlyReview() bool { return true }
func (a *compactDiscoveryAgent) WithAgentic(bool) agent.Agent { return a }

func TestCompactRetainedLowIsFixCandidateAtHighThreshold(t *testing.T) {
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, "guard.go"), []byte("guarded\n"), 0600))
	manifest := review.CompactManifest{Version: 1, Sources: []review.CompactSource{{JobID: 1, ReviewUUID: uuid.New(), Findings: []structuredreview.Finding{{Severity: "high", Problem: "high", Fix: "fix"}, {Severity: "low", Problem: "low", Fix: "fix"}}}}}
	a := &compactDiscoveryAgent{agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		return `{"version":1,"summary":"","decisions":[{"id":"F1","status":"false_positive","reason":"guarded","target":"","evidence":[{"file":"guard.go","start_line":1,"end_line":1,"quote":"guarded"}]}]}`, nil
	}}}
	result, err := review.RunCompactReview(t.Context(), a, repo, "HEAD", "prompt", nil, manifest, nil)
	require.NoError(t, err)
	require.Len(t, result.Structured.Findings, 1)
	verdict := string(result.Verdict)
	require.True(t, isFixCandidateJob(storage.ReviewJob{JobType: storage.JobTypeCompact, Verdict: &verdict}))
}

func TestCompactBranchlessFixDiscovery(t *testing.T) {
	repo := newTestGitRepo(t)
	sha := repo.CommitFile("a.txt", "a", "initial")
	repo.Run("checkout", "-b", "other")
	verdict := "F"
	branchless := storage.ReviewJob{ID: 1, JobType: storage.JobTypeCompact, GitRef: "compact-fixture", Verdict: &verdict}
	other := storage.ReviewJob{ID: 2, JobType: storage.JobTypeCompact, GitRef: "compact-other", Branch: "elsewhere", Verdict: &verdict}
	require.True(t, isFixCandidateJob(branchless))
	assert.Equal(t, []storage.ReviewJob{branchless}, filterReachableJobs(t.Context(), repo.Dir, "", []storage.ReviewJob{branchless, other}))
	assert.Empty(t, filterReachableJobs(t.Context(), repo.Dir, "other", []storage.ReviewJob{branchless}))
	repo.Run("checkout", "--detach", sha)
	assert.Equal(t, []storage.ReviewJob{branchless}, filterReachableJobs(t.Context(), repo.Dir, "", []storage.ReviewJob{branchless}))
}

func TestCompactLineageGrouping(t *testing.T) {
	jr := jobReview{job: &storage.ReviewJob{Branch: "feature"}}
	assert.Equal(t, "", compactLineage(jr, "", false))
	assert.Equal(t, "feature", compactLineage(jr, "main", false))
	assert.Equal(t, "feature", compactLineage(jr, "", true))
	jr.job.Branch = ""
	assert.Equal(t, "", compactLineage(jr, "main", false))
	assert.Equal(t, "", compactLineage(jr, "", true))
}
