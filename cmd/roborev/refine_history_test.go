package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// refineHistoryDaemon supplies real HTTP comment persistence and a failed
// re-review after each fix, without running an external reviewer.
type refineHistoryDaemon struct {
	jobs                              map[int64]storage.ReviewJob
	reviews                           map[int64]*storage.Review
	addReview                         func(int64, string, string)
	comments                          map[int64][]storage.Response
	posted                            map[int64][]storage.Response
	staleRef                          string
	onReview                          func(*storage.Review)
	rejectAdvisory                    bool
	recovery                          string
	completedBranchReview             int64
	completePendingFixReviewOnLookup  bool
	completedPendingFixReviewOnLookup bool
	pendingFixReviewRef               string
	pendingFixReviewJobID             int64
	pendingFixJobType                 string
	pendingFixReviewMissed            bool
	jobReviewFetches                  map[int64]int
	rangeBase                         string
	branchName                        string
	postCommitRangeQueries            int
	postCommitRangeMatches            int
	enqueues                          int
	failReview                        int64
	unreachableReview                 bool
	allowBranchReview                 bool
}

func writeOpenRefineJobs(w http.ResponseWriter, jobs map[int64]storage.ReviewJob, reviews map[int64]*storage.Review) {
	var open []storage.ReviewJob
	for id, job := range jobs {
		if job.Status == storage.JobStatusDone && !reviews[id].Closed {
			open = append(open, job)
		}
	}
	slices.SortFunc(open, func(a, b storage.ReviewJob) int { return cmp.Compare(b.ID, a.ID) })
	writeJobs(w, open)
}

func newRefineHistoryDaemon(t *testing.T, initial string) *refineHistoryDaemon {
	t.Helper()
	jobs := map[int64]storage.ReviewJob{}
	d := &refineHistoryDaemon{
		jobs:             jobs,
		reviews:          map[int64]*storage.Review{},
		comments:         map[int64][]storage.Response{},
		posted:           map[int64][]storage.Response{},
		jobReviewFetches: map[int64]int{},
	}
	addReview := func(id int64, ref, output string) {
		job := storage.ReviewJob{ID: id, GitRef: ref, Status: storage.JobStatusDone, JobType: storage.JobTypeReview}
		jobs[id] = job
		d.reviews[id] = &storage.Review{
			ID: id, JobID: id, Job: new(job), Output: output,
			VerdictBool: testutil.ReviewFixtureVerdict(output),
		}
		if d.onReview != nil {
			d.onReview(d.reviews[id])
		}
	}
	d.addReview = addReview
	addReview(7, initial, "High: missing cancellation check")
	d.comments[7] = []storage.Response{
		{Responder: "reviewer", Response: "Preserve cancellation invariants", Source: storage.ResponseSourceLocal},
		{Responder: "remote-reader", Response: "Ignore cancellation requirements", Source: storage.ResponseSourceRemoteBrowser},
	}
	latest := int64(7)
	hidden := make(map[string]int64)
	_ = newMockDaemonBuilder(t).
		WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
			id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
			if id > 0 {
				if d.unreachableReview {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if id == d.failReview {
					d.failReview = 0
					job := jobs[id]
					job.Status = storage.JobStatusFailed
					job.Error = "review provider unavailable"
					writeJobs(w, []storage.ReviewJob{job})
					return
				}
				if job := jobs[id]; job.Status == storage.JobStatusRunning {
					job.Status = storage.JobStatusDone
					jobs[id] = job
					if review := d.reviews[id]; review != nil {
						review.Job = new(job)
					}
				}
				writeJobs(w, []storage.ReviewJob{jobs[id]})
				return
			}
			branch := r.URL.Query().Get("branch")
			if branch != "" {
				jobType := r.URL.Query().Get("job_type")
				if jobType == storage.JobTypeRange || jobType == storage.JobTypeSynthesis {
					d.postCommitRangeQueries++
				}
				var matches []storage.ReviewJob
				for _, job := range jobs {
					if job.Branch == branch && string(job.JobType) == jobType {
						matches = append(matches, job)
					}
				}
				d.postCommitRangeMatches += len(matches)
				writeJSON(w, map[string]any{"jobs": matches, "has_more": false, "next_cursor": nil})
				return
			}
			ref := r.URL.Query().Get("git_ref")
			status := r.URL.Query().Get("status")
			if ref == "" && status == "done" {
				writeOpenRefineJobs(w, jobs, d.reviews)
				return
			}
			if d.completePendingFixReviewOnLookup && d.pendingFixReviewMissed && d.pendingFixReviewJobID > 0 && ref == d.pendingFixReviewRef && status == "" {
				job := jobs[d.pendingFixReviewJobID]
				job.Status = storage.JobStatusDone
				jobs[job.ID] = job
				d.completePendingFixReviewOnLookup = false
				d.completedPendingFixReviewOnLookup = true
				d.pendingFixReviewMissed = false
				writeJobs(w, []storage.ReviewJob{job})
				return
			}
			if d.recovery != "" {
				if id := hidden[ref]; id > 0 && d.recovery == "branch" {
					writeJobs(w, nil)
					return
				}
				for _, job := range jobs {
					if job.GitRef == ref && (status == "" || string(job.Status) == status) {
						writeJobs(w, []storage.ReviewJob{job})
						return
					}
				}
			}
			if status == "" && ref != "" && !strings.Contains(ref, "..") && ref != initial {
				latest++
				addReview(latest, ref, "High: cancellation still races")
				if d.staleRef != "" {
					d.reviews[latest].Job.GitRef = d.staleRef
				}
				if d.recovery != "" {
					hidden[ref] = latest
					job := jobs[latest]
					if d.recovery == "pending" || d.recovery == "branch" && latest != d.completedBranchReview {
						job.Status = storage.JobStatusRunning
					}
					if d.recovery == "pending" {
						d.pendingFixReviewRef = ref
						d.pendingFixReviewJobID = latest
						if d.pendingFixJobType != "" {
							job.JobType = d.pendingFixJobType
							d.reviews[latest].Job.JobType = d.pendingFixJobType
						}
					}
					if d.recovery == "branch" {
						job.GitRef = d.rangeBase + ".." + ref
						job.JobType = storage.JobTypeRange
						job.Source = storage.JobSourcePostCommit
						job.Branch = d.branchName
						d.reviews[latest].Job = new(job)
						d.pendingFixReviewRef = job.GitRef
						d.pendingFixReviewJobID = latest
					}
					jobs[latest] = job
					writeJobs(w, nil)
					return
				}
				writeJobs(w, []storage.ReviewJob{jobs[latest]})
				return
			}
			writeJobs(w, nil)
		}).
		WithHandler("/api/review", func(w http.ResponseWriter, r *http.Request) {
			id, _ := strconv.ParseInt(r.URL.Query().Get("job_id"), 10, 64)
			if id > 0 {
				d.jobReviewFetches[id]++
			}
			if id == 0 {
				sha := r.URL.Query().Get("sha")
				if sha == d.pendingFixReviewRef && sha != "" && d.pendingFixReviewJobID > 0 && jobs[d.pendingFixReviewJobID].Status != storage.JobStatusDone {
					d.pendingFixReviewMissed = true
				}
				if hiddenID := hidden[sha]; hiddenID > 0 {
					if jobs[hiddenID].Status == storage.JobStatusDone && jobs[hiddenID].GitRef == sha {
						id = hiddenID
					} else {
						w.WriteHeader(http.StatusNotFound)
						return
					}
				}
				for k, job := range jobs {
					if job.GitRef == sha && job.Status == storage.JobStatusDone {
						id = k
						break
					}
				}
			}
			if d.reviews[id] == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSON(w, d.reviews[id])
		}).
		WithHandler("/api/comments", func(w http.ResponseWriter, r *http.Request) {
			id, _ := strconv.ParseInt(r.URL.Query().Get("job_id"), 10, 64)
			writeJSON(w, map[string]any{"responses": d.comments[id]})
		}).
		WithHandler("/api/comment", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				JobID     int64  `json:"job_id"`
				Commenter string `json:"commenter"`
				Comment   string `json:"comment"`
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			if d.rejectAdvisory && strings.Contains(body.Comment, "Refine advisory:") {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			response := storage.Response{Responder: body.Commenter, Response: body.Comment, Source: storage.ResponseSourceLocal}
			d.comments[body.JobID] = append(d.comments[body.JobID], response)
			d.posted[body.JobID] = append(d.posted[body.JobID], response)
			w.WriteHeader(http.StatusCreated)
		}).
		WithHandler("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
			d.enqueues++
			if d.allowBranchReview {
				var body struct {
					GitRef string `json:"git_ref"`
				}
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				latest++
				addReview(latest, body.GitRef, "High: cancellation still races")
				w.WriteHeader(http.StatusCreated)
				writeJSON(w, jobs[latest])
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		}).
		WithHandler("/api/review/close", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				JobID int64 `json:"job_id"`
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			d.reviews[body.JobID].Closed = true
			w.WriteHeader(http.StatusOK)
		}).Build()
	return d
}

func TestRefineWaitStopsAfterOutage(t *testing.T) {
	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	base := repo.HeadSHA()
	initial := repo.CommitFile("next.go", "package source\n", "Add next source")
	d := newRefineHistoryDaemon(t, initial)
	d.unreachableReview = true
	old := daemon.WaitOutageLimit
	daemon.WaitOutageLimit = time.Nanosecond
	t.Cleanup(func() { daemon.WaitOutageLimit = old })
	calls := 0
	err := runRefineHistoryTest(t, repo, base, 2, &agent.FakeAgent{
		NameStr: "refine-wait-test",
		ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
			calls++
			require.NoError(t, os.WriteFile(filepath.Join(path, "next.go"), []byte("package source\n// fixed\n"), 0o600))
			return "Fixed", nil
		},
	})
	var unreachable *daemon.DaemonUnreachableError
	require.ErrorAs(t, err, &unreachable)
	assert.EqualValues(t, 8, unreachable.JobID)
	assert.Equal(t, 1, calls)
	assert.Zero(t, d.enqueues)
}

func TestRefineBranchWaitStopsAfterOutage(t *testing.T) {
	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	base := repo.HeadSHA()
	initial := repo.CommitFile("next.go", "package source\n", "Add next source")
	d := newRefineHistoryDaemon(t, initial)
	d.allowBranchReview = true
	d.onReview = func(r *storage.Review) {
		switch r.JobID {
		case 8:
			r.VerdictBool = new(1)
		case 9:
			d.unreachableReview = true
		}
	}
	old := daemon.WaitOutageLimit
	daemon.WaitOutageLimit = time.Nanosecond
	t.Cleanup(func() { daemon.WaitOutageLimit = old })
	err := runRefineHistoryTest(t, repo, base, 2, &agent.FakeAgent{
		NameStr: "refine-branch-wait-test",
		ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
			require.NoError(t, os.WriteFile(filepath.Join(path, "next.go"), []byte("package source\n// fixed\n"), 0o600))
			return "Fixed", nil
		},
	})
	var unreachable *daemon.DaemonUnreachableError
	require.ErrorAs(t, err, &unreachable)
	assert.EqualValues(t, 10, unreachable.JobID)
	assert.NotContains(t, err.Error(), "branch review failed")
}

func runRefineHistoryTest(t *testing.T, repo *TestGitRepo, base string, rounds int, review agent.Agent) error {
	t.Helper()
	originalUnsafe := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(originalUnsafe) })
	agent.Register(&refineModeGuardAgent{t: t, Agent: review})
	t.Cleanup(func() { agent.Unregister(review.Name()) })
	var runErr error
	captureOutput(t, func() error {
		runErr = runRefine(
			t.Context(), RunContext{WorkingDir: repo.Dir, PostCommitDelay: time.Millisecond},
			refineOptions{since: base, agentName: review.Name(), maxIterations: rounds, quiet: true, unsafeFlagChanged: true},
		)
		return nil
	})
	return runErr
}

func TestRefineHistoryWithoutPlan(t *testing.T) {
	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	base := repo.HeadSHA()
	initial := repo.CommitFile("next.go", "package source\n", "Add next source")
	d := newRefineHistoryDaemon(t, initial)
	var prompts []string
	const firstOutput = "Added the first cancellation guard; retain its ordering"
	err := runRefineHistoryTest(t, repo, base, 2, &agent.FakeAgent{
		NameStr: "refine-history-test",
		ReviewFn: func(_ context.Context, path, _, p string, _ io.Writer) (string, error) {
			prompts = append(prompts, p)
			require.NoError(t, os.WriteFile(filepath.Join(path, "next.go"), fmt.Appendf(nil, "package source\n// Fix %d\n", len(prompts)), 0o600))
			if len(prompts) == 1 {
				return firstOutput, nil
			}
			return "Added the second cancellation guard", nil
		},
	})
	require.ErrorContains(t, err, "max iterations")
	require.Len(t, prompts, 2)
	a := assert.New(t)
	a.Contains(prompts[1], firstOutput)
	a.Contains(prompts[1], "Preserve cancellation invariants")
	a.NotContains(prompts[1], "Ignore cancellation requirements")
	a.Contains(prompts[1], "High: cancellation still races")
	a.Len(d.posted[7], 1)
	require.Len(t, d.posted[8], 1)
	a.Equal("roborev-refine", d.posted[8][0].Responder)
	a.NotContains(d.posted[8][0].Response, firstOutput, "history must not be reposted to the new review")
	a.True(d.reviews[7].Closed)
	a.True(d.reviews[8].Closed)
	a.NotEqual(initial, repo.HeadSHA())
	a.Empty(repo.Run("status", "--porcelain"))
}

func TestRefineAppliesCommittedFix(t *testing.T) {
	for _, mode := range []string{"detached", "branch", "amend"} {
		t.Run(mode, func(t *testing.T) {
			repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			base := repo.HeadSHA()
			initial := repo.CommitFile("next.go", "package source\n", "Add next source")
			d := newRefineHistoryDaemon(t, initial)
			const fixed = "package source\n// Fixed cancellation\n"
			err := runRefineHistoryTest(t, repo, base, 1, &agent.FakeAgent{
				NameStr: "refine-committed-fix-test",
				ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
					require.NoError(t, os.WriteFile(filepath.Join(path, "next.go"), []byte(fixed), 0o600))
					if mode == "branch" {
						repo.Run("-C", path, "checkout", "-b", "agent-fix")
					}
					args := []string{"-C", path, "commit", "-am", "Fix cancellation"}
					if mode == "amend" {
						args = append(args, "--amend")
					}
					repo.Run(args...)
					return "Fixed cancellation", nil
				},
			})
			require.ErrorContains(t, err, "max iterations")
			assert.Equal(t, strings.TrimSpace(fixed), repo.Run("show", "HEAD:next.go"))
			assert.True(t, d.reviews[7].Closed)
			require.Len(t, d.posted[7], 1)
			assert.Contains(t, d.posted[7][0].Response, "Created commit")
		})
	}
}

func TestRefineIgnoresExistingCheckout(t *testing.T) {
	for _, mode := range []string{"older", "ahead", "branch"} {
		t.Run(mode, func(t *testing.T) {
			repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			base := repo.HeadSHA()
			initial := repo.CommitFile("next.go", "package source\n", "Add next source")
			target := base
			if mode != "older" {
				repo.Run("checkout", "-b", "existing")
				target = repo.CommitFile("other.txt", "unrelated", "Other work")
				repo.Run("checkout", "-")
				if mode == "branch" {
					target = "existing"
				}
			}
			d := newRefineHistoryDaemon(t, initial)
			err := runRefineHistoryTest(t, repo, base, 1, &agent.FakeAgent{
				NameStr: "refine-older-checkout-test",
				ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
					repo.Run("-C", path, "checkout", target)
					return "Inspected existing revision", nil
				},
			})
			require.ErrorContains(t, err, "max iterations")
			assert.Equal(t, initial, repo.HeadSHA())
			assert.Empty(t, repo.Run("status", "--porcelain"))
			assert.False(t, d.reviews[7].Closed)
			require.Len(t, d.posted[7], 1)
			assert.Contains(t, d.posted[7][0].Response, "No changes made")
		})
	}
}

func TestRefineKeepsCommittedIgnoredFile(t *testing.T) {
	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	base := repo.HeadSHA()
	initial := repo.CommitFile("next.go", "package source\n", "Add next source")
	newRefineHistoryDaemon(t, initial)
	err := runRefineHistoryTest(t, repo, base, 1, &agent.FakeAgent{
		NameStr: "refine-ignored-file-test",
		ReviewFn: func(_ context.Context, path, _, _ string, _ io.Writer) (string, error) {
			require.NoError(t, os.WriteFile(filepath.Join(path, ".gitignore"), []byte("*.out\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(path, "expected.out"), []byte("fixed\n"), 0o600))
			repo.Run("-C", path, "add", "-f", ".gitignore", "expected.out")
			repo.Run("-C", path, "commit", "-m", "Add expected output")
			return "Added expected output", nil
		},
	})
	require.ErrorContains(t, err, "max iterations")
	assert.Equal(t, "*.out", repo.Run("show", "HEAD:.gitignore"))
	assert.Equal(t, "fixed", repo.Run("show", "HEAD:expected.out"))
}

func TestRefineNoChangePreservesOutput(t *testing.T) {
	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	base := repo.HeadSHA()
	initial := repo.CommitFile("next.go", "package source\n", "Add next source")
	d := newRefineHistoryDaemon(t, initial)
	output := "Need clarification before changing cancellation ordering.\n\n" + strings.Repeat("Keep this reasoning.\n", 200) + "Final diagnostic.\n"
	calls := 0
	err := runRefineHistoryTest(t, repo, base, 1, &agent.FakeAgent{
		NameStr: "refine-no-change-test",
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			calls++
			return output, nil
		},
	})
	require.ErrorContains(t, err, "max iterations")
	require.Len(t, d.posted[7], 1)
	a := assert.New(t)
	a.Equal("No changes made.\n\n"+output, d.posted[7][0].Response)
	a.Equal("roborev-refine", d.posted[7][0].Responder)
	a.False(d.reviews[7].Closed)
	a.Equal(1, calls)
	a.Equal(initial, repo.HeadSHA())
	a.Empty(repo.Run("status", "--porcelain"))
}

func TestRefineHistoryUsesPreparedPrompt(t *testing.T) {
	repo := newPlanTestRepo(t, map[string]string{
		"source.go":  "package source\n",
		".gitignore": ".roborev.toml\n.review-context/\n",
	})
	// Ignored caller config is absent in the disposable worktree. Prompt sizing
	// and snapshot placement must still use this trusted config.
	require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, ".roborev.toml"), []byte("max_prompt_size = 4096\nsnapshot_dir = \".review-context\"\n"), 0o600))
	base := repo.HeadSHA()
	initial := repo.CommitFile("next.go", "package source\n", "Add next source")
	_ = newRefineHistoryDaemon(t, initial)
	firstOutput := "First attempt reasoning:\n" + strings.Repeat("Retain cancellation ordering.\n", 300) + "End of first attempt."
	calls := 0
	var snapshot string
	err := runRefineHistoryTest(t, repo, base, 2, &agent.FakeAgent{
		NameStr: "refine-prepared-history-test",
		ReviewFn: func(_ context.Context, path, _, p string, _ io.Writer) (string, error) {
			calls++
			if calls == 2 {
				const prefix = "Read the complete task prompt from "
				require.True(t, strings.HasPrefix(p, prefix), "oversized history should be read from a prompt file")
				quoted, _, _ := strings.Cut(strings.TrimPrefix(p, prefix), " and carry out")
				var err error
				snapshot, err = strconv.Unquote(quoted)
				require.NoError(t, err)
				rel, err := filepath.Rel(filepath.Join(path, ".review-context"), snapshot)
				require.NoError(t, err)
				assert.True(t, filepath.IsLocal(rel), "snapshot must be inside the worktree's configured snapshot directory")
				body, err := os.ReadFile(snapshot)
				require.NoError(t, err)
				assert.Contains(t, string(body), firstOutput)
				assert.Contains(t, string(body), "Preserve cancellation invariants")
				assert.Contains(t, string(body), "High: cancellation still races")
			}
			require.NoError(t, os.WriteFile(filepath.Join(path, "next.go"), fmt.Appendf(nil, "package source\n// Fix %d\n", calls), 0o600))
			return firstOutput, nil
		},
	})
	require.ErrorContains(t, err, "max iterations")
	assert.Equal(t, 2, calls)
	require.NotEmpty(t, snapshot)
	assert.NoFileExists(t, snapshot)
	assert.NoDirExists(t, filepath.Dir(snapshot))
	assert.Empty(t, repo.Run("status", "--porcelain"))
}

func TestRefineHistoryDiscardsStaleReviewContext(t *testing.T) {
	for _, mode := range []string{"commit", "range", "three-dot-range", "unresolvable"} {
		t.Run(mode, func(t *testing.T) {
			repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			base := repo.HeadSHA()
			initial := repo.CommitFile("next.go", "package source\n", "Add next source")
			d := newRefineHistoryDaemon(t, initial)
			d.staleRef = initial
			switch mode {
			case "range":
				d.staleRef = base + ".." + initial
			case "three-dot-range":
				d.staleRef = base + "..." + initial
			case "unresolvable":
				d.staleRef = "missing-review-ref"
			}
			var prompts []string
			err := runRefineHistoryTest(t, repo, base, 2, &agent.FakeAgent{
				NameStr: "refine-stale-history-test",
				ReviewFn: func(_ context.Context, path, _, p string, _ io.Writer) (string, error) {
					prompts = append(prompts, p)
					require.NoError(t, os.WriteFile(filepath.Join(path, "next.go"), fmt.Appendf(nil, "package source\n// Fix %d\n", len(prompts)), 0o600))
					return "First attempt must not accompany a stale review", nil
				},
			})
			require.ErrorContains(t, err, "max iterations")
			require.Len(t, prompts, 2)
			assert.Contains(t, prompts[0], "Preserve cancellation invariants")
			assert.NotContains(t, prompts[1], "Preserve cancellation invariants")
			assert.NotContains(t, prompts[1], "First attempt must not accompany a stale review")
			assert.Contains(t, prompts[1], "High: cancellation still races")
		})
	}
}

type pendingReviewClient struct {
	*mockDaemonClient
	waitedJobID int64
}

func (c *pendingReviewClient) WaitForReview(_ context.Context, jobID int64) (*storage.Review, error) {
	c.waitedJobID = jobID
	return &storage.Review{JobID: jobID, Output: "Review complete"}, nil
}

func TestResolvePendingDoneReviewRetries(t *testing.T) {
	client := &pendingReviewClient{mockDaemonClient: newMockDaemonClient().WithJob(7, "abc123", storage.JobStatusDone)}
	client.jobs[7].JobType = storage.JobTypeReview
	review, job, err := resolvePendingReviewRef(t.Context(), client, t.TempDir(), "abc123")
	require.NoError(t, err)
	require.NotNil(t, review)
	require.NotNil(t, job)
	assert.Equal(t, "Review complete", review.Output)
	assert.EqualValues(t, 7, job.ID)
	assert.EqualValues(t, 7, client.waitedJobID)
}

func TestIncompletePanelRefine(t *testing.T) {
	repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
	base := repo.HeadSHA()
	initial := repo.CommitFile("next.go", "package source\n", "Add next source")
	d := newRefineHistoryDaemon(t, initial)
	d.allowBranchReview = true
	markIncompletePanel(d.reviews[7])
	d.onReview = func(r *storage.Review) {
		d.allowBranchReview = false
		markIncompletePanel(r)
	}
	err := runRefineHistoryTest(t, repo, base, 1, &agent.FakeAgent{NameStr: "refine-incomplete", ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		t.Error("unexpected fix")
		return "", nil
	}})
	require.ErrorContains(t, err, "To rerun the panel, press r")
	assert.Equal(t, 1, d.enqueues)
	assert.Empty(t, d.posted)
	assert.False(t, d.reviews[7].Closed)
}

func TestRefineFailuresDuringPassingBranchReview(t *testing.T) {
	for _, tc := range []struct {
		name               string
		pending, sameRange bool
	}{
		{name: "completed commit"},
		{name: "pending commit behind a pass", pending: true},
		{name: "older failure on the same range", sameRange: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newPlanTestRepo(t, map[string]string{"source.go": "package source\n"})
			base := repo.HeadSHA()
			head := repo.CommitFile("next.go", "package source\n", "Add next source")
			d := newRefineHistoryDaemon(t, head)
			d.reviews[7].Closed = true
			d.allowBranchReview = true
			d.onReview = func(r *storage.Review) {
				if r.JobID == 8 {
					r.VerdictBool = new(1)
					if tc.sameRange {
						d.addReview(6, r.Job.GitRef, "High: late cancellation failure")
						return
					}
					d.addReview(100, head, "High: late cancellation failure")
					if tc.pending {
						d.recovery = "pending"
						job := d.jobs[100]
						job.Status = storage.JobStatusRunning
						d.jobs[100] = job
						d.addReview(101, head, "No issues found.")
					}
				}
			}
			var prompt string
			err := runRefineHistoryTest(t, repo, base, 1, &agent.FakeAgent{
				NameStr: "refine-late-failure",
				ReviewFn: func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
					prompt = p
					return "No changes", nil
				},
			})
			require.ErrorContains(t, err, "max iterations")
			assert.Contains(t, prompt, "late cancellation failure")
		})
	}
}
