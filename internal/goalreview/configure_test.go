package goalreview

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestSelectReplacesConfiguredPair(t *testing.T) {
	repo := &config.RepoConfig{GoalReview: config.GoalReviewConfig{SpecFile: new("configured-spec.md"), PlanFile: new("configured-plan.md")}}
	for _, tc := range []struct {
		name       string
		spec, plan *string
		want       Selection
	}{
		{"configured", nil, nil, Selection{SpecFile: "configured-spec.md", PlanFile: "configured-plan.md"}},
		{"spec override", new("chosen-spec.md"), nil, Selection{SpecFile: "chosen-spec.md"}},
		{"plan override", nil, new("chosen-plan.md"), Selection{PlanFile: "chosen-plan.md"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selection, err := Select(repo, tc.spec, tc.plan)
			require.NoError(t, err)
			assert.Equal(t, tc.want, selection)
		})
	}
}
