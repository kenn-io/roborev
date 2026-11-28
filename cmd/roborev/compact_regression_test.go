package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"uuid"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
)

func TestCompactEligibleLimitTailBatches(t *testing.T) {
	repo := newTestGitRepo(t)
	repo.CommitFile("a", "a", "initial")
	chdir(t, repo.Dir)
	verdict := "F"
	ids := make(map[int64]uuid.UUID)
	var jobs []storage.ReviewJob
	for n := int64(1); n <= 40; n++ {
		jobs = append(jobs, storage.ReviewJob{ID: n, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &verdict})
		ids[n] = uuid.New()
	}
	requests := 0
	var enqueued daemon.EnqueueRequest
	_ = newMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, map[string]any{"jobs": jobs}) }).WithHandler("/api/jobs/batch", func(w http.ResponseWriter, r *http.Request) {
		requests++
		var req struct {
			JobIDs []int64 `json:"job_ids"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		results := map[int64]storage.JobWithReview{}
		for _, n := range req.JobIDs {
			id := ids[n]
			findings := []any{}
			if n <= 2 || n == 40 {
				findings = append(findings, map[string]any{"severity": "low", "problem": "issue", "fix": "fix"})
			}
			results[n] = storage.JobWithReview{Job: jobs[n-1], Review: &storage.Review{UUID: &id, StructuredOutput: storage.StructuredOutput{"schema_version": 4, "summary": "source", "verdict": "fail", "findings": findings}}}
		}
		writeJSON(w, map[string]any{"results": results})
	}).WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&enqueued))
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, storage.ReviewJob{ID: 99})
	}).Build()
	cmd := &cobra.Command{}
	cmd.SetOut(&bytes.Buffer{})
	require.NoError(t, runCompact(cmd, compactOptions{allBranches: true, limit: 3, quiet: true, agentName: "test"}))
	m, err := review.ParseCompactPrompt(enqueued.CustomPrompt)
	require.NoError(t, err)
	require.NotNil(t, m)
	require.Len(t, m.Sources, 3)
	assert.Equal(t, int64(40), m.Sources[2].JobID)
	assert.LessOrEqual(t, requests, 2, "skipped tail should be fetched in batches")
}
