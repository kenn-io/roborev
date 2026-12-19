package agent

import (
	"bufio"
	"bytes"
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const codexGoalReady = `{"id":1,"result":{}}
{"id":2,"result":{"thread":{"id":"thread-1"}}}
{"id":3,"result":{"goal":{"status":"paused"}}}
{"method":"thread/goal/updated","params":{"threadId":"thread-1","goal":{"status":"paused"}}}
{"method":"turn/started","params":{"threadId":"thread-1","turn":{"status":"inProgress"}}}
{"id":4,"result":{"turn":{"status":"inProgress"}}}
`

func TestCodexFixGoalWaitsForContinuationAndFinalOutput(t *testing.T) {
	assert := assert.New(t)
	var requests, output bytes.Buffer
	capture := NewSessionCaptureWriter(&output, nil, nil)
	server := codexGoalReady + `{"id":5,"result":{"goal":{"status":"active"}}}
{"method":"item/completed","params":{"threadId":"thread-1","item":{"type":"agentMessage","text":"Considering a provisional fix."}}}
{"method":"item/started","params":{"threadId":"thread-1","item":{"type":"fileChange"}}}
{"method":"item/completed","params":{"threadId":"thread-1","item":{"type":"fileChange"}}}
{"method":"item/completed","params":{"threadId":"thread-1","item":{"type":"agentMessage","text":"Applied the fix."}}}
{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"status":"completed"}}}
{"method":"turn/started","params":{"threadId":"thread-1","turn":{"status":"inProgress"}}}
{"method":"item/completed","params":{"threadId":"thread-1","item":{"type":"agentMessage","text":"The test might fail."}}}
{"method":"item/completed","params":{"threadId":"thread-1","item":{"type":"mcpToolCall"}}}
{"method":"thread/goal/updated","params":{"threadId":"thread-1","goal":{"status":"complete"}}}
{"method":"item/completed","params":{"threadId":"thread-1","item":{"type":"agentMessage","text":"Verified and committed."}}}
{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"status":"completed"}}}
`
	c := codexGoalClient{in: &requests, out: bufio.NewReader(strings.NewReader(server)), stream: capture}
	prompt := "Read this full fix request.\n" + strings.Repeat("finding ", 600)
	report, err := c.run(t.TempDir(), "configured-model", "", "Implement the fix", prompt)
	require.NoError(t, err)
	assert.Equal("Applied the fix.\n\nVerified and committed.", report)
	assert.Equal("thread-1", capture.SessionID())
	assert.Contains(output.String(), "Considering a provisional fix.")
	assert.Contains(output.String(), "The test might fail.")
	assert.Contains(output.String(), "Codex is continuing the goal in another turn.")
	assert.Contains(output.String(), "Codex goal completed.")

	calls := strings.Split(strings.TrimSpace(requests.String()), "\n")
	require.Len(t, calls, 6)
	var turn struct {
		Method string `json:"method"`
		Params struct {
			Input []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"input"`
		} `json:"params"`
	}
	require.NoError(t, json.Unmarshal([]byte(calls[4]), &turn))
	assert.Equal("turn/start", turn.Method)
	require.Len(t, turn.Params.Input, 1)
	assert.Equal("text", turn.Params.Input[0].Type)
	assert.Equal(prompt, turn.Params.Input[0].Text)
	assert.Contains(calls[2], `"model":"configured-model"`)
}

func TestCodexFixGoalDoesNotActivateAfterFirstTurnFails(t *testing.T) {
	for _, status := range []string{"failed", "interrupted"} {
		t.Run(status, func(t *testing.T) {
			var requests, output bytes.Buffer
			server := strings.Replace(codexGoalReady, `{"id":4`, `{"method":"item/completed","params":{"threadId":"thread-1","item":{"type":"agentMessage","text":"Could not apply the fix."}}}
{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"status":"`+status+`"}}}
{"id":4`, 1)
			c := codexGoalClient{in: &requests, out: bufio.NewReader(strings.NewReader(server)), stream: &output}
			report, err := c.run(t.TempDir(), "", "", "Implement the fix", "Fix the finding")
			require.ErrorContains(t, err, "turn "+status)
			assert.Equal(t, "Could not apply the fix.", report)
			assert.NotContains(t, requests.String(), `"status":"active"`)
		})
	}
}

func TestCodexFixGoalReturnsErrorForUnfinishedGoal(t *testing.T) {
	for _, status := range []string{"blocked", "paused", "budgetLimited", "usageLimited"} {
		t.Run(status, func(t *testing.T) {
			var output bytes.Buffer
			server := codexGoalReady + `{"id":5,"result":{"goal":{"status":"active"}}}
{"method":"thread/goal/updated","params":{"threadId":"thread-1","goal":{"status":"` + status + `"}}}
{"method":"item/completed","params":{"threadId":"thread-1","item":{"type":"agentMessage","text":"Final status explanation."}}}
{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"status":"completed"}}}
`
			c := codexGoalClient{in: &bytes.Buffer{}, out: bufio.NewReader(strings.NewReader(server)), stream: &output}
			report, err := c.run(t.TempDir(), "", "", "Implement the fix", "Fix the finding")
			require.ErrorContains(t, err, "goal stopped with status "+status)
			assert.Equal(t, "Final status explanation.", report)
			assert.NotContains(t, output.String(), "Codex goal completed.")
			limit, classified := LimitClassificationFromError(err)
			if status == "usageLimited" {
				require.True(t, classified)
				assert.Equal(t, LimitKindQuota, limit.Kind)
			} else {
				assert.False(t, classified)
			}
		})
	}
}

func TestCodexFixGoalPreservesQuotaStopBeforeActivation(t *testing.T) {
	var requests, output bytes.Buffer
	server := strings.Replace(codexGoalReady, `{"id":4`, `{"method":"thread/goal/updated","params":{"threadId":"thread-1","goal":{"status":"usageLimited"}}}
{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"status":"completed"}}}
{"id":4`, 1)
	c := codexGoalClient{in: &requests, out: bufio.NewReader(strings.NewReader(server)), stream: &output}
	_, err := c.run(t.TempDir(), "", "", "Implement the fix", "Fix the finding")
	require.ErrorContains(t, err, "goal stopped with status usageLimited")
	limit, classified := LimitClassificationFromError(err)
	require.True(t, classified)
	assert.Equal(t, LimitKindQuota, limit.Kind)
	assert.NotContains(t, requests.String(), `"status":"active"`)
}

func TestCodexFixGoalPreservesQuotaResetDetails(t *testing.T) {
	server := codexGoalReady + `{"id":5,"result":{"goal":{"status":"active"}}}
{"method":"thread/goal/updated","params":{"threadId":"thread-1","goal":{"status":"usageLimited"}}}
{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"status":"failed","error":{"message":"Try again at 17:42. Reset after 48m."}}}}
`
	c := codexGoalClient{in: &bytes.Buffer{}, out: bufio.NewReader(strings.NewReader(server)), stream: &bytes.Buffer{}}
	_, err := c.run(t.TempDir(), "", "", "Implement the fix", "Fix the finding")
	require.ErrorContains(t, err, "Try again at 17:42")
	limit, classified := LimitClassificationFromError(err)
	require.True(t, classified)
	assert.Equal(t, LimitKindQuota, limit.Kind)
	assert.Equal(t, "17:42", limit.ResetAt.Format("15:04"))
	assert.Equal(t, 48*time.Minute, limit.CooldownFor)
}

func TestCodexFixGoalChecksSupportBeforeStartingTurn(t *testing.T) {
	var requests, output bytes.Buffer
	server := `{"id":1,"result":{}}
{"id":2,"result":{"thread":{"id":"thread-1"}}}
{"id":3,"error":{"code":-32601,"message":"unknown method"}}
`
	c := codexGoalClient{in: &requests, out: bufio.NewReader(strings.NewReader(server)), stream: &output}
	_, err := c.run(t.TempDir(), "", "", "Implement the fix", "Fix the finding")
	require.ErrorContains(t, err, "requires a Codex CLI with Goal mode")
	assert.NotContains(t, requests.String(), `"method":"turn/start"`)
}

func TestCodexFixGoalPreservesUnfinishedGoalOnResume(t *testing.T) {
	var requests, output bytes.Buffer
	server := `{"id":1,"result":{}}
{"id":2,"result":{"thread":{"id":"thread-1"}}}
{"id":3,"result":{"goal":{"status":"active"}}}
`
	c := codexGoalClient{in: &requests, out: bufio.NewReader(strings.NewReader(server)), stream: &output}
	_, err := c.run(t.TempDir(), "", "thread-1", "Implement the fix", "Fix the finding")
	require.ErrorContains(t, err, "resumed session already has a goal with status active")
	assert.Contains(t, requests.String(), `"method":"thread/resume"`)
	assert.NotContains(t, requests.String(), `"method":"thread/goal/clear"`)
}
