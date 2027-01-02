package daemon

import (
	"context"
	"io"
	"os"
	"path/filepath"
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

func TestDaemonReviewMinSeverityUsesDefaultBranchForCommittedChanges(t *testing.T) {
	const mediumFinding = `{"schema_version":4,"summary":"Medium defect.","verdict":"fail","findings":[{"severity":"medium","kind":"defect","confidence":0.9,"problem":"Missing nil check.","fix":"Guard nil.","file":"app.go","start_line":1,"end_line":1}]}`

	newRepo := func(t *testing.T) (*testutil.TestRepo, string) {
		t.Helper()
		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", "review_min_severity = \"low\"\n", "default threshold")
		repo.Run("checkout", "-b", "feature")
		repo.CommitFile(".roborev.toml", "review_min_severity = \"critical\"\n", "branch override")
		head := repo.CommitFile("app.go", "package app\nfunc run() {}\n", "feature commit")
		return repo, head
	}

	registerMediumAgent := func(t *testing.T, name string) {
		t.Helper()
		agent.RegisterForTest(t, &agent.FakeAgent{
			NameStr: name,
			ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				return mediumFinding, nil
			},
		})
	}

	runJob := func(t *testing.T, server *Server, db *storage.DB, jobID int64) (*storage.ReviewJob, *storage.Review) {
		t.Helper()
		claimed, err := db.ClaimJob(jobtest.TestWorkerID)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		require.Equal(t, jobID, claimed.ID)
		server.workerPool.ProcessJob(jobtest.TestWorkerID, claimed)
		stored, err := db.GetJobByID(jobID)
		require.NoError(t, err)
		require.Equal(t, storage.JobStatusDone, stored.Status, stored.Error)
		review, err := db.GetReviewByJobID(jobID)
		require.NoError(t, err)
		require.NotNil(t, review.VerdictBool)
		return stored, review
	}

	t.Run("committed review ignores feature branch override", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)
		repo, head := newRepo(t)
		registerMediumAgent(t, "trusted-sev-committed")

		job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: head, Branch: "feature", Agent: "trusted-sev-committed",
		})
		stored, review := runJob(t, server, db, job.ID)
		assert.Equal("low", stored.MinSeverity)
		assert.Equal(0, *review.VerdictBool, "medium finding must fail under default branch low threshold")
	})

	t.Run("explicit min_severity flag still overrides default branch", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)
		repo, head := newRepo(t)
		registerMediumAgent(t, "trusted-sev-explicit")

		job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: head, Branch: "feature", Agent: "trusted-sev-explicit",
			MinSeverity: "critical",
		})
		stored, review := runJob(t, server, db, job.ID)
		assert.Equal("critical", stored.MinSeverity)
		assert.Equal(1, *review.VerdictBool)
	})

	t.Run("frozen experiment setting stays intact while unrelated experiment uses default branch", func(t *testing.T) {
		assert := assert.New(t)
		enabled := true
		ratio := 1.0

		serverWith, dbWith, _ := newTestServer(t)
		serverWith.configWatcher.Config().Experiments = map[string]config.ExperimentDefinition{
			"exp-sev-v1": {
				Enabled: &enabled, Ratio: &ratio,
				Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowReview},
				Config:    map[string]any{"review_min_severity": "high"},
			},
		}
		repoWith, headWith := newRepo(t)
		registerMediumAgent(t, "trusted-sev-exp-set")
		jobWith := enqueueViaHTTP(t, serverWith, daemonapi.EnqueueRequest{
			RepoPath: repoWith.Path(), GitRef: headWith, Branch: "feature", Agent: "trusted-sev-exp-set",
		})
		storedWith, reviewWith := runJob(t, serverWith, dbWith, jobWith.ID)
		assert.Equal("high", storedWith.MinSeverity)
		assert.Equal(1, *reviewWith.VerdictBool)

		serverOther, dbOther, _ := newTestServer(t)
		serverOther.configWatcher.Config().Experiments = map[string]config.ExperimentDefinition{
			"exp-other-v1": {
				Enabled: &enabled, Ratio: &ratio,
				Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowReview},
				Config:    map[string]any{"reuse_review_session": true},
			},
		}
		repoOther, headOther := newRepo(t)
		registerMediumAgent(t, "trusted-sev-exp-other")
		jobOther := enqueueViaHTTP(t, serverOther, daemonapi.EnqueueRequest{
			RepoPath: repoOther.Path(), GitRef: headOther, Branch: "feature", Agent: "trusted-sev-exp-other",
		})
		storedOther, reviewOther := runJob(t, serverOther, dbOther, jobOther.ID)
		assert.Equal("low", storedOther.MinSeverity)
		assert.Equal(0, *reviewOther.VerdictBool, "experiment without review_min_severity must freeze default branch threshold, not checkout")
	})

	t.Run("dirty review keeps checkout review_min_severity", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)
		repo, _ := newRepo(t)
		registerMediumAgent(t, "trusted-sev-dirty")

		job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: "dirty", Branch: "feature", Agent: "trusted-sev-dirty",
			DiffContent: "diff --git a/app.go b/app.go\n+var x = 1\n",
		})
		stored, review := runJob(t, server, db, job.ID)
		assert.Equal("critical", stored.MinSeverity)
		assert.Equal(1, *review.VerdictBool)
	})

	t.Run("committed review ignores feature branch experiment override", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", "review_min_severity = \"low\"\n", "default threshold")
		repo.Run("checkout", "-b", "feature")
		repo.CommitFile(".roborev.toml", `
review_min_severity = "low"

[experiments.branch-critical]
enabled = true
ratio = 1.0
workflows = ["review"]

[experiments.branch-critical.config]
review_min_severity = "critical"
`, "branch defines critical experiment")
		head := repo.CommitFile("app.go", "package app\nfunc run() {}\n", "feature commit")
		registerMediumAgent(t, "trusted-sev-branch-exp")

		job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: head, Branch: "feature", Agent: "trusted-sev-branch-exp",
		})
		stored, review := runJob(t, server, db, job.ID)
		assert.Equal("low", stored.MinSeverity)
		assert.Equal(0, *review.VerdictBool, "feature branch experiment must not relax committed review severity")

		// Dirty review still reads checkout experiments.
		dirtyJob := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: "dirty", Branch: "feature", Agent: "trusted-sev-branch-exp",
			DiffContent: "diff --git a/app.go b/app.go\n+var y = 2\n",
		})
		dirtyStored, dirtyReview := runJob(t, server, db, dirtyJob.ID)
		assert.Equal("critical", dirtyStored.MinSeverity)
		assert.Equal(1, *dirtyReview.VerdictBool)
	})

	t.Run("committed review applies default branch experiment definition", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", `
review_min_severity = "low"

[experiments.default-high]
enabled = true
ratio = 1.0
workflows = ["review"]

[experiments.default-high.config]
review_min_severity = "high"
`, "default branch experiment")
		repo.Run("checkout", "-b", "feature")
		repo.CommitFile(".roborev.toml", "review_min_severity = \"low\"\n", "branch drops experiment")
		head := repo.CommitFile("app.go", "package app\nfunc run() {}\n", "feature commit")
		registerMediumAgent(t, "trusted-sev-default-exp")

		job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: head, Branch: "feature", Agent: "trusted-sev-default-exp",
		})
		stored, review := runJob(t, server, db, job.ID)
		assert.Equal("high", stored.MinSeverity)
		assert.Equal(1, *review.VerdictBool)
	})

	t.Run("zero-ratio default experiment preserves branch reviewers and branch-defined panels", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)
		fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
		require.NoError(t, os.WriteFile(fakeClaude, []byte("#!/bin/sh\nexit 0\n"), 0o755))
		server.configWatcher.Config().ClaudeCodeCmd = fakeClaude

		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", `
review_agent = "claude-code"
review_model = "default-model"
review_min_severity = "low"

[experiments.zero-pct]
enabled = true
ratio = 0.0
workflows = ["review"]

[experiments.zero-pct.config]
review_min_severity = "high"
`, "default branch config with 0% experiment")
		repo.Run("checkout", "-b", "feature")
		repo.CommitFile(".roborev.toml", `
review_agent = "test"
review_model = "branch-model"
review_min_severity = "critical"

[review.subagents.branch_member]
agent = "test"
review_type = "default"

[review.panels.branch_panel]
members = ["branch_member"]
synthesis_agent = "test"
`, "branch defines reviewer and panel")
		head := repo.CommitFile("app.go", "package app\nfunc run() {}\n", "feature commit")

		// Single review keeps the branch's review_agent and review_model while
		// freezing the trusted default branch's review_min_severity.
		single := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: head, Branch: "feature",
		})
		assert.Equal("test", single.Agent)
		assert.Equal("branch-model", single.Model)
		assert.Equal("low", single.MinSeverity)

		// Panel defined only on the branch is still accepted and freezes the
		// trusted default branch's review_min_severity.
		panelResp := enqueuePanelViaHTTP(t, server, daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: head, Branch: "feature", Panel: "branch_panel",
		})
		members, err := db.GetPanelMembers(panelResp.PanelRunUUID)
		require.NoError(t, err)
		require.Len(t, members, 1)
		assert.Equal("test", members[0].Agent)
		assert.Equal("low", members[0].MinSeverity)
	})

	t.Run("explicit min_severity keeps valid default-branch experiment when default review_min_severity is invalid", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)

		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", `
review_min_severity = "not-a-severity"

[experiments.default-model-exp]
enabled = true
ratio = 1.0
workflows = ["review"]

[experiments.default-model-exp.config]
review_model = "exp-model"
`, "broken default threshold with valid experiment")
		repo.Run("checkout", "-b", "feature")
		repo.CommitFile(".roborev.toml", `
review_agent = "test"
review_min_severity = "low"
review_model = "branch-model"

[experiments.branch-critical]
enabled = true
ratio = 1.0
workflows = ["review"]

[experiments.branch-critical.config]
review_min_severity = "critical"
`, "branch fixes threshold and adds experiment")
		head := repo.CommitFile("app.go", "package app\nfunc run() {}\n", "feature commit")

		// Without explicit --min-severity, committed review still fails closed.
		wFail := serve(server, testutil.MakeJSONRequest(t, "POST", "/api/enqueue", daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: head, Branch: "feature",
		}))
		require.Equal(t, 400, wFail.Code, wFail.Body.String())

		// With explicit valid --min-severity, committed review keeps the
		// default branch's valid experiment and ignores the branch experiment.
		job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: head, Branch: "feature",
			MinSeverity: "low",
		})
		stored, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal("low", stored.MinSeverity)
		assert.Equal("exp-model", stored.Model)
	})

	t.Run("explicit min_severity still refuses unrelated invalid setting in default branch config", func(t *testing.T) {
		server, _, _ := newTestServer(t)

		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", `
review_min_severity = "not-a-severity"

[ci]
comment_max_findings = -1
`, "broken default threshold and unrelated invalid ci setting")
		repo.Run("checkout", "-b", "feature")
		repo.CommitFile(".roborev.toml", "review_agent = \"test\"\nreview_min_severity = \"low\"\n", "valid branch config")
		head := repo.CommitFile("app.go", "package app\nfunc run() {}\n", "feature commit")

		wFail := serve(server, testutil.MakeJSONRequest(t, "POST", "/api/enqueue", daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: head, Branch: "feature",
			MinSeverity: "low",
		}))
		require.Equal(t, 400, wFail.Code, wFail.Body.String())

		// Even when default review_min_severity is valid, an unrelated invalid
		// setting on the default branch is still refused.
		repo.Run("checkout", "main")
		repo.CommitFile(".roborev.toml", `
review_min_severity = "low"

[ci]
comment_max_findings = -1
`, "valid default threshold with unrelated invalid ci setting")
		repo.Run("checkout", "feature")
		wFail2 := serve(server, testutil.MakeJSONRequest(t, "POST", "/api/enqueue", daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: head, Branch: "feature",
			MinSeverity: "low",
		}))
		require.Equal(t, 400, wFail2.Code, wFail2.Body.String())
	})

	t.Run("explicit min_severity keeps global experiment disabled when default branch disables it alongside invalid threshold", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)
		enabled := true
		ratio := 1.0
		server.configWatcher.Config().Experiments = map[string]config.ExperimentDefinition{
			"global-model-exp": {
				Enabled:   &enabled,
				Ratio:     &ratio,
				Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowReview},
				Config:    map[string]any{"review_model": "global-exp-model"},
			},
		}

		repo := testutil.NewGitRepo(t)
		repo.CommitFile(".roborev.toml", `
review_min_severity = "not-a-severity"

[experiments.global-model-exp]
enabled = false
`, "broken default threshold with disabled global experiment")
		repo.Run("checkout", "-b", "feature")
		repo.CommitFile(".roborev.toml", `
review_agent = "test"
review_min_severity = "low"
review_model = "branch-model"
`, "valid branch config")
		head := repo.CommitFile("app.go", "package app\nfunc run() {}\n", "feature commit")

		job := enqueueViaHTTP(t, server, daemonapi.EnqueueRequest{
			RepoPath: repo.Path(), GitRef: head, Branch: "feature",
			MinSeverity: "low",
		})
		stored, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		assert.Equal("low", stored.MinSeverity)
		assert.Equal("branch-model", stored.Model)
	})
}
