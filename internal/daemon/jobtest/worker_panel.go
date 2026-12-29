package jobtest

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/testutil"
)

// MemberSpec describes one panel member to enqueue in a test run.
type MemberSpec struct {
	Name         string
	ReviewType   string
	Agent        string
	Instructions string
	Timeout      string
	NonVoting    bool
	AllowFailure bool
}

// RegisterPassingAgent registers a FakeAgent that always returns a clean verdict.
func RegisterPassingAgent(t *testing.T, name string) {
	t.Helper()
	agent.RegisterForTest(t, PassingAgent(name))
}

// ReplaceAgent swaps a registered agent for the given stub until the test ends.
// The stub needs no installed command, so roborev treats it as available.
func ReplaceAgent(t *testing.T, stub agent.Agent) {
	t.Helper()
	original, err := agent.Get(stub.Name())
	require.NoError(t, err)
	agent.Register(stub)
	t.Cleanup(func() { agent.Register(original) })
}

// PassingAgent is a FakeAgent that always returns a clean verdict.
func PassingAgent(name string) *agent.FakeAgent {
	return &agent.FakeAgent{
		NameStr: name,
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	}
}
