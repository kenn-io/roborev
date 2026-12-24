package daemon

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/testutil"
)

func TestAgentHookSnoozeAPIUpdatesResolveMetadata(t *testing.T) {
	assert := assert.New(t)
	server, db, _ := newTestServer(t)
	repo := testutil.NewTestRepo(t)
	mainRoot, err := gitrepo.MainRoot(t.Context(), repo.Root)
	require.NoError(t, err)
	_, err = db.GetOrCreateRepo(mainRoot)
	require.NoError(t, err)
	until := time.Now().Add(2 * time.Hour).UTC().Round(0)

	sub := filepath.Join(repo.Root, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	setBody, err := json.Marshal(AgentHookSnoozeRequest{
		RepoPath:     mainRoot,
		WorktreePath: sub,
		Branch:       "feature/api",
		Enabled:      true,
		SnoozedUntil: until,
	})
	require.NoError(t, err)
	set := serveHuma(
		t, server, http.MethodPost, "/api/agent-hook/snooze", setBody,
	)
	require.Equal(t, http.StatusOK, set.Code, set.Body.String())

	resolvePath := "/api/repos/resolve?path=" + url.QueryEscape(repo.Root) +
		"&branch=" + url.QueryEscape("feature/api")
	resolved := serveHuma(t, server, http.MethodGet, resolvePath, nil)
	require.Equal(t, http.StatusOK, resolved.Code)
	var metadata ResolveRepoOutput
	require.NoError(t, json.Unmarshal(resolved.Body.Bytes(), &metadata.Body))
	require.NotNil(t, metadata.Body.Repo)
	require.NotNil(t, metadata.Body.Repo.AgentHookSnoozedUntil)
	assert.Equal(until, *metadata.Body.Repo.AgentHookSnoozedUntil)

	other := serveHuma(
		t, server, http.MethodGet,
		"/api/repos/resolve?path="+url.QueryEscape(repo.Root)+"&branch=other",
		nil,
	)
	require.Equal(t, http.StatusOK, other.Code)
	var otherMetadata ResolveRepoOutput
	require.NoError(t, json.Unmarshal(other.Body.Bytes(), &otherMetadata.Body))
	require.NotNil(t, otherMetadata.Body.Repo)
	assert.Nil(otherMetadata.Body.Repo.AgentHookSnoozedUntil)

	// Older clients could store a snooze under the supplied directory.
	_, err = db.SetAgentHookSnooze(mainRoot, sub, "feature/api", until)
	require.NoError(t, err)
	offBody, err := json.Marshal(AgentHookSnoozeRequest{
		RepoPath:     mainRoot,
		WorktreePath: sub,
		Branch:       "feature/api",
		Enabled:      false,
	})
	require.NoError(t, err)
	off := serveHuma(
		t, server, http.MethodPost, "/api/agent-hook/snooze", offBody,
	)
	require.Equal(t, http.StatusOK, off.Code, off.Body.String())

	activeBeforeRemoval, err := db.ListActiveAgentHookSnoozes(time.Now())
	require.NoError(t, err)
	assert.Empty(activeBeforeRemoval)
	_, err = db.SetAgentHookSnooze(mainRoot, mainRoot, "feature/api", until)
	require.NoError(t, err)
	require.NoError(t, os.Remove(sub))
	off = serveHuma(t, server, http.MethodPost, "/api/agent-hook/snooze", offBody)
	require.Equal(t, http.StatusBadRequest, off.Code, off.Body.String())
	assert.Contains(off.Body.String(), "resume from the checkout root")
	missing := serveHuma(t, server, http.MethodPost, "/api/agent-hook/snooze", setBody)
	assert.Equal(http.StatusBadRequest, missing.Code)

	require.NoError(t, os.WriteFile(sub, nil, 0o600))
	off = serveHuma(t, server, http.MethodPost, "/api/agent-hook/snooze", offBody)
	require.Equal(t, http.StatusBadRequest, off.Code, off.Body.String())
	assert.Contains(off.Body.String(), "worktree_path is not in a Git checkout; resume from the checkout root")
	require.NoError(t, os.Remove(sub))

	_, err = db.SetAgentHookSnooze(mainRoot, sub, "feature/api", until)
	require.NoError(t, err)
	off = serveHuma(t, server, http.MethodPost, "/api/agent-hook/snooze", offBody)
	require.Equal(t, http.StatusOK, off.Code, off.Body.String())
	active, err := db.ListActiveAgentHookSnoozes(time.Now())
	require.NoError(t, err)
	require.Len(t, active, 1)
	assert.Equal(mainRoot, active[0].WorktreePath)

	relative, err := json.Marshal(AgentHookSnoozeRequest{
		RepoPath: mainRoot, WorktreePath: ".", Enabled: true, SnoozedUntil: until,
	})
	require.NoError(t, err)
	assert.Equal(http.StatusBadRequest, serveHuma(t, server, http.MethodPost, "/api/agent-hook/snooze", relative).Code)
}

func TestAgentHookSourceReportsMissingReviewGuidelines(t *testing.T) {
	for _, tc := range []struct {
		name    string
		files   map[string]string
		missing bool
	}{
		{name: "no guidance", files: map[string]string{"main.go": "package main\n"}, missing: true},
		{name: "empty review_guidelines", files: map[string]string{".roborev.toml": "agent = \"test\"\n"}, missing: true},
		{name: "review_guidelines", files: map[string]string{".roborev.toml": "review_guidelines = \"Flag missing tests.\"\n"}},
		{name: "REVIEW.md fallback", files: map[string]string{"REVIEW.md": "Flag missing tests.\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, db, _ := newTestServer(t)
			repo := testutil.NewTestRepo(t)
			repo.CommitFiles(tc.files, "initial")
			mainRoot, err := gitrepo.MainRoot(t.Context(), repo.Root)
			require.NoError(t, err)
			_, err = db.GetOrCreateRepo(mainRoot)
			require.NoError(t, err)

			resolved, ok := daemonAgentHookSource{db: db}.ResolveTrackedRepo(
				t.Context(), repo.Root, "main",
			)

			require.True(t, ok)
			require.True(t, resolved.Tracked)
			assert.Equal(t, tc.missing, resolved.ReviewGuidelinesMissing)
		})
	}
}
