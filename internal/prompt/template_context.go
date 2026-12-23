package prompt

type TemplateContext struct {
	Review  *ReviewTemplateContext
	Address *AddressTemplateContext
	System  *SystemTemplateContext
}

type ReviewTemplateContext struct {
	Optional ReviewOptionalContext
	Subject  SubjectContext
	Diff     DiffContext
}

type ReviewOptionalContext struct {
	ProjectGuidelines     *MarkdownSection
	KataContext           *MarkdownSection
	SessionContext        *MarkdownSection
	AdditionalContext     string
	DependencyMetadata    string
	Toolchain             string
	PreviousReviews       []PreviousReviewTemplateContext
	InRangeReviews        []InRangeReviewTemplateContext
	PriorRangeReviewsFile string
	CommitComments        []ReviewCommentTemplateContext
	PreviousAttempts      []ReviewAttemptTemplateContext
}

func (o ReviewOptionalContext) PriorRangeReviewsXMLPath() string {
	return escapeXML(o.PriorRangeReviewsFile)
}

type SubjectContext struct {
	Single *SingleSubjectContext
	Range  *RangeSubjectContext
	Dirty  *DirtySubjectContext
}

type SingleSubjectContext struct {
	Commit  string
	Subject string
	Author  string
	Message string
}

type RangeSubjectContext struct {
	Count       int
	PullRequest *PullRequestContext
	Entries     []RangeEntryContext
}

// PullRequestContext is the escaped title and description of the pull
// request whose commits a range review covers.
type PullRequestContext struct {
	Title       string
	Description string
}

type RangeEntryContext struct {
	Commit  string
	Subject string
	Message string
}

type DirtySubjectContext struct {
	Description string
}

type DiffContext struct {
	Heading string
	Body    string
}

type AddressTemplateContext struct {
	ProjectGuidelines *MarkdownSection
	PreviousPlans     string
	ToolAttempts      []AddressAttemptTemplateContext
	UserComments      []AddressAttemptTemplateContext
	KataDiscussion    string
	SeverityFilter    string
	ReviewFindings    string
	OriginalDiff      string
	JobID             int64
}

type SystemTemplateContext struct {
	// ReviewSubject is "commit", "range", or "dirty" for general code
	// reviews, and empty for every other prompt type.
	ReviewSubject                    string
	NoSkillsInstruction              string
	AntiTestSlopInstruction          string
	ToolchainVerificationInstruction string
	CurrentDate                      string
}

type MarkdownSection struct {
	Heading string
	Body    string
}

type ReviewCommentTemplateContext struct {
	Responder string
	Response  string
}

type PreviousReviewTemplateContext struct {
	Commit         string
	Output         string
	Comments       []ReviewCommentTemplateContext
	KataDiscussion string
	Available      bool
}

type InRangeReviewTemplateContext struct {
	Commit         string
	Agent          string
	Verdict        string
	Output         string
	Comments       []ReviewCommentTemplateContext
	KataDiscussion string
}

type ReviewAttemptTemplateContext struct {
	Label          string
	Agent          string
	When           string
	Output         string
	Comments       []ReviewCommentTemplateContext
	KataDiscussion string
}

type AddressAttemptTemplateContext struct {
	Responder string
	Response  string
	When      string
}
