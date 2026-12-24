package daemon

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

func TestWorkerFallbackLadderWalksOrderedTargetsAndSkipsCooldown(t *testing.T) {
	t.Parallel()

	db, err := storage.Open(t.TempDir() + "/reviews.db")
	require.NoError(t, err)
	defer db.Close()

	repo, err := db.GetOrCreateRepo(t.TempDir())
	require.NoError(t, err)
	commit, err := db.GetOrCreateCommit(repo.ID, "abc1234", "author", "subject", time.Now())
	require.NoError(t, err)

	memberCfg, err := json.Marshal(config.ResolvedMember{
		Name:     "pi-deepseek",
		Agent:    "pi",
		Provider: "cliproxyapi",
		Model:    "deepseek-v4.1-flash",
		Fallbacks: []config.FallbackTarget{
			{Agent: "pi", Provider: "cliproxyapi", Model: "qwen3-235b-a22b-2507"},
			{Agent: "pi", Provider: "cliproxyapi", Model: "free"},
			{Agent: "opencode", Model: "shunkakinoki/free"},
		},
	})
	require.NoError(t, err)

	job, err := db.EnqueueJob(storage.EnqueueOpts{
		RepoID:                repo.ID,
		CommitID:              commit.ID,
		GitRef:                "abc1234",
		Agent:                 "pi",
		Provider:              "cliproxyapi",
		Model:                 "deepseek-v4.1-flash",
		PanelRole:             storage.PanelRoleMember,
		PanelName:             "full",
		PanelMemberName:       "pi-deepseek",
		PanelMemberConfigJSON: string(memberCfg),
	})
	require.NoError(t, err)

	wp := &WorkerPool{
		db:             db,
		agentCooldowns: make(map[string]time.Time),
	}

	// Step 1: pi/deepseek -> pi/qwen (same harness, different model)
	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NotNil(t, claimed)
	assert.Equal(t, job.ID, claimed.ID)
	require.True(t, wp.tryFallbackLadderLocked("worker-1", claimed, "test", "boom"))

	step1, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusQueued, step1.Status)
	assert.Equal(t, "pi", step1.Agent)
	assert.Equal(t, "cliproxyapi", step1.Provider)
	assert.Equal(t, "qwen3-235b-a22b-2507", step1.Model)

	// Step 2: cool down pi -> skips pi/free and jumps straight to opencode/free
	wp.cooldownAgent("pi", time.Now().Add(10*time.Minute))
	claimed2, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NotNil(t, claimed2)
	require.True(t, wp.tryFallbackLadderLocked("worker-1", claimed2, "quota", "429"))

	step2, err := db.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusQueued, step2.Status)
	assert.Equal(t, "opencode", step2.Agent)
	assert.Equal(t, "", step2.Provider)
	assert.Equal(t, "shunkakinoki/free", step2.Model)

	// Step 3: ladder exhausted -> returns false
	claimed3, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.NotNil(t, claimed3)
	assert.False(t, wp.tryFallbackLadderLocked("worker-1", claimed3, "test", "boom"))
}
