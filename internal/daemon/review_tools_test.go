package daemon

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/workerpool"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/testutil"
)

func TestHandleEnqueueRejectsStrictToolsWithUnsupportedAgent(t *testing.T) {
	const agentName = "strict-tools-enqueue"
	agent.RegisterForTest(t, &jobtest.StructuredWorkerTestAgent{NameValue: agentName})
	repoDir := t.TempDir()
	testutil.InitTestGitRepo(t, repoDir)
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".roborev.toml"), []byte(jobtest.StrictCustomTypeConfig), 0o644))

	db, _ := testutil.OpenTestDBWithDir(t)
	server := NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { _ = server.Close() })
	w := serve(server, testutil.MakeJSONRequest(t, http.MethodPost, "/api/enqueue", daemonapi.EnqueueRequest{
		RepoPath: repoDir, GitRef: "HEAD", Agent: agentName, ReviewType: "custom",
	}))

	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "does not support strict review tools")
	queued, _, _, _, _, _, _, _, _ := db.GetJobCounts()
	assert.Zero(t, queued)
}

func TestPanelRerunKeepsFrozenToolPolicy(t *testing.T) {
	server, db, _ := newTestServer(t)
	oldRunUUID, members, synth := enqueueServerPanelRun(t, db, 1)
	_, err := db.ExecContext(t.Context(),
		"UPDATE review_jobs SET review_type = 'custom', panel_member_config_json = ? WHERE id = ?",
		`{"name":"member","tools":{"mode":"read-only","mcp":{}}}`, members[0].ID,
	)
	require.NoError(t, err)
	member, err := db.GetJobByID(members[0].ID)
	require.NoError(t, err)
	// The type no longer declares tools; the queued member keeps its policy.
	require.NoError(t, os.WriteFile(filepath.Join(member.RepoPath, ".roborev.toml"),
		[]byte("[review.types.custom]\ntemplate = \"custom.md\"\n"), 0o644))

	_, rerunMembers := rerunAndLoadNewRun(t, server, db, oldRunUUID, synth.ID)
	require.Len(t, rerunMembers, 1)
	cfg := config.DefaultConfig()
	settings, err := workerpool.ReviewJobSettings(t.Context(), &rerunMembers[0], member.RepoPath, cfg)
	require.NoError(t, err)
	assert.Equal(t, &config.ReviewToolPolicy{Mode: "read-only", MCP: map[string][]string{}}, settings.Tools)
}
