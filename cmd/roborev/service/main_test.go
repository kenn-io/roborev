package service

// NOTE: Tests in this package mutate package-level variables (ServerAddr,
// PollStartInterval, PollMaxInterval) and environment variables (ROBOREV_DATA_DIR).
// Do not use t.Parallel() in this package as it will cause race conditions.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/setup"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/skills"
)

func TestInstalledSkillsNeedUpdateForAgentOnlyInstall(t *testing.T) {
	for _, tc := range []struct {
		name   string
		envKey string
		dir    string
		agent  skills.Agent
	}{
		{name: "grok", envKey: "GROK_HOME", dir: "grok", agent: skills.AgentGrok},
		{name: "qwen", envKey: "QWEN_HOME", dir: "qwen", agent: skills.AgentQwen},
		{name: "omp", envKey: "PI_CODING_AGENT_DIR", dir: "omp", agent: skills.AgentOmp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpHome := t.TempDir()
			t.Setenv("HOME", tmpHome)
			t.Setenv("USERPROFILE", tmpHome)
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(tmpHome, "missing-claude"))
			t.Setenv("CODEX_HOME", filepath.Join(tmpHome, "missing-codex"))

			agentHome := filepath.Join(tmpHome, tc.dir)
			t.Setenv(tc.envKey, agentHome)
			skillDir := filepath.Join(agentHome, "skills", "roborev-fix")
			require.NoError(t, os.MkdirAll(skillDir, 0o755))
			require.NoError(t, os.WriteFile(
				filepath.Join(skillDir, "SKILL.md"), []byte("test"), 0o644,
			))

			assert.True(t, skills.IsInstalled(tc.agent))
			assert.True(t, installedSkillsNeedUpdate())
		})
	}
}

func TestRepairHooksAfterUpdateUsesRegisteredRepos(t *testing.T) {
	var gotOpts setup.RepairHookOptions
	err := repairHooksAfterUpdateResult(t.Context(), "/tmp/bin", func(opts setup.RepairHookOptions) error {
		gotOpts = opts
		return nil
	})
	require.NoError(t, err)

	wantBinary := filepath.Join("/tmp/bin", "roborev")
	if runtime.GOOS == "windows" {
		wantBinary += ".exe"
	}
	assert := assert.New(t)
	assert.False(gotOpts.Current)
	assert.True(gotOpts.Registered)
	assert.True(gotOpts.GitDirOnly)
	assert.Equal(wantBinary, gotOpts.Binary)
}

func TestRepairHooksAfterUpdateUsesNewBinary(t *testing.T) {
	_ = clitest.SetupIsolatedDataDir(t)
	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))

	argsPath := filepath.Join(tmpDir, "args.txt")
	newBinary := lifecycle.UpdatedRoborevBinary(binDir)
	clitest.WriteRoborev(t, binDir, filepath.Base(newBinary), "")
	newBinary, err := filepath.EvalSymlinks(newBinary)
	require.NoError(t, err)
	// TestMain writes its path and arguments to this file instead of running roborev.
	t.Setenv("ROBOREV_FAKE_ARGS", argsPath)

	require.NoError(t, repairHooksAfterUpdateResult(t.Context(), binDir, nil))

	gotBytes, err := os.ReadFile(argsPath)
	require.NoError(t, err)
	assert.Equal(t, strings.Join([]string{
		newBinary,
		"install-hook",
		"repair",
		"--registered",
		"--git-dir-only",
	}, "\n"), string(gotBytes))
}

// stubRestartVars saves and restores all package-level vars used by
// the update restart path. Returns a struct with call counters.
type restartStubs struct {
	stopCalls  int
	startCalls int
}

func stubRestartVars(t *testing.T) *restartStubs {
	t.Helper()
	origGet := lifecycle.GetAnyRunningDaemon
	origList := lifecycle.ListAllRuntimes
	origPIDAlive := lifecycle.IsPIDAliveForUpdate
	origStop := lifecycle.StopDaemonForUpdate
	origStart := lifecycle.StartUpdatedDaemon
	origWait := lifecycle.UpdateRestartWaitTimeout
	origPoll := lifecycle.UpdateRestartPollInterval
	t.Cleanup(func() {
		lifecycle.GetAnyRunningDaemon = origGet
		lifecycle.ListAllRuntimes = origList
		lifecycle.IsPIDAliveForUpdate = origPIDAlive
		lifecycle.StopDaemonForUpdate = origStop
		lifecycle.StartUpdatedDaemon = origStart
		lifecycle.UpdateRestartWaitTimeout = origWait
		lifecycle.UpdateRestartPollInterval = origPoll
	})
	lifecycle.UpdateRestartWaitTimeout = 5 * time.Millisecond
	lifecycle.UpdateRestartPollInterval = 1 * time.Millisecond

	// Default: no runtimes on disk.
	lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
		return nil, nil
	}
	lifecycle.IsPIDAliveForUpdate = func(int) bool {
		return false
	}

	s := &restartStubs{}
	lifecycle.StopDaemonForUpdate = func() error {
		s.stopCalls++
		return nil
	}
	lifecycle.StartUpdatedDaemon = func(string) error {
		s.startCalls++
		return nil
	}
	return s
}

func TestWaitForDaemonExitProbeErrorWithStaleRuntimeExits(t *testing.T) {
	stubRestartVars(t)

	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
		return nil, os.ErrNotExist
	}
	lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
		return []*daemonapi.RuntimeInfo{{PID: 100, Address: "127.0.0.1:7373"}}, nil
	}
	// PID is dead; runtime entry is stale.
	lifecycle.IsPIDAliveForUpdate = func(int) bool {
		return false
	}

	newPID, err := waitForDaemonExitContext(t.Context(), 100)
	require.NoError(t, err)
	assert.Equal(t, 0, newPID)
}

func TestWaitForDaemonExitRuntimeGoneButPIDAliveTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stubRestartVars(t)

		lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
			return nil, os.ErrNotExist
		}
		lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
			return nil, nil
		}
		lifecycle.IsPIDAliveForUpdate = func(pid int) bool {
			return pid == 100
		}

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
		defer cancel()
		newPID, err := waitForDaemonExitContext(ctx, 100)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 0, newPID)
	})
}

func TestWaitForDaemonExitRuntimeGonePIDReusedAsNonDaemonExits(t *testing.T) {
	stubRestartVars(t)

	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
		return nil, os.ErrNotExist
	}
	lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
		return nil, nil
	}
	// Simulate PID reuse: old daemon runtime is gone and PID now belongs
	// to a non-daemon process, so daemon liveness should not block exit.
	lifecycle.IsPIDAliveForUpdate = func(pid int) bool {
		return false
	}

	newPID, err := waitForDaemonExitContext(t.Context(), 100)
	require.NoError(t, err)
	assert.Equal(t, 0, newPID)
}

func TestWaitForDaemonExitDetectsUnresponsiveManagerHandoffFromRuntimePID(t *testing.T) {
	stubRestartVars(t)

	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) {
		return nil, os.ErrNotExist
	}
	lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
		return []*daemonapi.RuntimeInfo{
			{PID: 200, Address: "127.0.0.1:7373"},
		}, nil
	}
	lifecycle.IsPIDAliveForUpdate = func(pid int) bool {
		return pid == 200
	}

	newPID, err := waitForDaemonExitContext(t.Context(), 100)
	require.NoError(t, err, "expected exit when previous pid is gone")
	assert.Equal(t, 200, newPID)
}

func TestReplacementRuntimePID(t *testing.T) {
	for _, tc := range []struct {
		name     string
		runtimes []*daemonapi.RuntimeInfo
		listErr  error
		want     int
	}{
		{
			name: "lowest live PID other than the previous one",
			runtimes: []*daemonapi.RuntimeInfo{
				{PID: 100}, {PID: 150}, {PID: 300}, {PID: 200},
			},
			want: 200,
		},
		{
			name:    "runtime listing fails",
			listErr: errors.New("runtime directory unreadable"),
			want:    0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubRestartVars(t)
			lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
				return tc.runtimes, tc.listErr
			}
			// 150 is a stale runtime file whose process is gone.
			lifecycle.IsPIDAliveForUpdate = func(pid int) bool {
				return pid == 100 || pid == 200 || pid == 300
			}

			assert.Equal(t, tc.want, replacementRuntimePID(100))
		})
	}
}

func TestInstalledSkillsNeedUpdateSurfacesUnresolvedOmpProfile(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(tmpHome, "missing-claude"))
	t.Setenv("CODEX_HOME", filepath.Join(tmpHome, "missing-codex"))
	t.Setenv("OMP_PROFILE", "Work")
	t.Setenv("PATH", t.TempDir())

	// Without omp on PATH or ~/.omp, the stray profile is not omp's problem.
	assert.False(t, installedSkillsNeedUpdate())

	require.NoError(t, os.MkdirAll(filepath.Join(tmpHome, ".omp"), 0o755))
	assert.True(t, installedSkillsNeedUpdate())
}
