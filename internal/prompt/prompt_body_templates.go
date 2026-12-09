package prompt

import (
	"bytes"
	"slices"
	"strconv"
	"strings"
	"text/template"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/storage"
)

type markdownSectionView = MarkdownSection

type reviewCommentView = ReviewCommentTemplateContext

type previousReviewView = PreviousReviewTemplateContext

type reviewAttemptView = ReviewAttemptTemplateContext

type optionalSectionsView = ReviewOptionalContext

type currentCommitSectionView = SingleSubjectContext

type commitRangeEntryView = RangeEntryContext

type commitRangeSectionView = RangeSubjectContext

type dirtyChangesSectionView = DirtySubjectContext

type diffSectionView struct {
	Heading  string
	Body     string
	Fallback string
}

type singlePromptView struct {
	Optional optionalSectionsView
	Current  currentCommitSectionView
	Diff     diffSectionView
}

type rangePromptView struct {
	Optional optionalSectionsView
	Current  commitRangeSectionView
	Diff     diffSectionView
}

type dirtyPromptView struct {
	Optional optionalSectionsView
	Current  dirtyChangesSectionView
	Diff     diffSectionView
}

type addressAttemptView = AddressAttemptTemplateContext

type addressPromptView = AddressTemplateContext

type reviewAttemptContext struct {
	Review         storage.Review
	Responses      []storage.Response
	KataDiscussion string
}

type systemPromptView = SystemTemplateContext

type inlineDiffView struct {
	Body string
}

type dirtyTruncatedDiffFallbackView struct {
	Body string
}

var promptTemplates = template.Must(template.New("prompt-templates").Funcs(template.FuncMap{
	"indent": indentLines,
}).ParseFS(
	templateFS,
	"templates/*.md.gotmpl",
))

// indentLines prefixes every non-empty line so multi-line text stays inside
// the Markdown list item that introduces it.
func indentLines(prefix, text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if line != "" {
			lines[i] = prefix + line
		}
	}
	return strings.Join(lines, "\n")
}

func fallbackContextFromDiffSection(view diffSectionView) FallbackContext {
	if view.Fallback == "" {
		return FallbackContext{}
	}
	return FallbackContext{Mode: FallbackModeGeneric, Text: view.Fallback}
}

func templateContextFromSingleView(view singlePromptView) TemplateContext {
	single := view.Current
	return TemplateContext{
		Review: &ReviewTemplateContext{
			Kind:     ReviewKindSingle,
			Optional: view.Optional.Clone(),
			Subject:  SubjectContext{Single: &single},
			Diff:     DiffContext{Heading: view.Diff.Heading, Body: view.Diff.Body},
			Fallback: fallbackContextFromDiffSection(view.Diff),
		},
	}
}

func templateContextFromRangeView(view rangePromptView) TemplateContext {
	rangeCtx := view.Current
	rangeCtx.Entries = slices.Clone(view.Current.Entries)
	return TemplateContext{
		Review: &ReviewTemplateContext{
			Kind:     ReviewKindRange,
			Optional: view.Optional.Clone(),
			Subject:  SubjectContext{Range: &rangeCtx},
			Diff:     DiffContext{Heading: view.Diff.Heading, Body: view.Diff.Body},
			Fallback: fallbackContextFromDiffSection(view.Diff),
		},
	}
}

func templateContextFromDirtyView(view dirtyPromptView) TemplateContext {
	fallback := fallbackContextFromDiffSection(view.Diff)
	if fallback.Text != "" {
		fallback.Mode = FallbackModeDirty
		fallback.Dirty = &DirtyFallbackContext{Body: fallback.Text}
		fallback.Text = ""
	}
	dirty := view.Current
	return TemplateContext{
		Review: &ReviewTemplateContext{
			Kind:     ReviewKindDirty,
			Optional: view.Optional.Clone(),
			Subject:  SubjectContext{Dirty: &dirty},
			Diff:     DiffContext{Heading: view.Diff.Heading, Body: view.Diff.Body},
			Fallback: fallback,
		},
	}
}

func templateContextFromAddressView(view addressPromptView) TemplateContext {
	addr := view.Clone()
	return TemplateContext{Address: &addr}
}

func templateContextFromSystemView(view systemPromptView) TemplateContext {
	sys := view
	return TemplateContext{System: &sys}
}

func renderSinglePromptContext(ctx TemplateContext) (string, error) {
	return executePromptTemplate("assembled_single.md.gotmpl", ctx)
}

func renderRangePromptContext(ctx TemplateContext) (string, error) {
	return executePromptTemplate("assembled_range.md.gotmpl", ctx)
}

func renderDirtyPromptContext(ctx TemplateContext) (string, error) {
	return executePromptTemplate("assembled_dirty.md.gotmpl", ctx)
}

func renderAddressPromptContext(ctx TemplateContext) (string, error) {
	return executePromptTemplate("assembled_address.md.gotmpl", ctx)
}

func renderSinglePrompt(view singlePromptView) (string, error) {
	return renderSinglePromptContext(templateContextFromSingleView(view))
}

func renderRangePrompt(view rangePromptView) (string, error) {
	return renderRangePromptContext(templateContextFromRangeView(view))
}

func renderDirtyPrompt(view dirtyPromptView) (string, error) {
	return renderDirtyPromptContext(templateContextFromDirtyView(view))
}

func renderAddressPrompt(view addressPromptView) (string, error) {
	return renderAddressPromptContext(templateContextFromAddressView(view))
}

func fitSinglePromptContext(limit int, ctx TemplateContext) (string, error) {
	body, err := renderSinglePromptContext(ctx)
	if err != nil {
		return "", err
	}
	if len(body) <= limit {
		return body, nil
	}

	for ctx.Review != nil && ctx.Review.Optional.TrimNext() {
		body, err = renderSinglePromptContext(ctx)
		if err != nil {
			return "", err
		}
		if len(body) <= limit {
			return body, nil
		}
	}

	if ctx.Review != nil && ctx.Review.Subject.TrimSingleMessage() {
		body, err = renderSinglePromptContext(ctx)
		if err != nil {
			return "", err
		}
		if len(body) <= limit {
			return body, nil
		}
	}

	if ctx.Review != nil && ctx.Review.Subject.TrimSingleAuthor() {
		body, err = renderSinglePromptContext(ctx)
		if err != nil {
			return "", err
		}
		if len(body) <= limit {
			return body, nil
		}
	}

	for ctx.Review != nil && ctx.Review.Subject.Single != nil && len(body) > limit && ctx.Review.Subject.Single.Subject != "" {
		overflow := len(body) - limit
		ctx.Review.Subject.TrimSingleSubjectTo(max(0, len(ctx.Review.Subject.Single.Subject)-overflow))
		body, err = renderSinglePromptContext(ctx)
		if err != nil {
			return "", err
		}
	}

	return hardCapPrompt(body, limit), nil
}

func fitSinglePrompt(limit int, view singlePromptView) (string, error) {
	return fitSinglePromptContext(limit, templateContextFromSingleView(view))
}

func fitRangePromptContext(limit int, ctx TemplateContext) (string, error) {
	_, body, err := trimRangePromptContext(limit, ctx)
	if err != nil {
		return "", err
	}
	return hardCapPrompt(body, limit), nil
}

func fitRangePrompt(limit int, view rangePromptView) (string, error) {
	return fitRangePromptContext(limit, templateContextFromRangeView(view))
}

func trimRangePromptContext(limit int, ctx TemplateContext) (TemplateContext, string, error) {
	ctx = ctx.Clone()
	body, err := renderRangePromptContext(ctx)
	if err != nil {
		return TemplateContext{}, "", err
	}
	if len(body) <= limit {
		return ctx, body, nil
	}

	for ctx.Review != nil && ctx.Review.Optional.TrimNext() {
		body, err = renderRangePromptContext(ctx)
		if err != nil {
			return TemplateContext{}, "", err
		}
		if len(body) <= limit {
			return ctx, body, nil
		}
	}

	if ctx.Review != nil && len(body) > limit && ctx.Review.Subject.DropPullRequest() {
		body, err = renderRangePromptContext(ctx)
		if err != nil {
			return TemplateContext{}, "", err
		}
	}

	for ctx.Review != nil && len(body) > limit && ctx.Review.Subject.BlankNextRangeSubject() {
		body, err = renderRangePromptContext(ctx)
		if err != nil {
			return TemplateContext{}, "", err
		}
	}

	for ctx.Review != nil && len(body) > limit && ctx.Review.Subject.DropLastRangeEntry() {
		body, err = renderRangePromptContext(ctx)
		if err != nil {
			return TemplateContext{}, "", err
		}
	}

	return ctx, body, nil
}

func fitDirtyPromptContext(limit int, ctx TemplateContext) (string, error) {
	body, err := renderDirtyPromptContext(ctx)
	if err != nil {
		return "", err
	}
	if len(body) <= limit {
		return body, nil
	}

	for ctx.Review != nil && ctx.Review.Optional.TrimNext() {
		body, err = renderDirtyPromptContext(ctx)
		if err != nil {
			return "", err
		}
		if len(body) <= limit {
			return body, nil
		}
	}

	return hardCapPrompt(body, limit), nil
}

func fitDirtyPrompt(limit int, view dirtyPromptView) (string, error) {
	return fitDirtyPromptContext(limit, templateContextFromDirtyView(view))
}

func trimOptionalSections(view *optionalSectionsView) bool {
	if view == nil {
		return false
	}
	return view.TrimNext()
}

func renderSystemPrompt(name string, view systemPromptView) (string, error) {
	return executePromptTemplate(name, templateContextFromSystemView(view))
}

func renderAddressPromptFromSections(view addressPromptView) (string, error) {
	return renderAddressPrompt(view)
}

func renderOptionalSectionsFromView(view optionalSectionsView) (string, error) {
	body, err := executePromptTemplate("optional_sections", view)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(body), nil
}

func renderCommitRangeRequired(view commitRangeSectionView) (string, error) {
	return executePromptTemplate("commit_range_required", view)
}

func renderCommitRangeOverflow(view commitRangeSectionView) (string, error) {
	return executePromptTemplate("commit_range_overflow", view)
}

func renderDiffBlock(view diffSectionView) (string, error) {
	ctx := ReviewTemplateContext{
		Diff:     DiffContext{Heading: view.Heading, Body: view.Body},
		Fallback: fallbackContextFromDiffSection(view),
	}
	return executePromptTemplate("diff_block", ctx)
}

func renderInlineDiff(body string) (string, error) {
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return executePromptTemplate("inline_diff", inlineDiffView{Body: body})
}

func renderDirtyTruncatedDiffFallback(body string) (string, error) {
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return executePromptTemplate("dirty_truncated_diff_fallback", dirtyTruncatedDiffFallbackView{Body: body})
}

func previousReviewViews(contexts []HistoricalReviewContext) []previousReviewView {
	views := make([]previousReviewView, 0, len(contexts))
	for _, ctx := range contexts {
		view := previousReviewView{Commit: gitrepo.ShortSHA(ctx.SHA)}
		if ctx.Review != nil {
			view.Available = true
			view.Output = ctx.Review.Output
		}
		view.KataDiscussion = ctx.KataDiscussion
		if len(ctx.Responses) > 0 {
			view.Comments = make([]reviewCommentView, 0, len(ctx.Responses))
			for _, resp := range ctx.Responses {
				view.Comments = append(view.Comments, reviewCommentView{Responder: resp.Responder, Response: resp.Response})
			}
		}
		views = append(views, view)
	}
	return views
}

func inRangeReviewViews(contexts []HistoricalReviewContext) []InRangeReviewTemplateContext {
	views := make([]InRangeReviewTemplateContext, 0, len(contexts))
	for _, ctx := range contexts {
		if ctx.Review == nil {
			continue
		}
		verdictLabel := "unknown"
		switch ctx.Review.Verdict() {
		case "P":
			verdictLabel = "passed"
		case "F":
			verdictLabel = "failed"
		}
		view := InRangeReviewTemplateContext{
			Commit:         gitrepo.ShortSHA(ctx.SHA),
			Agent:          ctx.Review.Agent,
			Verdict:        verdictLabel,
			Output:         ctx.Review.Output,
			KataDiscussion: ctx.KataDiscussion,
		}
		if len(ctx.Responses) > 0 {
			view.Comments = make([]reviewCommentView, 0, len(ctx.Responses))
			for _, resp := range ctx.Responses {
				view.Comments = append(view.Comments, reviewCommentView{Responder: resp.Responder, Response: resp.Response})
			}
		}
		views = append(views, view)
	}
	return views
}

func renderPreviousReviewsFromContexts(contexts []HistoricalReviewContext) (string, error) {
	return renderOptionalSectionsFromView(optionalSectionsView{PreviousReviews: previousReviewViews(contexts)})
}

func reviewAttemptViews(reviews []storage.Review) []reviewAttemptView {
	views := make([]reviewAttemptView, 0, len(reviews))
	for i, review := range reviews {
		when := ""
		if !review.CreatedAt.IsZero() {
			when = review.CreatedAt.Format("2006-01-02 15:04")
		}
		views = append(views, reviewAttemptView{
			Label:  "Review Attempt " + strconv.Itoa(i+1),
			Agent:  review.Agent,
			When:   when,
			Output: review.Output,
		})
	}
	return views
}

func renderPreviousAttemptsFromReviews(reviews []storage.Review) (string, error) {
	return renderOptionalSectionsFromView(optionalSectionsView{PreviousAttempts: reviewAttemptViews(reviews)})
}

func previousAttemptViewsFromContexts(attempts []reviewAttemptContext) []reviewAttemptView {
	views := make([]reviewAttemptView, 0, len(attempts))
	for i, attempt := range attempts {
		view := reviewAttemptView{
			Label:          "Review Attempt " + strconv.Itoa(i+1),
			Agent:          attempt.Review.Agent,
			Output:         attempt.Review.Output,
			KataDiscussion: attempt.KataDiscussion,
		}
		if !attempt.Review.CreatedAt.IsZero() {
			view.When = attempt.Review.CreatedAt.Format("2006-01-02 15:04")
		}
		if len(attempt.Responses) > 0 {
			view.Comments = make([]reviewCommentView, 0, len(attempt.Responses))
			for _, resp := range attempt.Responses {
				view.Comments = append(view.Comments, reviewCommentView{Responder: resp.Responder, Response: resp.Response})
			}
		}
		views = append(views, view)
	}
	return views
}

func executePromptTemplate(name string, view any) (string, error) {
	var buf bytes.Buffer
	if err := promptTemplates.ExecuteTemplate(&buf, name, view); err != nil {
		return "", err
	}
	return buf.String(), nil
}
