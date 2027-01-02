package workerpool

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestSessionContextJobGating(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	base := repo.CommitFile("base.txt", "base\n", "base")
	sha := repo.CommitFile("feature.txt", "new\n", "feature\n\nAgent-Session: codex:fixture")
	cfg := config.DefaultConfig()
	cfg.SessionContext.Mode = "on"
	pool := NewWorkerPool(nil, daemontest.NewStaticConfig(cfg), 1, events.NewBroadcaster(), nil, nil)
	checkout := preparedJobCheckout{promptRepoPath: repo.Path()}
	cases := []struct {
		name, kind, source string
		want               bool
	}{
		{"review", storage.JobTypeReview, "", true},
		{"range", storage.JobTypeRange, "", true},
		{"ci", storage.JobTypeReview, storage.JobSourceCI, false},
		{"rebuttal", storage.JobTypeReview, storage.JobSourceRebuttal, false},
		{"dirty", storage.JobTypeDirty, "", false},
		{"goal", storage.JobTypeGoalReview, "", false},
		{"synthesis", storage.JobTypeSynthesis, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref := sha
			if tc.kind == storage.JobTypeRange {
				ref = base + ".." + sha
			}
			job := &storage.ReviewJob{JobType: tc.kind, Source: tc.source, GitRef: ref}
			out, err := pool.basePromptBuilderForJob(t.Context(), checkout, job, cfg).Build(ref, 0, "test", "", "")
			require.NoError(t, err)
			if tc.want {
				require.Contains(t, out, "Agent Session Context")
			} else {
				require.NotContains(t, out, "Agent Session Context")
			}
		})
	}
}
