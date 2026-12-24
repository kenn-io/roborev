package jobtest

import (
	"context"
	"encoding/json/jsontext"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/tokens"
)

const StrictCustomTypeConfig = `[review.types.custom]
template = "custom.md"

[review.types.custom.tools]
mode = "read-only"
`

type StrictWorkerTestAgent struct {
	*StructuredWorkerTestAgent
	mcpConfig string
	Err       error
	OnReview  func(mcpConfig string)
}

func (a *StrictWorkerTestAgent) WithReasoning(agent.ReasoningLevel) agent.Agent { return a }

func (a *StrictWorkerTestAgent) WithAgentic(bool) agent.Agent { return a }

func (a *StrictWorkerTestAgent) WithModel(string) agent.Agent { return a }

func (a *StrictWorkerTestAgent) StrictReviewMCPConfig() string { return a.mcpConfig }

func (a *StrictWorkerTestAgent) WithStrictReview(_ config.ReviewToolPolicy, mcp agent.ReviewMCP) agent.Agent {
	clone := *a
	clone.mcpConfig = mcp.ConfigPath
	return &clone
}

func (a *StrictWorkerTestAgent) ReviewWithSchema(context.Context, string, string, string, jsontext.Value, io.Writer) (jsontext.Value, error) {
	a.OnReview(a.mcpConfig)
	return a.Result, a.Err
}

func AssertStrictClaudeUsage(t *testing.T, stored *storage.ReviewJob) {
	t.Helper()
	usage := tokens.ParseJSON(stored.TokenUsage)
	require.NotNil(t, usage, "strict Claude usage must be recorded")
	assert.Equal(t, int64(100), usage.InputTokens)
	assert.Equal(t, int64(20), usage.OutputTokens)
	assert.True(t, usage.HasCost)
	assert.InDelta(t, 0.25, usage.CostUSD, 1e-9)
}
