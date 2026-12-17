package storage

import (
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/pkg/structuredreview"
)

func kataOutcomeFixture(t *testing.T) (*DB, *FindingStats, FindingKataReview) {
	t.Helper()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	repo := createRepo(t, db, "/tmp/outcome-repo")
	findingStatsReview(t, db, repo.ID, JobTypeReview, []structuredreview.Finding{{Severity: "high", Problem: "optional operation can fail", Fix: "retry"}})
	stats, err := db.GetFindingStats(t.Context(), SummaryOptions{}, "severity")
	require.NoError(t, err)
	assert.Nil(t, stats.Kata, "Kata coverage stays nil until Kata enrichment runs")
	sources := stats.KataSources()
	require.Len(t, sources, 1)
	return db, stats, FindingKataReview{
		Source:   sources[0],
		Complete: true,
		Findings: []FindingKataFinding{{
			Index:        0,
			RootUID:      "root-a",
			VersionValid: true,
			Replies:      []FindingKataReply{kataOutcomeReply("reply-a", "refute", "risk-accepted")},
		}},
	}
}

func TestFindingKataNamedSyncAcknowledgment(t *testing.T) {
	t.Parallel()
	db, _, input := kataOutcomeFixture(t)
	ctx := t.Context()
	_, err := db.ExecContext(ctx, `UPDATE review_jobs SET sync_target='example' WHERE id=?`, input.Source.JobID)
	require.NoError(t, err)
	var jobUUID, reviewUUID uuid.UUID
	var jobRevision, reviewRevision string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT j.uuid, `+jobRevisionSQL+`, r.uuid, `+reviewRevisionSQL+` FROM review_jobs j JOIN reviews r ON r.job_id=j.id WHERE j.id=?`, input.Source.JobID).Scan(&jobUUID, &jobRevision, &reviewUUID, &reviewRevision))
	check := func(want bool) {
		t.Helper()
		stats, err := db.GetFindingStats(ctx, SummaryOptions{}, "severity")
		require.NoError(t, err)
		sources := stats.KataSources()
		require.Len(t, sources, 1)
		assert.Equal(t, want, sources[0].Synced)
	}
	check(false)
	require.NoError(t, db.acknowledgeTarget(ctx, "example", "database", "job", []targetAck{{jobUUID, jobRevision}}))
	check(true)
	_, err = db.ExecContext(ctx, `DELETE FROM sync_target_acks WHERE record_type='job'`)
	require.NoError(t, err)
	require.NoError(t, db.acknowledgeTarget(ctx, "example", "database", "review", []targetAck{{reviewUUID, reviewRevision}}))
	check(true)
}

func kataOutcomeReply(uid, kind, reason string) FindingKataReply {
	state := "explicit"
	if kind != "refute" || reason == "unspecified" {
		state = "absent"
	}
	return FindingKataReply{
		UID:           uid,
		TargetUID:     "root-a",
		Author:        "reviewer",
		Teammate:      "worker",
		Kind:          kind,
		CreatedAt:     time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC),
		Reason:        reason,
		ReasonState:   state,
		Evidence:      strings.Repeat("界", 40),
		EvidenceValid: true,
	}
}

func TestFindingKataReasonsAndAssertions(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		reason string
		want   RefuteReasonCounts
	}{
		{"false-positive", RefuteReasonCounts{FalsePositive: 1}},
		{"spurious", RefuteReasonCounts{Spurious: 1}},
		{"risk-accepted", RefuteReasonCounts{RiskAccepted: 1}},
		{"unspecified", RefuteReasonCounts{Unspecified: 1, Absent: 1}},
	} {
		t.Run("reason/"+tc.reason, func(t *testing.T) {
			_, stats, input := kataOutcomeFixture(t)
			input.Findings[0].Replies[0] = kataOutcomeReply("reply-a", "refute", tc.reason)
			stats.ApplyKata([]FindingKataReview{input})
			a := assert.New(t)
			require.NotNil(t, stats.Kata)
			a.Equal(1, stats.Total.Refuted)
			a.Equal(tc.want, stats.Total.RefuteReasons)
			a.Equal(tc.want, stats.Rows[0].RefuteReasons)
			a.Equal(1, stats.Total.RefuteReasons.Total())
			a.Equal(tc.reason, stats.Evidence[0].Reason)
			a.Equal("K", stats.Evidence[0].Tier)
		})
	}

	editedAt := time.Date(2026, 10, 21, 1, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name               string
		change             func(*FindingKataReview)
		outcome, state     string
		invalid, conflicts int
	}{
		{"invalid evidence flag", func(r *FindingKataReview) {
			r.Findings[0].Replies[0].EvidenceValid = false
		}, "unlabeled", "invalid", 1, 0},
		{"edited newest invalid blocks older K", func(r *FindingKataReview) {
			n := kataOutcomeReply("reply-z", "refute", "spurious")
			n.EvidenceValid = false
			n.EditedAt = &editedAt
			r.Findings[0].Replies = append(r.Findings[0].Replies, n)
		}, "unlabeled", "invalid", 1, 0},
		{"nested and ordinary replies ignored", func(r *FindingKataReview) {
			nested := kataOutcomeReply("nested", "confirm", "")
			nested.Author = "nested-author"
			nested.TargetUID = "reply-a"
			plain := kataOutcomeReply("plain", "reply", "")
			plain.Author = "plain-author"
			r.Findings[0].Replies = append(r.Findings[0].Replies, nested, plain)
		}, "refuted", "explicit", 0, 0},
		{"mixed kinds conflict", func(r *FindingKataReview) {
			n := kataOutcomeReply("reply-b", "confirm", "")
			n.Author = "another"
			r.Findings[0].Replies = append(r.Findings[0].Replies, n)
		}, "unlabeled", "conflicting", 0, 1},
		{"mixed reasons stay refuted with conflicting coverage", func(r *FindingKataReview) {
			n := kataOutcomeReply("reply-b", "refute", "spurious")
			n.Author = "another"
			r.Findings[0].Replies = append(r.Findings[0].Replies, n)
		}, "refuted", "conflicting", 0, 1},
		{"different teammates are distinct actors", func(r *FindingKataReview) {
			n := kataOutcomeReply("reply-b", "confirm", "")
			n.Teammate = "other-worker"
			r.Findings[0].Replies = append(r.Findings[0].Replies, n)
		}, "unlabeled", "conflicting", 0, 1},
		{"supersede excludes finding", func(r *FindingKataReview) {
			r.Findings[0].Replies[0] = kataOutcomeReply("reply-a", "supersede", "")
		}, "superseded", "absent", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stats, input := kataOutcomeFixture(t)
			tc.change(&input)
			stats.ApplyKata([]FindingKataReview{input})
			a := assert.New(t)
			a.Equal(tc.outcome, stats.Evidence[0].Outcome)
			a.Equal(tc.state, stats.Evidence[0].ReasonState)
			a.Equal(tc.invalid, stats.Kata.Invalid)
			a.Equal(tc.conflicts, stats.Kata.Conflicting)
			a.Equal(stats.Total.Refuted, stats.Total.RefuteReasons.Total())
		})
	}
}

func TestFindingKataFallbackAndRebuttalPreservation(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"unavailable", "incomplete", "stale", "unmapped", "no assertions"} {
		t.Run(mode, func(t *testing.T) {
			db, stats, input := kataOutcomeFixture(t)
			parent := stats.Evidence[0]
			statsLabel(t, db, parent.JobID, parent.ReviewUUID, "optional operation can fail", "refuted", "2026-10-20 12:00:00")
			stats, err := db.GetFindingStats(t.Context(), SummaryOptions{}, "severity")
			require.NoError(t, err)
			switch mode {
			case "unavailable":
				input.Unavailable = true
			case "incomplete":
				input.Complete = false
			case "stale":
				input.Findings[0].VersionValid = false
			case "unmapped":
				input.Findings = nil
			case "no assertions":
				input.Findings[0].Replies = nil
			}
			stats.ApplyKata([]FindingKataReview{input})
			assert.Equal(t, "R", stats.Evidence[0].Tier)
			assert.Equal(t, 1, stats.Total.RefuteReasons.Unspecified)
			assert.Equal(t, 1, stats.Total.RefuteReasons.Absent)
		})
	}

	t.Run("invalid current K edit cannot fall back to confirmed R", func(t *testing.T) {
		db, stats, input := kataOutcomeFixture(t)
		e := stats.Evidence[0]
		statsLabel(t, db, e.JobID, e.ReviewUUID, "optional operation can fail", "confirmed", "2026-10-20 12:00:00")
		stats, err := db.GetFindingStats(t.Context(), SummaryOptions{}, "severity")
		require.NoError(t, err)
		input.Findings[0].Replies[0].EvidenceValid = false
		stats.ApplyKata([]FindingKataReview{input})
		assert.Equal(t, "unlabeled", stats.Evidence[0].Outcome)
		assert.Equal(t, "confirmed", stats.Evidence[0].ROutcome)
		assert.Equal(t, "verified evidence", stats.Evidence[0].RExplanation)
		assert.Equal(t, 1, stats.Kata.Invalid)
	})
}

func TestFindingKataSnapshotCutoffAndPostCutoffEdits(t *testing.T) {
	t.Parallel()

	cutoff := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)

	t.Run("reply created after cutoff is excluded", func(t *testing.T) {
		db, stats, input := kataOutcomeFixture(t)
		parent := stats.Evidence[0]
		statsLabel(t, db, parent.JobID, parent.ReviewUUID, "optional operation can fail", "confirmed", "2026-10-20 12:00:00")
		stats, err := db.GetFindingStats(t.Context(), SummaryOptions{AsOf: cutoff}, "severity")
		require.NoError(t, err)
		input.Source = stats.KataSources()[0]
		input.Findings[0].Replies[0].CreatedAt = cutoff.Add(time.Second)

		stats.ApplyKata([]FindingKataReview{input})
		assert.Equal(t, "confirmed", stats.Evidence[0].Outcome)
		assert.Equal(t, "R", stats.Evidence[0].Tier)
		assert.Equal(t, 0, stats.Kata.Labeled)
		assert.Equal(t, 1, stats.Kata.Readable)
	})

	t.Run("active assertion edited after cutoff falls back to R and marks unavailable", func(t *testing.T) {
		db, stats, input := kataOutcomeFixture(t)
		parent := stats.Evidence[0]
		statsLabel(t, db, parent.JobID, parent.ReviewUUID, "optional operation can fail", "confirmed", "2026-10-20 12:00:00")
		stats, err := db.GetFindingStats(t.Context(), SummaryOptions{AsOf: cutoff}, "severity")
		require.NoError(t, err)
		input.Source = stats.KataSources()[0]
		input.Findings[0].Replies[0].CreatedAt = cutoff.Add(-time.Hour)
		editedAfter := cutoff.Add(time.Minute)
		input.Findings[0].Replies[0].EditedAt = &editedAfter

		stats.ApplyKata([]FindingKataReview{input})
		a := assert.New(t)
		a.Equal("confirmed", stats.Evidence[0].Outcome)
		a.Equal("R", stats.Evidence[0].Tier)
		a.Equal("unavailable", stats.Kata.State)
		a.Equal(1, stats.Kata.Unavailable)
		a.Equal(0, stats.Kata.Readable)
		a.Equal(1, stats.Kata.Edited)
	})

	t.Run("active assertion edited before cutoff stays readable", func(t *testing.T) {
		db, _, input := kataOutcomeFixture(t)
		stats, err := db.GetFindingStats(t.Context(), SummaryOptions{AsOf: cutoff}, "severity")
		require.NoError(t, err)
		input.Source = stats.KataSources()[0]
		input.Findings[0].Replies[0].CreatedAt = cutoff.Add(-2 * time.Hour)
		editedBefore := cutoff.Add(-time.Minute)
		input.Findings[0].Replies[0].EditedAt = &editedBefore

		stats.ApplyKata([]FindingKataReview{input})
		assert.Equal(t, "refuted", stats.Evidence[0].Outcome)
		assert.Equal(t, "available", stats.Kata.State)
		assert.Equal(t, 1, stats.Kata.Readable)
		assert.Equal(t, 1, stats.Kata.Edited)
	})

	t.Run("finding root created after cutoff is excluded as unmapped", func(t *testing.T) {
		db, _, input := kataOutcomeFixture(t)
		stats, err := db.GetFindingStats(t.Context(), SummaryOptions{AsOf: cutoff}, "severity")
		require.NoError(t, err)
		input.Source = stats.KataSources()[0]
		input.Findings[0].CreatedAt = cutoff.Add(time.Minute)

		stats.ApplyKata([]FindingKataReview{input})
		assert.Equal(t, "unlabeled", stats.Evidence[0].Outcome)
		assert.Equal(t, 1, stats.Kata.Unmapped)
		assert.Zero(t, stats.Kata.Mapped)
		assert.Zero(t, stats.Kata.Unavailable)
	})

	t.Run("finding root edited after cutoff marks finding unavailable and falls back to R", func(t *testing.T) {
		db, stats, input := kataOutcomeFixture(t)
		parent := stats.Evidence[0]
		statsLabel(t, db, parent.JobID, parent.ReviewUUID, "optional operation can fail", "confirmed", "2026-10-20 12:00:00")
		stats, err := db.GetFindingStats(t.Context(), SummaryOptions{AsOf: cutoff}, "severity")
		require.NoError(t, err)
		input.Source = stats.KataSources()[0]
		input.Findings[0].CreatedAt = cutoff.Add(-2 * time.Hour)
		editedAfter := cutoff.Add(time.Minute)
		input.Findings[0].EditedAt = &editedAfter
		input.Findings[0].Replies[0].CreatedAt = cutoff.Add(-time.Hour)

		stats.ApplyKata([]FindingKataReview{input})
		a := assert.New(t)
		a.Equal("confirmed", stats.Evidence[0].Outcome)
		a.Equal("R", stats.Evidence[0].Tier)
		a.Equal("unavailable", stats.Kata.State)
		a.Equal(1, stats.Kata.Unavailable)
		a.Equal(1, stats.Kata.Edited)
		a.Zero(stats.Kata.Readable)
	})
}

func TestFindingKataWithdrawnAssertions(t *testing.T) {
	t.Parallel()

	cutoff := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)

	t.Run("same participant withdraws refute via supersede targeting reply", func(t *testing.T) {
		_, stats, input := kataOutcomeFixture(t)
		withdraw := kataOutcomeReply("withdraw-1", "supersede", "")
		withdraw.TargetUID = "reply-a"
		withdraw.CreatedAt = cutoff.Add(-time.Minute)
		input.Findings[0].Replies = append(input.Findings[0].Replies, withdraw)

		stats.ApplyKata([]FindingKataReview{input})
		assert.Equal(t, "unlabeled", stats.Evidence[0].Outcome)
		assert.Empty(t, stats.Evidence[0].Tier)
		assert.Zero(t, stats.Total.Refuted)
		assert.Zero(t, stats.Total.RefuteReasons.Total())
		assert.Zero(t, stats.Kata.Labeled)
	})

	t.Run("different participant cannot withdraw another participant's refute", func(t *testing.T) {
		_, stats, input := kataOutcomeFixture(t)
		withdraw := kataOutcomeReply("withdraw-other", "supersede", "")
		withdraw.Author = "someone-else"
		withdraw.TargetUID = "reply-a"
		input.Findings[0].Replies = append(input.Findings[0].Replies, withdraw)

		stats.ApplyKata([]FindingKataReview{input})
		assert.Equal(t, "refuted", stats.Evidence[0].Outcome)
		assert.Equal(t, 1, stats.Total.RefuteReasons.RiskAccepted)
	})

	t.Run("withdrawal after snapshot cutoff does not alter historical snapshot", func(t *testing.T) {
		db, _, input := kataOutcomeFixture(t)
		stats, err := db.GetFindingStats(t.Context(), SummaryOptions{AsOf: cutoff}, "severity")
		require.NoError(t, err)
		input.Source = stats.KataSources()[0]
		input.Findings[0].Replies[0].CreatedAt = cutoff.Add(-time.Hour)
		withdraw := kataOutcomeReply("withdraw-future", "supersede", "")
		withdraw.TargetUID = "reply-a"
		withdraw.CreatedAt = cutoff.Add(time.Minute)
		input.Findings[0].Replies = append(input.Findings[0].Replies, withdraw)

		stats.ApplyKata([]FindingKataReview{input})
		assert.Equal(t, "refuted", stats.Evidence[0].Outcome)
		assert.Equal(t, 1, stats.Total.RefuteReasons.RiskAccepted)
	})

	t.Run("withdrawal edited after snapshot cutoff marks finding unavailable", func(t *testing.T) {
		db, _, input := kataOutcomeFixture(t)
		stats, err := db.GetFindingStats(t.Context(), SummaryOptions{AsOf: cutoff}, "severity")
		require.NoError(t, err)
		input.Source = stats.KataSources()[0]
		input.Findings[0].Replies[0].CreatedAt = cutoff.Add(-2 * time.Hour)
		withdraw := kataOutcomeReply("withdraw-edited", "supersede", "")
		withdraw.TargetUID = "reply-a"
		withdraw.CreatedAt = cutoff.Add(-time.Hour)
		editedAfter := cutoff.Add(time.Minute)
		withdraw.EditedAt = &editedAfter
		input.Findings[0].Replies = append(input.Findings[0].Replies, withdraw)

		stats.ApplyKata([]FindingKataReview{input})
		assert.Equal(t, "unavailable", stats.Kata.State)
		assert.Equal(t, 1, stats.Kata.Unavailable)
		assert.Zero(t, stats.Kata.Readable)
	})

	t.Run("post-cutoff edit on older reply withdrawal does not override newer valid reply", func(t *testing.T) {
		db, stats, input := kataOutcomeFixture(t)
		parent := stats.Evidence[0]
		statsLabel(t, db, parent.JobID, parent.ReviewUUID, "optional operation can fail", "confirmed", "2026-10-20 12:00:00")
		stats, err := db.GetFindingStats(t.Context(), SummaryOptions{AsOf: cutoff}, "severity")
		require.NoError(t, err)
		input.Source = stats.KataSources()[0]

		older := kataOutcomeReply("reply-old", "confirm", "")
		older.CreatedAt = cutoff.Add(-3 * time.Hour)
		withdrawOld := kataOutcomeReply("withdraw-old", "supersede", "")
		withdrawOld.TargetUID = older.UID
		withdrawOld.CreatedAt = cutoff.Add(-2 * time.Hour)
		editedAfter := cutoff.Add(time.Minute)
		withdrawOld.EditedAt = &editedAfter
		newer := kataOutcomeReply("reply-new", "refute", "false-positive")
		newer.CreatedAt = cutoff.Add(-time.Hour)
		input.Findings[0].Replies = []FindingKataReply{older, withdrawOld, newer}

		stats.ApplyKata([]FindingKataReview{input})
		a := assert.New(t)
		a.Equal("refuted", stats.Evidence[0].Outcome)
		a.Equal("K", stats.Evidence[0].Tier)
		a.Equal("false-positive", stats.Evidence[0].Reason)
		a.Equal("available", stats.Kata.State)
		a.Equal(1, stats.Kata.Readable)
		a.Zero(stats.Kata.Unavailable)
		a.Equal(RefuteReasonCounts{FalsePositive: 1}, stats.Total.RefuteReasons)
	})
}
