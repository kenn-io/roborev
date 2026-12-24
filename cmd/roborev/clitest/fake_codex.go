package clitest

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BurntSushi/toml"
)

func fakeCodexAppServer() int {
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	path := filepath.Join(os.Getenv("CODEX_HOME"), "hooks.json")
	trustPath := filepath.Join(os.Getenv("CODEX_HOME"), "test-trusted.json")
	for scanner.Scan() {
		var request struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Edits []struct {
					KeyPath string `json:"keyPath"`
					Value   string `json:"value"`
				} `json:"edits"`
			} `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			return 1
		}
		var result any
		switch request.Method {
		case "initialized":
			continue
		case "initialize":
			result = map[string]any{}
		case "config/read":
			result = map[string]any{"config": map[string]any{"features": map[string]bool{"hooks": true}}}
		case "hooks/list":
			phase := os.Getenv("ROBOREV_TEST_HOOK_LIST_FAIL")
			_, hookErr := os.Stat(path)
			fail := phase == "before" && errors.Is(hookErr, os.ErrNotExist) || phase == "after" && hookErr == nil
			marker := filepath.Join(os.Getenv("CODEX_HOME"), "test-list-failed")
			if _, err := os.Stat(marker); fail && errors.Is(err, os.ErrNotExist) {
				if os.WriteFile(marker, nil, 0o600) != nil {
					return 4
				}
				if encoder.Encode(map[string]any{"id": request.ID, "error": map[string]any{"code": -32000, "message": "list failed"}}) != nil {
					return 3
				}
				continue
			}
			var hooks []map[string]any
			var config struct {
				Hooks map[string][]struct {
					Hooks []struct {
						Command        string `json:"command"`
						CommandWindows string `json:"commandWindows"`
					} `json:"hooks"`
				} `json:"hooks"`
			}
			data, _ := os.ReadFile(path)
			_ = json.Unmarshal(data, &config)
			trusted := map[string]string{}
			data, _ = os.ReadFile(trustPath)
			_ = json.Unmarshal(data, &trusted)
			for event, groups := range config.Hooks {
				for i, group := range groups {
					for j, hook := range group.Hooks {
						command := hook.Command
						if runtime.GOOS == "windows" && hook.CommandWindows != "" {
							command = hook.CommandWindows
						}
						hash := fmt.Sprintf("%x", sha256.Sum256([]byte(event+command)))
						state := os.Getenv("ROBOREV_TEST_HOOK_TRUST")
						if state == "" {
							state = "untrusted"
						}
						key := fmt.Sprintf("%s:%s:%d:%d", path, strings.ToLower(event), i, j)
						keyPath := toml.Key{"hooks", "state", key, "trusted_hash"}.String()
						if trusted[keyPath] == hash {
							state = "trusted"
						}
						hooks = append(hooks, map[string]any{"key": key, "eventName": event, "command": command, "currentHash": hash, "source": "user", "sourcePath": path, "enabled": true, "trustStatus": state})
					}
				}
			}
			result = map[string]any{"data": []any{map[string]any{"hooks": hooks}}}
		case "config/batchWrite":
			trusted := map[string]string{}
			data, _ := os.ReadFile(trustPath)
			_ = json.Unmarshal(data, &trusted)
			for _, edit := range request.Params.Edits {
				trusted[edit.KeyPath] = edit.Value
			}
			data, _ = json.Marshal(trusted)
			if os.WriteFile(trustPath, data, 0o600) != nil {
				return 4
			}
			result = map[string]any{}
		case "thread/start":
			result = map[string]any{"thread": map[string]any{"id": "thread-1"}}
		case "mcpServerStatus/list":
			if path := os.Getenv("ROBOREV_TEST_MCP_MARKER"); path != "" {
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					return 4
				}
			}
			result = map[string]any{"data": []any{map[string]any{"name": "roborev", "tools": map[string]any{"read_review": map[string]any{}}}}}
		default:
			return 2
		}
		if encoder.Encode(map[string]any{"id": request.ID, "result": result}) != nil {
			return 3
		}
	}
	return 0
}
