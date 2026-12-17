package mcpserver

import (
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcpskills"

	"go.kenn.io/roborev/internal/skills"
)

func TestSkillsDiscoveryAndGuideContents(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	// Any data operation panics: guide discovery needs only shipped content.
	session := connectSession(t, &struct{ Backend }{})
	assert.Contains(session.InitializeResult().Instructions, `Read roborev_skills {"name":"workflow"}`)
	assert.Contains(session.InitializeResult().Instructions, "does not invoke")
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "roborev_skills", Arguments: map[string]any{},
	})
	require.NoError(t, err)
	require.False(t, result.IsError)
	output := skillsMetadata(t, result)
	var names []string
	for _, entry := range output.Skills {
		names = append(names, entry.Name)
	}
	assert.Equal([]string{
		"workflow", "roborev-design-review", "roborev-design-review-branch",
		"roborev-fix", "roborev-kata-evidence", "roborev-kata-swarm",
		"roborev-lookahead-review", "roborev-lookahead-review-branch",
		"roborev-refine", "roborev-respond", "roborev-review", "roborev-review-branch",
		"roborev-setup-review", "roborev-snooze", "roborev-superpowers",
	}, names)

	guides, err := skills.MCPGuides()
	require.NoError(t, err)
	for _, guide := range guides {
		t.Run(guide.Name, func(t *testing.T) {
			result := callTool(t, session, "roborev_skills", map[string]any{"name": guide.Name})
			require.False(t, result.IsError)
			require.Len(t, result.Content, 1)
			assert.Equal(guide.Markdown, result.Content[0].(*mcp.TextContent).Text)
			assert.Equal([]mcpskills.Entry{guide.Entry}, skillsMetadata(t, result).Skills)
		})
	}
	resource, err := session.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: guidanceResourceURI})
	require.NoError(t, err)
	workflow := callTool(t, session, "roborev_skills", map[string]any{"name": "workflow"})
	assert.Equal(resource.Contents[0].Text, workflow.Content[0].(*mcp.TextContent).Text)
}

func skillsMetadata(t *testing.T, result *mcp.CallToolResult) mcpskills.Output {
	t.Helper()
	data, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	var output mcpskills.Output
	require.NoError(t, json.Unmarshal(data, &output))
	return output
}
