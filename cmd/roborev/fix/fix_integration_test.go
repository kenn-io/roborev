//go:build integration

package fix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestEnqueueIfNeeded(t *testing.T) {
	const sha = "abc123def456"
	for _, tc := range []struct {
		name string
		hook bool
	}{
		{name: "no hook"},
		{name: "installed hook without a job", hook: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := testutil.NewGitRepo(t)
			if tc.hook {
				repo.WriteNamedHook("post-commit", githook.GeneratePostCommit())
			}
			var shaChecks, enqueues atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/jobs":
					if r.URL.Query().Get("git_ref") == sha {
						shaChecks.Add(1)
					}
					clitest.WriteJobs(w, []storage.ReviewJob{})
				case "/api/enqueue":
					enqueues.Add(1)
					var req daemonapi.EnqueueRequest
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					assert.Equal(t, storage.JobSourcePostCommit, req.Source)
					assert.Equal(t, sha, req.GitRef)
					w.WriteHeader(http.StatusCreated)
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()
			clitest.PatchServerAddr(t, ts.URL)

			require.NoError(t, enqueueIfNeeded(t.Context(), ts.URL, repo.Path(), sha))
			assert.EqualValues(t, 1, shaChecks.Load())
			assert.EqualValues(t, 1, enqueues.Load())
		})
	}
}

// withFreshTestAgent registers a brand-new *agent.TestAgent under the
// name "test", returning the instance so the test can read its
// recorded calls. Restores the default test agent in cleanup.
func withFreshTestAgent(t *testing.T) *agent.TestAgent {
	t.Helper()
	a := agent.NewTestAgent()
	agent.Register(a)
	t.Cleanup(func() {
		agent.Unregister("test")
		agent.Register(agent.NewTestAgent())
	})
	return a
}

// resumeDirAgent records the directories its resume check is asked about.
type resumeDirAgent struct {
	*agent.TestAgent
	dirs *[]string
}

func (a resumeDirAgent) CheckSessionResume(sessionID, dir string) error {
	*a.dirs = append(*a.dirs, dir)
	return nil
}

// failOnNthAgent wraps an Agent and returns an error on the failOn-th
// call (1-based). Other methods pass through.
type failOnNthAgent struct {
	inner  *agent.TestAgent
	failOn int
	calls  *int
}

func (a *failOnNthAgent) Name() string { return a.inner.Name() }

func (a *failOnNthAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	*a.calls++
	if *a.calls == a.failOn {
		// Still record the call so we can assert SessionID was passed in.
		_, _ = a.inner.Review(ctx, repoPath, commitSHA, prompt, io.Discard)
		return "", fmt.Errorf("simulated failure on call %d", a.failOn)
	}
	return a.inner.Review(ctx, repoPath, commitSHA, prompt, output)
}

func (a *failOnNthAgent) WithReasoning(level agent.ReasoningLevel) agent.Agent {
	return &failOnNthAgent{inner: a.inner.WithReasoning(level).(*agent.TestAgent), failOn: a.failOn, calls: a.calls}
}

func (a *failOnNthAgent) WithAgentic(agentic bool) agent.Agent {
	return a
}

func (a *failOnNthAgent) WithModel(model string) agent.Agent {
	return a
}

func (a *failOnNthAgent) WithSessionID(id string) agent.Agent {
	return &failOnNthAgent{inner: a.inner.WithSessionID(id).(*agent.TestAgent), failOn: a.failOn, calls: a.calls}
}

func (a *failOnNthAgent) CommandLine() string { return a.inner.CommandLine() }

// namedAgent overrides Name() to keep the registry happy after
// substitution. It intentionally does NOT implement SessionAgent so
// wrapping a non-session inner agent doesn't accidentally advertise
// resume support to the tracker.
type namedAgent struct {
	name  string
	inner agent.Agent
}

func (a *namedAgent) Name() string { return a.name }

func (a *namedAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	return a.inner.Review(ctx, repoPath, commitSHA, prompt, output)
}

func (a *namedAgent) WithReasoning(level agent.ReasoningLevel) agent.Agent {
	return &namedAgent{name: a.name, inner: a.inner.WithReasoning(level)}
}

func (a *namedAgent) WithAgentic(agentic bool) agent.Agent {
	return &namedAgent{name: a.name, inner: a.inner.WithAgentic(agentic)}
}

func (a *namedAgent) WithModel(model string) agent.Agent {
	return &namedAgent{name: a.name, inner: a.inner.WithModel(model)}
}

func (a *namedAgent) CommandLine() string { return a.inner.CommandLine() }

// namedSessionAgent extends namedAgent with WithSessionID for cases
// where the inner agent supports session resume (e.g. the cascade test).
type namedSessionAgent struct {
	namedAgent
}

func (a *namedSessionAgent) WithReasoning(level agent.ReasoningLevel) agent.Agent {
	return &namedSessionAgent{namedAgent: namedAgent{name: a.name, inner: a.inner.WithReasoning(level)}}
}

func (a *namedSessionAgent) WithAgentic(agentic bool) agent.Agent {
	return &namedSessionAgent{namedAgent: namedAgent{name: a.name, inner: a.inner.WithAgentic(agentic)}}
}

func (a *namedSessionAgent) WithModel(model string) agent.Agent {
	return &namedSessionAgent{namedAgent: namedAgent{name: a.name, inner: a.inner.WithModel(model)}}
}

func (a *namedSessionAgent) WithSessionID(id string) agent.Agent {
	if sa, ok := a.inner.(agent.SessionAgent); ok {
		return &namedSessionAgent{namedAgent: namedAgent{name: a.name, inner: sa.WithSessionID(id)}}
	}
	return a
}

type nonSessionStub struct{ calls int }

func (a *nonSessionStub) Name() string { return "test" }

func (a *nonSessionStub) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	a.calls++
	if output != nil {
		_, _ = output.Write([]byte("plain output"))
	}
	return "ok", nil
}

func (a *nonSessionStub) WithReasoning(level agent.ReasoningLevel) agent.Agent { return a }

func (a *nonSessionStub) WithAgentic(agentic bool) agent.Agent { return a }

func (a *nonSessionStub) WithModel(model string) agent.Agent { return a }

func (a *nonSessionStub) CommandLine() string { return "test" }

// unresumableTestAgent is the test agent with a resume check that always fails.
type unresumableTestAgent struct{ *agent.TestAgent }

func (a unresumableTestAgent) CheckSessionResume(id, dir string) error {
	return errors.New("recorded in another directory")
}
