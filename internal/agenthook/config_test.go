package agenthook

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitagenthook "go.kenn.io/kit/agenthook"

	"go.kenn.io/roborev/internal/config"
)

func TestResolveOptionsUsesDefaultsWithoutConfig(t *testing.T) {
	clearAgentHookEnv(t)
	opts, err := ResolveOptionsForAgent("", Options{ConfigPath: filepath.Join(t.TempDir(), "missing.toml")}, map[string]bool{"config": true})

	require.NoError(t, err)
	assert.Equal(t, DefaultTurnThreshold, opts.TurnThreshold)
	assert.Equal(t, DefaultCommitThreshold, opts.CommitThreshold)
	assert.Equal(t, DefaultFailedReviewThreshold, opts.FailedReviewThreshold)
	assert.Equal(t, DefaultInstruction, opts.Instruction)
	assert.Empty(t, opts.FixGuidelines)
}

// If hook profile config redirects policy lookup, the active hook and a later
// roborev fix process can apply different user policy.
func TestResolveOptionsForAgentUsesStandardGlobalFixGuidelines(t *testing.T) {
	clearAgentHookEnv(t)
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`fix_guidelines = "Global policy"`), 0o600))
	alternate := writeAgentHookConfig(t, `
[agent_hook]
instruction = "Alternate agent flow"

[droid_hook]
instruction = "Alternate droid flow"
`)

	agentOpts, err := ResolveOptionsForAgent("claude", Options{ConfigPath: alternate}, map[string]bool{"config": true})
	require.NoError(t, err)
	assert.Equal(t, "Alternate agent flow", agentOpts.Instruction)
	assert.Equal(t, "Global policy", agentOpts.FixGuidelines)

	droidOpts, err := ResolveOptionsForAgent("droid", Options{ConfigPath: alternate}, map[string]bool{"config": true})
	require.NoError(t, err)
	assert.Equal(t, "Alternate droid flow", droidOpts.Instruction)
	assert.Equal(t, "Global policy", droidOpts.FixGuidelines)
}

// If malformed global policy is ignored, the hook silently runs with its old
// unconditional behavior instead of reporting the configuration error.
func TestResolveOptionsForAgentRejectsMalformedStandardGlobal(t *testing.T) {
	clearAgentHookEnv(t)
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`fix_guidelines = [`), 0o600))
	alternate := writeAgentHookConfig(t, "[agent_hook]\ninstruction = \"Alternate flow\"\n")

	_, err := ResolveOptionsForAgent("claude", Options{ConfigPath: alternate}, map[string]bool{"config": true})
	require.ErrorContains(t, err, config.GlobalConfigPath())
}

// Each profile reads its own config section, and its own environment
// variables override that section.
func TestResolveOptionsConfigThenEnv(t *testing.T) {
	for _, tc := range []struct {
		agent, section, otherSection                             string
		turnEnv, commitEnv, failedEnv, instructionEnv, serverEnv string
	}{
		{"", "agent_hook", "droid_hook", TurnThresholdEnv, CommitThresholdEnv, FailedReviewThresholdEnv, InstructionEnv, RoborevServerEnv},
		{"droid", "droid_hook", "agent_hook", DroidTurnThresholdEnv, DroidCommitThresholdEnv, DroidFailedReviewThresholdEnv, DroidInstructionEnv, DroidRoborevServerEnv},
	} {
		t.Run(tc.section, func(t *testing.T) {
			clearAgentHookEnv(t)
			path := writeAgentHookConfig(t, `
[`+tc.otherSection+`]
turn_threshold = 99
instruction = "other profile instruction"

[`+tc.section+`]
turn_threshold = 6
commit_threshold = 2
failed_review_threshold = 3
instruction = "config instruction"
`)
			opts, err := ResolveOptionsForAgent(tc.agent, Options{ConfigPath: path}, map[string]bool{"config": true})
			require.NoError(t, err)
			assert.Equal(t, 6, opts.TurnThreshold)
			assert.Equal(t, 2, opts.CommitThreshold)
			assert.Equal(t, 3, opts.FailedReviewThreshold)
			assert.Equal(t, "config instruction", opts.Instruction)

			t.Setenv(tc.turnEnv, "7")
			t.Setenv(tc.commitEnv, "4")
			t.Setenv(tc.failedEnv, "5")
			t.Setenv(tc.instructionEnv, "env instruction")
			t.Setenv(tc.serverEnv, "127.0.0.1:9999")
			opts, err = ResolveOptionsForAgent(tc.agent, Options{ConfigPath: path}, map[string]bool{"config": true})
			require.NoError(t, err)
			assert.Equal(t, 7, opts.TurnThreshold)
			assert.Equal(t, 4, opts.CommitThreshold)
			assert.Equal(t, 5, opts.FailedReviewThreshold)
			assert.Equal(t, "env instruction", opts.Instruction)
			assert.Equal(t, "127.0.0.1:9999", opts.RoborevServerAddr)
		})
	}
}

func TestResolveOptionsForEveryKitAgent(t *testing.T) {
	clearAgentHookEnv(t)
	for _, profile := range kitagenthook.Profiles() {
		t.Run(string(profile.Agent), func(t *testing.T) {
			opts, err := ResolveOptionsForAgent(string(profile.Agent), DefaultOptions(), nil)
			require.NoError(t, err)
			assert.Equal(t, DefaultInstruction, opts.Instruction)
		})
	}
}

func TestResolveOptionsAllowsZeroTurnThresholdFromConfig(t *testing.T) {
	clearAgentHookEnv(t)
	path := writeAgentHookConfig(t, `
[agent_hook]
turn_threshold = 0
`)

	opts, err := ResolveOptionsForAgent("", Options{ConfigPath: path}, map[string]bool{"config": true})

	require.NoError(t, err)
	assert.Equal(t, 0, opts.TurnThreshold)
}

func TestResolveOptionsFlagsOverrideEnv(t *testing.T) {
	clearAgentHookEnv(t)
	path := writeAgentHookConfig(t, `
[agent_hook]
turn_threshold = 6
commit_threshold = 2
failed_review_threshold = 3
instruction = "config instruction"
`)
	t.Setenv(TurnThresholdEnv, "7")
	t.Setenv(CommitThresholdEnv, "4")
	t.Setenv(FailedReviewThresholdEnv, "5")
	t.Setenv(InstructionEnv, "env instruction")

	opts, err := ResolveOptionsForAgent("", Options{
		ConfigPath:            path,
		TurnThreshold:         8,
		CommitThreshold:       9,
		FailedReviewThreshold: 10,
		Instruction:           "flag instruction",
		RoborevServerAddr:     "127.0.0.1:7777",
	}, map[string]bool{
		"config":                  true,
		"turn-threshold":          true,
		"commit-threshold":        true,
		"failed-review-threshold": true,
		"instruction":             true,
		"roborev-server":          true,
	})

	require.NoError(t, err)
	assert.Equal(t, 8, opts.TurnThreshold)
	assert.Equal(t, 9, opts.CommitThreshold)
	assert.Equal(t, 10, opts.FailedReviewThreshold)
	assert.Equal(t, "flag instruction", opts.Instruction)
	assert.Equal(t, "127.0.0.1:7777", opts.RoborevServerAddr)
}

func TestResolveOptionsRejectsNegativeThresholds(t *testing.T) {
	clearAgentHookEnv(t)
	for _, tc := range []struct {
		name    string
		opts    Options
		changed string
		want    string
	}{
		{name: "turn", opts: Options{TurnThreshold: -1}, changed: "turn-threshold", want: "turn threshold must be >= 0"},
		{name: "commit", opts: Options{CommitThreshold: -1}, changed: "commit-threshold", want: "commit threshold must be >= 0"},
		{name: "review", opts: Options{FailedReviewThreshold: -1}, changed: "failed-review-threshold", want: "failed review threshold must be >= 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.ConfigPath = filepath.Join(t.TempDir(), "missing.toml")
			_, err := ResolveOptionsForAgent("", tc.opts, map[string]bool{"config": true, tc.changed: true})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func writeAgentHookConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func clearAgentHookEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	for _, name := range []string{
		TurnThresholdEnv,
		CommitThresholdEnv,
		FailedReviewThresholdEnv,
		InstructionEnv,
		RoborevServerEnv,
		DroidTurnThresholdEnv,
		DroidCommitThresholdEnv,
		DroidFailedReviewThresholdEnv,
		DroidInstructionEnv,
		DroidRoborevServerEnv,
	} {
		t.Setenv(name, "")
	}
}

func TestResolveOptionsForAgentGrokUsesSelfContainedInstruction(t *testing.T) {
	clearAgentHookEnv(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(""), 0o600))
	opts, err := ResolveOptionsForAgent("grok", Options{ConfigPath: path}, map[string]bool{"config": true})

	require.NoError(t, err)
	assert.Equal(t, DefaultInstruction, opts.Instruction)
}

func TestResolveOptionsPreservesHookSettingsWithInvalidWebConfig(t *testing.T) {
	for _, agent := range []string{"claude", "droid"} {
		t.Run(agent, func(t *testing.T) {
			clearAgentHookEnv(t)
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			path := writeAgentHookConfig(t, `[agent_hook]
commit_threshold = 7
[droid_hook]
commit_threshold = 7
[web]
auth_token_file = "missing-token"
`)
			opts, err := ResolveOptionsForAgent(agent, Options{ConfigPath: path}, map[string]bool{"config": true})
			require.NoError(t, err)
			assert.Equal(t, 7, opts.CommitThreshold)
		})
	}
}
