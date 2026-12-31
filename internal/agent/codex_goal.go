package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"

	"go.kenn.io/roborev/internal/agent/launch"
	"go.kenn.io/roborev/internal/proctrack"
	"go.kenn.io/roborev/internal/procutil"
)

// RunFixGoal runs a foreground fix through the Codex App Server Goal API.
func (a *CodexAgent) RunFixGoal(ctx context.Context, repoPath, objective, prompt string, output io.Writer) (string, error) {
	if !effectiveAgentic(ctx, a.Agentic) || a.sandbox != nil || a.IgnoreUserConfig || launch.UntrustedCheckout(ctx) || launch.IsCIReview(ctx) {
		return "", fmt.Errorf("goal mode requires a foreground agentic fix using the local Codex configuration")
	}
	if output == nil {
		output = io.Discard
	}

	args := []string{"app-server", "--enable", "goals"}
	for _, override := range a.ConfigOverrides {
		args = append(args, "-c", override)
	}
	if a.SuppressSkillInstructions {
		args = append(args, "-c", codexDisableSkillsConfig)
	}
	if effort := a.codexReasoningEffort(); effort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", effort))
	}

	cmd := procutil.CommandContext(ctx, a.Command, args...)
	cmd.Dir = repoPath
	tracker := launch.ConfigureSubprocess(ctx, cmd)
	cmd.WaitDelay = launch.StreamingCLIWaitDelay
	stdout := launch.NewStreamingBuffer()
	defer stdout.Close()
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	defer stdin.Close()
	proc, err := proctrack.Start(ctx, cmd)
	if err != nil {
		return "", fmt.Errorf("start Codex App Server: %w", err)
	}
	wait := make(chan struct{})
	go func() {
		_ = proc.Wait()
		_ = stdout.Close()
		close(wait)
	}()
	stopClosingPipe := launch.CloseOnContextDone(ctx, stdout, tracker)
	defer stopClosingPipe()

	client := codexGoalClient{in: stdin, out: bufio.NewReader(stdout), stream: output}
	result, err := client.run(repoPath, a.Model, a.SessionID, objective, prompt)
	_ = cmd.Process.Kill()
	<-wait
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err != nil {
		if diagnostics := strings.TrimSpace(stderr.String()); diagnostics != "" {
			err = fmt.Errorf("%w\n%s", err, diagnostics)
		}
		return result, fmt.Errorf("run Codex goal: %w", err)
	}
	return result, nil
}

type codexGoalClient struct {
	in         io.Writer
	out        *bufio.Reader
	stream     io.Writer
	requestID  int
	threadID   string
	tracking   bool
	status     string
	turnActive bool
	turnErr    error
	turnText   *trailingReviewText
	messages   []string
}

type codexGoalResponse struct {
	Goal *struct {
		Status string `json:"status"`
	} `json:"goal"`
}

type codexGoalRPC struct {
	ID     jsontext.Value `json:"id,omitempty"`
	Method string         `json:"method,omitempty"`
	Params jsontext.Value `json:"params,omitempty"`
	Result jsontext.Value `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (c *codexGoalClient) run(repoPath, model, sessionID, objective, prompt string) (string, error) {
	if err := c.call("initialize", map[string]any{
		"clientInfo":   map[string]string{"name": "roborev", "version": "1"},
		"capabilities": map[string]bool{"experimentalApi": true},
	}, nil); err != nil {
		return "", err
	}
	if err := writeCodexGoalLine(c.in, codexGoalRPC{Method: "initialized"}); err != nil {
		return "", err
	}

	method := "thread/start"
	options := map[string]any{"cwd": repoPath, "approvalPolicy": "never", "sandbox": "danger-full-access"}
	if sessionID == "" {
		options["threadSource"] = codexThreadSourceRoborev
	} else {
		method = "thread/resume"
		options["threadId"], options["excludeTurns"] = sessionID, true
	}
	if model != "" {
		options["model"] = model
	}
	var thread struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := c.call(method, options, &thread); err != nil {
		return "", err
	}
	c.threadID = thread.Thread.ID
	if c.threadID == "" {
		return "", fmt.Errorf("%s returned no thread ID", method)
	}
	_ = writeCodexGoalLine(c.stream, map[string]string{"type": "thread.started", "thread_id": c.threadID})

	threadRef := map[string]string{"threadId": c.threadID}
	if sessionID != "" {
		var saved codexGoalResponse
		if err := c.call("thread/goal/get", threadRef, &saved); err != nil {
			return "", err
		}
		if saved.Goal != nil {
			if saved.Goal.Status != "complete" {
				return "", fmt.Errorf("resumed session already has a goal with status %s", saved.Goal.Status)
			}
			if err := c.call("thread/goal/clear", threadRef, nil); err != nil {
				return "", err
			}
		}
	}

	// A paused goal cannot start a continuation before Codex has the fix
	// prompt. Submit the complete findings as user input to the first turn.
	if err := c.call("thread/goal/set", map[string]string{
		"threadId": c.threadID, "objective": objective, "status": "paused", "origin": "user",
	}, nil); err != nil {
		return "", fmt.Errorf("prepare goal (requires a Codex CLI with Goal mode): %w", err)
	}
	fmt.Fprintf(c.stream, "Codex goal started in session %s\n", c.threadID)
	c.tracking = true
	c.turnActive = true
	c.turnText = newTrailingReviewText()
	if err := c.call("turn/start", map[string]any{
		"threadId": c.threadID,
		"input":    []map[string]string{{"type": "text", "text": prompt}},
	}, nil); err != nil {
		return "", err
	}
	// Turn and goal notifications can arrive while turn/start is in flight.
	// Activate only when the initial goal is still waiting for activation.
	if c.turnErr == nil && c.status == "" {
		var active codexGoalResponse
		if err := c.call("thread/goal/set", map[string]string{
			"threadId": c.threadID, "status": "active", "origin": "user",
		}, &active); err != nil {
			return "", err
		}
		if active.Goal == nil || active.Goal.Status == "" {
			return "", fmt.Errorf("missing goal status in Codex response")
		}
		if c.status == "" {
			c.status = active.Goal.Status
		}
	}
	for c.turnErr == nil && (c.status == "active" || c.turnActive) {
		if _, err := c.receive(); err != nil {
			return strings.Join(c.messages, "\n\n"), err
		}
	}
	result := strings.Join(c.messages, "\n\n")
	if c.turnErr != nil || c.status != "complete" {
		err := c.turnErr
		if err == nil {
			err = fmt.Errorf("goal stopped with status %s", c.status)
		}
		if c.status == "usageLimited" {
			message := err.Error()
			err = WithLimitClassification(err, LimitClassification{
				Kind: LimitKindQuota, Agent: "codex", Message: message,
				ResetAt: ParseResetTime(message), CooldownFor: ParseResetDuration(message),
			})
		}
		return result, err
	}
	fmt.Fprintln(c.stream, "Codex goal completed.")
	return result, nil
}

func writeCodexGoalLine(w io.Writer, value any) error {
	line, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = w.Write(append(line, '\n'))
	return err
}

func (c *codexGoalClient) call(method string, params, result any) error {
	c.requestID++
	id := jsontext.Value(fmt.Appendf(nil, "%d", c.requestID))
	payload, err := json.Marshal(params)
	if err != nil {
		return err
	}
	if err := writeCodexGoalLine(c.in, codexGoalRPC{ID: id, Method: method, Params: payload}); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	for {
		msg, err := c.receive()
		if err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		if msg.Method != "" || !bytes.Equal(msg.ID, id) {
			continue
		}
		if msg.Error != nil {
			return fmt.Errorf("%s: %s (code %d)", method, msg.Error.Message, msg.Error.Code)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(msg.Result, result)
	}
}

func (c *codexGoalClient) receive() (codexGoalRPC, error) {
	line, err := c.out.ReadBytes('\n')
	if err != nil {
		return codexGoalRPC{}, fmt.Errorf("read Codex App Server: %w", err)
	}
	var msg codexGoalRPC
	if err := json.Unmarshal(line, &msg); err != nil {
		return msg, fmt.Errorf("decode Codex App Server message: %w", err)
	}
	if msg.Method == "" {
		return msg, nil
	}
	if len(msg.ID) != 0 {
		return msg, fmt.Errorf("unsupported client method requested by Codex: %s", msg.Method)
	}
	return msg, c.observe(msg)
}

func (c *codexGoalClient) observe(msg codexGoalRPC) error {
	switch msg.Method {
	case "turn/started", "turn/completed", "thread/goal/updated", "thread/goal/cleared", "item/started", "item/completed":
	default:
		return nil
	}
	var event struct {
		codexGoalResponse
		ThreadID string `json:"threadId"`
		Turn     struct {
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"turn"`
		Item struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Text    string `json:"text,omitempty"`
			Command string `json:"command,omitempty"`
		} `json:"item"`
	}
	if err := json.Unmarshal(msg.Params, &event); err != nil {
		return fmt.Errorf("%s: %w", msg.Method, err)
	}
	if !c.tracking || event.ThreadID != c.threadID {
		return nil
	}
	switch msg.Method {
	case "thread/goal/updated":
		if event.Goal != nil && (c.status != "" || event.Goal.Status != "paused") {
			c.status = event.Goal.Status
		}
	case "thread/goal/cleared":
		if c.status != "" {
			c.status = "cleared"
		}
	case "turn/started":
		if !c.turnActive {
			fmt.Fprintln(c.stream, "Codex is continuing the goal in another turn.")
		}
		c.turnActive = true
	case "turn/completed":
		c.turnActive = false
		if report := c.turnText.Join("\n"); report != "" {
			c.messages = append(c.messages, report)
		}
		c.turnText.ResetAfterTool()
		if event.Turn.Error != nil {
			c.turnErr = fmt.Errorf("turn %s: %s", event.Turn.Status, event.Turn.Error.Message)
		} else if event.Turn.Status != "completed" {
			c.turnErr = fmt.Errorf("turn %s", event.Turn.Status)
		}
	case "item/started", "item/completed":
		switch event.Item.Type {
		case "agentMessage":
			if msg.Method == "item/completed" && strings.TrimSpace(event.Item.Text) != "" {
				c.turnText.AddWithID(event.Item.ID, event.Item.Text)
			}
			event.Item.Type = "agent_message"
		case "commandExecution":
			c.turnText.ResetAfterTool()
			event.Item.Type = "command_execution"
		case "fileChange":
			c.turnText.ResetAfterTool()
			event.Item.Type = "file_change"
		case "mcpToolCall", "dynamicToolCall", "functionCallOutput", "collabAgentToolCall",
			"subAgentActivity", "webSearch", "imageView", "imageGeneration", "sleep":
			c.turnText.ResetAfterTool()
			return nil
		default:
			return nil
		}
		_ = writeCodexGoalLine(c.stream, map[string]any{
			"type": strings.Replace(msg.Method, "/", ".", 1), "item": event.Item,
		})
	}
	return nil
}
