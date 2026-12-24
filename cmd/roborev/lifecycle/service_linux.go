package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"go.kenn.io/roborev/internal/procutil"
)

var (
	readServiceProcessFile = os.ReadFile
	RunSystemctl           = runUserSystemctl
)

// Explicit restart and update hand a unit-owned daemon back to systemd. A
// detached copy would run outside the unit and die with the calling session.
// CLIExecutableInfo stats /proc/self/exe, which keeps naming the running
// binary after an update replaces the installed file.
//
// A daemon below another unit's main process (a terminal server, an agent
// harness) was started by hand or by a client, so restart and automatic
// recovery leave it unmanaged, as TakeOverUnmanagedDaemons does.
func init() {
	RestartThroughService = true
	UnitRunsRoborev = func(unit string) bool { return unit == "roborev.service" }
}

// runUserSystemctl runs a user-manager command bounded by ctx.
func runUserSystemctl(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "systemctl", append([]string{"--user"}, args...)...)
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		// systemctl finds the user manager through the runtime directory.
		cmd.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+filepath.Join("/run/user", strconv.Itoa(os.Getuid())))
	}
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), procutil.WithStderr(err))
	}
	return output, nil
}

func showUserService(ctx context.Context, unit string, properties string) (map[string]string, error) {
	output, err := RunSystemctl(ctx, "show", "--property="+properties, "--", unit)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	for line := range strings.SplitSeq(string(output), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			values[key] = value
		}
	}
	return values, nil
}

func UserServiceMainPID(ctx context.Context, unit string) (int, error) {
	values, err := showUserService(ctx, unit, "MainPID")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(values["MainPID"])
}

// userManagerAvailable reads a manager property; it never starts a unit.
func userManagerAvailable(ctx context.Context) bool {
	_, err := RunSystemctl(ctx, "show", "--property=Version")
	return err == nil
}

// StartUserService leaves a starting or running unit alone.
func StartUserService(ctx context.Context, unit string) error {
	_, err := RunSystemctl(ctx, "start", "--", unit)
	return err
}

func serviceCgroup(pid int) (string, error) {
	data, err := readServiceProcessFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return "", &ManagedRecoveryError{"unknown", fmt.Errorf("cannot determine owner of daemon PID %d: %w", pid, err)}
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 {
			continue
		}
		_, belowUser, _ := strings.Cut(fields[2], fmt.Sprintf("/user@%d.service/", os.Getuid()))
		for part := range strings.SplitSeq(belowUser, "/") {
			if strings.HasSuffix(part, ".service") {
				return part, nil
			}
		}
	}
	return "", nil
}

// LookupDaemonService returns the user service that started pid or its parent.
// A daemon that only shares the unit's cgroup is unmanaged.
func LookupDaemonService(ctx context.Context, pid int) (*DaemonService, error) {
	unit, err := serviceCgroup(pid)
	if err != nil || unit == "" {
		return nil, err
	}
	fail := func(err error) (*DaemonService, error) { return nil, &ManagedRecoveryError{unit, err} }
	values, err := showUserService(ctx, unit, "MainPID,Type,RemainAfterExit,Transient,ExecStart")
	if err != nil {
		return fail(err)
	}
	mainPID, err := strconv.Atoi(values["MainPID"])
	if err != nil {
		return fail(fmt.Errorf("service MainPID unavailable: %w", err))
	}
	// Below the main process of a unit that is not roborev's, nothing about
	// the unit can fail recovery: the daemon is unmanaged, and the returned
	// service only lets serviceOwnsDaemon filter it out.
	foreign := pid != mainPID && !UnitRunsRoborev(unit)
	notOwned := &DaemonService{Unit: unit, MainPID: mainPID}
	failWalk := func(err error) (*DaemonService, error) {
		if foreign {
			return notOwned, nil
		}
		return fail(err)
	}
	for parent := pid; parent != mainPID; {
		if parent <= 1 {
			return nil, nil
		}
		data, err := readServiceProcessFile(fmt.Sprintf("/proc/%d/stat", parent))
		if err != nil {
			if parent == pid && errors.Is(err, os.ErrNotExist) {
				// The daemon itself exited; recovery must see the failure.
				return fail(fmt.Errorf("read daemon parent: %w", err))
			}
			return failWalk(fmt.Errorf("read daemon parent: %w", err))
		}
		fields := strings.Fields(string(data)[strings.LastIndexByte(string(data), ')')+1:])
		if len(fields) < 2 {
			return failWalk(errors.New("daemon parent unavailable"))
		}
		if parent, err = strconv.Atoi(fields[1]); err != nil {
			return failWalk(err)
		}
	}
	if foreign {
		return notOwned, nil
	}
	// systemctl separates the configured path from argv with a structured
	// delimiter, so spaces in the executable path remain part of the path.
	command, ok := strings.CutPrefix(values["ExecStart"], "{ path=")
	executable, _, complete := strings.Cut(command, " ; argv[]=")
	if !ok || !complete || executable == "" {
		return fail(errors.New("service ExecStart executable unavailable"))
	}
	return &DaemonService{
		Unit: unit, Executable: executable, MainPID: mainPID,
		ServiceType: values["Type"], RemainAfterExit: values["RemainAfterExit"] == "yes", Transient: values["Transient"] == "yes",
	}, nil
}

// takeoverUnitIsRoborev follows the shared unit rule used by restart and
// recovery.
func takeoverUnitIsRoborev(unit string) bool { return UnitRunsRoborev(unit) }

// takeoverOwnsDaemon reports whether a service owns the daemon at pid.
func takeoverOwnsDaemon(s *DaemonService, pid int) bool { return serviceOwnsDaemon(s, pid) }
