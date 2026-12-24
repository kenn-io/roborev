package daemon

import (
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/storage"
)

// configuredPanelMembers returns one member per configured panel slot. The
// parts that replaced a split member share its slot and come after it, so they
// are dropped and the split member stands for the whole slot again.
func configuredPanelMembers(members []storage.ReviewJob) []storage.ReviewJob {
	type slot struct {
		name  string
		index int
	}
	split := make(map[slot]int64)
	for _, m := range members {
		if reviewplan.IsSplitMember(string(m.Status), m.SkipReason) {
			key := slot{m.PanelMemberName, m.PanelMemberIndex}
			if first, ok := split[key]; !ok || m.ID < first {
				split[key] = m.ID
			}
		}
	}
	if len(split) == 0 {
		return members
	}
	kept := make([]storage.ReviewJob, 0, len(members))
	for _, m := range members {
		if first, ok := split[slot{m.PanelMemberName, m.PanelMemberIndex}]; ok && m.ID > first {
			continue
		}
		kept = append(kept, m)
	}
	return kept
}
