package daemon

import "go.kenn.io/roborev/internal/daemon/cipoll"

// skipReviewLabel is the skip produced by a PR labeled skip-review.
var skipReviewLabel = cipoll.CiSkip{
	Description: "Review skipped: label skip-review",
	Reason:      `it has label "skip-review"`,
}
