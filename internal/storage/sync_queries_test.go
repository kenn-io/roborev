package storage

import (
	"database/sql"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetKnownJobUUIDs(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)

	t.Run("returns empty when no jobs exist", func(t *testing.T) {
		uuids, err := h.db.GetKnownJobUUIDs()
		require.NoError(t, err, "GetKnownJobUUIDs failed: %v")

		assert.Empty(t, uuids)
	})

	t.Run("returns UUIDs of jobs with UUIDs", func(t *testing.T) {
		job1 := h.createPendingJob("abc123")
		job2 := h.createPendingJob("def456")

		uuids, err := h.db.GetKnownJobUUIDs()
		require.NoError(t, err, "GetKnownJobUUIDs failed: %v")

		assert.Equal(t, map[uuid.UUID]struct{}{*job1.UUID: {}, *job2.UUID: {}}, uuids)
	})
}

func TestParseSQLiteTime(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		input    string
		wantYear int
		wantZero bool
	}{
		{
			name:     "RFC3339 with Z",
			input:    "2024-06-15T10:30:00Z",
			wantYear: 2024,
		},
		{
			name:     "RFC3339 with offset",
			input:    "2024-06-15T10:30:00-05:00",
			wantYear: 2024,
		},
		{
			name:     "RFC3339 with positive offset",
			input:    "2024-06-15T10:30:00+02:00",
			wantYear: 2024,
		},
		{
			name:     "SQLite datetime format",
			input:    "2024-06-15 10:30:00",
			wantYear: 2024,
		},
		{
			name:     "empty string",
			input:    "",
			wantZero: true,
		},
		{
			name:     "invalid format",
			input:    "not-a-date",
			wantZero: true,
		},
		{
			name:     "partial date",
			input:    "2024-06-15",
			wantZero: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseSQLiteTime(tt.input)
			if tt.wantZero {
				assert.True(t, got.IsZero())
				return
			}
			assert.False(t, got.IsZero())
			assert.Equal(t, tt.wantYear, got.Year())
		})
	}
}

// syncTimestampTestCallbacks parameterizes the shared timestamp comparison
// test runner for job sync. Reviews use explicit pending-edit markers.
type syncTimestampTestCallbacks struct {
	// entityName is used in assertion messages (e.g. "job", "review").
	entityName string

	// setup prepares the entity under test and returns (helper, entityID).
	// It is called once per top-level test; subtests share the returned state.
	setup func(t *testing.T) (*syncTestHelper, int64)

	// setupForTZ is like setup but called inside the non-UTC timezone subtest
	// (after TZ has been changed). It returns a fresh helper and entity ID.
	setupForTZ func(t *testing.T) (*syncTestHelper, int64)

	// getToSync returns IDs of entities that need syncing.
	getToSync func(h *syncTestHelper) ([]int64, error)

	// markSynced marks the entity as synced.
	markSynced func(h *syncTestHelper, id int64) error

	// setTimestamps sets synced_at and updated_at on the entity.
	setTimestamps func(h *syncTestHelper, id int64, syncedAt sql.NullString, updatedAt string)

	// createExtra creates an additional entity for mixed-format tests.
	// Returns the helper (may be the same) and the new entity ID.
	createExtra func(h *syncTestHelper, suffix string) (*syncTestHelper, int64)
}

// testSyncTimestampComparison is a generic test runner that validates the
// timestamp comparison logic used by job sync.
func testSyncTimestampComparison(t *testing.T, cb syncTimestampTestCallbacks) {
	t.Helper()

	h, entityID := cb.setup(t)

	t.Run(cb.entityName+" with null synced_at is returned", func(t *testing.T) {
		ids, err := cb.getToSync(h)
		require.NoError(t, err)

		assert.True(t, containsID(ids, entityID))
	})

	t.Run(cb.entityName+" after marking synced is not returned", func(t *testing.T) {
		err := cb.markSynced(h, entityID)
		require.NoError(t, err)

		ids, err := cb.getToSync(h)
		require.NoError(t, err)

		assert.False(t, containsID(ids, entityID))
	})

	t.Run(cb.entityName+" with updated_at after synced_at is returned", func(t *testing.T) {
		pastTime := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
		futureTime := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
		cb.setTimestamps(h, entityID, sql.NullString{String: pastTime, Valid: true}, futureTime)

		ids, err := cb.getToSync(h)
		require.NoError(t, err)

		assert.True(t, containsID(ids, entityID),
			"Expected %s with updated_at > synced_at to be returned for sync", cb.entityName)
	})

	t.Run("mixed format timestamps compare correctly", func(t *testing.T) {
		_, extraID := cb.createExtra(h, "mixed-format")

		cb.setTimestamps(h, extraID,
			sql.NullString{String: "2024-06-15 10:30:00", Valid: true},
			"2024-06-15T14:30:00+02:00")

		ids, err := cb.getToSync(h)
		require.NoError(t, err)

		assert.True(t, containsID(ids, extraID),
			"Expected %s with mixed format timestamps (updated_at > synced_at) to be returned", cb.entityName)

		cb.setTimestamps(h, extraID,
			sql.NullString{String: "2024-06-15 20:00:00", Valid: true},
			"2024-06-15T10:30:00Z")

		ids, err = cb.getToSync(h)
		require.NoError(t, err)

		assert.False(t, containsID(ids, extraID),
			"Expected %s with synced_at > updated_at to NOT be returned", cb.entityName)
	})

	t.Run("mixed format timestamps work correctly in non-UTC timezone", func(t *testing.T) {
		t.Setenv("TZ", "America/New_York")

		hTZ, tzEntityID := cb.setupForTZ(t)

		cb.setTimestamps(hTZ, tzEntityID,
			sql.NullString{String: "2024-06-15 10:30:00", Valid: true},
			"2024-06-15T12:30:00Z")

		ids, err := cb.getToSync(hTZ)
		require.NoError(t, err)

		assert.True(t, containsID(ids, tzEntityID),
			"Expected %s with updated_at > synced_at to be returned regardless of local timezone", cb.entityName)

		cb.setTimestamps(hTZ, tzEntityID,
			sql.NullString{String: "2024-06-15 14:00:00", Valid: true},
			"2024-06-15T12:30:00Z")

		ids, err = cb.getToSync(hTZ)
		require.NoError(t, err)

		assert.False(t, containsID(ids, tzEntityID),
			"Expected %s with synced_at > updated_at to NOT be returned regardless of local timezone", cb.entityName)
	})
}

// containsID reports whether ids contains the given id.
func containsID(ids []int64, id int64) bool {
	return slices.Contains(ids, id)
}

// jobSyncIDs extracts job IDs from GetJobsToSync results.
func jobSyncIDs(h *syncTestHelper) ([]int64, error) {
	jobs, err := h.db.GetJobsToSync(h.machineID, 10)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
	}
	return ids, nil
}

func TestGetJobsToSyncExcludesScheduledAnalysis(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	scheduled, err := h.db.EnqueueJob(EnqueueOpts{RepoID: h.repo.ID, GitRef: "refactor", Agent: "test", Prompt: "analysis", Source: JobSourceScheduled, AnalysisType: "refactor", AnalysisFiles: []string{"main.go"}, AnalysisCommitSHA: "abc123"})
	require.NoError(t, err)
	claimed, err := h.db.ClaimJob("worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, scheduled.ID, claimed.ID)
	require.NoError(t, h.db.CompleteJob(scheduled.ID, "test", "analysis output"))
	ordinary := h.createCompletedJob("def456")
	ids, err := jobSyncIDs(h)
	require.NoError(t, err)
	assert.Contains(t, ids, ordinary.ID)
	assert.NotContains(t, ids, scheduled.ID)
}

func TestGetJobsToSync_TimestampComparison(t *testing.T) { //nolint:paralleltest // t.Setenv of TZ in a subtest via testSyncTimestampComparison
	testSyncTimestampComparison(t, syncTimestampTestCallbacks{
		entityName: "job",

		setup: func(t *testing.T) (*syncTestHelper, int64) {
			h := newSyncTestHelper(t)
			job := h.createCompletedJob("sync-test-sha")
			return h, job.ID
		},

		setupForTZ: func(t *testing.T) (*syncTestHelper, int64) {
			h := newSyncTestHelper(t)
			job := h.createCompletedJob("tz-test-sha")
			return h, job.ID
		},

		getToSync: jobSyncIDs,

		markSynced: func(h *syncTestHelper, id int64) error {
			return h.db.MarkJobSynced(id)
		},

		setTimestamps: func(h *syncTestHelper, id int64, syncedAt sql.NullString, updatedAt string) {
			h.setJobTimestamps(id, syncedAt, updatedAt)
		},

		createExtra: func(h *syncTestHelper, suffix string) (*syncTestHelper, int64) {
			job := h.createCompletedJob(suffix + "-sha")
			return h, job.ID
		},
	})
}

func TestGetReviewsToSync_PendingLocalEdits(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	job := h.createCompletedJob("review-sync-marker")
	require.NoError(t, h.db.MarkJobSynced(job.ID))
	pending, err := h.db.GetReviewsToSync(h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.False(t, pending[0].MetadataOnly)
	require.NoError(t, h.db.MarkReviewsSynced(pending))
	pending, err = h.db.GetReviewsToSync(h.machineID, 10)
	require.NoError(t, err)
	assert.Empty(t, pending)
	// A future server timestamp is not a local edit. The explicit local
	// closure below must still queue an upload even if the clock is behind.
	_, err = h.db.ExecContext(t.Context(), `UPDATE reviews SET updated_at = ? WHERE job_id = ?`, preciseTimestampAt(time.Now().Add(time.Hour)), job.ID)
	require.NoError(t, err)
	pending, err = h.db.GetReviewsToSync(h.machineID, 10)
	require.NoError(t, err)
	assert.Empty(t, pending)
	require.NoError(t, h.db.MarkReviewClosedByJobID(job.ID, true))
	pending, err = h.db.GetReviewsToSync(h.machineID, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.True(t, pending[0].Closed)
	assert.False(t, pending[0].MetadataOnly)
}

func TestSessionID_SyncRoundTrip(t *testing.T) {
	t.Parallel()
	src := newSyncTestHelper(t)

	job := src.createCompletedJob("session-sync-sha")
	_, err := src.db.ExecContext(t.Context(),
		`UPDATE review_jobs SET session_id = ?, session_cli = ? WHERE id = ?`,
		"agent-session-abc", "gemini", job.ID)
	require.NoError(t, err, "set session metadata: %v")

	exported, err := src.db.GetJobsToSync(src.machineID, 10)
	require.NoError(t, err, "GetJobsToSync: %v")

	var syncJob *SyncableJob
	for i := range exported {
		if exported[i].ID == job.ID {
			syncJob = &exported[i]
			break
		}
	}
	assert.NotNil(t, syncJob)
	assert.Equal(t, "agent-session-abc", syncJob.SessionID)
	assert.Equal(t, "gemini", syncJob.SessionCLI)

	dst := newSyncTestHelper(t)
	pulled := PulledJob{
		UUID:            syncJob.UUID,
		RepoIdentity:    syncJob.RepoIdentity,
		CommitSHA:       syncJob.CommitSHA,
		CommitAuthor:    syncJob.CommitAuthor,
		CommitSubject:   syncJob.CommitSubject,
		CommitTimestamp: syncJob.CommitTimestamp,
		GitRef:          syncJob.GitRef,
		SessionID:       syncJob.SessionID,
		SessionCLI:      syncJob.SessionCLI,
		Agent:           syncJob.Agent,
		Model:           syncJob.Model,
		Reasoning:       syncJob.Reasoning,
		JobType:         syncJob.JobType,
		ReviewType:      syncJob.ReviewType,
		PatchID:         syncJob.PatchID,
		Status:          syncJob.Status,
		Agentic:         syncJob.Agentic,
		EnqueuedAt:      syncJob.EnqueuedAt,
		StartedAt:       syncJob.StartedAt,
		FinishedAt:      syncJob.FinishedAt,
		Prompt:          syncJob.Prompt,
		DiffContent:     syncJob.DiffContent,
		Error:           syncJob.Error,
		SourceMachineID: syncJob.SourceMachineID,
		UpdatedAt:       syncJob.UpdatedAt,
	}
	if err := dst.db.UpsertPulledJob(pulled, dst.repo.ID, nil); err != nil {
		require.NoError(t, err, "UpsertPulledJob: %v")
	}

	var gotSessionID, gotSessionCLI sql.NullString
	err = dst.db.QueryRowContext(t.Context(),
		`SELECT session_id, session_cli FROM review_jobs WHERE uuid = ?`,
		syncJob.UUID).Scan(&gotSessionID, &gotSessionCLI)
	require.NoError(t, err, "query imported session metadata: %v")

	assert.Equal(t, "agent-session-abc", gotSessionID.String)
	assert.Equal(t, "gemini", gotSessionCLI.String)

	pulled.SessionID = "replacement-session"
	pulled.SessionCLI = "agy"
	pulled.UpdatedAt = pulled.UpdatedAt.Add(time.Second)
	require.NoError(t, dst.db.UpsertPulledJob(pulled, dst.repo.ID, nil),
		"replace imported session metadata: %v")
	err = dst.db.QueryRowContext(t.Context(),
		`SELECT session_id, session_cli FROM review_jobs WHERE uuid = ?`,
		syncJob.UUID).Scan(&gotSessionID, &gotSessionCLI)
	require.NoError(t, err, "query replaced session metadata: %v")
	assert.Equal(t, "replacement-session", gotSessionID.String)
	assert.Equal(t, "agy", gotSessionCLI.String)
}

// TestAgentInvoked_SyncRoundTrip verifies the agent_invoked marker survives a
// full push/pull cycle: GetJobsToSync must export it (push side) and
// UpsertPulledJob must import it (pull side). The marker carries the "an agent
// ran" cost-eligibility signal across machines, since command_line is not synced.
func TestAgentInvoked_SyncRoundTrip(t *testing.T) {
	t.Parallel()
	src := newSyncTestHelper(t)

	job := src.createCompletedJob("agent-invoked-sync-sha")
	setJobAgentInvoked(t, src.db, job.ID)

	exported, err := src.db.GetJobsToSync(src.machineID, 10)
	require.NoError(t, err, "GetJobsToSync: %v")

	var syncJob *SyncableJob
	for i := range exported {
		if exported[i].ID == job.ID {
			syncJob = &exported[i]
			break
		}
	}
	require.NotNil(t, syncJob)
	assert.True(t, syncJob.AgentInvoked, "push side exports the agent_invoked marker")

	dst := newSyncTestHelper(t)
	pulled := PulledJob{
		UUID:            syncJob.UUID,
		RepoIdentity:    syncJob.RepoIdentity,
		CommitSHA:       syncJob.CommitSHA,
		CommitAuthor:    syncJob.CommitAuthor,
		CommitSubject:   syncJob.CommitSubject,
		CommitTimestamp: syncJob.CommitTimestamp,
		GitRef:          syncJob.GitRef,
		SessionID:       syncJob.SessionID,
		Agent:           syncJob.Agent,
		Model:           syncJob.Model,
		Reasoning:       syncJob.Reasoning,
		JobType:         syncJob.JobType,
		ReviewType:      syncJob.ReviewType,
		PatchID:         syncJob.PatchID,
		Status:          syncJob.Status,
		Agentic:         syncJob.Agentic,
		AgentInvoked:    syncJob.AgentInvoked,
		EnqueuedAt:      syncJob.EnqueuedAt,
		StartedAt:       syncJob.StartedAt,
		FinishedAt:      syncJob.FinishedAt,
		Prompt:          syncJob.Prompt,
		DiffContent:     syncJob.DiffContent,
		Error:           syncJob.Error,
		SourceMachineID: syncJob.SourceMachineID,
		UpdatedAt:       syncJob.UpdatedAt,
	}
	require.NoError(t, dst.db.UpsertPulledJob(pulled, dst.repo.ID, nil),
		"UpsertPulledJob: %v")

	var gotInvoked int
	require.NoError(t, dst.db.QueryRowContext(t.Context(),
		`SELECT agent_invoked FROM review_jobs WHERE uuid = ?`, syncJob.UUID).Scan(&gotInvoked),
		"query imported agent_invoked: %v")
	assert.Equal(t, 1, gotInvoked, "pull side imports the agent_invoked marker")
}

// TestUpsertPulledJob_SessionTerminalOverwrite verifies the SQLite pull path
// treats session_id like token_usage and agent_invoked: a terminal row
// overwrites it (including to empty), so a rerun whose terminal attempt captured
// no session cannot retain the prior attempt's session id and reattach stale
// cost to it. A non-terminal row still preserves an existing session.
func TestUpsertPulledJob_SessionTerminalOverwrite(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	dst := newSyncTestHelper(t)

	t1 := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)

	pull := func(label, sessionID, status string, updatedAt time.Time) {
		jobUUID := testUUID(label)
		started := updatedAt.Add(-time.Minute)
		var finished *time.Time
		if status != "running" && status != "queued" {
			finished = &updatedAt
		}
		pj := PulledJob{
			UUID:            jobUUID,
			GitRef:          "ref-" + label,
			SessionID:       sessionID,
			Agent:           "test",
			JobType:         "review",
			Status:          status,
			EnqueuedAt:      t1,
			StartedAt:       &started,
			FinishedAt:      finished,
			SourceMachineID: testUUID("remote-machine"),
			UpdatedAt:       updatedAt,
		}
		require.NoError(t, dst.db.UpsertPulledJob(pj, dst.repo.ID, nil),
			"UpsertPulledJob(%s, status=%s)", label, status)
	}

	sessionOf := func(label string) string {
		var s sql.NullString
		require.NoError(t, dst.db.QueryRowContext(t.Context(),
			`SELECT session_id FROM review_jobs WHERE uuid = ?`, testUUID(label)).Scan(&s))
		return s.String
	}

	// A terminal rerun overwrites the synced session, even when empty.
	pull("term-uuid", "session-1", "done", t1)
	require.Equal(t, "session-1", sessionOf("term-uuid"), "first sync stores the session")
	pull("term-uuid", "", "done", t2)
	assert.Empty(sessionOf("term-uuid"),
		"terminal rerun with no session clears the stale session id")

	// A non-terminal update preserves an existing session.
	pull("run-uuid", "keep-me", "done", t1)
	pull("run-uuid", "", "running", t2)
	assert.Equal("keep-me", sessionOf("run-uuid"),
		"non-terminal update preserves the existing session id")
}

// TestUpsertPulledJob_SkippedRerunOverwritesStaleMarkers verifies that a
// skipped row — a synced, rerun-eligible terminal state — overwrites the
// per-attempt markers (session_id, token_usage, agent_invoked) instead of
// merging them. A rerun that ends in skip after a priced attempt must not
// retain the prior attempt's cost, session, or agent-ran markers.
func TestUpsertPulledJob_SkippedRerunOverwritesStaleMarkers(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	dst := newSyncTestHelper(t)

	t1 := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	started := t1.Add(-time.Minute)
	jobUUID := testUUID("skip-rerun")

	// Attempt 1: a priced agent run synced as done.
	require.NoError(t, dst.db.UpsertPulledJob(PulledJob{
		UUID:            jobUUID,
		GitRef:          "ref",
		SessionID:       "session-1",
		Agent:           "test",
		JobType:         "review",
		Status:          "done",
		AgentInvoked:    true,
		TokenUsage:      `{"cost_usd":5.0,"has_cost":true}`,
		EnqueuedAt:      t1,
		StartedAt:       &started,
		FinishedAt:      &t1,
		SourceMachineID: testUUID("remote-machine"),
		UpdatedAt:       t1,
	}, dst.repo.ID, nil), "UpsertPulledJob (done)")

	// Attempt 2: a rerun that ends in skip, with the markers cleared at source.
	require.NoError(t, dst.db.UpsertPulledJob(PulledJob{
		UUID:            jobUUID,
		GitRef:          "ref",
		SessionID:       "",
		Agent:           "test",
		JobType:         "review",
		Status:          "skipped",
		AgentInvoked:    false,
		TokenUsage:      "",
		EnqueuedAt:      t1,
		FinishedAt:      &t2,
		SourceMachineID: testUUID("remote-machine"),
		UpdatedAt:       t2,
	}, dst.repo.ID, nil), "UpsertPulledJob (skipped)")

	var session, tokenUsage sql.NullString
	var invoked int
	require.NoError(t, dst.db.QueryRowContext(t.Context(),
		`SELECT session_id, token_usage, agent_invoked FROM review_jobs WHERE uuid = ?`,
		jobUUID).Scan(&session, &tokenUsage, &invoked))

	assert.Empty(session.String, "skipped rerun clears the stale session id")
	assert.Empty(tokenUsage.String, "skipped rerun clears the stale token usage")
	assert.Equal(0, invoked, "skipped rerun clears the stale agent_invoked marker")
}

// TestReenqueueClearsSyncedAtForSameSecondRerun reproduces the priced-to-unpriced
// rerun race: an attempt synced as priced, then rerun and completed unpriced
// within the same RFC3339 second, must still be pushed so PostgreSQL drops the
// stale cost. The second-precise updated_at vs synced_at comparison compares
// equal in that window; ReenqueueJob clears synced_at so the row re-selects
// regardless of timestamp granularity.
func TestReenqueueClearsSyncedAtForSameSecondRerun(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	h := newSyncTestHelper(t)

	pending := func() []int64 {
		jobs, err := h.db.GetJobsToSync(h.machineID, 100)
		require.NoError(t, err)
		ids := make([]int64, len(jobs))
		for i, j := range jobs {
			ids[i] = j.ID
		}
		return ids
	}

	job := h.createCompletedJob("same-second-rerun-sha")
	// Attempt 1 ran an agent and recorded cost.
	seedCost(t, h.db, job.ID, `{"cost_usd":5.0,"has_cost":true}`)

	// It was synced. Pin updated_at and synced_at to the same RFC3339 second —
	// the worst case for the second-precise sync comparison.
	const sameSecond = "2024-01-01T00:00:00Z"
	_, err := h.db.ExecContext(t.Context(),
		`UPDATE review_jobs SET updated_at = ?, synced_at = ? WHERE id = ?`,
		sameSecond, sameSecond, job.ID)
	require.NoError(t, err)
	assert.NotContains(pending(), job.ID,
		"a fully-synced row (updated_at == synced_at) is not pending")

	// Rerun clears the prior attempt's cost metadata, and with it synced_at.
	require.NoError(t, h.db.ReenqueueJob(job.ID, ReenqueueOpts{}))
	assert.False(getJobAgentInvoked(t, h.db, job.ID), "rerun clears the agent-ran marker")

	// Attempt 2 completes unpriced, in the same second as the prior sync mark.
	claimed, err := h.db.ClaimJob("worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.NoError(t, completeReviewFixture(h.db, job.ID, "test", "prompt", "output"))
	_, err = h.db.ExecContext(t.Context(), `UPDATE review_jobs SET updated_at = ? WHERE id = ?`, sameSecond, job.ID)
	require.NoError(t, err)

	assert.Contains(pending(), job.ID,
		"cleared cost state must re-sync even when updated_at == prior synced_at")
}

// TestResetPathsClearSyncedAt guards the invariant for every attempt reset that
// clears cost metadata: clearing token_usage/agent_invoked must also clear
// synced_at, or a same-second rerun can leave stale spend in PostgreSQL (see
// TestReenqueueClearsSyncedAtForSameSecondRerun for the end-to-end behavior).
func TestResetPathsClearSyncedAt(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(t *testing.T, db *DB) int64
		reset func(t *testing.T, db *DB, jobID int64)
	}{
		{
			name: "reenqueue",
			setup: func(t *testing.T, db *DB) int64 {
				_, _, job := createJobChain(t, db, "/tmp/reset-reenqueue", "sha")
				setJobStatus(t, db, job.ID, JobStatusDone)
				return job.ID
			},
			reset: func(t *testing.T, db *DB, jobID int64) {
				require.NoError(t, db.ReenqueueJob(jobID, ReenqueueOpts{}))
			},
		},
		{
			name: "retry-scoped",
			setup: func(t *testing.T, db *DB) int64 {
				_, _, job := createJobChain(t, db, "/tmp/reset-retry-scoped", "sha")
				claimJob(t, db, "worker-1")
				return job.ID
			},
			reset: func(t *testing.T, db *DB, jobID int64) {
				ok, err := db.RetryJob(jobID, "worker-1", 3, 0)
				require.NoError(t, err)
				require.True(t, ok)
			},
		},
		{
			// RetryJob has a separate unscoped SQL branch (empty workerID) that
			// must clear synced_at too.
			name: "retry-unscoped",
			setup: func(t *testing.T, db *DB) int64 {
				_, _, job := createJobChain(t, db, "/tmp/reset-retry-unscoped", "sha")
				claimJob(t, db, "worker-1")
				return job.ID
			},
			reset: func(t *testing.T, db *DB, jobID int64) {
				ok, err := db.RetryJob(jobID, "", 3, 0)
				require.NoError(t, err)
				require.True(t, ok)
			},
		},
		{
			name: "failover",
			setup: func(t *testing.T, db *DB) int64 {
				_, _, job := createJobChain(t, db, "/tmp/reset-failover", "sha")
				claimJob(t, db, "worker-1")
				return job.ID
			},
			reset: func(t *testing.T, db *DB, jobID int64) {
				ok, err := db.FailoverJob(jobID, "worker-1", "backup", "")
				require.NoError(t, err)
				require.True(t, ok)
			},
		},
		{
			name: "promote-classify",
			setup: func(t *testing.T, db *DB) int64 {
				return seedRunningClassify(t, db, "/tmp/reset-promote", "sha", "w1")
			},
			reset: func(t *testing.T, db *DB, jobID int64) {
				require.NoError(t, db.PromoteClassifyToDesignReview(jobID, "w1", "claude-code", ""))
			},
		},
		{
			name: "reset-stale",
			setup: func(t *testing.T, db *DB) int64 {
				_, _, job := createJobChain(t, db, "/tmp/reset-stale", "sha")
				claimJob(t, db, "worker-1")
				return job.ID
			},
			reset: func(t *testing.T, db *DB, jobID int64) {
				require.NoError(t, db.ResetStaleJobs())
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := openTestDB(t)
			defer db.Close()

			jobID := tc.setup(t, db)
			_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET synced_at = ? WHERE id = ?`,
				"2024-01-01T00:00:00Z", jobID)
			require.NoError(t, err)

			tc.reset(t, db, jobID)

			var syncedAt sql.NullString
			require.NoError(t, db.QueryRowContext(t.Context(),
				`SELECT synced_at FROM review_jobs WHERE id = ?`, jobID).Scan(&syncedAt))
			assert.False(t, syncedAt.Valid,
				"%s must clear synced_at when it clears cost metadata", tc.name)
		})
	}
}

func TestGetCommentsToSync_LegacyCommentsExcluded(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	job := h.createCompletedJob("legacy-resp-sha")

	commit, err := h.db.GetCommitBySHA("legacy-resp-sha")
	require.NoError(t, err, "GetCommitBySHA failed: %v")

	err = h.db.MarkJobSynced(job.ID)
	require.NoError(t, err, "MarkJobSynced failed: %v")

	jobResp, err := h.db.AddCommentToJobWithSource(
		job.ID,
		"human",
		"This is a job response",
		ResponseSourceRemoteBrowser,
	)
	require.NoError(t, err, "AddCommentToJob failed: %v")

	result, err := h.db.ExecContext(t.Context(), `
		INSERT INTO responses (commit_id, responder, response, uuid, source_machine_id, created_at)
		VALUES (?, 'human', 'This is a legacy response', ?, ?, datetime('now'))
	`, commit.ID, testUUID("legacy-response"), h.machineID)
	require.NoError(t, err, "Failed to insert legacy response: %v")

	legacyRespID, _ := result.LastInsertId()

	responses, err := h.db.GetCommentsToSync(h.machineID, 100)
	require.NoError(t, err, "GetCommentsToSync failed: %v")

	foundJobResp := false
	foundLegacyResp := false
	for _, r := range responses {
		if r.ID == jobResp.ID {
			foundJobResp = true
			assert.Equal(t, ResponseSourceRemoteBrowser, r.Source)
		}
		if r.ID == legacyRespID {
			foundLegacyResp = true
		}
	}

	assert.True(t, foundJobResp)
	assert.False(t, foundLegacyResp, "Expected legacy response (job_id IS NULL) to be EXCLUDED from sync")
}

func TestUploadableCommentsPageByResponseIDAcrossJobs(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)

	lowJob := h.createCompletedJob("low-job-comment-order")
	highJob := h.createCompletedJob("high-job-comment-order")
	require.NoError(t, h.db.MarkJobSynced(lowJob.ID))
	require.NoError(t, h.db.MarkJobSynced(highJob.ID))

	first, err := h.db.AddCommentToJob(highJob.ID, "user", "first response ID")
	require.NoError(t, err)
	second, err := h.db.AddCommentToJob(lowJob.ID, "user", "second response ID")
	require.NoError(t, err)
	assert.Greater(t, highJob.ID, lowJob.ID)
	assert.Less(t, first.ID, second.ID)

	page, err := h.db.uploadableComments(h.machineID, 0, 10)
	require.NoError(t, err)
	require.Len(t, page, 2)
	assert.Equal(t, []int64{first.ID, second.ID}, []int64{page[0].ID, page[1].ID})

	page, err = h.db.uploadableComments(h.machineID, first.ID, 10)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, second.ID, page[0].ID)
}

func TestGetJobsToSync_IncludesSkipped(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	defer db.Close()

	repoID := createRepo(t, db, "/tmp/repo-sync-skipped").ID
	commitID := createCommit(t, db, repoID, "deadf00d").ID
	jobUUID := testUUID("sync-skipped-job")
	machineID := testUUID("sync-skipped-machine")
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO review_jobs
		  (repo_id, commit_id, git_ref, status, review_type, uuid, source_machine_id, updated_at)
		VALUES (?, ?, 'deadf00d', 'skipped', 'design', ?, ?, datetime('now'))
	`, repoID, commitID, jobUUID, machineID)
	require.NoError(t, err)

	jobs, err := db.GetJobsToSync(machineID, 100)
	require.NoError(t, err)
	found := false
	for _, j := range jobs {
		if j.UUID == jobUUID {
			found = true
			assert.Equal(t, "skipped", j.Status)
		}
	}
	assert.True(t, found, "expected skipped job to be syncable")
}

func TestReviewSyncAfterJobAcknowledgment(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newSyncTestHelper(t)
		assert := assert.New(t)
		job := h.createCompletedJob("review-acknowledgment")
		jobs, err := h.db.GetJobsToSync(h.machineID, 10)
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		require.NoError(t, h.db.MarkJobsSynced([]JobSyncMark{NewJobSyncMark(jobs[0])}))
		var mirror sql.NullString
		require.NoError(t, h.db.QueryRowContext(t.Context(), `SELECT job_synced_at FROM reviews WHERE job_id = ?`, job.ID).Scan(&mirror))
		assert.False(mirror.Valid, "first pushes must leave unsynced reviews untouched")

		// Start with a synced review so a later parent acknowledgment must
		// republish only its metadata.
		_, err = h.db.ExecContext(t.Context(), `UPDATE reviews SET synced_at = ? WHERE job_id = ?`, preciseTimestampAt(time.Now()), job.ID)
		require.NoError(t, err)
		time.Sleep(time.Millisecond)
		require.NoError(t, h.db.MarkJobsSynced([]JobSyncMark{NewJobSyncMark(jobs[0])}))
		reviews, err := h.db.GetReviewsToSync(h.machineID, 10)
		require.NoError(t, err)
		require.Len(t, reviews, 1)
		assert.Equal(job.ID, reviews[0].JobID)
		assert.True(reviews[0].MetadataOnly)
	})
}

func TestSyncQueriesSeekPastCursor(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	for _, tc := range []struct {
		name, query, alias, index, bounds string
		args                              []any
	}{
		{"jobs", jobsToSyncQuery, "j", "idx_review_jobs_sync_pending", "id>?", []any{h.machineID, 25, 25}},
		{"reviews", reviewsToSyncQuery, "r", "idx_reviews_sync_pending", "job_id>? AND job_id<?", []any{h.machineID, h.machineID, 25, 50, h.machineID, h.machineID, 25}},
		{"comments", uploadableCommentsQuery, "r", "idx_responses_sync", "rowid>?", []any{h.machineID, 25, maxJobSyncRefusals, 25}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := h.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
			require.NoError(t, err)
			defer rows.Close()
			var details []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
				details = append(details, detail)
			}
			require.NoError(t, rows.Err())
			plan := strings.Join(details, "\n")
			assert.Contains(t, plan, "SEARCH "+tc.alias+" ")
			assert.Contains(t, plan, "USING INDEX "+tc.index)
			assert.Contains(t, plan, tc.bounds)
			assert.NotContains(t, plan, "SCAN j")
			assert.NotContains(t, plan, "SCAN r")
			assert.NotContains(t, plan, "TEMP B-TREE FOR ORDER BY")
		})
	}
}

func TestSyncQueriesPageHistory(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	checks := assert.New(t)
	jobs := createSyncHistory(t, h.db, h.repo.ID, 60)
	var want []int64
	for _, job := range jobs {
		want = append(want, job.ID)
	}

	// Leave jobs unmarked while paging so only the cursor skips earlier rows.
	var jobCursor int64
	var seenJobs []int64
	var marks []JobSyncMark
	for range 3 {
		batch, err := h.db.jobsToSync(h.machineID, jobCursor, 25)
		require.NoError(t, err)
		require.NotEmpty(t, batch)
		checks.Greater(batch[0].ID, jobCursor)
		for _, job := range batch {
			seenJobs = append(seenJobs, job.ID)
			marks = append(marks, NewJobSyncMark(job))
		}
		jobCursor = batch[len(batch)-1].ID
	}
	checks.Equal(want, seenJobs)
	pendingJobs, err := h.db.jobsToSync(h.machineID, jobCursor, 25)
	require.NoError(t, err)
	checks.Empty(pendingJobs)

	// Reviews become eligible after their jobs upload. Leave them unmarked too.
	require.NoError(t, h.db.MarkJobsSynced(marks))
	var reviewJobCursor int64
	var seenReviewJobs []int64
	for range 3 {
		reviews, err := h.db.reviewsToSync(h.machineID, reviewJobCursor, math.MaxInt64, 25)
		require.NoError(t, err)
		require.NotEmpty(t, reviews)
		checks.Greater(reviews[0].JobID, reviewJobCursor)
		for _, review := range reviews {
			seenReviewJobs = append(seenReviewJobs, review.JobID)
		}
		reviewJobCursor = reviews[len(reviews)-1].JobID
	}
	checks.Equal(want, seenReviewJobs)
	pendingReviews, err := h.db.reviewsToSync(h.machineID, reviewJobCursor, math.MaxInt64, 25)
	require.NoError(t, err)
	checks.Empty(pendingReviews)

	t.Run("review bounds and short-page cursor jumps", func(t *testing.T) {
		h := newSyncTestHelper(t)
		assert := assert.New(t)
		jobs := createSyncJobs(t, h.db, h.repo.ID, 6)
		for _, i := range []int{0, 3, 5} {
			failed, err := h.db.FailJob(jobs[i].ID, "worker", "test failure")
			require.NoError(t, err)
			require.True(t, failed)
		}
		// Review IDs run opposite to job IDs.
		for _, i := range []int{4, 2, 1} {
			require.NoError(t, completeReviewFixture(h.db, jobs[i].ID, "test", "prompt", "output"))
		}
		for _, job := range jobs {
			require.NoError(t, h.db.MarkJobSynced(job.ID))
		}

		cur := pushCursor{}
		reviews, err := h.db.reviewsToSync(h.machineID, cur.reviewJob, jobs[0].ID, syncBatchSize)
		require.NoError(t, err)
		assert.Empty(reviews)
		cur.advanceReviews(reviews, jobs[0].ID)
		assert.Equal(jobs[0].ID, cur.reviewJob, "empty pages must skip the examined range")

		reviews, err = h.db.reviewsToSync(h.machineID, cur.reviewJob, jobs[3].ID, syncBatchSize)
		require.NoError(t, err)
		require.Len(t, reviews, 2)
		assert.Equal(jobs[1].ID, reviews[0].JobID)
		assert.Equal(jobs[2].ID, reviews[1].JobID)
		cur.advanceReviews(reviews, jobs[3].ID)
		assert.Equal(jobs[3].ID, cur.reviewJob, "short pages must skip trailing reviewless jobs")

		reviews, err = h.db.reviewsToSync(h.machineID, cur.reviewJob, jobs[5].ID, syncBatchSize)
		require.NoError(t, err)
		require.Len(t, reviews, 1)
		assert.Equal(jobs[4].ID, reviews[0].JobID)
		cur.advanceReviews(reviews, jobs[5].ID)
		assert.Equal(jobs[5].ID, cur.reviewJob, "short pages must skip trailing reviewless jobs")
	})
}

func TestHeldSyncItemsQueryUsesHeldKeys(t *testing.T) {
	t.Parallel()
	h := newSyncTestHelper(t)
	rows, err := h.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+heldSyncItemsQuery,
		h.machineID, h.machineID, experimentHoldPrefix)
	require.NoError(t, err)
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	plan := strings.Join(details, "\n")
	assert.Equal(t, 2, strings.Count(plan, "SEARCH s USING INDEX sqlite_autoindex_sync_state"))
	assert.Contains(t, plan, "SEARCH j USING INDEX idx_review_jobs_uuid")
	assert.Contains(t, plan, "SEARCH r USING INDEX idx_responses_uuid")
	assert.NotContains(t, plan, "SCAN j")
	assert.NotContains(t, plan, "SCAN r")
}
