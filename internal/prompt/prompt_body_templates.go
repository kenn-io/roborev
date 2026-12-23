package prompt

import (
	"bytes"
	"strconv"
	"strings"
	"text/template"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/storage"
)

type reviewAttemptContext struct {
	Review         storage.Review
	Responses      []storage.Response
	KataDiscussion string
}

type inlineDiffView struct {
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

func renderSystemPrompt(name string, view SystemTemplateContext) (string, error) {
	return executePromptTemplate(name, TemplateContext{System: &view})
}

func renderInlineDiff(body string) (string, error) {
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return executePromptTemplate("inline_diff", inlineDiffView{Body: body})
}

func previousReviewViews(contexts []HistoricalReviewContext) []PreviousReviewTemplateContext {
	views := make([]PreviousReviewTemplateContext, 0, len(contexts))
	for _, ctx := range contexts {
		view := PreviousReviewTemplateContext{Commit: gitrepo.ShortSHA(ctx.SHA)}
		if ctx.Review != nil {
			view.Available = true
			view.Output = ctx.Review.Output
		}
		view.KataDiscussion = ctx.KataDiscussion
		view.Comments = reviewCommentViews(ctx.Responses)
		views = append(views, view)
	}
	return views
}

func inRangeReviewViews(contexts []HistoricalReviewContext) []InRangeReviewTemplateContext {
	views := make([]InRangeReviewTemplateContext, 0, len(contexts))
	for _, ctx := range contexts {
		if ctx.Review == nil {
			if len(ctx.Responses) > 0 {
				views = append(views, InRangeReviewTemplateContext{Commit: gitrepo.ShortSHA(ctx.SHA), Comments: reviewCommentViews(ctx.Responses)})
			}
			continue
		}
		verdictLabel := "unknown"
		switch ctx.Review.Verdict() {
		case "P":
			verdictLabel = "passed"
		case "F":
			verdictLabel = "failed"
		}
		views = append(views, InRangeReviewTemplateContext{
			Commit:         gitrepo.ShortSHA(ctx.SHA),
			Agent:          ctx.Review.Agent,
			Verdict:        verdictLabel,
			Output:         ctx.Review.Output,
			KataDiscussion: ctx.KataDiscussion,
			Comments:       reviewCommentViews(ctx.Responses),
		})
	}
	return views
}

func previousAttemptViewsFromContexts(attempts []reviewAttemptContext) []ReviewAttemptTemplateContext {
	views := make([]ReviewAttemptTemplateContext, 0, len(attempts))
	for i, attempt := range attempts {
		view := ReviewAttemptTemplateContext{
			Label:          "Review Attempt " + strconv.Itoa(i+1),
			Agent:          attempt.Review.Agent,
			Output:         attempt.Review.Output,
			KataDiscussion: attempt.KataDiscussion,
			Comments:       reviewCommentViews(attempt.Responses),
		}
		if !attempt.Review.CreatedAt.IsZero() {
			view.When = attempt.Review.CreatedAt.Format("2006-01-02 15:04")
		}
		views = append(views, view)
	}
	return views
}

func reviewCommentViews(responses []storage.Response) []ReviewCommentTemplateContext {
	if len(responses) == 0 {
		return nil
	}
	comments := make([]ReviewCommentTemplateContext, 0, len(responses))
	for _, resp := range responses {
		comments = append(comments, ReviewCommentTemplateContext{Responder: resp.Responder, Response: resp.Response})
	}
	return comments
}

func executePromptTemplate(name string, view any) (string, error) {
	var buf bytes.Buffer
	if err := promptTemplates.ExecuteTemplate(&buf, name, view); err != nil {
		return "", err
	}
	return buf.String(), nil
}
