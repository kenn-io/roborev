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
		{name: "invalid default branch config suppresses REVIEW.md", files: map[string]string{".roborev.toml": "review_guidelines = [\n", "REVIEW.md": "Flag missing tests.\n"}, missing: true},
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
// originating worktree. Without default-branch config, only that worktree's
// own files count; the main checkout's config, tracked or untracked, does not.
func TestAgentHookSourceReadsGuidelinesFromOriginatingWorktree(t *testing.T) {
	const guidance = "review_guidelines = 'guidance'\n"
	for _, tc := range []struct {
		name                    string
		inA, inB, untrackedMain bool
		trackedMain             bool
		missingA, missingB      bool
	}{
		{name: "only in worktree A", inA: true, missingB: true},
		{name: "only in worktree B", inB: true, missingA: true},
		{name: "tracked on main checkout branch", trackedMain: true, missingA: true, missingB: true},
		{name: "untracked in main checkout", untrackedMain: true, missingA: true, missingB: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, db, _ := newTestServer(t)
			repo := testutil.NewTestRepo(t)
			repo.CommitFile("base.txt", "base", "initial")
			worktreeA := filepath.Join(t.TempDir(), "a")
			worktreeB := filepath.Join(t.TempDir(), "b")
			repo.RunGit("worktree", "add", "-b", "a", worktreeA)
			repo.RunGit("worktree", "add", "-b", "b", worktreeB)
			write := func(dir string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".roborev.toml"), []byte(guidance), 0o600))
			}
			if tc.inA {
				write(worktreeA)
			}
			if tc.inB {
				write(worktreeB)
			}
			if tc.trackedMain {
				repo.RunGit("checkout", "-b", "main-checkout-feature")
				repo.CommitFile(".roborev.toml", guidance, "main checkout guidance")
			}
			if tc.untrackedMain {
				write(repo.Root)
			}
			mainRoot, err := gitrepo.MainRoot(t.Context(), repo.Root)
			require.NoError(t, err)
			_, err = db.GetOrCreateRepo(mainRoot)
			require.NoError(t, err)
			src := daemonAgentHookSource{db: db}

			for _, check := range []struct {
				path, branch string
				missing      bool
			}{{worktreeA, "a", tc.missingA}, {worktreeB, "b", tc.missingB}} {
				resolved, ok := src.ResolveTrackedRepo(t.Context(), check.path, check.branch)
				require.True(t, ok)
				require.True(t, resolved.Tracked)
				assert.Equal(t, check.missing, resolved.ReviewGuidelinesMissing, check.branch)
			}
		})
	}
}
