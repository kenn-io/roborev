package hooks

import (
	"context"
	_ "embed"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/template"
	"time"
	"uuid"

	kitagenthook "go.kenn.io/kit/agenthook"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/git"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

var (
	postAgentHook         = postAgentHookRequest
	agentHookEnsureDaemon = lifecycle.EnsureDaemon
)

//go:embed agent_hook_fix_reason.md.gotmpl
var agentHookFixReasonText string

var agentHookFixReasonTemplate = template.Must(
	template.New("agent-hook-fix-reason").Parse(agentHookFixReasonText),
)

func postAgentHookRequest(
	ctx context.Context,
	addr string,
	req agenthook.Request,
) (agenthook.Response, error) {
	ep, err := agentHookEndpoint(addr)
	if err != nil {
		return agenthook.Response{}, err
	}
	body, err := doAgentHookRequest(
		ctx, ep, agentHookRequestTimeout(ctx, req),
		func(ctx context.Context, api *roborevclient.Client, body []byte) (*http.Response, error) {
			return api.RecordAgentHookEventRaw(ctx, nil, roborevclient.WithBody(body))
		}, req,
	)
	if err != nil {
		return agenthook.Response{}, err
	}
	var out agenthook.Response
	if err := json.Unmarshal(body, &out); err != nil {
		return agenthook.Response{}, err
	}
	if req.MCP {
		out.Reason = strings.TrimSpace(out.Reason)
		if out.Triggered {
			out.Reason += "\n\nUse the roborev MCP tools to read reviews, comment, and close them. Use the MCP version of the roborev-fix skill."
			if addr != "" {
				out.Reason += " Connect to the same daemon at " + addr + "."
			}
		}
		if out.FixSessionID != nil {
			out.Reason += fmt.Sprintf("\n\nAfter auditing the original reviews, call roborev_complete_fix with fix_session_id %q.", out.FixSessionID.String())
		}
		return out, nil
	}
	if out.FixSessionID != nil {
		executable, err := os.Executable()
		if err != nil {
			return agenthook.Response{}, fmt.Errorf("resolve roborev executable: %w", err)
		}
		args := []string{"agent-hook", "fix-done"}
		if addr != "" {
			args = append(args, "--roborev-server", addr)
		}
		args = append(args, out.FixSessionID.String())
		commands, err := kitagenthook.BuildCommand(executable, args...)
		if err != nil {
			return agenthook.Response{}, fmt.Errorf("build fix completion command: %w", err)
		}
		var rendered strings.Builder
		if err := agentHookFixReasonTemplate.Execute(&rendered, struct {
			Reason  string
			Command string
		}{strings.TrimSpace(out.Reason), commands.Native}); err != nil {
			return agenthook.Response{}, fmt.Errorf("render fix completion instruction: %w", err)
		}
		out.Reason = strings.TrimSpace(rendered.String())
	}
	return out, nil
}

func postAgentHookFixDoneRequest(
	ctx context.Context,
	addr string,
	fixSessionID uuid.UUID,
) error {
	ep, err := agentHookEndpoint(addr)
	if err != nil {
		return err
	}
	_, err = doAgentHookRequest(
		ctx, ep, agentHookDefaultTimeout, func(ctx context.Context, api *roborevclient.Client, body []byte) (*http.Response, error) {
			return api.CompleteAgentHookFixRaw(ctx, nil, roborevclient.WithBody(body))
		},
		daemonapi.AgentHookFixDoneRequest{FixSessionID: fixSessionID},
	)
	return err
}

func runAgentHookStatus(stdout io.Writer) error {
	if err := agentHookEnsureDaemon(); err != nil {
		return err
	}
	ep, err := agentHookEndpoint("")
	if err != nil {
		return err
	}
	body, err := doAgentHookRequest(
		context.Background(), ep, agentHookDefaultTimeout, func(ctx context.Context, api *roborevclient.Client, _ []byte) (*http.Response, error) {
			return api.ListAgentHookSessionsRaw(ctx)
		}, nil,
	)
	if err != nil {
		return err
	}
	_, err = stdout.Write(body)
	return err
}

func runAgentHookReset(opts agenthook.ResetOptions, sessionID string, stdout io.Writer) error {
	if !opts.All && sessionID == "" {
		return fmt.Errorf("reset requires a session id or --all")
	}
	if err := agentHookEnsureDaemon(); err != nil {
		return err
	}
	ep, err := agentHookEndpoint("")
	if err != nil {
		return err
	}
	body, err := doAgentHookRequest(
		context.Background(), ep, agentHookDefaultTimeout, func(ctx context.Context, api *roborevclient.Client, body []byte) (*http.Response, error) {
			return api.ResetAgentHookSessionsRaw(ctx, nil, roborevclient.WithBody(body))
		},
		map[string]any{"all": opts.All, "session_id": sessionID},
	)
	if err != nil {
		return err
	}
	_, err = stdout.Write(body)
	return err
}

const agentHookDefaultTimeout = 5 * time.Second

// agentHookRequestTimeout gives a Stop event room for the daemon to wait on
// the agent's own reviews, but only in a repository that asks for the wait.
// A settings load error keeps the default.
func agentHookRequestTimeout(ctx context.Context, req agenthook.Request) time.Duration {
	if (req.Event.HookEventName != "" && req.Event.HookEventName != "Stop") ||
		req.FailedReviewThreshold <= 0 {
		return agentHookDefaultTimeout
	}
	root, err := git.GetRepoRootCtx(ctx, req.Event.CWD)
	if err != nil {
		return agentHookDefaultTimeout
	}
	flow, err := config.LoadAgentHookReviewFlow(ctx, root)
	if err != nil || !flow.ActOnFirstFailedReview {
		return agentHookDefaultTimeout
	}
	return agenthook.ReviewWaitLimit + 15*time.Second
}

func doAgentHookRequest(
	ctx context.Context,
	ep daemonapi.DaemonEndpoint,
	timeout time.Duration,
	call func(context.Context, *roborevclient.Client, []byte) (*http.Response, error),
	reqBody any,
) ([]byte, error) {
	var body []byte
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return nil, err
		}
		body = encoded
	}
	resp, err := call(ctx, ep.APIClient(timeout), body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	responseBody, readErr := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf(
			"roborev daemon returned %d: %s",
			resp.StatusCode, strings.TrimSpace(string(responseBody)),
		)
	}
	return responseBody, readErr
}

func agentHookEndpoint(addr string) (daemonapi.DaemonEndpoint, error) {
	if strings.TrimSpace(addr) == "" {
		return lifecycle.GetDaemonEndpoint(), nil
	}
	ep, err := daemonapi.ParseEndpoint(addr)
	if err != nil {
		return daemonapi.DaemonEndpoint{}, fmt.Errorf("parse roborev daemon address: %w", err)
	}
	return ep, nil
}
