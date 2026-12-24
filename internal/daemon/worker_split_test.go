package daemon

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/storage"
)

func TestConfiguredPanelMembersDropsSplitParts(t *testing.T) {
	members := []storage.ReviewJob{
		{ID: 1, PanelMemberName: "default", PanelMemberIndex: 0, Status: storage.JobStatusSkipped, SkipReason: reviewplan.SplitReviewReason},
		{ID: 2, PanelMemberName: "security", PanelMemberIndex: 1, Status: storage.JobStatusDone},
		{ID: 3, PanelMemberName: "default", PanelMemberIndex: 0, Status: storage.JobStatusDone},
		{ID: 4, PanelMemberName: "default", PanelMemberIndex: 0, Status: storage.JobStatusSkipped, SkipReason: reviewplan.SplitReviewReason},
		{ID: 5, PanelMemberName: "default", PanelMemberIndex: 0, Status: storage.JobStatusDone},
	}
	var ids []int64
	for _, m := range configuredPanelMembers(members) {
		ids = append(ids, m.ID)
	}
	assert.Equal(t, []int64{1, 2}, ids, "each configured member reruns once, as the whole change")

	unsplit := members[1:3]
	assert.Equal(t, unsplit, configuredPanelMembers(unsplit))
}
