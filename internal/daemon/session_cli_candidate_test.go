package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	gitpkg "go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestFindCompatibleReusableSessionUsesResolvedAgentCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake Gemini command uses a POSIX shell")
	}
	server, db, tmpDir := newTestServer(t)
	repoDir := filepath.Join(tmpDir, "testrepo")
	testRepo := testutil.InitTestGitRepo(t, repoDir)
	testRepo.CheckoutNewBranch("feature/session")

	reuseSessions := true
	cfg := server.configWatcher.Config()
	cfg.ReuseReviewSession = &reuseSessions
	cfg.ReuseReviewSessionLookback = 1
	geminiCommand := filepath.Join(tmpDir, "gemini")
	require.NoError(t, os.WriteFile(geminiCommand, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	cfg.GeminiCmd = geminiCommand

	repoRoot, err := gitpkg.GetMainRepoRoot(repoDir)
	require.NoError(t, err)
	repo, err := db.GetOrCreateRepo(repoRoot, config.ResolveRepoIdentity(repoRoot, nil))
	require.NoError(t, err)
	sha := testRepo.HeadSHA()
	commit, err := db.GetOrCreateCommit(repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)

	seedCandidate := func(sessionID, sessionCLI string, finishedAt time.Time) {
		t.Helper()
		job, err := db.EnqueueJob(storage.EnqueueOpts{
			RepoID: repo.ID, CommitID: commit.ID, GitRef: sha, Branch: "feature/session",
			Agent: "gemini", Model: "gemini-3.1-pro-preview", Reasoning: "thorough",
			ReviewType: config.ReviewTypeDefault,
		})
		require.NoError(t, err)
		claimed, err := db.ClaimJob("session-worker")
		require.NoError(t, err)
		require.Equal(t, job.ID, claimed.ID)
		require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "gemini", "prompt", "No issues found."))
		_, err = db.ExecContext(t.Context(), `
			UPDATE review_jobs
			SET session_id = ?, session_cli = ?, finished_at = ?
			WHERE id = ?`,
			sessionID, sessionCLI, finishedAt.Format(time.RFC3339Nano), job.ID,
		)
		require.NoError(t, err)
	}
	now := time.Now()
	seedCandidate("older-gemini-session", "gemini", now.Add(-2*time.Minute))
	seedCandidate("newer-agy-session", "agy", now.Add(-time.Minute))

	opts := storage.EnqueueOpts{
		RepoID: repo.ID, GitRef: sha, Branch: "feature/session",
		Agent: "gemini", Model: "gemini-3.1-pro-preview", Reasoning: "thorough",
		ReviewType: config.ReviewTypeDefault,
	}
	sessionID, _, _ := findCompatibleReusableSession(
		t.Context(), db, repoRoot, sha, opts, nil, nil, cfg, nil, 0,
	)
	assert.Equal(t, "older-gemini-session", sessionID)
}

func TestCodexReusableSessionProviderNormalization(t *testing.T) {
	f := newSessionReuseFixture(t)
	f.cfg.CodexCmd = "true"
	f.cfg.IsolateReviews = false
	sha := f.git.HeadSHA()
	commit, err := f.db.GetOrCreateCommit(f.repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)
	opts := storage.EnqueueOpts{RepoID: f.repo.ID, CommitID: commit.ID, GitRef: sha, Branch: "feature/session", Agent: "codex", Model: "fixture", Reasoning: "thorough", ReviewType: config.ReviewTypeDefault, Provider: "openai"}
	job, err := f.db.EnqueueJob(opts)
	require.NoError(t, err)
	_, err = f.db.ClaimJob("session-worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(f.db, job.ID, "codex", "prompt", "No issues found."))
	_, err = f.db.ExecContext(t.Context(), `UPDATE review_jobs SET session_id = ?, session_cli = ? WHERE id = ?`, "fixture-session", "codex", job.ID)
	require.NoError(t, err)
	opts.Provider = ""
	session, _, _ := findCompatibleReusableSession(t.Context(), f.db, f.repo.RootPath, sha, opts, nil, nil, f.cfg, nil, 0)
	assert.Equal(t, "fixture-session", session)
	opts.Provider = "openrouter"
	session, _, _ = findCompatibleReusableSession(t.Context(), f.db, f.repo.RootPath, sha, opts, nil, nil, f.cfg, nil, 0)
	assert.Empty(t, session)
}

func TestConsecutiveCodexReviewsReuseDefaultModelSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake Codex command uses a POSIX shell")
	}
	server, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("base.txt", "base\n", "base")
	repo.CheckoutNewBranch("feature/session")
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	const id = "12345678-1234-4234-8234-123456789abc"
	sessions := filepath.Join(dir, "sessions", "2026", "01", "01")
	require.NoError(t, os.MkdirAll(sessions, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sessions, "rollout-fixture-"+id+".jsonl"), []byte(
		"{\"type\":\"session_meta\",\"payload\":{\"id\":\""+id+"\"}}\n{\"type\":\"turn_context\",\"payload\":{\"model\":\"gpt-fixture\"}}\n"), 0o600))
	command := filepath.Join(dir, "codex")
	args := filepath.Join(dir, "args")
	message, err := json.Marshal(string(testutil.ReviewFixtureJSON("No issues found.")))
	require.NoError(t, err)
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in *--help*) echo 'usage --sandbox --ignore-user-config --thread-source'; exit 0;; esac
printf '%%s\n' "$@" > %q
cat <<'EVENTS'
{"type":"thread.started","thread_id":"%s"}
{"type":"item.completed","item":{"type":"agent_message","text":%s}}
EVENTS
`, args, id, message)
	require.NoError(t, os.WriteFile(command, []byte(script), 0o755))
	cfg := server.configWatcher.Config()
	cfg.CodexCmd, cfg.IsolateReviews, cfg.ReuseReviewSession = command, false, new(true)
	for _, content := range []string{"first", "second"} {
		head := repo.CommitFile("file.txt", content+"\n", content)
		job := enqueueViaHTTP(t, server, EnqueueRequest{RepoPath: repo.Path(), GitRef: head, Agent: "codex"})
		assert.Empty(t, job.Model)
		claimed, err := db.ClaimJob(testWorkerID)
		require.NoError(t, err)
		require.NotNil(t, claimed)
		server.workerPool.processJob(testWorkerID, claimed)
		stored, err := db.GetJobByID(job.ID)
		require.NoError(t, err)
		require.Equal(t, storage.JobStatusDone, stored.Status, stored.Error)
		assert.Equal(t, "gpt-fixture", stored.Model)
		assert.Empty(t, stored.RequestedModel)
	}
	commandArgs, err := os.ReadFile(args)
	require.NoError(t, err)
	assert.Contains(t, string(commandArgs), "\nresume\n")
	assert.Contains(t, string(commandArgs), id)
}
