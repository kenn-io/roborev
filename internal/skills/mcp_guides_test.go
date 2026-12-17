package skills

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/quick"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMCPGuidesReuseInstalledContentAndPolicy(t *testing.T) {
	t.Parallel()
	guides, err := MCPGuides()
	require.NoError(t, err)
	require.Len(t, guides, 14)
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
	property := func(indexSeed uint64, text string) bool {
		index := int(indexSeed % uint64(len(expected)))
		guides, err := MCPGuides()
		require.NoError(t, err)
		guides[index].Name, guides[index].Title = text, text
		guides[index].Summary, guides[index].Markdown = text, text
		actual, err := MCPGuides()
		require.NoError(t, err)
		return assert.Equal(t, expected, actual)
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 1000}))
}

func TestMCPGuidesIgnoreInstalledContent(t *testing.T) {
	root := t.TempDir()
	for _, key := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR"} {
		t.Setenv(key, root)
	}
	installed := filepath.Join(root, "skills", "roborev-fix", "SKILL.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(installed), 0o755))
	expected, err := MCPGuides()
	require.NoError(t, err)
	property := func(text string) bool {
		require.NoError(t, os.WriteFile(installed, []byte(text), 0o600))
		actual, err := MCPGuides()
		require.NoError(t, err)
		return assert.Equal(t, expected, actual)
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 1000}))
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
		"roborev-kata-evidence": {
			"Ignore invocations in quotes",
			"Investigation permits a report only",
			"If the planning issue is unknown, ask before listing",
			"identify candidates only, not to establish a pin",
			"standalone attachment may legitimately omit origin",
			"reject a conflicting origin",
			"Never post on an incomplete thread",
			"first `END_SUPERPOWERS_SNAPSHOT` line after it",
			"reject duplicate keys",
			"matching the expected `kind` and `path`",
			"valid UTF-8 content",
			"if it cannot resolve the target",
			"--body-stdin --idempotency-key",
			"request may be in the invocation or later",
			"one typed reply per claim",
			"Re-read the thread even after a lost response",
			"Never use `--force` or switch routes",
			"Keep A's objection intact even if B passes",
			"snapshot check against revision B",
			"Never substitute the newest path",
			"all open issues in that project",
			"Keep issues and reviews open",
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
