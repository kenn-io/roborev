package jobtest

import (
	"context"
	"encoding/json/jsontext"
	"io"

	"go.kenn.io/roborev/internal/agent"
)

type FakeSchemaAgent struct {
	NameValue        string
	CommandLineValue string
	Result           jsontext.Value
	Err              error
	LogOutput        string
	LastPrompt       string
	ClassifyFn       func(context.Context) (jsontext.Value, error)
}

func (f *FakeSchemaAgent) Name() string {
	if f.NameValue != "" {
		return f.NameValue
	}
	return "fake"
}

func (f *FakeSchemaAgent) Review(context.Context, string, string, string, io.Writer) (string, error) {
	return "", nil
}

func (f *FakeSchemaAgent) WithReasoning(agent.ReasoningLevel) agent.Agent { return f }

func (f *FakeSchemaAgent) WithAgentic(bool) agent.Agent { return f }

func (f *FakeSchemaAgent) WithModel(string) agent.Agent { return f }

func (f *FakeSchemaAgent) CommandLine() string {
	if f.CommandLineValue != "" {
		return f.CommandLineValue
	}
	return "fake"
}

func (f *FakeSchemaAgent) ClassifyWithSchema(
	ctx context.Context,
	_, _, promptText string,
	_ jsontext.Value,
	out io.Writer,
) (jsontext.Value, error) {
	f.LastPrompt = promptText
	if f.ClassifyFn != nil {
		return f.ClassifyFn(ctx)
	}
	if f.LogOutput != "" && out != nil {
		if _, err := io.WriteString(out, f.LogOutput); err != nil {
			return nil, err
		}
	}
	return f.Result, f.Err
}
