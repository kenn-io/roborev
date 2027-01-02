package jobtest

import (
	"context"
	"io"

	"go.kenn.io/roborev/internal/agent"
)

type BudgetRecordingAgent struct {
	NameValue, Model, Prompt string
	Calls                    int
	Err                      error
}

func (a *BudgetRecordingAgent) Name() string { return a.NameValue }

func (a *BudgetRecordingAgent) WithReasoning(agent.ReasoningLevel) agent.Agent { return a }

func (a *BudgetRecordingAgent) WithAgentic(bool) agent.Agent { return a }

func (a *BudgetRecordingAgent) WithModel(model string) agent.Agent { a.Model = model; return a }

func (a *BudgetRecordingAgent) CommandLine() string { return a.NameValue }

func (a *BudgetRecordingAgent) Review(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
	a.Calls++
	a.Prompt = prompt
	if a.Err != nil {
		return "", a.Err
	}
	return `{"schema_version":4,"summary":"No issues found.","verdict":"pass","findings":[]}`, nil
}
