package agent

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"uuid"

	"go.kenn.io/roborev/internal/config"
)

// CodexSessionModel reads only the model from the matching local session.
func CodexSessionModel(sessionID string) string {
	id, err := uuid.Parse(sessionID) //nolint:forbidigo // Codex session ID text boundary.
	if err != nil || id.String() != sessionID {
		return ""
	}
	home, err := config.CodexHomeDir()
	if err != nil {
		return ""
	}
	paths, err := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "rollout-*-"+sessionID+".jsonl"))
	if err != nil || len(paths) != 1 {
		return ""
	}
	file, err := os.Open(paths[0])
	if err != nil {
		return ""
	}
	defer file.Close()
	return readCodexSessionModel(file, sessionID)
}

func readCodexSessionModel(file *os.File, sessionID string) string {
	scanner := bufio.NewScanner(file)
	// shortcut: records over 16 MiB cannot be read, use streaming JSON when needed.
	scanner.Buffer(make([]byte, 4096), 16<<20)
	matched := false
	model := ""
	for scanner.Scan() {
		var record struct {
			Type    string `json:"type"`
			Payload struct {
				ID    string `json:"id"`
				Model string `json:"model"`
			} `json:"payload"`
		}
		if json.Unmarshal(scanner.Bytes(), &record) != nil {
			continue
		}
		if record.Type == "session_meta" {
			matched = record.Payload.ID == sessionID
		} else if matched && record.Type == "turn_context" && strings.TrimSpace(record.Payload.Model) != "" {
			model = strings.TrimSpace(record.Payload.Model)
		}
	}
	if scanner.Err() != nil || !matched {
		return ""
	}
	return model
}
