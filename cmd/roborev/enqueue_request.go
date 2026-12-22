package main

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"go.kenn.io/roborev/internal/daemon"
)

func encodeEnqueueRequest(req daemon.EnqueueRequest) ([]byte, error) {
	// Repair display text only. Changing a ref or repository path could select a different review target.
	req.CustomPrompt = strings.ToValidUTF8(req.CustomPrompt, "\uFFFD")
	req.OutputPrefix = strings.ToValidUTF8(req.OutputPrefix, "\uFFFD")
	for i, path := range req.AnalysisFiles {
		req.AnalysisFiles[i] = strings.ToValidUTF8(path, "\uFFFD")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode enqueue request: %w", err)
	}
	return body, nil
}
