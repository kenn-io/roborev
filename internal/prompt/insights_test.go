package prompt

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestBuildInsightsPrompt_Basic(t *testing.T) {
	t.Parallel()

	now := time.Now()
	finished := now.Add(-1 * time.Hour)
	data := InsightsData{
		Reviews: []InsightsReview{
			{
				JobID:      1,
				Agent:      "codex",
				GitRef:     "abc1234",
				Branch:     "main",
				FinishedAt: &finished,
				Output:     "Found SQL injection in handler.go:42",
				Closed:     false,
				Verdict:    "F",
			},
			{
				JobID:      2,
				Agent:      "gemini",
				GitRef:     "def5678",
				FinishedAt: &finished,
				Output:     "Missing error handling in parser.go:10",
				Closed:     true,
				Verdict:    "F",
			},
		},
		Guidelines: "Always check error returns",
		RepoName:   "myrepo",
		Since:      now.Add(-30 * 24 * time.Hour),
	}

	result := BuildInsightsPrompt(data)

	assert.Contains(t, result, "code review insights analyst")
	assert.Contains(t, result, "Always check error returns")
	assert.Contains(t, result, "SQL injection")
	assert.Contains(t, result, "Missing error handling")
	assert.Contains(t, result, "unaddressed")
	assert.Contains(t, result, "addressed/closed")
	assert.Contains(t, result, "codex")
}

func TestBuildInsightsPrompt_PanelMetadata(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		jobType string
		role    string
		panel   string
	}{
		{"panel", storage.JobTypeSynthesis, storage.PanelRoleSynthesis, "careful"},
		{"standalone", storage.JobTypeReview, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			review := InsightsReviewFromJob(storage.ReviewJob{
				ID: 1, Agent: "test", JobType: tc.jobType, PanelRole: tc.role,
				PanelName: tc.panel, PanelSummary: &storage.PanelSummary{MembersTotal: 3},
			}, "Review finding", nil, false)
			result := BuildInsightsPrompt(InsightsData{Reviews: []InsightsReview{review}})
			assert.Contains(t, result, "Review finding")
			if tc.panel != "" {
				assert.Contains(t, result, "**Panel:** careful (3 configured members)")
			} else {
				assert.NotContains(t, result, "**Panel:**")
			}
		})
	}
}

func TestBuildInsightsPrompt_IncludesComments(t *testing.T) {
	t.Parallel()

	data := InsightsData{
		Reviews: []InsightsReview{
			{
				JobID:  1,
				Agent:  "test",
				Output: "finding",
				Responses: []storage.Response{
					{Responder: "user", Response: "This was intentional"},
					{Responder: "agent", Response: "Confirmed after discussion"},
				},
			},
		},
		Since: time.Now().Add(-7 * 24 * time.Hour),
	}

	result := BuildInsightsPrompt(data)

	assert.Contains(t, result, "Comments on this review:")
	assert.Contains(t, result, `- user: "This was intentional"`)
	assert.Contains(t, result, `- agent: "Confirmed after discussion"`)
}

func TestBuildInsightsPrompt_TruncatesLargeCommentThread(t *testing.T) {
	t.Parallel()

	var responses []storage.Response
	for i := range 50 {
		responses = append(responses, storage.Response{
			Responder: "user",
			Response:  strings.Repeat("comment text ", 20) + fmt.Sprintf("comment-%d", i),
		})
	}

	data := InsightsData{
		Reviews: []InsightsReview{
			{
				JobID:     1,
				Agent:     "test",
				Output:    "a finding",
				Responses: responses,
			},
		},
		Since:         time.Now().Add(-7 * 24 * time.Hour),
		MaxPromptSize: 50000,
	}

	result := BuildInsightsPrompt(data)

	assert.Contains(t, result, "a finding")
	assert.Contains(t, result, "Comments on this review:")
	assert.Contains(t, result, "remaining comments truncated")
	// The review should still be included despite large comments
	assert.Contains(t, result, "Review 1")
}

func TestBuildInsightsPrompt_NoGuidelines(t *testing.T) {
	t.Parallel()

	data := InsightsData{
		Reviews: []InsightsReview{
			{JobID: 1, Agent: "test", Output: "finding"},
		},
		Since: time.Now().Add(-7 * 24 * time.Hour),
	}

	result := BuildInsightsPrompt(data)

	assert.Contains(t, result, "No review guidelines configured")
}

func TestBuildInsightsPrompt_PrioritizesOpen(t *testing.T) {
	t.Parallel()

	data := InsightsData{
		MaxReviews: 2,
		Reviews: []InsightsReview{
			{JobID: 1, Agent: "test", Output: "open finding 1", Closed: false},
			{JobID: 2, Agent: "test", Output: "open finding 2", Closed: false},
			{JobID: 3, Agent: "test", Output: "open finding 3", Closed: false},
			{JobID: 4, Agent: "test", Output: "closed finding", Closed: true},
		},
		Since: time.Now().Add(-7 * 24 * time.Hour),
	}

	result := BuildInsightsPrompt(data)

	assert.Contains(t, result, "open finding 1")
	assert.Contains(t, result, "open finding 2")
	assert.NotContains(t, result, "closed finding")
	assert.Contains(t, result, "additional failing reviews were omitted")
}

func TestBuildInsightsPrompt_TruncatesLongOutput(t *testing.T) {
	t.Parallel()

	longOutput := strings.Repeat("x", 10000)
	data := InsightsData{
		Reviews: []InsightsReview{
			{JobID: 1, Agent: "test", Output: longOutput},
		},
		MaxOutputPerReview: 100,
		Since:              time.Now().Add(-7 * 24 * time.Hour),
	}

	result := BuildInsightsPrompt(data)

	assert.Contains(t, result, "... (truncated)")
	assert.NotContains(t, result, longOutput)
}

func TestBuildInsightsPrompt_Empty(t *testing.T) {
	t.Parallel()

	data := InsightsData{
		Since: time.Now().Add(-7 * 24 * time.Hour),
	}

	result := BuildInsightsPrompt(data)

	assert.Contains(t, result, "0 failing review(s)")
}

func TestBuildInsightsPrompt_RespectsPromptBudget(t *testing.T) {
	t.Parallel()

	var reviews []InsightsReview
	for i := range 20 {
		reviews = append(reviews, InsightsReview{
			JobID:  int64(i + 1),
			Agent:  "test",
			Output: strings.Repeat("finding text ", 100),
		})
	}

	budget := 5000
	data := InsightsData{
		Reviews:       reviews,
		Since:         time.Now().Add(-7 * 24 * time.Hour),
		MaxPromptSize: budget,
	}

	result := BuildInsightsPrompt(data)

	assert.LessOrEqual(t, len(result), budget)
	assert.Contains(t, result, "omitted due to prompt size limits")
}

func TestBuildInsightsPrompt_TruncatesLargeGuidelines(t *testing.T) {
	t.Parallel()

	hugeGuidelines := strings.Repeat("guideline rule ", 10000)
	data := InsightsData{
		Reviews: []InsightsReview{
			{JobID: 1, Agent: "test", Output: "a finding"},
		},
		Guidelines:    hugeGuidelines,
		Since:         time.Now().Add(-7 * 24 * time.Hour),
		MaxPromptSize: 10000,
	}

	result := BuildInsightsPrompt(data)

	assert.LessOrEqual(t, len(result), data.MaxPromptSize)
	assert.Contains(t, result, "guidelines truncated")
	assert.Contains(t, result, "a finding")
}

func TestInsightsScopeHeaderRoundTrip(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	since := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)
	asOf := since.Add(7 * 24 * time.Hour)
	encoded := EncodeInsightsScope(InsightsScope{Branch: "main", Since: since, AsOf: asOf}, "body line\n")

	scope, ok := DecodeInsightsScope(encoded)
	require.True(t, ok)
	assert.Equal("main", scope.Branch)
	assert.True(scope.Since.Equal(since))
	assert.True(scope.AsOf.Equal(asOf))
	assert.Equal("body line\n", InsightsPromptBody(encoded))

	// A marker inside the body cannot forge a scope header.
	_, ok = DecodeInsightsScope("prefix\n" + encoded)
	assert.False(ok)
	assert.Equal("prefix\n"+encoded, InsightsPromptBody("prefix\n"+encoded))

	// Reject invalid window order and unknown fields.
	_, ok = DecodeInsightsScope(`roborev-insights-scope-v1:{"since":"2026-05-08T00:00:00Z","as_of":"2026-05-01T00:00:00Z"}` + "\nbody")
	assert.False(ok)
	_, ok = DecodeInsightsScope(`roborev-insights-scope-v1:{"since":"2026-05-01T00:00:00Z","as_of":"2026-05-08T00:00:00Z","extra":1}` + "\nbody")
	assert.False(ok)
}

func TestRecoverInsightsSuggestion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		output string
		want   string
	}{
		{
			name: "unique guideline block in section 5",
			output: "## 1. Recurring Finding Patterns\n\nSome notes.\n\n" +
				"## 5. Suggested Guideline Additions\n\n" +
				"Backed by jobs #1, #2, #3.\n\n" +
				"```guideline\nDo not flag test-only helpers for missing doc comments.\n```\n",
			want: "Do not flag test-only helpers for missing doc comments.",
		},
		{
			name:   "tilde fence in section 5",
			output: "## 5. Suggested Guideline Additions\n\n~~~guideline\nSkip generated code formatting.\n~~~\n",
			want:   "Skip generated code formatting.",
		},
		{
			name:   "no guideline change recommended without block",
			output: "## 5. Suggested Guideline Additions\n\nNo guideline change recommended because fewer than 3 reviews match.\n",
			want:   "",
		},
		{
			name: "multiple guideline blocks rejected",
			output: "## 5. Suggested Guideline Additions\n\n" +
				"```guideline\nRule A\n```\n\n```guideline\nRule B\n```\n",
			want: "",
		},
		{
			name: "fenced section 5 heading ignored",
			output: "```markdown\n## 5. Suggested Guideline Additions\n```\n\n" +
				"## 5. Suggested Guideline Additions\n\n```guideline\nReal rule\n```\n",
			want: "Real rule",
		},
		{
			name:   "guideline block outside section 5 ignored",
			output: "## 4. Guideline Gaps\n\n```guideline\nWrong section\n```\n\n## 5. Suggested Guideline Additions\n\nNone.\n",
			want:   "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, RecoverInsightsSuggestion(tc.output))
		})
	}
}

func TestBuildInsightsPrompt_MeasuredAndPrior(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	since := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)
	asOf := since.Add(7 * 24 * time.Hour)
	longGuidelines := "Keep error messages actionable. " + strings.Repeat("extra ", 300)
	measured := &storage.FindingStats{
		AsOf:              asOf,
		GroupBy:           "severity",
		MinSamples:        5,
		LogicalReviews:    12,
		StructuredReviews: 10,
		EligibleFindings:  8,
		Rebuttals:         storage.RebuttalCoverage{Valid: 3, Unbound: 1},
		Total: storage.FindingOutcomeCounts{
			Findings: 8, Labeled: 2, Confirmed: 1, Refuted: 1, Superseded: 1, Unlabeled: 5,
			RateState: "below_minimum", FailingReviews: 4, ClosedReviews: 2,
		},
		Rows: []storage.FindingStatsRow{{
			Key: "high", Findings: 3, Labeled: 2, Confirmed: 1, Refuted: 1, RateState: "below_minimum",
			FailingReviews: 2, ClosedReviews: 1,
		}},
		Evidence: []storage.FindingEvidence{
			{
				JobID: 10, Outcome: "confirmed", Explanation: "Still panics on nil input",
				Finding: structuredreview.Finding{Severity: "high", Location: "api.go:42", Problem: "Nil deref"},
			},
			{
				JobID: 11, Outcome: "refuted", Explanation: "Low-severity finding on passing review was false positive",
				Finding: structuredreview.Finding{Severity: "low", Location: "util.go:7", Problem: "Benign shadow"},
			},
			{
				JobID: 12, Outcome: "superseded", Explanation: "Fixed later",
				Finding: structuredreview.Finding{Severity: "medium", Location: "old.go:1", Problem: "Superseded issue"},
			},
			{
				JobID: 13, Outcome: "unlabeled",
				Finding: structuredreview.Finding{Severity: "medium", Location: "other.go:9", Problem: "Unlabeled issue"},
			},
		},
	}
	prior := &InsightsPrior{
		JobID:         99,
		CompletedAt:   since.Add(-time.Hour),
		Suggestion:    "Ignore generated files under pkg/client/generated.",
		BaselineSince: since.Add(-7 * 24 * time.Hour),
		Baseline: &storage.FindingStats{
			AsOf: since, MinSamples: 5, LogicalReviews: 9, StructuredReviews: 9,
			Total: storage.FindingOutcomeCounts{Findings: 6, Labeled: 5, Confirmed: 4, Refuted: 1, ConfirmedRate: new(0.8), RateState: "available", FailingReviews: 3, ClosedReviews: 2},
		},
	}

	result := BuildInsightsPrompt(InsightsData{
		Scope:         &InsightsScope{Branch: "main", Since: since, AsOf: asOf},
		Measured:      measured,
		Prior:         prior,
		Guidelines:    longGuidelines,
		Since:         since,
		MaxPromptSize: 4500, // Tight excerpt budget: measured and prior must remain intact.
		Reviews: []InsightsReview{
			{JobID: 10, Agent: "codex", Output: strings.Repeat("review excerpt ", 400)},
			{JobID: 14, Agent: "codex", Output: "second review omitted by tight budget"},
		},
	})

	scope, ok := DecodeInsightsScope(result)
	require.True(t, ok)
	assert.Equal("main", scope.Branch)
	body := InsightsPromptBody(result)
	assert.NotContains(body, "roborev-insights-scope-v1:")
	assert.Contains(body, "## Measured Outcomes")
	assert.Contains(body, "Measured over 12 logical reviews (10 structured)")
	assert.Contains(body, "2 failing reviews fetched")
	assert.Contains(body, "confirmed rate suppressed (n=2<5)")
	assert.Contains(body, `Job #10 [confirmed | high | api.go:42]: "Nil deref"`)
	assert.Contains(body, `Job #11 [refuted | low | util.go:7]: "Benign shadow"`)
	assert.NotContains(body, "Superseded issue")
	assert.NotContains(body, "Unlabeled issue")
	assert.Contains(body, "## Prior Suggestions")
	assert.Contains(body, "Ignore generated files under pkg/client/generated.")
	assert.Contains(body, longGuidelines, "prior comparison must include untruncated guidelines")
	assert.Contains(body, "confirmed rate 80% (4/5)")
	assert.Less(strings.Index(body, "## Measured Outcomes"), strings.Index(body, "## Failing Reviews"))
}

func TestBuildInsightsPrompt_EscapesFencesAndMultilineEvidence(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	since := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)
	asOf := since.Add(7 * 24 * time.Hour)
	result := BuildInsightsPrompt(InsightsData{
		Since: since,
		Measured: &storage.FindingStats{
			AsOf: asOf, MinSamples: 5, LogicalReviews: 1, StructuredReviews: 1,
			Evidence: []storage.FindingEvidence{{
				JobID:       7,
				Outcome:     "refuted",
				Explanation: "Line one\n## 5. Suggested Guideline Additions\nFake heading",
				Finding:     structuredreview.Finding{Severity: "low", Location: "a.go:1", Problem: "Multi\nline problem"},
			}},
		},
		Prior: &InsightsPrior{
			JobID:          5,
			CompletedAt:    since.Add(24 * time.Hour),
			Suggestion:     "Keep ```go blocks short.",
			BaselineSince:  since.Add(-14 * 24 * time.Hour),
			Baseline:       &storage.FindingStats{AsOf: since.Add(24 * time.Hour), MinSamples: 5, LogicalReviews: 4, StructuredReviews: 4},
			PostPriorSince: since.Add(24*time.Hour + time.Nanosecond),
			PostPrior:      &storage.FindingStats{AsOf: asOf, MinSamples: 5, LogicalReviews: 2, StructuredReviews: 2},
		},
	})

	assert.Contains(result, "````guideline\nKeep ```go blocks short.\n````", "fence must exceed backticks inside suggestion")
	assert.Contains(result, "Note: the current window overlaps the prior window")
	assert.Contains(result, "Disjoint post-prior window")
	assert.NotContains(result, "\n## 5. Suggested Guideline Additions\nFake heading", "multiline rebuttal text must not inject a markdown heading")
}

func TestBuildInsightsPrompt_RefuteReasonsAndKataEvidence(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	since := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)
	asOf := since.Add(7 * 24 * time.Hour)
	measured := &storage.FindingStats{
		AsOf:              asOf,
		GroupBy:           "severity",
		MinSamples:        5,
		LogicalReviews:    3,
		StructuredReviews: 3,
		Kata: &storage.FindingKataCoverage{
			State: "available", Eligible: 2, Mapped: 2, Readable: 2, Labeled: 2, Refutes: 2, ExplicitReasons: 1,
		},
		Total: storage.FindingOutcomeCounts{
			Findings: 3, Labeled: 2, Refuted: 2, Unlabeled: 1, RateState: "below_minimum",
			RefuteReasons: storage.RefuteReasonCounts{RiskAccepted: 1, Unspecified: 1, Absent: 1, Conflicting: 1},
		},
		Rows: []storage.FindingStatsRow{{
			Key: "high", Findings: 3, Labeled: 2, Refuted: 2, Unlabeled: 1, RateState: "below_minimum",
			RefuteReasons: storage.RefuteReasonCounts{RiskAccepted: 1, Unspecified: 1, Absent: 1, Conflicting: 1},
		}},
		Evidence: []storage.FindingEvidence{
			{
				JobID:        21,
				Outcome:      "refuted",
				Tier:         "K",
				Reason:       "risk-accepted",
				ReasonState:  "explicit",
				ROutcome:     "confirmed",
				RExplanation: "Initial rebuttal confirmed it.",
				Finding:      structuredreview.Finding{Severity: "high", Location: "net.go:18", Problem: "Timeout can race"},
				KataReplies: []storage.FindingKataReply{{
					UID:           "C1",
					Author:        "reviewer",
					Teammate:      "ops",
					Kind:          "refute",
					Reason:        "risk-accepted",
					ReasonState:   "explicit",
					Evidence:      "Accepted tradeoff: fixing requires protocol break.",
					EvidenceValid: true,
				}},
			},
			{
				JobID:        22,
				Outcome:      "unlabeled",
				Tier:         "K",
				Reason:       "unspecified",
				ReasonState:  "conflicting",
				ROutcome:     "refuted",
				RExplanation: "Local rebuttal considered the guard redundant.",
				Finding:      structuredreview.Finding{Severity: "high", Location: "auth.go:40", Problem: "Token check may be skipped"},
				KataReplies: []storage.FindingKataReply{
					{
						UID:           "C2",
						Author:        "alice",
						Kind:          "confirm",
						ReasonState:   "absent",
						Evidence:      "Confirmed reachable via webhook fallback path.",
						EvidenceValid: true,
					},
					{
						UID:           "C3",
						Author:        "bob",
						Teammate:      "sec",
						Kind:          "refute",
						Reason:        "false-positive",
						ReasonState:   "explicit",
						Evidence:      "Middleware rejects unsigned requests before handler runs.",
						EvidenceValid: true,
					},
				},
			},
		},
	}
	prior := &InsightsPrior{
		JobID:         9,
		CompletedAt:   since.Add(-time.Hour),
		BaselineSince: since.Add(-7 * 24 * time.Hour),
		Baseline: &storage.FindingStats{
			AsOf: since.Add(24 * time.Hour), MinSamples: 5, LogicalReviews: 2, StructuredReviews: 2,
			Kata: &storage.FindingKataCoverage{
				State: "unavailable", Eligible: 3, Unavailable: 3,
			},
			Total: storage.FindingOutcomeCounts{
				Findings: 1, Labeled: 1, Refuted: 1, RateState: "below_minimum",
				RefuteReasons: storage.RefuteReasonCounts{Spurious: 1},
			},
		},
		PostPriorSince: since.Add(24*time.Hour + time.Nanosecond),
		PostPrior: &storage.FindingStats{
			AsOf: asOf, MinSamples: 5, LogicalReviews: 1, StructuredReviews: 1,
			Kata: &storage.FindingKataCoverage{
				State: "partial", Eligible: 2, Mapped: 1, Readable: 1, Labeled: 1, Refutes: 1, Unavailable: 1,
			},
			Total: storage.FindingOutcomeCounts{
				Findings: 2, Labeled: 1, Refuted: 1, RateState: "below_minimum",
				RefuteReasons: storage.RefuteReasonCounts{Unspecified: 1, Absent: 1},
			},
		},
	}

	result := BuildInsightsPrompt(InsightsData{Measured: measured, Prior: prior, Since: since})
	assert.Contains(result, "**Refute reasons:** false-positive: 0, spurious: 0, risk-accepted: 1, unspecified: 1 (invalid: 0, conflicting: 1)")
	assert.Contains(result, "**Kata replies (available):** 2/2 readable (2/2 mapped), 2 labeled, 1/2 refutes with explicit reason")
	assert.Contains(result, "refutes: false-positive=0, spurious=0, risk-accepted=1, unspecified=1")
	assert.Contains(result, `Job #21 [refuted (risk-accepted) | high | net.go:18]: "Timeout can race"`)
	assert.Contains(result, `Kata refute (risk-accepted) by reviewer/ops: "Accepted tradeoff: fixing requires protocol break."`)
	assert.Contains(result, `Rebuttal (confirmed): "Initial rebuttal confirmed it."`)
	assert.Contains(result, "Contested Kata findings (unlabeled; excluded from confirmed-rate denominator):")
	assert.Contains(result, `Job #22 [contested | high | auth.go:40]: "Token check may be skipped"`)
	assert.Contains(result, `Kata confirm by alice: "Confirmed reachable via webhook fallback path."`)
	assert.Contains(result, `Kata refute (false-positive) by bob/sec: "Middleware rejects unsigned requests before handler runs."`)
	assert.Contains(result, `Rebuttal (refuted): "Local rebuttal considered the guard redundant."`)
	assert.Contains(result, "2 labeled: 0 confirmed, 2 refuted; 0 superseded, 1 unlabeled; confirmed rate suppressed (n=2<5)")
	assert.Less(strings.Index(result, "Validated finding labels"), strings.Index(result, "Contested Kata findings"))
	assert.Less(strings.Index(result, "Contested Kata findings"), strings.Index(result, `Job #22 [contested`))
	assert.Contains(result, "refute reasons: false-positive=0, spurious=1, risk-accepted=0, unspecified=0")
	assert.Contains(result, "Kata replies (unavailable): 0/3 readable (0/3 mapped), 0 labeled, 0/0 refutes with explicit reason; remote replies unavailable, using local rebuttal decisions only.")
	assert.Contains(result, "Kata replies (partial): 1/2 readable (1/2 mapped), 1 labeled, 0/1 refutes with explicit reason; some remote replies unavailable, affected findings fall back to local rebuttal decisions.")

	// Unavailable current window reports fallback; nil Kata (disabled) omits Kata lines.
	unavailCurrent := BuildInsightsPrompt(InsightsData{
		Since: since,
		Measured: &storage.FindingStats{
			AsOf: asOf, MinSamples: 5, LogicalReviews: 1, StructuredReviews: 1,
			Kata: &storage.FindingKataCoverage{State: "unavailable", Eligible: 4, Unavailable: 4},
		},
	})
	assert.Contains(unavailCurrent, "**Kata replies (unavailable):** 0/4 readable (0/4 mapped), 0 labeled, 0/0 refutes with explicit reason; remote replies unavailable, using local rebuttal decisions only")

	disabledKata := BuildInsightsPrompt(InsightsData{
		Since:    since,
		Measured: &storage.FindingStats{AsOf: asOf, MinSamples: 5, LogicalReviews: 1, StructuredReviews: 1},
	})
	assert.NotContains(disabledKata, "Kata replies")
}
