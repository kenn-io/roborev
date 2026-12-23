package prompt

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestRenderSinglePromptBodyUsesNestedSections(t *testing.T) {
	ctx := TemplateContext{
		Review: &ReviewTemplateContext{
			Optional: ReviewOptionalContext{
				ProjectGuidelines: &MarkdownSection{
					Heading: "## Project Guidelines",
					Body:    "Prefer composition over inheritance.",
				},
				AdditionalContext: "## Pull Request Discussion\n\nNewest comment first.\n\n",
				PreviousReviews: []PreviousReviewTemplateContext{{
					Commit:    "abc1234",
					Available: true,
					Output:    "Found a bug",
					Comments:  []ReviewCommentTemplateContext{{Responder: "alice", Response: "Known issue"}},
				}},
				PreviousAttempts: []ReviewAttemptTemplateContext{{
					Label:    "Review Attempt 1",
					Agent:    "test",
					When:     "2026-04-05 10:00",
					Output:   "Still failing",
					Comments: []ReviewCommentTemplateContext{{Responder: "bob", Response: "Will fix"}},
				}},
			},
			Subject: SubjectContext{
				Single: &SingleSubjectContext{
					Commit:  "abc1234",
					Subject: "template prompt rendering",
					Author:  "Test User",
				},
			},
			Diff: DiffContext{
				Heading: "### Diff",
				Body:    "```diff\n+line\n```\n",
			},
		},
	}

	body, err := renderSinglePromptContext(ctx)
	require.NoError(t, err)

	assert := assert.New(t)
	assert.Contains(body, "## Project Guidelines")
	assert.Contains(body, "These guidelines supplement the default review criteria")
	assert.Contains(body, "## Pull Request Discussion")
	assert.Contains(body, "## Previous Reviews")
	assert.Contains(body, "Found a bug")
	assert.Contains(body, "Known issue")
	assert.Contains(body, "## Previous Review Attempts")
	assert.Contains(body, "Review Attempt 1")
	assert.Contains(body, "Will fix")
	assert.Contains(body, "## Current Commit")
	assert.Contains(body, "**Subject:** template prompt rendering")
	assert.Contains(body, "### Diff")
}

func TestRenderRangePromptUsesNestedSections(t *testing.T) {
	ctx := TemplateContext{
		Review: &ReviewTemplateContext{
			Optional: ReviewOptionalContext{
				AdditionalContext: "## Pull Request Discussion\n\nNewest comment first.\n\n",
			},
			Subject: SubjectContext{
				Range: &RangeSubjectContext{
					Entries: []RangeEntryContext{{Commit: "abc1234", Subject: "first"}, {Commit: "def5678", Subject: "second"}},
				},
			},
			Diff: DiffContext{
				Heading: "### Combined Diff",
				Body:    "```diff\n+line\n```\n",
			},
		},
	}

	body, err := renderRangePromptContext(ctx)
	require.NoError(t, err)

	assert := assert.New(t)
	assert.Contains(body, "## Pull Request Discussion")
	assert.Contains(body, "## Commit Range")
	assert.Contains(body, "Reviewing 2 commits:")
	assert.Contains(body, "- abc1234 first")
	assert.Contains(body, "- def5678 second")
	assert.Contains(body, "### Combined Diff")
}

func TestRenderDirtyPromptUsesNestedSections(t *testing.T) {
	ctx := TemplateContext{
		Review: &ReviewTemplateContext{
			Optional: ReviewOptionalContext{
				AdditionalContext: "## Pull Request Discussion\n\nNewest comment first.\n\n",
			},
			Subject: SubjectContext{
				Dirty: &DirtySubjectContext{
					Description: "The following changes have not yet been committed.",
				},
			},
			Diff: DiffContext{
				Heading: "### Diff",
				Body:    "```diff\n+line\n```\n",
			},
		},
	}

	body, err := renderDirtyPromptContext(ctx)
	require.NoError(t, err)

	assert := assert.New(t)
	assert.Contains(body, "## Pull Request Discussion")
	assert.Contains(body, "## Uncommitted Changes")
	assert.Contains(body, "The following changes have not yet been committed.")
	assert.Contains(body, "### Diff")
}

func TestRenderAddressPromptUsesNestedSections(t *testing.T) {
	view := AddressTemplateContext{
		ProjectGuidelines: &MarkdownSection{
			Heading: "## Project Guidelines",
			Body:    "Keep it simple.",
		},
		ToolAttempts:   []AddressAttemptTemplateContext{{Responder: "roborev-fix", Response: "Tried a narrow fix", When: "2026-04-04 12:00"}},
		UserComments:   []AddressAttemptTemplateContext{{Responder: "alice", Response: "This is a false positive", When: "2026-04-04 13:00"}},
		SeverityFilter: "Only address medium and higher findings.\n\n",
		ReviewFindings: "- medium: do the thing",
		OriginalDiff:   "diff --git a/a b/a\n+line\n",
		JobID:          42,
	}

	body, err := renderAddressPromptContext(TemplateContext{Address: &view})
	require.NoError(t, err)

	assert := assert.New(t)
	assert.Contains(body, "## Project Guidelines")
	assert.Contains(body, "## Previous Addressing Attempts")
	assert.Contains(body, "roborev-fix")
	assert.Contains(body, "## User Comments")
	assert.Contains(body, "alice")
	assert.Contains(body, "false positive")
	assert.Contains(body, "## Review Findings to Address (Job 42)")
	assert.Contains(body, "## Original Commit Diff (for context)")
}

func TestRenderAddressPromptOmitsOptionalSectionsWhenEmpty(t *testing.T) {
	body, err := renderAddressPromptContext(TemplateContext{
		Address: &AddressTemplateContext{ReviewFindings: "finding", JobID: 1},
	})
	require.NoError(t, err)
	assert.NotContains(t, body, "## Previous Addressing Attempts")
	assert.NotContains(t, body, "## Original Commit Diff")
}

func TestRenderSystemPromptUsesTemplateData(t *testing.T) {
	body, err := renderSystemPrompt("default_review.md.gotmpl", SystemTemplateContext{
		NoSkillsInstruction: noSkillsInstruction,
		CurrentDate:         "2030-06-15",
	})
	require.NoError(t, err)

	assert.Contains(t, body, "You are a code reviewer")
	assert.Contains(t, body, "Do NOT use any external skills")
	assert.Contains(t, body, "Current date: 2030-06-15 (UTC)")
}

func TestRenderSinglePromptPreservesRawText(t *testing.T) {
	ctx := TemplateContext{
		Review: &ReviewTemplateContext{
			Optional: ReviewOptionalContext{
				ProjectGuidelines: &MarkdownSection{
					Heading: "## Project Guidelines",
					Body:    "context with <tag> & symbols > keep",
				},
			},
			Subject: SubjectContext{
				Single: &SingleSubjectContext{
					Commit:  "abc1234",
					Subject: "required <input> && output > all",
					Author:  "overflow uses <, >, and &",
				},
			},
			Diff: DiffContext{
				Heading: "### Diff",
				Body:    "```diff\n+ use <raw> & keep > unchanged\n```\n",
			},
		},
	}

	body, err := renderSinglePromptContext(ctx)
	require.NoError(t, err)
	assert := assert.New(t)
	assert.Contains(body, "context with <tag> & symbols > keep")
	assert.Contains(body, "required <input> && output > all")
	assert.Contains(body, "overflow uses <, >, and &")
	assert.Contains(body, "+ use <raw> & keep > unchanged")
}

func TestBuildAdditionalContextSectionTrimsAndFormats(t *testing.T) {
	body := buildAdditionalContextSection("\n## Pull Request Discussion\n\nNewest comment first.\n")
	assert.Equal(t, "## Pull Request Discussion\n\nNewest comment first.\n\n", body)
}

func TestBuildProjectGuidelinesSectionViewTrimsAndFormats(t *testing.T) {
	section := buildProjectGuidelinesSectionView("\nPrefer composition over inheritance.\n")
	require.NotNil(t, section)
	assert.Equal(t, "## Project Guidelines", section.Heading)
	assert.Equal(t, "Prefer composition over inheritance.", section.Body)
}

func TestHistoricalReviewContextPreviousReviewViewsPreserveChronologicalOrder(t *testing.T) {
	views := previousReviewViews([]HistoricalReviewContext{
		{SHA: "bbbbbbb", Review: &storage.Review{
			VerdictBool: testutil.ReviewFixtureVerdict("second"), Output: "second",
		}},
		{SHA: "aaaaaaa", Review: &storage.Review{
			VerdictBool: testutil.ReviewFixtureVerdict("first"), Output: "first",
		}},
	})
	require.Len(t, views, 2)
	assert.Equal(t, "bbbbbbb", views[0].Commit)
	assert.Equal(t, "aaaaaaa", views[1].Commit)
}

func TestInRangeReviewViewsUsesStoredVerdict(t *testing.T) {
	failed := 0
	views := inRangeReviewViews([]HistoricalReviewContext{{
		SHA: "aaaaaaa",
		Review: &storage.Review{
			Output:      "No issues found in the summary.",
			VerdictBool: &failed,
		},
	}})

	require.Len(t, views, 1)
	assert.Equal(t, "failed", views[0].Verdict)
}

func TestPreviousAttemptViewsFromContextsPreserveOrderAndMetadata(t *testing.T) {
	parsed, err := time.Parse("2006-01-02 15:04", "2026-04-05 10:00")
	require.NoError(t, err)
	views := previousAttemptViewsFromContexts([]reviewAttemptContext{{
		Review: storage.Review{
			Agent:     "test",
			Output:    "first",
			CreatedAt: parsed,
		},
		Responses: []storage.Response{{Responder: "bob", Response: "Will fix"}},
	}})
	require.Len(t, views, 1)
	assert := assert.New(t)
	assert.Equal("Review Attempt 1", views[0].Label)
	assert.Equal("test", views[0].Agent)
	assert.Equal("2026-04-05 10:00", views[0].When)
	assert.Equal("first", views[0].Output)
	assert.Equal([]ReviewCommentTemplateContext{{Responder: "bob", Response: "Will fix"}}, views[0].Comments)
}
