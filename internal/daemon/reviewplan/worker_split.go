package reviewplan

import (
	"go.kenn.io/roborev/internal/storage"
)

// SplitReviewReason is the skip reason of a CI panel member replaced by
// reviews of parts of its diff.
const SplitReviewReason = "split into smaller reviews: the agent could not read the whole change"

// IsSplitMember reports whether a panel member was replaced by reviews of
// parts of its diff.
func IsSplitMember(status, skipReason string) bool {
	return status == string(storage.JobStatusSkipped) && skipReason == SplitReviewReason
}
