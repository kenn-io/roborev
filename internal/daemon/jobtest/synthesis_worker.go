package jobtest

import (
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemonapi"
)

type ObservingBroadcaster struct {
	events.Broadcaster
	Observe func(daemonapi.Event)
}

func (b *ObservingBroadcaster) Broadcast(event daemonapi.Event) {
	b.Observe(event)
	b.Broadcaster.Broadcast(event)
}

// RegisterNeverCalledAgent registers a FakeAgent that flips *called and fails
// the test if it is ever invoked. Used to prove the no-agent branches.
func RegisterNeverCalledAgent(t *testing.T, name string, called *bool) {
	t.Helper()
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: name,
		ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
			*called = true
			assert.Fail(t, "synthesis agent must not be invoked in the no-agent branch")
			return "", nil
		},
	})
}

type SynthesisEntrypointTestAgent struct {
	NameValue    string
	Model        string
	StreamLine   string
	Result       string
	SynthPrompt  string
	ReviewCalled bool
}

func (a *SynthesisEntrypointTestAgent) Name() string { return a.NameValue }

func (a *SynthesisEntrypointTestAgent) Review(_ context.Context, _, _, prompt string, output io.Writer) (string, error) {
	a.ReviewCalled = true
	a.SynthPrompt = prompt
	if output != nil && a.StreamLine != "" {
		if _, err := io.WriteString(output, a.StreamLine+"\n"); err != nil {
			return "", err
		}
	}
	if a.Result != "" {
		return a.Result, nil
	}
	return `{"schema_version":4,"summary":"synthesized output","verdict":"pass","findings":[{"severity":"medium","kind":"defect","confidence":0.8,"problem":"combined","fix":"fix","file":"test.txt","start_line":1,"end_line":1,"sources":[1]}]}`, nil
}

func (a *SynthesisEntrypointTestAgent) WithReasoning(agent.ReasoningLevel) agent.Agent { return a }

func (a *SynthesisEntrypointTestAgent) WithAgentic(bool) agent.Agent { return a }

func (a *SynthesisEntrypointTestAgent) WithModel(model string) agent.Agent {
	a.Model = model
	return a
}

func (a *SynthesisEntrypointTestAgent) CommandLine() string { return a.NameValue }

type UnavailableSynthesisCommandAgent struct {
	NameValue string
	Command   string
}

func (a *UnavailableSynthesisCommandAgent) Name() string { return a.NameValue }

func (a *UnavailableSynthesisCommandAgent) Review(context.Context, string, string, string, io.Writer) (string, error) {
	return "", fmt.Errorf("unavailable synthesis primary should not run")
}

func (a *UnavailableSynthesisCommandAgent) WithReasoning(agent.ReasoningLevel) agent.Agent {
	return a
}

func (a *UnavailableSynthesisCommandAgent) WithAgentic(bool) agent.Agent { return a }

func (a *UnavailableSynthesisCommandAgent) WithModel(string) agent.Agent { return a }

func (a *UnavailableSynthesisCommandAgent) CommandLine() string { return a.Command }

func (a *UnavailableSynthesisCommandAgent) CommandName() string { return a.Command }
