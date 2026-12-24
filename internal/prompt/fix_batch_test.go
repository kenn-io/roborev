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

func TestBuildBatchFixPromptSplitsMixedResponses(t *testing.T) {
	entries := []FixBatchEntry{
		{
			JobID: 1,
			Job:   &storage.ReviewJob{GitRef: "abc123"},
			Review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Found HIGH bug in foo.go"),
				Output:      "Found HIGH bug in foo.go",
			},
			Comments: []storage.Response{
				{Responder: "roborev-refine", Response: "Created commit def456", CreatedAt: time.Date(2026, 3, 15, 9, 0, 0, 0, time.UTC)},
				{Responder: "alice", Response: "The foo.go finding is a false positive", CreatedAt: time.Date(2026, 3, 15, 10, 0, 0, 0, time.UTC)},
			},
		},
	}
	p := BuildBatchFixPrompt(entries, "", config.FixCommitMetadata{}, "")

	// Tool attempts should appear under "Previous Addressing Attempts"
	assert.Contains(t, p, "Previous Addressing Attempts")
	assert.Contains(t, p, "roborev-refine")

	// User comments should appear under "User Comments"
	assert.Contains(t, p, "User Comments")
	assert.Contains(t, p, "false positive")
	assert.Contains(t, p, "alice")

	// Review output should be present
	assert.Contains(t, p, "Found HIGH bug in foo.go")
}

func TestBuildBatchFixPromptWithCommitMetadata(t *testing.T) {
	entries := []FixBatchEntry{{
		JobID: 1,
		Job:   &storage.ReviewJob{GitRef: "abc123"},
		Review: &storage.Review{
			VerdictBool: testutil.ReviewFixtureVerdict("Found bug in foo.go"),
			Output:      "Found bug in foo.go",
		},
	}}
	metadata := config.FixCommitMetadata{
		Author:    "Fix Author <fix-author@example.com>",
		CoAuthors: []string{"Reviewer One <one@example.com>"},
	}

	p := BuildBatchFixPrompt(entries, "", metadata, "")

	assert.Contains(t, p, "## Commit Metadata")
	assert.Contains(t, p, "Use this commit author: `Fix Author <fix-author@example.com>`")
	assert.Contains(t, p, "Co-authored-by: Reviewer One <one@example.com>")
}

func TestBuildBatchFixPromptWithFixGuidelines(t *testing.T) {
	policy := "Verify the premise before changing code."
	entries := []FixBatchEntry{{
		JobID: 1,
		Job:   &storage.ReviewJob{GitRef: "abc123"},
		Review: &storage.Review{
			VerdictBool: testutil.ReviewFixtureVerdict("Finding text"),
			Output:      "Finding text",
		},
	}}
	got := BuildBatchFixPrompt(entries, "", config.FixCommitMetadata{}, policy)

	assert.Contains(t, got, "Evaluate each finding against the autofix guidelines")
	assert.NotContains(t, got, "Address all findings across all reviews")
	assert.Equal(t, 1, strings.Count(got, policy))
	assert.True(t, strings.HasSuffix(strings.TrimSpace(got), policy))
}

// If a batch agent does not identify each job in its final disposition, the
// shared report cannot tell users which review was fixed or skipped.
func TestBuildBatchFixPromptRequestsPerJobDispositionWithGuidelines(t *testing.T) {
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

	got := BuildBatchFixPrompt(
		entries, "", config.FixCommitMetadata{}, "Verify each finding.",
	)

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
			Job:   &storage.ReviewJob{GitRef: "deadbeef1234", JobType: storage.JobTypeReview},
			Review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("Missing error check in bar.go"), Output: "Missing error check in bar.go",
			},
		},
	}

	prompt := BuildBatchFixPrompt(entries, "", config.FixCommitMetadata{}, "")

	// Header
	assert.Contains(t, prompt, "# Batch Fix Request")
	assert.Contains(t, prompt, "Address all findings across all reviews in a single pass")

	// Per-review sections with numbered headers
	assert.Contains(t, prompt, "## Review 1 (Job 123 — abc123d)")
	assert.Contains(t, prompt, "Reviewed git ref: \"abc123def456\".")
	assert.Contains(t, prompt, "Found bug in foo.go")
	assert.Contains(t, prompt, "## Review 2 (Job 456 — deadbee)")
	assert.Contains(t, prompt, "Reviewed git ref: \"deadbeef1234\".")
	assert.Contains(t, prompt, "Missing error check in bar.go")
	assert.Contains(t, prompt, "inspect the relevant repository history")

	// Instructions footer
	assert.Contains(t, prompt, "## Instructions")
	assert.Contains(t, prompt, "git commit")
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
		assert.Len(t, batches, 1)
		assert.Len(t, batches[0], 3)
	})

	t.Run("splits when exceeding limit", func(t *testing.T) {
		entries := []FixBatchEntry{
			makeEntry(1, 500),
			makeEntry(2, 500),
			makeEntry(3, 500),
		}
		// Set limit small enough that not all fit (overhead ~300 bytes + entry ~530 each)
		maxSize := 1000
		batches := SplitFixBatches(entries, FixBatchOptions{MaxSize: maxSize})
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

	t.Run("preserves order", func(t *testing.T) {
		entries := []FixBatchEntry{
			makeEntry(10, 100),
			makeEntry(20, 100),
			makeEntry(30, 100),
		}
		batches := SplitFixBatches(entries, FixBatchOptions{MaxSize: 100000})
		assert.Len(t, batches, 1)
		for i, want := range []int64{10, 20, 30} {
			assert.Equal(t, want, batches[0][i].JobID)
		}
	})

	t.Run("severity filter adds overhead", func(t *testing.T) {
		entries := []FixBatchEntry{
			makeEntry(1, 200),
			makeEntry(2, 200),
			makeEntry(3, 200),
		}
		// With severity, the overhead is larger so entries may split
		// into more batches than without severity.
		batchesNoSev := SplitFixBatches(entries, FixBatchOptions{MaxSize: 1200})
		batchesWithSev := SplitFixBatches(entries, FixBatchOptions{MaxSize: 1200, MinSeverity: "high"})
		assert.GreaterOrEqual(t, len(batchesWithSev), len(batchesNoSev), "severity filter should not reduce batch count: "+
			"without=%d, with=%d", len(batchesNoSev), len(batchesWithSev))
		// Verify the prompt respects the size estimate
		for i, batch := range batchesWithSev {
			p := BuildBatchFixPrompt(batch, "high", config.FixCommitMetadata{}, "")
			assert.False(t, len(batch) > 1 && len(p) > 1200, "batch %d prompt size %d exceeds limit 1200", i, len(p))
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

	t.Run("count cap and size cap, count cap dominates", func(t *testing.T) {
		entries := []FixBatchEntry{
			makeEntry(1, 100),
			makeEntry(2, 100),
			makeEntry(3, 100),
		}
		batches := SplitFixBatches(entries, FixBatchOptions{
			MaxSize:  100000,
			MaxCount: 1,
		})
		require.Len(t, batches, 3)
		for _, b := range batches {
			assert.Len(t, b, 1)
		}
	})

	t.Run("size cap and count cap, size cap dominates", func(t *testing.T) {
		entries := []FixBatchEntry{
			makeEntry(1, 500),
			makeEntry(2, 500),
			makeEntry(3, 500),
		}
		batches := SplitFixBatches(entries, FixBatchOptions{
			MaxSize:  1000,
			MaxCount: 100,
		})
		assert.GreaterOrEqual(t, len(batches), 2,
			"size cap forces a split even though count cap is far higher")
	})

	t.Run("count cap = 0 means unbounded", func(t *testing.T) {
		entries := []FixBatchEntry{
			makeEntry(1, 100),
			makeEntry(2, 100),
			makeEntry(3, 100),
			makeEntry(4, 100),
		}
		batches := SplitFixBatches(entries, FixBatchOptions{
			MaxSize:  100000,
			MaxCount: 0,
		})
		require.Len(t, batches, 1)
		assert.Len(t, batches[0], 4)
	})
}

func TestBuildBatchFixPromptMinSeverity(t *testing.T) {
	entries := []FixBatchEntry{
		{
			JobID: 1,
			Job:   &storage.ReviewJob{GitRef: "abc123"},
			Review: &storage.Review{
				VerdictBool: testutil.ReviewFixtureVerdict("issue found"), Output: "issue found",
			},
		},
	}

	t.Run("no filter", func(t *testing.T) {
		p := BuildBatchFixPrompt(entries, "", config.FixCommitMetadata{}, "")
		assert.NotContains(t, p, "Severity filter", "empty minSeverity should not inject filter")
	})

	t.Run("critical filter", func(t *testing.T) {
		p := BuildBatchFixPrompt(entries, "critical", config.FixCommitMetadata{}, "")
		assert.Contains(t, p, "Severity filter", "critical minSeverity should inject filter")
		assert.Contains(t, p, "Only include Critical", "instruction should mention Critical only")
	})
}
