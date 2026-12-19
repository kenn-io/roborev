package agent

import (
	"context"
	"io"
)

// commandCloner is implemented by agents whose executable can be replaced by
// a configured override or a resolved command candidate.
type commandCloner interface {
	WithCommand(command string) Agent
}

func cloneAgent[T any](a *T, mut func(*T)) *T {
	c := *a
	mut(&c)
	return &c
}

type cliDriver struct {
	name           string
	defaultCommand string
	ignoreModel    bool
	commandLine    func(a *cliAgent, agentic, planning bool) string
	review         func(ctx context.Context, a *cliAgent, repoPath, commitSHA, prompt string, output io.Writer) (string, error)
}

type cliAgent struct {
	driver    *cliDriver
	Command   string
	Model     string
	Reasoning ReasoningLevel
	Agentic   bool
	SessionID string
}

func newCLIAgent(driver *cliDriver, command string) *cliAgent {
	if command == "" {
		command = driver.defaultCommand
	}
	return &cliAgent{
		driver:    driver,
		Command:   command,
		Reasoning: ReasoningStandard,
	}
}

func (a *cliAgent) Name() string        { return a.driver.name }
func (a *cliAgent) CommandName() string { return a.Command }

func (a *cliAgent) WithReasoning(level ReasoningLevel) Agent {
	return cloneAgent(a, func(c *cliAgent) { c.Reasoning = level })
}

func (a *cliAgent) WithAgentic(agentic bool) Agent {
	return cloneAgent(a, func(c *cliAgent) { c.Agentic = agentic })
}

func (a *cliAgent) WithModel(model string) Agent {
	if model == "" || a.driver.ignoreModel {
		return a
	}
	return cloneAgent(a, func(c *cliAgent) { c.Model = model })
}

func (a *cliAgent) WithCommand(command string) Agent {
	return cloneAgent(a, func(c *cliAgent) { c.Command = command })
}

func (a *cliAgent) CommandLine() string {
	return a.driver.commandLine(a, a.Agentic || AllowUnsafeAgents(), false)
}

func (a *cliAgent) PlanningCommandLine() string {
	return a.driver.commandLine(a, false, true)
}

func (a *cliAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	return a.driver.review(ctx, a, repoPath, commitSHA, prompt, output)
}

// sessionCLIAgent wraps cliAgent for thin adapters that implement SessionAgent,
// keeping SupportsSessionResume type assertions exact.
type sessionCLIAgent struct {
	cliAgent
}

func newSessionCLIAgent(driver *cliDriver, command string) *sessionCLIAgent {
	return &sessionCLIAgent{cliAgent: *newCLIAgent(driver, command)}
}

func (a *sessionCLIAgent) WithReasoning(level ReasoningLevel) Agent {
	return cloneAgent(a, func(c *sessionCLIAgent) { c.Reasoning = level })
}

func (a *sessionCLIAgent) WithAgentic(agentic bool) Agent {
	return cloneAgent(a, func(c *sessionCLIAgent) { c.Agentic = agentic })
}

func (a *sessionCLIAgent) WithModel(model string) Agent {
	if model == "" || a.driver.ignoreModel {
		return a
	}
	return cloneAgent(a, func(c *sessionCLIAgent) { c.Model = model })
}

func (a *sessionCLIAgent) WithSessionID(sessionID string) Agent {
	return cloneAgent(a, func(c *sessionCLIAgent) { c.SessionID = sessionID })
}

func (a *sessionCLIAgent) WithCommand(command string) Agent {
	return cloneAgent(a, func(c *sessionCLIAgent) { c.Command = command })
}
