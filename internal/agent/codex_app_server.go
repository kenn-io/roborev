package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"go.kenn.io/roborev/internal/agent/launch"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/procutil"
)

// startCodexAppServerProbe starts a short-lived stdio connection for metadata
// queries. Use the same command, configuration, and probe environment as the
// login check.
func startCodexAppServerProbe(ctx context.Context, a *CodexAgent, extra []string) (io.Writer, *bufio.Reader, func(), error) {
	args := append([]string{"app-server"}, extra...)
	for _, override := range a.ConfigOverrides {
		args = append(args, "-c", override)
	}
	cmd := procutil.CommandContext(ctx, a.Command, args...)
	launch.ConfigureCapabilityProbe(ctx, cmd)
	cmd.WaitDelay = identityProbeWaitDelay
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = in.Close()
		return nil, nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = in.Close()
		_ = out.Close()
		return nil, nil, nil, err
	}
	stopClose := launch.CloseOnContextDone(ctx, out, nil)
	stop := func() {
		stopClose()
		_ = in.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	return in, bufio.NewReader(out), stop, nil
}

// CodexModelCatalog returns the installed Codex client's visible model IDs.
// The boolean distinguishes a valid catalog from an unavailable probe.
func CodexModelCatalog(ctx context.Context, cfg *config.Config) ([]string, bool) {
	available, err := GetAvailableExactWithConfigFromConfig(nil, "codex", cfg)
	if err != nil {
		return nil, false
	}
	codex, ok := available.(*CodexAgent)
	if !ok {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, identityProbeTimeout)
	defer cancel()
	in, reader, stop, err := startCodexAppServerProbe(ctx, codex, []string{"--listen", "stdio://"})
	if err != nil {
		return nil, false
	}
	defer stop()
	models, err := readCodexModelCatalog(in, reader)
	return models, err == nil
}

func readCodexModelCatalog(in io.Writer, reader *bufio.Reader) ([]string, error) {
	encoder := json.NewEncoder(in)
	if err := encoder.Encode(map[string]any{
		"id": "initialize", "method": "initialize",
		"params": map[string]any{"clientInfo": map[string]string{"name": "roborev", "version": "1"}},
	}); err != nil {
		return nil, err
	}
	if err := readCodexProbeReply(reader, "initialize", nil); err != nil {
		return nil, err
	}
	if err := encoder.Encode(map[string]string{"method": "initialized"}); err != nil {
		return nil, err
	}
	var models []string
	seenModels := make(map[string]bool)
	seenCursors := make(map[string]bool)
	params := struct {
		IncludeHidden bool   `json:"includeHidden"`
		Cursor        string `json:"cursor,omitempty"`
	}{}
	for {
		if err := encoder.Encode(map[string]any{"id": "models", "method": "model/list", "params": params}); err != nil {
			return nil, err
		}
		var page struct {
			Data []struct {
				Model  string `json:"model"`
				Hidden bool   `json:"hidden"`
			} `json:"data"`
			NextCursor string `json:"nextCursor"`
		}
		if err := readCodexProbeReply(reader, "models", &page); err != nil {
			return nil, err
		}
		if page.Data == nil {
			return nil, fmt.Errorf("codex model catalog has no model list")
		}
		for _, entry := range page.Data {
			model := strings.TrimSpace(entry.Model)
			if !entry.Hidden && model != "" && !seenModels[model] {
				models = append(models, model)
				seenModels[model] = true
			}
		}
		if page.NextCursor == "" {
			return models, nil
		}
		if seenCursors[page.NextCursor] {
			return nil, fmt.Errorf("codex model catalog repeated a page")
		}
		seenCursors[page.NextCursor] = true
		params.Cursor = page.NextCursor
	}
}

func readCodexProbeReply(reader *bufio.Reader, id string, result any) error {
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return err
		}
		var reply struct {
			ID     string          `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(line, &reply) != nil || reply.ID != id {
			continue
		}
		if len(reply.Error) != 0 || len(reply.Result) == 0 || string(reply.Result) == "null" {
			return fmt.Errorf("codex app-server returned no result for %s", id)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(reply.Result, result)
	}
}
