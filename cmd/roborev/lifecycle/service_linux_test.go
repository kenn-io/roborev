package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubServiceProcesses serves /proc files and systemctl output for lookups.
func stubServiceProcesses(t *testing.T, cgroup string, parents map[int]int, show string, showErr error) *[][]string {
	t.Helper()
	oldRead, oldRun := readServiceProcessFile, RunSystemctl
	t.Cleanup(func() { readServiceProcessFile, RunSystemctl = oldRead, oldRun })
	readServiceProcessFile = func(path string) ([]byte, error) {
		var pid int
		if _, err := fmt.Sscanf(path, "/proc/%d/cgroup", &pid); err == nil {
			return []byte("0::" + cgroup + "\n"), nil
		}
		_, err := fmt.Sscanf(path, "/proc/%d/stat", &pid)
		require.NoError(t, err, path)
		return fmt.Appendf(nil, "%d (roborev daemon) S %d 1 1", pid, parents[pid]), nil
	}
	var calls [][]string
	RunSystemctl = func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, args)
		return []byte(show), showErr
	}
	return &calls
}

func TestLookupDaemonService(t *testing.T) {
	userCgroup := fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/app.slice/fixture.service", os.Getuid(), os.Getuid())
	t.Run("cgroup read failure", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, nil, "", nil)
		readServiceProcessFile = func(path string) ([]byte, error) {
			assert.Equal(t, "/proc/1234/cgroup", path)
			return nil, os.ErrNotExist
		}
		owner, err := LookupDaemonService(t.Context(), 1234)
		assert.Nil(t, owner)
		require.ErrorIs(t, err, os.ErrNotExist)
		var managed *ManagedRecoveryError
		require.ErrorAs(t, err, &managed)
		assert.Equal(t, "unknown", managed.Unit)
	})
	for _, cgroup := range []string{
		"/system.slice/cron.service",
		fmt.Sprintf("/user.slice/user-%d.slice/user@%d.service/app.slice/fixture.service", os.Getuid()+1, os.Getuid()+1),
	} {
		t.Run(cgroup, func(t *testing.T) {
			calls := stubServiceProcesses(t, cgroup, nil, "", nil)
			owner, err := LookupDaemonService(t.Context(), 1234)
			require.NoError(t, err)
			assert.Nil(t, owner)
			assert.Empty(t, *calls)
		})
	}
	t.Run("manager unavailable", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, nil, "", errors.New("connection refused"))
		_, err := LookupDaemonService(t.Context(), 1234)
		require.ErrorContains(t, err, "connection refused")
		var managed *ManagedRecoveryError
		require.ErrorAs(t, err, &managed)
		assert.Equal(t, "fixture.service", managed.Unit)
	})
	t.Run("direct", func(t *testing.T) {
		assert := assert.New(t)
		calls := stubServiceProcesses(t, userCgroup, nil, "MainPID=1234\nType=notify\nRemainAfterExit=yes\nTransient=no\nExecStart={ path=/opt/roborev current/bin/roborev ; argv[]=/opt/roborev current/bin/roborev daemon run ; ignore_errors=no ; }\n", nil)
		owner, err := LookupDaemonService(t.Context(), 1234)
		require.NoError(t, err)
		require.NotNil(t, owner)
		assert.Equal([][]string{{"show", "--property=MainPID,Type,RemainAfterExit,Transient,ExecStart", "--", "fixture.service"}}, *calls)
		assert.Equal(&DaemonService{Unit: "fixture.service", Executable: "/opt/roborev current/bin/roborev", MainPID: 1234, ServiceType: "notify", RemainAfterExit: true}, owner)
	})
	t.Run("wrapper child", func(t *testing.T) {
		oldRule := UnitRunsRoborev
		t.Cleanup(func() { UnitRunsRoborev = oldRule })
		UnitRunsRoborev = func(string) bool { return true }
		stubServiceProcesses(t, userCgroup, map[int]int{1234: 1200, 1200: 1100}, "MainPID=1100\nType=exec\nRemainAfterExit=no\nTransient=no\nExecStart={ path=/opt/roborev current/bin/roborev ; argv[]=/opt/roborev current/bin/roborev daemon run ; ignore_errors=no ; }\n", nil)
		owner, err := LookupDaemonService(t.Context(), 1234)
		require.NoError(t, err)
		require.NotNil(t, owner)
		assert.Equal(t, 1100, owner.MainPID)
		require.NoError(t, owner.supported())
	})
	t.Run("foreign unit wrapper child with unreadable parent", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, map[int]int{1234: 1200}, "MainPID=1100\nType=exec\nExecStart=\n", nil)
		base := readServiceProcessFile
		readServiceProcessFile = func(path string) ([]byte, error) {
			if path == "/proc/1200/stat" {
				return nil, os.ErrPermission
			}
			return base(path)
		}
		owner, err := LookupDaemonService(t.Context(), 1234)
		require.NoError(t, err)
		assert.False(t, serviceOwnsDaemon(owner, 1234))
	})
	t.Run("foreign unit daemon vanished", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, nil, "MainPID=1100\nType=exec\nExecStart=\n", nil)
		base := readServiceProcessFile
		readServiceProcessFile = func(path string) ([]byte, error) {
			if path == "/proc/1234/stat" {
				return nil, os.ErrNotExist
			}
			return base(path)
		}
		owner, err := LookupDaemonService(t.Context(), 1234)
		assert.Nil(t, owner)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("foreign unit wrapper child without ExecStart", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, map[int]int{1234: 1100}, "MainPID=1100\nType=exec\nExecStart=\n", nil)
		owner, err := LookupDaemonService(t.Context(), 1234)
		require.NoError(t, err)
		assert.False(t, serviceOwnsDaemon(owner, 1234))
	})
	t.Run("roborev unit wrapper child with unreadable parent still fails", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, map[int]int{1234: 1200}, "MainPID=1100\n", nil)
		oldRule := UnitRunsRoborev
		t.Cleanup(func() { UnitRunsRoborev = oldRule })
		UnitRunsRoborev = func(string) bool { return true }
		base := readServiceProcessFile
		readServiceProcessFile = func(path string) ([]byte, error) {
			if path == "/proc/1200/stat" {
				return nil, os.ErrPermission
			}
			return base(path)
		}
		_, err := LookupDaemonService(t.Context(), 1234)
		require.ErrorIs(t, err, os.ErrPermission)
	})
	t.Run("unrelated process in service cgroup", func(t *testing.T) {
		stubServiceProcesses(t, userCgroup, map[int]int{1234: 900, 900: 1}, "MainPID=1100\nType=exec\nRemainAfterExit=no\nTransient=no\nExecStart={ path=/opt/roborev current/bin/roborev ; argv[]=/opt/roborev current/bin/roborev daemon run ; ignore_errors=no ; }\n", nil)
		owner, err := LookupDaemonService(t.Context(), 1234)
		require.NoError(t, err)
		assert.Nil(t, owner)
	})
}

func TestUserServiceCommandsNeverRestart(t *testing.T) {
	calls := stubServiceProcesses(t, "", nil, "MainPID=5678\n", nil)
	require.NoError(t, StartUserService(t.Context(), "fixture.service"))
	mainPID, err := UserServiceMainPID(t.Context(), "fixture.service")
	require.NoError(t, err)
	assert.Equal(t, 5678, mainPID)
	assert.Equal(t, [][]string{{"start", "--", "fixture.service"}, {"show", "--property=MainPID", "--", "fixture.service"}}, *calls)
}
