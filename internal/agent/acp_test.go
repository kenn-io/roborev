package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestACPAgent(t *testing.T) {
	acpAgent := NewACPAgent("test-acp-agent")

	assert.Equal(t, "acp", acpAgent.Name())

	assert.Equal(t, "test-acp-agent", acpAgent.CommandName())

	thoroughAgent := acpAgent.WithReasoning(ReasoningThorough)
	assert.Equal(t, ReasoningThorough, thoroughAgent.(*ACPAgent).Reasoning)

	agenticAgent := acpAgent.WithAgentic(true)
	assert.True(t, agenticAgent.(*ACPAgent).Agentic)

	modelAgent := acpAgent.WithModel("gpt-4")
	assert.Equal(t, "gpt-4", modelAgent.(*ACPAgent).Model)

	assert.True(t, acpAgent.WithAgentic(true).WithModel("gpt-4").(*ACPAgent).Agentic)

	defaultAgent := NewACPAgent("")
	assert.Equal(t, "acp-agent", defaultAgent.Command)
	assert.Equal(t, "plan", defaultAgent.Mode)
	assert.Equal(t, 10*time.Minute, defaultAgent.Timeout)

	configuredAgent := NewACPAgentFromConfig("custom-acp", &config.ACPAgentConfig{
		Command:         "custom-command",
		ReadOnlyMode:    "plan",
		AutoApproveMode: "auto-approve",
		Mode:            "plan",
	})
	assert.Equal(t, "custom-acp", configuredAgent.Name())
}

func TestACPAgentCommandLine(t *testing.T) {
	agent := NewACPAgent("acp-agent")

	cmdLine := agent.CommandLine()
	assert.Contains(t, cmdLine, "acp-agent")

	withModel := agent.WithModel("claude-3-opus")
	assert.Equal(t, withModel.CommandLine(), agent.CommandLine())

	agentic := agent.WithAgentic(true)
	assert.Equal(t, agent.CommandLine(), agentic.CommandLine())
}

func TestCommandLineForPlanningShowsACPReadOnlyMode(t *testing.T) {
	acpAgent := NewACPAgent("acp-agent")
	acpAgent.Args = []string{"--quiet"}
	acpAgent.Mode = "auto-approve"
	acpAgent.ReadOnlyMode = "plan"
	acpAgent.AutoApproveMode = "auto-approve"
	acpAgent.Agentic = true

	commandLine := CommandLineForPlanning(acpAgent)
	assert.Contains(t, commandLine, "ACP mode: plan")
	assert.NotContains(t, commandLine, "auto-approve")
	assert.Contains(t, commandLine, "acp-agent --quiet")
}

func TestApplyACPAgentConfigOverrideModeResolution(t *testing.T) {
	tests := []struct {
		name               string
		override           *config.ACPAgentConfig
		wantReadOnly       string
		wantMode           string
		wantDisableModeNeg bool
	}{
		{
			name: "read_only_mode only",
			override: &config.ACPAgentConfig{
				ReadOnlyMode: "safe-plan",
			},
			wantReadOnly:       "safe-plan",
			wantMode:           "safe-plan",
			wantDisableModeNeg: false,
		},
		{
			name: "mode only",
			override: &config.ACPAgentConfig{
				Mode: "custom-mode",
			},
			wantReadOnly:       defaultACPReadOnlyMode,
			wantMode:           "custom-mode",
			wantDisableModeNeg: false,
		},
		{
			name: "both mode and read_only_mode",
			override: &config.ACPAgentConfig{
				ReadOnlyMode: "safe-plan",
				Mode:         "agentic-mode",
			},
			wantReadOnly:       "safe-plan",
			wantMode:           "agentic-mode",
			wantDisableModeNeg: false,
		},
		{
			name: "disable mode negotiation",
			override: &config.ACPAgentConfig{
				DisableModeNegotiation: true,
			},
			wantReadOnly:       defaultACPReadOnlyMode,
			wantMode:           "",
			wantDisableModeNeg: true,
		},
		{
			name: "neither mode nor read_only_mode",
			override: &config.ACPAgentConfig{
				Model: "devstral-2",
			},
			wantReadOnly:       defaultACPReadOnlyMode,
			wantMode:           defaultACPReadOnlyMode,
			wantDisableModeNeg: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultACPAgentConfig()
			applyACPAgentConfigOverride(cfg, tc.override)

			require.Equal(t, tc.wantReadOnly, cfg.ReadOnlyMode, "ReadOnlyMode = %q, want %q", cfg.ReadOnlyMode, tc.wantReadOnly)
			require.Equal(t, tc.wantMode, cfg.Mode, "Mode = %q, want %q", cfg.Mode, tc.wantMode)
			require.Equal(t, tc.wantDisableModeNeg, cfg.DisableModeNegotiation, "DisableModeNegotiation = %v, want %v", cfg.DisableModeNegotiation, tc.wantDisableModeNeg)
		})
	}
}

func TestNewACPAgentFromConfigDisableModeNegotiation(t *testing.T) {
	t.Parallel()

	agent := NewACPAgentFromConfig("custom-acp", &config.ACPAgentConfig{
		Command:                "go",
		Mode:                   "plan",
		ReadOnlyMode:           "plan",
		AutoApproveMode:        "auto-approve",
		DisableModeNegotiation: true,
	})
	require.Empty(t, agent.Mode, "expected mode negotiation disabled (empty mode), got %q", agent.Mode)

	agentic := agent.WithAgentic(true).(*ACPAgent)
	require.Empty(t, agentic.Mode, "expected WithAgentic(true) to preserve disabled mode negotiation, got %q", agentic.Mode)
	require.True(t, agentic.mutatingOperationsAllowed(), "expected mutating operations allowed in agentic mode when negotiation is disabled")

	nonAgentic := agent.WithAgentic(false).(*ACPAgent)
	require.Empty(t, nonAgentic.Mode, "expected WithAgentic(false) to preserve disabled mode negotiation, got %q", nonAgentic.Mode)
	require.False(t, nonAgentic.mutatingOperationsAllowed(), "expected mutating operations denied in non-agentic mode when negotiation is disabled")
}

func TestACPAgentWithPlanningMode(t *testing.T) {
	tests := []struct {
		name     string
		mode     string
		wantMode string
	}{
		{
			name:     "preserves disabled mode negotiation",
			mode:     "",
			wantMode: "",
		},
		{
			name:     "selects read-only mode when negotiation is enabled",
			mode:     "auto-approve",
			wantMode: "plan",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			agent := &ACPAgent{
				Mode:            tc.mode,
				ReadOnlyMode:    "plan",
				AutoApproveMode: "auto-approve",
				Agentic:         true,
			}
			planned := agent.withPlanningMode()

			assert := assert.New(t)
			assert.Equal(tc.wantMode, planned.Mode)
			assert.False(planned.Agentic)
			assert.Equal(tc.mode, agent.Mode)
			assert.True(agent.Agentic)
		})
	}
}

func TestGetAvailableWithConfigResolvesCanonicalACPIdentity(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{ACP: config.ACPAgentConfigs{
		"custom-acp": {
			Command: "go",
		},
	}}

	resolved, err := GetAvailableWithConfig("", "acp.custom-acp", cfg)
	require.NoError(t, err, "GetAvailableWithConfig failed: %v")

	acpAgent, ok := resolved.(*ACPAgent)
	require.True(t, ok, "Expected ACP agent, got %T", resolved)
	require.Equal(t, "acp.custom-acp", acpAgent.Name())
	require.Equal(t, "go", acpAgent.Command, "Expected ACP command from config, got %q", acpAgent.Command)
}

func TestGetAvailableWithConfigEmptyRepoPathDoesNotReadCWD(t *testing.T) {
	cwd := t.TempDir()
	err := os.WriteFile(
		filepath.Join(cwd, ".roborev.toml"),
		[]byte("[acp.cwd-acp]\ncommand = \"cwd-acp\"\n"),
		0o644,
	)
	require.NoError(t, err)
	t.Chdir(cwd)

	fakeBin := t.TempDir()
	globalACPName := "global-acp"
	if runtime.GOOS == "windows" {
		globalACPName += ".exe"
	}
	globalACP := filepath.Join(fakeBin, globalACPName)
	require.NoError(t, os.WriteFile(globalACP, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", fakeBin)

	cfg := &config.Config{ACP: config.ACPAgentConfigs{
		"global-acp": {
			Command: "global-acp",
		},
	}}

	resolved, err := GetAvailableWithConfig("", "acp.global-acp", cfg)
	require.NoError(t, err)

	acpAgent, ok := resolved.(*ACPAgent)
	require.True(t, ok, "Expected ACP agent, got %T", resolved)
	require.Equal(t, "acp.global-acp", acpAgent.Name())
	require.Equal(t, "global-acp", acpAgent.Command)
}

func TestGetAvailableWithConfigKeepsNamedACPSeparateFromBuiltInAlias(t *testing.T) {
	fakeBin := t.TempDir()
	binName := defaultACPCommand
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	acpPath := filepath.Join(fakeBin, binName)
	require.NoError(t, os.WriteFile(acpPath, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", fakeBin)

	cfg := &config.Config{ACP: config.ACPAgentConfigs{
		"claude": {
			Command: defaultACPCommand,
		},
	}}

	resolved, err := GetAvailableWithConfig("", "acp.claude", cfg)
	require.NoError(t, err)
	acpAgent, ok := resolved.(*ACPAgent)
	require.True(t, ok)
	assert.Equal(t, "acp.claude", acpAgent.Name())
	assert.Equal(t, defaultACPCommand, acpAgent.CommandName())
}

func TestGetAvailableWithConfigResolvedACPBranchFallsBackWhenConfiguredCommandMissing(t *testing.T) {
	originalRegistry := registry
	registry = map[string]Agent{
		defaultACPName: NewACPAgent(""),
	}
	t.Cleanup(func() { registry = originalRegistry })

	fakeBin := t.TempDir()
	binName := defaultACPCommand
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	acpPath := filepath.Join(fakeBin, binName)
	if err := os.WriteFile(acpPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		require.NoError(t, err, "failed to create fake acp-agent binary: %v")
	}
	t.Setenv("PATH", fakeBin)

	cfg := &config.Config{ACP: config.ACPAgentConfigs{
		"custom-acp": {
			Command: "missing-acp-command",
		},
	}}

	resolved, err := GetAvailableWithConfig("", "acp.custom-acp", cfg)
	require.NoError(t, err, "GetAvailableWithConfig failed: %v")

	commandAgent, ok := resolved.(CommandAgent)
	require.True(t, ok, "Expected resolved agent to implement CommandAgent, got %T", resolved)
	require.Equal(t, defaultACPCommand, commandAgent.CommandName(), "Expected fallback to canonical command %q, got %q", defaultACPCommand, commandAgent.CommandName())
}

func terminalCount(client *acpClient) int {
	client.terminalsMutex.Lock()
	defer client.terminalsMutex.Unlock()
	return len(client.terminals)
}

func terminalExists(client *acpClient, terminalID string) bool {
	_, exists := client.getTerminal(terminalID)
	return exists
}

func TestACPAgentTerminalFunctionality(t *testing.T) {
	agent := &ACPAgent{
		SessionID:       "test-session",
		ReadOnlyMode:    "read-only",
		AutoApproveMode: "auto-approve",
		Mode:            "auto-approve",
	}
	client := &acpClient{
		agent:          agent,
		terminals:      make(map[string]*acpTerminal),
		nextTerminalID: 1,
	}

	t.Run("Terminal creation and storage", func(t *testing.T) {
		cmd, args := acpTestEchoCommand("test")
		resp, err := client.CreateTerminal(t.Context(), acp.CreateTerminalRequest{
			SessionId: "test-session",
			Command:   cmd,
			Args:      args,
		})
		require.NoError(t, err, "Failed to create terminal: %v")

		assert.Equal(t, "term-1", resp.TerminalId)

		assert.Equal(t, 1, terminalCount(client))

		_, err = client.ReleaseTerminal(t.Context(), acp.ReleaseTerminalRequest{
			SessionId:  "test-session",
			TerminalId: resp.TerminalId,
		})
		require.NoError(t, err)
	})

	t.Run("Output truncation", func(t *testing.T) {
		cmd, args := acpTestEchoCommand("test output")
		resp, err := client.CreateTerminal(t.Context(), acp.CreateTerminalRequest{
			SessionId:       "test-session",
			Command:         cmd,
			Args:            args,
			OutputByteLimit: new(5),
		})
		require.NoError(t, err, "Failed to create terminal: %v")

		waitCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if _, err := client.WaitForTerminalExit(waitCtx, acp.WaitForTerminalExitRequest{
			SessionId:  "test-session",
			TerminalId: resp.TerminalId,
		}); err != nil {
			require.NoError(t, err, "WaitForTerminalExit failed: %v")
		}

		outputResp, err := client.TerminalOutput(t.Context(), acp.TerminalOutputRequest{
			SessionId:  "test-session",
			TerminalId: resp.TerminalId,
		})
		require.NoError(t, err)
		assert.LessOrEqual(t, len(outputResp.Output), 5)
		assert.True(t, outputResp.Truncated, "Expected output to be marked truncated when output exceeds byte limit")

		_, err = client.ReleaseTerminal(t.Context(), acp.ReleaseTerminalRequest{
			SessionId:  "test-session",
			TerminalId: resp.TerminalId,
		})
		require.NoError(t, err)
	})

	t.Run("Terminal release with context cancellation", func(t *testing.T) {
		cmd, args := acpTestEchoCommand("test")
		resp, err := client.CreateTerminal(t.Context(), acp.CreateTerminalRequest{
			SessionId: "test-session",
			Command:   cmd,
			Args:      args,
		})
		require.NoError(t, err, "Failed to create terminal: %v")

		_, err = client.ReleaseTerminal(t.Context(), acp.ReleaseTerminalRequest{
			SessionId:  "test-session",
			TerminalId: resp.TerminalId,
		})
		require.NoError(t, err)

		assert.Equal(t, 0, terminalCount(client))
	})

	t.Run("Session ID validation", func(t *testing.T) {
		cmd, args := acpTestEchoCommand("test")
		resp, err := client.CreateTerminal(t.Context(), acp.CreateTerminalRequest{
			SessionId: "test-session",
			Command:   cmd,
			Args:      args,
		})
		require.NoError(t, err, "Failed to create terminal: %v")

		_, err = client.TerminalOutput(t.Context(), acp.TerminalOutputRequest{
			SessionId:  "wrong-session",
			TerminalId: resp.TerminalId,
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "session ID mismatch", "unexpected error")

		_, err = client.ReleaseTerminal(t.Context(), acp.ReleaseTerminalRequest{
			SessionId:  "test-session",
			TerminalId: resp.TerminalId,
		})
		require.NoError(t, err)
	})

	t.Run("Terminal lifecycle - persists after command completion", func(t *testing.T) {
		cmd, args := acpTestEchoCommand("test")
		resp, err := client.CreateTerminal(t.Context(), acp.CreateTerminalRequest{
			SessionId: "test-session",
			Command:   cmd,
			Args:      args,
		})
		require.NoError(t, err, "Failed to create terminal: %v")

		assert.Equal(t, 1, terminalCount(client))

		waitCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		waitResp, err := client.WaitForTerminalExit(waitCtx, acp.WaitForTerminalExitRequest{
			SessionId:  "test-session",
			TerminalId: resp.TerminalId,
		})
		require.NoError(t, err, "WaitForTerminalExit failed: %v")

		require.Equal(t, new(0), waitResp.ExitCode, "Expected exit code 0, got %+v", waitResp)

		require.True(t, terminalExists(client, resp.TerminalId), "Expected terminal %s to persist after completion", resp.TerminalId)

		outputResp, err := client.TerminalOutput(t.Context(), acp.TerminalOutputRequest{
			SessionId:  "test-session",
			TerminalId: resp.TerminalId,
		})
		require.NoError(t, err, "TerminalOutput failed: %v")

		require.Equal(t, new(0), outputResp.ExitStatus.ExitCode, "Expected terminal output to include exit status 0, got %+v", outputResp.ExitStatus)

		_, err = client.ReleaseTerminal(t.Context(), acp.ReleaseTerminalRequest{
			SessionId:  "test-session",
			TerminalId: resp.TerminalId,
		})
		require.NoError(t, err)
	})

	t.Run("CreateTerminal defaults cwd to repo root when omitted", func(t *testing.T) {
		tempDir := t.TempDir()
		client.agent.repoRoot = tempDir
		client.repoRoot = tempDir

		cmd, args := acpTestEchoCommand("cwd")
		resp, err := client.CreateTerminal(t.Context(), acp.CreateTerminalRequest{
			SessionId: "test-session",
			Command:   cmd,
			Args:      args,
		})
		require.NoError(t, err, "Failed to create terminal: %v")

		term, exists := client.getTerminal(resp.TerminalId)
		require.True(t, exists, "terminal %s not found", resp.TerminalId)
		resolvedTempDir, err := filepath.EvalSymlinks(tempDir)
		require.NoError(t, err, "Failed to resolve temp dir: %v")

		require.True(t, pathWithinRoot(term.cmd.Dir, resolvedTempDir), "Expected terminal cwd %q to be within %q", term.cmd.Dir, resolvedTempDir)

		_, err = client.ReleaseTerminal(t.Context(), acp.ReleaseTerminalRequest{
			SessionId:  "test-session",
			TerminalId: resp.TerminalId,
		})
		require.NoError(t, err)
	})

	t.Run("CreateTerminal resolves relative cwd against repo root", func(t *testing.T) {
		tempDir := t.TempDir()
		subdir := filepath.Join(tempDir, "sub")
		if err := os.MkdirAll(subdir, 0o755); err != nil {
			require.NoError(t, err, "Failed to create subdir: %v")
		}
		client.agent.repoRoot = tempDir
		client.repoRoot = tempDir

		relative := "sub"
		cmd, args := acpTestEchoCommand("cwd")
		resp, err := client.CreateTerminal(t.Context(), acp.CreateTerminalRequest{
			SessionId: "test-session",
			Command:   cmd,
			Args:      args,
			Cwd:       &relative,
		})
		require.NoError(t, err, "Failed to create terminal: %v")

		term, exists := client.getTerminal(resp.TerminalId)
		require.True(t, exists, "terminal %s not found", resp.TerminalId)
		resolvedSubdir, err := filepath.EvalSymlinks(subdir)
		require.NoError(t, err, "Failed to resolve subdir: %v")

		require.Equal(t, resolvedSubdir, term.cmd.Dir, "Expected terminal cwd %q, got %q", resolvedSubdir, term.cmd.Dir)

		_, err = client.ReleaseTerminal(t.Context(), acp.ReleaseTerminalRequest{
			SessionId:  "test-session",
			TerminalId: resp.TerminalId,
		})
		require.NoError(t, err)
	})

	t.Run("CreateTerminal rejects cwd traversal outside repo root", func(t *testing.T) {
		tempDir := t.TempDir()
		client.agent.repoRoot = tempDir
		client.repoRoot = tempDir

		outsideDir := filepath.Join(filepath.Dir(tempDir), "outside")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			require.NoError(t, err, "Failed to create outside dir: %v")
		}

		relative := "../outside"
		cmd, args := acpTestEchoCommand("cwd")
		_, err := client.CreateTerminal(t.Context(), acp.CreateTerminalRequest{
			SessionId: "test-session",
			Command:   cmd,
			Args:      args,
			Cwd:       &relative,
		})
		require.Error(t, err, "Expected error for cwd traversal outside repo root")

		if !strings.Contains(err.Error(), "outside repository root") {
			require.NoError(t, err, "Expected outside repository root error, got: %v")
		}
	})

	t.Run("CreateTerminal lifetime outlives request context", func(t *testing.T) {
		cmd, args, ok := acpTestSleepCommand(1)
		if !ok {
			t.Skip("sleep command not available")
		}
		client.agent.repoRoot = ""
		client.repoRoot = ""

		reqCtx, reqCancel := context.WithCancel(t.Context())
		resp, err := client.CreateTerminal(reqCtx, acp.CreateTerminalRequest{
			SessionId: "test-session",
			Command:   cmd,
			Args:      args,
		})
		require.NoError(t, err, "Failed to create terminal: %v")

		reqCancel()

		term, exists := client.getTerminal(resp.TerminalId)
		require.True(t, exists, "terminal %s not found", resp.TerminalId)
		select {
		case <-term.done:
			require.Condition(t, func() bool { return false }, "terminal process stopped by request context cancellation")
		case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: shows the terminal process keeps running; the sleep command outlives this wait

		}

		_, err = client.ReleaseTerminal(t.Context(), acp.ReleaseTerminalRequest{
			SessionId:  "test-session",
			TerminalId: resp.TerminalId,
		})
		require.NoError(t, err)
	})

	t.Run("WaitForTerminalExit does not block other terminal operations", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			blockedDone := make(chan struct{})
			var closeBlocked sync.Once
			t.Cleanup(func() { closeBlocked.Do(func() { close(blockedDone) }) })
			blockedTerminal := &acpTerminal{
				id:   "blocked",
				done: blockedDone,
			}
			client.addTerminal(blockedTerminal)

			waitDone := make(chan struct{})
			waitErr := make(chan error, 1)
			waitResp := make(chan acp.WaitForTerminalExitResponse, 1)
			go func() {
				resp, err := client.WaitForTerminalExit(t.Context(), acp.WaitForTerminalExitRequest{
					SessionId:  "test-session",
					TerminalId: "blocked",
				})
				if err != nil {
					waitErr <- err
					close(waitDone)
					return
				}
				waitResp <- resp
				close(waitDone)
			}()

			synctest.Wait()
			require.True(t, client.terminalsMutex.TryLock(), "WaitForTerminalExit holds terminalsMutex")
			client.terminalsMutex.Unlock()

			client.addTerminal(&acpTerminal{
				id:   "secondary",
				done: make(chan struct{}),
			})

			blockedTerminal.setExitStatus(&acp.TerminalExitStatus{ExitCode: new(0)})
			closeBlocked.Do(func() { close(blockedDone) })
			synctest.Wait()
			<-waitDone

			select {
			case err := <-waitErr:
				require.NoError(t, err, "WaitForTerminalExit returned error: %v", err)
			default:
			}

			require.Len(t, waitResp, 1, "missing WaitForTerminalExit response")
			resp := <-waitResp
			require.Equal(t, new(0), resp.ExitCode, "Expected exit code 0, got %+v", resp)

			client.removeTerminal("blocked")
			client.removeTerminal("secondary")
		})
	})
}

func TestACPNoDoubleMutexUnlockPanics(t *testing.T) {
	agent := &ACPAgent{
		SessionID:       "test-session",
		ReadOnlyMode:    "read-only",
		AutoApproveMode: "auto-approve",
		Mode:            "auto-approve",
	}
	client := &acpClient{
		agent:          agent,
		terminals:      make(map[string]*acpTerminal),
		nextTerminalID: 1,
	}

	_, err := client.WaitForTerminalExit(t.Context(), acp.WaitForTerminalExitRequest{
		SessionId:  "test-session",
		TerminalId: "non-existent-terminal",
	})
	require.ErrorContains(t, err, "terminal non-existent-terminal not found")
}

func TestBoundedWriter(t *testing.T) {
	t.Run("Write within limit", func(t *testing.T) {
		buf := &bytes.Buffer{}
		mutex := &sync.Mutex{}
		writer := &boundedWriter{
			writer: &threadSafeWriter{
				buf:   buf,
				mutex: mutex,
			},
			maxSize:   10,
			truncated: false,
		}

		n, err := writer.Write([]byte("hello"))
		require.NoError(t, err, "Write failed: %v")

		assert.Equal(t, 5, n)
		assert.Equal(t, "hello", buf.String())
		assert.False(t, writer.truncated)
	})

	t.Run("Write exactly at limit", func(t *testing.T) {
		buf := &bytes.Buffer{}
		mutex := &sync.Mutex{}
		writer := &boundedWriter{
			writer: &threadSafeWriter{
				buf:   buf,
				mutex: mutex,
			},
			maxSize:   5,
			truncated: false,
		}

		n, err := writer.Write([]byte("hello"))
		require.NoError(t, err, "Write failed: %v")

		assert.Equal(t, 5, n)
		assert.Equal(t, "hello", buf.String())
		assert.False(t, writer.truncated)
	})

	t.Run("Write exceeding limit with ASCII", func(t *testing.T) {
		buf := &bytes.Buffer{}
		mutex := &sync.Mutex{}
		writer := &boundedWriter{
			writer: &threadSafeWriter{
				buf:   buf,
				mutex: mutex,
			},
			maxSize:   5,
			truncated: false,
		}

		n, err := writer.Write([]byte("hello world"))
		require.NoError(t, err, "Write failed: %v")

		assert.Len(t, "hello world", n)
		assert.Equal(t, "world", buf.String())
		assert.True(t, writer.truncated)

		n2, err := writer.Write([]byte(" more"))
		require.NoError(t, err, "Second write failed: %v")

		assert.Equal(t, 5, n2)
		assert.Equal(t, " more", buf.String())
	})

	t.Run("Write exceeding limit with UTF-8 characters", func(t *testing.T) {
		buf := &bytes.Buffer{}
		mutex := &sync.Mutex{}
		writer := &boundedWriter{
			writer: &threadSafeWriter{
				buf:   buf,
				mutex: mutex,
			},
			maxSize:   5,
			truncated: false,
		}

		n, err := writer.Write([]byte("héllo world"))
		require.NoError(t, err, "Write failed: %v")

		assert.Len(t, "héllo world", n)
		assert.Equal(t, "world", buf.String())
		assert.True(t, writer.truncated)
	})

	t.Run("Write exceeding limit inside first UTF-8 rune keeps valid boundary", func(t *testing.T) {
		buf := &bytes.Buffer{}
		mutex := &sync.Mutex{}
		writer := &boundedWriter{
			writer: &threadSafeWriter{
				buf:   buf,
				mutex: mutex,
			},
			maxSize:   1,
			truncated: false,
		}

		n, err := writer.Write([]byte("é"))
		require.NoError(t, err, "Write failed: %v")

		assert.Len(t, "é", n)
		assert.Equal(t, 0, buf.Len())
		assert.True(t, writer.truncated)
	})

	t.Run("Write with zero limit", func(t *testing.T) {
		buf := &bytes.Buffer{}
		mutex := &sync.Mutex{}
		writer := &boundedWriter{
			writer: &threadSafeWriter{
				buf:   buf,
				mutex: mutex,
			},
			maxSize:   0,
			truncated: false,
		}

		n, err := writer.Write([]byte("hello"))
		require.NoError(t, err, "Write failed: %v")

		assert.Equal(t, 5, n)
		assert.Empty(t, buf.String())
		assert.True(t, writer.truncated)
	})

	t.Run("Multiple writes within limit", func(t *testing.T) {
		buf := &bytes.Buffer{}
		mutex := &sync.Mutex{}
		writer := &boundedWriter{
			writer: &threadSafeWriter{
				buf:   buf,
				mutex: mutex,
			},
			maxSize:   11,
			truncated: false,
		}

		n1, err := writer.Write([]byte("hello"))
		require.NoError(t, err, "First write failed: %v")

		assert.Equal(t, 5, n1)

		n2, err := writer.Write([]byte(" "))
		require.NoError(t, err, "Second write failed: %v")

		assert.Equal(t, 1, n2)

		n3, err := writer.Write([]byte("world"))
		require.NoError(t, err, "Third write failed: %v")

		assert.Equal(t, 5, n3)

		assert.Equal(t, "hello world", buf.String())
		assert.False(t, writer.truncated)
	})
}

func TestTruncateOutputUTF8Boundary(t *testing.T) {
	buf := &bytes.Buffer{}
	mutex := &sync.Mutex{}

	buf.WriteString("abécd")

	out, truncated := truncateOutput(buf, 3, mutex)
	require.True(t, truncated, "Expected truncation to be reported")
	require.Equal(t, "cd", out, "Expected UTF-8 safe suffix 'cd', got %q", out)
	require.Equal(t, "cd", buf.String(), "Expected buffer to be rewritten with UTF-8 safe suffix, got %q", buf.String())
}

func TestReadTextFileWindow(t *testing.T) {
	t.Parallel()

	testPath := filepath.Join(t.TempDir(), "window.txt")
	content := "line1\nline2\nline3\n"
	if err := os.WriteFile(testPath, []byte(content), 0o644); err != nil {
		require.NoError(t, err, "failed to write test file: %v")
	}

	tests := []struct {
		name      string
		startLine int
		limit     *int
		expected  string
	}{
		{
			name:      "keep suffix when no limit",
			startLine: 1,
			limit:     nil,
			expected:  "line2\nline3\n",
		},
		{
			name:      "apply limit",
			startLine: 1,
			limit:     new(1),
			expected:  "line2",
		},
		{
			name:      "start beyond content",
			startLine: 10,
			limit:     nil,
			expected:  "",
		},
		{
			name:      "zero limit returns empty",
			startLine: 0,
			limit:     new(0),
			expected:  "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := readTextFileWindow(testPath, tc.startLine, tc.limit)
			require.NoError(t, err, "readTextFileWindow failed: %v")
			require.Equal(t, tc.expected, got, "expected %q, got %q", tc.expected, got)
		})
	}

	t.Run("preserves large content", func(t *testing.T) {
		t.Parallel()

		tooLargePath := filepath.Join(t.TempDir(), "too-large.txt")
		tooLarge := strings.Repeat("x", 4096*3000)
		if err := os.WriteFile(tooLargePath, []byte(tooLarge), 0o644); err != nil {
			require.NoError(t, err, "failed to write large test file: %v")
		}

		got, err := readTextFileWindow(tooLargePath, 0, nil)
		require.NoError(t, err)
		require.Equal(t, tooLarge, got)
	})
}

func TestACPAliasCollisionFixed(t *testing.T) {
	clearIdentityProbeCache()
	fakeBin := t.TempDir()
	// Cursor availability requires a conclusive not-Grok version probe.
	_ = writeProbeScript(t, fakeBin, "agent", "cursor agent 1.0.0")
	t.Setenv("PATH", fakeBin)

	cfg := &config.Config{ACP: config.ACPAgentConfigs{
		"agent": {
			Command: "acp-agent",
		},
	}}

	resolved, err := GetAvailableWithConfig("", "cursor", cfg)
	require.NoError(t, err, "GetAvailableWithConfig failed: %v")

	require.Equal(t, "cursor", resolved.Name(), "resolved agent name")
}

func TestGetAvailableWithConfigUnknownAgentErrors(t *testing.T) {
	cfg := &config.Config{}

	_, err := GetAvailableWithConfig("", "typo-agent", cfg)
	require.Error(t, err, "Expected error for unknown agent name")
	require.ErrorContains(t, err, "unknown agent")
}

func TestGetAvailableWithConfigPassesBackupsThrough(t *testing.T) {
	fakeBin := t.TempDir()
	binName := "gemini"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	geminiPath := filepath.Join(fakeBin, binName)
	err := os.WriteFile(geminiPath, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	require.NoError(t, err, "create fake gemini binary: %v", err)
	t.Setenv("PATH", fakeBin)

	originalRegistry := registry
	registry = map[string]Agent{
		"codex":  NewCodexAgent("definitely-not-on-path"),
		"gemini": NewGeminiAgent(""),
	}
	t.Cleanup(func() { registry = originalRegistry })

	cfg := &config.Config{}
	resolved, err := GetAvailableWithConfig("", "codex", cfg, "gemini")
	require.NoError(t, err, "expected fallback, got error: %v", err)
	assert.Equal(t, "gemini", resolved.Name(), "expected backup agent to be selected")
}

func TestACPNameDoesNotMatchCanonicalRequest(t *testing.T) {
	fakeBin := t.TempDir()
	binName := "claude"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	claudePath := filepath.Join(fakeBin, binName)
	if err := os.WriteFile(claudePath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		require.NoError(t, err, "failed to create fake claude binary: %v")
	}
	t.Setenv("PATH", fakeBin)

	cfg := &config.Config{ACP: config.ACPAgentConfigs{
		"claude": {
			Command: defaultACPCommand,
		},
	}}

	resolved, err := GetAvailableWithConfig("", "claude-code", cfg)
	require.NoError(t, err, "GetAvailableWithConfig failed: %v")

	assert.NotEqual(t, "acp", resolved.Name(), "Request for 'claude-code' should not route to ACP when acp.name='claude'")
	assert.Equal(t, "claude-code", resolved.Name(), "Expected claude-code agent, got %q", resolved.Name())
}

func TestGetAvailableWithConfigUsesConfigCmdForAvailability(t *testing.T) {
	// Default agent binaries are NOT in PATH, but the configured wrapper is.
	// GetAvailableWithConfig should find each agent available via config.
	tests := []struct {
		name      string
		agentName string
		wrapper   string
		probeOut  string
		newAgent  func() Agent
		setCmd    func(*config.Config, string)
	}{
		{
			name:      "claude-code",
			agentName: "claude-code",
			wrapper:   "claude-wrapper",
			newAgent:  func() Agent { return NewClaudeAgent("") },
			setCmd:    func(c *config.Config, p string) { c.ClaudeCodeCmd = p },
		},
		{
			name:      "codex",
			agentName: "codex",
			wrapper:   "custom-codex",
			newAgent:  func() Agent { return NewCodexAgent("") },
			setCmd:    func(c *config.Config, p string) { c.CodexCmd = p },
		},
		{
			name:      "cursor",
			agentName: "cursor",
			wrapper:   "custom-cursor",
			// cursor_cmd must answer --version as non-Grok or identity fails closed.
			probeOut: "cursor agent 2.0.0",
			newAgent: func() Agent { return NewCursorAgent("") },
			setCmd:   func(c *config.Config, p string) { c.CursorCmd = p },
		},
		{
			name:      "pi",
			agentName: "pi",
			wrapper:   "custom-pi",
			newAgent:  func() Agent { return NewPiAgent("") },
			setCmd:    func(c *config.Config, p string) { c.PiCmd = p },
		},
		{
			name:      "opencode",
			agentName: "opencode",
			wrapper:   "custom-opencode",
			newAgent:  func() Agent { return NewOpenCodeAgent("") },
			setCmd:    func(c *config.Config, p string) { c.OpenCodeCmd = p },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeBin := t.TempDir()
			var wrapperPath string
			if tt.probeOut != "" {
				clearIdentityProbeCache()
				wrapperPath = writeProbeScript(t, fakeBin, tt.wrapper, tt.probeOut)
			} else {
				wrapper := tt.wrapper
				if runtime.GOOS == "windows" {
					wrapper += ".exe"
				}
				wrapperPath = filepath.Join(fakeBin, wrapper)
				require.NoError(t, os.WriteFile(wrapperPath, []byte("#!/bin/sh\nexit 0\n"), 0o755))
			}
			t.Setenv("PATH", fakeBin)

			originalRegistry := registry
			registry = map[string]Agent{tt.agentName: tt.newAgent()}
			t.Cleanup(func() { registry = originalRegistry })

			cfg := &config.Config{}
			tt.setCmd(cfg, wrapperPath)

			resolved, err := GetAvailableWithConfig("", tt.agentName, cfg)
			require.NoError(t, err, "agent should be available via configured command")

			assert.Equal(t, tt.agentName, resolved.Name())
			ca, ok := resolved.(CommandAgent)
			require.True(t, ok)
			assert.Equal(t, wrapperPath, ca.CommandName())
		})
	}
}

func TestGetAvailableWithConfigBackupUsesConfigCmd(t *testing.T) {
	// Neither default "codex" nor "claude" in PATH, but the configured
	// claude_code_cmd is. Preferred=codex should fall back to the
	// backup claude-code via its configured command.
	fakeBin := t.TempDir()
	wrapper := "my-claude"
	if runtime.GOOS == "windows" {
		wrapper += ".exe"
	}
	err := os.WriteFile(
		filepath.Join(fakeBin, wrapper),
		[]byte("#!/bin/sh\nexit 0\n"), 0o755,
	)
	require.NoError(t, err)
	t.Setenv("PATH", fakeBin)

	originalRegistry := registry
	registry = map[string]Agent{
		"codex":       NewCodexAgent(""),
		"claude-code": NewClaudeAgent(""),
	}
	t.Cleanup(func() { registry = originalRegistry })

	cfg := &config.Config{
		ClaudeCodeCmd: filepath.Join(fakeBin, wrapper),
	}

	resolved, err := GetAvailableWithConfig(
		"", "codex", cfg, "claude-code",
	)
	require.NoError(t, err,
		"backup agent should be available via configured command")
	assert.Equal(t, "claude-code", resolved.Name())

	ca, ok := resolved.(CommandAgent)
	require.True(t, ok)
	assert.Equal(t, filepath.Join(fakeBin, wrapper), ca.CommandName())
}

func TestGetAvailableWithConfigACPFallbackBackupUsesConfigCmd(t *testing.T) {
	// Configured ACP alias is requested but ACP command is
	// unavailable. The backup agent's default command is also
	// unavailable, but its *_cmd override points to a real binary.
	// The config-aware backup path should find it.
	fakeBin := t.TempDir()
	wrapper := "claude-wrapper"
	if runtime.GOOS == "windows" {
		wrapper += ".exe"
	}
	err := os.WriteFile(
		filepath.Join(fakeBin, wrapper),
		[]byte("#!/bin/sh\nexit 0\n"), 0o755,
	)
	require.NoError(t, err)
	t.Setenv("PATH", fakeBin)

	originalRegistry := registry
	registry = map[string]Agent{
		"claude-code": NewClaudeAgent(""),
	}
	t.Cleanup(func() { registry = originalRegistry })

	cfg := &config.Config{
		ACP: config.ACPAgentConfigs{
			"my-acp": {
				Command: "nonexistent-acp-binary",
			},
		},
		ClaudeCodeCmd: filepath.Join(fakeBin, wrapper),
	}

	resolved, err := GetAvailableWithConfig(
		"", "acp.my-acp", cfg, "claude-code",
	)
	require.NoError(t, err,
		"backup should resolve via config cmd when ACP is unavailable")
	assert.Equal(t, "claude-code", resolved.Name())

	ca, ok := resolved.(CommandAgent)
	require.True(t, ok)
	assert.Equal(t, filepath.Join(fakeBin, wrapper), ca.CommandName())
}

func TestGetAvailableWithConfigEmptyPreferredBackupUsesConfigCmd(t *testing.T) {
	// preferred="" with a backup agent whose default command isn't in
	// PATH but whose configured command is. The backup should still
	// be resolved via the config override.
	fakeBin := t.TempDir()
	wrapper := "claude-wrapper"
	if runtime.GOOS == "windows" {
		wrapper += ".exe"
	}
	err := os.WriteFile(
		filepath.Join(fakeBin, wrapper),
		[]byte("#!/bin/sh\nexit 0\n"), 0o755,
	)
	require.NoError(t, err)
	t.Setenv("PATH", fakeBin)

	originalRegistry := registry
	registry = map[string]Agent{
		"claude-code": NewClaudeAgent(""),
	}
	t.Cleanup(func() { registry = originalRegistry })

	cfg := &config.Config{
		ClaudeCodeCmd: filepath.Join(fakeBin, wrapper),
	}

	resolved, err := GetAvailableWithConfig("", "", cfg, "claude-code")
	require.NoError(t, err,
		"backup agent should be available via config cmd even with empty preferred")
	assert.Equal(t, "claude-code", resolved.Name())

	ca, ok := resolved.(CommandAgent)
	require.True(t, ok)
	assert.Equal(t, filepath.Join(fakeBin, wrapper), ca.CommandName())
}

func TestACPTerminalOnlyLimitsOutputWhenRequested(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses cat to emit fixture bytes")
	}
	root := t.TempDir()
	content := strings.Repeat("x", 2*1024*1024)
	require.NoError(t, os.WriteFile(filepath.Join(root, "output.txt"), []byte(content), 0o600))
	for _, limit := range []*int{nil, new(0), new(31)} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			client := setupTestClient("auto-approve", root)
			response, err := client.CreateTerminal(t.Context(), acp.CreateTerminalRequest{
				Command: "cat", Args: []string{"output.txt"}, OutputByteLimit: limit,
			})
			require.NoError(t, err)
			t.Cleanup(func() {
				// t.Context is already canceled when cleanups run.
				_, err := client.ReleaseTerminal(context.WithoutCancel(t.Context()), acp.ReleaseTerminalRequest{TerminalId: response.TerminalId})
				require.NoError(t, err)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, err = client.WaitForTerminalExit(ctx, acp.WaitForTerminalExitRequest{TerminalId: response.TerminalId})
			require.NoError(t, err)
			output, err := client.TerminalOutput(ctx, acp.TerminalOutputRequest{TerminalId: response.TerminalId})
			require.NoError(t, err)
			expected := content
			if limit != nil {
				expected = content[len(content)-*limit:]
			}
			assert.Equal(t, expected, output.Output)
			assert.Equal(t, limit != nil, output.Truncated)
		})
	}
}

func TestACPAgentErrorIncludesAgentStderr(t *testing.T) {
	cmd := writeTempCommand(t, "#!/bin/sh\ncase \"$1\" in *etxtbsy*) exit 0;; esac\necho 'acp boot failed: missing credentials' >&2\nexit 3\n")

	_, err := NewACPAgent(cmd).Review(t.Context(), t.TempDir(), "HEAD", "review", nil)

	require.Error(t, err)
	assert.ErrorContains(t, err, "acp boot failed: missing credentials")
}

func TestACPAgentReviewPrompt(t *testing.T) {
	if os.Getenv("ROBOREV_TEST_ACP_PROMPT") != "" {
		acpPromptTestServer()
		return
	}
	a := NewACPAgent("test")
	a.AutoApproveMode = "auto-approve"
	a.ReadOnlyMode = "plan"
	a.Mode = "plan"
	check := func(a *ACPAgent, info *acp.Implementation, notice bool) {
		p := a.reviewPrompt("sha", "/repo", "original", info)
		assert.Contains(t, p, "sha")
		assert.Contains(t, p, "/repo")
		assert.Contains(t, p, "original")
		assert.Equal(t, notice, strings.Contains(p, readOnlyReviewNotice))
	}
	antigravity := &acp.Implementation{Name: "Antigravity ACP Server"}
	check(a, antigravity, true)
	check(a, &acp.Implementation{Name: "Other agent"}, false)
	check(a, nil, false)
	a.Agentic = true
	a.Mode = "auto-approve"
	check(a, antigravity, false)
	check(a.withPlanningMode(), antigravity, true)

	for _, tc := range []struct {
		name, server              string
		agentic, planning, notice bool
	}{
		{"read-only Antigravity", "Antigravity ACP Server", false, false, true},
		{"other agent", "Other agent", false, false, false},
		{"missing agent info", "", false, false, false},
		{"agentic Antigravity", "Antigravity ACP Server", true, false, false},
		{"planning Antigravity", "Antigravity ACP Server", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			promptFile := filepath.Join(t.TempDir(), "prompt.json")
			t.Setenv("ROBOREV_TEST_ACP_PROMPT", promptFile)
			t.Setenv("ROBOREV_TEST_ACP_NAME", tc.server)
			exe, err := os.Executable()
			require.NoError(t, err)
			agent := NewACPAgent(exe)
			agent.Args = []string{"-test.run=^TestACPAgentReviewPrompt$"}
			agent.Mode = ""
			agent.Agentic = tc.agentic
			agent.Timeout = 10 * time.Second
			ctx := context.Background()
			if tc.planning {
				ctx = context.WithValue(ctx, planningContextKey{}, true)
			}
			repo := t.TempDir()
			_, err = agent.Review(ctx, repo, "sample-sha", "sample instructions", io.Discard)
			require.NoError(t, err)
			data, err := os.ReadFile(promptFile)
			require.NoError(t, err)
			var request acp.PromptRequest
			require.NoError(t, json.Unmarshal(data, &request))
			require.Len(t, request.Prompt, 1)
			require.NotNil(t, request.Prompt[0].Text)
			text := request.Prompt[0].Text.Text
			assert.Contains(t, text, "sample-sha")
			assert.Contains(t, text, repo)
			assert.Contains(t, text, "sample instructions")
			assert.Equal(t, tc.notice, strings.Contains(text, readOnlyReviewNotice))
		})
	}
}

func acpPromptTestServer() {
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			return
		}
		var result any
		switch request.Method {
		case "initialize":
			info := map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}
			if name := os.Getenv("ROBOREV_TEST_ACP_NAME"); name != "" {
				info["agentInfo"] = map[string]string{"name": name, "version": "1"}
			}
			result = info
		case "session/new":
			result = map[string]string{"sessionId": "test-session"}
		case "session/prompt":
			if os.WriteFile(os.Getenv("ROBOREV_TEST_ACP_PROMPT"), request.Params, 0600) != nil {
				return
			}
			result = map[string]string{"stopReason": "end_turn"}
		default:
			return
		}
		if encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}) != nil {
			return
		}
	}
}
