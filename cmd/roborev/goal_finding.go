package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/internal/daemon"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

func previewGoalFinding(cmd *cobra.Command, ep daemon.DaemonEndpoint, req daemon.EnqueueRequest, quiet bool) (string, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	resp, err := ep.APIClient(0).PreviewGoalFindingRaw(cmd.Context(), nil, roborevclient.WithBody(data))
	if err != nil {
		return "", err
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("goal finding preview failed: %s", body)
	}
	var preview daemon.KataFindingPreviewResponse
	if err := json.Unmarshal(body, &preview); err != nil {
		return "", err
	}
	if preview.SnapshotID == "" {
		return "", fmt.Errorf("goal finding preview returned no snapshot ID")
	}
	rendered, err := json.MarshalIndent(preview.Finding, "", "  ")
	if err != nil {
		return "", err
	}
	if !quiet {
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), escapeFindingJSON(string(rendered))); err != nil {
			return "", err
		}
	}
	return preview.SnapshotID, nil
}

// escapeFindingJSON retains the exact JSON values while making terminal controls visible.
func escapeFindingJSON(input string) string {
	var b strings.Builder
	for _, r := range input {
		if r != '\n' && !unicode.IsPrint(r) {
			if r <= 0xffff {
				fmt.Fprintf(&b, "\\u%04x", r)
			} else {
				r -= 0x10000
				fmt.Fprintf(&b, "\\u%04x\\u%04x", 0xd800+(r>>10), 0xdc00+(r&0x3ff))
			}
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
