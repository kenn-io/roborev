package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/internal/daemon"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

func previewGoalFinding(cmd *cobra.Command, ep daemon.DaemonEndpoint, req daemon.GoalFindingRequest, quiet bool) (string, error) {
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
		return "", fmt.Errorf("goal finding preview failed: %s", formatDaemonErrorBody(body, resp.Status))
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

func formatDaemonErrorBody(body []byte, fallback string) string {
	var errResp daemon.ErrorResponse
	if err := json.Unmarshal(body, &errResp); err == nil && errResp.Error != "" {
		return sanitizeSearchSingleLine(errResp.Error)
	}
	if trimmed := strings.TrimSpace(string(body)); trimmed != "" {
		return sanitizeSearchSingleLine(trimmed)
	}
	return sanitizeSearchSingleLine(fallback)
}

// escapeFindingJSON retains the exact JSON values while making terminal controls visible.
func escapeFindingJSON(input string) string {
	var b strings.Builder
	for _, r := range input {
		if r == '\n' || unicode.IsPrint(r) {
			b.WriteRune(r)
			continue
		}
		for _, u := range utf16.AppendRune(nil, r) {
			fmt.Fprintf(&b, "\\u%04x", u)
		}
	}
	return b.String()
}
