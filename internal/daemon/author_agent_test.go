package daemon

import (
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

func stubReviewAgent(t *testing.T, stub agent.Agent) {
	t.Helper()
	original, err := agent.Get(stub.Name())
	require.NoError(t, err)
	agent.Register(stub)
	t.Cleanup(func() { agent.Register(original) })
}

func TestEnqueueAvoidsAuthorAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PathWithOnlyGit needs symlinks")
	}
	server, db, _ := newTestServer(t)
	cfg := server.configWatcher.Config()
	for _, tc := range []struct {
		name            string
		off             bool
		commits         []string // Trailers of each commit in the reviewed range
		available       []string
		backup          string
		req             daemonapi.EnqueueRequest
		wantAgent       string
		wantModel       string
		wantBackup      string
		wantBackupModel string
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
			wantBackup: "codex", wantBackupModel: "codex-model",
		},
		{
			name: "review prompt with a range", commits: []string{codexTrailer, ""},
			req:       daemonapi.EnqueueRequest{ReviewPrompt: "Review the changes."},
			wantAgent: "claude-code", wantModel: "claude-model",
			wantBackup: "codex", wantBackupModel: "codex-model",
		},
		{
			name: "backup agent wrote it", commits: []string{claudeTrailer},
			req:       daemonapi.EnqueueRequest{Source: storage.JobSourcePostCommit},
			wantAgent: "codex", wantModel: "codex-model",
		},
		{
			name: "no agent trailer", commits: []string{""},
			wantAgent: "codex", wantModel: "codex-model",
		},
		{
			name: "one commit of a range", commits: []string{"", codexTrailer, ""},
			wantAgent: "claude-code", wantModel: "claude-model",
			wantBackup: "codex", wantBackupModel: "codex-model",
		},
		{
			name: "both agents wrote a range", commits: []string{codexTrailer, claudeTrailer},
			wantAgent: "codex", wantModel: "codex-model",
		},
		{
			name: "no backup", commits: []string{codexTrailer}, backup: "none",
			wantAgent: "codex", wantModel: "codex-model",
		},
		{
			name: "backup is the same agent", commits: []string{codexTrailer}, backup: "codex",
			wantAgent: "codex", wantModel: "codex-model",
		},
		{
			name: "backup not installed", commits: []string{codexTrailer}, available: []string{"codex"},
			wantAgent: "codex", wantModel: "codex-model",
		},
		{
			name: "misspelled backup keeps the review", commits: []string{codexTrailer}, backup: "cladue",
			wantAgent: "codex", wantModel: "codex-model",
		},
		{
			name: "review agent not installed", commits: []string{claudeTrailer}, available: []string{"claude-code"},
			wantAgent: "claude-code", wantModel: "claude-model",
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
				stubReviewAgent(t, &agent.FakeAgent{NameStr: name})
			}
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
			assert.Equal(tc.wantBackupModel, job.BackupModel)
		})
	}
}

func TestAuthorAgentMustSupportCustomReviewAfterSwap(t *testing.T) {
	stubReviewAgent(t, &agent.FakeAgent{NameStr: "codex"})
	stubReviewAgent(t, &jobtest.StructuredWorkerTestAgent{NameValue: "claude-code"})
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
}

func TestRepoConfigOverridesAvoidAuthorAgent(t *testing.T) {
	stubReviewAgent(t, &agent.FakeAgent{NameStr: "codex"})
	stubReviewAgent(t, &agent.FakeAgent{NameStr: "claude-code"})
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
}

// An uncommitted change has no trailers, so its base commit must not decide.
func TestDirtyReviewIgnoresAuthorAgent(t *testing.T) {
	stubReviewAgent(t, &agent.FakeAgent{NameStr: "codex"})
	stubReviewAgent(t, &agent.FakeAgent{NameStr: "claude-code"})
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
}
