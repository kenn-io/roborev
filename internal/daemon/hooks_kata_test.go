package daemon

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gen "go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/kata/katafake"
	"go.kenn.io/roborev/internal/kata/katatest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestKataCreateRequestFailed(t *testing.T) {
	hook := config.HookConfig{Type: "kata"}
	event := Event{Type: "review.failed", JobID: 7, RepoName: "myrepo", SHA: "abc123def456", Agent: "codex", Error: "boom", TS: time.Unix(1700000000, 0).UTC()}

	req, ok := kataCreateRequest(hook, event, kataCommit{})
	require.True(t, ok)
	assert.Contains(t, req.Title, "Review failed for myrepo")
	assert.Contains(t, req.Title, "roborev show 7")
	require.NotNil(t, req.Priority)
	assert.Equal(t, 1, *req.Priority)
	assert.Contains(t, req.Labels, "roborev")
	assert.Contains(t, req.Labels, "review-failed")
	assert.Equal(t, "roborev:7:review.failed:abc123def456", req.IdempotencyKey)
	assert.Contains(t, req.Body, "boom")
	assert.Contains(t, req.Body, "roborev show 7")
}

func TestKataCreateRequestPrefersUUID(t *testing.T) {
	hook := config.HookConfig{Type: "kata"}
	jobUUID := testUUID("uuid-abc")
	event := Event{Type: "review.failed", JobID: 7, JobUUID: &jobUUID, SHA: "deadbeef"}
	req, ok := kataCreateRequest(hook, event, kataCommit{})
	require.True(t, ok)
	assert.Equal(t, "roborev:job:"+jobUUID.String()+":review.failed", req.IdempotencyKey) //nolint:forbidigo // Kata idempotency key text boundary.
}

func TestKataCreateRequestFindings(t *testing.T) {
	p := 4
	hook := config.HookConfig{Type: "kata", Project: "proj", Labels: []string{"team"}, Priority: &p}
	event := Event{Type: "review.completed", Verdict: "F", JobID: 9, RepoName: "r", SHA: "deadbeef", Findings: "## Bug\nbad"}

	req, ok := kataCreateRequest(hook, event, kataCommit{})
	require.True(t, ok)
	assert.Equal(t, "proj", req.Project)
	assert.Equal(t, 4, *req.Priority) // configured priority wins
	assert.Contains(t, req.Labels, "team")
	assert.Contains(t, req.Labels, "review-finding")
	assert.Contains(t, req.Body, "roborev fix 9")
	assert.Contains(t, req.Body, "bad")
	assert.Contains(t, req.Body, "\n\nFix:")
}

func TestKataCreateRequestPassingSkipped(t *testing.T) {
	_, ok := kataCreateRequest(config.HookConfig{Type: "kata"}, Event{Type: "review.completed", Verdict: "P", JobID: 1}, kataCommit{})
	assert.False(t, ok)
}

func TestKataHookBodyTruncated(t *testing.T) {
	event := Event{Type: "review.completed", Verdict: "F", JobID: 2, SHA: "s", Findings: strings.Repeat("x", kataHookMaxBodyBytes*2)}
	req, ok := kataCreateRequest(config.HookConfig{Type: "kata"}, event, kataCommit{})
	require.True(t, ok)
	assert.LessOrEqual(t, len(req.Body), kataHookMaxBodyBytes+64)
	assert.Contains(t, req.Body, "truncated")
}

func TestRunKataHookCreatesAndLogs(t *testing.T) {
	var buf strings.Builder
	fake := &katatest.FakeClient{CreateResult: kata.CreateResult{ShortID: "new1"}}
	hr := &HookRunner{
		logger:        log.New(&buf, "", 0),
		newKataClient: func(string) kata.Client { return fake },
	}
	hr.wg.Add(1)
	hr.runKataHook(config.HookConfig{Type: "kata", Project: "p"}, Event{Type: "review.failed", JobID: 5, SHA: "x"}, t.TempDir())

	require.Len(t, fake.CreateReqs, 1)
	assert.Equal(t, "kata hook: created issue new1 (job 5)\n", buf.String())
}

func TestRunKataHookLogsReturnedAuthor(t *testing.T) {
	for _, tc := range []struct {
		name, author, want string
		reused             bool
	}{
		{"created with author", "service-writer", "kata hook: created issue new1 (job 5, author service-writer)", false},
		{"reused with author", "original-writer", "kata hook: reused issue new1 (job 5, author original-writer)", true},
		{"reused without author", "", "kata hook: reused issue new1 (job 5)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf strings.Builder
			fake := &katatest.FakeClient{CreateResult: kata.CreateResult{ShortID: "new1", Reused: tc.reused, Attribution: kata.Attribution{Author: tc.author}}}
			hr := &HookRunner{logger: log.New(&buf, "", 0), newKataClient: func(string) kata.Client { return fake }}
			hr.wg.Add(1)
			hr.runKataHook(config.HookConfig{Type: "kata", Project: "p"}, Event{Type: "review.failed", JobID: 5, SHA: "x"}, t.TempDir())
			require.Len(t, fake.CreateReqs, 1)
			assert.Equal(t, tc.want+"\n", buf.String())
		})
	}
}

func TestLegacyKataHookEligibility(t *testing.T) {
	for _, tc := range []struct {
		name, source, role, ciBase, jobType string
		eligible, suppressed                bool
	}{
		{"standalone", "", "", "", storage.JobTypeReview, true, false},
		{"synthesis", "", storage.PanelRoleSynthesis, "", storage.JobTypeSynthesis, true, false},
		{"ci source", storage.JobSourceCI, "", "", storage.JobTypeReview, true, false},
		{"ci base", "", "", "main", storage.JobTypeReview, true, false},
		{"ci synthesis", storage.JobSourceCI, storage.PanelRoleSynthesis, "", storage.JobTypeSynthesis, true, false},
		{"panel member", "", storage.PanelRoleMember, "", storage.JobTypeReview, false, false},
		{"rebuttal", storage.JobSourceRebuttal, "", "", storage.JobTypeReview, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newWorkerTestContext(t, 1)
			job := env.createAndClaimJob(t, "legacy-"+tc.name, "worker")
			_, err := env.DB.ExecContext(t.Context(), `UPDATE review_jobs SET source = ?, panel_role = ?, ci_base_branch = ?, job_type = ? WHERE id = ?`, tc.source, tc.role, tc.ciBase, tc.jobType, job.ID)
			require.NoError(t, err)
			job, err = env.DB.GetJobByIDContext(t.Context(), job.ID)
			require.NoError(t, err)
			for _, apiEnabled := range []bool{false, true} {
				for _, eventType := range []string{"review.completed", "review.failed"} {
					t.Run(fmt.Sprintf("api=%t/%s", apiEnabled, eventType), func(t *testing.T) {
						var webhooks atomic.Int32
						server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
							webhooks.Add(1)
							w.WriteHeader(http.StatusNoContent)
						}))
						t.Cleanup(server.Close)
						cfg := config.DefaultConfig()
						cfg.Integrations.Kata.Enabled = apiEnabled
						cfg.Hooks = []config.HookConfig{{Type: "kata", Event: "review.*", Project: "reviews"}, {Type: "webhook", Event: "review.*", URL: server.URL}}
						fake := &katatest.FakeClient{CreateResult: kata.CreateResult{ShortID: "new1"}}
						runner := NewHookRunner(NewStaticConfig(cfg), env.Broadcaster, log.New(io.Discard, "", 0), env.DB)
						t.Cleanup(runner.Stop)
						runner.newKataClient = func(string) kata.Client { return fake }
						event := eventForJob(eventType, job, job.ID)
						event.Verdict, event.Findings, event.Error = "F", "finding", "failed"
						if tc.suppressed {
							event.Verdict = "" // The worker clears rebuttal verdicts.
						}
						assert.Equal(t, tc.suppressed, event.SuppressHooks)
						assert.Equal(t, suppressKataHooks(job), event.SuppressKataHooks)
						env.Broadcaster.Broadcast(event)
						runner.WaitUntilIdle()
						if tc.eligible {
							require.Len(t, fake.CreateReqs, 1)
							if eventType == "review.completed" {
								assert.Contains(t, fake.CreateReqs[0].Body, "finding")
							} else {
								assert.Contains(t, fake.CreateReqs[0].Body, "failed")
							}
						} else {
							assert.Empty(t, fake.CreateReqs)
						}
						if tc.suppressed {
							assert.Zero(t, webhooks.Load())
						} else {
							assert.EqualValues(t, 1, webhooks.Load(), "other hook types still run")
						}
					})
				}
			}
		})
	}
}

func TestFindingsHookPreservesFailedReviewDiagnostic(t *testing.T) {
	env := newWorkerTestContext(t, 1)
	job := env.createAndClaimJob(t, "failed-with-findings-hook", "worker")
	cfg := config.DefaultConfig()
	cfg.Hooks = []config.HookConfig{{Type: "kata", Event: "review.*", Project: "reviews", Findings: "comments"}}
	fake := &katatest.FakeClient{CreateResult: kata.CreateResult{ShortID: "new1"}}
	runner := NewHookRunner(NewStaticConfig(cfg), env.Broadcaster, log.New(io.Discard, "", 0), env.DB)
	t.Cleanup(runner.Stop)
	runner.newKataClient = func(string) kata.Client { return fake }
	event := eventForJob("review.failed", job, job.ID)
	event.Error = "review execution failed"
	env.Broadcaster.Broadcast(event)
	runner.WaitUntilIdle()
	require.Len(t, fake.CreateReqs, 1)
	assert.Contains(t, fake.CreateReqs[0].Body, "review execution failed")
	assert.Contains(t, fake.CreateReqs[0].Labels, "review-failed")
}

func TestSummaryHookDoesNotDiscloseFailedReviewDiagnostic(t *testing.T) {
	env := newWorkerTestContext(t, 1)
	job := env.createAndClaimJob(t, "failed-with-summary-hook", "worker")
	cfg := config.DefaultConfig()
	cfg.Hooks = []config.HookConfig{{Type: "kata", Event: "review.*", Project: "reviews", Findings: "summary"}}
	fake := &katatest.FakeClient{CreateResult: kata.CreateResult{ShortID: "new1"}}
	runner := NewHookRunner(NewStaticConfig(cfg), env.Broadcaster, log.New(io.Discard, "", 0), env.DB)
	t.Cleanup(runner.Stop)
	runner.newKataClient = func(string) kata.Client { return fake }
	event := eventForJob("review.failed", job, job.ID)
	event.Error = "synthetic private diagnostic"
	env.Broadcaster.Broadcast(event)
	runner.WaitUntilIdle()
	require.Len(t, fake.CreateReqs, 1)
	assert.NotContains(t, fake.CreateReqs[0].Body, event.Error)
	assert.Contains(t, fake.CreateReqs[0].Labels, "review-failed")
}

func TestLegacyKataEventSurvivesMissingJob(t *testing.T) {
	for _, failure := range []string{"deleted", "closed database"} {
		for _, eventType := range []string{"review.completed", "review.failed"} {
			t.Run(failure+"/"+eventType, func(t *testing.T) {
				env := newWorkerTestContext(t, 1)
				job := env.createAndClaimJob(t, "queued-hook", "worker")
				event := eventForJob(eventType, job, job.ID)
				event.Verdict, event.Findings, event.Error = "F", "finding", "failed"
				if failure == "deleted" {
					require.NoError(t, env.DB.DeleteRepoContext(t.Context(), env.Repo.ID, true))
				} else {
					require.NoError(t, env.DB.Close())
				}
				cfg := config.DefaultConfig()
				cfg.Hooks = []config.HookConfig{{Type: "kata", Event: "review.*", Project: "reviews"}}
				fake := &katatest.FakeClient{CreateResult: kata.CreateResult{ShortID: "new1"}}
				runner := NewHookRunner(NewStaticConfig(cfg), env.Broadcaster, log.New(io.Discard, "", 0), env.DB)
				t.Cleanup(runner.Stop)
				runner.newKataClient = func(string) kata.Client { return fake }
				env.Broadcaster.Broadcast(event)
				runner.WaitUntilIdle()
				require.Len(t, fake.CreateReqs, 1)
			})
		}
	}
}

func TestRunKataHookLogsNoBinding(t *testing.T) {
	var buf strings.Builder
	fake := &katatest.FakeClient{BindingErr: kata.ErrNoBinding}
	hr := &HookRunner{
		logger:        log.New(&buf, "", 0),
		newKataClient: func(string) kata.Client { return fake },
	}
	hr.wg.Add(1)
	hr.runKataHook(config.HookConfig{Type: "kata"}, Event{Type: "review.failed", JobID: 5, SHA: "x"}, t.TempDir())

	assert.Empty(t, fake.CreateReqs, "must not create without a binding")
	assert.Contains(t, buf.String(), "no .kata.toml binding")
}

// runKataHookFor files the event through runKataHook in repoDir and returns
// the requests the fake Kata client received.
func runKataHookFor(t *testing.T, event Event, repoDir string) []kata.CreateReq {
	t.Helper()
	var buf strings.Builder
	fake := &katatest.FakeClient{CreateResult: kata.CreateResult{ShortID: "new1"}}
	hr := &HookRunner{
		logger:        log.New(&buf, "", 0),
		newKataClient: func(string) kata.Client { return fake },
	}
	hr.wg.Add(1)
	hr.runKataHook(config.HookConfig{Type: "kata", Project: "p"}, event, repoDir)
	return fake.CreateReqs
}

func TestRunKataHookLinksLandedCommitAndPullRequest(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	parent := repo.CommitFile("app.txt", "one\n", "initial")
	landed := repo.CommitFile("app.txt", "two\n", "fix(api): validate input (#42)")
	repo.Run("remote", "add", "origin", "https://x-access-token:hidden-secret@github.com/acme/api.git")

	reqs := runKataHookFor(t, Event{
		Type: "review.completed", Verdict: "F", JobID: 9, RepoName: "api",
		SHA: parent + ".." + landed, PanelRole: storage.PanelRoleSynthesis,
		Source: storage.JobSourceCIBranch, Findings: "- [P1] Missing validation",
	}, repo.Path())

	require.Len(t, reqs, 1)
	req := reqs[0]
	assert.Equal(t, "Review findings for api ("+landed[:7]+"): fix(api): validate input (#42)", req.Title,
		"the title names the landed commit, not the start of the reviewed range")
	assert.Contains(t, req.Body, "- commit link: https://github.com/acme/api/commit/"+landed+"\n")
	assert.Contains(t, req.Body, "- pull request: https://github.com/acme/api/pull/42\n")
	assert.Contains(t, req.Body, "Missing validation")
	assert.NotContains(t, req.Body, "hidden-secret", "remote credentials stay out of issue text")
}

func TestRunKataHookKeysLandedCommitIssuesByCommit(t *testing.T) {
	assert := assert.New(t)
	repo := testutil.NewGitRepo(t)
	parent := repo.CommitFile("app.txt", "one\n", "initial")
	landed := repo.CommitFile("app.txt", "two\n", "change")
	repo.Run("remote", "add", "origin", "https://github.com/acme/api.git")
	// A fork of the same history: same commits and name, another repository.
	fork := filepath.Join(t.TempDir(), "fork")
	out, err := exec.CommandContext(t.Context(), "git", "clone", "--quiet", repo.Path(), fork).CombinedOutput()
	require.NoError(t, err, "%s", out)
	out, err = exec.CommandContext(t.Context(), "git", "-C", fork, "remote", "set-url", "origin",
		"https://github.com/fork/api.git").CombinedOutput()
	require.NoError(t, err, "%s", out)

	file := func(run, source, name, repoPath string) kata.CreateReq {
		reqs := runKataHookFor(t, Event{
			Type: "review.completed", Verdict: "F", JobID: 9, JobUUID: testUUIDPtr(run),
			Repo: repoPath, RepoName: name,
			SHA: parent + ".." + landed, PanelRole: storage.PanelRoleSynthesis, Source: source,
		}, repoPath)
		require.Len(t, reqs, 1)
		return reqs[0]
	}

	first := file("first run", storage.JobSourceCIBranch, "api", repo.Path()).IdempotencyKey
	assert.Contains(first, ":"+landed+":review.completed")
	assert.NotContains(first, "acme", "repository locations stay out of the issue tracker's key")
	assert.Equal(first, file("rerun", storage.JobSourceCIBranch, "api", repo.Path()).IdempotencyKey,
		"a rerun reuses the landed commit's issue")
	assert.Equal(first, file("renamed", storage.JobSourceCIBranch, "service", repo.Path()).IdempotencyKey,
		"renaming the repository keeps its issue")
	assert.NotEqual(first, file("fork", storage.JobSourceCIBranch, "api", fork).IdempotencyKey,
		"a same-named repository with the same commit files its own issue")
	assert.Equal("roborev:job:"+testUUID("first run").String()+":review.completed", //nolint:forbidigo // Kata idempotency key text boundary.
		file("first run", storage.JobSourceCI, "api", repo.Path()).IdempotencyKey, "other reviews keep one issue per job")
}

func TestRunKataHookLinksMergeCommitPullRequest(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("app.txt", "one\n", "initial")
	landed := repo.CommitFile("app.txt", "two\n", "Merge pull request #7 from acme/feature")
	repo.Run("remote", "add", "origin", "git@github.com:acme/api.git")

	reqs := runKataHookFor(t, Event{Type: "review.completed", Verdict: "F", JobID: 9, SHA: landed}, repo.Path())
	require.Len(t, reqs, 1)
	assert.Contains(t, reqs[0].Body, "- pull request: https://github.com/acme/api/pull/7\n")
}

func TestRunKataHookOmitsLinksForOtherHosts(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	landed := repo.CommitFile("app.txt", "one\n", "change (#3)")
	repo.Run("remote", "add", "origin", "https://git.example.org/acme/api.git")

	reqs := runKataHookFor(t, Event{Type: "review.completed", Verdict: "F", JobID: 9, SHA: landed}, repo.Path())
	require.Len(t, reqs, 1)
	assert.NotContains(t, reqs[0].Body, "link:")
	assert.NotContains(t, reqs[0].Body, "pull request:")
	assert.Contains(t, reqs[0].Title, "change (#3)")
}

func TestRunKataHookFilesPanelResultOnce(t *testing.T) {
	member := Event{Type: "review.completed", Verdict: "F", JobID: 3, SHA: "x", PanelRole: storage.PanelRoleMember}
	assert.Empty(t, runKataHookFor(t, member, t.TempDir()), "a member's findings arrive through the synthesis")
	failedMember := Event{Type: "review.failed", JobID: 4, SHA: "x", PanelRole: storage.PanelRoleMember, Error: "boom"}
	assert.Empty(t, runKataHookFor(t, failedMember, t.TempDir()))

	repo := testutil.NewGitRepo(t)
	repo.CommitFile("app.txt", "one\n", "initial")
	missing := strings.Repeat("0123456789", 4)
	synthesis := Event{
		Type: "review.completed", Verdict: "F", JobID: 5, RepoName: "api",
		SHA: missing, PanelRole: storage.PanelRoleSynthesis,
	}
	reqs := runKataHookFor(t, synthesis, repo.Path())
	require.Len(t, reqs, 1, "an issue is filed even when the commit cannot be read")
	assert.Contains(t, reqs[0].Title, missing[:7], "the issue still names the reviewed commit")
}

func TestPanelFailureSummaryReachesOnlyKataHooks(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "command-hook-fired")
	cfg := &config.Config{Hooks: []config.HookConfig{
		{Event: "review.failed", Type: "kata", Project: "p"},
		{Event: "review.failed", Command: touchCmd(marker)},
	}}
	hr, broadcaster := setupRunner(t, cfg)
	fake := &katatest.FakeClient{CreateResult: kata.CreateResult{ShortID: "new1"}}
	hr.newKataClient = func(string) kata.Client { return fake }

	broadcaster.Broadcast(Event{
		Type: "review.failed", JobID: 8, SHA: "x", Repo: t.TempDir(),
		PanelRole: storage.PanelRoleSynthesis, Error: "all review agents failed",
		SuppressHooks: true, PanelFailureSummary: true,
	})
	hr.WaitUntilIdle()

	require.Len(t, fake.CreateReqs, 1, "Kata hooks skip reviewer failures, so the panel failure is their issue")
	assert.Contains(t, fake.CreateReqs[0].Body, "all review agents failed")
	assert.NoFileExists(t, marker, "command hooks already ran for each reviewer's failure")
}

// kataOnPathMarker puts a kata executable first on PATH that records every
// run, so a test can prove the daemon never starts it.
func kataOnPathMarker(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the kata executable")
	}
	bin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "kata-was-run")
	script := "#!/bin/sh\necho \"$@\" >> " + marker + "\nexit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "kata"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker
}

func kataConnectionConfig(fake *katafake.Server) *config.Config {
	cfg := config.DefaultConfig()
	cfg.Integrations.Kata = config.KataIntegrationConfig{
		Enabled: true, Endpoint: fake.URL(), APIKey: "synthetic-kata-credential",
		DefaultProject: "reviews", Teammate: "roborev",
	}
	return cfg
}

func newKataHookRunner(t *testing.T, cfg *config.Config, logger *log.Logger) *HookRunner {
	t.Helper()
	hr := NewHookRunner(NewStaticConfig(cfg), NewBroadcaster(), logger)
	t.Cleanup(hr.Stop)
	return hr
}

func TestKataHookProjectPrecedence(t *testing.T) {
	bound := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bound, ".kata.toml"), []byte("version = 1\n[project]\nname = \"other\"\n"), 0o600))
	tests := []struct {
		name, workdir, hookProject, wantPath string
		// byName marks the case that selects its project by name, so the
		// request it sends can be checked without an alias lookup first.
		byName bool
	}{
		{"unbound uses default project", t.TempDir(), "", "/api/v1/projects/7/issues", true},
		{"hook project wins over a binding", bound, "reviews", "/api/v1/projects/7/issues", false},
		{"binding wins over the default project", bound, "", "/api/v1/projects/8/issues", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := katafake.New(t)
			// A committed binding resolves through the server's alias
			// registry; this workspace is bound to "other".
			fake.Override = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/api/v1/projects/resolve" {
					return false
				}
				canonical := fake.Projects[1]
				fake.Reply(w, gen.ProjectResolveBody{Project: canonical, Alias: gen.ProjectAlias{
					AliasIdentity: "local://" + tt.workdir, AliasKind: "local", ID: 1, ProjectID: canonical.ID, CreatedAt: time.Unix(0, 0).UTC(),
				}})
				return true
			}
			fake.Principal = "kata-service"
			var buf strings.Builder
			hr := newKataHookRunner(t, kataConnectionConfig(fake), log.New(&buf, "", 0))
			hr.wg.Add(1)
			hr.runKataHook(config.HookConfig{Type: "kata", Project: tt.hookProject}, Event{Type: "review.failed", JobID: 5, SHA: "x"}, tt.workdir)
			var posts []string
			var issuePosts []katafake.Request
			projectReads := 0
			for _, r := range fake.Requests() {
				if r.Method == http.MethodGet && r.Path == "/api/v1/projects" {
					projectReads++
				}
				if r.Method == http.MethodPost {
					posts = append(posts, r.Path)
					if strings.HasSuffix(r.Path, "/issues") {
						issuePosts = append(issuePosts, r)
					}
				}
			}
			require.NotEmpty(t, posts)
			if tt.byName {
				assert.Equal(t, 1, projectReads, "create resolves the project once")
				require.Len(t, issuePosts, 1)
				body := issuePosts[0].JSON(t)
				assert.Equal(t, "roborev", body["actor"])
				assert.Contains(t, body["title"], "Review failed")
				assert.Equal(t, "Bearer synthetic-kata-credential", issuePosts[0].Header.Get("Authorization"))
				assert.NotEmpty(t, issuePosts[0].Header.Get("Idempotency-Key"))
			}
			assert.Contains(t, buf.String(), "created issue")
			assert.Contains(t, buf.String(), "author kata-service")
			assert.NotContains(t, buf.String(), "synthetic-kata-credential")
			assert.Equal(t, tt.wantPath, posts[len(posts)-1], "the issue files into the selected project")
			for _, p := range posts[:len(posts)-1] {
				assert.Equal(t, "/api/v1/projects/resolve", p, "a committed binding resolves through the server's alias registry")
			}
		})
	}
}

func TestKataHookWithABrokenConnectionFailsVisiblyAndNeverShellsOut(t *testing.T) {
	marker := kataOnPathMarker(t)
	cfg := config.DefaultConfig()
	cfg.Integrations.Kata = config.KataIntegrationConfig{Enabled: true, Endpoint: "https://kata.example.com", APIKeyFile: filepath.Join(t.TempDir(), "missing"), Teammate: "roborev"}
	var buf strings.Builder
	hr := newKataHookRunner(t, cfg, log.New(&buf, "", 0))
	hr.wg.Add(1)
	hr.runKataHook(config.HookConfig{Type: "kata", Project: "p"}, Event{Type: "review.failed", JobID: 5, SHA: "x"}, t.TempDir())
	assert.Contains(t, buf.String(), "kata hook error")
	assert.Contains(t, buf.String(), "api_key_file")
	assert.NoFileExists(t, marker)
}

func TestKataHookKeepsTheCLIWhenTheConnectionIsOff(t *testing.T) {
	hr := newKataHookRunner(t, config.DefaultConfig(), nil)
	_, isCLI := hr.newKataClient(t.TempDir()).(*kata.CLIClient)
	assert.True(t, isCLI)
	hr = NewHookRunner(nil, NewBroadcaster(), nil)
	t.Cleanup(hr.Stop)
	_, isCLI = hr.newKataClient(t.TempDir()).(*kata.CLIClient)
	assert.True(t, isCLI, "a runner without a config source behaves as before")
}
