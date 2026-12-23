package daemon

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/roborev/internal/config"
)

func TestShouldKeepPanelPRForMergedAndClosed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name                  string
		completeMergedReviews bool
		target                panelPostTarget
		want                  bool
	}{
		{
			name:                  "open PR stays alive by default",
			completeMergedReviews: false,
			target:                panelPostTarget{Open: true, Merged: false},
			want:                  true,
		},
		{
			name:                  "merged PR cancels by default",
			completeMergedReviews: false,
			target:                panelPostTarget{Open: false, Merged: true},
			want:                  false,
		},
		{
			name:                  "merged PR stays alive when complete_merged_reviews enabled",
			completeMergedReviews: true,
			target:                panelPostTarget{Open: false, Merged: true},
			want:                  true,
		},
		{
			name:                  "closed unmerged PR cancels even when complete_merged_reviews enabled",
			completeMergedReviews: true,
			target:                panelPostTarget{Open: false, Merged: false},
			want:                  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{
				CI: config.CIConfig{
					CompleteMergedReviews: tc.completeMergedReviews,
				},
			}
			p := &CIPoller{
				cfgGetter: NewStaticConfig(cfg),
				prPostTargetFn: func(context.Context, string, int) (panelPostTarget, error) {
					return tc.target, nil
				},
			}
			assert.Equal(t, tc.want, p.shouldKeepPanelPR(context.Background(), "org/repo", 42))
		})
	}
}
