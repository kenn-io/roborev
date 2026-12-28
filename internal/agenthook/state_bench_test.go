package agenthook

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"
)

func seedBenchmarkSessions(n int, now time.Time) map[string]SessionState {
	sessions := make(map[string]SessionState, n)
	for i := range n {
		id := fmt.Sprintf("session-%04d", i)
		repo := fmt.Sprintf("/work/repos/project-%02d", i%25)
		key := repo + "\x00main"
		sha1 := fmt.Sprintf("%040x", i*2+1)
		sha2 := fmt.Sprintf("%040x", i*2+2)
		sessions[id] = SessionState{
			OwnedCommits:                map[string]bool{sha1: true, sha2: true},
			Count:                       i%12 + 1,
			StopCountsSincePrompt:       map[string]int{key: i % 5},
			CommitCount:                 2,
			CommitCountsSincePrompt:     map[string]int{key: 1},
			CommitSHAsSincePrompt:       map[string][]string{key: {sha1, sha2}},
			FailedReviewCount:           1,
			FailedReviewTriggeredCounts: map[string]int{key: 1},
			AcknowledgedReviewIDs:       map[string]reviewIDSet{key: {int64(i + 1): {}}},
			ReminderPromptCount:         i % 3,
			LastTurnID:                  fmt.Sprintf("turn-%04d", i),
			LastCWD:                     repo,
			LastCommitRepo:              repo,
			LastCommitHead:              sha2,
			RepoHeads:                   map[string]string{key: sha2, repo: sha2},
			WorktreeLineageKeys:         map[string]string{key: key},
			LastSeenAt:                  now.Add(-time.Duration(i%48) * time.Hour),
		}
	}
	return sessions
}

// legacySaveIndented reproduces the pre-fix saveLocked path (2-space indented
// whole-file rewrite + full sessions map copy on every hook event).
func legacySaveIndented(path string, sessions map[string]SessionState, fixSessions map[string]FixSession, now time.Time) error {
	cutoff := now.Add(-idleSessionLifetime)
	pruned := make(map[string]SessionState, len(sessions))
	for id, state := range sessions {
		if !state.LastSeenAt.Before(cutoff) {
			pruned[id] = state
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "state.*.json.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	enc := jsontext.NewEncoder(tmp, jsontext.WithIndent("  "))
	if err := json.MarshalEncode(enc, Snapshot{Sessions: pruned, FixSessions: fixSessions}); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return atomicfile.Replace(tmpPath, path)
}

func BenchmarkStateStoreSave1200Sessions(b *testing.B) {
	const sessionCount = 1200
	baseTime := time.Date(2026, time.January, 15, 12, 0, 0, 0, time.UTC)

	b.Run("before_indented_full_rewrite", func(b *testing.B) {
		path := filepath.Join(b.TempDir(), "state.json")
		sessions := seedBenchmarkSessions(sessionCount, baseTime)
		now := baseTime
		require.NoError(b, legacySaveIndented(path, sessions, nil, now))
		b.ResetTimer()
		for b.Loop() {
			st := cloneSessionState(sessions["session-0000"])
			st.LastSeenAt = now
			sessions["session-0000"] = st
			if err := legacySaveIndented(path, sessions, nil, now); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("after_noop_event", func(b *testing.B) {
		path := filepath.Join(b.TempDir(), "state.json")
		now := baseTime
		store := &StateStore{
			path:     path,
			sessions: seedBenchmarkSessions(sessionCount, baseTime),
			now:      func() time.Time { return now },
		}
		require.NoError(b, store.saveSessionLocked("session-0000", cloneSessionState(store.sessions["session-0000"])))
		b.ResetTimer()
		for b.Loop() {
			st := cloneSessionState(store.sessions["session-0000"])
			if err := store.saveSessionLocked("session-0000", st); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("after_mutating_event", func(b *testing.B) {
		path := filepath.Join(b.TempDir(), "state.json")
		now := baseTime
		store := &StateStore{
			path:     path,
			sessions: seedBenchmarkSessions(sessionCount, baseTime),
			now:      func() time.Time { return now },
		}
		require.NoError(b, store.saveSessionLocked("session-0000", cloneSessionState(store.sessions["session-0000"])))
		b.ResetTimer()
		for b.Loop() {
			st := cloneSessionState(store.sessions["session-0000"])
			st.Count++
			if err := store.saveSessionLocked("session-0000", st); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestSaveSessionElidesNoopWritesAndRefreshesLastSeenHourly(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	now := time.Date(2026, time.January, 15, 12, 0, 0, 0, time.UTC)
	store := &StateStore{
		path:     StatePath(),
		sessions: map[string]SessionState{},
		now:      func() time.Time { return now },
	}

	initial := SessionState{Count: 1, LastCWD: "/repo", RepoHeads: map[string]string{"/repo": "abc"}}
	require.NoError(t, store.saveSessionLocked("session-1", initial))
	require.NoError(t, os.Remove(StatePath()))

	// Within lastSeenPersistInterval with identical persisted state, no rewrite happens.
	now = now.Add(30 * time.Minute)
	require.NoError(t, store.saveSessionLocked("session-1", cloneSessionState(initial)))
	_, err := os.Stat(StatePath())
	require.ErrorIs(t, err, os.ErrNotExist, "no-op save within refresh window should skip disk write")
	assert.Equal(t, time.Date(2026, time.January, 15, 12, 0, 0, 0, time.UTC), store.sessions["session-1"].LastSeenAt)

	// Once lastSeenPersistInterval elapses, an unchanged session refreshes LastSeenAt on disk.
	now = now.Add(time.Hour)
	require.NoError(t, store.saveSessionLocked("session-1", cloneSessionState(initial)))
	body, err := os.ReadFile(StatePath())
	require.NoError(t, err)
	var snap Snapshot
	require.NoError(t, json.Unmarshal(body, &snap))
	assert.Equal(t, now, snap.Sessions["session-1"].LastSeenAt)
}

func TestLoadStateReadsLegacyIndentedStateAndSavesCompact(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	now := time.Now().UTC().Truncate(time.Second)
	legacy := Snapshot{
		Sessions: map[string]SessionState{
			"session-1": {Count: 3, LastCWD: "/repo", LastSeenAt: now},
		},
		FixSessions: map[string]FixSession{
			"/repo\x00main": {
				ID:        uuid.MustParse("00000000-0000-4000-8000-000000000001"),
				Agent:     "codex",
				SessionID: "session-1",
				ExpiresAt: now.Add(time.Hour),
			},
		},
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(StatePath()), 0o700))
	indented, err := json.Marshal(legacy, jsontext.WithIndent("  "))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(StatePath(), indented, 0o600))

	store, err := LoadState(nil)
	require.NoError(t, err)
	assert.Equal(t, 3, store.Sessions()["session-1"].Count)
	assert.Len(t, store.fixSessions, 1)

	st := cloneSessionState(store.sessions["session-1"])
	st.Count = 4
	require.NoError(t, store.saveSessionLocked("session-1", st))

	compact, err := os.ReadFile(StatePath())
	require.NoError(t, err)
	assert.Less(t, len(compact), len(indented), "compact state.json should be smaller than indented JSON")
	reloaded, err := LoadState(nil)
	require.NoError(t, err)
	assert.Equal(t, 4, reloaded.Sessions()["session-1"].Count)
	assert.Len(t, reloaded.fixSessions, 1)
}

func TestSessionStateEqualIgnoringLastSeenCoversAllFields(t *testing.T) {
	t0 := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	base := SessionState{LastSeenAt: t0}

	// Changing only LastSeenAt must still compare equal.
	onlyLastSeen := base
	onlyLastSeen.LastSeenAt = t1
	assert.True(t, sessionStateEqualIgnoringLastSeen(base, onlyLastSeen))

	// Every other exported field on SessionState must be observed by the comparator.
	mutations := map[string]func(*SessionState){
		"OwnedCommits":                func(s *SessionState) { s.OwnedCommits = map[string]bool{"sha": true} },
		"Count":                       func(s *SessionState) { s.Count = 1 },
		"StopCountsSincePrompt":       func(s *SessionState) { s.StopCountsSincePrompt = map[string]int{"k": 1} },
		"CommitCount":                 func(s *SessionState) { s.CommitCount = 1 },
		"CommitCountsSincePrompt":     func(s *SessionState) { s.CommitCountsSincePrompt = map[string]int{"k": 1} },
		"CommitSHAsSincePrompt":       func(s *SessionState) { s.CommitSHAsSincePrompt = map[string][]string{"k": {"sha"}} },
		"FailedReviewCount":           func(s *SessionState) { s.FailedReviewCount = 1 },
		"FailedReviewTriggeredCounts": func(s *SessionState) { s.FailedReviewTriggeredCounts = map[string]int{"k": 1} },
		"AcknowledgedReviewIDs":       func(s *SessionState) { s.AcknowledgedReviewIDs = map[string]reviewIDSet{"k": {1: {}}} },
		"ReminderPromptCount":         func(s *SessionState) { s.ReminderPromptCount = 1 },
		"LastTurnID":                  func(s *SessionState) { s.LastTurnID = "t" },
		"LastCWD":                     func(s *SessionState) { s.LastCWD = "/r" },
		"LastCommitRepo":              func(s *SessionState) { s.LastCommitRepo = "/r" },
		"LastCommitHead":              func(s *SessionState) { s.LastCommitHead = "abc" },
		"LastFailedReviewRepo":        func(s *SessionState) { s.LastFailedReviewRepo = "/r" },
		"LastFailedReviewBranch":      func(s *SessionState) { s.LastFailedReviewBranch = "main" },
		"RepoHeads":                   func(s *SessionState) { s.RepoHeads = map[string]string{"k": "abc"} },
		"WorktreeLineageKeys":         func(s *SessionState) { s.WorktreeLineageKeys = map[string]string{"k": "l"} },
		"TriggeredAt":                 func(s *SessionState) { s.TriggeredAt = t1 },
		"CommitTriggeredAt":           func(s *SessionState) { s.CommitTriggeredAt = t1 },
		"FailedReviewTriggeredAt":     func(s *SessionState) { s.FailedReviewTriggeredAt = t1 },
		"PendingReminders":            func(s *SessionState) { s.PendingReminders = map[string]PendingReminder{"k": {CreatedAt: t1}} },
	}
	typ := reflect.TypeFor[SessionState]()
	for field := range typ.Fields() {
		name := field.Name
		if name == "LastSeenAt" {
			continue
		}
		mutate, ok := mutations[name]
		require.True(t, ok, "missing mutation test for SessionState.%s", name)
		changed := base
		mutate(&changed)
		assert.False(t, sessionStateEqualIgnoringLastSeen(base, changed), "changing %s must compare unequal", name)
	}
}
