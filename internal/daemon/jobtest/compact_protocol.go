package jobtest

import (
	"context"
	"encoding/json/jsontext"
	"io"

	"go.kenn.io/roborev/internal/agent"
)

type CompactProtocolAgent struct {
	agent.FakeAgent
	Schema jsontext.Value
}

func (a *CompactProtocolAgent) WithAgentic(bool) agent.Agent { return a }

func (a *CompactProtocolAgent) WithModel(string) agent.Agent { return a }

func (a *CompactProtocolAgent) WithReasoning(agent.ReasoningLevel) agent.Agent { return a }

func (a *CompactProtocolAgent) ReviewWithSchema(ctx context.Context, repo, ref, prompt string, schema jsontext.Value, out io.Writer) (jsontext.Value, error) {
	a.Schema = schema
	raw, err := a.Review(ctx, repo, ref, prompt, out)
	return jsontext.Value(raw), err
}
