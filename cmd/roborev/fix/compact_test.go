package fix

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
)

func TestFilterReviewJobs(t *testing.T) {
	tests := []struct {
		name    string
		jobs    []storage.ReviewJob
		wantIDs []int64
	}{
		{
			name: "keeps_compact_excludes_task_goal",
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
				{ID: 3, JobType: storage.JobTypeGoalReview},
			},
			wantIDs: nil,
		},
		{
			name: "empty_job_type_kept",
			jobs: []storage.ReviewJob{
				{ID: 1, JobType: ""},
			},
			wantIDs: []int64{1},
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
			var got daemonapi.EnqueueRequest
			_ = clitest.NewMockDaemonBuilder(t).
				WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
					w.WriteHeader(http.StatusCreated)
					clitest.WriteJSON(w, storage.ReviewJob{ID: 1})
				}).
				Build()
			require.NoError(t, os.WriteFile(
				filepath.Join(os.Getenv("ROBOREV_DATA_DIR"), "config.toml"),
				[]byte("default_agent = \"codex\"\nfix_model = \"gpt-5.4\"\n"),
				0o644,
			))

			repo := clitest.NewGitRepo(t)
			cmd := &cobra.Command{}
			cmd.SetOut(&bytes.Buffer{})
			id := uuid.New()
			source, err := compactSourceFor(jobReview{jobID: 1, job: &storage.ReviewJob{ID: 1}, review: &storage.Review{UUID: &id, StructuredOutput: storage.StructuredOutput{"schema_version": 4, "summary": "source", "verdict": "fail", "findings": []any{map[string]any{"severity": "low", "problem": "issue", "fix": "fix"}}}}})
			require.NoError(t, err)
			source.Findings[0].ID = "F1"
			_, err = enqueueConsolidation(
				t.Context(), cmd, repo.Dir, review.CompactManifest{Version: 1, Sources: []review.CompactSource{source}}, "",
				compactOptions{agentName: tt.agentName, model: tt.model, quiet: true},
			)
			require.NoError(t, err)

			assert.Equal(t, tt.agentName, got.Agent)
			assert.Equal(t, tt.want, got.Model)
		})
	}
}

func TestCompactWorktreeBranchResolution(t *testing.T) {
	var receivedRepo string
	_ = clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			receivedRepo = r.URL.Query().Get("repo")
			clitest.WriteJobs(w, nil)
		}).
		Build()

	repo, worktreeDir := clitest.SetupWorktree(t)
	clitest.Chdir(t, worktreeDir)

	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)

	opts := compactOptions{quiet: true}
	_ = runCompact(cmd, opts)

	require.NotEmpty(t, receivedRepo, "expected repo param to be sent")
	assert.Equal(t, repo.Dir, receivedRepo, "repo: want main repo path")
}

func TestCompactDryRunStdout(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("a.txt", "a", "initial")
	clitest.Chdir(t, repo.Dir)
	clitest.NewMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		clitest.WriteJobs(w, []storage.ReviewJob{{ID: 7, Status: storage.JobStatusDone, JobType: storage.JobTypeReview}})
	}).Build()

	out := clitest.RunForStdout(t, CompactCmd(), "--dry-run", "--all-branches")

	assert.Contains(t, out, "Would verify and consolidate up to 1 open reviews\n")
	assert.Contains(t, out, "Run without --dry-run to execute.\n")
}

func TestCompactFindsReviewsAfterBranchRename(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	baseSHA := repo.CommitFile("base.txt", "base", "initial")
	repo.Run("checkout", "-b", "other")
	otherSHA := repo.CommitFile("other.txt", "other", "other commit")
	repo.Run("checkout", "-b", "topic", baseSHA)
	topicSHA := repo.CommitFile("topic.txt", "topic", "topic commit")
	repo.Run("branch", "-m", "topic", "feature/parser")
	clitest.Chdir(t, repo.Dir)

	openJobs := []storage.ReviewJob{
		{ID: 1, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Branch: "topic", GitRef: topicSHA, Verdict: new("F")},
		{
			ID: 2, Status: storage.JobStatusDone, JobType: storage.JobTypeCompact, Branch: "topic", GitRef: "compact-topic", Verdict: new("F"),
			OutputPrefix: "Verified and consolidated 1 open review from branch topic.\nOriginal jobs: 9\n\n---\n\n",
		},
		{ID: 3, Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Branch: "other", GitRef: otherSHA, Verdict: new("F")},
	}
	clitest.NewMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, _ *http.Request) {
			clitest.WriteJobs(w, openJobs)
		}).
		WithHandler("/api/jobs/batch", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				JobIDs []int64 `json:"job_ids"`
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			results := map[int64]storage.JobWithReview{}
			for _, id := range req.JobIDs {
				if id == 9 {
					results[id] = storage.JobWithReview{Job: storage.ReviewJob{ID: 9, JobType: storage.JobTypeReview, Branch: "topic", GitRef: topicSHA}}
				}
			}
			clitest.WriteJSON(w, map[string]any{"results": results})
		}).
		Build()

	out := clitest.RunForStdout(t, CompactCmd(), "--dry-run")

	assert.Contains(t, out, "Would verify and consolidate up to 2 open reviews\n")
}

func TestCompactEligibleLimitAndLineageEnqueue(t *testing.T) {
	t.Run("eligible limit and lineage", func(t *testing.T) {
		repo := clitest.NewGitRepo(t)
		repo.CommitFile("a.txt", "a", "initial")
		clitest.Chdir(t, repo.Dir)
		verdict, passed := "F", "P"
		jobs := []storage.ReviewJob{
			{ID: 1, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &verdict},
			{ID: 2, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &verdict},
			{ID: 3, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &verdict},
			{ID: 4, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &verdict},
			{ID: 5, JobType: storage.JobTypeReview, GitRef: "dirty", Verdict: &passed},
			{ID: 6, JobType: storage.JobTypeReview, GitRef: "missing-ref", Verdict: &verdict},
			{ID: 7, JobType: storage.JobTypeReview, GitRef: "HEAD", Branch: "feature", Verdict: &verdict},
			{ID: 8, JobType: storage.JobTypeReview, GitRef: "HEAD", Branch: "tail", Verdict: &verdict},
		}
		ids := make(map[int64]uuid.UUID, len(jobs))
		for _, job := range jobs {
			ids[job.ID] = uuid.New()
		}
		var enqueued []daemonapi.EnqueueRequest
		var requests [][]int64
		var projections []string
		_ = clitest.NewMockDaemonBuilder(t).
			WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
				clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{}})
			}).
			WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
				projection := r.URL.Query().Get("include_findings")
				projections = append(projections, projection)
				metadata := append([]storage.ReviewJob(nil), jobs...)
				if projection == "true" {
					metadata[0].FindingCounts = &storage.FindingCounts{} // Valid review with no findings.
					// IDs 2-4 represent missing, invalid, and legacy output: counts are unknown.
					for i := 4; i < len(metadata); i++ {
						metadata[i].FindingCounts = &storage.FindingCounts{Low: 1}
					}
				}
				clitest.WriteJobs(w, metadata)
			}).
			WithHandler("/api/jobs/batch", func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					JobIDs []int64 `json:"job_ids"`
				}
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				requests = append(requests, req.JobIDs)
				results := map[int64]storage.JobWithReview{}
				for _, jobID := range req.JobIDs {
					j := jobs[jobID-1]
					id := ids[j.ID]
					rv := &storage.Review{UUID: &id, Output: "unparseable"}
					if j.ID == 2 {
						rv = nil
					}
					if j.ID == 3 {
						rv.StructuredOutput = storage.StructuredOutput{"invalid": true}
					}
					if j.ID == 4 {
						rv.StructuredOutput = storage.StructuredOutput{"schema_version": 0, "legacy": map[string]any{"markdown": "Historical text", "recorded_verdict": false}}
					}
					if j.ID >= 5 {
						verdict := "fail"
						if j.ID == 5 {
							verdict = "pass"
						}
						rv.StructuredOutput = storage.StructuredOutput{"schema_version": 4, "summary": "source", "verdict": verdict, "source_labels": []any{"reviewer alpha"}, "findings": []any{map[string]any{"severity": "low", "problem": "issue", "fix": "fix", "sources": []any{1}}}}
					}
					results[j.ID] = storage.JobWithReview{Job: j, Review: rv}
				}
				clitest.WriteJSON(w, map[string]any{"results": results})
			}).
			WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
				var req daemonapi.EnqueueRequest
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				enqueued = append(enqueued, req)
				w.WriteHeader(http.StatusCreated)
				clitest.WriteJSON(w, storage.ReviewJob{ID: int64(100 + len(enqueued))})
			}).Build()
		cmd := &cobra.Command{}
		var output bytes.Buffer
		cmd.SetOut(&output)
		require.NoError(t, runCompact(cmd, compactOptions{allBranches: true, dryRun: true}))
		assert.Contains(t, output.String(), "up to 7 open reviews")
		require.NoError(t, runCompact(cmd, compactOptions{allBranches: true, limit: 3, quiet: true, agentName: "test"}))
		assert.Equal(t, []string{"true", "true"}, projections)
		require.Len(t, enqueued, 2)
		assert.Equal(t, [][]int64{{2, 3, 4}, {5, 6, 7}}, requests)
		assert.Empty(t, enqueued[0].Branch)
		assert.Equal(t, "feature", enqueued[1].Branch)
		m, err := review.ParseCompactPrompt(enqueued[0].CustomPrompt)
		require.NoError(t, err)
		require.Len(t, m.Sources, 2)
		assert.Equal(t, int64(5), m.Sources[0].JobID)
		assert.Equal(t, "F1", m.Sources[0].Findings[0].ID)
		assert.Equal(t, "F2", m.Sources[1].Findings[0].ID)
		assert.Equal(t, []string{"reviewer alpha"}, m.Sources[0].SourceLabels)
		assert.Equal(t, []int{1}, m.Sources[0].Findings[0].Finding.Sources)
		assert.Equal(t, int64(6), m.Sources[1].JobID)
	})
	t.Run("current and detached branch", func(t *testing.T) {
		repo := clitest.NewGitRepo(t)
		repo.CommitFile("source.txt", "source", "initial")
		clitest.Chdir(t, repo.Dir)
		current := repo.Run("branch", "--show-current")
		current = strings.TrimSpace(current)
		id := uuid.New()
		verdict := "F"
		jobs := []storage.ReviewJob{{ID: 1, JobType: storage.JobTypeCompact, GitRef: "compact-fixture", Verdict: &verdict}}
		comments := []storage.Response{
			{ID: 1, Responder: "alice", Response: "do not change this, intentional"},
			{ID: 2, Responder: "roborev-fix", Response: "No changes made."},
		}
		var enqueued []daemonapi.EnqueueRequest
		_ = clitest.NewMockDaemonBuilder(t).WithJobs(jobs).WithHandler("/api/comments", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "1", r.URL.Query().Get("job_id"))
			clitest.WriteJSON(w, map[string]any{"responses": comments})
		}).WithHandler("/api/jobs/batch", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				JobIDs []int64 `json:"job_ids"`
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			results := map[int64]storage.JobWithReview{}
			for _, n := range req.JobIDs {
				j := jobs[n-1]
				results[n] = storage.JobWithReview{Job: j, Review: &storage.Review{UUID: &id, StructuredOutput: storage.StructuredOutput{"schema_version": 4, "summary": "source", "verdict": "fail", "findings": []any{map[string]any{"severity": "low", "problem": "issue", "fix": "fix"}}}}}
			}
			clitest.WriteJSON(w, map[string]any{"results": results})
		}).WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
			var req daemonapi.EnqueueRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			enqueued = append(enqueued, req)
			w.WriteHeader(http.StatusCreated)
			clitest.WriteJSON(w, storage.ReviewJob{ID: 99})
		}).Build()
		cmd := &cobra.Command{}
		cmd.SetOut(&bytes.Buffer{})
		require.NoError(t, runCompact(cmd, compactOptions{quiet: true, agentName: "test", limit: 1}))
		require.Len(t, enqueued, 1)
		assert.Equal(t, current, enqueued[0].Branch)
		manifest, err := review.ParseCompactPrompt(enqueued[0].CustomPrompt)
		require.NoError(t, err)
		require.Len(t, manifest.Sources, 1)
		assert.Equal(t, int64(1), manifest.Sources[0].JobID)
		assert.Equal(t, []review.CompactComment{{Author: "alice", Text: "do not change this, intentional"}}, manifest.Sources[0].Comments)
		repo.Run("checkout", "--detach")
		enqueued = nil
		require.NoError(t, runCompact(cmd, compactOptions{quiet: true, agentName: "test"}))
		require.Len(t, enqueued, 1)
		assert.Empty(t, enqueued[0].Branch)
	})
}

func TestCompactExcludedTarget(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	repo.SetHeadBranch("main")
	repo.CommitFile(".roborev.toml", `excluded_branches = ["main", "topic"]`, "exclude targets")
	clitest.Chdir(t, repo.Dir)
	verdict := "F"
	_ = clitest.NewMockDaemonBuilder(t).WithJobs([]storage.ReviewJob{
		{ID: 1, JobType: storage.JobTypeCompact, GitRef: "compact-fixture", Verdict: &verdict},
		{ID: 2, JobType: storage.JobTypeReview, GitRef: "HEAD", Branch: "topic", Verdict: &verdict},
	}).Build()
	for _, opts := range []compactOptions{{dryRun: true}, {branch: "topic"}, {}, {branch: "topic", dryRun: true}} {
		cmd := &cobra.Command{}
		var output bytes.Buffer
		cmd.SetOut(&output)
		require.NoError(t, runCompact(cmd, opts))
		if opts.branch == "" {
			assert.Contains(t, output.String(), `Skipping job 1: branch "main" is excluded`)
		} else {
			assert.Contains(t, output.String(), `Skipping job 2: branch "topic" is excluded`)
		}
	}
}

func TestCompactCommentsNeedsTheCommitLookup(t *testing.T) {
	commitID := int64(7)
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tt := range []struct {
		name     string
		job      storage.ReviewJob
		status   int
		wantErr  bool
		wantText []string
	}{
		{"commit comments", storage.ReviewJob{JobType: storage.JobTypeReview, CommitID: &commitID, GitRef: sha}, http.StatusOK, false, []string{"on the job", "on the commit"}},
		{"commit lookup fails", storage.ReviewJob{JobType: storage.JobTypeReview, CommitID: &commitID, GitRef: sha}, http.StatusInternalServerError, true, nil},
		{"SHA lookup fails", storage.ReviewJob{JobType: storage.JobTypeReview, GitRef: sha}, http.StatusInternalServerError, true, nil},
		{"unknown SHA", storage.ReviewJob{JobType: storage.JobTypeReview, GitRef: sha}, http.StatusNotFound, false, []string{"on the job"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_ = clitest.NewMockDaemonBuilder(t).WithHandler("/api/comments", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("job_id") {
					clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{{ID: 1, Responder: "alice", Response: "on the job"}}})
					return
				}
				w.WriteHeader(tt.status)
				if tt.status == http.StatusOK {
					clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{{ID: 2, Responder: "bob", Response: "on the commit"}}})
				} else {
					clitest.WriteJSON(w, map[string]any{"detail": "synthetic failure"})
				}
			}).Build()

			comments, err := compactComments(t.Context(), jobReview{jobID: 3, job: &tt.job})

			if tt.wantErr {
				require.ErrorContains(t, err, "comments on its commit")
				return
			}
			require.NoError(t, err)
			var texts []string
			for _, c := range comments {
				texts = append(texts, c.Text)
			}
			assert.Equal(t, tt.wantText, texts)
		})
	}
}

func TestCompactWaitAndPartialEnqueue(t *testing.T) {
	oldInterval := lifecycle.PollStartInterval
	lifecycle.PollStartInterval = time.Millisecond
	t.Cleanup(func() { lifecycle.PollStartInterval = oldInterval })
	for _, tc := range []struct {
		name         string
		failEnqueue  bool
		excluded     string
		unusable     bool
		wantBranches []string
		wait         bool
	}{
		{name: "excluded branch does not count toward limit", excluded: `["alpha"]`, wantBranches: []string{"beta"}},
		{name: "unusable eligible review", excluded: `["alpha"]`, unusable: true},
		{name: "all branches excluded", excluded: `["alpha", "beta"]`},
		{name: "wait after job failure", wait: true},
		{name: "quiet partial enqueue", failEnqueue: true},
		{name: "wait after partial enqueue", failEnqueue: true, wait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := clitest.NewGitRepo(t)
			repo.CommitFile("source.txt", "source", "initial")
			clitest.Chdir(t, repo.Dir)
			verdict := "F"
			jobs := []storage.ReviewJob{
				{ID: 1, JobType: storage.JobTypeReview, GitRef: "HEAD", Branch: "refs/heads/alpha", Verdict: &verdict},
				{ID: 2, JobType: storage.JobTypeReview, GitRef: "HEAD", Branch: "beta", Verdict: &verdict},
			}
			var fetched []int64
			var enqueued []string
			var observed []string
			var completed []string
			_ = clitest.NewMockDaemonBuilder(t).
				WithHandler("/api/comments", func(w http.ResponseWriter, _ *http.Request) {
					clitest.WriteJSON(w, map[string]any{"responses": []storage.Response{}})
				}).
				WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
					id := r.URL.Query().Get("id")
					if id == "" {
						clitest.WriteJobs(w, jobs)
						return
					}
					observed = append(observed, id)
					job := storage.ReviewJob{ID: 102, Status: storage.JobStatusDone}
					if id == "101" {
						job.ID = 101
						if !tc.failEnqueue {
							job.Status = storage.JobStatusFailed
							job.Error = "synthetic failure"
						}
					}
					clitest.WriteJobs(w, []storage.ReviewJob{job})
				}).
				WithHandler("/api/jobs/batch", func(w http.ResponseWriter, r *http.Request) {
					var req struct {
						JobIDs []int64 `json:"job_ids"`
					}
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					fetched = append(fetched, req.JobIDs...)
					results := map[int64]storage.JobWithReview{}
					for _, n := range req.JobIDs {
						if tc.unusable && n == 2 {
							results[n] = storage.JobWithReview{Job: jobs[n-1], Review: &storage.Review{}}
							continue
						}
						id := uuid.New()
						results[n] = storage.JobWithReview{Job: jobs[n-1], Review: &storage.Review{UUID: &id, StructuredOutput: storage.StructuredOutput{"schema_version": 4, "summary": "source", "verdict": "fail", "findings": []any{map[string]any{"severity": "low", "problem": "issue", "fix": "fix"}}}}}
					}
					clitest.WriteJSON(w, map[string]any{"results": results})
				}).
				WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
					var req daemonapi.EnqueueRequest
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					enqueued = append(enqueued, req.Branch)
					if tc.failEnqueue && len(enqueued) == 2 {
						http.Error(w, "synthetic enqueue failure", http.StatusServiceUnavailable)
						return
					}
					w.WriteHeader(http.StatusCreated)
					clitest.WriteJSON(w, storage.ReviewJob{ID: int64(100 + len(enqueued))})
				}).
				WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
					completed = append(completed, r.URL.Query().Get("job_id"))
					clitest.WriteJSON(w, storage.Review{Output: "completed"})
				}).Build()
			cmd := &cobra.Command{}
			cmd.SetOut(&bytes.Buffer{})
			if tc.excluded != "" {
				repo.CommitFile(".roborev.toml", "excluded_branches = "+tc.excluded, "exclude branches")
				var output bytes.Buffer
				cmd.SetOut(&output)
				if len(tc.wantBranches) > 0 {
					require.NoError(t, runCompact(cmd, compactOptions{allBranches: true, dryRun: true}))
					assert.Contains(t, output.String(), "up to 1 open reviews")
					output.Reset()
				}
				err := runCompact(cmd, compactOptions{allBranches: true, limit: 1, agentName: "test"})
				if tc.unusable {
					require.ErrorContains(t, err, "no source reviews could be compacted")
				} else {
					require.NoError(t, err)
				}
				if tc.unusable || len(tc.wantBranches) > 0 {
					assert.Equal(t, []int64{2}, fetched)
				} else {
					assert.Empty(t, fetched)
				}
				assert.NotContains(t, output.String(), "No open jobs found")
				assert.Equal(t, tc.wantBranches, enqueued)
				assert.Contains(t, output.String(), `branch "alpha" is excluded`)
				return
			}
			err := runCompact(cmd, compactOptions{allBranches: true, limit: 2, quiet: true, agentName: "test", wait: tc.wait})
			require.Error(t, err)
			assert.Equal(t, []string{"alpha", "beta"}, enqueued)
			assert.Contains(t, err.Error(), "101")
			if tc.failEnqueue {
				assert.Contains(t, err.Error(), "synthetic enqueue failure")
				if tc.wait {
					assert.Equal(t, []string{"101"}, observed)
					assert.Equal(t, []string{"101"}, completed)
				} else {
					assert.Empty(t, observed)
				}
			} else {
				assert.Contains(t, err.Error(), "synthetic failure")
				assert.Equal(t, []string{"101", "102"}, observed)
				assert.Equal(t, []string{"102"}, completed)
			}
		})
	}
}

func TestCompactWaitNamesTheBranchToFixOn(t *testing.T) {
	oldInterval := lifecycle.PollStartInterval
	lifecycle.PollStartInterval = time.Millisecond
	t.Cleanup(func() { lifecycle.PollStartInterval = oldInterval })
	job := storage.ReviewJob{ID: 7, Status: storage.JobStatusDone, JobType: storage.JobTypeCompact, Branch: "other"}
	clitest.NewMockDaemonBuilder(t).WithJobs([]storage.ReviewJob{job}).
		WithHandler("/api/review", func(w http.ResponseWriter, _ *http.Request) {
			clitest.WriteJSON(w, storage.Review{JobID: job.ID, Job: &job, Output: "completed"})
		}).Build()
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	require.NoError(t, waitForCompactJobs(t.Context(), cmd, []int64{job.ID}, compactOptions{}))
	assert.Contains(t, out.String(), "on job 7 in your coding agent, in a checkout of other")
}

func TestCompactWaitTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := lifecycle.PollStartInterval
		lifecycle.PollStartInterval = 5 * time.Second
		defer func() { lifecycle.PollStartInterval = old }()
		oldAddr := lifecycle.ServerAddr
		lifecycle.ServerAddr = "127.0.0.1:9999"
		defer func() { lifecycle.ServerAddr = oldAddr }()
		_, err := waitForConsolidation(t.Context(), &cobra.Command{}, 42, compactOptions{timeout: 2 * time.Second})
		require.ErrorContains(t, err, "the job was not canceled")
		assert.ErrorContains(t, err, "roborev --server '127.0.0.1:9999' job wait --job 42")
	})
}
