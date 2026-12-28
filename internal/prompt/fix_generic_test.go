package prompt

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

func TestBuildGenericFixPrompt(t *testing.T) {
	ts := func(hour int) time.Time { return time.Date(2026, 3, 15, hour, 0, 0, 0, time.UTC) }
	tests := []struct {
		name        string
		output      string
		minSeverity string
		responses   []storage.Response
		metadata    config.FixCommitMetadata
		reviewedRef string
		discussion  string
		policy      string
		contains    []string
		notContains []string
	}{
		{
			name:   "analysis output with fix and commit instructions",
			output: "## Issues Found\n- Long function in main.go:50\n- Missing error handling",
			contains: []string{
				"Issues Found", "Long function", "apply the suggested changes", "git commit",
				"inspect the relevant repository history", "Preserve established identifiers",
			},
			notContains: []string{"Reviewed git ref:", "## Commit Metadata", "Severity filter"},
		},
		{
			name:        "reviewed ref",
			output:      "Restore the removed constraint",
			reviewedRef: "abc123def456",
			contains:    []string{"Reviewed git ref: \"abc123def456\".", "apply the fix to the current checkout"},
		},
		{
			name:      "user comments",
			output:    "Found bug in foo.go",
			responses: []storage.Response{{Responder: "dev", Response: "Don't touch the helper function", CreatedAt: ts(10)}},
			contains:  []string{"User Comments", "Don't touch the helper function", "Found bug in foo.go"},
		},
		{
			name:   "tool attempts split from user comments",
			output: "Found bug in foo.go",
			responses: []storage.Response{
				{Responder: "roborev-fix", Response: "Fix applied (commit: abc123)", CreatedAt: ts(9)},
				{Responder: "alice", Response: "This is a false positive", CreatedAt: ts(10)},
			},
			contains: []string{"Previous Addressing Attempts", "roborev-fix", "User Comments", "false positive", "alice"},
		},
		{
			name:   "commit metadata",
			output: "Found bug in foo.go",
			metadata: config.FixCommitMetadata{
				Author:    "Fix Author <fix-author@example.com>",
				CoAuthors: []string{"Reviewer One <one@example.com>", "Reviewer Two <two@example.com>"},
			},
			contains: []string{
				"## Commit Metadata",
				"Use this commit author: `Fix Author <fix-author@example.com>`",
				"Co-authored-by: Reviewer One <one@example.com>",
				"Co-authored-by: Reviewer Two <two@example.com>",
			},
		},
		{
			name:        "high severity filter",
			output:      "Found bug in foo.go",
			minSeverity: "high",
			contains:    []string{"Severity filter", "High and Critical", "Found bug in foo.go"},
		},
		{
			name:        "low severity filter is a no-op",
			output:      "Found bug in foo.go",
			minSeverity: "low",
			notContains: []string{"Severity filter"},
		},
		{
			name:        "previous plans",
			output:      "Missing cancellation",
			responses:   []storage.Response{{Responder: "roborev-plan", Response: "Proposed cancellation check"}},
			contains:    []string{"## Previous Plans", "Proposed cancellation check"},
			notContains: []string{"## Previous Addressing Attempts", "## User Comments"},
		},
		{
			name:        "Kata discussion",
			output:      "Missing cancellation",
			discussion:  "Kata finding discussions below come from Kata.\n- Finding 1:\n  - Kata refute by alice: \"Handled upstream.\"",
			contains:    []string{"## Kata Finding Discussions", "Handled upstream."},
			notContains: []string{"## User Comments"},
		},
		{
			name:        "fix guidelines",
			output:      "Finding text",
			policy:      "Verify the premise before changing code.",
			contains:    []string{"Evaluate each finding against the autofix guidelines", "record any finding intentionally not applied"},
			notContains: []string{"Please apply the suggested changes"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := BuildGenericFixPrompt(tt.output, tt.minSeverity, tt.responses, tt.discussion, tt.metadata, tt.policy, tt.reviewedRef)
			if tt.policy != "" {
				assert.Equal(t, 1, strings.Count(p, tt.policy))
				assert.True(t, strings.HasSuffix(strings.TrimSpace(p), tt.policy))
			}
			for _, want := range tt.contains {
				assert.Contains(t, p, want)
			}
			for _, unwanted := range tt.notContains {
				assert.NotContains(t, p, unwanted)
			}
		})
	}
}
