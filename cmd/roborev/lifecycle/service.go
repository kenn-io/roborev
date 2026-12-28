package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
	sdnotify "github.com/coreos/go-systemd/v22/daemon"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/version"
)

var (
	notifyService         = func(state string) { _, _ = sdnotify.SdNotify(false, state) }
	takeoverExtendEvery   = 30 * time.Second
	takeoverExtendTimeout = 2 * takeoverExtendEvery
)

// extendServiceStartTimeout keeps systemd from killing a service that waits
// for running reviews before it reports ready. Call the result when the wait ends.
func extendServiceStartTimeout() (stop func()) {
	done := make(chan struct{})
	stopped := make(chan struct{})
	extend := func() {
		notifyService(fmt.Sprintf("EXTEND_TIMEOUT_USEC=%d", takeoverExtendTimeout.Microseconds()))
	}
	extend()
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(takeoverExtendEvery)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				extend()
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

func TakeOverUnmanagedDaemons(ctx context.Context, drain func(*daemonapi.RuntimeInfo) error) error {
	pid := os.Getpid()
	owner, err := FindDaemonService(ctx, pid)
	if err != nil || owner == nil {
		return nil
	}
	if takeoverUnitIsRoborev(owner.Unit) {
		if owner.supported() != nil {
			return nil
		}
	} else if owner.MainPID == pid {
		if owner.keepReason(pid) != "" {
			return nil
		}
	} else {
		return nil
	}
	runtimes, err := LiveDaemonRuntimes()
	if err != nil {
		return nil
	}
	var holders []*daemonapi.RuntimeInfo
	for _, info := range runtimes {
		if info.PID != pid {
			service, err := FindDaemonService(ctx, info.PID)
			if err != nil {
				return fmt.Errorf("find service for daemon pid %d: %w", info.PID, err)
			}
			if takeoverOwnsDaemon(service, info.PID) {
				return fmt.Errorf("daemon pid %d belongs to %s %s", info.PID, ServiceDescription, service.Unit)
			}
			holders = append(holders, info)
		}
	}
	if len(holders) == 0 {
		return nil
	}
	defer extendServiceStartTimeout()()
	return StopDaemonSnapshotWithMessage(holders, drain, os.Stderr, DaemonShutdownWaitMessage)
}

type DaemonService struct {
	Unit, Executable string
	MainPID          int
	// Recovery refuses these unit settings before draining.
	ServiceType                string
	RemainAfterExit, Transient bool
}

type ManagedRecoveryError struct {
	Unit  string
	Cause error
}

func (e *ManagedRecoveryError) Error() string {
	return fmt.Sprintf("%s %s: %v", ServiceDescription, e.Unit, e.Cause)
}
func (e *ManagedRecoveryError) Unwrap() error { return e.Cause }

var (
	RestartThroughService = false
	ServiceDescription    = "systemd service"
	ServiceRestartCommand = "systemctl --user restart"
	ServiceStartCommand   = "systemctl --user start"
	CLIExecutableInfo     = func() (os.FileInfo, error) { return os.Stat("/proc/self/exe") }
	// UnitRunsRoborev reports whether a unit is roborev's own. Automatic
	// recovery, explicit restart and takeover treat a daemon below its main
	// process as its wrapper child. A daemon that runs as a wrapper child of
	// any other unit is treated like one outside any service. Restart stops
	// on a failed lookup of the unit; recovery still reports an unreadable
	// unit, because it cannot tell whether that unit runs the daemon
	// directly. Restart restarts such a daemon detached.
	UnitRunsRoborev = func(string) bool { return true }

	ErrRecoveryLock = errors.New("wait for daemon recovery lock")

	FindDaemonService  = LookupDaemonService
	DaemonCgroupUnit   = serviceCgroup
	ServiceMainPID     = UserServiceMainPID
	StartDaemonService = StartUserService
	DrainManagedDaemon = daemonapi.KillDaemon
)

// supported reports unit settings that a service start cannot replace safely.
func (s *DaemonService) supported() error {
	switch {
	case s.Transient:
		return fmt.Errorf("transient units require manual restart; run %s %s", ServiceRestartCommand, s.Unit)
	case s.RemainAfterExit:
		return fmt.Errorf("RemainAfterExit=yes requires manual restart; run %s %s", ServiceRestartCommand, s.Unit)
	case !slices.Contains([]string{"simple", "exec", "notify"}, s.ServiceType):
		return fmt.Errorf("unsupported service Type=%s; run %s %s", s.ServiceType, ServiceRestartCommand, s.Unit)
	}
	return nil
}

// keepReason explains why the service manager cannot replace a responsive daemon in
// place, or returns "" when it can.
func (s *DaemonService) keepReason(pid int) string {
	if s.MainPID != pid {
		// A wrapper child stays in use; the service manager cannot replace it directly.
		return fmt.Sprintf("%s %s runs the daemon as a child process", ServiceDescription, s.Unit)
	}
	same, err := s.sameInstallation()
	if err != nil {
		return fmt.Sprintf("%s %s: cannot confirm executable %s: %v", ServiceDescription, s.Unit, s.Executable, err)
	}
	if !same {
		return fmt.Sprintf("%s %s uses another installation (%s)", ServiceDescription, s.Unit, s.Executable)
	}
	if err := s.supported(); err != nil {
		return (&ManagedRecoveryError{s.Unit, err}).Error()
	}
	return ""
}

func PauseServiceBeforeRecovery(ctx context.Context, info *daemonapi.RuntimeInfo, unit string) error {
	resp, err := info.Endpoint().APIClient(0).PauseQueueWithResponse(ctx)
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("daemon lacks queue-pause support; recovery stopped before shutdown; wait for active reviews to finish, then run %s %s and retry roborev pause", ServiceRestartCommand, unit)
	}
	return err
}

// sameInstallation follows the configured ExecStart path to the installed binary.
func (s *DaemonService) sameInstallation() (bool, error) {
	selected, err := os.Stat(s.Executable)
	if err != nil {
		return false, err
	}
	cli, err := CLIExecutableInfo()
	if err != nil {
		return false, err
	}
	return os.SameFile(selected, cli), nil
}

// acquireRecoveryLock lets waiting commands share the active review drain.
// The holder drains without a deadline, so waiters wait as long as it does
// and then reuse its replacement instead of failing mid-drain.
func acquireRecoveryLock(ctx context.Context) (func(), error) {
	store := daemonapi.RuntimeStore()
	release, acquired, err := store.TryAcquireStartLock(ctx)
	if err != nil || acquired {
		return release, err
	}
	fmt.Fprintln(cli.LifecycleOut, "Waiting for daemon recovery lock; another command may be waiting for running reviews to finish...")
	return store.AcquireStartLock(ctx)
}

// snapshotDaemonService treats a vanished PID as unmanaged when it ran
// outside every user service at discovery, or when no user manager could
// restart it, so recovery need not wait for a replacement.
func snapshotDaemonService(ctx context.Context, pid int, outsideService bool) (*DaemonService, error) {
	owner, err := lookupOwningService(ctx, pid)
	if errors.Is(err, os.ErrNotExist) && (outsideService || !userManagerAvailable(ctx)) {
		return nil, nil
	}
	return owner, err
}

// serviceOwnsDaemon reports whether s manages the daemon at pid: the unit's
// main process, or a wrapper child of a unit that runs roborev.
func serviceOwnsDaemon(s *DaemonService, pid int) bool {
	return s != nil && (s.MainPID == pid || UnitRunsRoborev(s.Unit))
}

// lookupOwningService returns the service that manages the daemon at pid, or
// nil when it runs outside every service or below an unrelated one.
func lookupOwningService(ctx context.Context, pid int) (*DaemonService, error) {
	owner, err := FindDaemonService(ctx, pid)
	if err != nil || !serviceOwnsDaemon(owner, pid) {
		return nil, err
	}
	return owner, nil
}

// discoveredOutsideService reports whether a just-discovered daemon PID runs
// outside every user service. Callers read it before slow probes, while the
// PID is known to be alive.
func discoveredOutsideService(pid int) bool {
	unit, err := DaemonCgroupUnit(pid)
	return err == nil && unit == ""
}

func RecoverDaemon(info *daemonapi.RuntimeInfo, probeErr error, outsideService bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), DaemonStartTimeout)
	snapshot, snapshotErr := snapshotDaemonService(ctx, info.PID, outsideService)
	cancel()
	return recoverDaemonWithSnapshot(info, probeErr, snapshot, snapshotErr)
}

func recoverDaemonWithSnapshot(info *daemonapi.RuntimeInfo, probeErr error, snapshot *DaemonService, snapshotErr error) error {
	probeFailed := probeErr != nil
	if probeErr == nil && snapshotErr == nil && snapshot != nil {
		// Keeping a responsive daemon changes nothing, so it needs no lock.
		if reason := snapshot.keepReason(info.PID); reason != "" {
			fmt.Fprintf(cli.LifecycleOut, "Daemon recovery skipped; %s\n", reason)
			return nil
		}
	}
	release, err := acquireRecoveryLock(context.Background())
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRecoveryLock, err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), DaemonStartTimeout)
	defer cancel()
	current, err := findDaemonForStart(ctx)
	if err != nil {
		return fmt.Errorf("rediscover daemon: %w", err)
	}
	if current == nil && errors.Is(snapshotErr, os.ErrNotExist) {
		// The old PID disappeared before its owner could be captured.
		// A user service may still be waiting for RestartSec to elapse.
		current, err = backoff.Retry(ctx, func() (*daemonapi.RuntimeInfo, error) {
			candidate, err := findDaemonForStart(ctx)
			if err != nil {
				return nil, backoff.Permanent(err)
			}
			if candidate == nil {
				return nil, os.ErrNotExist
			}
			return candidate, nil
		}, backoff.WithBackOff(backoff.NewConstantBackOff(50*time.Millisecond)), backoff.WithMaxElapsedTime(0))
		if err != nil {
			return &ManagedRecoveryError{"unknown", fmt.Errorf("daemon ownership uncertain after PID %d disappeared: %w", info.PID, err)}
		}
	}
	responsive := current != nil
	if responsive && os.Getenv("ROBOREV_SKIP_VERSION_CHECK") == "1" {
		return nil
	}
	if responsive && current.PID == info.PID && probeErr != nil {
		// Discovery retains the runtime record's version. Confirm the live
		// version before reusing a daemon whose earlier probe failed.
		probe, err := ProbeDaemonForEnsure(current.Endpoint(), 2*time.Second)
		if daemonapi.IsDaemonAccessError(err) {
			return err
		}
		if err == nil && probe.Version == version.Version {
			return nil
		}
		if err != nil {
			responsive = false
			probeErr = err
		}
	}
	if responsive && current.PID != info.PID && current.Version == version.Version {
		return nil
	}
	if responsive {
		probeErr = nil
	} else {
		current = info
		if probeErr == nil {
			probeErr = os.ErrNotExist
		}
	}
	owner, err := lookupOwningService(ctx, current.PID)
	vanished := !responsive && errors.Is(err, os.ErrNotExist)
	if vanished {
		// The snapshot identifies the unit only when no daemon replaced this one.
		owner, err = snapshot, snapshotErr
	}
	if err != nil {
		if responsive {
			fmt.Fprintf(cli.LifecycleOut, "Daemon recovery skipped; %v\n", err)
			return nil
		}
		return err
	}
	if owner == nil {
		if err := StopDaemonRuntimes(ListAllRuntimes, DrainManagedDaemon, cli.LifecycleOut); err != nil && !errors.Is(err, ErrDaemonNotRunning) {
			return err
		}
		release()
		release = nil
		if unit, managed := ManagedDaemon(); managed {
			// The stopped daemon ran outside the service; let the service replace it.
			return awaitManagedDaemon(unit, ManagedDaemonWait)
		}
		return StartDaemonForEnsure()
	}
	fail := func(err error) error { return &ManagedRecoveryError{owner.Unit, err} }
	if responsive {
		if reason := owner.keepReason(current.PID); reason != "" {
			fmt.Fprintf(cli.LifecycleOut, "Daemon recovery skipped; %s\n", reason)
			return nil
		}
	} else {
		if owner.MainPID != current.PID {
			return fail(fmt.Errorf("service child requires attention: %w; run %s %s", probeErr, ServiceRestartCommand, owner.Unit))
		}
		same, err := owner.sameInstallation()
		if err != nil {
			return fail(fmt.Errorf("cannot confirm executable %s: %w", owner.Executable, err))
		}
		if !same {
			return fail(fmt.Errorf("installation %s requires attention: %w; run %s %s", owner.Executable, probeErr, ServiceRestartCommand, owner.Unit))
		}
		if err := owner.supported(); err != nil {
			return fail(err)
		}
		if probeFailed && !current.Stale() {
			cause := probeErr
			if !errors.Is(probeErr, kitdaemon.ErrDaemonUnreachable) {
				cause = fmt.Errorf("daemon is unresponsive: %w", probeErr)
			}
			return fail(fmt.Errorf("%w; run %s %s", cause, ServiceRestartCommand, owner.Unit))
		}
	}
	// Discovery can miss a daemon that later answers shutdown retries.
	// Persist pause before any drain or service start, or leave it alone.
	if PendingStartPause != nil && *PendingStartPause {
		if vanished {
			return fail(fmt.Errorf("pause queue before shutdown: daemon PID %d has exited; run %s %s, then retry roborev pause", current.PID, ServiceStartCommand, owner.Unit))
		}
		if err := PauseServiceBeforeRecovery(ctx, current, owner.Unit); err != nil {
			return fail(fmt.Errorf("pause queue before shutdown: %w", err))
		}
	}
	if !vanished {
		fmt.Fprintln(cli.LifecycleOut, "Waiting for daemon shutdown; no new reviews will start, and any running reviews will finish first...")
		if err := DrainManagedDaemon(current); err != nil {
			return fail(err)
		}
	}
	_, err = StartServiceReplacement(context.Background(), owner)
	return err
}

func StartServiceReplacement(ctx context.Context, owner *DaemonService) (*daemonapi.RuntimeInfo, error) {
	fail := func(err error) error { return &ManagedRecoveryError{owner.Unit, err} }
	// Reviews may take longer than startup. Give the replacement a fresh budget.
	readyCtx, readyCancel := context.WithTimeout(ctx, DaemonStartTimeout)
	defer readyCancel()
	// Start leaves a socket-activated replacement running.
	if err := StartDaemonService(readyCtx, owner.Unit); err != nil {
		return nil, fail(err)
	}
	info, err := awaitServiceReplacement(readyCtx, owner.Unit)
	if err != nil {
		return nil, fail(err)
	}
	return info, nil
}

// awaitServiceReplacement polls until a responsive daemon is the unit's main
// process. Unit startup can precede runtime publication.
func awaitServiceReplacement(ctx context.Context, unit string) (*daemonapi.RuntimeInfo, error) {
	return backoff.Retry(ctx, func() (*daemonapi.RuntimeInfo, error) {
		replacement, err := GetAnyRunningDaemonForStart(ctx)
		if err != nil {
			err = fmt.Errorf("replacement readiness: %w", err)
			if !errors.Is(err, os.ErrNotExist) {
				err = backoff.Permanent(err)
			}
			return nil, err
		}
		mainPID, err := ServiceMainPID(ctx, unit)
		if err != nil {
			return nil, backoff.Permanent(err)
		}
		if mainPID != replacement.PID {
			return nil, fmt.Errorf("replacement is outside service %s", unit)
		}
		return replacement, nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(50*time.Millisecond)),
		backoff.WithMaxElapsedTime(0))
}

// RestartService checks ownership before an explicit restart shuts down a daemon.
func RestartService(ctx context.Context, discover func() ([]*daemonapi.RuntimeInfo, error)) (owner *DaemonService, runtimes []*daemonapi.RuntimeInfo, release func(), err error) {
	release, err = acquireRecoveryLock(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: %w", ErrRecoveryLock, err)
	}
	defer func() {
		if err != nil || owner == nil {
			release()
			release = nil
		}
	}()
	runtimes, err = discover()
	if err != nil {
		return nil, nil, release, err
	}
	liveCount := 0
	for _, info := range runtimes {
		if info.PID <= 0 || info.Stale() {
			continue
		}
		liveCount++
		candidate, err := FindDaemonService(ctx, info.PID)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, release, fmt.Errorf("daemon exited during restart; run it again: %w", err)
		}
		if err != nil {
			var managed *ManagedRecoveryError
			if errors.As(err, &managed) && managed.Unit != "unknown" && !UnitRunsRoborev(managed.Unit) {
				// A failed lookup returns no owner, so it cannot tell this unit
				// from the terminal or agent session that started the daemon.
				continue
			}
			return nil, nil, release, err
		}
		if !serviceOwnsDaemon(candidate, info.PID) {
			continue
		}
		if reason := candidate.keepReason(info.PID); reason != "" {
			hint := fmt.Sprintf("run %s %s", ServiceRestartCommand, candidate.Unit)
			if strings.HasSuffix(reason, hint) {
				return nil, nil, release, errors.New(reason)
			}
			return nil, nil, release, fmt.Errorf("%s; %s", reason, hint)
		}
		owner = candidate
	}
	if liveCount > 1 && owner != nil {
		return nil, nil, release, fmt.Errorf("found %d live daemons including a service-owned daemon; stop the others or restart through each %s", liveCount, ServiceDescription)
	}
	return owner, runtimes, release, nil
}
