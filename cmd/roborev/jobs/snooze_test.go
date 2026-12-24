package jobs

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/daemonapi"
)

func TestSnoozeCommandSetsAndClearsCurrentWorkspace(t *testing.T) {
	assert := assert.New(t)
	repo := clitest.NewGitRepo(t)
	repo.CommitFile("main.go", "package main\n", "initial")
	repo.Run("checkout", "-b", "feature/snooze")

	requests := make(chan daemonapi.AgentHookSnoozeRequest, 2)
	clitest.NewMockDaemon(t, clitest.MockRefineHooks{
		Routes: map[string]http.HandlerFunc{"/api/agent-hook/snooze": func(w http.ResponseWriter, r *http.Request) {
			var req daemonapi.AgentHookSnoozeRequest
			assert.NoError(json.NewDecoder(r.Body).Decode(&req))
			requests <- req
			clitest.RespondJSON(w, http.StatusOK, map[string]any{"snoozed": req.Enabled})
		}},
	})
	clitest.Chdir(t, repo.Dir)

	started := time.Now()
	var onOutput bytes.Buffer
	on := SnoozeCmd()
	on.SetOut(&onOutput)
	on.SetArgs([]string{"on"})
	require.NoError(t, on.Execute())
	onRequest := <-requests
	assert.True(onRequest.Enabled)
	assert.Equal(repo.Dir, onRequest.RepoPath)
	assert.Equal(repo.Dir, onRequest.WorktreePath)
	assert.Equal("feature/snooze", onRequest.Branch)
	assert.WithinDuration(started.Add(defaultAgentHookSnooze), onRequest.SnoozedUntil, 5*time.Second)
	assert.Contains(onOutput.String(), "Reviews will continue to run")

	var offOutput bytes.Buffer
	off := SnoozeCmd()
	off.SetOut(&offOutput)
	off.SetArgs([]string{"off"})
	require.NoError(t, off.Execute())
	offRequest := <-requests
	assert.False(offRequest.Enabled)
	assert.Equal("feature/snooze", offRequest.Branch)
	assert.True(offRequest.SnoozedUntil.IsZero())
	assert.Contains(offOutput.String(), "Agent hook resumed")
}
