package skills

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMCPGuidesReuseInstalledContentAndPolicy(t *testing.T) {
	t.Parallel()
	guides, err := MCPGuides()
	require.NoError(t, err)
	require.Len(t, guides, 13)
	dir := t.TempDir()
	_, err = InstallToPath(AgentCodex, dir, new(true))
	require.NoError(t, err)
	spec, ok := lookupAgent(AgentCodex)
	require.True(t, ok)
	embedded, err := embeddedSkillsForAgent(spec)
	require.NoError(t, err)
	for _, guide := range guides {
		t.Run(guide.Name, func(t *testing.T) {
			assert := assert.New(t)
			installed, err := os.ReadFile(filepath.Join(dir, guide.Name, "SKILL.md"))
			require.NoError(t, err)
			assert.True(strings.HasSuffix(guide.Markdown, string(installed)), "retains the entire rendered authored guide")
			assert.Contains(guide.Markdown, "`$"+guide.Name+"`")
			assert.Contains(guide.Markdown, "`/"+guide.Name+"`")
			assert.Contains(guide.Markdown, "Reading it does not invoke")
			assert.Contains(guide.Markdown, "quoted,")
			assert.Contains(guide.Markdown, "exact review IDs supplied by an Agent Hook")
			for _, source := range embedded {
				if source.Name == guide.Name {
					assert.Equal(source.Description, guide.Summary)
				}
			}
		})
	}
}

func TestMCPGuidesAreIndependent(t *testing.T) {
	t.Parallel()
	guides, err := MCPGuides()
	require.NoError(t, err)
	// Copy the baseline so a shared backing array cannot change it too.
	expected := slices.Clone(guides)
	for index := range expected {
		guides, err := MCPGuides()
		require.NoError(t, err)
		guides[index].Name, guides[index].Title = "changed", "changed"
		guides[index].Summary, guides[index].Markdown = "changed", "changed"
		actual, err := MCPGuides()
		require.NoError(t, err)
		require.Equal(t, expected, actual, "changing guide %d", index)
	}
}

func TestMCPGuidesPreserveWorkflowBoundaries(t *testing.T) {
	t.Parallel()
	guides, err := MCPGuides()
	require.NoError(t, err)
	byName := make(map[string]string, len(guides))
	for _, guide := range guides {
		byName[guide.Name] = guide.Markdown
	}
	// Check policy independently of the shared installer renderer.
	for name, phrases := range map[string][]string{
		"roborev-fix": {
			"Use the exact review job IDs supplied for this fix session",
			"An Agent Hook invocation does not broaden the user's current task",
			"An Agent Hook invocation is limited to its exact IDs",
			"Never invent or discover a session ID",
			"Leave reviews with an Ask finding open",
		},
		"roborev-respond": {
			"## Explicit invocation only",
			"If the invocation has no message, ask the user what to record",
		},
		"roborev-setup-review": {
			"write files only after the user approves",
			"Do not comment on or close trial reviews unless the user asks",
		},
		"roborev-kata-swarm": {
			"only after the user approves",
			"reply never closes a Kata issue or roborev review",
		},
	} {
		for _, phrase := range phrases {
			assert.Contains(t, byName[name], phrase, name)
		}
	}
}
