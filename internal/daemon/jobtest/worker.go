package jobtest

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"time"

	"go.kenn.io/roborev/internal/agent"
)

const TestWorkerID = "test-worker"

type StructuredWorkerTestAgent struct {
	NameValue string
	Result    jsontext.Value
	// prompt records the last prompt passed to ReviewWithSchema.
	Prompt   string
	OnPrompt func(string, string)
}

func (a *StructuredWorkerTestAgent) Name() string { return a.NameValue }

func (a *StructuredWorkerTestAgent) Review(
	context.Context, string, string, string, io.Writer,
) (string, error) {
	return "", errors.New("unexpected prose review call")
}

func (a *StructuredWorkerTestAgent) ReviewWithSchema(
	_ context.Context,
	repoPath, _, reviewPrompt string,
	_ jsontext.Value,
	_ io.Writer,
) (jsontext.Value, error) {
	a.Prompt = reviewPrompt
	if a.OnPrompt != nil {
		a.OnPrompt(repoPath, reviewPrompt)
	}
	return a.Result, nil
}

func (a *StructuredWorkerTestAgent) WithReasoning(agent.ReasoningLevel) agent.Agent {
	return a
}

func (a *StructuredWorkerTestAgent) WithAgentic(bool) agent.Agent { return a }

func (a *StructuredWorkerTestAgent) WithModel(string) agent.Agent { return a }

func (a *StructuredWorkerTestAgent) CommandLine() string { return a.NameValue }

// newWorkerTestContext creates a DB, repo, broadcaster, and worker pool with
// the given number of workers. Pass 0 to use the config default.
// WorkerStartTimeout bounds how long a test waits for processJob to reach
// its agent. Before the agent runs, job setup starts about 30 git processes.
// Across 623 jobs in failed Windows CI shards, setup took a median of 1.1 s,
// 4.4 s at the 99th percentile, and up to 6.7 s, so 5 s waits flaked.
const WorkerStartTimeout = 30 * time.Second

func IsClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
