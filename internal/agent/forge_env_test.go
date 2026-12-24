package agent

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
)

// echoForgeCredentialsScript prints the forge credentials it can see so a
// real agent invocation can be inspected end to end.
const echoForgeCredentialsScript = `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
echo "> gitlab=[$GITLAB_TOKEN] gl=[$GL_TOKEN] cijob=[$CI_JOB_TOKEN] gh=[$GH_TOKEN] github=[$GITHUB_TOKEN] gac=[$GOOGLE_APPLICATION_CREDENTIALS]"
`

func TestAgentSubprocessForgeCredentialVisibility(t *testing.T) {
	agenttest.SkipIfWindows(t)
	forgeCredentialTestEnv(t)

	cmdPath := agenttest.WriteTempCommand(t, echoForgeCredentialsScript)

	values := forgeCredentialValues()
	// echoedKeys maps the script's label for each credential to its env var, so
	// a "gh=[<sentinel>]" expectation is built from the same value the
	// environment was seeded with rather than a literal that can drift.
	echoedKeys := map[string]string{
		"gitlab": "GITLAB_TOKEN",
		"gl":     "GL_TOKEN",
		"cijob":  "CI_JOB_TOKEN",
		"gh":     "GH_TOKEN",
		"github": "GITHUB_TOKEN",
	}

	tests := []struct {
		name        string
		agent       Agent
		absentKeys  []string
		presentEcho []string
		present     []string
	}{
		{
			// droid stands in for every agent that has no forge auth.
			name:  "DroidSeesNoForgeCredential",
			agent: NewDroidAgent(cmdPath),
			absentKeys: []string{
				"GITLAB_TOKEN", "GL_TOKEN", "CI_JOB_TOKEN",
				"GH_TOKEN", "GITHUB_TOKEN",
			},
			present: []string{"gac=[/run/secrets/sa.json]"},
		},
		{
			// kiro-cli authenticates with a GitHub token.
			name:        "KiroKeepsGitHubTokens",
			agent:       NewKiroAgent(cmdPath),
			absentKeys:  []string{"GITLAB_TOKEN", "GL_TOKEN", "CI_JOB_TOKEN"},
			presentEcho: []string{"gh", "github"},
			present:     []string{"gac=[/run/secrets/sa.json]"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)

			result, err := tt.agent.Review(
				t.Context(), t.TempDir(), "deadbeef", "review this", nil)
			require.NoError(t, err)

			for _, key := range tt.absentKeys {
				value, ok := values[key]
				require.True(t, ok, "%s has no sentinel value", key)
				assert.NotContains(result, value,
					"agent subprocess must not see %s", key)
			}
			for _, label := range tt.presentEcho {
				key := echoedKeys[label]
				require.NotEmpty(t, key, "unknown echo label %q", label)
				assert.Contains(result, label+"=["+values[key]+"]")
			}

			for _, want := range tt.present {
				assert.Contains(result, want)
			}
		})
	}
}
