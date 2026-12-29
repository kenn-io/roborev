package jobtest

import (
	"context"
	"io"
	"testing"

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
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: name,
		ReviewFn: func(ctx context.Context, repoPath, commitSHA, reviewPrompt string, output io.Writer) (string, error) {
			return string(testutil.ReviewFixtureJSON("No issues found.")), nil
		},
	})
}
