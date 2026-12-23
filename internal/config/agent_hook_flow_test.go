package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadAgentHookReviewFlow(t *testing.T) {
	const branchFlow, diskFlow = "digraph { branch }", "digraph { disk }"
	for _, tc := range []struct {
		name, committed, working string
		wantText, wantRef        string
		wantErr, wantActOnFirst  bool
	}{
		{
			name:           "default branch wins over working tree",
			committed:      "[agent_hook]\nreview_flow = '  " + branchFlow + "  '\nact_on_first_failed_review = true\n",
			wantActOnFirst: true,
			working:        "[agent_hook]\nreview_flow = '" + diskFlow + "'\n",
			wantText:       branchFlow,
			wantRef:        "main",
		},
		{
			name:      "default branch without key omits working tree flow",
			committed: "review_guidelines = 'guidance'\n",
			working:   "[agent_hook]\nreview_flow = '" + diskFlow + "'\nact_on_first_failed_review = true\n",
			wantRef:   "main",
		},
		{
			name:           "falls back to working tree when default branch has no config",
			working:        "[agent_hook]\nreview_flow = '" + diskFlow + "'\nact_on_first_failed_review = true\n",
			wantActOnFirst: true,
			wantText:       diskFlow,
		},
		{
			name:      "invalid default branch config does not fall back to disk",
			committed: "[agent_hook]\nreview_flow = [\n",
			working:   "[agent_hook]\nreview_flow = '" + diskFlow + "'\n",
			wantRef:   "main",
			wantErr:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newAgentHookConfigRepo(t, tc.committed, tc.working)

			flow, err := LoadAgentHookReviewFlow(t.Context(), dir)
			if tc.wantErr {
				require.Error(t, err)
				assert.Empty(t, flow.Text)
				assert.Equal(t, tc.wantRef, flow.Ref)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantActOnFirst, flow.ActOnFirstFailedReview)
			assert.Equal(t, tc.wantText, flow.Text)
			assert.Equal(t, tc.wantRef, flow.Ref)
		})
	}
}

func TestAgentHookFlowSaveAndKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".roborev.toml")
	require.NoError(t, SaveRepoConfigTo(path, &RepoConfig{}))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "[agent_hook]")

	cfg := &RepoConfig{}
	require.NoError(t, SetConfigValue(cfg, "agent_hook.review_flow", "digraph { a -> b }"))
	value, err := GetConfigValue(cfg, "agent_hook.review_flow")
	require.NoError(t, err)
	assert.Equal(t, "digraph { a -> b }", value)
}

func TestFirstFailedReviewSettingReviewsEveryCommitAtOnce(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	const batching = "post_commit_batch_size = 4\npost_commit_quiet_period = \"5m\"\n"
	dir := newAgentHookConfigRepo(t, batching+"[agent_hook]\nact_on_first_failed_review = true\n", "")
	size, err := ResolvePostCommitBatchSizeWithError(dir)
	require.NoError(t, err)
	assert.Equal(t, 1, size)
	quiet, err := ResolvePostCommitQuietPeriod(dir)
	require.NoError(t, err)
	assert.Zero(t, quiet)

	broken := newAgentHookConfigRepo(t, "post_commit_batch_size = 4\n[agent_hook\n", "")
	assert.False(t, AgentHookActsOnFirstFailedReview(broken), "a load error does not enable the setting")

	plain := newAgentHookConfigRepo(t, batching, "")
	size, err = ResolvePostCommitBatchSizeWithError(plain)
	require.NoError(t, err)
	assert.Equal(t, 4, size)
	quiet, err = ResolvePostCommitQuietPeriod(plain)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, quiet)
}

func newAgentHookConfigRepo(t *testing.T, committed, working string) string {
	t.Helper()
	dir := t.TempDir()
	execGit(t, dir, "init", "-b", "main")
	execGit(t, dir, "config", "user.email", "test@example.invalid")
	execGit(t, dir, "config", "user.name", "Test")
	writeTestFile(t, dir, "base.txt", "base")
	execGit(t, dir, "add", "base.txt")
	execGit(t, dir, "commit", "-m", "base")
	if committed != "" {
		writeTestFile(t, dir, ".roborev.toml", committed)
		execGit(t, dir, "add", ".roborev.toml")
		execGit(t, dir, "commit", "-m", "config")
	}
	if working != "" {
		writeTestFile(t, dir, ".roborev.toml", working)
	}
	return dir
}

func TestRefineRangeReviewCheck(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	const first = "[agent_hook]\nact_on_first_failed_review = true\n"
	dir := newAgentHookConfigRepo(t, "", "")
	check := RefineRangeReviewCheck(t.Context(), dir)
	assert.False(t, check())

	// A fix can change the working-tree fallback between reviews.
	writeTestFile(t, dir, ".roborev.toml", first)
	assert.True(t, check())
	writeTestFile(t, dir, ".roborev.toml", "post_commit_batch_size = 3\n")
	assert.True(t, check())
	writeTestFile(t, dir, ".roborev.toml", "post_commit_quiet_period = '1m'\n")
	assert.True(t, check())
	writeTestFile(t, dir, ".roborev.toml", "post_commit_review = 'branch'\n")
	assert.True(t, check())
	writeTestFile(t, dir, ".roborev.toml", "")
	assert.False(t, check())

	// Each new run picks up the latest committed policy.
	writeTestFile(t, dir, ".roborev.toml", first)
	execGit(t, dir, "add", ".roborev.toml")
	execGit(t, dir, "commit", "-m", "review every commit")
	writeTestFile(t, dir, ".roborev.toml", "")
	assert.False(t, check())
	assert.True(t, RefineRangeReviewCheck(t.Context(), dir)())
}
