package daemon

import (
	"errors"
	"net/http"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

const (
	claudeTrailer = "\n\nCo-authored-by: Claude <noreply@anthropic.com>"
	codexTrailer  = "\n\nCo-authored-by: Codex <codex@openai.com>"
)

func TestEnqueueAvoidsAuthorAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PathWithOnlyGit needs symlinks")
	}
	const noBackup = "no other agent is configured as the review backup"
	for _, tc := range []struct {
		name         string
		off          bool
		commits      []string // Trailers of each commit in the reviewed range
		available    []string
		backup       string
		req          daemonapi.EnqueueRequest
		wantAgent    string
		wantModel    string
		wantBackup   string
		wantBackupMd string
		wantAuthors  []string
		wantReason   string
	}{
		{
			name: "setting off", off: true, commits: []string{codexTrailer},
			wantAgent: "codex", wantModel: "codex-model",
		},
		{
			name: "CI pull request", commits: []string{codexTrailer},
			req:       daemonapi.EnqueueRequest{Source: storage.JobSourceCI},
			wantAgent: "codex", wantModel: "codex-model",
		},
		{
			name: "CI branch", commits: []string{codexTrailer},
			req:       daemonapi.EnqueueRequest{Source: storage.JobSourceCIBranch},
			wantAgent: "codex", wantModel: "codex-model",
		},
		{
			name: "review agent wrote it", commits: []string{codexTrailer},
			req:       daemonapi.EnqueueRequest{Source: storage.JobSourcePostCommit},
			wantAgent: "claude-code", wantModel: "claude-model",
			wantBackup: "codex", wantBackupMd: "codex-model",
			wantAuthors: []string{"codex"},
		},
		{
			name: "review prompt with a range", commits: []string{codexTrailer, ""},
			req:       daemonapi.EnqueueRequest{ReviewPrompt: "Review the changes."},
			wantAgent: "claude-code", wantModel: "claude-model",
			wantBackup: "codex", wantBackupMd: "codex-model",
			wantAuthors: []string{"codex"},
		},
		{
			name: "backup agent wrote it", commits: []string{claudeTrailer},
			req:       daemonapi.EnqueueRequest{Source: storage.JobSourcePostCommit},
			wantAgent: "codex", wantModel: "codex-model",
			wantAuthors: []string{"claude-code"},
		},
		{
			name: "no agent trailer", commits: []string{""},
			wantAgent: "codex", wantModel: "codex-model",
		},
		{
			name: "one commit of a range", commits: []string{"", codexTrailer, ""},
			wantAgent: "claude-code", wantModel: "claude-model",
			wantBackup: "codex", wantBackupMd: "codex-model",
			wantAuthors: []string{"codex"},
		},
		{
			name: "both agents wrote a range", commits: []string{codexTrailer, claudeTrailer},
			wantAgent: "codex", wantModel: "codex-model",
			wantAuthors: []string{"claude-code", "codex"},
			wantReason:  "backup agent claude-code also wrote these commits",
		},
		{
			name: "no backup", commits: []string{codexTrailer}, backup: "none",
			wantAgent: "codex", wantModel: "codex-model",
			wantAuthors: []string{"codex"}, wantReason: noBackup,
		},
		{
			name: "backup is the same agent", commits: []string{codexTrailer}, backup: "codex",
			wantAgent: "codex", wantModel: "codex-model",
			wantAuthors: []string{"codex"}, wantReason: noBackup,
		},
		{
			name: "backup not installed", commits: []string{codexTrailer}, available: []string{"codex"},
			wantAgent: "codex", wantModel: "codex-model",
			wantAuthors: []string{"codex"}, wantReason: `agent "claude-code" command "claude" unavailable`,
		},
		{
			name: "misspelled backup keeps the review", commits: []string{codexTrailer}, backup: "cladue",
			wantAgent: "codex", wantModel: "codex-model",
			wantAuthors: []string{"codex"}, wantReason: "cladue",
		},
		{
			name: "review agent not installed", commits: []string{claudeTrailer}, available: []string{"claude-code"},
			wantAgent: "claude-code", wantModel: "claude-model",
			wantAuthors: []string{"claude-code"}, wantReason: "review agent codex is unavailable",
		},
		{
			name: "requested agent wins", commits: []string{codexTrailer},
			req:       daemonapi.EnqueueRequest{Agent: "codex"},
			wantAgent: "codex", wantModel: "codex-model",
		},
		{
			name: "requested model stays with its agent", commits: []string{codexTrailer},
			req:       daemonapi.EnqueueRequest{Model: "chosen"},
			wantAgent: "codex", wantModel: "chosen",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobtest.PathWithOnlyGit(t)
			available := tc.available
			if available == nil {
				available = []string{"codex", "claude-code"}
			}
			for _, name := range available {
				jobtest.ReplaceAgent(t, jobtest.PassingAgent(name))
			}
			server, db, _ := newTestServer(t)
			cfg := server.configWatcher.Config()
			cfg.ReviewAvoidAuthorAgent = !tc.off
			cfg.ReviewAgent, cfg.ReviewModel = "codex", "codex-model"
			cfg.ReviewBackupAgent, cfg.ReviewBackupModel = "claude-code", "claude-model"
			switch tc.backup {
			case "":
			case "none":
				cfg.ReviewBackupAgent, cfg.ReviewBackupModel = "", ""
			default:
				cfg.ReviewBackupAgent = tc.backup
			}

			repo := testutil.NewGitRepo(t)
			base := repo.CommitFile("base.go", "package base\n", "base")
			var head string
			for i, trailer := range tc.commits {
				head = repo.CommitFile("change.go", "package change\n\nconst N = "+string(rune('0'+i))+"\n", "change"+trailer)
			}
			req := tc.req
			req.RepoPath, req.Panel, req.GitRef = repo.Path(), config.PanelNone, head
			if len(tc.commits) > 1 {
				req.GitRef = base + ".." + head
			}

			created := enqueueViaHTTP(t, server, req)
			job, err := db.GetJobByID(created.ID)
			require.NoError(t, err)

			assert := assert.New(t)
			assert.Equal(tc.wantAgent, job.Agent)
			assert.Equal(tc.wantModel, job.Model)
			assert.Equal(tc.wantBackup, job.BackupAgent)
			assert.Equal(tc.wantBackupMd, job.BackupModel)
			assert.Equal(tc.wantAuthors, job.AuthorAgents)
			assert.Equal(tc.wantReason != "", job.IsSelfReview())
			if tc.wantReason == "" {
				assert.Empty(job.SelfReviewReason)
			} else {
				assert.Contains(job.SelfReviewReason, tc.wantReason)
			}
			assert.Equal(job.AuthorAgents, created.AuthorAgents)
			assert.Equal(job.SelfReviewReason, created.SelfReviewReason)
		})
	}
}

func TestAuthorAgentRerunAfterFailover(t *testing.T) {
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("codex"))
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("claude-code"))
	server, db, _ := newTestServer(t)
	cfg := server.configWatcher.Config()
	cfg.ReviewAvoidAuthorAgent = true
	cfg.ReviewAgent, cfg.ReviewModel = "codex", "codex-model"
	cfg.ReviewBackupAgent, cfg.ReviewBackupModel = "claude-code", "claude-model"
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("change.go", "package change\n", "change"+codexTrailer)
	job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
		RepoPath: repo.Path(), GitRef: "HEAD", Panel: config.PanelNone,
	})
	claim := func() *storage.ReviewJob {
		t.Helper()
		j, err := db.ClaimJob(jobtest.TestWorkerID)
		require.NoError(t, err)
		require.NotNil(t, j)
		require.Equal(t, job.ID, j.ID)
		return j
	}
	reviewer := claim()
	require.Equal(t, "claude-code", reviewer.Agent)
	require.True(t, server.workerPool.TryFailoverLocked(jobtest.TestWorkerID, reviewer, reviewer.Agent, "quota"))
	author := claim()
	require.Equal(t, "codex", author.Agent)
	require.NotEmpty(t, author.SelfReviewReason)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, author.Agent, "prompt", "No issues found."))

	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	retry := claim()
	require.Equal(t, "claude-code", retry.Agent)
	assert.Equal(t, "claude-model", retry.Model)
	assert.Empty(t, retry.SelfReviewReason)
	require.True(t, server.workerPool.TryFailoverLocked(jobtest.TestWorkerID, retry, retry.Agent, "timeout"))
	again := claim()
	assert.Equal(t, "codex", again.Agent)
	assert.Equal(t, "codex-model", again.Model)
	assert.Equal(t, "claude-code: timeout", again.SelfReviewReason)

	failed, err := db.FailJob(job.ID, jobtest.TestWorkerID, agent.SignInErrorText(again.Agent, "", "Not logged in"))
	require.NoError(t, err)
	require.True(t, failed)
	w = serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "claude-code", claim().Agent)
}

func TestAuthorAgentSignInRecoveryWithoutSavedReviewer(t *testing.T) {
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("claude-code"))
	cfg := config.DefaultConfig()
	cfg.ReviewAgent, cfg.ReviewAvoidAuthorAgent = "claude-code", true
	job := &storage.ReviewJob{
		RepoPath: t.TempDir(), JobType: storage.JobTypeReview, Agent: "codex",
		Error:        agent.SignInErrorText("codex", "", "Not logged in"),
		AuthorAgents: []string{"claude-code"},
	}
	opts, err := resolveRerunOpts(t.Context(), job, cfg, nil, "")
	require.NoError(t, err)
	assert.Equal(t, "claude-code", opts.Agent)
	assert.Contains(t, opts.SelfReviewReason, "codex")

	jobtest.ReplaceAgent(t, jobtest.PassingAgent("gemini"))
	cfg.ReviewBackupAgent = "gemini"
	opts, err = resolveRerunOpts(t.Context(), job, cfg, nil, "")
	require.NoError(t, err)
	assert.Equal(t, "gemini", opts.Agent)
	assert.Equal(t, "claude-code", opts.BackupAgent)
	assert.Empty(t, opts.SelfReviewReason)
}

func TestAuthorAgentSignInRecoveryAfterBudgetSubstitution(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	cfg, _ := configureUnpricedBudgetRouting(t, tc)
	cfg.ReviewAgent, cfg.ReviewAvoidAuthorAgent = "codex", true
	jobtest.ReplaceAgent(t, &jobtest.BudgetRecordingAgent{NameValue: "gemini", Err: errors.New("not logged in")})
	t.Cleanup(func() { agent.ClearSignInNeeded("gemini") })
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("claude-code"))
	server := NewServer(tc.DB, cfg, "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	sha := tc.GitRepo.CommitFile("change.go", "package change\n", "change"+codexTrailer)
	job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{RepoPath: tc.TmpDir, GitRef: sha})
	require.True(t, job.IsSelfReview())
	run := func() {
		t.Helper()
		claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
	}
	run()
	failed := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	require.Equal(t, "gemini", failed.Agent)
	require.True(t, agent.IsSignInFailure(failed.Error), failed.Error)

	cfg.ReviewAgent = "claude-code"
	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	run()
	done := tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.Equal(t, "claude-code", done.Agent)
}

func TestAuthorAgentRerunWhenBothAgentsWroteCommits(t *testing.T) {
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("codex"))
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("claude-code"))
	server, db, _ := newTestServer(t)
	cfg := server.configWatcher.Config()
	cfg.ReviewAvoidAuthorAgent = true
	cfg.ReviewAgent, cfg.ReviewBackupAgent = "codex", "claude-code"
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("a", "a", "base")
	repo.CommitFile("a", "b", "first"+codexTrailer)
	head := repo.CommitFile("a", "c", "second"+claudeTrailer)
	job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{RepoPath: repo.Path(), GitRef: base + ".." + head, Panel: config.PanelNone})
	primary, err := db.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.NotNil(t, primary)
	require.True(t, server.workerPool.TryFailoverLocked(jobtest.TestWorkerID, primary, primary.Agent, "quota"))
	jobtest.SetJobStatus(t, db, job.ID, storage.JobStatusFailed)
	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", daemonapi.RerunJobRequest{JobID: job.ID}))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	restored, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, "codex", restored.Agent)
	assert.Equal(t, job.SelfReviewReason, restored.SelfReviewReason)
}

func TestAuthorAgentMustSupportCustomReviewAfterSwap(t *testing.T) {
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("codex"))
	jobtest.ReplaceAgent(t, &jobtest.StrictWorkerTestAgent{
		StructuredWorkerTestAgent: &jobtest.StructuredWorkerTestAgent{NameValue: "claude-code"},
	})
	server, _, _ := newTestServer(t)
	cfg := server.configWatcher.Config()
	cfg.ReviewAvoidAuthorAgent = true
	cfg.ReviewAgent, cfg.ReviewBackupAgent = "codex", "claude-code"
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", "[review.types.custom]\ntemplate = \"custom.tmpl\"\n")
	repo.CommitFile("change.go", "package change\n", "change"+codexTrailer)

	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", daemonapi.EnqueueRequest{
		RepoPath: repo.Path(), GitRef: "HEAD", ReviewType: "custom",
	}))
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	var resp daemonapi.ErrorResponse
	testutil.DecodeJSON(t, w, &resp)
	assert.Contains(t, resp.Error, `invalid backup agent: agent "codex"`)

	job := &storage.ReviewJob{
		RepoPath: repo.Path(), JobType: storage.JobTypeReview, ReviewType: "custom",
		Agent: "gemini", AuthorAgents: []string{"codex"},
		Error: agent.SignInErrorText("gemini", "", "Not logged in"),
	}
	_, err := resolveRerunOpts(t.Context(), job, cfg, nil, "")
	require.ErrorContains(t, err, `invalid backup agent: agent "codex"`)

	repo.WriteFile(".roborev.toml", jobtest.StrictCustomTypeConfig)
	_, err = resolveRerunOpts(t.Context(), job, cfg, nil, "")
	require.ErrorIs(t, err, agent.ErrReviewToolPolicy)
}

func TestRepoConfigOverridesAvoidAuthorAgent(t *testing.T) {
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("codex"))
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("claude-code"))
	server, _, _ := newTestServer(t)
	cfg := server.configWatcher.Config()
	cfg.ReviewAvoidAuthorAgent = true
	cfg.ReviewAgent, cfg.ReviewBackupAgent = "codex", "claude-code"

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", "review_avoid_author_agent = false\n")
	repo.CommitFile("change.go", "package change\n", "change"+codexTrailer)

	job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
		RepoPath: repo.Path(), GitRef: "HEAD", Panel: config.PanelNone,
	})
	assert.Equal(t, "codex", job.Agent)
	assert.Empty(t, job.AuthorAgents)
}

// An uncommitted change has no trailers, so its base commit must not decide.
func TestDirtyReviewIgnoresAuthorAgent(t *testing.T) {
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("codex"))
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("claude-code"))
	server, _, _ := newTestServer(t)
	cfg := server.configWatcher.Config()
	cfg.ReviewAvoidAuthorAgent = true
	cfg.ReviewAgent, cfg.ReviewBackupAgent = "codex", "claude-code"
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("change.go", "package change\n", "change"+codexTrailer)

	job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
		RepoPath: repo.Path(), GitRef: "dirty", DiffContent: "diff --git a/a b/a\n", Panel: config.PanelNone,
	})
	assert.Equal(t, "codex", job.Agent)
	assert.Empty(t, job.AuthorAgents)
}

func TestRerunWithAnotherAgentResetsAuthorAgentRouting(t *testing.T) {
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("codex"))
	jobtest.ReplaceAgent(t, jobtest.PassingAgent("claude-code"))
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("change.go", "package change\n", "change"+codexTrailer)
	server.configWatcher.Config().ReviewAvoidAuthorAgent = true
	server.configWatcher.Config().ReviewAgent = "codex"
	job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
		RepoPath: repo.Path(), GitRef: "HEAD", Panel: config.PanelNone,
	})
	require.True(t, job.IsSelfReview())
	require.NotEmpty(t, job.SelfReviewReason)
	rerun := func(agentName string) *storage.ReviewJob {
		t.Helper()
		jobtest.SetJobStatus(t, db, job.ID, storage.JobStatusFailed)
		body := map[string]any{"job_id": job.ID}
		if agentName != "" {
			body["agent"] = agentName
		}
		w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", body))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		stored, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		return stored
	}

	same := rerun("")
	assert.True(t, same.IsSelfReview())
	assert.Equal(t, job.SelfReviewReason, same.SelfReviewReason)

	other := rerun("claude-code")
	assert.False(t, other.IsSelfReview())
	assert.Empty(t, other.SelfReviewReason)

	cfg := server.configWatcher.Config()
	cfg.ReviewBackupAgent, cfg.ReviewBackupModel = "claude-code", "claude-model"
	job = enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
		RepoPath: repo.Path(), GitRef: "HEAD", Panel: config.PanelNone,
	})
	require.Equal(t, "claude-code", job.Agent)
	assert.Equal(t, "codex", server.workerPool.ResolveBackupAgent(rerun("")))

	changed := rerun("codex")
	assert.Equal(t, "claude-code", server.workerPool.ResolveBackupAgent(changed))
	assert.Equal(t, "claude-model", server.workerPool.ResolveBackupModel(changed))
}
