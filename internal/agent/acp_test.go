package agent

import (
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
		{name: "preserves disabled mode negotiation", mode: "", wantMode: ""},
		{name: "selects read-only mode when negotiation is enabled", mode: "auto-approve", wantMode: "plan"},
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
		writer := &boundedWriter{buf: buf, maxSize: 10}

		n, err := writer.Write([]byte("hello"))
		require.NoError(t, err, "Write failed: %v")

		assert.Equal(t, 5, n)
		assert.Equal(t, "hello", buf.String())
		assert.False(t, writer.truncated)
	})

	t.Run("Write exactly at limit", func(t *testing.T) {
		buf := &bytes.Buffer{}
		writer := &boundedWriter{buf: buf, maxSize: 5}

		n, err := writer.Write([]byte("hello"))
		require.NoError(t, err, "Write failed: %v")

		assert.Equal(t, 5, n)
		assert.Equal(t, "hello", buf.String())
		assert.False(t, writer.truncated)
	})

	t.Run("Write exceeding limit with ASCII", func(t *testing.T) {
		buf := &bytes.Buffer{}
		writer := &boundedWriter{buf: buf, maxSize: 5}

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
		writer := &boundedWriter{buf: buf, maxSize: 5}

		n, err := writer.Write([]byte("héllo world"))
		require.NoError(t, err, "Write failed: %v")

		assert.Len(t, "héllo world", n)
		assert.Equal(t, "world", buf.String())
		assert.True(t, writer.truncated)
	})

	t.Run("Write exceeding limit inside first UTF-8 rune keeps valid boundary", func(t *testing.T) {
		buf := &bytes.Buffer{}
		writer := &boundedWriter{buf: buf, maxSize: 1}

		n, err := writer.Write([]byte("é"))
		require.NoError(t, err, "Write failed: %v")

		assert.Len(t, "é", n)
		assert.Equal(t, 0, buf.Len())
		assert.True(t, writer.truncated)
	})

	t.Run("Write with zero limit", func(t *testing.T) {
		buf := &bytes.Buffer{}
		writer := &boundedWriter{buf: buf, maxSize: 0}

		n, err := writer.Write([]byte("hello"))
		require.NoError(t, err, "Write failed: %v")

		assert.Equal(t, 5, n)
		assert.Empty(t, buf.String())
		assert.True(t, writer.truncated)
	})

	t.Run("Multiple writes within limit", func(t *testing.T) {
		buf := &bytes.Buffer{}
		writer := &boundedWriter{buf: buf, maxSize: 11}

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

func TestTerminalOutputKeepsAccentedLettersWhole(t *testing.T) {
	// "e\u0301" is one letter in two code points; the 4-byte limit falls between them.
	const output = "abe\u0301cd"

	out, truncated := truncateOutput(bytes.NewBufferString(output), 4, &sync.Mutex{})
	assert.True(t, truncated)
	assert.Equal(t, "cd", out)

	buf := &bytes.Buffer{}
	_, err := (&boundedWriter{buf: buf, maxSize: 4}).Write([]byte(output))
	require.NoError(t, err)
	assert.Equal(t, "cd", buf.String())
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
		{name: "keep suffix when no limit", startLine: 1, limit: nil, expected: "line2\nline3\n"},
		{name: "apply limit", startLine: 1, limit: new(1), expected: "line2"},
		{name: "start beyond content", startLine: 10, limit: nil, expected: ""},
		{name: "zero limit returns empty", startLine: 0, limit: new(0), expected: ""},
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
	tests := []struct {
		name      string
		preferred string
		reg       func() map[string]Agent
		acpCfg    config.ACPAgentConfigs
	}{
		{
			name:      "preferred built-in unavailable falls back to backup config cmd",
			preferred: "codex",
			reg: func() map[string]Agent {
				return map[string]Agent{"codex": NewCodexAgent(""), "claude-code": NewClaudeAgent("")}
			},
		},
		{
			name:      "preferred ACP unavailable falls back to backup config cmd",
			preferred: "acp.my-acp",
			reg:       func() map[string]Agent { return map[string]Agent{"claude-code": NewClaudeAgent("")} },
			acpCfg:    config.ACPAgentConfigs{"my-acp": {Command: "nonexistent-acp-binary"}},
		},
		{
			name:      "empty preferred uses backup config cmd",
			preferred: "",
			reg:       func() map[string]Agent { return map[string]Agent{"claude-code": NewClaudeAgent("")} },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeBin := installFakePathBins(t, "claude-wrapper")
			wrapper := "claude-wrapper"
			if runtime.GOOS == "windows" {
				wrapper += ".exe"
			}
			wrapperPath := filepath.Join(fakeBin, wrapper)
			withIsolatedRegistry(t, tt.reg())

			cfg := &config.Config{ACP: tt.acpCfg, ClaudeCodeCmd: wrapperPath}
			resolved, err := GetAvailableWithConfig("", tt.preferred, cfg, "claude-code")
			require.NoError(t, err)
			assert.Equal(t, "claude-code", resolved.Name())
			ca, ok := resolved.(CommandAgent)
			require.True(t, ok)
			assert.Equal(t, wrapperPath, ca.CommandName())
		})
	}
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
	for _, tc := range []struct {
		name, server, mode        string
		agentic, planning, notice bool
	}{
		{"read-only Antigravity", "Antigravity ACP Server", "", false, false, true},
		{"other agent", "Other agent", "", false, false, false},
		{"missing agent info", "", "", false, false, false},
		{"agentic Antigravity", "Antigravity ACP Server", "", true, false, false},
		{"planning Antigravity", "Antigravity ACP Server", "", true, true, true},
		{"auto-approve mode Antigravity", "Antigravity ACP Server", "auto-approve", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			promptFile := filepath.Join(t.TempDir(), "prompt.json")
			t.Setenv("ROBOREV_TEST_ACP_PROMPT", promptFile)
			t.Setenv("ROBOREV_TEST_ACP_NAME", tc.server)
			exe, err := os.Executable()
			require.NoError(t, err)
			agent := NewACPAgent(exe)
			agent.Args = []string{"-test.run=^TestACPAgentReviewPrompt$"}
			agent.Mode = tc.mode
			agent.Agentic = tc.agentic
			agent.Timeout = 10 * time.Second
			ctx := t.Context()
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
	if scenario := os.Getenv("ROBOREV_TEST_ACP_REFUSAL"); scenario != "" {
		server := &refusalTestAgent{scenario: scenario, ready: make(chan struct{})}
		server.conn = acp.NewAgentSideConnection(server, os.Stdout, os.Stdin)
		close(server.ready)
		<-server.conn.Done()
		return
	}
	conn := acp.NewAgentSideConnection(promptTestAgent{}, os.Stdout, os.Stdin)
	<-conn.Done()
}

type promptTestAgent struct{ acp.Agent }

func (promptTestAgent) Initialize(_ context.Context, _ acp.InitializeRequest) (acp.InitializeResponse, error) {
	response := acp.InitializeResponse{ProtocolVersion: acp.ProtocolVersionNumber}
	if name := os.Getenv("ROBOREV_TEST_ACP_NAME"); name != "" {
		response.AgentInfo = &acp.Implementation{Name: name, Version: "1"}
	}
	return response, nil
}

func (promptTestAgent) NewSession(_ context.Context, _ acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	return acp.NewSessionResponse{SessionId: "test-session", Modes: &acp.SessionModeState{
		CurrentModeId: "read-only", AvailableModes: []acp.SessionMode{{Id: "auto-approve", Name: "Auto approve"}},
	}}, nil
}

func (promptTestAgent) SetSessionMode(_ context.Context, _ acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}

func (promptTestAgent) Prompt(_ context.Context, request acp.PromptRequest) (acp.PromptResponse, error) {
	data, err := json.Marshal(request)
	if err == nil {
		err = os.WriteFile(os.Getenv("ROBOREV_TEST_ACP_PROMPT"), data, 0o600)
	}
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, err
}

type refusalTestAgent struct {
	ready chan struct{}
	promptTestAgent
	scenario string
	conn     *acp.AgentSideConnection
}

func (a *refusalTestAgent) Prompt(ctx context.Context, request acp.PromptRequest) (acp.PromptResponse, error) {
	<-a.ready
	file := os.Getenv("ROBOREV_TEST_ACP_PROMPT")
	previous, err := os.ReadFile(file)
	if err != nil && !os.IsNotExist(err) {
		return acp.PromptResponse{}, err
	}
	var prompts []string
	if len(previous) > 0 {
		if err := json.Unmarshal(previous, &prompts); err != nil {
			return acp.PromptResponse{}, err
		}
	}
	prompts = append(prompts, request.Prompt[0].Text.Text)
	data, err := json.Marshal(prompts)
	if err != nil {
		return acp.PromptResponse{}, err
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		return acp.PromptResponse{}, err
	}

	cancelled := acp.PromptResponse{StopReason: acp.StopReasonCancelled}
	if a.scenario == "cancel" {
		return cancelled, nil
	}
	send := func(text string) error {
		return a.conn.SessionUpdate(ctx, acp.SessionNotification{SessionId: request.SessionId, Update: acp.UpdateAgentMessage(acp.TextBlock(text))})
	}
	done := acp.PromptResponse{StopReason: acp.StopReasonEndTurn}
	if len(prompts) > 1 && a.scenario == "error" {
		return acp.PromptResponse{}, fmt.Errorf("provider unavailable")
	}
	if len(prompts) > 1 && a.scenario == "handoff" {
		_, task, _ := strings.Cut(prompts[1], "Read the complete task prompt from ")
		var path string
		if _, err := fmt.Sscanf(task, "%q", &path); err != nil {
			return cancelled, err
		}
		saved, err := a.conn.ReadTextFile(ctx, acp.ReadTextFileRequest{SessionId: request.SessionId, Path: path})
		if err != nil {
			return cancelled, err
		}
		return done, send(saved.Content)
	}
	if len(prompts) > 1 && a.scenario == "retry" {
		return done, send("final review")
	}
	if a.scenario != "finish" {
		if err := send("partial review"); err != nil {
			return cancelled, err
		}
	}
	if a.scenario == "terminal" || a.scenario == "write" {
		if a.scenario == "terminal" {
			_, err = a.conn.CreateTerminal(ctx, acp.CreateTerminalRequest{SessionId: request.SessionId, Command: "git"})
		} else {
			_, err = a.conn.WriteTextFile(ctx, acp.WriteTextFileRequest{SessionId: request.SessionId, Path: file + ".txt", Content: "edit"})
		}
		if err == nil || !strings.Contains(err.Error(), "not permitted in read-only mode") {
			return cancelled, fmt.Errorf("expected read-only refusal, got %w", err)
		}
		return cancelled, nil
	}
	title := "git show HEAD"
	response, err := a.conn.RequestPermission(ctx, acp.RequestPermissionRequest{
		SessionId: request.SessionId,
		ToolCall:  acp.ToolCallUpdate{Title: &title, Kind: toolKindPtr("execute"), ToolCallId: "git"},
		Options: []acp.PermissionOption{
			{OptionId: "allow", Kind: acp.PermissionOptionKindAllowOnce, Name: "Allow"},
			{OptionId: "cancel", Kind: acp.PermissionOptionKindRejectOnce, Name: "Cancel"},
		},
	})
	if err != nil {
		return cancelled, err
	}
	if response.Outcome.Selected == nil || response.Outcome.Selected.OptionId != "cancel" {
		return cancelled, fmt.Errorf("expected command refusal")
	}
	if a.scenario == "finish" {
		return done, send("final review")
	}
	return cancelled, nil
}

func TestACPReviewRefusal(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	for _, tc := range []struct {
		scenario, prompt      string
		attempts              int
		wantReview, permanent bool
	}{
		{"retry", "Read main.go and review its contents.", 2, true, false},
		{"error", "inline diff", 2, false, false},
		{"twice", "inline diff", 2, false, true},
		{"terminal", "inline diff", 2, false, true},
		{"write", "inline diff", 2, false, true},
		{"cancel", "inline diff", 1, false, false},
		{"finish", "inline diff", 1, true, false},
		{"handoff", "final review", 2, true, false},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			repo := t.TempDir()
			if tc.scenario == "handoff" {
				path := filepath.Join(repo, "task.txt")
				require.NoError(t, os.WriteFile(path, []byte(tc.prompt), 0o600))
				tc.prompt = fmt.Sprintf("Read the complete task prompt from %q", path)
			}
			file := filepath.Join(repo, "prompts.json")
			t.Setenv("ROBOREV_TEST_ACP_PROMPT", file)
			t.Setenv("ROBOREV_TEST_ACP_REFUSAL", tc.scenario)
			agent := NewACPAgent(exe)
			agent.Mode = ""
			agent.Timeout = 10 * time.Second
			var live bytes.Buffer
			review, err := agent.Review(t.Context(), repo, "HEAD", tc.prompt, &live)
			if tc.wantReview {
				require.NoError(t, err)
				assert.Equal(t, "final review", review)
			} else if tc.permanent {
				require.ErrorContains(t, err, "job log")
				require.ErrorContains(t, err, "\n\nDetails: agent did not complete processing: cancelled")
				assert.NotContains(t, err.Error(), "git show HEAD")
				require.ErrorContains(t, err, "--agent")
				require.ErrorContains(t, err, "second attempt")
				classification, ok := LimitClassificationFromError(err)
				require.True(t, ok)
				assert.Equal(t, LimitKindPermanent, classification.Kind)
			} else if tc.scenario == "error" {
				require.ErrorContains(t, err, "\n\nDetails: ")
				require.ErrorContains(t, err, "provider unavailable")
				require.ErrorContains(t, err, "refused a command or edit")
				require.ErrorContains(t, err, "--agent")
				require.ErrorContains(t, err, "second attempt")
				classification, _ := LimitClassificationFromError(err)
				assert.NotEqual(t, LimitKindPermanent, classification.Kind)
			} else {
				require.Error(t, err)
				reason, _, _ := strings.Cut(err.Error(), "\nstderr: ")
				assert.Equal(t, "agent did not complete processing: cancelled", reason)
			}
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			var prompts []string
			require.NoError(t, json.Unmarshal(data, &prompts))
			require.Len(t, prompts, tc.attempts)
			if tc.attempts == 2 {
				assert.Contains(t, live.String(), "partial review\nThe agent stopped after roborev refused a command or edit. Asking it to try again without them.\n")
				assert.True(t, strings.HasPrefix(prompts[1], prompts[0]+"\n\n"))
				assert.Contains(t, prompts[1], "Do not run commands or edit files. If you can't read something the task needs, say so.")
			}
		})
	}
}

func TestACPConfiguredReviewMode(t *testing.T) {
	for _, tt := range []struct{ mode, want string }{{"ask", "ask"}, {"auto-approve", "plan"}} {
		t.Run(tt.mode, func(t *testing.T) {
			a := NewACPAgentFromConfig("custom", &config.ACPAgentConfig{Mode: tt.mode})
			assert.Equal(t, tt.want, a.Mode)
			assert.Equal(t, tt.want, a.WithAgentic(false).(*ACPAgent).Mode)
			fix := a.WithAgentic(true).(*ACPAgent)
			assert.Equal(t, "auto-approve", fix.Mode)
			assert.Equal(t, tt.want, fix.withPlanningMode().Mode)
		})
	}
}
