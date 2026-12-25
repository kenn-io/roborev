package prompt

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestBuildBatchFixPromptWithFixGuidelines(t *testing.T) {
	policy := "Verify the premise before changing code."
	entries := []FixBatchEntry{
		{
			JobID: 41,
			Job:   &storage.ReviewJob{GitRef: "abc123"},
			Review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("First finding"),
				Output:      "First finding",
			},
		},
		{
			JobID: 42,
			Job:   &storage.ReviewJob{GitRef: "def456"},
			Review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Second finding"),
				Output:      "Second finding",
			},
		},
	}

	got := BuildBatchFixPrompt(entries, "", config.FixCommitMetadata{}, policy)

	assert.Contains(t, got, "Evaluate each finding against the autofix guidelines")
	assert.NotContains(t, got, "Address all findings across all reviews")
	assert.Equal(t, 1, strings.Count(got, policy))
	assert.True(t, strings.HasSuffix(strings.TrimSpace(got), policy))
	assert.Contains(t, got, "For each job ID, state whether it was fixed or skipped")
	assert.Contains(t, got, "Job 41")
	assert.Contains(t, got, "Job 42")
}

func TestBuildBatchFixPrompt(t *testing.T) {
	entries := []FixBatchEntry{
		{
			JobID: 123,
			Job:   &storage.ReviewJob{GitRef: "abc123def456", JobType: storage.JobTypeReview},
			Review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Found bug in foo.go"), Output: "Found bug in foo.go",
			},
		},
		{
			JobID: 456,
			Job:   &storage.ReviewJob{GitRef: "deadbeef1234..abcdef123456", JobType: storage.JobTypeReview},
			Review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Missing error check in bar.go"), Output: "Missing error check in bar.go",
			},
		},
	}

	for _, tt := range []struct {
		name                  string
		responses             []storage.Response
		discussion            string
		metadata              config.FixCommitMetadata
		minSeverity           string
		contains, notContains []string
	}{
		{name: "review sections", contains: []string{
			"# Batch Fix Request",
			"Address all findings across all reviews in a single pass",
			"## Review 1 (Job 123 — abc123d)",
			"Reviewed git ref: \"abc123def456\".",
			"Found bug in foo.go",
			"## Review 2 (Job 456 — deadbee..abcdef1)",
			"Reviewed git ref: \"deadbeef1234..abcdef123456\".",
			"Missing error check in bar.go",
			"inspect the relevant repository history",
			"## Instructions",
			"git commit",
		}, notContains: []string{"Severity filter"}},
		{name: "critical filter", minSeverity: "critical", contains: []string{"Severity filter", "Only include Critical"}},
		{
			name: "commit metadata", metadata: config.FixCommitMetadata{Author: "Fix Author <fix-author@example.com>", CoAuthors: []string{"Reviewer One <one@example.com>"}},
			contains: []string{"## Commit Metadata", "Use this commit author: `Fix Author <fix-author@example.com>`", "Co-authored-by: Reviewer One <one@example.com>"},
		},
		{name: "mixed responses", responses: []storage.Response{
			{Responder: "roborev-refine", Response: "Created commit def456", CreatedAt: time.Date(2026, 3, 15, 9, 0, 0, 0, time.UTC)},
			{Responder: "alice", Response: "The foo.go finding is a false positive", CreatedAt: time.Date(2026, 3, 15, 10, 0, 0, 0, time.UTC)},
		}, contains: []string{"Previous Addressing Attempts", "roborev-refine", "User Comments", "false positive", "alice", "Found bug in foo.go"}},
		{
			name:        "previous plans",
			responses:   []storage.Response{{Responder: "roborev-plan", Response: "Proposed cancellation check"}},
			contains:    []string{"## Previous Plans", "Proposed cancellation check"},
			notContains: []string{"## Previous Addressing Attempts", "## User Comments"},
		},
		{
			name:        "Kata discussion",
			discussion:  "Kata finding discussions below come from Kata.\n- Finding 1:\n  - Kata refute by alice: \"Handled upstream.\"",
			contains:    []string{"## Kata Finding Discussions", "Handled upstream."},
			notContains: []string{"## User Comments"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			entries[0].Comments = tt.responses
			entries[0].KataDiscussion = tt.discussion
			p := BuildBatchFixPrompt(entries, tt.minSeverity, tt.metadata, "")
			for _, want := range tt.contains {
				assert.Contains(t, p, want)
			}
			for _, unwanted := range tt.notContains {
				assert.NotContains(t, p, unwanted)
			}
		})
	}
}

func TestSplitIntoBatches(t *testing.T) {
	makeEntry := func(id int64, outputSize int) FixBatchEntry {
		return FixBatchEntry{
			JobID: id,
			Job:   &storage.ReviewJob{GitRef: fmt.Sprintf("sha%d", id)},
			Review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict(strings.Repeat("x", outputSize)), Output: strings.Repeat("x", outputSize),
			},
		}
	}

	t.Run("all fit in one batch", func(t *testing.T) {
		entries := []FixBatchEntry{
			makeEntry(1, 100),
			makeEntry(2, 100),
			makeEntry(3, 100),
		}
		batches := SplitFixBatches(entries, FixBatchOptions{MaxSize: 100000})
		assert.Equal(t, [][]FixBatchEntry{entries}, batches)
	})

	t.Run("splits when exceeding limit", func(t *testing.T) {
		entries := []FixBatchEntry{
			makeEntry(1, 500),
			makeEntry(2, 500),
			makeEntry(3, 500),
		}
		// Set limit small enough that not all fit (overhead ~300 bytes + entry ~530 each)
		maxSize := 1000
		batches := SplitFixBatches(entries, FixBatchOptions{MaxSize: maxSize, MaxCount: 100})
		assert.GreaterOrEqual(t, len(batches), 2)
		// All entries should be present across batches
		total := 0
		for _, b := range batches {
			total += len(b)
		}
		assert.Equal(t, 3, total)
	})

	t.Run("oversized single review gets own batch", func(t *testing.T) {
		entries := []FixBatchEntry{
			makeEntry(1, 100),
			makeEntry(2, 5000), // oversized
			makeEntry(3, 100),
		}
		batches := SplitFixBatches(entries, FixBatchOptions{MaxSize: 1000})
		assert.GreaterOrEqual(t, len(batches), 2)
		// The oversized entry should be alone in its batch
		found := false
		for _, b := range batches {
			for _, e := range b {
				if e.JobID == 2 && len(b) == 1 {
					found = true
				}
			}
		}
		assert.True(t, found)
	})

	t.Run("empty input", func(t *testing.T) {
		batches := SplitFixBatches(nil, FixBatchOptions{MaxSize: 100000})
		assert.Empty(t, batches)
	})

	t.Run("built prompt respects size estimate", func(t *testing.T) {
		// Verify that SplitFixBatches size accounting matches buildBatchFixPrompt output.
		entries := []FixBatchEntry{
			makeEntry(1, 200),
			makeEntry(2, 200),
			makeEntry(3, 200),
			makeEntry(4, 200),
			makeEntry(5, 200),
		}
		maxSize := 1000
		batches := SplitFixBatches(entries, FixBatchOptions{MaxSize: maxSize})
		for _, batch := range batches {
			prompt := BuildBatchFixPrompt(batch, "", config.FixCommitMetadata{}, "")
			// Single-entry batches that are inherently oversized are allowed to exceed.
			assert.False(t, len(batch) > 1 && len(prompt) > maxSize)
		}
	})

	t.Run("configured policy uses exact real-prompt boundary", func(t *testing.T) {
		entries := []FixBatchEntry{
			makeEntry(1, 120),
			makeEntry(2, 120),
			makeEntry(3, 120),
		}
		policy := "Verify each premise before editing."
		metadata := config.FixCommitMetadata{Author: "Fixer <fixer@example.com>"}
		maxSize := len(BuildBatchFixPrompt(entries[:2], "high", metadata, policy))
		opts := FixBatchOptions{
			MaxSize:       maxSize,
			MinSeverity:   "high",
			Metadata:      metadata,
			FixGuidelines: policy,
		}

		exact := SplitFixBatches(entries, opts)
		require.Len(t, exact, 2)
		assert.Len(t, exact[0], 2)
		assert.LessOrEqual(t, len(BuildBatchFixPrompt(exact[0], "high", metadata, policy)), maxSize)

		opts.MaxSize--
		split := SplitFixBatches(entries, opts)
		assert.Greater(t, len(split), len(exact))
	})

	t.Run("count cap forces multiple batches when size would allow one", func(t *testing.T) {
		entries := []FixBatchEntry{
			makeEntry(1, 100),
			makeEntry(2, 100),
			makeEntry(3, 100),
			makeEntry(4, 100),
			makeEntry(5, 100),
		}
		batches := SplitFixBatches(entries, FixBatchOptions{
			MaxSize:  100000,
			MaxCount: 2,
		})
		require.Len(t, batches, 3)
		assert.Len(t, batches[0], 2)
		assert.Len(t, batches[1], 2)
		assert.Len(t, batches[2], 1)
	})
}
