package daemon

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/pgsync"
	"go.kenn.io/roborev/internal/testutil"
)

func TestAgentHookSessionsLoadsExistingSnapshot(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Dir(agenthook.StatePath()), 0o700))
	body, err := json.Marshal(agenthook.Snapshot{
		Sessions: map[string]agenthook.SessionState{
			"session-1": {Count: 7, ReminderPromptCount: 2, LastSeenAt: time.Now().UTC()},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(agenthook.StatePath(), body, 0o600))
	server, _, _ := newTestServer(t)

	got := serveHuma(t, server, http.MethodGet, "/api/agent-hook/sessions", nil)

	require.Equal(t, http.StatusOK, got.Code)
	var output daemonapi.AgentHookSessionsOutput
	require.NoError(t, json.Unmarshal(got.Body.Bytes(), &output.Body))
	assert.Equal(t, 7, output.Body.Sessions["session-1"].Count)
	assert.Equal(t, 2, output.Body.Sessions["session-1"].ReminderPromptCount)
}

func TestAgentHookFixDoneRemovesFixSession(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Dir(agenthook.StatePath()), 0o700))
	fixSessionID := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	body, err := json.Marshal(agenthook.Snapshot{
		Sessions: map[string]agenthook.SessionState{},
		FixSessions: map[string]agenthook.FixSession{
			"/repo\x00main": {
				ID: fixSessionID, Agent: "claude", SessionID: "session-1",
				ExpiresAt: time.Now().Add(11 * time.Hour),
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(agenthook.StatePath(), body, 0o600))
	server, _, _ := newTestServer(t)
	requestBody, err := json.Marshal(daemonapi.AgentHookFixDoneRequest{FixSessionID: fixSessionID})
	require.NoError(t, err)

	first := serveHuma(t, server, http.MethodPost, "/api/agent-hook/fix-done", requestBody)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	var firstOutput daemonapi.AgentHookFixDoneOutput
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &firstOutput.Body))
	assert.True(t, firstOutput.Body.OK)

	repeated := serveHuma(t, server, http.MethodPost, "/api/agent-hook/fix-done", requestBody)
	assert.Equal(t, http.StatusOK, repeated.Code, repeated.Body.String())
}

func TestAgentHookFixDoneRejectsZeroAndAcceptsUnknownIDs(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	server, _, _ := newTestServer(t)

	for _, tc := range []struct {
		name string
		id   uuid.UUID
		want int
	}{
		{name: "zero", id: uuid.Nil(), want: http.StatusBadRequest},
		{name: "unknown", id: uuid.MustParse("00000000-0000-4000-8000-000000000009"), want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(daemonapi.AgentHookFixDoneRequest{FixSessionID: tc.id})
			require.NoError(t, err)
			response := serveHuma(t, server, http.MethodPost, "/api/agent-hook/fix-done", body)
			assert.Equal(t, tc.want, response.Code, response.Body.String())
		})
	}
}

func TestAgentHookEventUsesDatabaseReviewState(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := testutil.NewGitRepo(t)
	repo.WriteFile(".roborev.toml", "review_guidelines = \"Flag unsafe queries.\"\n")
	repo.CommitFile("main.go", "package main\n", "initial")
	repo.CommitFile("feature.go", "package main\n", "session")
	body, err := json.Marshal(agenthook.Snapshot{Sessions: map[string]agenthook.SessionState{
		"session-1": {OwnedCommits: map[string]bool{repo.HeadSHA(): true}, LastSeenAt: time.Now().UTC()},
	}})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(agenthook.StatePath()), 0o700))
	require.NoError(t, os.WriteFile(agenthook.StatePath(), body, 0o600))
	server, db, _ := newTestServer(t)
	storedRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(storedRepo.ID, repo.HeadSHA(), "Test Author", "session", time.Now())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: storedRepo.ID, CommitID: commit.ID, GitRef: repo.HeadSHA(), Branch: "main", Agent: "test"})
	require.NoError(t, err)
	jobtest.SetJobStatus(t, db, job.ID, storage.JobStatusRunning)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "review", "- High — unsafe query construction"))
	request := agenthook.Request{
		Event:     agenthook.Input{SessionID: "session-1", CWD: repo.Path(), HookEventName: "Stop"},
		Threshold: 100, FailedReviewThreshold: 1, Instruction: "Resolve failed reviews.",
	}
	body, err = json.Marshal(request)
	require.NoError(t, err)
	got := serveHuma(t, server, http.MethodPost, "/api/agent-hook/event", body)
	require.Equal(t, http.StatusOK, got.Code, got.Body.String())
	var response agenthook.Response
	require.NoError(t, json.Unmarshal(got.Body.Bytes(), &response))
	assert.True(t, response.Triggered)
	assert.Equal(t, "failed_reviews", response.TriggeredBy)
	persisted, err := os.ReadFile(agenthook.StatePath())
	require.NoError(t, err)
	var snapshot agenthook.Snapshot
	require.NoError(t, json.Unmarshal(persisted, &snapshot))
	assert.Equal(t, 1, snapshot.Sessions["session-1"].ReminderPromptCount)
}

func TestAgentHookResetPersistsSelectedSession(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Dir(agenthook.StatePath()), 0o700))
	body, err := json.Marshal(agenthook.Snapshot{Sessions: map[string]agenthook.SessionState{
		"session-1": {Count: 1, LastSeenAt: time.Now().UTC()},
		"session-2": {Count: 2, LastSeenAt: time.Now().UTC()},
	}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(agenthook.StatePath(), body, 0o600))
	server, _, _ := newTestServer(t)
	resetBody, err := json.Marshal(daemonapi.AgentHookResetRequest{SessionID: "session-1"})
	require.NoError(t, err)

	reset := serveHuma(
		t, server, http.MethodPost, "/api/agent-hook/reset", resetBody,
	)

	require.Equal(t, http.StatusOK, reset.Code, reset.Body.String())
	sessions := serveHuma(
		t, server, http.MethodGet, "/api/agent-hook/sessions", nil,
	)
	require.Equal(t, http.StatusOK, sessions.Code)
	var output daemonapi.AgentHookSessionsOutput
	require.NoError(t, json.Unmarshal(sessions.Body.Bytes(), &output.Body))
	assert.NotContains(t, output.Body.Sessions, "session-1")
	assert.Equal(t, 2, output.Body.Sessions["session-2"].Count)

	persisted, err := os.ReadFile(agenthook.StatePath())
	require.NoError(t, err)
	var snapshot agenthook.Snapshot
	require.NoError(t, json.Unmarshal(persisted, &snapshot))
	assert.NotContains(t, snapshot.Sessions, "session-1")
	assert.Equal(t, 2, snapshot.Sessions["session-2"].Count)
}

func TestAgentHookCorruptStateDisablesOnlyAgentHookEndpoints(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Dir(agenthook.StatePath()), 0o700))
	corrupt := []byte(`{"sessions":`)
	require.NoError(t, os.WriteFile(agenthook.StatePath(), corrupt, 0o600))
	server, _, _ := newTestServer(t)

	status := serveHuma(t, server, http.MethodGet, "/api/status", nil)
	require.Equal(t, http.StatusOK, status.Code, status.Body.String())

	eventBody, err := json.Marshal(agenthook.Request{
		Event: agenthook.Input{SessionID: "session-1", HookEventName: "Stop"},
	})
	require.NoError(t, err)
	resetBody, err := json.Marshal(daemonapi.AgentHookResetRequest{All: true})
	require.NoError(t, err)
	requests := []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodPost, "/api/agent-hook/event", eventBody},
		{http.MethodGet, "/api/agent-hook/sessions", nil},
		{http.MethodPost, "/api/agent-hook/reset", resetBody},
	}
	for _, request := range requests {
		got := serveHuma(
			t, server, request.method, request.path, request.body,
		)
		assert.Equal(t, http.StatusServiceUnavailable, got.Code, request.path)
		assert.Contains(t, got.Body.String(), "Agent Hook state is unavailable")
	}

	persisted, err := os.ReadFile(agenthook.StatePath())
	require.NoError(t, err)
	assert.Equal(t, corrupt, persisted)
}

func TestAgentHookMutationEndpointsRejectMissingSessionTarget(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	server, _, _ := newTestServer(t)
	eventBody, err := json.Marshal(agenthook.Request{
		Event: agenthook.Input{HookEventName: "Stop"},
	})
	require.NoError(t, err)
	requests := []struct {
		path string
		body []byte
	}{
		{"/api/agent-hook/event", eventBody},
		{"/api/agent-hook/reset", []byte(`{}`)},
	}

	for _, request := range requests {
		got := serveHuma(t, server, http.MethodPost, request.path, request.body)
		assert.Equal(t, http.StatusBadRequest, got.Code, request.path)
	}
}

func TestAgentHookEventAcceptsLargeToolResponse(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	server, _, _ := newTestServer(t)
	body, err := json.Marshal(agenthook.Request{
		Event: agenthook.Input{
			SessionID:     "session-1",
			HookEventName: "Notification",
			ToolResponse: jsontext.Value(
				`{"output":"` + strings.Repeat("x", 1<<20) + `"}`,
			),
		},
	})
	require.NoError(t, err)

	got := serveHuma(t, server, http.MethodPost, "/api/agent-hook/event", body)

	assert.Equal(t, http.StatusOK, got.Code, got.Body.String())
}

func TestAgentHookOpenFailedReviewBehindPassingHistory(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	_, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	head := repo.CommitFiles(map[string]string{
		"main.go":       "package main\n",
		".roborev.toml": "review_guidelines = \"Flag unsafe queries.\"\n",
	}, "initial")
	storedRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	seedAgentHookReviewHistory(t, db, storedRepo.ID, head, 1, 10001)

	jobs, ok := (daemonAgentHookSource{db: db}).ListOpenFailedReviewJobs(t.Context(), storedRepo.RootPath, "main")
	require.True(t, ok)
	require.Len(t, jobs, 1)
	assert.Equal(t, int64(1), jobs[0].ID)
}

func TestAgentHookListJobsForCommits(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	_, db, _ := newTestServer(t)
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	enqueue := func(ref, branch string) *storage.ReviewJob {
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: ref, Branch: branch, Agent: "test", JobType: storage.JobTypeRange, Prompt: "review prompt"})
		require.NoError(t, err)
		return job
	}
	running := enqueue("aaa", "main")
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running' WHERE id = ?`, running.ID)
	require.NoError(t, err)
	canceled := enqueue("base..aaa", "")
	require.NoError(t, db.CancelJob(canceled.ID))
	rerun := enqueue("base..aaa", "")
	twoDot := enqueue("base..aaa", "main")
	enqueue("bbb", "main")
	renamed := enqueue("aaa", "other")
	renamedRange := enqueue("base..aaa", "other")
	historical := enqueue("old..history", "main")
	require.NoError(t, db.CancelJob(historical.ID))

	jobs, ok := (daemonAgentHookSource{db: db}).ListJobsForCommits(t.Context(), repo.RootPath, "main", []string{"aaa"}, []int64{canceled.ID})
	require.True(t, ok)
	var ids []int64
	for _, job := range jobs {
		ids = append(ids, job.ID)
		assert.Empty(t, job.Prompt, "polling reads metadata without prompts")
	}
	assert.ElementsMatch(t, []int64{running.ID, canceled.ID, rerun.ID, twoDot.ID, renamed.ID, renamedRange.ID, historical.ID}, ids,
		"active jobs and observed terminal jobs for matching commits survive branch renames while other commits stay excluded")
}

func TestAgentHookListJobsForCommitsShowsReviewCanceledBeforeFirstLook(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	_, db, _ := newTestServer(t)
	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	enqueue := func(ref string) *storage.ReviewJob {
		job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: ref, Branch: "main", Agent: "test", JobType: storage.JobTypeRange, Prompt: "review prompt"})
		require.NoError(t, err)
		return job
	}
	superseded := enqueue("aaa")
	require.NoError(t, db.CancelJob(superseded.ID))
	rerun := enqueue("aaa")
	// Sync assigns a higher local ID to this earlier attempt.
	older := rerun.EnqueuedAt.Add(-time.Hour)
	require.NoError(t, pgsync.UpsertPulledJob(db, pgsync.PulledJob{
		UUID: uuid.New(), SourceMachineID: uuid.New(), GitRef: "aaa", Branch: "main",
		Agent: "test", JobType: storage.JobTypeRange, Status: "canceled", EnqueuedAt: older, UpdatedAt: older,
	}, repo.ID, nil))
	canceled := enqueue("aaa..bbb")
	require.NoError(t, db.CancelJob(canceled.ID))
	design, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "aaa..bbb", Branch: "main", Agent: "test", JobType: storage.JobTypeRange, ReviewType: "design", Prompt: "design prompt"})
	require.NoError(t, err)

	jobs, ok := (daemonAgentHookSource{db: db}).ListJobsForCommits(t.Context(), repo.RootPath, "main", []string{"aaa", "bbb"}, nil)
	require.True(t, ok)
	byID := map[int64]storage.JobStatus{}
	for _, job := range jobs {
		byID[job.ID] = job.Status
	}
	assert.Equal(t, map[int64]storage.JobStatus{
		rerun.ID:    storage.JobStatusQueued,
		canceled.ID: storage.JobStatusCanceled,
		design.ID:   storage.JobStatusQueued,
	}, byID, "the newest review of each commit shows, so a cancel before the first look ends the wait and an old cancel behind a rerun does not")
}

func TestAgentHookResolveTrackedRepoReadsActiveWorktreeSetting(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	_, db, _ := newTestServer(t)
	repo := testutil.NewGitRepo(t)
	repo.CommitFiles(map[string]string{"main.go": "package main\n"}, "initial")
	storedRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)
	source := daemonAgentHookSource{db: db}
	const setting = "[agent_hook]\nact_on_first_failed_review = true\n"
	const guidelines = "review_guidelines = \"Check error handling.\"\n"

	linked := filepath.Join(t.TempDir(), "linked")
	repo.RunGit("worktree", "add", "-b", "feature", linked)
	resolve := func() agenthook.TrackedRepoResolution {
		got, ok := source.ResolveTrackedRepo(t.Context(), linked, "feature")
		require.True(t, ok)
		require.True(t, got.Tracked)
		assert.Equal(t, storedRepo.RootPath, got.RootPath)
		return got
	}

	repo.CommitFiles(map[string]string{".roborev.toml": guidelines + setting}, "enable")
	assert.True(t, resolve().ActOnFirstFailedReview)

	repo.CommitFiles(map[string]string{".roborev.toml": setting}, "drop guidelines")
	got := resolve()
	assert.True(t, got.ReviewGuidelinesMissing)
	assert.False(t, got.ActOnFirstFailedReview, "a repository without its own guidelines never reads the setting")

	repo.CommitFiles(map[string]string{".roborev.toml": guidelines}, "disable")
	assert.False(t, resolve().ActOnFirstFailedReview)
}

func TestAgentHookReusesReviewAcrossCheckouts(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	server, db, _ := newTestServer(t)
	ctx := t.Context()
	repo := testutil.NewGitRepo(t)
	const origin = "https://example.com/team/project.git"
	repo.AddRemote("origin", origin)
	base := repo.CommitFile(".roborev.toml", "review_guidelines = \"Check error handling.\"\n", "guidelines")
	local, err := db.GetOrCreateRepo(repo.Path(), origin, "remote")
	require.NoError(t, err)
	peer, err := db.GetOrCreateRepo(t.TempDir(), "git@example.com:team/project", "remote")
	require.NoError(t, err)
	event := func(name string) agenthook.Response {
		t.Helper()
		response, err := server.agentHookState.RecordContext(ctx, agenthook.Request{
			Event: agenthook.Input{
				SessionID: "session", CWD: repo.Path(), HookEventName: name, ToolName: "Bash",
				ToolInput: map[string]jsontext.Value{"command": jsontext.Value(`"git commit -m change"`)},
			},
			Threshold: 100, FailedReviewThreshold: 1, Instruction: "Resolve failed reviews.",
		})
		require.NoError(t, err)
		return response
	}
	event("PreToolUse")
	head := repo.CommitFile("main.go", "package main\n", "change")
	event("PostToolUse")
	require.True(t, server.agentHookState.Sessions()["session"].OwnedCommits[head])

	testutil.CreateCompletedReview(t, db, peer.ID, base, "test", "High: unrelated finding")
	opts := storage.EnqueueOpts{RepoID: peer.ID, GitRef: head, Branch: "topic", JobType: storage.JobTypeReview, Agent: "test"}
	job, duplicate, err := db.EnqueuePostCommitJob(ctx, opts)
	require.NoError(t, err)
	require.False(t, duplicate)
	opts.RepoID, opts.Branch = local.ID, "main"
	_, duplicate, err = db.EnqueuePostCommitJob(ctx, opts)
	require.NoError(t, err)
	require.True(t, duplicate)

	// Matching the SHA alone must not include another repository or a
	// checkout-specific job carrying that ref.
	fork, err := db.GetOrCreateRepo(t.TempDir(), "https://example.com/fork/project.git", "remote")
	require.NoError(t, err)
	_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: fork.ID, Agent: "test", GitRef: head, JobType: storage.JobTypeReview})
	require.NoError(t, err)
	_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: peer.ID, Agent: "test", GitRef: head, JobType: storage.JobTypeFix})
	require.NoError(t, err)
	source := daemonAgentHookSource{db: db}
	for _, branch := range []string{"main", "topic"} {
		jobs, ok := source.ListJobsForCommits(ctx, local.RootPath, branch, []string{head}, nil)
		require.True(t, ok)
		if assert.Len(t, jobs, 1, branch) {
			assert.Equal(t, job.ID, jobs[0].ID)
			assert.Equal(t, storage.JobStatusQueued, jobs[0].Status)
		}
	}
	jobtest.SetJobStatus(t, db, job.ID, storage.JobStatusRunning)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "review", "High: missing error check"))
	response := event("Stop")
	assert.Contains(t, response.Reason, fmt.Sprintf("Review job IDs: %d.", job.ID))
	assert.Equal(t, "failed_reviews", response.TriggeredBy)
	assert.Equal(t, 1, response.FailedReviewCount)
}

func TestAgentHookFindsReviewsAfterBranchRename(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	server, db, _ := newTestServer(t)
	ctx := t.Context()
	repo := testutil.NewGitRepo(t)
	repo.CommitFile(".roborev.toml", "review_guidelines = \"Check error handling.\"\n", "guidelines")
	repo.CheckoutNewBranch("agent-tmp-1")
	first := repo.CommitFile("parser.go", "package parser\n", "add parser")
	second := repo.CommitFile("lexer.go", "package parser\n", "add lexer")
	storedRepo, err := db.GetOrCreateRepo(repo.Path())
	require.NoError(t, err)

	failedCommit, err := db.GetOrCreateCommit(storedRepo.ID, first, "Test Author", "add parser", time.Now())
	require.NoError(t, err)
	failedJob, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: storedRepo.ID, CommitID: failedCommit.ID, GitRef: first, Branch: "agent-tmp-1", Agent: "test",
	})
	require.NoError(t, err)
	jobtest.SetJobStatus(t, db, failedJob.ID, storage.JobStatusRunning)
	require.NoError(t, testutil.CompleteReviewFixture(db, failedJob.ID, "test", "review", "- High — unhandled error"))

	activeCommit, err := db.GetOrCreateCommit(storedRepo.ID, second, "Test Author", "add lexer", time.Now())
	require.NoError(t, err)
	activeJob, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID: storedRepo.ID, CommitID: activeCommit.ID, GitRef: second, Branch: "agent-tmp-1", Agent: "test",
	})
	require.NoError(t, err)

	// Rename the branch after reviews were recorded under the temporary name.
	repo.Run("branch", "-m", "agent-tmp-1", "feature/parser")

	active, ok := (daemonAgentHookSource{db: db}).ListJobsForCommits(
		ctx, storedRepo.RootPath, "feature/parser", []string{second}, nil,
	)
	require.True(t, ok)
	require.Len(t, active, 1)
	assert.Equal(t, activeJob.ID, active[0].ID)

	body, err := json.Marshal(agenthook.Snapshot{Sessions: map[string]agenthook.SessionState{
		"session-1": {OwnedCommits: map[string]bool{first: true, second: true}, LastSeenAt: time.Now().UTC()},
	}})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(agenthook.StatePath()), 0o700))
	require.NoError(t, os.WriteFile(agenthook.StatePath(), body, 0o600))
	server.agentHookState, err = agenthook.LoadState(daemonAgentHookSource{db: db, errorLog: server.errorLog})
	require.NoError(t, err)

	reqBody, err := json.Marshal(agenthook.Request{
		Event:                 agenthook.Input{SessionID: "session-1", CWD: repo.Path(), HookEventName: "Stop"},
		Threshold:             100,
		FailedReviewThreshold: 1,
		Instruction:           "Resolve failed reviews.",
	})
	require.NoError(t, err)
	got := serveHuma(t, server, http.MethodPost, "/api/agent-hook/event", reqBody)
	require.Equal(t, http.StatusOK, got.Code, got.Body.String())
	var response agenthook.Response
	require.NoError(t, json.Unmarshal(got.Body.Bytes(), &response))
	assert.True(t, response.Triggered)
	assert.Equal(t, "failed_reviews", response.TriggeredBy)
	assert.Equal(t, 1, response.FailedReviewCount)
	assert.Contains(t, response.Reason, fmt.Sprintf("Review job IDs: %d.", failedJob.ID))
}
