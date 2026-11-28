// ABOUTME: Unit tests for the compact command
// ABOUTME: Tests validation, prompt building, and helper functions
package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestFilterReviewJobs(t *testing.T) {
	tests := []struct {
		name    string
		jobs    []storage.ReviewJob
		wantIDs []int64
	}{
		{
			name: "excludes_non_review_jobs",
			jobs: []storage.ReviewJob{
				{ID: 1, JobType: "review"},
				{ID: 2, JobType: "compact"},
				{ID: 3, JobType: "range"},
				{ID: 4, JobType: "task"},
				{ID: 5, JobType: "dirty"},
				{ID: 6, JobType: storage.JobTypeGoalReview},
			},
			wantIDs: []int64{1, 2, 3, 5},
		},
		{
			name: "keeps_all_review_types",
			jobs: []storage.ReviewJob{
				{ID: 10, JobType: "review"},
				{ID: 11, JobType: "range"},
				{ID: 12, JobType: "dirty"},
				{ID: 13, JobType: "security"},
			},
			wantIDs: []int64{10, 11, 12, 13},
		},
		{
			name:    "empty_input",
			jobs:    []storage.ReviewJob{},
			wantIDs: nil,
		},
		{
			name: "all_excluded",
			jobs: []storage.ReviewJob{
				{ID: 1, JobType: "task"},
				{ID: 2, JobType: "task"},
				{ID: 3, JobType: storage.JobTypeGoalReview},
			},
			wantIDs: nil,
		},
		{
			name: "empty_job_type_kept",
			jobs: []storage.ReviewJob{
				{ID: 1, JobType: ""},
				{ID: 2, JobType: "compact"},
			},
			wantIDs: []int64{1, 2},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := filterReviewJobs(tt.jobs)

			var gotIDs []int64
			for _, j := range got {
				gotIDs = append(gotIDs, j.ID)
			}

			assert.Equal(t, tt.wantIDs, gotIDs, "filterReviewJobs()")
		})
	}
}

func mockJobReview(id int64, ref, output string) jobReview {
	return jobReview{
		jobID: id,
		job:   &storage.ReviewJob{ID: id, GitRef: ref},
		review: &storage.Review{
			VerdictBool: testutil.ReviewFixtureVerdict(output), Output: output,
		},
	}
}

func TestBuildCompactOutputPrefix(t *testing.T) {
	tests := []struct {
		name         string
		jobCount     int
		branch       string
		jobIDs       []int64
		wantContains []string
	}{
		{
			name:     "with_branch",
			jobCount: 3,
			branch:   "main",
			jobIDs:   []int64{123, 124, 125},
			wantContains: []string{
				"Verified and consolidated 3 open reviews from branch main",
				"Original jobs: 123, 124, 125",
			},
		},
		{
			name:     "without_branch",
			jobCount: 2,
			branch:   "",
			jobIDs:   []int64{100, 200},
			wantContains: []string{
				"Verified and consolidated 2 open reviews",
				"Original jobs: 100, 200",
			},
		},
		{
			name:     "single_job",
			jobCount: 1,
			branch:   "feature",
			jobIDs:   []int64{999},
			wantContains: []string{
				"Verified and consolidated 1 open review from branch feature",
				"Original jobs: 999",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildCompactOutputPrefix(tt.jobCount, tt.branch, tt.jobIDs)

			for _, want := range tt.wantContains {
				assert.Contains(t, got, want, "buildCompactOutputPrefix() missing")
			}
		})
	}
}

func TestEnqueueConsolidationModelFollowsSelectedAgent(t *testing.T) {
	tests := []struct {
		name      string
		agentName string
		model     string
		want      string
	}{
		{name: "override agent keeps its own default", agentName: "claude-code", want: ""},
		{name: "paired default agent uses fix_model", agentName: "codex", want: "gpt-5.4"},
		{name: "explicit model wins", agentName: "claude-code", model: "claude-opus", want: "claude-opus"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got daemon.EnqueueRequest
			_ = newMockDaemonBuilder(t).
				WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
					w.WriteHeader(http.StatusCreated)
					writeJSON(w, storage.ReviewJob{ID: 1})
				}).
				Build()
			require.NoError(t, os.WriteFile(
				filepath.Join(os.Getenv("ROBOREV_DATA_DIR"), "config.toml"),
				[]byte("default_agent = \"codex\"\nfix_model = \"gpt-5.4\"\n"),
				0o644,
			))

			repo := newTestGitRepo(t)
			cmd := &cobra.Command{}
			cmd.SetOut(&bytes.Buffer{})
			id := uuid.New()
			source := jobReview{jobID: 1, job: &storage.ReviewJob{GitRef: "HEAD"}, review: &storage.Review{UUID: &id, StructuredOutput: storage.StructuredOutput{"schema_version": 4, "summary": "source", "verdict": "fail", "findings": []any{map[string]any{"severity": "low", "problem": "problem", "fix": "fix"}}}}}
			compactSource, err := compactSourceFor(source)
			require.NoError(t, err)
			_, err = enqueueConsolidation(
				t.Context(), cmd, repo.Dir, review.CompactManifest{Version: 1, Sources: []review.CompactSource{compactSource}}, "",
				compactOptions{agentName: tt.agentName, model: tt.model, quiet: true},
			)
			require.NoError(t, err)

			assert.Equal(t, tt.agentName, got.Agent)
			assert.Equal(t, tt.want, got.Model)
			assert.Equal(t, repo.Dir, got.RepoPath)
			assert.False(t, got.Agentic)
			assert.Contains(t, got.CustomPrompt, "# roborev compact v1\n")
		})
	}
}

func TestCompactWorktreeBranchResolution(t *testing.T) {
	var receivedRepo string
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			receivedRepo = r.URL.Query().Get("repo")
			writeJSON(w, map[string]any{
				"jobs":     []storage.ReviewJob{},
				"has_more": false,
			})
		}).
		Build()

	repo, worktreeDir := setupWorktree(t)
	chdir(t, worktreeDir)

	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)

	opts := compactOptions{quiet: true}
	_ = runCompact(cmd, opts)

	require.NotEmpty(t, receivedRepo, "expected repo param to be sent")
	assert.Equal(t, repo.Dir, receivedRepo, "repo: want main repo path")
}

func TestCompactEligibleLimitAndLineageEnqueue(t *testing.T) {
	repo := newTestGitRepo(t)
	repo.CommitFile("a.txt", "a", "initial")
	chdir(t, repo.Dir)
	id := uuid.New()
	verdict := "F"
	jobs := []storage.ReviewJob{
		{ID: 1, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &verdict},
		{ID: 2, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &verdict},
		{ID: 3, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &verdict},
		{ID: 4, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &verdict},
		{ID: 5, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &verdict},
		{ID: 6, JobType: storage.JobTypeReview, GitRef: "missing-ref", Verdict: &verdict},
		{ID: 7, JobType: storage.JobTypeReview, GitRef: "HEAD", Branch: "feature", Verdict: &verdict},
	}
	var enqueued []daemon.EnqueueRequest
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, map[string]any{"jobs": jobs, "has_more": false})
		}).
		WithHandler("/api/jobs/batch", func(w http.ResponseWriter, r *http.Request) {
			results := map[int64]storage.JobWithReview{}
			for _, j := range jobs {
				rv := &storage.Review{UUID: &id, Output: "unparseable"}
				if j.ID >= 5 {
					rv.StructuredOutput = storage.StructuredOutput{"schema_version": 4, "summary": "source", "verdict": "fail", "findings": []any{map[string]any{"severity": "low", "problem": "issue", "fix": "fix"}}}
				}
				results[j.ID] = storage.JobWithReview{Job: j, Review: rv}
			}
			writeJSON(w, map[string]any{"results": results})
		}).
		WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
			var req daemon.EnqueueRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			enqueued = append(enqueued, req)
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, storage.ReviewJob{ID: int64(100 + len(enqueued))})
		}).Build()
	cmd := &cobra.Command{}
	cmd.SetOut(&bytes.Buffer{})
	require.NoError(t, runCompact(cmd, compactOptions{allBranches: true, limit: 3, quiet: true, agentName: "test"}))
	require.Len(t, enqueued, 2)
	assert.Empty(t, enqueued[0].Branch)
	assert.Equal(t, "feature", enqueued[1].Branch)
	m, err := review.ParseCompactPrompt(enqueued[0].CustomPrompt)
	require.NoError(t, err)
	require.Len(t, m.Sources, 2)
	assert.Equal(t, int64(5), m.Sources[0].JobID)
	assert.Equal(t, int64(6), m.Sources[1].JobID)
	repo.Run("checkout", "-b", "different")
	verdictJob := storage.ReviewJob{JobType: storage.JobTypeCompact, GitRef: enqueued[0].GitRef, Branch: enqueued[0].Branch, Verdict: &verdict}
	assert.Len(t, filterReachableJobs(t.Context(), repo.Dir, "", []storage.ReviewJob{verdictJob}), 1)
}

func TestCompactGroupingAndRepeat(t *testing.T) {
	repo := newTestGitRepo(t)
	repo.CommitFile("source.txt", "source", "initial")
	chdir(t, repo.Dir)
	current := repo.Run("branch", "--show-current")
	current = strings.TrimSpace(current)
	id := uuid.New()
	verdict := "F"
	jobs := []storage.ReviewJob{{ID: 1, JobType: storage.JobTypeCompact, GitRef: "dirty", Verdict: &verdict}, {ID: 2, JobType: storage.JobTypeReview, GitRef: "dirty", Branch: current, Verdict: &verdict}}
	var enqueued []daemon.EnqueueRequest
	var requested [][]int64
	_ = newMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"jobs": jobs, "has_more": false})
	}).WithHandler("/api/jobs/batch", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JobIDs []int64 `json:"job_ids"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requested = append(requested, req.JobIDs)
		results := map[int64]storage.JobWithReview{}
		for _, n := range req.JobIDs {
			j := jobs[n-1]
			results[n] = storage.JobWithReview{Job: j, Review: &storage.Review{UUID: &id, StructuredOutput: storage.StructuredOutput{"schema_version": 4, "summary": "source", "verdict": "fail", "findings": []any{map[string]any{"severity": "low", "problem": "issue", "fix": "fix"}}}}}
		}
		writeJSON(w, map[string]any{"results": results})
	}).WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemon.EnqueueRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		enqueued = append(enqueued, req)
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, storage.ReviewJob{ID: 99})
	}).Build()
	cmd := &cobra.Command{}
	cmd.SetOut(&bytes.Buffer{})
	require.NoError(t, runCompact(cmd, compactOptions{quiet: true, agentName: "test", limit: 1}))
	require.Len(t, enqueued, 1)
	assert.Equal(t, current, enqueued[0].Branch)
	require.Len(t, requested, 1)
	assert.Contains(t, requested[0], int64(1))
	manifest, err := review.ParseCompactPrompt(enqueued[0].CustomPrompt)
	require.NoError(t, err)
	require.Len(t, manifest.Sources, 1)
	assert.Equal(t, int64(1), manifest.Sources[0].JobID)
	enqueued = nil
	require.NoError(t, runCompact(cmd, compactOptions{quiet: true, agentName: "test", allBranches: true}))
	require.Len(t, enqueued, 2)
	assert.Empty(t, enqueued[0].Branch)
	assert.Equal(t, current, enqueued[1].Branch)
	enqueued = nil
	require.NoError(t, runCompact(cmd, compactOptions{quiet: true, agentName: "test", branch: current}))
	require.Len(t, enqueued, 1)
	assert.Equal(t, current, enqueued[0].Branch)
	repo.Run("checkout", "--detach")
	enqueued = nil
	require.NoError(t, runCompact(cmd, compactOptions{quiet: true, agentName: "test"}))
	require.Len(t, enqueued, 1)
	assert.Empty(t, enqueued[0].Branch)
}
