package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// panelTOML is a .roborev.toml that defines three subagents (all using the
// always-available "test" agent with distinct review types) and a panel of all
// three, with default_panel/hook_review_panel pointing at it.
const panelTOML = `
[review]
default_panel = "trio"
hook_review_panel = "trio"

[review.subagents.bug]
agent = "test"
review_type = "default"

[review.subagents.security]
agent = "test"
review_type = "security"

[review.subagents.design]
agent = "test"
review_type = "design"

[review.panels.trio]
members = ["bug", "security", "design"]
synthesis_agent = "test"
`

// enqueuePanelViaHTTP posts an enqueue request that selects a panel and decodes
// the PanelEnqueueResponse, asserting a 201.
func enqueuePanelViaHTTP(t *testing.T, server *Server, body EnqueueRequest) PanelEnqueueResponse {
	t.Helper()

	req := testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", body)
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, req)

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	var resp PanelEnqueueResponse
	testutil.DecodeJSON(t, w, &resp)
	require.NotNil(t, resp.ReviewJob, "panel response must embed the synthesis job")
	return resp
}

func autoDesignRowsForSHA(t *testing.T, db *storage.DB, repoID int64, sha string) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT COUNT(*)
		  FROM review_jobs j
		  JOIN commits c ON c.id = j.commit_id
		 WHERE j.repo_id = ?
		   AND c.sha = ?
		   AND j.source = 'auto_design'
		   AND j.review_type = 'design'
	`, repoID, sha).Scan(&n))
	return n
}

// TestEnqueuePanelFanout verifies a 3-member panel fans out into exactly three
// member rows (ordered, distinct review types) plus one claim-blocked synthesis
// row, all sharing the run uuid, with the synthesis reasoning from the panel.
func TestEnqueuePanelFanout(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelTOML)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
	})

	assert.NotEmpty(resp.PanelRunUUID)
	assert.Positive(resp.ID, "handle is the synthesis job ID")

	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 3)

	reviewTypes := make([]string, len(members))
	for i, m := range members {
		assert.Equal(i, m.PanelMemberIndex, "members ordered by index")
		assert.Equal(&resp.PanelRunUUID, m.PanelRunUUID)
		assert.Equal(storage.PanelRoleMember, m.PanelRole)
		reviewTypes[i] = m.ReviewType
	}
	assert.ElementsMatch([]string{"default", "security", "design"}, reviewTypes)
	assert.Equal([]int64{members[0].ID, members[1].ID, members[2].ID}, resp.MemberJobIDs)

	synth, err := db.GetJobByID(resp.ID)
	require.NoError(t, err)
	assert.Equal(storage.JobTypeSynthesis, synth.JobType)
	assert.Equal(storage.PanelRoleSynthesis, synth.PanelRole)
	assert.Equal(&resp.PanelRunUUID, synth.PanelRunUUID)
	assert.True(synth.ClaimBlocked, "synthesis must be claim-blocked")
	// Resolved fix reasoning (SynthesisSpec.Reasoning); the test config omits an
	// explicit reasoning so it falls back to the standard fix default.
	assert.Equal("standard", synth.Reasoning)

	// A claim-blocked synthesis must never be handed to a worker while its
	// members are still queued; ClaimJob returns a member, never the synthesis.
	claimed, err := db.ClaimJob("worker")
	require.NoError(t, err)
	assert.Equal(storage.PanelRoleMember, claimed.PanelRole,
		"ClaimJob must skip the claim-blocked synthesis row")
}

func TestEnqueuePanelRunBroadcastsAndLogsSynthesisJob(t *testing.T) {
	assert := assert.New(t)
	server, _, _ := newTestServer(t)

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelTOML)
	sha := repo.CommitFile("a.txt", "a", "add a")

	subID, eventCh := server.broadcaster.Subscribe("")
	defer server.broadcaster.Unsubscribe(subID)

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
	})

	select {
	case event := <-eventCh:
		assert.Equal("job.enqueued", event.Type)
		assert.Equal(resp.ID, event.JobID)
		assert.NotEmpty(event.Repo)
		assert.Equal(sha, event.SHA)
		assert.Equal("test", event.Agent)
	case <-time.After(time.Second):
		require.FailNow(t, "timed out waiting for panel job.enqueued event")
	}

	require.NotNil(t, server.activityLog)
	var enqueuedEntry *ActivityEntry
	wantJobID := strconv.FormatInt(resp.ID, 10)
	for _, entry := range server.activityLog.Recent() {
		if entry.Event == "job.enqueued" && entry.Details["job_id"] == wantJobID {
			enqueuedEntry = &entry
			break
		}
	}
	require.NotNil(t, enqueuedEntry, "panel enqueue should write an activity-log entry")
	assert.Equal("server", enqueuedEntry.Component)
	assert.Equal("test", enqueuedEntry.Details["agent"])
	assert.Equal("HEAD", enqueuedEntry.Details["ref"])
	assert.Equal("default", enqueuedEntry.Details["review_type"])
}

func TestEnqueuePanelPreservesAutoDesignFollowUp(t *testing.T) {
	assert := assert.New(t)
	ResetAutoDesignMetricsForTest()
	t.Cleanup(ResetAutoDesignMetricsForTest)
	server, db, _ := newTestServer(t)

	const autoDesignPanel = `
[review]
default_panel = "default_only"

[review.subagents.default]
agent = "test"
review_type = "default"

[review.panels.default_only]
members = ["default"]
synthesis_agent = "test"

[auto_design_review]
enabled = true
trigger_paths = ["migrations/**"]
`

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", autoDesignPanel)
	repo.CommitFile("base.txt", "base", "base")
	sha := repo.CommitFile("migrations/001.sql", "create table t(id integer);\n", "feat: add migration")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   sha,
		Agent:    "test",
	})
	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.Equal("default", members[0].ReviewType)

	storedRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	assert.Equal(1, autoDesignRowsForSHA(t, db, storedRepo.ID, sha),
		"default panel enqueue should preserve auto-design follow-up coverage")
	assert.EqualValues(1, AutoDesignMetricsSnapshot().TriggeredHeuristic)
}

func TestEnqueuePanelDoesNotDuplicateAutoDesignWhenPanelHasDesignMember(t *testing.T) {
	assert := assert.New(t)
	ResetAutoDesignMetricsForTest()
	t.Cleanup(ResetAutoDesignMetricsForTest)
	server, db, _ := newTestServer(t)

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelTOML+"\n[auto_design_review]\nenabled = true\ntrigger_paths = [\"migrations/**\"]\n")
	repo.CommitFile("base.txt", "base", "base")
	sha := repo.CommitFile("migrations/001.sql", "create table t(id integer);\n", "feat: add migration")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   sha,
		Agent:    "test",
	})
	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 3)

	storedRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	assert.Equal(0, autoDesignRowsForSHA(t, db, storedRepo.ID, sha),
		"explicit design panel member should satisfy design coverage without an auto_design duplicate")
	assert.EqualValues(0, AutoDesignMetricsSnapshot().TriggeredHeuristic)
}

// TestEnqueuePanelNonVotingDesignMemberKeepsAutoDesign verifies a non-voting
// design member does not count as design coverage: the automatic design review
// is still dispatched, so trialing a design reviewer never removes the
// authoritative design findings from the panel.
func TestEnqueuePanelNonVotingDesignMemberKeepsAutoDesign(t *testing.T) {
	assert := assert.New(t)
	ResetAutoDesignMetricsForTest()
	t.Cleanup(ResetAutoDesignMetricsForTest)
	server, db, _ := newTestServer(t)

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", `
[review]
default_panel = "trial"

[review.subagents.bug]
agent = "test"
review_type = "default"

[review.subagents.design_trial]
agent = "test"
review_type = "design"
non_voting = true

[review.panels.trial]
members = ["bug", "design_trial"]
synthesis_agent = "test"

[auto_design_review]
enabled = true
trigger_paths = ["migrations/**"]
`)
	repo.CommitFile("base.txt", "base", "base")
	sha := repo.CommitFile("migrations/001.sql", "create table t(id integer);\n", "feat: add migration")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   sha,
		Agent:    "test",
	})
	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 2)

	storedRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	assert.Equal(1, autoDesignRowsForSHA(t, db, storedRepo.ID, sha),
		"a non-voting design member must not satisfy design coverage")
}

// TestEnqueuePanelFreezesSHA verifies a symbolic git_ref is frozen to one
// concrete SHA shared by every member and the synthesis row.
func TestEnqueuePanelFreezesSHA(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelTOML)
	sha := repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
	})

	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 3)
	for _, m := range members {
		assert.Equal(sha, m.GitRef, "members carry the frozen SHA")
	}

	synth, err := db.GetJobByID(resp.ID)
	require.NoError(t, err)
	assert.Equal(sha, synth.GitRef, "synthesis carries the frozen SHA")
}

// TestEnqueuePanelPreservesTarget verifies the frozen target (diff for dirty,
// commit/patch for single-commit) reaches every member.
func TestEnqueuePanelPreservesTarget(t *testing.T) {
	t.Run("dirty", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)

		repo := testutil.NewGitRepo(t)
		repo.WriteFile(".roborev.toml", panelTOML)
		repo.CommitFile("a.txt", "a", "add a")

		diff := "diff --git a/x b/x\n+change\n"
		resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
			RepoPath:    repo.Path(),
			GitRef:      "dirty",
			Agent:       "test",
			DiffContent: diff,
		})

		// GetPanelMembers does not hydrate diff_content; ClaimJob does. Drain the
		// queued members and verify each carries the captured diff.
		members, err := db.GetPanelMembers(resp.PanelRunUUID)
		require.NoError(t, err)
		require.Len(t, members, 3)
		for range members {
			claimed, err := db.ClaimJob("worker")
			require.NoError(t, err)
			assert.Equal(storage.PanelRoleMember, claimed.PanelRole)
			require.NotNil(t, claimed.DiffContent)
			assert.Equal(diff, *claimed.DiffContent)
		}
	})

	t.Run("single-commit", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)

		repo := testutil.NewGitRepo(t)
		repo.WriteFile(".roborev.toml", panelTOML)
		repo.CommitFile("a.txt", "a", "add a")

		resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
			RepoPath: repo.Path(),
			GitRef:   "HEAD",
			Agent:    "test",
		})

		members, err := db.GetPanelMembers(resp.PanelRunUUID)
		require.NoError(t, err)
		require.Len(t, members, 3)
		for _, m := range members {
			assert.NotZero(m.CommitIDValue(), "member references the commit row")
			assert.NotEmpty(m.PatchID, "member records the patch id")
		}
	})
}

// TestEnqueueProvenanceRouting verifies foreground uses default_panel, an
// automatic source uses hook_review_panel, and no defaults stays single-agent.
func TestEnqueueProvenanceRouting(t *testing.T) {
	const twoPanels = `
[review]
default_panel = "fg"
hook_review_panel = "hook"

[review.subagents.bug]
agent = "test"
review_type = "default"

[review.subagents.security]
agent = "test"
review_type = "security"

[review.panels.fg]
members = ["bug", "security"]
synthesis_agent = "test"

[review.panels.hook]
members = ["bug"]
synthesis_agent = "test"
`

	t.Run("foreground uses default_panel", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		repo.WriteFile(".roborev.toml", twoPanels)
		repo.CommitFile("a.txt", "a", "add a")

		resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
			RepoPath: repo.Path(),
			GitRef:   "HEAD",
			Agent:    "test",
		})
		assert.Equal("fg", resp.PanelName)
		members, err := db.GetPanelMembers(resp.PanelRunUUID)
		require.NoError(t, err)
		assert.Len(members, 2, "default_panel fg has two members")
	})

	t.Run("post_commit uses hook_review_panel", func(t *testing.T) {
		assert := assert.New(t)
		server, db, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		repo.WriteFile(".roborev.toml", twoPanels)
		repo.CommitFile("a.txt", "a", "add a")

		resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
			RepoPath: repo.Path(),
			GitRef:   "HEAD",
			Agent:    "test",
			Source:   "post_commit",
		})
		assert.Equal("hook", resp.PanelName)
		members, err := db.GetPanelMembers(resp.PanelRunUUID)
		require.NoError(t, err)
		assert.Len(members, 1, "hook_review_panel hook has one member")
	})

	t.Run("no defaults stays single-agent", func(t *testing.T) {
		assert := assert.New(t)
		server, _, _ := newTestServer(t)
		repo := testutil.NewGitRepo(t)
		repo.CommitFile("a.txt", "a", "add a")

		job := enqueueViaHTTP(t, server, EnqueueRequest{
			RepoPath: repo.Path(),
			GitRef:   "HEAD",
			Agent:    "test",
		})
		assert.Empty(job.PanelRunUUID, "no panel run without configured defaults")
		assert.Empty(job.PanelRole)
	})
}

// TestEnqueuePanelWhenDefaultAgentUnavailable verifies a panel still enqueues
// even when the requested single-review agent is unavailable, because panel
// selection precedes the single-agent availability gate.
func TestEnqueuePanelWhenDefaultAgentUnavailable(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelTOML)
	repo.CommitFile("a.txt", "a", "add a")

	req := testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "nonexistent-xyz",
	})
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, req)

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	assert.NotEqual(http.StatusServiceUnavailable, w.Code)

	var resp PanelEnqueueResponse
	testutil.DecodeJSON(t, w, &resp)
	require.NotNil(t, resp.ReviewJob)
	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	assert.Len(members, 3, "panel members enqueued despite unavailable single agent")
	synth, err := db.GetJobByID(resp.ID)
	require.NoError(t, err)
	assert.Equal(storage.JobTypeSynthesis, synth.JobType)
}

func TestEnqueuePanelMemberUsesBackupModelWhenPreferredUnavailable(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	const panelWithBackup = `
review_backup_agent = "test"
review_backup_model = "backup-model"

[acp.unavailable-primary]
command = "roborev-missing-panel-primary"

[review]
default_panel = "solo"

[review.subagents.only]
agent = "acp.unavailable-primary"
review_type = "default"

[review.panels.solo]
members = ["only"]
synthesis_agent = "test"
`
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelWithBackup)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
	})

	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.Equal("test", members[0].Agent)
	assert.Equal("backup-model", members[0].Model)
}

func TestEnqueuePanelExplicitModelUsesBackupModelAfterFailover(t *testing.T) {
	server, db, _ := newTestServer(t)

	const panelWithBackup = `
review_backup_agent = "test"
review_backup_model = "backup-model"

[acp.explicit-model-unavailable]
command = "roborev-missing-panel-explicit-model"

[review]
default_panel = "solo"

[review.subagents.only]
agent = "acp.explicit-model-unavailable"
model = "primary-only-model"
review_type = "default"

[review.panels.solo]
members = ["only"]
synthesis_agent = "test"
`
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelWithBackup)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
	})

	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.Equal(t, "test", members[0].Agent)
	assert.Equal(t, "backup-model", members[0].Model)
}

func TestEnqueuePanelNamedACPMemberReplacesInheritedWorkflowModel(t *testing.T) {
	server, db, _ := newTestServer(t)
	t.Cleanup(testutil.MockExecutable(t, "goose-panel-acp", 0))

	const panelConfig = `
review_model = "foreign-workflow-model"

[acp.goose]
command = "goose-panel-acp"
model = "goose-model"

[review]
default_panel = "solo"

[review.subagents.only]
agent = "acp.goose"
review_type = "default"

[review.panels.solo]
members = ["only"]
synthesis_agent = "test"
`
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelConfig)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
	})

	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.Equal(t, "acp.goose", members[0].Agent)
	assert.Equal(t, "goose-model", members[0].Model)
}

func TestEnqueueStoresNamedACPAgentIdentities(t *testing.T) {
	server, db, _ := newTestServer(t)
	t.Cleanup(testutil.MockExecutable(t, "goose-storage-acp", 0))

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", `
[acp.goose]
command = "goose-storage-acp"

[acp.owl]
command = "owl-storage-acp"

[review]
default_panel = "named-synthesis"

[review.subagents.only]
agent = "test"
review_type = "default"

[review.panels.named-synthesis]
members = ["only"]
synthesis_agent = "acp.goose"
synthesis_backup_agent = "acp.owl"
`)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(), GitRef: "HEAD", Agent: "test",
	})
	synth, err := db.GetSynthesisJob(resp.PanelRunUUID)
	require.NoError(t, err)
	assert.Equal(t, "acp.goose", synth.Agent)
	assert.Equal(t, "acp.owl", synth.BackupAgent)

	single := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(), GitRef: "HEAD", Agent: "acp.goose", Panel: config.PanelNone,
	})
	assert.Equal(t, "acp.goose", single.Agent)
}

func TestEnqueueRejectsBareNamedACPIdentity(t *testing.T) {
	server, db, _ := newTestServer(t)
	t.Cleanup(testutil.MockExecutable(t, "goose-canonical-acp", 0))

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", `
[acp.goose]
command = "goose-canonical-acp"
`)
	repo.CommitFile("a.txt", "a", "add a")

	req := testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", EnqueueRequest{
		RepoPath: repo.Path(), GitRef: "HEAD", Agent: "goose", Panel: config.PanelNone,
	})
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)

	jobs, err := db.ListJobs("", "", 0, 0)
	require.NoError(t, err)
	assert.Empty(t, jobs)
}

func TestEnqueuePanelInheritedNamedACPSynthesisStoresNamespacedIdentity(t *testing.T) {
	server, db, _ := newTestServer(t)
	t.Cleanup(testutil.MockExecutable(t, "goose-inherited-synthesis", 0))

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", `
agent = "codex"
model = "codex-model"
fix_agent = "acp.goose"

[acp.goose]
command = "goose-inherited-synthesis"
model = "goose-model"

[review]
default_panel = "inherited-synthesis"

[review.subagents.only]
agent = "test"
review_type = "default"

[review.panels.inherited-synthesis]
members = ["only"]
`)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(), GitRef: "HEAD", Agent: "test",
	})
	synth, err := db.GetSynthesisJob(resp.PanelRunUUID)
	require.NoError(t, err)
	assert.Equal(t, "acp.goose", synth.Agent)
	assert.Equal(t, "goose-model", synth.Model)
}

func TestEnqueuePanelRejectsUnavailableNamedACPMember(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", `
[acp.goose]
command = "missing-goose-panel-acp"

[review]
default_panel = "unavailable"

[review.subagents.only]
agent = "acp.goose"
review_type = "default"

[review.panels.unavailable]
members = ["only"]
synthesis_agent = "test"
`)
	repo.CommitFile("a.txt", "a", "add a")

	req := testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", EnqueueRequest{
		RepoPath: repo.Path(), GitRef: "HEAD", Agent: "test",
	})
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	jobs, err := db.ListJobs("", "", 0, 0)
	require.NoError(t, err)
	assert.Empty(t, jobs)
}

func TestEnqueuePanelNamedACPMemberPreservesExplicitModel(t *testing.T) {
	server, db, _ := newTestServer(t)
	t.Cleanup(testutil.MockExecutable(t, "goose-panel-explicit", 0))

	const panelConfig = `
review_model = "foreign-workflow-model"

[acp.goose]
command = "goose-panel-explicit"
model = "goose-model"

[review]
default_panel = "solo"

[review.subagents.only]
agent = "acp.goose"
model = "member-model"
review_type = "default"

[review.panels.solo]
members = ["only"]
synthesis_agent = "test"
`
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelConfig)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
	})

	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.Equal(t, "member-model", members[0].Model)
}

// TestEnqueuePanelLookaheadMemberUsesAnalyzeConfig verifies that a lookahead
// panel member with no explicit agent resolves its agent/model from the generic
// per-type [analyze.lookahead] config. The lookahead review type carries no
// bespoke workflow fields, so this exercises the generic override path: if the
// member's review type did not key into [analyze.lookahead], the agent/model
// would fall back to the generic defaults instead.
func TestEnqueuePanelLookaheadMemberUsesAnalyzeConfig(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	const panelWithAnalyzeLookahead = `
[analyze.lookahead]
agent = "test"
model = "lookahead-model"

[review]
default_panel = "solo"

[review.subagents.only]
review_type = "lookahead"

[review.panels.solo]
members = ["only"]
synthesis_agent = "test"
`
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelWithAnalyzeLookahead)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
	})

	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.Equal("test", members[0].Agent,
		"lookahead member should resolve its agent from [analyze.lookahead]")
	assert.Equal("lookahead-model", members[0].Model,
		"lookahead member should resolve its model from [analyze.lookahead]")
}

func TestEnqueuePanelOmittedMemberAgentAutoDetectDoesNotInheritRequestedModel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("minimal PATH setup uses POSIX symlink")
	}
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "panel-auto-detected"})

	gitPath, gitErr := exec.LookPath("git")
	require.NoError(t, gitErr)
	binDir := t.TempDir()
	require.NoError(t, os.Symlink(gitPath, filepath.Join(binDir, "git")))
	t.Setenv("PATH", binDir)

	const panelWithOmittedAgent = `
agent = "acp.unavailable-default"

[acp.unavailable-default]
command = "roborev-missing-panel-default"

[review]
default_panel = "solo"

[review.subagents.only]
review_type = "default"

[review.panels.solo]
members = ["only"]
synthesis_agent = "test"
`
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelWithOmittedAgent)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Model:    "top-level-model",
	})

	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.Equal("panel-auto-detected", members[0].Agent)
	assert.Empty(members[0].Model)
}

// TestEnqueuePanelSynthesisBackupPersisted verifies a panel's
// synthesis_backup_agent/synthesis_backup_model are written to the synthesis
// job row so the worker can prefer them on synthesis failover.
func TestEnqueuePanelSynthesisBackupPersisted(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	const backupPanel = `
[review]
default_panel = "trio"

[review.subagents.bug]
agent = "test"
review_type = "default"

[review.subagents.security]
agent = "test"
review_type = "security"

[review.panels.trio]
members = ["bug", "security"]
synthesis_agent = "test"
synthesis_backup_agent = "claude-code"
synthesis_backup_model = "opus"
`
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", backupPanel)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
	})

	synth, err := db.GetSynthesisJob(resp.PanelRunUUID)
	require.NoError(t, err)
	require.NotNil(t, synth)
	assert.Equal("claude-code", synth.BackupAgent, "synthesis backup agent persisted")
	assert.Equal("opus", synth.BackupModel, "synthesis backup model persisted")
	assert.Empty(synth.PanelMemberConfigJSON, "a panel without synthesis instructions stores no synthesis config")
}

// TestEnqueuePanelSynthesisInstructionsPersisted verifies a panel's
// synthesis_instructions are frozen on the synthesis job row, so the worker
// and later reruns use the instructions the run was queued with.
func TestEnqueuePanelSynthesisInstructionsPersisted(t *testing.T) {
	server, db, _ := newTestServer(t)

	const instructionsPanel = `
[review]
default_panel = "duo"

[review.subagents.bug]
agent = "test"
review_type = "default"

[review.subagents.security]
agent = "test"
review_type = "security"

[review.panels.duo]
members = ["bug", "security"]
synthesis_agent = "test"
synthesis_instructions = """
Verify each finding against the code.
Start each problem with "Label: just fix" or "Label: needs the user".
"""
`
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", instructionsPanel)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
	})

	synth, err := db.GetSynthesisJob(resp.PanelRunUUID)
	require.NoError(t, err)
	require.NotNil(t, synth)
	instructions, err := synthesisInstructions(synth)
	require.NoError(t, err)
	assert.Equal(t,
		"Verify each finding against the code.\nStart each problem with \"Label: just fix\" or \"Label: needs the user\".",
		instructions)
}

// TestEnqueueSingleMemberPanelSynthesisBackupPersisted verifies the single-member
// override block that surfaces the member's agent/model on the parent row does
// NOT clear the synthesis backup agent/model.
func TestEnqueueSingleMemberPanelSynthesisBackupPersisted(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	const soloBackup = `
[review]
default_panel = "solo"

[review.subagents.only]
agent = "test"
model = "member-model"
reasoning = "fast"
review_type = "default"

[review.panels.solo]
members = ["only"]
synthesis_agent = "codex"
synthesis_model = "synth-model"
synthesis_backup_agent = "claude-code"
synthesis_backup_model = "opus"
`
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", soloBackup)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
	})

	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 1)
	assert.Equal("test", members[0].Agent, "member row carries the member's agent")

	synth, err := db.GetSynthesisJob(resp.PanelRunUUID)
	require.NoError(t, err)
	require.NotNil(t, synth)
	assert.Equal("codex", synth.Agent, "single-member synthesis keeps execution agent")
	assert.Equal("synth-model", synth.Model, "single-member synthesis keeps execution model")
	assert.Equal("standard", synth.Reasoning, "single-member synthesis keeps execution reasoning")
	assert.Equal("claude-code", synth.BackupAgent, "single-member must not clear backup agent")
	assert.Equal("opus", synth.BackupModel, "single-member must not clear backup model")
}

// TestEnqueuePanelUndefinedIsHardError verifies an undefined --panel is a 400
// that creates no jobs.
func TestEnqueuePanelUndefinedIsHardError(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a", "add a")

	req := testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
		Panel:    "nope",
	})
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())

	jobs, err := db.ListJobs("", "", 100, 0)
	require.NoError(t, err)
	assert.Empty(jobs, "undefined panel must not create a job")
}

// TestEnqueuePanelNoneForcesSingle verifies Panel="none" forces a single-agent
// job even with a default_panel configured.
func TestEnqueuePanelNoneForcesSingle(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelTOML)
	repo.CommitFile("a.txt", "a", "add a")

	job := enqueueViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
		Panel:    "none",
	})

	assert.Empty(job.PanelRunUUID, "none forces a single-agent job")
	assert.Empty(job.PanelRole)

	stored, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(storage.JobTypeReview, stored.JobType)
	assert.Empty(stored.PanelRunUUID)
}

// TestPostCommitStaysSingleAgent verifies an automatic source with a
// default_panel but no hook_review_panel stays single-agent (no fan-out).
func TestPostCommitStaysSingleAgent(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	const defaultOnly = `
[review]
default_panel = "trio"

[review.subagents.bug]
agent = "test"
review_type = "default"

[review.subagents.security]
agent = "test"
review_type = "security"

[review.subagents.design]
agent = "test"
review_type = "design"

[review.panels.trio]
members = ["bug", "security", "design"]
synthesis_agent = "test"
`
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", defaultOnly)
	repo.CommitFile("a.txt", "a", "add a")

	job := enqueueViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
		Source:   "post_commit",
	})

	assert.Empty(job.PanelRunUUID, "post_commit with no hook_review_panel stays single-agent")
	stored, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(storage.JobTypeReview, stored.JobType)
}

func TestPostCommitHookAutoDesignUsesHTTPSource(t *testing.T) {
	assert := assert.New(t)
	ResetAutoDesignMetricsForTest()
	t.Cleanup(ResetAutoDesignMetricsForTest)
	server, db, _ := newTestServer(t)

	const hookOnlyAutoDesign = `
[auto_design_review]
hook_enabled = true
trigger_paths = ["migrations/**"]
`
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", hookOnlyAutoDesign)
	repo.CommitFile("base.txt", "base", "base")
	sha := repo.CommitFile("migrations/001.sql", "create table t(id integer);\n", "feat: add migration")

	job := enqueueViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   sha,
		Agent:    "test",
		Source:   "post_commit",
	})
	assert.Equal("post_commit", job.Source)

	stored, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal("post_commit", stored.Source)

	storedRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	assert.Equal(1, autoDesignRowsForSHA(t, db, storedRepo.ID, sha),
		"hook-only auto-design should see the post_commit source from HTTP enqueue")
	assert.EqualValues(1, AutoDesignMetricsSnapshot().TriggeredHeuristic)
}

// TestEnqueueStoredPromptSkipsPanel verifies a stored-prompt job (run/analyze/
// compact) is never fanned into a review panel, even with default_panel set:
// the panel synthesis worker assumes member code reviews, not prompt output.
func TestEnqueueStoredPromptSkipsPanel(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelTOML)
	repo.CommitFile("a.txt", "a", "add a")

	job := enqueueViaHTTP(t, server, EnqueueRequest{
		RepoPath:     repo.Path(),
		GitRef:       "prompt",
		Agent:        "test",
		JobType:      storage.JobTypeTask,
		CustomPrompt: "Summarize the recent changes.",
	})

	assert.Empty(job.PanelRunUUID, "stored-prompt job must not fan into a panel")
	assert.Empty(job.PanelRole)

	stored, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(storage.JobTypeTask, stored.JobType)
	assert.Empty(stored.PanelRunUUID)
}

func TestEnqueuePostCommitPanelDuplicateSkips(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", panelTOML)
	repo.CommitFile("a.txt", "a", "add a")
	body := EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
		Source:   storage.JobSourcePostCommit,
	}
	subID, eventCh := server.broadcaster.Subscribe("")
	defer server.broadcaster.Unsubscribe(subID)

	first := enqueueRaw(t, server, body)
	require.Equal(t, http.StatusCreated, first.Code, first.Body.String())
	require.Len(t, eventCh, 1, "created panel should broadcast job.enqueued")
	<-eventCh
	beforeActivity := 0
	for _, entry := range server.activityLog.Recent() {
		if entry.Event == "job.enqueued" {
			beforeActivity++
		}
	}

	second := enqueueRaw(t, server, body)
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	var skipped EnqueueSkippedResponse
	testutil.DecodeJSON(t, second, &skipped)
	assert.True(t, skipped.Skipped)

	jobs, err := db.ListJobs("", "", 100, 0)
	require.NoError(t, err)
	assert.Len(t, jobs, 4)
	assert.Empty(t, eventCh, "duplicate panel must not broadcast an event")
	afterActivity := 0
	for _, entry := range server.activityLog.Recent() {
		if entry.Event == "job.enqueued" {
			afterActivity++
		}
	}
	assert.Equal(t, beforeActivity, afterActivity)
}

// TestEnqueuePanelNonVotingMemberGetsBanner verifies a non_voting subagent is
// enqueued like any other member, is flagged non-voting on its job row, stores
// no banner in output_prefix, and has its stored review opened by the advisory
// banner when read back.
func TestEnqueuePanelNonVotingMemberGetsBanner(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)

	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", `
[review]
default_panel = "trial"

[review.subagents.bug]
agent = "test"
review_type = "default"

[review.subagents.observer]
agent = "test"
review_type = "security"
non_voting = true

[review.panels.trial]
members = ["bug", "observer"]
synthesis_agent = "test"
`)
	repo.CommitFile("a.txt", "a", "add a")

	resp := enqueuePanelViaHTTP(t, server, EnqueueRequest{
		RepoPath: repo.Path(),
		GitRef:   "HEAD",
		Agent:    "test",
	})

	members, err := db.GetPanelMembers(resp.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 2)

	assert.Equal("bug", members[0].PanelMemberName)
	assert.False(members[0].NonVoting)
	assert.Empty(members[0].OutputPrefix)

	assert.Equal("observer", members[1].PanelMemberName)
	assert.True(members[1].NonVoting)
	assert.Empty(members[1].OutputPrefix, "the banner is composed at read time, never stored in the prefix")

	// The banner is composed when the review is read, so it is never lost.
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running' WHERE id = ?`, members[1].ID)
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, members[1].ID, "test", "", "- High: bug in a.go:1"))
	review, err := db.GetReviewByJobID(members[1].ID)
	require.NoError(t, err)
	assert.True(strings.HasPrefix(review.Output, storage.NonVotingBanner), review.Output)
	assert.Contains(review.Output, "bug in a.go:1")
}

func TestPanelQuotaWaitKeepsSynthesisBlocked(t *testing.T) {
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", strings.Replace(panelTOML, `members = ["bug", "security", "design"]`, `members = ["bug", "security"]`, 1))
	repo.CommitFile("a.txt", "a", "add a")
	panel := enqueuePanelViaHTTP(t, server, EnqueueRequest{RepoPath: repo.Path(), GitRef: "HEAD", Agent: "test"})
	first, err := db.ClaimJob("first")
	require.NoError(t, err)
	require.NotNil(t, first)
	require.NoError(t, db.CompleteJob(first.ID, "test", string(testutil.ReviewFixtureJSON("No issues."))))
	second, err := db.ClaimJob("second")
	require.NoError(t, err)
	require.NotNil(t, second)
	reset := time.Now().Add(time.Hour)
	server.workerPool.classify = func(name, message string) agent.LimitClassification {
		return agent.LimitClassification{Kind: agent.LimitKindQuota, ResetAt: reset}
	}
	server.workerPool.failOrRetryInner("second", second, "test", "quota exhausted", true)
	waiting, err := db.GetJobByID(second.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusQueued, waiting.Status)
	require.NotNil(t, waiting.RetryNotBefore)
	assert.WithinDuration(t, reset, *waiting.RetryNotBefore, time.Second)
	require.NoError(t, db.MaybeReleasePanelSynthesisContext(t.Context(), panel.PanelRunUUID))
	synth, err := db.GetJobByID(panel.ID)
	require.NoError(t, err)
	assert.True(t, synth.ClaimBlocked)
	claimed, err := db.ClaimJob("third")
	require.NoError(t, err)
	assert.Nil(t, claimed)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET retry_not_before = ? WHERE id = ?`, time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano), second.ID)
	require.NoError(t, err)
	claimed, err = db.ClaimJob("third")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, second.ID, claimed.ID)
	server.workerPool.agentCooldownsMu.Lock()
	delete(server.workerPool.agentCooldowns, "test")
	server.workerPool.agentCooldownsMu.Unlock()
	server.workerPool.processJob("third", claimed)
	require.NoError(t, db.MaybeReleasePanelSynthesisContext(t.Context(), panel.PanelRunUUID))
	claimed, err = db.ClaimJob("fourth")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, panel.ID, claimed.ID)
}
