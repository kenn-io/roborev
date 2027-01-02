// Package lifecycle selects the daemon a command talks to, and starts, stops and
// recovers it, directly or through the service manager that owns it.
package lifecycle

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/cenkalti/backoff/v7"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/internal/auth"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/daemonlog"
	"go.kenn.io/roborev/internal/procutil"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/version"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

var (
	// Job waits poll at least every PollStartInterval; only stream reconnects back off to PollMaxInterval.
	PollStartInterval = 1 * time.Second
	PollMaxInterval   = 5 * time.Second

	// StatusRequestTimeout bounds the status command's request - exposed for testing.
	StatusRequestTimeout = 2 * time.Second

	// Update daemon restart controls - exposed for testing. The wait must
	// absorb slow Windows cold starts (antivirus rescans a freshly updated
	// binary) before reporting that manual intervention is needed.
	UpdateRestartWaitTimeout  = 10 * time.Second
	UpdateRestartPollInterval = 200 * time.Millisecond

	// Probe retry controls for EnsureDaemon - exposed for testing. A single
	// failed probe must not trigger an unnecessary restart: the
	// daemon may be mid-startup or briefly too busy to answer.
	ensureProbeAttempts   = 3
	EnsureProbeRetryDelay = 1 * time.Second
	ProbeDaemonForEnsure  = ProbeDaemonWithRetry
	FetchStatusForEnsure  = FetchDaemonStatus

	// DaemonStartTimeout bounds how long StartDaemon waits for a spawned
	// daemon to become ready. Database initialization can exceed the former
	// 15-second budget (SQLite alone permits a 30-second busy wait). Match the
	// slow-start budget in TestDaemonLifecycleEndToEnd.
	DaemonStartTimeout          = 2 * time.Minute
	GetAnyRunningDaemon         = daemonapi.GetAnyRunningDaemon
	GetAnyRunningDaemonForStart = daemonapi.GetAnyRunningDaemonContext
	ListAllRuntimes             = daemonapi.ListJudgedRuntimes
	CleanupZombieDaemons        = daemonapi.CleanupZombieDaemons
	RuntimeStale                = (*daemonapi.RuntimeInfo).Stale
	StartDaemonForEnsure        = StartDaemon
	StartDaemonDetached         = StartDetachedDaemon
	StopDaemonForUpdate         = StopDaemon
	StartUpdatedDaemon          = func(binDir string) (DaemonLaunch, error) {
		workDir, err := daemonWorkingDir()
		if err != nil {
			return DaemonLaunch{}, err
		}
		return SpawnDaemon(context.Background(), DetachedDaemonOptions{
			Executable: UpdatedRoborevBinary(binDir),
			Args:       []string{"daemon", "run"},
			Dir:        workDir,
			Env:        daemonSpawnEnv(os.Environ(), workDir),
		})
	}

	// SetupSignalHandler allows tests to mock signal handling
	SetupSignalHandler = func() (chan os.Signal, func()) {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt)
		if runtime.GOOS != "windows" {
			// SIGTERM is not available on Windows
			signal.Notify(sigCh, os.Signal(syscall.Signal(15))) // SIGTERM
		}
		return sigCh, func() { signal.Stop(sigCh) }
	}
)

// ErrDaemonNotRunning indicates no responsive daemon runtime was found.
var ErrDaemonNotRunning = errors.New("no responsive daemon found")

type DetachedDaemonOptions struct {
	Executable      string
	Args            []string
	Dir             string
	Env             []string
	Stdout          io.Writer
	Stderr          io.Writer
	RefuseEphemeral bool
	Exited          func(error)
}

// daemonWorkingDir returns an existing absolute directory for a daemon process
// to run in so it does not hold an open working-directory handle to the
// caller's repository or worktree (which blocks deletion on Windows).
func daemonWorkingDir() (string, error) {
	dataDir := config.DataDir()
	if !filepath.IsAbs(dataDir) && os.Getenv("ROBOREV_DATA_DIR") == "" {
		// config.DataDir() falls back to relative ".roborev" only when both
		// ROBOREV_DATA_DIR and UserHomeDir are unavailable. Avoid changing
		// cwd into it, which would make the child resolve ".roborev" twice.
		return "", nil
	}
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", fmt.Errorf("resolve daemon working directory: %w", err)
	}
	if err := os.MkdirAll(absDataDir, 0o700); err != nil {
		return "", fmt.Errorf("create daemon working directory: %w", err)
	}
	return absDataDir, nil
}

// daemonSpawnEnv strips git repo-context variables and resolves a relative
// ROBOREV_DATA_DIR to absDataDir so a daemon started with cmd.Dir set to
// absDataDir still resolves config.DataDir() to the same directory.
func daemonSpawnEnv(env []string, absDataDir string) []string {
	filtered := procutil.FilterGitEnv(env)
	if absDataDir == "" {
		return filtered
	}
	for i, entry := range filtered {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || !isDataDirEnvKey(key) {
			continue
		}
		if val != "" && !filepath.IsAbs(val) {
			filtered[i] = key + "=" + absDataDir
		}
	}
	return filtered
}

func isDataDirEnvKey(key string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(key, "ROBOREV_DATA_DIR")
	}
	return key == "ROBOREV_DATA_DIR"
}

// ProbeDaemonWithRetry probes ep several times before reporting failure, so
// transient unresponsiveness does not escalate into a daemon restart.
func ProbeDaemonWithRetry(ep daemonapi.DaemonEndpoint, timeout time.Duration) (*daemonapi.PingInfo, error) {
	probe, err := backoff.Retry(context.Background(), func() (*daemonapi.PingInfo, error) {
		return daemonapi.ProbeDaemon(ep, timeout)
	}, backoff.WithBackOff(backoff.NewConstantBackOff(EnsureProbeRetryDelay)),
		backoff.WithMaxTries(uint(ensureProbeAttempts)), backoff.WithMaxElapsedTime(0))
	if err != nil {
		return nil, backoff.AsRetryError(err).LastErr
	}
	return probe, nil
}

// ErrJobNotFound indicates a job ID was not found during polling
var ErrJobNotFound = fmt.Errorf("job not found")

// ParsedServerEndpoint caches the validated endpoint from the --server flag.
// Set once by ValidateServerFlag, read by GetDaemonEndpoint.
var ParsedServerEndpoint *daemonapi.DaemonEndpoint

func DefaultDaemonEndpoint() daemonapi.DaemonEndpoint {
	return daemonapi.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7373"}
}

// fallbackDaemonEndpoint is used when no runtime record names a running
// daemon. It is only a guess, so clients keep auth_key off it over plain TCP.
func fallbackDaemonEndpoint() daemonapi.DaemonEndpoint {
	exe, err := os.Executable()
	if err == nil && procutil.ShouldRefuseAutoStartDaemon(exe) {
		return daemonapi.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}.AsGuess()
	}
	return DefaultDaemonEndpoint().AsGuess()
}

// ValidateServerFlag parses and validates the --server flag value.
// Called from PersistentPreRunE so invalid values fail fast.
func ValidateServerFlag() error {
	ParsedServerEndpoint = nil
	if ServerAddr == "" {
		return nil
	}
	ep, err := daemonapi.ParseEndpoint(ServerAddr)
	if err != nil {
		return fmt.Errorf("invalid --server address %q: %w", ServerAddr, err)
	}
	ParsedServerEndpoint = &ep
	return nil
}

// GetDaemonEndpoint returns the daemon endpoint from runtime file or config.
// An explicit --server flag takes precedence over auto-discovered daemons.
func GetDaemonEndpoint() daemonapi.DaemonEndpoint {
	ep, err := ResolveDaemonEndpoint()
	return ep.WithAccessError(err)
}

// ResolveDaemonEndpoint selects the endpoint for this command. A non-nil
// error is a *DaemonEndpointSelectionError; clients built from the returned
// endpoint fail with it before dialing.
func ResolveDaemonEndpoint() (daemonapi.DaemonEndpoint, error) {
	endpoints, err := selectDaemonEndpoints()
	return endpoints[0], err
}

// selectDaemonEndpoints returns the selected endpoint first. After automatic
// discovery, every other endpoint the same live daemon publishes follows it.
// The result always has at least one endpoint, so callers can build a client
// that reports the selection error.
func selectDaemonEndpoints() ([]daemonapi.DaemonEndpoint, error) {
	// Explicit --server flag takes precedence over auto-discovery
	if ServerAddr != "" {
		if ParsedServerEndpoint != nil {
			return []daemonapi.DaemonEndpoint{*ParsedServerEndpoint}, nil
		}
		ep, err := daemonapi.ParseEndpoint(ServerAddr)
		if err != nil {
			return failedDaemonSelection(err)
		}
		return []daemonapi.DaemonEndpoint{ep}, nil
	}
	// No explicit flag: discover running daemon
	info, err := GetAnyRunningDaemon()
	if err == nil {
		return info.Endpoints(), nil
	}
	// Client config errors can also wrap os.ErrNotExist, for example when
	// a configured TLS certificate is missing.
	if daemonapi.IsDaemonAccessError(err) || !errors.Is(err, os.ErrNotExist) {
		return failedDaemonSelection(err)
	}
	// The default port belongs to the host, not to this account. Do not send
	// requests there unless a runtime record or --server selected it.
	return failedDaemonSelection(ErrDaemonNotRunning)
}

// failedDaemonSelection pairs a selection failure with the fallback endpoint,
// whose clients report the failure instead of dialing.
func failedDaemonSelection(cause error) ([]daemonapi.DaemonEndpoint, error) {
	fallback := []daemonapi.DaemonEndpoint{fallbackDaemonEndpoint()}
	return fallback, &DaemonEndpointSelectionError{cause: cause}
}

// ErrDaemonEndpointChanged means discovery selected a different endpoint than
// the URL a command saved earlier, usually because the daemon restarted.
var ErrDaemonEndpointChanged = errors.New("daemon endpoint changed")

// DaemonEndpointSelectionError means no endpoint was selected for a request.
// Its cause is ErrDaemonNotRunning, ErrDaemonEndpointChanged, or a discovery
// failure such as an unreadable runtime directory or client config.
type DaemonEndpointSelectionError struct {
	cause error
}

func (e *DaemonEndpointSelectionError) Error() string { return e.cause.Error() }

func (e *DaemonEndpointSelectionError) Unwrap() error { return e.cause }

// IsRecoverableSelectionError reports whether starting or rediscovering the
// daemon can select a usable endpoint. Discovery failures need user action.
func IsRecoverableSelectionError(err error) bool {
	return errors.Is(err, ErrDaemonNotRunning) || errors.Is(err, ErrDaemonEndpointChanged)
}

// GetDaemonHTTPClientForURL pairs address-based helpers with the URL they use.
// Only endpoints the selected daemon publishes receive requests. Discovery may
// answer on the Unix socket after a command saved the same daemon's TCP URL,
// so either published endpoint is accepted. A URL saved before the daemon
// stopped or moved may name a port that another local account owns, so its
// client fails with a selection error before dialing.
func GetDaemonHTTPClientForURL(baseURL string, timeout time.Duration) *http.Client {
	endpoints, selectionErr := selectDaemonEndpoints()
	for _, ep := range endpoints {
		if baseURL == ep.BaseURL() {
			return ep.WithAccessError(selectionErr).HTTPClient(timeout)
		}
	}
	if selectionErr == nil {
		changed := fmt.Errorf("%w from %s to %s",
			ErrDaemonEndpointChanged, baseURL, endpoints[0].BaseURL())
		selectionErr = &DaemonEndpointSelectionError{cause: changed}
	}
	return auth.HTTPClient(baseURL, &http.Client{Timeout: timeout}, func() (string, error) {
		return "", selectionErr
	})
}

// registerRepoError is a server-side error from the register endpoint
// (daemon reachable but returned non-200). Distinguished from connection
// errors so callers can report appropriately.
type registerRepoError struct {
	StatusCode int
	Body       string
}

func (e *registerRepoError) Error() string {
	return fmt.Sprintf("server returned %d: %s", e.StatusCode, e.Body)
}

// IsTransportError returns true if err indicates a transport-level failure
// (connection refused, timeout, DNS resolution, etc.) where the daemon is
// likely not reachable. Returns false for malformed URLs, TLS config errors,
// and other non-transport url.Error cases that deserve explicit reporting.
func IsTransportError(err error) bool {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return false
	}
	// Check if the underlying error is a net-level transport failure
	if _, ok := errors.AsType[*net.OpError](urlErr.Err); ok {
		return true
	}
	// Also catch net.Error (timeout interface) that isn't wrapped in OpError
	var netErr net.Error
	return errors.As(urlErr.Err, &netErr)
}

// RegisterRepo registers the checkout with the daemon so the CI poller and
// other components find it after a restart. The response says whether the
// checkout's commits can be reviewed; an empty or unreadable body reports no
// problem. The daemon probes review agents before answering, and several
// probes can run in turn, so the limit sits well above one probe's deadline.
func RegisterRepo(repoPath string) (daemonapi.RegisterRepoResponse, error) {
	var out daemonapi.RegisterRepoResponse
	body, err := json.Marshal(map[string]string{"repo_path": repoPath})
	if err != nil {
		return out, err
	}
	ep := GetDaemonEndpoint()
	resp, err := ep.APIClient(time.Minute).RegisterRepoRaw(context.Background(), nil, roborevclient.WithBody(body))
	if err != nil {
		return out, err // connection error (*url.Error wrapping net.Error)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		return out, &registerRepoError{StatusCode: resp.StatusCode, Body: string(msg)}
	}
	if err := json.UnmarshalRead(resp.Body, &out); err != nil {
		return daemonapi.RegisterRepoResponse{}, nil
	}
	return out, nil
}

// EnsureDaemon checks if daemon is running, starts it if not.
// If daemon is running but has different version, restart it.
// Set ROBOREV_SKIP_VERSION_CHECK=1 to accept any daemon version without
// restarting (useful for development with go run).
func EnsureDaemon() error { return EnsureDaemonWith(false) }

func EnsureDaemonForHook() error { return ignoreUpgradeDeferred(EnsureDaemonWith(true)) }

// ErrUpgradeDeferred reports that a hook left an old daemon running because
// it was busy with reviews. The daemon still serves requests.
var ErrUpgradeDeferred = errors.New("daemon upgrade deferred")

func ignoreUpgradeDeferred(err error) error {
	if errors.Is(err, ErrUpgradeDeferred) {
		return nil
	}
	return err
}

func ClientConfigHint() string {
	return "fix " + config.GlobalConfigPath() + ", or the auth key, TLS file, or environment variable named in the error, and try again"
}

func EnsureDaemonWith(keepBusy bool) (err error) {
	defer func() {
		if err == nil {
			return
		}
		if exit, ok := errors.AsType[*cli.ExitError](err); ok && exit.Code != 1 {
			return
		}
		hint := "start the local daemon with 'roborev daemon start', or run 'roborev doctor' to diagnose setup"
		if errors.Is(err, daemonapi.ErrClientConfig) {
			hint = ClientConfigHint()
		} else if errors.Is(err, daemonapi.ErrDaemonAccessDenied) {
			hint = ""
		} else if ServerAddr != "" {
			hint = "check the --server address and that daemon's availability, or omit --server to use the local daemon"
		}
		if exit, ok := errors.AsType[*cli.ExitError](err); ok && exit.Hint != "" {
			hint = exit.Hint
		}
		if _, ok := errors.AsType[*ManagedRecoveryError](err); ok {
			hint = ""
		}
		err = &cli.ExitError{Code: 1, Cause: err, Kind: "daemon_unreachable", Hint: hint}
	}()
	// An explicit endpoint is caller-managed. The command reports its request
	// error without discovering, starting, or restarting a local daemon.
	if ServerAddr != "" {
		ep, err := daemonapi.ParseEndpoint(ServerAddr)
		if err != nil {
			return cli.InvalidValue(fmt.Errorf("invalid --server address %q: %w", ServerAddr, err))
		}
		_, err = daemonapi.ProbeDaemon(ep, 2*time.Second)
		return err
	}
	skipVersionCheck := os.Getenv("ROBOREV_SKIP_VERSION_CHECK") == "1"

	// First check runtime files for any running daemon
	info, discoveryErr := GetAnyRunningDaemon()
	if discoveryErr != nil {
		if daemonapi.IsDaemonAccessError(discoveryErr) || !errors.Is(discoveryErr, os.ErrNotExist) {
			return discoveryErr
		}
	}
	if discoveryErr == nil {
		if !skipVersionCheck {
			// The probe can outlast the daemon, so read its cgroup first.
			outsideService := discoveredOutsideService(info.PID)
			probe, err := ProbeDaemonForEnsure(info.Endpoint(), 2*time.Second)
			if err != nil {
				if daemonapi.IsDaemonAccessError(err) {
					return fmt.Errorf("probe daemon: %w", err)
				}
				if cli.Verbose {
					fmt.Fprintf(cli.LifecycleOut, "Daemon probe failed; checking service ownership...\n")
				}
				return RecoverDaemon(info, err, outsideService)
			}
			daemonVersion := probe.Version
			if daemonVersion == "" {
				if cli.Verbose {
					fmt.Fprintf(cli.LifecycleOut, "Daemon version unknown; checking service ownership...\n")
				}
				return RecoverDaemon(info, nil, outsideService)
			}
			if daemonVersion != version.Version {
				if keepBusy {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					status, statusErr := FetchStatusForEnsure(ctx, info.Endpoint())
					cancel()
					if statusErr != nil {
						return ErrUpgradeDeferred
					}
					if status.RunningJobs > 0 {
						fmt.Fprintln(cli.LifecycleOut, "Daemon upgrade deferred; reviews are running. Run roborev daemon restart to upgrade now.")
						return ErrUpgradeDeferred
					}
					// A review can start after this check; graceful shutdown waits for it.
				}
				if cli.Verbose {
					fmt.Fprintf(cli.LifecycleOut, "Daemon version mismatch (daemon: %s, cli: %s); checking service ownership...\n", daemonVersion, version.Version)
				}
				return RecoverDaemon(info, nil, outsideService)
			}
		}

		return nil
	}

	// Legacy pre-kit daemons are invisible to kit discovery because they do
	// not serve /api/ping, but they can still hold the default port and DB.
	// Cleanup uses only this data directory's runtime records. Never adopt
	// an unpublished daemon by probing the shared default loopback port.
	CleanupZombieDaemons()

	runtimes, err := LiveDaemonRuntimes()
	if err != nil {
		return err
	}
	if keepBusy && len(runtimes) > 0 {
		// Recovery can wait minutes on the silent daemon, so a git hook leaves it alone.
		return fmt.Errorf("daemon (pid %d) is running but not answering; stop that process", runtimes[0].PID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), DaemonStartTimeout)
	defer cancel()
	for _, info := range runtimes {
		outside := discoveredOutsideService(info.PID)
		owner, err := snapshotDaemonService(ctx, info.PID, outside)
		if err == nil && owner == nil {
			continue
		}
		return recoverDaemonWithSnapshot(info, kitdaemon.ErrDaemonUnreachable, owner, err)
	}

	if service, managed := ManagedDaemon(); managed {
		wait := ManagedDaemonWait
		if keepBusy {
			wait = 0 // git hooks: never hold up the commit
		}
		return awaitManagedDaemon(service, wait)
	}
	// Start daemon in background
	return StartDaemonForEnsure()
}

// ManagedDaemonWait bounds how long a CLI call waits for a service-managed
// daemon. Measured: a launchd job's daemon (fresh data dir, Apple silicon
// Mac) answered 1.2s after launch. 10s leaves room for a slower start while
// capping how long a call can sit out a launchd ThrottleInterval (default
// 10s, often set higher), during which the job cannot start.
var ManagedDaemonWait = 10 * time.Second

var ErrManagedDaemonDown = errors.New("daemon is managed externally (daemon_managed or ROBOREV_NO_AUTOSTART) and is not running")

// ManagedDaemon reports whether a service manager owns the daemon, and the
// service unit to start when it is down.
func ManagedDaemon() (service string, managed bool) {
	if cfg, err := config.LoadGlobal(); err == nil {
		service, managed = cfg.DaemonServiceUnit, cfg.DaemonManaged
	}
	return service, managed || os.Getenv("ROBOREV_NO_AUTOSTART") == "1"
}

func DaemonStartAdvice() (command, advice string) {
	if ServerAddr != "" {
		return "", "check the --server address, or omit --server to use the local daemon"
	}
	service, managed := ManagedDaemon()
	if !managed {
		return "roborev daemon start", "run roborev daemon start"
	}
	return managedStartAdvice(ServiceUnit(service))
}

func managedStartAdvice(unit string) (string, string) {
	if unit == "" {
		return "", "start the daemon through its service manager"
	}
	if strings.Trim(unit, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@._:/-") != "" {
		unit = daemonapi.ShellEscape(unit)
	}
	command := ServiceStartCommand + " " + unit
	return command, "run " + command
}

func ServiceUnit(service string) string {
	if runtime.GOOS == "darwin" && service != "" && !strings.Contains(service, "/") {
		return fmt.Sprintf("gui/%d/%s", os.Getuid(), service)
	}
	return service
}

// launchctl kickstart can block while throttled, so it shares the wait's deadline.
func awaitManagedDaemon(service string, wait time.Duration) error {
	unit := ServiceUnit(service)
	_, hint := managedStartAdvice(unit)
	if PendingStartPause != nil && *PendingStartPause {
		// The service starts its daemon unpaused, so its workers could claim
		// queued jobs before the pause request lands.
		hint += ", then retry roborev pause"
		return &cli.ExitError{Code: 1, Cause: ErrManagedDaemonDown, Kind: "daemon_unreachable", Hint: hint}
	}
	if PendingStartSyncRecoveryHold {
		// The service starts its daemon without --sync-recovery-hold, so an
		// immediate background push or worker claim could act on restored backup
		// rows before recovery pulls newer history from PostgreSQL.
		return &cli.ExitError{
			Code:  1,
			Cause: ErrManagedDaemonDown,
			Kind:  "daemon_unreachable",
			Hint:  "start the daemon with 'roborev daemon run --sync-recovery-hold', then run 'roborev sync recover'",
		}
	}
	// EnsureDaemon callers pass no context yet; the wait is bounded here.
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if unit != "" && wait > 0 {
		_ = StartDaemonService(ctx, unit)
	}
	for {
		if _, err := GetAnyRunningDaemon(); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return &cli.ExitError{Code: 1, Cause: ErrManagedDaemonDown, Kind: "daemon_unreachable", Hint: hint}
}

func LiveDaemonRuntimes() ([]*daemonapi.RuntimeInfo, error) {
	runtimes, err := ListAllRuntimes()
	if err != nil {
		return nil, err
	}
	var live []*daemonapi.RuntimeInfo
	for _, info := range runtimes {
		if RuntimeStale(info) {
			continue
		}
		live = append(live, info)
	}
	return live, nil
}

func StartDaemon() error {
	if cli.Verbose {
		fmt.Fprintln(cli.LifecycleOut, "Starting daemon...")
	}

	var launch DaemonLaunch
	// The launcher reports exactly one exit. Buffer it so a ready daemon can
	// outlive this caller without blocking its eventual exit callback.
	exited := make(chan error, 1)
	var childExit error
	startupCtx, cancelStartup := context.WithCancel(context.Background())
	defer cancelStartup()
	recordExit := func(err error) {
		if err == nil {
			err = errors.New("daemon exited before becoming ready")
		}
		childExit = err
	}
	manager := kitdaemon.Manager{
		Store: daemonapi.RuntimeStore(),
		FindFunc: func(ctx context.Context) (kitdaemon.RuntimeRecord, kitdaemon.PingInfo, bool, error) {
			info, err := findDaemonForStart(ctx)
			if err != nil {
				return kitdaemon.RuntimeRecord{}, kitdaemon.PingInfo{}, false, err
			}
			if info == nil {
				select {
				case exitErr := <-exited:
					recordExit(exitErr)
				default:
				}
				if childExit != nil {
					// A replacement can publish readiness while the exited child
					// loses the runtime lock. Recheck before canceling the manager.
					info, err = findDaemonForStart(ctx)
					if err != nil {
						return kitdaemon.RuntimeRecord{}, kitdaemon.PingInfo{}, false, err
					}
					if info == nil {
						owned, ownerErr := daemonStartupContenderExists()
						if ownerErr != nil {
							return kitdaemon.RuntimeRecord{}, kitdaemon.PingInfo{}, false,
								fmt.Errorf("check competing daemon state: %w", ownerErr)
						}
						if owned {
							// A losing child can exit while the winning daemon is still
							// initializing. Keep the manager polling until it publishes
							// readiness or releases the database lock.
							return kitdaemon.RuntimeRecord{}, kitdaemon.PingInfo{}, false, nil
						}
						cancelStartup()
						return kitdaemon.RuntimeRecord{}, kitdaemon.PingInfo{}, false, childExit
					}
				}
				if info == nil {
					return kitdaemon.RuntimeRecord{}, kitdaemon.PingInfo{}, false, nil
				}
			}
			return kitdaemon.RuntimeRecord{
				PID: info.PID, Network: info.Network, Address: info.Address,
				Service: info.Service, Version: info.Version,
			}, kitdaemon.PingInfo{OK: true, PID: info.PID, Service: info.Service, Version: info.Version}, true, nil
		},
		Start: func(ctx context.Context) error {
			exe, err := os.Executable()
			if err != nil {
				return fmt.Errorf("failed to find executable: %w", err)
			}
			args := []string{"daemon", "run"}
			if PendingStartPause != nil {
				args = append(args, fmt.Sprintf("--queue-paused=%t", *PendingStartPause))
			}
			if PendingStartSyncRecoveryHold {
				args = append(args, "--sync-recovery-hold")
			}
			workDir, err := daemonWorkingDir()
			if err != nil {
				return err
			}
			launch, err = SpawnDaemon(ctx, DetachedDaemonOptions{
				Executable:      exe,
				Args:            args,
				Dir:             workDir,
				Env:             daemonSpawnEnv(os.Environ(), workDir),
				RefuseEphemeral: os.Getenv("ROBOREV_TEST_ALLOW_AUTOSTART") != "1",
				Exited:          func(err error) { exited <- err },
			})
			if err != nil {
				return err
			}
			started := time.Now()
			progress := time.NewTicker(15 * time.Second)
			defer progress.Stop()

			for {
				ready, err := findDaemonForStart(ctx)
				if err != nil {
					return err
				}
				if ready != nil {
					return nil
				}
				select {
				case exitErr := <-exited:
					recordExit(exitErr)
					// Another starter can win the runtime lock while this child exits.
					ready, err := findDaemonForStart(ctx)
					if err != nil {
						return err
					}
					if ready != nil {
						return nil
					}
					owned, ownerErr := daemonStartupContenderExists()
					if ownerErr != nil {
						return fmt.Errorf("check competing daemon state: %w", ownerErr)
					}
					if owned {
						// Let Manager.Ensure use its existing startup timeout while
						// the database owner finishes initializing.
						return nil
					}
					return launch.Failure(fmt.Errorf("daemon exited during startup: %w", childExit))
				case <-ctx.Done():
					return ctx.Err()
				case <-progress.C:
					fmt.Fprintf(cli.LifecycleOut, "Still waiting for daemon startup (%s elapsed; timeout %s).%s\n",
						time.Since(started).Round(time.Second), DaemonStartTimeout,
						launch.latestMessage())
				case <-time.After(50 * time.Millisecond):
				}
			}
		},
	}
	if _, _, err := manager.Ensure(startupCtx, DaemonStartTimeout); err != nil {
		if childExit != nil && errors.Is(err, context.Canceled) {
			err = launch.Failure(fmt.Errorf("daemon exited during startup: %w", childExit))
		}
		if errors.Is(err, context.DeadlineExceeded) && launch.LogPath != "" {
			// A child that has logged no error is slow, and its latest
			// message says how far it got. A logged error joins the first line.
			var summary string
			if reason := launch.startupError(); reason != "" {
				err = fmt.Errorf("%w: %s", err, reason)
				summary = "\nStartup log: " + launch.LogPath
			} else {
				summary = launch.latestMessage()
			}
			return cli.WithHint(fmt.Errorf("failed to start daemon: %w\nDaemon did not become ready within %s; it may still be initializing.%s",
				err, DaemonStartTimeout, summary),
				"inspect the startup log, then run 'roborev doctor' or 'roborev daemon status' before retrying")
		}
		return cli.WithHint(fmt.Errorf("failed to start daemon: %w", err), "inspect the startup log and run 'roborev doctor' or 'roborev daemon status' before retrying")
	}
	return nil
}

// DaemonLaunch locates what one spawned daemon writes to the startup log.
type DaemonLaunch struct {
	LogPath string
	offset  int64 // the log's size before the daemon started
}

// SpawnDaemon starts a detached daemon with its output appended to the startup logs.
func SpawnDaemon(ctx context.Context, opts DetachedDaemonOptions) (DaemonLaunch, error) {
	stdout, stderr, closeLogs, err := openDetachedDaemonLogs()
	if err != nil {
		return DaemonLaunch{}, err
	}
	defer closeLogs()
	offset, err := stderr.Seek(0, io.SeekEnd)
	if err != nil {
		return DaemonLaunch{}, fmt.Errorf("locate daemon startup log: %w", err)
	}
	opts.Stdout, opts.Stderr = stdout, stderr
	if err := StartDaemonDetached(ctx, opts); err != nil {
		return DaemonLaunch{}, err
	}
	return DaemonLaunch{LogPath: stderr.Name(), offset: offset}, nil
}

// startupError returns the error the daemon logged, or "" when it logged none.
func (l DaemonLaunch) startupError() string {
	// An unreadable log yields no reason; callers still name the log.
	reason, _ := kitdaemon.StartupError(l.LogPath, l.offset)
	return strings.TrimPrefix(reason, "Error: ")
}

// Failure adds the daemon's logged error and the log path to err. The reason
// joins the first line, which is all the hook warning and doctor show. With no
// logged error, such as after a panic, the latest message stands in.
func (l DaemonLaunch) Failure(err error) error {
	if reason := l.startupError(); reason != "" {
		return fmt.Errorf("%w: %s\nStartup log: %s", err, reason, l.LogPath)
	}
	return fmt.Errorf("%w%s", err, l.latestMessage())
}

// latestMessage reports the startup log's last line from this launch.
func (l DaemonLaunch) latestMessage() string {
	summary := "\nStartup log: " + l.LogPath
	file, err := os.Open(l.LogPath)
	if err != nil {
		return summary
	}
	defer file.Close()
	if _, err := file.Seek(l.offset, io.SeekStart); err != nil {
		return summary
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return summary
	}
	if last := strings.TrimSpace(string(data)); last != "" {
		summary += "\nLatest startup message: " + last[strings.LastIndexByte(last, '\n')+1:]
	}
	return summary
}

// StoppedDaemonLog returns the startup log to name when the local daemon is not
// running, or "" when there is none or a service manager holds the daemon's log.
func StoppedDaemonLog() string {
	if _, managed := ManagedDaemon(); managed || ServerAddr != "" {
		return ""
	}
	path := DaemonStderrLogPath()
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

func findDaemonForStart(ctx context.Context) (*daemonapi.RuntimeInfo, error) {
	info, err := GetAnyRunningDaemonForStart(ctx)
	if errors.Is(err, os.ErrNotExist) && !daemonapi.IsDaemonAccessError(err) {
		return nil, nil
	}
	return info, err
}

// daemonStartupContenderExists reports whether a competing daemon holds a
// startup lock. Legacy daemons cannot publish current readiness, so their
// runtime records must not prolong the wait after a replacement exits.
func daemonStartupContenderExists() (bool, error) {
	// Logging starts before database setup, so check it first. Probing the
	// database lock while another daemon owns the log lock could temporarily
	// take ownership away from that daemon before it reaches database setup.
	owned, err := daemonlog.OwnerExists(config.DataDir())
	if err != nil || owned {
		return owned, err
	}
	return daemonDatabaseOwnerExists(storage.DefaultDBPath())
}

func DaemonStderrLogPath() string {
	return filepath.Join(config.DataDir(), "logs", "daemon.stderr.log")
}

func openDetachedDaemonLogs() (*os.File, *os.File, func(), error) {
	stderrPath := DaemonStderrLogPath()
	logDir := filepath.Dir(stderrPath)
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return nil, nil, nil, fmt.Errorf("create daemon log directory: %w", err)
	}
	stdout, err := os.OpenFile(filepath.Join(logDir, "daemon.stdout.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open daemon stdout log: %w", err)
	}
	stderr, err := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		_ = stdout.Close()
		return nil, nil, nil, fmt.Errorf("open daemon stderr log: %w", err)
	}
	closeLogs := func() {
		_ = stdout.Close()
		_ = stderr.Close()
	}
	return stdout, stderr, closeLogs, nil
}

// StopDaemon stops any running daemons.
// Returns ErrDaemonNotRunning if no daemon runtime files are found.
func StopDaemon() error {
	return StopDaemonRuntimes(ListAllRuntimes, daemonapi.KillDaemon, os.Stderr)
}

const DaemonShutdownWaitMessage = "Waiting for daemon shutdown; no new reviews will start, and any running reviews will finish first..."

func StopDaemonRuntimes(list func() ([]*daemonapi.RuntimeInfo, error), drain func(*daemonapi.RuntimeInfo) error, out io.Writer) error {
	return StopDaemonRuntimesWithMessage(list, drain, out, DaemonShutdownWaitMessage)
}

func StopDaemonRuntimesWithMessage(list func() ([]*daemonapi.RuntimeInfo, error), drain func(*daemonapi.RuntimeInfo) error, out io.Writer, message string) error {
	runtimes, err := list()
	if err != nil {
		// Check if it's just a "not exist" type error
		if os.IsNotExist(err) {
			return ErrDaemonNotRunning
		}
		// Propagate other errors (permission, IO, etc.)
		return fmt.Errorf("failed to list daemon runtimes: %w", err)
	}
	return StopDaemonSnapshotWithMessage(runtimes, drain, out, message)
}

func StopDaemonSnapshotWithMessage(runtimes []*daemonapi.RuntimeInfo, drain func(*daemonapi.RuntimeInfo) error, out io.Writer, message string) error {
	if len(runtimes) == 0 {
		return ErrDaemonNotRunning
	}

	// Kill all found daemons, track failures
	var lastErr error
	for _, info := range runtimes {
		fmt.Fprintln(out, message)
		if err := drain(info); err != nil {
			lastErr = fmt.Errorf("failed to stop daemon (pid %d): %w", info.PID, err)
			if errors.Is(err, daemonapi.ErrDaemonAccessDenied) {
				lastErr = fmt.Errorf("%w; restore the daemon's startup auth_key or stop PID %d manually", lastErr, info.PID)
			}
		}
	}

	return lastErr
}

var ServerAddr string

// PendingStartPause carries queue-pause intent into the daemon run arguments.
// Only the new daemon persists the flag, before workers can claim jobs.
var PendingStartPause *bool

// PendingStartSyncRecoveryHold asks a cold-started local daemon to persist
// sync_recovery_hold in SQLite before workers or background sync start so
// 'roborev sync recover' can pull from PostgreSQL first.
var PendingStartSyncRecoveryHold bool

func UpdatedRoborevBinary(binDir string) string {
	newBinary := filepath.Join(binDir, "roborev")
	if runtime.GOOS == "windows" {
		newBinary += ".exe"
	}
	return newBinary
}

func NewUpdateAPI(endpoint daemonapi.DaemonEndpoint) (*roborevclient.Client, error) {
	return roborevclient.NewWithHTTPClient(
		endpoint.BaseURL(), endpoint.HTTPClient(5*time.Second),
	)
}

func FetchDaemonStatus(
	ctx context.Context, endpoint daemonapi.DaemonEndpoint,
) (*generated.DaemonStatus, error) {
	api, err := NewUpdateAPI(endpoint)
	if err != nil {
		return nil, err
	}
	resp, err := api.GetStatusWithResponse(ctx)
	if err != nil {
		return nil, fmt.Errorf("read daemon status: %w", err)
	}
	if resp == nil || resp.JSON200 == nil {
		return nil, errors.New("read daemon status: empty response")
	}
	return resp.JSON200, nil
}
