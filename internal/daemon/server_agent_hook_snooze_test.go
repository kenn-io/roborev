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

	setBody, err := json.Marshal(AgentHookSnoozeRequest{
		RepoPath:     mainRoot,
		WorktreePath: repo.Root,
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

	offBody, err := json.Marshal(AgentHookSnoozeRequest{
		RepoPath:     mainRoot,
		WorktreePath: repo.Root,
		Branch:       "feature/api",
		Enabled:      false,
	})
	require.NoError(t, err)
	off := serveHuma(
		t, server, http.MethodPost, "/api/agent-hook/snooze", offBody,
	)
	require.Equal(t, http.StatusOK, off.Code, off.Body.String())

	resumed := serveHuma(t, server, http.MethodGet, resolvePath, nil)
	require.Equal(t, http.StatusOK, resumed.Code)
	var resumedMetadata ResolveRepoOutput
	require.NoError(t, json.Unmarshal(resumed.Body.Bytes(), &resumedMetadata.Body))
	require.NotNil(t, resumedMetadata.Body.Repo)
	assert.Nil(resumedMetadata.Body.Repo.AgentHookSnoozedUntil)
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

// Immediate reminders pass the hook's worktree root and deferred reminders
// pass PendingReminder.WorktreeRoot, so both reach this gate with the
// originating worktree.
func TestAgentHookSourceReadsGuidelinesFromOriginatingWorktree(t *testing.T) {
	_, db, _ := newTestServer(t)
	repo := testutil.NewTestRepo(t)
	repo.CommitFile("base.txt", "base", "initial")
	guided := filepath.Join(t.TempDir(), "guided")
	unguided := filepath.Join(t.TempDir(), "unguided")
	repo.RunGit("worktree", "add", "-b", "guided", guided)
	repo.RunGit("worktree", "add", "-b", "unguided", unguided)
	require.NoError(t, os.WriteFile(filepath.Join(guided, ".roborev.toml"),
		[]byte("review_guidelines = 'worktree guidance'\n"), 0o600))
	mainRoot, err := gitrepo.MainRoot(t.Context(), repo.Root)
	require.NoError(t, err)
	_, err = db.GetOrCreateRepo(mainRoot)
	require.NoError(t, err)
	src := daemonAgentHookSource{db: db}

	resolved, ok := src.ResolveTrackedRepo(t.Context(), guided, "guided")
	require.True(t, ok)
	require.True(t, resolved.Tracked)
	assert.False(t, resolved.ReviewGuidelinesMissing, "worktree guidance enables its reminders")

	// Tracked guidance on the main checkout's feature branch belongs to that
	// checkout, not to the default branch or other worktrees.
	repo.RunGit("checkout", "-b", "main-checkout-feature")
	repo.CommitFile(".roborev.toml", "review_guidelines = 'main checkout guidance'\n", "main checkout guidance")
	resolved, ok = src.ResolveTrackedRepo(t.Context(), unguided, "unguided")
	require.True(t, ok)
	require.True(t, resolved.Tracked)
	assert.True(t, resolved.ReviewGuidelinesMissing, "main checkout guidance must not enable another worktree")
}
