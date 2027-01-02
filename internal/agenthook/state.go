package agenthook

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/kit/atomicfile"
	gitcmd "go.kenn.io/kit/git/cmd"
	gitrepo "go.kenn.io/kit/git/repo"
	"go.kenn.io/kit/textcut"
	"mvdan.cc/sh/v3/syntax"

	"go.kenn.io/roborev/internal/config"
	roborevgit "go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
)

var agentHookGit = gitcmd.New()

// idleSessionLifetime bounds whole-file hook saves, measured at 99 ms for 10k
// sessions and 1.12 s for 100k. The 30-day window matches Claude Code's default
// transcript cleanupPeriodDays: https://code.claude.com/docs/en/settings-reference#cleanupperioddays.
const idleSessionLifetime = 30 * 24 * time.Hour

// lastSeenPersistInterval bounds how often an otherwise unchanged session
// refreshes LastSeenAt on disk. Idle pruning runs at 30 days (720x this
// interval), so skipping disk writes for no-op hook events keeps LastSeenAt
// accurate within an hour without rewriting state.json on every shell command.
const lastSeenPersistInterval = time.Hour

type hookScope struct {
	WorktreeRoot        string
	TrackedRepoRoot     string
	TrackedRepoIdentity string
	Head                string
	Branch              string
	WorktreeKey         string
	CandidateLineageKey string
	SnoozedUntil        time.Time
	// ReviewGuidelinesMissing mutes reminders like a snooze. Without
	// repo-specific review guidance, reviews flag generic concerns, and
	// having the agent fix all of them tends to overengineer the code.
	ReviewGuidelinesMissing bool
	// ActOnFirstFailedReview is the repository's agent_hook setting.
	ActOnFirstFailedReview bool
	Tracked                bool
}

// remindersMuted reports whether agent-facing reminders are suppressed for
// this checkout. Muted checkouts still advance their baselines.
func (s hookScope) remindersMuted(now time.Time) bool {
	return s.SnoozedUntil.After(now) || s.ReviewGuidelinesMissing
}

type TrackedRepoResolution struct {
	Tracked      bool
	RootPath     string
	Identity     string
	Name         string
	SnoozedUntil time.Time
	// ReviewGuidelinesMissing reports that the repo has no review guidance
	// of its own (review_guidelines in .roborev.toml, or REVIEW.md).
	ReviewGuidelinesMissing bool
	// ActOnFirstFailedReview carries agent_hook.act_on_first_failed_review.
	ActOnFirstFailedReview bool
}

func (r TrackedRepoResolution) remindersMuted(now time.Time) bool {
	return r.SnoozedUntil.After(now) || r.ReviewGuidelinesMissing
}

type gitScope struct {
	WorktreeRoot string
	GitDir       string
	CommonDir    string
	Head         string
	Branch       string
}

func LoadState(reviews ReviewSource) (*StateStore, error) {
	path := StatePath()
	s := &StateStore{
		path:        path,
		sessions:    map[string]SessionState{},
		fixSessions: map[string]FixSession{},
		reviews:     reviews,
		now:         time.Now,
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open agent hook state: %w", err)
	}
	defer file.Close()

	var snap Snapshot
	if err := json.UnmarshalRead(file, &snap); err != nil {
		return nil, fmt.Errorf("decode agent hook state: %w", err)
	}
	if snap.Sessions != nil {
		s.sessions = snap.Sessions
	}
	if snap.FixSessions != nil {
		s.fixSessions = snap.FixSessions
	}
	s.sessions = s.pruneIdleSessionsLocked()
	s.persisted = true
	return s, nil
}

func StatePath() string {
	return filepath.Join(config.DataDir(), "agent-hook", "state.json")
}

func (s *StateStore) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create agent hook state dir: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), "state.*.json.tmp")
	if err != nil {
		return fmt.Errorf("create agent hook state temp: %w", err)
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()

	sessions := s.pruneIdleSessionsLocked()
	bw := bufio.NewWriterSize(tmp, 64*1024)
	if err := json.MarshalWrite(bw, Snapshot{Sessions: sessions, FixSessions: s.fixSessions}); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("encode agent hook state: %w", err)
	}
	if err := bw.Flush(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("flush agent hook state: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod agent hook state temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close agent hook state temp: %w", err)
	}
	if err := atomicfile.Replace(tmpPath, s.path); err != nil {
		return fmt.Errorf("replace agent hook state: %w", err)
	}
	ok = true
	s.sessions = sessions
	s.persisted = true
	return nil
}

func (s *StateStore) pruneIdleSessionsLocked() map[string]SessionState {
	cutoff := s.currentTime().Add(-idleSessionLifetime)
	hasIdle := false
	for _, state := range s.sessions {
		if state.LastSeenAt.Before(cutoff) {
			hasIdle = true
			break
		}
	}
	if !hasIdle {
		return s.sessions
	}
	sessions := make(map[string]SessionState, len(s.sessions))
	for id, state := range s.sessions {
		if !state.LastSeenAt.Before(cutoff) {
			sessions[id] = state
		}
	}
	return sessions
}

// saveSessionLocked publishes a cloned session only when its atomic state-file
// replacement succeeds. Callers must hold s.mu.
func (s *StateStore) saveSessionLocked(sessionID string, state SessionState) error {
	return s.saveSessionAndFixSessionsLocked(sessionID, state, s.fixSessions)
}

// saveSessionAndFixSessionsLocked publishes session and worktree ownership
// together only when the state-file replacement succeeds. Unchanged sessions
// whose persisted LastSeenAt is recent skip the disk rewrite. Callers must hold s.mu.
func (s *StateStore) saveSessionAndFixSessionsLocked(
	sessionID string,
	state SessionState,
	fixSessions map[string]FixSession,
) error {
	previous, existed := s.sessions[sessionID]
	now := s.currentTime()
	if s.persisted &&
		existed &&
		!previous.LastSeenAt.IsZero() &&
		now.Sub(previous.LastSeenAt) < lastSeenPersistInterval &&
		sessionStateEqualIgnoringLastSeen(previous, state) &&
		fixSessionsEqual(s.fixSessions, fixSessions) {
		return nil
	}
	previousFixSessions := s.fixSessions
	state.LastSeenAt = now
	s.sessions[sessionID] = state
	s.fixSessions = fixSessions
	if err := s.saveLocked(); err != nil {
		if existed {
			s.sessions[sessionID] = previous
		} else {
			delete(s.sessions, sessionID)
		}
		s.fixSessions = previousFixSessions
		return err
	}
	return nil
}

func sessionStateEqualIgnoringLastSeen(a, b SessionState) bool {
	return a.Count == b.Count &&
		a.CommitCount == b.CommitCount &&
		a.FailedReviewCount == b.FailedReviewCount &&
		a.ReminderPromptCount == b.ReminderPromptCount &&
		a.LastTurnID == b.LastTurnID &&
		a.LastCWD == b.LastCWD &&
		a.LastCommitRepo == b.LastCommitRepo &&
		a.LastCommitHead == b.LastCommitHead &&
		a.LastFailedReviewRepo == b.LastFailedReviewRepo &&
		a.LastFailedReviewBranch == b.LastFailedReviewBranch &&
		a.TriggeredAt.Equal(b.TriggeredAt) &&
		a.CommitTriggeredAt.Equal(b.CommitTriggeredAt) &&
		a.FailedReviewTriggeredAt.Equal(b.FailedReviewTriggeredAt) &&
		maps.Equal(a.OwnedCommits, b.OwnedCommits) &&
		maps.Equal(a.StopCountsSincePrompt, b.StopCountsSincePrompt) &&
		maps.Equal(a.CommitCountsSincePrompt, b.CommitCountsSincePrompt) &&
		maps.Equal(a.FailedReviewTriggeredCounts, b.FailedReviewTriggeredCounts) &&
		maps.Equal(a.RepoHeads, b.RepoHeads) &&
		maps.Equal(a.WorktreeLineageKeys, b.WorktreeLineageKeys) &&
		maps.EqualFunc(a.CommitSHAsSincePrompt, b.CommitSHAsSincePrompt, slices.Equal) &&
		maps.EqualFunc(a.AcknowledgedReviewIDs, b.AcknowledgedReviewIDs, maps.Equal) &&
		maps.EqualFunc(a.PendingReminders, b.PendingReminders, pendingReminderEqual)
}

func pendingReminderEqual(a, b PendingReminder) bool {
	return a.TriggeredBy == b.TriggeredBy &&
		a.Reason == b.Reason &&
		a.Instruction == b.Instruction &&
		a.TrackedRepoRoot == b.TrackedRepoRoot &&
		a.TrackedRepoIdentity == b.TrackedRepoIdentity &&
		a.WorktreeRoot == b.WorktreeRoot &&
		a.Branch == b.Branch &&
		a.Head == b.Head &&
		a.LineageKey == b.LineageKey &&
		a.CommitCount == b.CommitCount &&
		a.FailedReviewCount == b.FailedReviewCount &&
		a.CreatedAt.Equal(b.CreatedAt)
}

func fixSessionsEqual(a, b map[string]FixSession) bool {
	return maps.EqualFunc(a, b, func(x, y FixSession) bool {
		return x.ID == y.ID &&
			x.Agent == y.Agent &&
			x.SessionID == y.SessionID &&
			x.ExpiresAt.Equal(y.ExpiresAt) &&
			maps.Equal(x.ReviewIDs, y.ReviewIDs)
	})
}

func (s *StateStore) Record(req Request) (Response, error) {
	return s.RecordContext(context.Background(), req)
}

// Sessions returns an isolated snapshot of all tracked session state.
func (s *StateStore) Sessions() map[string]SessionState {
	s.mu.Lock()
	defer s.mu.Unlock()

	sessions := make(map[string]SessionState, len(s.sessions))
	for id, state := range s.sessions {
		sessions[id] = cloneSessionState(state)
	}
	return sessions
}

// Reset removes one session or all sessions and persists the updated snapshot.
func (s *StateStore) Reset(sessionID string, all bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	previousSessions := s.sessions
	previousFixSessions := s.fixSessions
	if all {
		s.sessions = map[string]SessionState{}
		s.fixSessions = map[string]FixSession{}
	} else {
		s.sessions = maps.Clone(s.sessions)
		delete(s.sessions, sessionID)
		s.fixSessions = maps.Clone(s.fixSessions)
		for worktreeKey, fixSession := range s.fixSessions {
			if fixSession.SessionID == sessionID {
				delete(s.fixSessions, worktreeKey)
			}
		}
	}
	if err := s.saveLocked(); err != nil {
		s.sessions = previousSessions
		s.fixSessions = previousFixSessions
		return err
	}
	return nil
}

func cloneSessionState(state SessionState) SessionState {
	state.OwnedCommits = maps.Clone(state.OwnedCommits)
	state.StopCountsSincePrompt = maps.Clone(state.StopCountsSincePrompt)
	state.CommitCountsSincePrompt = maps.Clone(state.CommitCountsSincePrompt)
	state.FailedReviewTriggeredCounts = maps.Clone(state.FailedReviewTriggeredCounts)
	state.AcknowledgedReviewIDs = maps.Clone(state.AcknowledgedReviewIDs)
	for key, ids := range state.AcknowledgedReviewIDs {
		state.AcknowledgedReviewIDs[key] = maps.Clone(ids)
	}
	state.RepoHeads = maps.Clone(state.RepoHeads)
	state.WorktreeLineageKeys = maps.Clone(state.WorktreeLineageKeys)
	state.PendingReminders = maps.Clone(state.PendingReminders)
	state.CommitSHAsSincePrompt = maps.Clone(state.CommitSHAsSincePrompt)
	for key, shas := range state.CommitSHAsSincePrompt {
		state.CommitSHAsSincePrompt[key] = slices.Clone(shas)
	}
	return state
}

func (s *StateStore) RecordContext(ctx context.Context, req Request) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}

	switch req.Event.HookEventName {
	case "PreToolUse":
		return s.recordPreToolUse(ctx, req)
	case "", "Stop":
		response, err := s.recordStop(ctx, req)
		if err == nil {
			err = s.dropCallHeads(req.Event.SessionID)
		}
		return response, err
	case "PostToolUse", "PostToolUseFailure":
		return s.recordPostToolUse(ctx, req)
	case "UserPromptSubmit", "SessionStart":
		return s.recordUserPrompt(ctx, req)
	default:
		return Response{SessionID: req.Event.SessionID, Skipped: true}, nil
	}
}

func (s *StateStore) dropCallHeads(session string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.sessions[session]
	for key := range state.RepoHeads {
		if strings.HasPrefix(key, callHeadKey("")) {
			state = cloneSessionState(state)
			maps.DeleteFunc(state.RepoHeads, func(key, _ string) bool { return strings.HasPrefix(key, callHeadKey("")) })
			return s.saveSessionLocked(session, state)
		}
	}
	return nil
}

// recordUserPrompt handles UserPromptSubmit and SessionStart, the only hook
// events ZCode schedules on the versions tested. The reminder is delivered as
// injected context rather than a stop decision: it fires when unacknowledged
// open failed reviews reach the failed-review threshold, acknowledges them so
// one session is not re-prompted, and re-arms only when new failures cross
// the threshold again.
func (s *StateStore) recordUserPrompt(ctx context.Context, req Request) (Response, error) {
	scope, ok := s.resolveHookScope(ctx, req.Event.CWD)
	req.FailedReviewThreshold = effectiveFailedReviewThreshold(req.FailedReviewThreshold, scope)
	if ok {
		s.mu.Lock()
		fixSession, owned := s.activeOwnerFixSessionLocked(req, scope, s.currentTime())
		s.mu.Unlock()
		if owned {
			return Response{
				SessionID:    req.Event.SessionID,
				Triggered:    true,
				TriggeredBy:  "fix_session",
				FixSessionID: new(fixSession.ID),
				Reason:       "Finish the current Agent Hook fix." + formatReviewJobIDs(fixSession.ReviewIDs),
			}, nil
		}
	}
	if !ok {
		return Response{
			SessionID:             req.Event.SessionID,
			Threshold:             req.Threshold,
			FailedReviewThreshold: req.FailedReviewThreshold,
			Skipped:               true,
			Diagnosis:             fmt.Sprintf("git scope unresolved for cwd %q", req.Event.CWD),
		}, nil
	}
	if !scope.Tracked {
		return Response{
			SessionID:             req.Event.SessionID,
			Threshold:             req.Threshold,
			FailedReviewThreshold: req.FailedReviewThreshold,
			Skipped:               true,
			Diagnosis: fmt.Sprintf(
				"checkout %q (repo %q, branch %q) is not a tracked roborev repo",
				req.Event.CWD, scope.TrackedRepoRoot, scope.Branch),
		}, nil
	}
	if scope.remindersMuted(time.Now()) {
		reason := "review guidelines missing for this repo"
		if scope.SnoozedUntil.After(time.Now()) {
			reason = "reminders snoozed until " + scope.SnoozedUntil.Format(time.RFC3339)
		}
		resp, err := s.recordSnoozed(ctx, req, scope)
		resp.Diagnosis = reason
		return resp, err
	}

	openFailedJobs, haveFailedReviewCount := findOpenFailedReviewJobs(ctx, s.reviews, scope.TrackedRepoRoot, scope.Branch, scope.Head, s.ownedCommits(req.Event.SessionID))
	openFailedReviewIDs := reviewIDsFromJobs(openFailedJobs)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}

	st := cloneSessionState(s.sessions[req.Event.SessionID])
	lineageKey := ensureLineageKey(&st, scope)
	recordSequenceHeads(&st, scope, []string{scope.WorktreeKey})
	st.LastCWD = req.Event.CWD
	now := s.currentTime()

	actionableReviewIDs := unacknowledgedReviewIDs(st, lineageKey, openFailedReviewIDs)
	failedReviewCount := len(actionableReviewIDs)
	failedReviewTriggered := applyFailedReviewTrigger(
		req, &st, scope.TrackedRepoRoot, scope.Branch, lineageKey,
		failedReviewCount, haveFailedReviewCount,
	)
	fixSessions := s.fixSessions
	var fixSession *FixSession
	if failedReviewTriggered {
		var deliveryAllowed bool
		fixSessions, fixSession, deliveryAllowed = s.prepareFixSessionGrantLocked(
			req, scope.WorktreeKey, now, actionableReviewIDs,
		)
		if !deliveryAllowed {
			failedReviewTriggered = false
			delete(st.FailedReviewTriggeredCounts, lineageKey)
		}
	}
	if failedReviewTriggered {
		acknowledgeReviewIDs(&st, lineageKey, actionableReviewIDs)
		delete(st.FailedReviewTriggeredCounts, lineageKey)
		st.ReminderPromptCount++
		st.FailedReviewTriggeredAt = now
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if err := s.saveSessionAndFixSessionsLocked(req.Event.SessionID, st, fixSessions); err != nil {
		return Response{}, err
	}

	resp := Response{
		SessionID:             req.Event.SessionID,
		Threshold:             req.Threshold,
		FailedReviewCount:     st.FailedReviewCount,
		FailedReviewThreshold: req.FailedReviewThreshold,
		ReminderPromptCount:   st.ReminderPromptCount,
		Triggered:             failedReviewTriggered,
		// The evaluation summary makes an empty result distinguishable from
		// a failed query: unavailable means ListOpenFailedReviewJobs errored.
		Diagnosis: userPromptDiagnosis(
			haveFailedReviewCount, len(openFailedJobs), failedReviewCount,
			req.FailedReviewThreshold, scope),
	}
	if fixSession != nil {
		resp.FixSessionID = new(fixSession.ID)
	}
	if failedReviewTriggered {
		resp.TriggeredBy = "failed_reviews"
		resp.Reason = appendRepositoryReviewFlow(ctx, buildUserPromptReason(req, scope, openFailedJobs, actionableReviewIDs), req.Instruction, scope.WorktreeRoot)
	}
	return resp, nil
}

func (s *StateStore) recordStop(ctx context.Context, req Request) (Response, error) {
	if req.Event.StopHookActive {
		s.mu.Lock()
		st := s.sessions[req.Event.SessionID]
		s.mu.Unlock()
		return Response{
			SessionID:             req.Event.SessionID,
			Count:                 st.Count,
			Threshold:             req.Threshold,
			FailedReviewCount:     st.FailedReviewCount,
			FailedReviewThreshold: req.FailedReviewThreshold,
			ReminderPromptCount:   st.ReminderPromptCount,
			Skipped:               true,
		}, nil
	}
	scope, ok := s.resolveHookScope(ctx, req.Event.CWD)
	req.FailedReviewThreshold = effectiveFailedReviewThreshold(req.FailedReviewThreshold, scope)
	if ok {
		s.mu.Lock()
		fixSession, owned := s.activeOwnerFixSessionLocked(req, scope, s.currentTime())
		s.mu.Unlock()
		if owned {
			return Response{
				SessionID:    req.Event.SessionID,
				Triggered:    true,
				TriggeredBy:  "fix_session",
				FixSessionID: new(fixSession.ID),
				Reason:       "Finish the current Agent Hook fix." + formatReviewJobIDs(fixSession.ReviewIDs),
			}, nil
		}
	}
	snoozed := ok && scope.remindersMuted(time.Now())
	var prepare func(*SessionState) Response
	if snoozed {
		prepare = func(st *SessionState) Response {
			return applySnoozedState(ctx, st, req, scope)
		}
	}
	if resp, delivered, err := s.deliverPendingReminder(ctx, req, prepare); err != nil || delivered {
		return resp, err
	}
	if snoozed {
		return s.recordSnoozed(ctx, req, scope)
	}
	if !ok {
		return Response{
			SessionID:             req.Event.SessionID,
			Threshold:             req.Threshold,
			FailedReviewThreshold: req.FailedReviewThreshold,
			Skipped:               true,
		}, nil
	}
	if !scope.Tracked {
		return Response{
			SessionID:             req.Event.SessionID,
			Threshold:             req.Threshold,
			FailedReviewThreshold: req.FailedReviewThreshold,
			Skipped:               true,
		}, nil
	}

	owned := s.ownedCommits(req.Event.SessionID)
	if scope.ActOnFirstFailedReview && req.FailedReviewThreshold > 0 && len(owned) > 0 {
		s.waitForOwnedReviews(ctx, scope, owned, req.Event.SessionID)
	}
	openFailedReviewIDs, haveFailedReviewCount := findOpenFailedReviewIDs(ctx, s.reviews, scope.TrackedRepoRoot, scope.Branch, scope.Head, owned)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}

	st := cloneSessionState(s.sessions[req.Event.SessionID])
	lineageKey := ensureLineageKey(&st, scope)
	actionableReviewIDs := unacknowledgedReviewIDs(st, lineageKey, openFailedReviewIDs)
	failedReviewCount := len(actionableReviewIDs)

	now := s.currentTime()
	st.Count++
	if st.StopCountsSincePrompt == nil {
		st.StopCountsSincePrompt = map[string]int{}
	}
	st.StopCountsSincePrompt[lineageKey]++
	stopCountSincePrompt := st.StopCountsSincePrompt[lineageKey]
	st.LastTurnID = req.Event.TurnID
	st.LastCWD = req.Event.CWD
	recordSequenceHeads(&st, scope, []string{scope.WorktreeKey})

	actionableReviews := hasActionableFailedReviews(failedReviewCount, haveFailedReviewCount)
	stopTriggered := thresholdReady(stopCountSincePrompt, req.Threshold) && actionableReviews
	failedReviewTriggered := applyFailedReviewTrigger(
		req, &st, scope.TrackedRepoRoot, scope.Branch, lineageKey,
		failedReviewCount, haveFailedReviewCount,
	)
	promptTriggered := stopTriggered || failedReviewTriggered
	fixSessions := s.fixSessions
	var fixSession *FixSession
	if promptTriggered {
		var deliveryAllowed bool
		fixSessions, fixSession, deliveryAllowed = s.prepareFixSessionGrantLocked(
			req, scope.WorktreeKey, now, actionableReviewIDs,
		)
		if !deliveryAllowed {
			promptTriggered = false
			stopTriggered = false
			failedReviewTriggered = false
			delete(st.FailedReviewTriggeredCounts, lineageKey)
		}
	}
	if promptTriggered {
		if stopTriggered {
			st.TriggeredAt = now
		}
		acknowledgeReviewIDs(&st, lineageKey, actionableReviewIDs)
		delete(st.FailedReviewTriggeredCounts, lineageKey)
		st.ReminderPromptCount++
		if failedReviewTriggered {
			st.FailedReviewTriggeredAt = now
		}
		resetPromptCountersForKeys(&st, promptResetKeys(scope, lineageKey))
		for key, pending := range st.PendingReminders {
			if pending.LineageKey == lineageKey {
				delete(st.PendingReminders, key)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if err := s.saveSessionAndFixSessionsLocked(req.Event.SessionID, st, fixSessions); err != nil {
		return Response{}, err
	}

	resp := Response{
		SessionID:             req.Event.SessionID,
		Count:                 st.Count,
		Threshold:             req.Threshold,
		FailedReviewCount:     st.FailedReviewCount,
		FailedReviewThreshold: req.FailedReviewThreshold,
		ReminderPromptCount:   st.ReminderPromptCount,
		Triggered:             promptTriggered,
	}
	if fixSession != nil {
		resp.FixSessionID = new(fixSession.ID)
	}
	switch {
	case failedReviewTriggered:
		resp.TriggeredBy = "failed_reviews"
		resp.Reason = appendRepositoryReviewFlow(ctx, buildFailedReviewReason(req, st, actionableReviewIDs), req.Instruction, scope.WorktreeRoot)
	case stopTriggered:
		resp.TriggeredBy = "stop"
		resp.Reason = appendRepositoryReviewFlow(ctx, buildStopReason(req, stopCountSincePrompt, actionableReviewIDs), req.Instruction, scope.WorktreeRoot)
	}
	return resp, nil
}

const reviewPollInterval = time.Second

// effectiveFailedReviewThreshold lowers the user's threshold to 1 when the
// repository asks to act on its first failed review. A user's 0 stays off.
func effectiveFailedReviewThreshold(userValue int, scope hookScope) int {
	if scope.ActOnFirstFailedReview && userValue > 0 {
		return 1
	}
	return userValue
}

// waitForOwnedReviews holds Stop while reviews of the session's own commits,
// single commits or ranges, are queued or running. It returns on an
// unacknowledged owned failed review, on the first of those reviews to end
// without finishing (failed, canceled, or skipped, including one that ended
// before Stop), once none is left, at the wait limit, when a read fails, or
// when ctx ends.
func (s *StateStore) waitForOwnedReviews(ctx context.Context, scope hookScope, owned map[string]bool, sessionID string) {
	live := liveOwnedCommits(scope.TrackedRepoRoot, scope.Head, owned)
	if len(live) == 0 {
		return
	}
	shas := slices.Sorted(maps.Keys(live))
	deadline := time.NewTimer(ReviewWaitLimit)
	defer deadline.Stop()
	ticker := time.NewTicker(reviewPollInterval)
	defer ticker.Stop()
	baseline := map[int64]bool{}
	for {
		failed, ok := findOpenFailedReviewIDs(ctx, s.reviews, scope.TrackedRepoRoot, scope.Branch, scope.Head, owned)
		if !ok {
			return
		}
		s.mu.Lock()
		st := cloneSessionState(s.sessions[sessionID])
		lineageKey := ensureLineageKey(&st, scope)
		actionable := unacknowledgedReviewIDs(st, lineageKey, failed)
		s.mu.Unlock()
		if len(actionable) > 0 {
			return
		}
		observed := slices.Sorted(maps.Keys(baseline))
		jobs, ok := s.reviews.ListJobsForCommits(ctx, scope.TrackedRepoRoot, scope.Branch, shas, observed)
		if !ok {
			return
		}
		// Sync assigns local IDs in arrival order. Compare queue times
		// across checkouts and use the ID only to break ties.
		jobs = ownedLiveJobs(ctx, scope.TrackedRepoRoot, jobs, live)
		latest := make(map[string]*storage.ReviewJob)
		for i := range jobs {
			job := &jobs[i]
			if !countsAsFailedReview(*job) {
				continue
			}
			prev := latest[job.GitRef]
			if prev == nil || job.EnqueuedAt.After(prev.EnqueuedAt) ||
				job.EnqueuedAt.Equal(prev.EnqueuedAt) && job.ID > prev.ID {
				latest[job.GitRef] = job
			}
		}
		pending := make(map[int64]bool)
		for _, job := range jobs {
			if !countsAsFailedReview(job) {
				continue
			}
			switch job.Status {
			case storage.JobStatusFailed, storage.JobStatusCanceled, storage.JobStatusSkipped:
				if baseline[job.ID] || latest[job.GitRef].ID == job.ID {
					return
				}
			case storage.JobStatusQueued, storage.JobStatusRunning:
				pending[job.ID] = true
			}
		}
		baseline = pending
		if len(baseline) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-ticker.C:
		}
	}
}

// liveOwnedCommits keeps the owned commits that head still has.
func liveOwnedCommits(repoRoot, head string, owned map[string]bool) map[string]bool {
	live := map[string]bool{}
	for sha, isOwned := range owned {
		if isOwned && refReachableFromHead(repoRoot, sha, head) {
			live[sha] = true
		}
	}
	return live
}

// ownedLiveJobs keeps the jobs that review a commit in live, alone or inside a
// range. live comes from liveOwnedCommits, so a review of a commit the
// checkout has dropped holds nothing.
func ownedLiveJobs(ctx context.Context, repoRoot string, jobs []storage.ReviewJob, live map[string]bool) []storage.ReviewJob {
	if len(live) == 0 {
		return nil
	}
	var rangeRefs []string
	for _, job := range jobs {
		if roborevgit.IsRange(job.GitRef) {
			rangeRefs = append(rangeRefs, job.GitRef)
		}
	}
	ranges := ownedRanges(ctx, repoRoot, rangeRefs, live)
	kept := make([]storage.ReviewJob, 0, len(jobs))
	for _, job := range jobs {
		if live[job.GitRef] || ranges[job.GitRef] {
			kept = append(kept, job)
		}
	}
	return kept
}

func (s *StateStore) recordPreToolUse(ctx context.Context, req Request) (Response, error) {
	if !isShellCommandTool(req.Event.ToolName) {
		return Response{
			SessionID:             req.Event.SessionID,
			CommitThreshold:       req.CommitThreshold,
			FailedReviewThreshold: req.FailedReviewThreshold,
			Skipped:               true,
		}, nil
	}
	if !IsCommitProducingCommand(req.Event.Command()) {
		return Response{
			SessionID:             req.Event.SessionID,
			CommitThreshold:       req.CommitThreshold,
			FailedReviewThreshold: req.FailedReviewThreshold,
			Skipped:               true,
		}, nil
	}

	scope, ok := s.resolveHookScope(ctx, commandGitDir(req.Event.CWD, req.Event.Command()))
	if !ok {
		gitInfo, unborn := unbornGitScope(ctx, commandGitDir(req.Event.CWD, req.Event.Command()))
		if !unborn {
			return Response{
				SessionID:             req.Event.SessionID,
				CommitThreshold:       req.CommitThreshold,
				FailedReviewThreshold: req.FailedReviewThreshold,
				Skipped:               true,
			}, nil
		}
		scope = s.hookScopeFor(ctx, gitInfo)
	}
	if scope.remindersMuted(time.Now()) {
		return s.recordSnoozed(ctx, req, scope)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}

	st := cloneSessionState(s.sessions[req.Event.SessionID])
	if st.RepoHeads == nil {
		st.RepoHeads = map[string]string{}
	}
	lineageKey := ensureLineageKey(&st, scope)
	recordSequenceHeads(&st, scope, commitSequenceKeys(scope, lineageKey))
	recordCallHead(&st, req, scope)
	st.LastCWD = req.Event.CWD
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if err := s.saveSessionLocked(req.Event.SessionID, st); err != nil {
		return Response{}, err
	}

	return Response{
		SessionID:             req.Event.SessionID,
		CommitThreshold:       req.CommitThreshold,
		FailedReviewThreshold: req.FailedReviewThreshold,
	}, nil
}

func (s *StateStore) recordPostToolUse(ctx context.Context, req Request) (Response, error) {
	if !isShellCommandTool(req.Event.ToolName) {
		return Response{
			SessionID:             req.Event.SessionID,
			CommitThreshold:       req.CommitThreshold,
			FailedReviewThreshold: req.FailedReviewThreshold,
			Skipped:               true,
		}, nil
	}

	command := req.Event.Command()
	commitCommand := IsCommitProducingCommand(command)
	// Only commit commands move HEAD, so only they need the effective working
	// directory resolved from -C options; every other command tracks the cwd repo.
	gitDir := req.Event.CWD
	if commitCommand {
		gitDir = commandGitDir(req.Event.CWD, command)
	}

	scope, ok := s.resolveHookScope(ctx, gitDir)
	req.FailedReviewThreshold = effectiveFailedReviewThreshold(req.FailedReviewThreshold, scope)
	if !ok {
		return Response{
			SessionID:             req.Event.SessionID,
			CommitThreshold:       req.CommitThreshold,
			FailedReviewThreshold: req.FailedReviewThreshold,
			Skipped:               true,
		}, nil
	}
	if scope.remindersMuted(time.Now()) {
		return s.recordSnoozed(ctx, req, scope)
	}

	var failedJobs []storage.ReviewJob
	haveFailedReviewCount := false
	if scope.Tracked && s.reviews != nil {
		haveFailedReviewCount = true
		if commitCommand || len(s.ownedCommits(req.Event.SessionID)) > 0 {
			failedJobs, haveFailedReviewCount = s.reviews.ListOpenFailedReviewJobs(ctx, scope.TrackedRepoRoot, scope.Branch)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}

	st := cloneSessionState(s.sessions[req.Event.SessionID])
	if st.RepoHeads == nil {
		st.RepoHeads = map[string]string{}
	}
	priorLineageKey := ""
	if st.WorktreeLineageKeys != nil {
		priorLineageKey = st.WorktreeLineageKeys[scope.WorktreeKey]
	}
	lineageKey := ensureLineageKey(&st, scope)
	preserveDetachedRewriteLineage := false
	if commitCommand && scope.Branch != "" && detachedLineageKey(priorLineageKey) && lineageKey != priorLineageKey {
		previousWorktreeHead := st.RepoHeads[scope.WorktreeKey]
		if previousWorktreeHead != "" &&
			previousWorktreeHead != scope.Head &&
			!refReachableFromHead(scope.WorktreeRoot, previousWorktreeHead, scope.Head) &&
			commitsSincePromptForKey(st, scope.WorktreeKey) > 0 {
			preserveDetachedRewriteLineage = true
			lineageKey = priorLineageKey
			st.WorktreeLineageKeys[scope.WorktreeKey] = priorLineageKey
		}
	}
	sequenceKeys := commitSequenceKeys(scope, lineageKey)
	// Count commits only against a HEAD baseline recorded earlier in the
	// session; the first observation merely establishes that baseline below.
	// Counting on the first observation would misfire when a failed commit
	// command leaves an unrelated older commit as the latest reflog entry.
	var eventNewCommits []string
	var observations map[string]commitObservation
	if commitCommand {
		observations = headGains(ctx, st, scope, append(sequenceKeys, callHeadKey(req.Event.ToolUseID))...)
		for _, key := range sequenceKeys {
			// A present empty baseline records a verified unborn checkout.
			previousHead, seen := st.RepoHeads[key]
			if !seen || previousHead == scope.Head {
				continue
			}
			observation := observations[previousHead]
			newCommits, continuous := observation.commits, observation.continuous
			if err := ctx.Err(); err != nil {
				return Response{}, err
			}
			if !continuous {
				if st.CommitSHAsSincePrompt == nil {
					st.CommitSHAsSincePrompt = map[string][]string{}
				}
				st.CommitSHAsSincePrompt[key] = pendingCommitSHAsAfterRewrite(
					scope.WorktreeRoot, st.CommitSHAsSincePrompt[key], scope.Head,
				)
				delete(st.CommitCountsSincePrompt, key)
				eventNewCommits = appendUniqueCommitSHAs(eventNewCommits, []string{scope.Head})
				if key == scope.WorktreeKey {
					if preserveDetachedRewriteLineage {
						st.WorktreeLineageKeys[key] = lineageKey
					} else {
						st.WorktreeLineageKeys[key] = scope.CandidateLineageKey
						lineageKey = scope.CandidateLineageKey
					}
				}
				continue
			}
			if len(newCommits) == 0 {
				newCommits = []string{scope.Head}
			}
			if st.CommitSHAsSincePrompt == nil {
				st.CommitSHAsSincePrompt = map[string][]string{}
			}
			st.CommitSHAsSincePrompt[key] = appendUniqueCommitSHAs(st.CommitSHAsSincePrompt[key], newCommits)
			eventNewCommits = appendUniqueCommitSHAs(eventNewCommits, newCommits)
		}
	}

	if commitCommand {
		collectCommitObservations(&st, observations)
		delete(st.RepoHeads, callHeadKey(req.Event.ToolUseID))
	}
	recordSequenceHeads(&st, scope, sequenceKeys)
	st.LastCWD = req.Event.CWD
	now := s.currentTime()
	if len(eventNewCommits) > 0 {
		st.CommitCount += len(eventNewCommits)
		st.LastCommitRepo = scope.WorktreeRoot
		st.LastCommitHead = scope.Head
	}

	openFailedReviewIDs := reviewIDsFromJobs(filterFailedReviewJobs(ctx, scope.TrackedRepoRoot, scope.Branch, scope.Head, failedJobs, st.OwnedCommits))

	actionableReviewIDs := unacknowledgedReviewIDs(st, lineageKey, openFailedReviewIDs)
	failedReviewCount := len(actionableReviewIDs)
	actionableReviews := hasActionableFailedReviews(failedReviewCount, haveFailedReviewCount)
	// The commit reminder fires once this checkout's threshold is met and
	// actionable failed reviews exist; it does not require a commit in this exact
	// event, because reviews are produced asynchronously and the failures for the
	// commit that crossed the threshold usually only land on a later tool call.
	// The count is keyed by both worktree and branch, so a deferred reminder for
	// one checkout is not consumed or reset by unrelated activity. thresholdReady
	// implies a real commit was counted for this checkout since its last prompt.
	commitCountSincePrompt := commitsSincePromptForKeys(st, sequenceKeys)
	commitTriggered := thresholdReady(commitCountSincePrompt, req.CommitThreshold) && actionableReviews
	// Capture this checkout's count before resetPromptCounters clears it, so the
	// reminder text reports the triggering repo's commits, not session-wide totals.
	triggeringCommitCount := commitCountSincePrompt
	failedReviewTriggered := applyFailedReviewTrigger(
		req, &st, scope.TrackedRepoRoot, scope.Branch, lineageKey,
		failedReviewCount, haveFailedReviewCount,
	)
	promptTriggered := commitTriggered || failedReviewTriggered
	fixSessions := s.fixSessions
	var fixSession *FixSession
	if promptTriggered && !req.DeferPostToolReminder {
		var deliveryAllowed bool
		fixSessions, fixSession, deliveryAllowed = s.prepareFixSessionGrantLocked(
			req, scope.WorktreeKey, now, actionableReviewIDs,
		)
		if !deliveryAllowed {
			promptTriggered = false
			commitTriggered = false
			failedReviewTriggered = false
			delete(st.FailedReviewTriggeredCounts, lineageKey)
		}
	}
	if promptTriggered && req.DeferPostToolReminder {
		if failedReviewTriggered {
			queuePendingReminder(&st, PendingReminder{
				TriggeredBy:         "failed_reviews",
				Reason:              deferredReminderReason(buildFailedReviewReason(req, st, actionableReviewIDs), scope.WorktreeRoot),
				Instruction:         CustomInstruction(req.Instruction),
				TrackedRepoRoot:     scope.TrackedRepoRoot,
				TrackedRepoIdentity: scope.TrackedRepoIdentity,
				WorktreeRoot:        scope.WorktreeRoot,
				Branch:              scope.Branch,
				Head:                scope.Head,
				LineageKey:          lineageKey,
				FailedReviewCount:   failedReviewCount,
				CreatedAt:           now,
			})
		}
		if commitTriggered {
			queuePendingReminder(&st, PendingReminder{
				TriggeredBy:         "commit",
				Reason:              deferredReminderReason(buildCommitReason(req, triggeringCommitCount, scope.WorktreeRoot, actionableReviewIDs), scope.WorktreeRoot),
				Instruction:         CustomInstruction(req.Instruction),
				TrackedRepoRoot:     scope.TrackedRepoRoot,
				TrackedRepoIdentity: scope.TrackedRepoIdentity,
				WorktreeRoot:        scope.WorktreeRoot,
				Branch:              scope.Branch,
				Head:                scope.Head,
				LineageKey:          lineageKey,
				CommitCount:         triggeringCommitCount,
				FailedReviewCount:   failedReviewCount,
				CreatedAt:           now,
			})
		}
		resetPromptCountersForKeys(&st, promptResetKeys(scope, lineageKey))
	} else if promptTriggered {
		if commitTriggered {
			st.CommitTriggeredAt = now
		}
		acknowledgeReviewIDs(&st, lineageKey, actionableReviewIDs)
		delete(st.FailedReviewTriggeredCounts, lineageKey)
		st.ReminderPromptCount++
		if failedReviewTriggered {
			st.FailedReviewTriggeredAt = now
		}
		resetPromptCountersForKeys(&st, promptResetKeys(scope, lineageKey))
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if err := s.saveSessionAndFixSessionsLocked(req.Event.SessionID, st, fixSessions); err != nil {
		return Response{}, err
	}

	resp := Response{
		SessionID:             req.Event.SessionID,
		Count:                 st.Count,
		Threshold:             req.Threshold,
		CommitCount:           st.CommitCount,
		CommitThreshold:       req.CommitThreshold,
		FailedReviewCount:     st.FailedReviewCount,
		FailedReviewThreshold: req.FailedReviewThreshold,
		ReminderPromptCount:   st.ReminderPromptCount,
		Triggered:             promptTriggered && !req.DeferPostToolReminder,
	}
	if fixSession != nil {
		resp.FixSessionID = new(fixSession.ID)
	}
	if req.DeferPostToolReminder {
		return resp, nil
	}
	switch {
	case failedReviewTriggered:
		resp.TriggeredBy = "failed_reviews"
		resp.Reason = appendRepositoryReviewFlow(ctx, buildFailedReviewReason(req, st, actionableReviewIDs), req.Instruction, scope.WorktreeRoot)
	case commitTriggered:
		resp.TriggeredBy = "commit"
		resp.Reason = appendRepositoryReviewFlow(ctx, buildCommitReason(req, triggeringCommitCount, scope.WorktreeRoot, actionableReviewIDs), req.Instruction, scope.WorktreeRoot)
	}
	return resp, nil
}

// recordSnoozed advances checkout baselines without accumulating reminder
// thresholds. Review work continues; only agent-facing reminders are muted.
func (s *StateStore) recordSnoozed(
	ctx context.Context,
	req Request,
	scope hookScope,
) (Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}

	st := cloneSessionState(s.sessions[req.Event.SessionID])
	resp := applySnoozedState(ctx, &st, req, scope)
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if err := s.saveSessionLocked(req.Event.SessionID, st); err != nil {
		return Response{}, err
	}
	return resp, nil
}

func applySnoozedState(ctx context.Context, st *SessionState, req Request, scope hookScope) Response {
	lineageKey := ensureLineageKey(st, scope)
	keys := uniqueStrings(append(
		[]string{scope.WorktreeKey, lineageKey},
		commitSequenceKeys(scope, lineageKey)...,
	))
	advanceMutedHeads(ctx, st, req, scope, lineageKey, keys)
	resetPromptCountersForKeys(st, keys)
	delete(st.FailedReviewTriggeredCounts, lineageKey)
	for key, pending := range st.PendingReminders {
		if pending.LineageKey == lineageKey {
			delete(st.PendingReminders, key)
		}
	}
	st.FailedReviewCount = 0
	st.LastCWD = req.Event.CWD
	return Response{
		SessionID:             req.Event.SessionID,
		Count:                 st.Count,
		Threshold:             req.Threshold,
		CommitCount:           st.CommitCount,
		CommitThreshold:       req.CommitThreshold,
		FailedReviewThreshold: req.FailedReviewThreshold,
		ReminderPromptCount:   st.ReminderPromptCount,
		Skipped:               true,
	}
}

func pendingReminderKey(reminder PendingReminder) string {
	return reminder.LineageKey + "\x00" + reminder.TriggeredBy
}

func queuePendingReminder(st *SessionState, reminder PendingReminder) {
	if st.PendingReminders == nil {
		st.PendingReminders = map[string]PendingReminder{}
	}
	key := pendingReminderKey(reminder)
	if existing, ok := st.PendingReminders[key]; ok {
		reminder.CreatedAt = existing.CreatedAt
		reminder.CommitCount += existing.CommitCount
	}
	st.PendingReminders[key] = reminder
}

func deferredReminderReason(reason, worktree string) string {
	return fmt.Sprintf(
		"%s The triggering worktree is %s; change to it before running roborev commands.",
		strings.TrimSpace(reason), quoteReminderWorktree(worktree),
	)
}

func quoteReminderWorktree(worktree string) string {
	runes := []rune(worktree)
	var quoted strings.Builder
	quoted.WriteByte('"')
	for i := 0; i < len(runes); {
		switch runes[i] {
		case '\\':
			end := i
			for end < len(runes) && runes[end] == '\\' {
				end++
			}
			count := end - i
			switch {
			case end == len(runes):
				quoted.WriteString(strings.Repeat(`\`, count*2))
			case runes[end] == '"':
				quoted.WriteString(strings.Repeat(`\`, count*2+1))
				quoted.WriteByte('"')
				end++
			default:
				quoted.WriteString(strings.Repeat(`\`, count))
			}
			i = end
		case '"':
			quoted.WriteString(`\"`)
			i++
		case '\n':
			quoted.WriteString(`\n`)
			i++
		case '\r':
			quoted.WriteString(`\r`)
			i++
		case '\t':
			quoted.WriteString(`\t`)
			i++
		default:
			if unicode.IsControl(runes[i]) {
				fmt.Fprintf(&quoted, `\u%04x`, runes[i])
			} else {
				quoted.WriteRune(runes[i])
			}
			i++
		}
	}
	quoted.WriteByte('"')
	return quoted.String()
}

type pendingReminderCandidate struct {
	key      string
	reminder PendingReminder
}

func (s *StateStore) deliverPendingReminder(
	ctx context.Context,
	req Request,
	prepare func(*SessionState) Response,
) (Response, bool, error) {
	s.mu.Lock()
	st := s.sessions[req.Event.SessionID]
	candidates := make([]pendingReminderCandidate, 0, len(st.PendingReminders))
	for key, reminder := range st.PendingReminders {
		candidates = append(candidates, pendingReminderCandidate{key: key, reminder: reminder})
	}
	s.mu.Unlock()
	sort.Slice(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		leftPriority := pendingReminderPriority(left.reminder.TriggeredBy)
		rightPriority := pendingReminderPriority(right.reminder.TriggeredBy)
		if leftPriority != rightPriority {
			return leftPriority < rightPriority
		}
		if !left.reminder.CreatedAt.Equal(right.reminder.CreatedAt) {
			return left.reminder.CreatedAt.Before(right.reminder.CreatedAt)
		}
		return left.key < right.key
	})

	discards := make([]pendingReminderCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		pending := candidate.reminder
		resolved, known := s.resolvePendingReminderRepo(ctx, pending)
		if err := ctx.Err(); err != nil {
			return Response{}, false, err
		}
		if known && (!resolved.Tracked || resolved.remindersMuted(time.Now())) {
			discards = append(discards, candidate)
			continue
		}
		if !pendingReminderLineageMatches(ctx, pending, resolved, known) {
			if err := ctx.Err(); err != nil {
				return Response{}, false, err
			}
			continue
		}
		openFailedReviewIDs, ok := findOpenFailedReviewIDs(
			ctx, s.reviews, pending.TrackedRepoRoot, pending.Branch, pending.Head, s.ownedCommits(req.Event.SessionID),
		)
		if err := ctx.Err(); err != nil {
			return Response{}, false, err
		}
		if !ok {
			continue
		}
		if len(openFailedReviewIDs) == 0 {
			discards = append(discards, candidate)
			continue
		}

		s.mu.Lock()
		// Persistence is the at-most-once delivery boundary. The hook protocol
		// has no acknowledgment, so cancellation observed after this point
		// cannot safely distinguish a delivered response from a disconnect.
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return Response{}, false, err
		}
		st = cloneSessionState(s.sessions[req.Event.SessionID])
		applyPendingReminderDiscards(&st, discards)
		current, ok := st.PendingReminders[candidate.key]
		if !ok || current != candidate.reminder {
			s.mu.Unlock()
			continue
		}
		if prepare != nil {
			prepare(&st)
			current, ok = st.PendingReminders[candidate.key]
			if !ok || current != candidate.reminder {
				s.mu.Unlock()
				continue
			}
		}
		dedupeKey := pending.LineageKey
		if dedupeKey == "" {
			dedupeKey = repoHeadKey(pending.TrackedRepoRoot, pending.Branch)
		}
		actionableReviewIDs := unacknowledgedReviewIDs(st, dedupeKey, openFailedReviewIDs)
		if len(actionableReviewIDs) == 0 {
			delete(st.PendingReminders, candidate.key)
			delete(st.FailedReviewTriggeredCounts, dedupeKey)
			st.FailedReviewCount = 0
			if err := s.saveSessionLocked(req.Event.SessionID, st); err != nil {
				s.mu.Unlock()
				return Response{}, false, err
			}
			s.mu.Unlock()
			continue
		}
		fixSessions, fixSession, deliveryAllowed := s.prepareFixSessionGrantLocked(
			req,
			worktreeSequenceKey(pending.TrackedRepoRoot, pending.WorktreeRoot),
			s.currentTime(), actionableReviewIDs,
		)
		if !deliveryAllowed {
			s.mu.Unlock()
			continue
		}
		pending.FailedReviewCount = len(actionableReviewIDs)
		reasonReq := req
		reasonReq.Instruction = pending.Instruction
		switch pending.TriggeredBy {
		case "failed_reviews":
			pending.Reason = deferredReminderReason(buildFailedReviewReason(reasonReq, SessionState{
				FailedReviewCount:      len(actionableReviewIDs),
				LastFailedReviewRepo:   pending.TrackedRepoRoot,
				LastFailedReviewBranch: pending.Branch,
			}, actionableReviewIDs), pending.WorktreeRoot)
		case "commit":
			pending.Reason = deferredReminderReason(buildCommitReason(
				reasonReq, pending.CommitCount, pending.TrackedRepoRoot, actionableReviewIDs,
			), pending.WorktreeRoot)
		}
		delete(st.PendingReminders, candidate.key)
		acknowledgeReviewIDs(&st, dedupeKey, actionableReviewIDs)
		delete(st.FailedReviewTriggeredCounts, dedupeKey)
		st.ReminderPromptCount++
		st.FailedReviewCount = len(actionableReviewIDs)
		st.LastFailedReviewRepo = pending.TrackedRepoRoot
		st.LastFailedReviewBranch = pending.Branch
		now := s.currentTime()
		switch pending.TriggeredBy {
		case "failed_reviews":
			st.FailedReviewTriggeredAt = now
		case "commit":
			st.CommitTriggeredAt = now
		}
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return Response{}, false, err
		}
		err := s.saveSessionAndFixSessionsLocked(req.Event.SessionID, st, fixSessions)
		s.mu.Unlock()
		if err != nil {
			return Response{}, false, err
		}
		response := Response{
			SessionID:             req.Event.SessionID,
			Count:                 st.Count,
			Threshold:             req.Threshold,
			CommitCount:           pending.CommitCount,
			CommitThreshold:       req.CommitThreshold,
			FailedReviewCount:     pending.FailedReviewCount,
			FailedReviewThreshold: req.FailedReviewThreshold,
			ReminderPromptCount:   st.ReminderPromptCount,
			Triggered:             true,
			TriggeredBy:           pending.TriggeredBy,
			Reason:                appendRepositoryReviewFlow(ctx, pending.Reason, pending.Instruction, pending.WorktreeRoot),
		}
		if fixSession != nil {
			response.FixSessionID = new(fixSession.ID)
		}
		return response, true, nil
	}

	if len(discards) == 0 && prepare == nil {
		return Response{}, false, nil
	}

	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return Response{}, false, err
	}
	st = cloneSessionState(s.sessions[req.Event.SessionID])
	changed := applyPendingReminderDiscards(&st, discards)
	resp := Response{}
	if prepare != nil {
		resp = prepare(&st)
		changed = true
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return Response{}, false, err
	}
	if changed {
		if err := s.saveSessionLocked(req.Event.SessionID, st); err != nil {
			s.mu.Unlock()
			return Response{}, false, err
		}
	}
	s.mu.Unlock()
	if prepare != nil {
		return resp, true, nil
	}
	return Response{}, false, nil
}

func (s *StateStore) resolvePendingReminderRepo(
	ctx context.Context,
	pending PendingReminder,
) (TrackedRepoResolution, bool) {
	path := pending.WorktreeRoot
	if path == "" {
		path = pending.TrackedRepoRoot
	}
	if s.reviews == nil {
		return TrackedRepoResolution{}, false
	}
	return s.reviews.ResolveTrackedRepo(ctx, path, pending.Branch)
}

func pendingReminderLineageMatches(
	ctx context.Context,
	pending PendingReminder,
	resolved TrackedRepoResolution,
	known bool,
) bool {
	current, ok := currentGitScopeContext(ctx, pending.WorktreeRoot)
	if !ok {
		return false
	}
	if filepath.Clean(current.WorktreeRoot) != filepath.Clean(pending.WorktreeRoot) ||
		filepath.Clean(mainRepoRoot(ctx, current)) != filepath.Clean(pending.TrackedRepoRoot) {
		return false
	}
	if !known || !resolved.Tracked {
		return false
	}
	if resolved.RootPath != "" &&
		filepath.Clean(resolved.RootPath) != filepath.Clean(pending.TrackedRepoRoot) {
		return false
	}
	if pending.TrackedRepoIdentity != "" && resolved.Identity != pending.TrackedRepoIdentity {
		return false
	}
	// A missing head does not provide enough information for a finer lineage check.
	if pending.Head == "" {
		return true
	}
	if pending.Branch != "" {
		return current.Branch == pending.Branch
	}
	return current.Branch == "" && current.Head == pending.Head
}

func applyPendingReminderDiscards(
	st *SessionState,
	candidates []pendingReminderCandidate,
) bool {
	changed := false
	for _, candidate := range candidates {
		current, ok := st.PendingReminders[candidate.key]
		if !ok || current != candidate.reminder {
			continue
		}
		delete(st.PendingReminders, candidate.key)
		dedupeKey := current.LineageKey
		if dedupeKey == "" {
			dedupeKey = repoHeadKey(current.TrackedRepoRoot, current.Branch)
		}
		delete(st.FailedReviewTriggeredCounts, dedupeKey)
		if st.LastFailedReviewRepo == current.TrackedRepoRoot &&
			st.LastFailedReviewBranch == current.Branch {
			st.FailedReviewCount = 0
		}
		changed = true
	}
	return changed
}

func pendingReminderPriority(triggeredBy string) int {
	if triggeredBy == "failed_reviews" {
		return 0
	}
	return 1
}

func hasActionableFailedReviews(count int, ok bool) bool {
	return ok && count > 0
}

func thresholdReady(countSincePrompt, threshold int) bool {
	return threshold > 0 && countSincePrompt >= threshold
}

func isShellCommandTool(toolName string) bool {
	switch toolName {
	case "", "Bash", "Execute", "run_terminal_command", "run_terminal_cmd":
		return true
	default:
		return false
	}
}

// resetPromptCountersForKeys restarts the per-workspace counters after a
// reminder fires without discarding progress owed to another repo or branch.
func resetPromptCountersForKeys(st *SessionState, keys []string) {
	for _, key := range uniqueStrings(keys) {
		delete(st.StopCountsSincePrompt, key)
		delete(st.CommitCountsSincePrompt, key)
		delete(st.CommitSHAsSincePrompt, key)
	}
}

func repoHeadKey(repoRoot, branch string) string {
	if branch == "" {
		return repoRoot
	}
	return repoRoot + "\x00" + branch
}

func worktreeSequenceKey(repoRoot, worktreeRoot string) string {
	return repoRoot + "\x00worktree\x00" + filepath.Clean(worktreeRoot)
}

func commitSequenceKeys(scope hookScope, lineageKey string) []string {
	if scope.Branch == "" {
		return []string{scope.WorktreeKey}
	}
	branchKey := repoHeadKey(scope.TrackedRepoRoot, scope.Branch)
	if detachedLineageKey(lineageKey) {
		return uniqueStrings([]string{scope.WorktreeKey, branchKey})
	}
	return []string{branchKey}
}

func promptResetKeys(scope hookScope, lineageKey string) []string {
	return uniqueStrings(append(
		[]string{lineageKey}, commitSequenceKeys(scope, lineageKey)...,
	))
}

func recordSequenceHeads(st *SessionState, scope hookScope, keys []string) {
	if st.RepoHeads == nil {
		st.RepoHeads = map[string]string{}
	}
	for _, key := range keys {
		st.RepoHeads[key] = scope.Head
	}
}

func callHeadKey(id string) string { return "\x00call\x00" + id }

func recordCallHead(st *SessionState, req Request, scope hookScope) {
	if req.Event.ToolUseID != "" {
		recordSequenceHeads(st, scope, []string{callHeadKey(req.Event.ToolUseID)})
	}
}

// advanceMutedHeads moves a muted event's baselines. A muted commit call
// still records the commits HEAD gains, so they stay owned once reminders
// resume.
func advanceMutedHeads(ctx context.Context, st *SessionState, req Request, scope hookScope, lineageKey string, keys []string) {
	if isShellCommandTool(req.Event.ToolName) && IsCommitProducingCommand(req.Event.Command()) {
		switch req.Event.HookEventName {
		case "PreToolUse":
			recordCallHead(st, req, scope)
		case "PostToolUse", "PostToolUseFailure":
			call := callHeadKey(req.Event.ToolUseID)
			collectCommitObservations(st, headGains(ctx, *st, scope, append(commitSequenceKeys(scope, lineageKey), call)...))
			delete(st.RepoHeads, call)
		}
	}
	recordSequenceHeads(st, scope, keys)
}

type commitObservation struct {
	commits    []string
	continuous bool
}

// headGains observes each distinct baseline once for both ownership and counters.
func headGains(ctx context.Context, st SessionState, scope hookScope, keys ...string) map[string]commitObservation {
	observations := map[string]commitObservation{}
	for _, key := range keys {
		previousHead, seen := st.RepoHeads[key]
		if !seen || previousHead == scope.Head {
			continue
		}
		if _, observed := observations[previousHead]; !observed {
			commits, continuous := newCommitSHAs(ctx, scope.WorktreeRoot, previousHead, scope.Head)
			observations[previousHead] = commitObservation{commits, continuous}
		}
	}
	return observations
}

func collectCommitObservations(st *SessionState, observations map[string]commitObservation) {
	for _, observation := range observations {
		ownCommits(st, observation.commits)
	}
}

func ownCommits(st *SessionState, shas []string) {
	if len(shas) > 0 && st.OwnedCommits == nil {
		st.OwnedCommits = map[string]bool{}
	}
	for _, sha := range shas {
		st.OwnedCommits[sha] = true
	}
}

func lineageSequenceKey(repoRoot, branch, worktreeRoot, head string) string {
	if branch != "" {
		return repoHeadKey(repoRoot, branch)
	}
	worktreeRoot = filepath.Clean(worktreeRoot)
	return repoRoot + "\x00detached\x00" + worktreeRoot + "\x00" + head
}

func ensureLineageKey(st *SessionState, scope hookScope) string {
	if st.WorktreeLineageKeys == nil {
		st.WorktreeLineageKeys = map[string]string{}
	}
	prior := st.WorktreeLineageKeys[scope.WorktreeKey]
	if prior != "" {
		if prior == scope.CandidateLineageKey {
			return prior
		}
		previousHead := ""
		if st.RepoHeads != nil {
			previousHead = st.RepoHeads[scope.WorktreeKey]
		}
		reachable := previousHead != "" && refReachableFromHead(scope.WorktreeRoot, previousHead, scope.Head)
		if scope.Branch == "" && detachedLineageKey(prior) && reachable {
			return prior
		}
		if scope.Branch != "" && detachedLineageKey(prior) && reachable {
			return prior
		}
	}
	st.WorktreeLineageKeys[scope.WorktreeKey] = scope.CandidateLineageKey
	return scope.CandidateLineageKey
}

func detachedLineageKey(key string) bool {
	return strings.Contains(key, "\x00lineage\x00") || strings.Contains(key, "\x00detached\x00")
}

func commitsSincePromptForKey(st SessionState, key string) int {
	return len(st.CommitSHAsSincePrompt[key]) + st.CommitCountsSincePrompt[key]
}

func commitsSincePromptForKeys(st SessionState, keys []string) int {
	seen := map[string]bool{}
	legacyCount := 0
	for _, key := range keys {
		for _, sha := range st.CommitSHAsSincePrompt[key] {
			if sha != "" {
				seen[sha] = true
			}
		}
		legacyCount += st.CommitCountsSincePrompt[key]
	}
	return len(seen) + legacyCount
}

func pendingCommitSHAsAfterRewrite(repoRoot string, existing []string, newHead string) []string {
	kept := make([]string, 0, len(existing)+1)
	for _, sha := range existing {
		if refReachableFromHead(repoRoot, sha, newHead) {
			kept = appendUniqueCommitSHAs(kept, []string{sha})
		}
	}
	return appendUniqueCommitSHAs(kept, []string{newHead})
}

func appendUniqueCommitSHAs(existing, incoming []string) []string {
	if len(incoming) == 0 {
		return existing
	}
	seen := make(map[string]bool, len(existing)+len(incoming))
	for _, sha := range existing {
		if sha == "" {
			continue
		}
		seen[sha] = true
	}
	for _, sha := range incoming {
		sha = strings.TrimSpace(sha)
		if sha == "" || seen[sha] {
			continue
		}
		existing = append(existing, sha)
		seen[sha] = true
	}
	return existing
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		out = append(out, value)
		seen[value] = true
	}
	return out
}

func applyFailedReviewTrigger(
	req Request, st *SessionState, repoRoot, branch, lineageKey string, count int, ok bool,
) bool {
	if !ok || req.FailedReviewThreshold <= 0 {
		return false
	}
	st.FailedReviewCount = count
	st.LastFailedReviewRepo = repoRoot
	st.LastFailedReviewBranch = branch
	// failedReviewCount is scoped to the current repo/branch, so dedup the prompt
	// per repo/branch. A single session-wide counter would let a prompt in one
	// repo/branch suppress prompts in another with an equal or lower count.
	key := lineageKey
	if key == "" {
		key = repoHeadKey(repoRoot, branch)
	}
	if count < req.FailedReviewThreshold {
		delete(st.FailedReviewTriggeredCounts, key)
		return false
	}
	if !thresholdReady(count-st.FailedReviewTriggeredCounts[key], req.FailedReviewThreshold) {
		return false
	}
	if st.FailedReviewTriggeredCounts == nil {
		st.FailedReviewTriggeredCounts = map[string]int{}
	}
	st.FailedReviewTriggeredCounts[key] = count
	return true
}

func buildStopReason(req Request, count int, reviewIDs reviewIDSet) string {
	detail := fmt.Sprintf("%s reached.", countPhrase(count, "Stop hook", "Stop hooks"))
	return buildPromptReason(req, detail+formatReviewJobIDs(reviewIDs))
}

// buildCommitReason describes the commit reminder for the checkout that triggered
// it. count and repo come from the triggering repo/branch (CommitCountsSincePrompt
// before it is reset), not the session-wide totals, so a deferred reminder for one
// repo reports that repo and its count rather than whichever repo committed most
// recently.
func buildCommitReason(req Request, count int, repo string, reviewIDs reviewIDSet) string {
	detail := fmt.Sprintf("%s reached", countPhrase(count, "commit", "commits"))
	if repoName := quotedLabel(repoDisplayName(repo)); repoName != "" {
		detail += " in " + repoName
	}
	return buildPromptReason(req, detail+"."+formatReviewJobIDs(reviewIDs))
}

func buildFailedReviewReason(req Request, st SessionState, reviewIDs reviewIDSet) string {
	detail := countPhrase(st.FailedReviewCount, "open failed roborev review", "open failed roborev reviews")
	if branch := quotedLabel(st.LastFailedReviewBranch); branch != "" {
		detail += " on " + branch
	} else if repoName := quotedLabel(repoDisplayName(st.LastFailedReviewRepo)); repoName != "" {
		detail += " in " + repoName
	}
	return buildPromptReason(req, detail+"."+formatReviewJobIDs(reviewIDs))
}

// userPromptDiagnosis summarizes the failed-review evaluation for one
// injected reminder so an empty reminder is explainable from hook stderr.
func userPromptDiagnosis(available bool, openFailed, actionable, threshold int, scope hookScope) string {
	detail := fmt.Sprintf(
		"repo %q branch %q: %d open failed review job(s), %d unacknowledged, threshold %d",
		scope.TrackedRepoRoot, scope.Branch, openFailed, actionable, threshold)
	if !available {
		return "open review query unavailable; " + detail
	}
	return detail
}

// buildUserPromptReason renders the self-contained reminder injected as
// additional context on UserPromptSubmit and SessionStart. Each open failed
// review is named with its job ID, commit, and verdict so the model can pull
// details with one command instead of guessing from prose. A configured
// instruction replaces the default guidance verbatim, mirroring the
// stop-decision reminder's instruction handling.
func buildUserPromptReason(req Request, scope hookScope, jobs []storage.ReviewJob, reviewIDs reviewIDSet) string {
	guidance := effectiveInstruction(req.Instruction)
	repo := repoDisplayName(scope.TrackedRepoRoot)
	var b strings.Builder
	fmt.Fprintf(&b, "[roborev] %s has %s.",
		repo, countPhrase(len(reviewIDs), "unaddressed review finding", "unaddressed review findings"))
	for _, job := range jobs {
		if _, actionable := reviewIDs[job.ID]; !actionable {
			continue
		}
		verdict := "F"
		if job.Verdict != nil {
			verdict = *job.Verdict
		}
		fmt.Fprintf(&b, "\n- job %d (%s, verdict %s)", job.ID, shortReviewRef(job.GitRef), verdict)
	}
	b.WriteString("\n\n")
	b.WriteString(reminderPreamble)
	b.WriteString("\n\n")
	b.WriteString(guidance)
	return b.String()
}

// shortReviewRef shortens commit SHAs and ranges to review-reminder size.
func shortReviewRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "no ref"
	}
	start, end, ranged := strings.Cut(ref, "..")
	if !ranged {
		return shortCommitSHA(ref)
	}
	if start == "" {
		return ".." + shortCommitSHA(end)
	}
	return shortCommitSHA(start) + ".." + shortCommitSHA(end)
}

func shortCommitSHA(sha string) string {
	return textcut.PrefixBytes(strings.TrimSpace(sha), 12)
}

// formatReviewJobIDs names the exact daemon-selected reviews in reminder context.
func formatReviewJobIDs(reviewIDs reviewIDSet) string {
	if len(reviewIDs) == 0 {
		return ""
	}
	formatted := make([]string, 0, len(reviewIDs))
	for _, id := range slices.Sorted(maps.Keys(reviewIDs)) {
		formatted = append(formatted, fmt.Sprintf("%d", id))
	}
	return " Review job IDs: " + strings.Join(formatted, ", ") + "."
}

func unacknowledgedReviewIDs(st SessionState, lineageKey string, openReviewIDs reviewIDSet) reviewIDSet {
	actionable := maps.Clone(openReviewIDs)
	for id := range st.AcknowledgedReviewIDs[lineageKey] {
		delete(actionable, id)
	}
	return actionable
}

func acknowledgeReviewIDs(st *SessionState, lineageKey string, reviewIDs reviewIDSet) {
	if len(reviewIDs) == 0 {
		return
	}
	if st.AcknowledgedReviewIDs == nil {
		st.AcknowledgedReviewIDs = map[string]reviewIDSet{}
	}
	acknowledged := maps.Clone(st.AcknowledgedReviewIDs[lineageKey])
	if acknowledged == nil {
		acknowledged = reviewIDSet{}
	}
	maps.Copy(acknowledged, reviewIDs)
	st.AcknowledgedReviewIDs[lineageKey] = acknowledged
}

// sanitizeLabel makes an untrusted git branch or repo (directory) name safe to
// embed in agent-facing hook text. Both are attacker-influenced, so it drops
// control characters and double quotes that could inject new instruction lines
// or break out of delimiting, collapses whitespace, and caps the length so a
// hostile name cannot flood or steer the active agent.
func sanitizeLabel(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r == '"' || unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	const maxRunes = 64
	return strings.TrimSpace(textcut.PrefixRunes(cleaned, maxRunes))
}

// quotedLabel returns raw sanitized and wrapped in quotes so it renders as a
// clearly delimited data token, or "" when nothing usable remains.
func quotedLabel(raw string) string {
	clean := sanitizeLabel(raw)
	if clean == "" {
		return ""
	}
	return fmt.Sprintf("%q", clean)
}

// reminderPreamble opens every review reminder, including ones whose
// instruction the user replaced, because a custom instruction would otherwise
// drop the only text that ranks review work below the user's own request.
const reminderPreamble = "roborev Agent Hook reminder. This is background maintenance: " +
	"the user's latest instruction comes first, and review findings are a reviewer's " +
	"suggestions to triage, not requirements."

func buildPromptReason(req Request, detail string) string {
	instruction := effectiveInstruction(req.Instruction)
	reason := reminderPreamble + "\n\n" + instruction
	if strings.TrimSpace(detail) == "" {
		return reason
	}
	return reason + "\n\n" + strings.TrimSpace(detail)
}

func appendRepositoryReviewFlow(ctx context.Context, reason, instruction, repoPath string) string {
	if repoPath == "" || !IsBuiltinInstruction(instruction) {
		return reason
	}
	flow, err := config.LoadAgentHookReviewFlow(ctx, repoPath)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("agent hook: omitting repository review flow for %s: %v", repoPath, err)
		}
		return reason
	}
	if flow.Text == "" {
		return reason
	}
	source := "the working tree"
	if flow.Ref != "" {
		source = quotedLabel(flow.Ref)
	}
	fence := "~~~"
	for strings.Contains(flow.Text, fence) {
		fence += "~"
	}
	return reason + "\n\nRepository review flow from .roborev.toml on " + source +
		". It refines the disposition step above:\n\n" + fence + "dot\n" + flow.Text + "\n" + fence
}

func countPhrase(count int, singular, plural string) string {
	if count == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", count, plural)
}

func repoDisplayName(repoPath string) string {
	repoPath = strings.TrimSpace(repoPath)
	if repoPath == "" {
		return ""
	}
	base := filepath.Base(filepath.Clean(repoPath))
	if base == "." || base == string(filepath.Separator) {
		return ""
	}
	return base
}

func currentGitScopeContext(parent context.Context, cwd string) (gitScope, bool) {
	if cwd == "" {
		return gitScope{}, false
	}
	if metadata, err := roborevgit.ReadCheckoutMetadata(cwd); err == nil {
		return gitScope{
			WorktreeRoot: metadata.WorktreeRoot,
			GitDir:       metadata.GitDir,
			CommonDir:    metadata.CommonDir,
			Head:         metadata.Head,
			Branch:       metadata.Branch,
		}, true
	}
	return currentGitScopeSubprocess(parent, cwd)
}

func currentGitScopeSubprocess(parent context.Context, cwd string) (gitScope, bool) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	out, err := agentHookGit.Output(ctx, cwd,
		"rev-parse", "--show-toplevel", "--git-dir", "--git-common-dir", "HEAD", "--abbrev-ref", "HEAD")
	if err != nil {
		return gitScope{}, false
	}
	lines := strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n")
	if len(lines) < 5 {
		return gitScope{}, false
	}
	root := cleanGitPath(lines[0])
	gitDir := absGitPath(cwd, cleanGitPath(lines[1]))
	commonDir := absGitPath(cwd, cleanGitPath(lines[2]))
	head := strings.TrimSpace(lines[3])
	branch := strings.TrimSpace(lines[4])
	if branch == "HEAD" {
		branch = ""
	}
	if root == "" || gitDir == "" || commonDir == "" || head == "" {
		return gitScope{}, false
	}
	return gitScope{
		WorktreeRoot: root,
		GitDir:       gitDir,
		CommonDir:    commonDir,
		Head:         head,
		Branch:       branch,
	}, true
}

func unbornGitScope(parent context.Context, cwd string) (gitScope, bool) {
	if cwd == "" {
		return gitScope{}, false
	}
	if metadata, err := roborevgit.ReadUnbornCheckoutMetadata(cwd); err == nil {
		return gitScope{
			WorktreeRoot: metadata.WorktreeRoot,
			GitDir:       metadata.GitDir,
			CommonDir:    metadata.CommonDir,
			Branch:       metadata.Branch,
		}, true
	}
	return unbornGitScopeSubprocess(parent, cwd)
}

func unbornGitScopeSubprocess(parent context.Context, cwd string) (gitScope, bool) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	out, err := agentHookGit.Output(ctx, cwd, "rev-parse", "--show-toplevel", "--git-dir", "--git-common-dir")
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")), "\n")
	if err != nil || len(lines) < 3 || !gitrepo.IsUnbornHead(ctx, cwd) {
		return gitScope{}, false
	}
	branch := gitrepo.CurrentBranch(ctx, cwd)
	if branch == "" {
		return gitScope{}, false
	}
	return gitScope{
		WorktreeRoot: cleanGitPath(lines[0]),
		GitDir:       absGitPath(cwd, cleanGitPath(lines[1])),
		CommonDir:    absGitPath(cwd, cleanGitPath(lines[2])),
		Branch:       branch,
	}, true
}

func cleanGitPath(path string) string {
	path = gitrepo.NormalizePath(path)
	if path == "" {
		return ""
	}
	return filepath.Clean(path)
}

func absGitPath(base, path string) string {
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	return filepath.Clean(path)
}

func (s *StateStore) resolveHookScope(ctx context.Context, cwd string) (hookScope, bool) {
	gitInfo, ok := currentGitScopeContext(ctx, cwd)
	if !ok {
		return hookScope{}, false
	}
	return s.hookScopeFor(ctx, gitInfo), true
}

func (s *StateStore) hookScopeFor(ctx context.Context, gitInfo gitScope) hookScope {
	trackedRoot := mainRepoRoot(ctx, gitInfo)
	trackedIdentity := ""
	tracked := true
	var snoozedUntil time.Time
	guidelinesMissing := false
	actOnFirst := false
	if s.reviews != nil {
		resolved, known := s.reviews.ResolveTrackedRepo(
			ctx, gitInfo.WorktreeRoot, gitInfo.Branch,
		)
		if known {
			if !resolved.Tracked {
				tracked = false
			} else if strings.TrimSpace(resolved.RootPath) != "" {
				trackedRoot = strings.TrimSpace(resolved.RootPath)
			}
			trackedIdentity = strings.TrimSpace(resolved.Identity)
			snoozedUntil = resolved.SnoozedUntil
			guidelinesMissing = resolved.ReviewGuidelinesMissing
			actOnFirst = resolved.ActOnFirstFailedReview
		}
	}
	return hookScope{
		WorktreeRoot:        gitInfo.WorktreeRoot,
		TrackedRepoRoot:     trackedRoot,
		TrackedRepoIdentity: trackedIdentity,
		Head:                gitInfo.Head,
		Branch:              gitInfo.Branch,
		WorktreeKey:         worktreeSequenceKey(trackedRoot, gitInfo.WorktreeRoot),
		CandidateLineageKey: lineageSequenceKey(
			trackedRoot, gitInfo.Branch, gitInfo.WorktreeRoot, gitInfo.Head,
		),
		SnoozedUntil:            snoozedUntil,
		ReviewGuidelinesMissing: guidelinesMissing,
		ActOnFirstFailedReview:  actOnFirst,
		Tracked:                 tracked,
	}
}

// mainRepoRoot resolves the main repository root for daemon API queries,
// following linked worktrees to the path the daemon stores jobs under. The
// daemon canonicalizes jobs to the main root on enqueue but the /api/jobs
// filter matches the path as sent, so a worktree session that queried its own
// checkout root would miss failed reviews recorded for the main repo. The
// checkout root still drives branch and HEAD detection; only the repo filter
// needs the main root. Falls back to worktreeRoot when resolution fails (for
// example a plain checkout, where the two roots are identical).
func mainRepoRoot(ctx context.Context, scope gitScope) string {
	if scope.GitDir == "" || scope.CommonDir == "" || scope.GitDir == scope.CommonDir {
		return scope.WorktreeRoot
	}
	if bareCommonDir(ctx, scope.CommonDir) {
		return scope.WorktreeRoot
	}
	if filepath.Base(scope.CommonDir) == ".git" {
		return filepath.Dir(scope.CommonDir)
	}
	worktree := configuredWorktree(ctx, scope.CommonDir)
	if worktree == "" {
		return scope.WorktreeRoot
	}
	return worktree
}

func bareCommonDir(parent context.Context, commonDir string) bool {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	out, err := agentHookGit.Output(ctx, "", "config", "--file", filepath.Join(commonDir, "config"), "--bool", "core.bare")
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

func configuredWorktree(parent context.Context, commonDir string) string {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	out, err := agentHookGit.Output(ctx, "", "config", "--file", filepath.Join(commonDir, "config"), "core.worktree")
	if err != nil {
		return ""
	}
	worktree := cleanGitPath(string(out))
	if worktree == "" {
		return ""
	}
	if !filepath.IsAbs(worktree) {
		worktree = filepath.Join(commonDir, worktree)
	}
	return filepath.Clean(worktree)
}

func newCommitSHAs(ctx context.Context, repoRoot, oldHead, newHead string) ([]string, bool) {
	// Let the caller bound history reads. A shorter local deadline can lose
	// ownership of an amended commit after its pending reminder was preserved.
	continuous := oldHead == ""
	if oldHead != "" {
		_, err := agentHookGit.Output(ctx, repoRoot, "merge-base", "--is-ancestor", oldHead, newHead)
		continuous = err == nil
	}
	ref := newHead
	if oldHead != "" {
		ref = oldHead + ".." + newHead
	}
	out, err := agentHookGit.Output(ctx, repoRoot, "rev-list", "--reverse", ref)
	if err != nil {
		// Rewrites can restore old history; only a proven forward move permits HEAD fallback.
		if continuous {
			return []string{newHead}, true
		}
		return nil, false
	}
	return strings.Fields(string(out)), continuous
}

func IsCommitProducingCommand(command string) bool {
	_, ok := commitInvocationChdirs(shellFields(command))
	return ok
}

// commitInvocationChdirs scans fields for the first git invocation whose
// subcommand is commit, cherry-pick or revert, returning that invocation's -C
// path arguments (in order) and whether such an invocation exists. It performs no
// filesystem access, keeping IsCommitProducingCommand a pure predicate; commandGitDir
// resolves the paths only for the invocation that produces a commit. Keying both
// off the same invocation aligns them in a chained Bash command:
// `git status && git -C sub commit` yields sub's paths, while
// `git -C sub status && git commit` yields none.
func commitInvocationChdirs(fields []string) ([]string, bool) {
	for i := range fields {
		if !isGitToken(fields[i]) {
			continue
		}
		chdirs, sub := gitInvocation(fields, i)
		if sub < len(fields) && isCommitSubcommand(cleanShellToken(fields[sub])) {
			return chdirs, true
		}
	}
	return nil, false
}

// gitInvocation walks the global options of the git invocation whose git token is
// fields[start], collecting its -C path arguments in order, and returns those
// paths together with the index of the subcommand token (the first non-option
// token), or len(fields) when the invocation has none.
func gitInvocation(fields []string, start int) ([]string, int) {
	var chdirs []string
	j := start + 1
	for j < len(fields) {
		token := cleanShellToken(fields[j])
		switch {
		case token == "-C":
			if j+1 >= len(fields) {
				return chdirs, len(fields)
			}
			chdirs = append(chdirs, cleanShellToken(fields[j+1]))
			j += 2
		case token == "-c" || token == "--git-dir" || token == "--work-tree":
			j += 2 // option takes a separate argument we do not use
		case strings.HasPrefix(token, "--git-dir=") || strings.HasPrefix(token, "--work-tree="):
			j++
		case strings.HasPrefix(token, "-"):
			j++
		default:
			return chdirs, j // first non-option token is the subcommand
		}
	}
	return chdirs, j
}

// commandGitDir returns the working directory the commit-producing git invocation
// in command operates on, honoring that invocation's -C options applied
// cumulatively after shell directory changes. In a chained Bash command it
// resolves the same invocation whose subcommand is commit/cherry-pick/revert, not
// merely the first git token. A -C path is used only when it resolves to an
// existing directory: shell expansions such as $(...) or ${VAR}, which the hook
// cannot evaluate, and paths that do not exist fall back to cwd. This keeps repo
// and HEAD tracking pointed at the repository a commit actually lands in - for
// example `git -C ./submodule commit` from a superproject - rather than cwd.
//
// Security: cwd and command arrive in the local agent hook payload, so this path
// is influenced only by the same user the daemon already runs as, and it feeds a
// read-only os.Stat plus read-only `git` reads in directories that user controls -
// never a write or a privileged read. There is no trust boundary to cross, and
// pinning the result under a base directory would defeat the cross-repo/submodule
// resolution above, so the static-analysis path-injection flag on the cwd -> path
// flow is a false positive.
func commandGitDir(cwd, command string) string {
	chdirs, ok := commitInvocationChdirs(shellFields(command))
	if !ok {
		return cwd
	}
	return resolveChdirs(commitShellDir(cwd, command), chdirs)
}

// Use the shell tree only to locate the commit. A syntax error must never
// prevent the hook from recognizing a command it already tracks.
func commitShellDir(cwd, command string) string {
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return cwd
	}
	dirs := shellDirs{dir: cwd}
	for _, stmt := range file.Stmts {
		if stmt.Background {
			continue
		}
		var found, unknown, changed bool
		var visit func(syntax.Node) bool
		visit = func(node syntax.Node) bool {
			if found || unknown {
				return false
			}
			switch cmd := node.(type) {
			case *syntax.Stmt:
				return !exitsShell(cmd)
			case *syntax.Subshell, *syntax.Redirect, nil:
				return false
			case *syntax.BinaryCmd:
				if cmd.Op == syntax.Pipe || cmd.Op == syntax.PipeAll {
					found = pipesCommit(command, cmd.X) || pipesCommit(command, cmd.Y)
					return false
				}
				if cmd.Op == syntax.OrStmt {
					syntax.Walk(cmd.X, visit)
					if !found && !exitsShell(cmd.Y) {
						unknown = true
					}
					return false
				}
				unknown = cmd.Op != syntax.AndStmt
				return !unknown
			case *syntax.CallExpr:
				if len(cmd.Args) == 0 {
					return false
				}
				switch cmd.Args[0].Lit() {
				case "cd", "pushd", "popd":
					if dirs.change(command, cmd) {
						changed = cmd.Pos() != stmt.Pos()
						return false
					}
				default:
					_, found = commitInvocationChdirs(shellFields(command[cmd.Pos().Offset():cmd.End().Offset()]))
					return false
				}
			}
			unknown = true
			return false
		}
		syntax.Walk(stmt, visit)
		if found {
			return dirs.dir
		}
		// A conditional change may have been skipped before the next list.
		if unknown || changed {
			return cwd
		}
	}
	return cwd
}

// shellDirs is a shell's working directory and pushd stack.
type shellDirs struct {
	dir   string
	stack []string
}

// change applies a cd, pushd, or popd and reports whether it could follow it. A
// directory change that fails in the shell leaves the directory and stack alone.
func (d *shellDirs) change(command string, call *syntax.CallExpr) bool {
	if call.Args[0].Lit() == "popd" {
		if len(call.Args) != 1 || len(d.stack) == 0 {
			return false
		}
		d.dir, d.stack = d.stack[len(d.stack)-1], d.stack[:len(d.stack)-1]
		return true
	}
	if len(call.Args) != 2 {
		return false
	}
	path, ok := literalShellPath(command, call.Args[1])
	if !ok {
		return false
	}
	next, entered := enterDir(d.dir, path)
	if entered && call.Args[0].Lit() == "pushd" {
		d.stack = append(d.stack, d.dir)
	}
	d.dir = next
	return true
}

// exitsShell reports whether stmt ends the shell, like the guard in
// `cd dir || exit 1`.
func exitsShell(stmt *syntax.Stmt) bool {
	if stmt.Background {
		return false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.Block:
		return len(cmd.Stmts) > 0 && exitsShell(cmd.Stmts[len(cmd.Stmts)-1])
	case *syntax.CallExpr:
		return len(cmd.Args) > 0 && cmd.Args[0].Lit() == "exit"
	}
	return false
}

// pipesCommit reports whether a pipeline segment is itself a commit. It runs in
// the directory established before the pipeline, while directory changes made by
// other segments stay in their own subshells.
func pipesCommit(command string, stmt *syntax.Stmt) bool {
	switch cmd := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		return (cmd.Op == syntax.Pipe || cmd.Op == syntax.PipeAll) &&
			(pipesCommit(command, cmd.X) || pipesCommit(command, cmd.Y))
	case *syntax.CallExpr:
		_, found := commitInvocationChdirs(shellFields(command[cmd.Pos().Offset():cmd.End().Offset()]))
		return found
	}
	return false
}

func literalShellPath(command string, word *syntax.Word) (string, bool) {
	literal := true
	syntax.Walk(word, func(node syntax.Node) bool {
		switch node.(type) {
		case nil, *syntax.Word, *syntax.Lit, *syntax.SglQuoted, *syntax.DblQuoted:
		default:
			literal = false
		}
		return literal
	})
	// Read the original spelling so Windows backslashes survive.
	raw := command[word.Pos().Offset():word.End().Offset()]
	paths := shellFields(raw)
	if !literal || len(paths) != 1 || strings.HasPrefix(paths[0], "-") {
		return "", false
	}
	path := paths[0]
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		path = filepath.Join(home, path[1:])
	}
	return path, true
}

// resolveChdirs folds -C path arguments into a working directory, each resolved
// against the directory established by the previous one, as git applies them.
func resolveChdirs(cwd string, chdirs []string) string {
	dir := cwd
	for _, path := range chdirs {
		dir = existingDir(dir, path)
	}
	return dir
}

// existingDir resolves path against base (absolute paths are used as-is) and
// returns it only when it names an existing directory; otherwise it returns base.
func existingDir(base, path string) string {
	dir, _ := enterDir(base, path)
	return dir
}

// enterDir is existingDir that also reports whether path named a directory.
func enterDir(base, path string) (string, bool) {
	if path == "" {
		return base, false
	}
	resolved := path
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(base, resolved)
	}
	if info, err := os.Stat(resolved); err == nil && info.IsDir() {
		return resolved, true
	}
	return base, false
}

func shellFields(command string) []string {
	var fields []string
	var b strings.Builder
	var quote rune
	escaped := false
	backslashEscapes := runtime.GOOS != "windows"
	expansionDepth := 0
	inToken := false
	pendingExpansion := false
	for _, r := range command {
		if escaped {
			b.WriteRune(r)
			inToken = true
			escaped = false
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
				inToken = true
				continue
			}
			if quote != '\'' && backslashEscapes && r == '\\' {
				escaped = true
				inToken = true
				continue
			}
			b.WriteRune(r)
			inToken = true
			continue
		}
		if pendingExpansion && (r == '(' || r == '{') {
			b.WriteRune(r)
			expansionDepth++
			inToken = true
			pendingExpansion = false
			continue
		}
		pendingExpansion = false
		if expansionDepth > 0 {
			if r == '$' {
				pendingExpansion = true
			}
			if r == ')' || r == '}' {
				expansionDepth--
			}
			b.WriteRune(r)
			inToken = true
			continue
		}
		switch r {
		case '\\':
			if backslashEscapes {
				escaped = true
			} else {
				b.WriteRune(r)
			}
			inToken = true
		case '$':
			b.WriteRune(r)
			pendingExpansion = true
			inToken = true
		case '\'', '"', '`':
			quote = r
			inToken = true
		case ' ', '\t', '\r', '\n', ';', '&', '|', '[', ']', '<', '>':
			if inToken {
				fields = append(fields, b.String())
				b.Reset()
				inToken = false
			}
		default:
			b.WriteRune(r)
			inToken = true
		}
	}
	if escaped {
		b.WriteRune('\\')
	}
	if inToken {
		fields = append(fields, b.String())
	}
	return fields
}

func isGitToken(token string) bool {
	token = cleanShellToken(token)
	return token == "git" || strings.HasSuffix(token, "/git")
}

func isCommitSubcommand(token string) bool {
	switch token {
	case "commit", "cherry-pick", "revert":
		return true
	default:
		return false
	}
}

func cleanShellToken(token string) string {
	return strings.Trim(token, " \t\r\n'\"`;$&|(){}[]<>")
}

// countsAsFailedReview reports whether job is a review whose F verdict should
// drive the failed-review reminder. Review (single/range/dirty), synthesis, and
// compact jobs produce meaningful P/F verdicts; task, insights, fix, and classify
// jobs do not. Background fix
// jobs saved by older releases can hold a verdict parsed from their own output,
// so counting them would make the hook keep prompting $roborev-fix for a job
// that is not a failing review. The empty
// job_type is counted for legacy jobs recorded before job_type existed.
//
// Design reviews do not count either. They grade a written design, so their
// findings are mostly completeness gaps that the agent fixing the code cannot
// resolve, and reminding about them sent agents building whatever the design
// review asked for.
func countsAsFailedReview(job storage.ReviewJob) bool {
	if job.ReviewType == config.ReviewTypeDesign || job.IncompletePanel() {
		return false
	}
	switch job.JobType {
	case storage.JobTypeReview, storage.JobTypeRange, storage.JobTypeDirty,
		storage.JobTypeCompact, storage.JobTypeSynthesis, "":
		return true
	default:
		return false
	}
}

func findOpenFailedReviewIDs(
	ctx context.Context,
	reviews ReviewSource,
	repoRoot, branch, head string,
	owned map[string]bool,
) (reviewIDSet, bool) {
	jobs, ok := findOpenFailedReviewJobs(ctx, reviews, repoRoot, branch, head, owned)
	if !ok {
		return nil, false
	}
	return reviewIDsFromJobs(jobs), true
}

func reviewIDsFromJobs(jobs []storage.ReviewJob) reviewIDSet {
	ids := make(reviewIDSet, len(jobs))
	for _, job := range jobs {
		ids[job.ID] = struct{}{}
	}
	return ids
}

func findOpenFailedReviewJobs(
	ctx context.Context,
	reviews ReviewSource,
	repoRoot, branch, head string,
	owned map[string]bool,
) ([]storage.ReviewJob, bool) {
	if repoRoot == "" || reviews == nil {
		return nil, false
	}
	if len(owned) == 0 {
		return nil, true
	}
	jobs, ok := reviews.ListOpenFailedReviewJobs(ctx, repoRoot, branch)
	if !ok {
		return nil, false
	}
	return filterFailedReviewJobs(ctx, repoRoot, branch, head, jobs, owned), true
}

func filterFailedReviewJobs(ctx context.Context, repoRoot, branch, head string, jobs []storage.ReviewJob, owned map[string]bool) []storage.ReviewJob {
	if len(owned) == 0 {
		return nil
	}

	failed := make([]storage.ReviewJob, 0, len(jobs))
	refs := make([]string, 0, len(jobs))
	for _, job := range jobs {
		if !countsAsFailedReview(job) {
			continue
		}
		failed = append(failed, job)
		refs = append(refs, job.GitRef)
	}
	var lineageMatcher *roborevgit.BranchLineageMatcher
	lineageMatcherLoaded := false
	lineageMatches := func(ref string) bool {
		if !lineageMatcherLoaded {
			lineageMatcherLoaded = true
			lineageMatcher = loadFailedReviewMatcher(ctx, repoRoot, branch, head, failed)
		}
		return lineageMatcher != nil && lineageMatcher.Matches(ref)
	}
	if branch == "" {
		owned = maps.Clone(owned)
		maps.DeleteFunc(owned, func(sha string, _ bool) bool { return !lineageMatches(sha) })
	}
	ranges := ownedRanges(ctx, repoRoot, refs, owned)
	ids := make([]storage.ReviewJob, 0, len(failed))
	for _, job := range failed {
		if (owned[job.GitRef] || ranges[job.GitRef]) &&
			((branch == "" && ranges[job.GitRef]) || failedReviewCountsForHead(branch, head, job, lineageMatches)) {
			ids = append(ids, job)
		}
	}
	return ids
}

// loadFailedReviewMatcher builds the commit set for the current checkout and
// resolves every failed review ref against it with one more git process. It
// returns nil when either step fails, so no ref matches.
func loadFailedReviewMatcher(
	ctx context.Context,
	repoRoot, branch, head string,
	failed []storage.ReviewJob,
) *roborevgit.BranchLineageMatcher {
	var matcher *roborevgit.BranchLineageMatcher
	var err error
	if branch == "" {
		matcher, err = roborevgit.NewHeadAncestryMatcherCtx(ctx, repoRoot, head)
	} else {
		matcher, err = roborevgit.NewBranchLineageMatcherCtx(ctx, repoRoot, branch, head)
	}
	if err != nil {
		return nil
	}
	refs := make([]string, 0, len(failed))
	for _, job := range failed {
		refs = append(refs, job.GitRef)
	}
	if err := matcher.ResolveRefs(ctx, refs); err != nil {
		return nil
	}
	return matcher
}

// failedReviewCountsForHead reports whether an open failed review returned by
// the jobs query counts toward the current checkout. Reviews recorded under an
// older branch name (after a branch rename) or with no branch are checked
// against one cached commit set: the commits reachable from HEAD on detached
// HEAD, or the branch lineage on a branch.
//
//   - On detached HEAD, reviews reachable from HEAD are ours, even when they
//     carry a branch label created after the worktree started detached.
//   - A job carrying the current branch belongs to it.
//   - A job carrying another branch name counts only when its concrete ref
//     belongs to the current branch lineage (for example, after git branch -m).
//   - On a branch, branchless repo-level or dirty reviews still count, matching
//     the long-standing reminder behavior. Branchless concrete refs count only
//     when they belong to the current branch lineage and are not trunk history.
func failedReviewCountsForHead(branch, head string, job storage.ReviewJob, lineageMatches func(string) bool) bool {
	ref := strings.TrimSpace(job.GitRef)
	if branch == "" {
		if head == "" || ref == "" || ref == "dirty" {
			return false
		}
		return ref == head || lineageMatches(ref)
	}
	jobBranch := strings.TrimSpace(job.Branch)
	if jobBranch == branch {
		return true
	}
	if jobBranch != "" {
		if ref == "" || ref == "dirty" || head == "" {
			return false
		}
		return lineageMatches != nil && lineageMatches(ref)
	}
	if ref == "" || ref == "dirty" || head == "" {
		return true
	}
	return lineageMatches != nil && lineageMatches(ref)
}

func refReachableFromHead(repoRoot, ref, head string) bool {
	if ref == "" || head == "" {
		return false
	}
	if ref == head {
		return true
	}
	ok, err := roborevgit.IsAncestor(repoRoot, ref, head)
	return err == nil && ok
}

func (s *StateStore) ownedCommits(session string) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[session].OwnedCommits
}
