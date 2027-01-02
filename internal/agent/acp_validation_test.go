package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateSessionID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		agentSession   string
		clientSession  string
		requestSession string
		wantErr        string
	}{
		{
			name:           "Valid session ID matching agent session",
			agentSession:   "test-session-123",
			requestSession: "test-session-123",
		},
		{
			name:           "Invalid session ID not matching agent session",
			agentSession:   "test-session-123",
			requestSession: "wrong-session-456",
			wantErr:        "session ID mismatch: expected test-session-123, got wrong-session-456",
		},
		{
			name:           "Empty agent session ID rejects non-empty request session ID",
			requestSession: "any-session-789",
			wantErr:        "session ID mismatch: no active session, got any-session-789",
		},
		{
			name:         "Empty request session ID with non-empty agent session",
			agentSession: "test-session-123",
			wantErr:      "session ID mismatch: expected test-session-123, got ",
		},
		{
			name: "Both session IDs empty",
		},
		{
			name:           "Client session ID matches when overriding agent session",
			agentSession:   "agent-session",
			clientSession:  "client-session",
			requestSession: "client-session",
		},
		{
			name:           "Client session ID rejects agent session when overriding",
			agentSession:   "agent-session",
			clientSession:  "client-session",
			requestSession: "agent-session",
			wantErr:        "session ID mismatch: expected client-session, got agent-session",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &acpClient{
				agent:     &ACPAgent{SessionID: tt.agentSession},
				sessionID: tt.clientSession,
			}
			err := client.validateSessionID(acp.SessionId(tt.requestSession))
			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateAndResolvePathUsesClientRepoRootPrecedence(t *testing.T) {
	t.Parallel()

	clientRoot := t.TempDir()
	agentRoot := t.TempDir()

	clientFile := filepath.Join(clientRoot, "client.txt")
	if err := os.WriteFile(clientFile, []byte("ok"), 0o644); err != nil {
		require.NoError(t, err, "Failed to create client-root file: %v")
	}

	agent := &ACPAgent{
		repoRoot: agentRoot,
	}
	client := &acpClient{
		agent:    agent,
		repoRoot: clientRoot,
	}

	resolvedPath, err := client.validateAndResolvePath("client.txt", false)
	require.NoError(t, err, "Expected client repo root to be used, got error: %v")

	resolvedClientRoot, err := filepath.EvalSymlinks(clientRoot)
	require.NoError(t, err, "Failed to resolve client root: %v")

	resolvedAgentRoot, err := filepath.EvalSymlinks(agentRoot)
	require.NoError(t, err, "Failed to resolve agent root: %v")

	assert.True(t, pathWithinRoot(resolvedPath, resolvedClientRoot), "Expected resolved path %q to be under client repo root %q", resolvedPath, resolvedClientRoot)
	assert.False(t, pathWithinRoot(resolvedPath, resolvedAgentRoot), "Expected resolved path %q to avoid agent repo root %q", resolvedPath, resolvedAgentRoot)
}

func TestValidateConfiguredSessionCapabilities(t *testing.T) {
	t.Parallel()

	t.Run("Configured mode requires mode capability", func(t *testing.T) {
		err := validateConfiguredMode("plan", nil)
		require.Error(t, err, "Expected error when mode is configured but session mode capability is absent")

		assert.Contains(t, err.Error(), "does not support session modes")
	})

	t.Run("Configured model requires model capability", func(t *testing.T) {
		_, err := validateConfiguredModel("model-x", nil)
		require.Error(t, err, "Expected error when model is configured but session model capability is absent")

		assert.Contains(t, err.Error(), "does not support session models")
	})

	t.Run("Mode and model validation succeeds when available", func(t *testing.T) {
		modeState := &acp.SessionModeState{
			AvailableModes: []acp.SessionMode{
				{Id: acp.SessionModeId("plan"), Name: "Plan"},
			},
			CurrentModeId: acp.SessionModeId("plan"),
		}

		require.NoError(t, validateConfiguredMode("plan", modeState), "Expected mode validation success")

		modelConfigID, err := validateConfiguredModel("model-x", []acp.SessionConfigOption{
			modelConfigOption(acp.SessionConfigId("model"), "model-x"),
		})
		require.NoError(t, err, "Expected model validation success")
		assert.Equal(t, acp.SessionConfigId("model"), modelConfigID)
	})

	t.Run("Model validation supports grouped options", func(t *testing.T) {
		modelConfigID, err := validateConfiguredModel("model-y", []acp.SessionConfigOption{
			groupedModelConfigOption(acp.SessionConfigId("model"), "model-x", "model-y"),
		})

		require.NoError(t, err, "Expected grouped model validation success")
		assert.Equal(t, acp.SessionConfigId("model"), modelConfigID)
	})

	t.Run("Configured model must be in the advertised options", func(t *testing.T) {
		_, err := validateConfiguredModel("model-z", []acp.SessionConfigOption{
			modelConfigOption(acp.SessionConfigId("model"), "model-x"),
		})

		require.Error(t, err, "Expected unavailable model validation error")
		assert.EqualError(t, err, "model model-z is not available")
	})

	t.Run("Model validation errors redact embedded proxy credentials", func(t *testing.T) {
		secretModel := "sonnet@https://user:acp-err-secret@proxy.example.com/v1"

		_, err := validateConfiguredModel(secretModel, nil)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "acp-err-secret")
		assert.Contains(t, err.Error(), "sonnet@https://REDACTED@proxy.example.com/v1")

		_, err = validateConfiguredModel(secretModel, []acp.SessionConfigOption{
			modelConfigOption(acp.SessionConfigId("model"), "model-x"),
		})
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "acp-err-secret")
		assert.Contains(t, err.Error(), "sonnet@https://REDACTED@proxy.example.com/v1")
	})

	t.Run("Explicit non-model category is not treated as model by ID fallback", func(t *testing.T) {
		modeCategory := acp.SessionConfigOptionCategoryMode
		options := acp.SessionConfigSelectOptionsUngrouped{{
			Name:  "Model X",
			Value: acp.SessionConfigValueId("model-x"),
		}}

		_, err := validateConfiguredModel("model-x", []acp.SessionConfigOption{{
			Select: &acp.SessionConfigOptionSelect{
				Category: &modeCategory,
				Id:       acp.SessionConfigId("model"),
				Name:     "Mode",
				Options:  acp.SessionConfigSelectOptions{Ungrouped: &options},
				Type:     "select",
			},
		}})

		require.Error(t, err, "Expected explicitly non-model option to be ignored")
		assert.Contains(t, err.Error(), "does not support session models")
	})
}

func modelConfigOption(configID acp.SessionConfigId, values ...string) acp.SessionConfigOption {
	category := acp.SessionConfigOptionCategoryModel
	options := make(acp.SessionConfigSelectOptionsUngrouped, 0, len(values))
	for _, value := range values {
		options = append(options, acp.SessionConfigSelectOption{
			Name:  value,
			Value: acp.SessionConfigValueId(value),
		})
	}
	return acp.SessionConfigOption{
		Select: &acp.SessionConfigOptionSelect{
			Category: &category,
			Id:       configID,
			Name:     "Model",
			Options:  acp.SessionConfigSelectOptions{Ungrouped: &options},
			Type:     "select",
		},
	}
}

func groupedModelConfigOption(configID acp.SessionConfigId, values ...string) acp.SessionConfigOption {
	category := acp.SessionConfigOptionCategoryModel
	options := make([]acp.SessionConfigSelectOption, 0, len(values))
	for _, value := range values {
		options = append(options, acp.SessionConfigSelectOption{
			Name:  value,
			Value: acp.SessionConfigValueId(value),
		})
	}
	groups := acp.SessionConfigSelectOptionsGrouped{{
		Group:   acp.SessionConfigGroupId("default"),
		Name:    "Default",
		Options: options,
	}}
	return acp.SessionConfigOption{
		Select: &acp.SessionConfigOptionSelect{
			Category: &category,
			Id:       configID,
			Name:     "Model",
			Options:  acp.SessionConfigSelectOptions{Grouped: &groups},
			Type:     "select",
		},
	}
}

func TestSessionUpdateValidatesSessionID(t *testing.T) {
	t.Parallel()

	client := &acpClient{
		agent: &ACPAgent{
			SessionID: "expected-session",
		},
		result: &bytes.Buffer{},
	}

	messageChunk := &acp.SessionUpdateAgentMessageChunk{
		Content:       acp.TextBlock("hello"),
		SessionUpdate: "agent_message_chunk",
	}

	err := client.SessionUpdate(t.Context(), acp.SessionNotification{
		SessionId: acp.SessionId("wrong-session"),
		Update: acp.SessionUpdate{
			AgentMessageChunk: messageChunk,
		},
	})
	require.NoError(t, err, "SessionUpdate should not return error for mismatched session ID")

	if client.result.String() != "" {
		assert.Empty(t, client.result.String(), "Expected no output to be appended on session mismatch, got: %q", client.result.String())
	}

	if err := client.SessionUpdate(t.Context(), acp.SessionNotification{
		SessionId: acp.SessionId("expected-session"),
		Update: acp.SessionUpdate{
			AgentMessageChunk: messageChunk,
		},
	}); err != nil {
		require.NoError(t, err, "Expected valid SessionUpdate to succeed, got: %v")
	}
	assert.Equal(t, "hello", client.result.String(), "Expected session output to be appended, got: %q", client.result.String())
}

// TestSessionUpdateRejectsBeforeSessionEstablished verifies that an early
// SessionUpdate notification cannot bind c.sessionID before NewSession has
// completed. A spoofed or stale notification arriving before the session is
// established must be rejected, not used to bootstrap the client's session ID.
func TestSessionUpdateRejectsBeforeSessionEstablished(t *testing.T) {
	t.Parallel()

	client := &acpClient{
		agent:  &ACPAgent{},
		result: &bytes.Buffer{},
	}

	messageChunk := &acp.SessionUpdateAgentMessageChunk{
		Content:       acp.TextBlock("attacker-content"),
		SessionUpdate: "agent_message_chunk",
	}

	err := client.SessionUpdate(t.Context(), acp.SessionNotification{
		SessionId: acp.SessionId("attacker-session"),
		Update: acp.SessionUpdate{
			AgentMessageChunk: messageChunk,
		},
	})
	require.NoError(t, err, "SessionUpdate should not return an error when rejecting a notification")

	assert.Empty(t, client.sessionID, "SessionUpdate must not bootstrap c.sessionID from an incoming notification")
	assert.Empty(t, client.result.String(), "Rejected SessionUpdate must not append output")

	// After NewSession would set the session ID, subsequent updates with the
	// real session ID are accepted, while the earlier "attacker-session" ID
	// remains rejected.
	client.sessionID = "real-session"

	err = client.SessionUpdate(t.Context(), acp.SessionNotification{
		SessionId: acp.SessionId("attacker-session"),
		Update: acp.SessionUpdate{
			AgentMessageChunk: messageChunk,
		},
	})
	require.NoError(t, err)
	assert.Empty(t, client.result.String(), "Stale notification for non-matching session must remain rejected")

	err = client.SessionUpdate(t.Context(), acp.SessionNotification{
		SessionId: acp.SessionId("real-session"),
		Update: acp.SessionUpdate{
			AgentMessageChunk: &acp.SessionUpdateAgentMessageChunk{
				Content:       acp.TextBlock("real-content"),
				SessionUpdate: "agent_message_chunk",
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "real-content", client.result.String(), "Valid SessionUpdate after NewSession must be accepted")
}

func TestSessionUpdateStreamsToolCallsToLiveLog(t *testing.T) {
	t.Parallel()

	var liveLog bytes.Buffer
	client := &acpClient{
		agent:     &ACPAgent{SessionID: "sess-1"},
		sessionID: "sess-1",
		output:    &liveLog,
		result:    &bytes.Buffer{},
	}

	err := client.SessionUpdate(t.Context(), acp.SessionNotification{
		SessionId: "sess-1",
		Update: acp.StartReadToolCall(
			acp.ToolCallId("call-1"),
			"Read main.go",
			"internal/example/main.go",
		),
	})
	require.NoError(t, err)

	got := liveLog.String()
	assert.Contains(t, got, "Read main.go")
	assert.Contains(t, got, "internal/example/main.go")
	assert.True(t, strings.HasSuffix(got, "\n"), "live log tool lines must end with a newline so a running job can tail them")
	assert.Empty(t, client.result.String(), "tool calls belong in the live log, not the final review")

	err = client.SessionUpdate(t.Context(), acp.SessionNotification{
		SessionId: "sess-1",
		Update: acp.SessionUpdate{
			AgentMessageChunk: &acp.SessionUpdateAgentMessageChunk{
				Content:       acp.TextBlock("findings"),
				SessionUpdate: "agent_message_chunk",
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "findings", client.result.String())
}

func TestSessionUpdateSeparatesToolLineFromPriorText(t *testing.T) {
	t.Parallel()

	var liveLog bytes.Buffer
	client := &acpClient{
		agent:     &ACPAgent{SessionID: "sess-1"},
		sessionID: "sess-1",
		output:    &liveLog,
		result:    &bytes.Buffer{},
	}

	err := client.SessionUpdate(t.Context(), acp.SessionNotification{
		SessionId: "sess-1",
		Update: acp.SessionUpdate{
			AgentMessageChunk: &acp.SessionUpdateAgentMessageChunk{
				Content:       acp.TextBlock("commentary"),
				SessionUpdate: "agent_message_chunk",
			},
		},
	})
	require.NoError(t, err)

	err = client.SessionUpdate(t.Context(), acp.SessionNotification{
		SessionId: "sess-1",
		Update: acp.StartReadToolCall(
			acp.ToolCallId("call-1"),
			"Read main.go",
			"internal/example/main.go",
		),
	})
	require.NoError(t, err)

	got := liveLog.String()
	assert.Contains(t, got, "commentary\n")
	assert.Contains(t, got, "[tool] Read main.go")
	assert.NotContains(t, got, "commentary[tool]")
	assert.Equal(t, "commentary", client.result.String())
}

func TestSessionUpdateSeparatesResultMessages(t *testing.T) {
	t.Parallel()

	message := func(id, text string) acp.SessionUpdate {
		chunk := &acp.SessionUpdateAgentMessageChunk{
			Content:       acp.TextBlock(text),
			SessionUpdate: "agent_message_chunk",
		}
		if id != "" {
			chunk.MessageId = &id
		}
		return acp.SessionUpdate{AgentMessageChunk: chunk}
	}
	toolCall := acp.StartReadToolCall(acp.ToolCallId("call-1"), "Read main.go", "internal/example/main.go")
	firstID := "6f1c2a9e-3b7d-4c1a-9e2f-8a5b4c3d2e1f"
	secondID := "0b8e4d2c-5a9f-4e3b-8c1d-7f6a5b4c3d2e"

	tests := []struct {
		name    string
		updates []acp.SessionUpdate
		want    string
	}{
		{
			name: "tool call without message IDs",
			updates: []acp.SessionUpdate{
				message("", "I'll check the commit against its callers and tests in the repository."),
				toolCall,
				message("", `{"summary":`),
				message("", `"ok"}`),
			},
			want: "I'll check the commit against its callers and tests in the repository.\n{\"summary\":\"ok\"}",
		},
		{
			name: "tool call within one message",
			updates: []acp.SessionUpdate{
				message(firstID, `{"summary":"all `),
				toolCall,
				message(firstID, `good"}`),
			},
			want: `{"summary":"all good"}`,
		},
		{
			name: "new message ID",
			updates: []acp.SessionUpdate{
				message(firstID, "I'll check the tests."),
				message(secondID, `{"summary":"ok"}`),
			},
			want: "I'll check the tests.\n{\"summary\":\"ok\"}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := &acpClient{
				agent:     &ACPAgent{SessionID: "sess-1"},
				sessionID: "sess-1",
				result:    &bytes.Buffer{},
			}
			for _, update := range tt.updates {
				require.NoError(t, client.SessionUpdate(t.Context(), acp.SessionNotification{SessionId: "sess-1", Update: update}))
			}

			assert.Equal(t, tt.want, client.resultString())
		})
	}
}
