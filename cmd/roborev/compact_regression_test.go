package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"uuid"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
)

func TestR3CompactSelectsPassedLowFinding(t *testing.T) {
	repo := newTestGitRepo(t)
	repo.CommitFile("a", "a", "initial")
	chdir(t, repo.Dir)
	passed, failed := "P", "F"
	jobs := []storage.ReviewJob{{ID: 1, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &passed}, {ID: 2, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &failed}}
	id := uuid.New()
	var enqueued daemon.EnqueueRequest
	_ = newMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, map[string]any{"jobs": jobs}) }).WithHandler("/api/jobs/batch", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JobIDs []int64 `json:"job_ids"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		results := map[int64]storage.JobWithReview{}
		for _, n := range req.JobIDs {
			results[n] = storage.JobWithReview{Job: jobs[n-1], Review: &storage.Review{UUID: &id, StructuredOutput: storage.StructuredOutput{"schema_version": 4, "summary": "source", "verdict": "pass", "findings": []any{map[string]any{"severity": "low", "problem": "issue", "fix": "fix"}}}}}
		}
		writeJSON(w, map[string]any{"results": results})
	}).WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&enqueued))
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, storage.ReviewJob{ID: 99})
	}).Build()
	cmd := &cobra.Command{}
	cmd.SetOut(&bytes.Buffer{})
	require.NoError(t, runCompact(cmd, compactOptions{allBranches: true, quiet: true, agentName: "test"}))
	m, err := review.ParseCompactPrompt(enqueued.CustomPrompt)
	require.NoError(t, err)
	require.NotNil(t, m)
	var ids []int64
	for _, source := range m.Sources {
		ids = append(ids, source.JobID)
	}
	assert.Equal(t, []int64{1, 2}, ids)
}

func TestR3CompactEligibleLimitTailBatches(t *testing.T) {
	repo := newTestGitRepo(t)
	repo.CommitFile("a", "a", "initial")
	chdir(t, repo.Dir)
	verdict := "F"
	id := uuid.New()
	var jobs []storage.ReviewJob
	for n := int64(1); n <= 40; n++ {
		jobs = append(jobs, storage.ReviewJob{ID: n, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &verdict})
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

// resolvedLabels names the reviewers a finding cites in the combined
// document, so the check does not depend on how sources are numbered.
func resolvedLabels(labels []string, sources []int) []string {
	var names []string
	for _, n := range sources {
		if n >= 1 && n <= len(labels) {
			names = append(names, labels[n-1])
		}
	}
	return names
}

func TestR3CompactSynthesisAuditSurvivesSourceRerun(t *testing.T) {
	synthesis := storage.StructuredOutput{"schema_version": 4, "summary": "synthesis", "verdict": "fail", "source_labels": []any{"reviewer alpha", "reviewer beta", "reviewer gamma"}, "findings": []any{map[string]any{"severity": "low", "problem": "original", "fix": "fix", "sources": []any{2, 3}}}}
	other := storage.StructuredOutput{"schema_version": 4, "summary": "synthesis", "verdict": "fail", "source_labels": []any{"reviewer delta", "reviewer epsilon"}, "findings": []any{map[string]any{"severity": "low", "problem": "other", "fix": "fix", "sources": []any{1}}}}
	var m review.CompactManifest
	m.Version = 1
	for i, raw := range []storage.StructuredOutput{synthesis, other} {
		id := uuid.New()
		source, err := compactSourceFor(jobReview{jobID: int64(i + 1), job: &storage.ReviewJob{ID: int64(i + 1)}, review: &storage.Review{UUID: &id, StructuredOutput: raw}})
		require.NoError(t, err)
		m.Sources = append(m.Sources, source)
	}
	prompt, err := review.BuildCompactPrompt(m, "")
	require.NoError(t, err)
	a := &agent.FakeAgent{NameStr: "test", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		return `{"version":1,"summary":"","decisions":[{"id":"F1","status":"valid","reason":"present","evidence":[],"target":""},{"id":"F2","status":"unresolved","reason":"present","evidence":[],"target":""}]}`, nil
	}}
	result, err := review.RunCompactReview(t.Context(), a, t.TempDir(), "HEAD", prompt, nil, m, nil)
	require.NoError(t, err)
	// A later source rerun replaces its review data, after compact completed.
	synthesis["source_labels"] = []any{"replacement"}
	synthesis["findings"] = []any{}
	doc := result.Structured
	require.NotNil(t, doc.Check)
	require.Len(t, doc.Check.Findings, 2)
	checked := doc.Check.Findings
	assert.Equal(t, []string{"job 1", "reviewer beta", "reviewer gamma"}, resolvedLabels(doc.SourceLabels, checked[0].Finding.Sources))
	assert.Equal(t, []string{"job 2", "reviewer delta"}, resolvedLabels(doc.SourceLabels, checked[1].Finding.Sources))
	require.Len(t, doc.Findings, 2)
	assert.Equal(t, resolvedLabels(doc.SourceLabels, checked[0].Finding.Sources), resolvedLabels(doc.SourceLabels, doc.Findings[0].Sources))
	assert.Subset(t, doc.SourceLabels, []string{"reviewer alpha", "reviewer beta", "reviewer gamma", "reviewer delta", "reviewer epsilon"}, "every original label is kept")
}
