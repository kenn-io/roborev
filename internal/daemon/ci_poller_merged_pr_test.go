package daemon

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestShouldKeepPanelPRForMergedAndClosed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		target panelPostTarget
		want   bool
	}{
		{name: "open PR stays alive", target: panelPostTarget{Open: true, Merged: false}, want: true},
		{name: "merged PR stays alive", target: panelPostTarget{Open: false, Merged: true}, want: true},
		{name: "closed unmerged PR cancels", target: panelPostTarget{Open: false, Merged: false}, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &CIPoller{
				prPostTargetFn: func(context.Context, string, int) (panelPostTarget, error) {
					return tc.target, nil
				},
			}
			assert.Equal(t, tc.want, p.shouldKeepPanelPR(context.Background(), "org/repo", 42))
		})
	}
}
