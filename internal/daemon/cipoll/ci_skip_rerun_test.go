package cipoll

// skipReviewLabel is the skip produced by a PR labeled skip-review.
var skipReviewLabel = CiSkip{
	Description: "Review skipped: label skip-review",
	Reason:      `it has label "skip-review"`,
}
