package session

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"go.kenn.io/roborev/internal/daemonapi"
)

func EncodeEnqueueRequest(req daemonapi.EnqueueRequest) ([]byte, error) {
	// Repair display text only. Changing a ref or repository path could select a different review target.
	req.CustomPrompt = strings.ToValidUTF8(req.CustomPrompt, "\uFFFD")
	for i, path := range req.AnalysisFiles {
		req.AnalysisFiles[i] = strings.ToValidUTF8(path, "\uFFFD")
		if req.AnalysisFiles[i] != path {
			// The repaired name may belong to a different file at this commit.
			req.AnalysisCommitSHA = ""
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode enqueue request: %w", err)
	}
	return body, nil
}
