package workerpool

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/rebuttal"
	"go.kenn.io/roborev/internal/storage"
)

type structuredRebuttalTestAgent struct {
	sessionID       string
	progress        string
	result          string
	prompt          string
	schema          jsontext.Value
	structuredCalls int
	proseCalls      int
}

func (*structuredRebuttalTestAgent) CheckReadOnlyReview(context.Context) error { return nil }

func (a *structuredRebuttalTestAgent) Name() string { return "test" }

func (a *structuredRebuttalTestAgent) writeProgress(out io.Writer) error {
	if out == nil {
		return nil
	}
	_, err := fmt.Fprintf(out, "{\"type\":\"session\",\"id\":%q}\n%s\n%s\n", a.sessionID, a.progress, a.result)
	return err
}

func (a *structuredRebuttalTestAgent) Review(_ context.Context, _, _, _ string, out io.Writer) (string, error) {
	a.proseCalls++
	if err := a.writeProgress(out); err != nil {
		return "", err
	}
	return a.progress + "\n" + a.result, nil
}

func (a *structuredRebuttalTestAgent) ReviewWithSchema(_ context.Context, _, _, prompt string, schema jsontext.Value, out io.Writer) (jsontext.Value, error) {
	a.structuredCalls++
	a.prompt = prompt
	a.schema = append(jsontext.Value(nil), schema...)
	if err := a.writeProgress(out); err != nil {
		return nil, err
	}
	return jsontext.Value(a.result), nil
}

func (a *structuredRebuttalTestAgent) WithReasoning(agent.ReasoningLevel) agent.Agent { return a }

func (a *structuredRebuttalTestAgent) WithAgentic(bool) agent.Agent { return a }

func (a *structuredRebuttalTestAgent) WithModel(string) agent.Agent { return a }

func (a *structuredRebuttalTestAgent) WithSessionID(id string) agent.Agent {
	a.sessionID = id
	return a
}

func (a *structuredRebuttalTestAgent) CommandLine() string { return "test" }

func TestRebuttalWorkerUsesAssessmentStructuredOutput(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	env := newWorkerTestContext(t, 1)
	old, err := agent.Get("test")
	require.NoError(t, err)
	t.Cleanup(func() { agent.Register(old) })

	const result = `{"outcome":"refuted","explanation":"The caller checks the value."}`
	a := &structuredRebuttalTestAgent{
		progress: "Checking the caller's validation.",
		result:   result,
	}
	agent.Register(a)
	const focused = "focused request"
	bound, err := rebuttal.EncodeSelection(rebuttal.Selection{ReviewUUID: "original-version", Finding: "synthetic finding"}, focused)
	require.NoError(t, err)
	job, err := env.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: env.Repo.ID, Agent: "test", JobType: storage.JobTypeTask,
		Source: storage.JobSourceRebuttal, SessionID: "original-session",
		Prompt: bound,
	})
	require.NoError(t, err)
	claimed, err := env.DB.ClaimJob("worker")
	require.NoError(t, err)
	require.NotNil(t, claimed)

	env.Pool.ProcessJob("worker", claimed)

	got, err := env.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusDone, got.Status)
	assert.Equal(t, bound, got.Prompt)
	assert.Equal(t, focused, a.prompt)
	review, err := env.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	assert.JSONEq(t, result, review.Output)
	assert.Equal(t, "original-session", a.sessionID)
	assert.Equal(t, 1, a.structuredCalls)
	assert.Zero(t, a.proseCalls)
	assert.JSONEq(t, `{"type":"object","additionalProperties":false,"required":["outcome","explanation"],"properties":{"outcome":{"type":"string","enum":["confirmed","refuted","superseded"]},"explanation":{"type":"string","minLength":1}}}`, string(a.schema))
}

func TestRebuttalWorkerNeverStartsFreshOrRetries(t *testing.T) {
	for _, tc := range []struct {
		name, session, path string
		fail                bool
	}{
		{name: "missing session"},
		{name: "missing worktree", session: "original-session", path: "missing-checkout"},
		{name: "agent failure", session: "original-session", fail: true},
		{name: "success", session: "original-session"},
		{name: "malformed result", session: "original-session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			env := newWorkerTestContext(t, 1)
			old, err := agent.Get("test")
			require.NoError(t, err)
			t.Cleanup(func() { agent.Register(old) })
			a := agent.NewTestAgent()
			a.Fail = tc.fail
			a.Output = `{"outcome":"refuted","explanation":"Verified the guard rejects the input before this path runs."}`
			if tc.name == "malformed result" {
				a.Output = "invalid assessment"
			}
			agent.Register(a)
			j, err := env.DB.EnqueueJob(storage.EnqueueOpts{RepoID: env.Repo.ID, Agent: "test", JobType: storage.JobTypeTask, Source: "rebuttal", SessionID: tc.session, WorktreePath: tc.path, Prompt: "focused request"})
			require.NoError(t, err)
			claimed, err := env.DB.ClaimJob("worker")
			require.NoError(t, err)
			require.NotNil(t, claimed)
			_, events := env.Broadcaster.Subscribe("")
			env.Pool.ProcessJob("worker", claimed)
			got, err := env.DB.GetJobByID(j.ID)
			require.NoError(t, err)
			terminal := map[string]daemonapi.Event{}
			for len(events) > 0 {
				e := <-events
				assert.True(t, e.SuppressHooks, "rebuttal %s event must not run hooks", e.Type)
				terminal[e.Type] = e
			}
			if tc.name == "success" {
				assert.Equal(t, storage.JobStatusDone, got.Status)
				calls := a.Calls()
				require.Len(t, calls, 1)
				assert.Equal(t, "original-session", calls[0].SessionID)
				assert.Equal(t, "focused request", calls[0].Prompt)
				require.Contains(t, terminal, "review.completed")
				assert.Empty(t, terminal["review.completed"].Verdict, "assessments must not report a review verdict")
			} else {
				assert.Contains(t, terminal, "review.failed")
				assert.Equal(t, storage.JobStatusFailed, got.Status)
				assert.Zero(t, got.RetryCount)
				if !tc.fail && tc.name != "malformed result" {
					assert.Empty(t, a.Calls())
				}
			}
		})
	}
}
