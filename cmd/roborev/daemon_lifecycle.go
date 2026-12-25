package main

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

	"github.com/cenkalti/backoff/v7"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/cmd/roborev/internal/processcheck"
	"go.kenn.io/roborev/internal/auth"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/daemonlog"
	"go.kenn.io/roborev/internal/procutil"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/version"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

// lifecycleOut keeps daemon diagnostics separate from command and protocol output.
var lifecycleOut io.Writer = os.Stderr

var (
	// Job waits poll at least every pollStartInterval; only stream reconnects back off to pollMaxInterval.
	pollStartInterval = 1 * time.Second
	pollMaxInterval   = 5 * time.Second

	// statusRequestTimeout bounds the status command's request - exposed for testing.
	statusRequestTimeout = 2 * time.Second

	// Update daemon restart controls - exposed for testing. The wait must
	// absorb slow Windows cold starts (antivirus rescans a freshly updated
	// binary) before reporting that manual intervention is needed.
	updateRestartWaitTimeout  = 10 * time.Second
	updateRestartPollInterval = 200 * time.Millisecond

	// Probe retry controls for ensureDaemon - exposed for testing. A single
	// failed probe must not trigger an unnecessary restart: the
	// daemon may be mid-startup or briefly too busy to answer.
	ensureProbeAttempts   = 3
	ensureProbeRetryDelay = 1 * time.Second
	probeDaemonForEnsure  = probeDaemonWithRetry
	fetchStatusForEnsure  = fetchDaemonStatus

	// daemonStartTimeout bounds how long startDaemon waits for a spawned
	// daemon to become ready. Database initialization can exceed the former
	// 15-second budget (SQLite alone permits a 30-second busy wait). Match the
	// slow-start budget in TestDaemonLifecycleEndToEnd.
	daemonStartTimeout          = 2 * time.Minute
	getAnyRunningDaemon         = daemon.GetAnyRunningDaemon
	getAnyRunningDaemonForStart = daemon.GetAnyRunningDaemonContext
	listAllRuntimes             = daemon.ListJudgedRuntimes
	cleanupZombieDaemons        = daemon.CleanupZombieDaemons
	isPIDAliveForUpdate         = processcheck.IsDaemonAlive
	startDaemonForEnsure        = startDaemon
	startDaemonDetached         = startDetachedDaemon
	stopDaemonForUpdate         = stopDaemon
	startUpdatedDaemon          = func(binDir string) (daemonLaunch, error) {
		workDir, err := daemonWorkingDir()
		if err != nil {
			return daemonLaunch{}, err
		}
		return spawnDaemon(context.Background(), detachedDaemonOptions{
			Executable: updatedRoborevBinary(binDir),
			Args:       []string{"daemon", "run"},
			Dir:        workDir,
			Env:        daemonSpawnEnv(os.Environ(), workDir),
		})
	}

	// setupSignalHandler allows tests to mock signal handling
	setupSignalHandler = func() (chan os.Signal, func()) {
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

type detachedDaemonOptions struct {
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

// probeDaemonWithRetry probes ep several times before reporting failure, so
// transient unresponsiveness does not escalate into a daemon restart.
func probeDaemonWithRetry(ep daemon.DaemonEndpoint, timeout time.Duration) (*daemon.PingInfo, error) {
	probe, err := backoff.Retry(context.Background(), func() (*daemon.PingInfo, error) {
		return daemon.ProbeDaemon(ep, timeout)
	}, backoff.WithBackOff(backoff.NewConstantBackOff(ensureProbeRetryDelay)),
		backoff.WithMaxTries(uint(ensureProbeAttempts)), backoff.WithMaxElapsedTime(0))
	if err != nil {
		return nil, backoff.AsRetryError(err).LastErr
	}
	return probe, nil
}

// ErrJobNotFound indicates a job ID was not found during polling
var ErrJobNotFound = fmt.Errorf("job not found")

// parsedServerEndpoint caches the validated endpoint from the --server flag.
// Set once by validateServerFlag, read by getDaemonEndpoint.
var parsedServerEndpoint *daemon.DaemonEndpoint

func defaultDaemonEndpoint() daemon.DaemonEndpoint {
	return daemon.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:7373"}
}

// fallbackDaemonEndpoint is used when no runtime record names a running
// daemon. It is only a guess, so clients keep auth_key off it over plain TCP.
func fallbackDaemonEndpoint() daemon.DaemonEndpoint {
	exe, err := os.Executable()
	if err == nil && procutil.ShouldRefuseAutoStartDaemon(exe) {
		return daemon.DaemonEndpoint{Network: "tcp", Address: "127.0.0.1:1"}.AsGuess()
	}
	return defaultDaemonEndpoint().AsGuess()
}

// validateServerFlag parses and validates the --server flag value.
// Called from PersistentPreRunE so invalid values fail fast.
func validateServerFlag() error {
	parsedServerEndpoint = nil
	if serverAddr == "" {
		return nil
	}
	ep, err := daemon.ParseEndpoint(serverAddr)
	if err != nil {
		return fmt.Errorf("invalid --server address %q: %w", serverAddr, err)
	}
	parsedServerEndpoint = &ep
	return nil
}

// getDaemonEndpoint returns the daemon endpoint from runtime file or config.
// An explicit --server flag takes precedence over auto-discovered daemons.
func getDaemonEndpoint() daemon.DaemonEndpoint {
	ep, err := resolveDaemonEndpoint()
	return ep.WithAccessError(err)
}

// resolveDaemonEndpoint selects the endpoint for this command. A non-nil
// error is a *daemonEndpointSelectionError; clients built from the returned
// endpoint fail with it before dialing.
func resolveDaemonEndpoint() (daemon.DaemonEndpoint, error) {
	endpoints, err := selectDaemonEndpoints()
	return endpoints[0], err
}

// selectDaemonEndpoints returns the selected endpoint first. After automatic
// discovery, every other endpoint the same live daemon publishes follows it.
// The result always has at least one endpoint, so callers can build a client
// that reports the selection error.
func selectDaemonEndpoints() ([]daemon.DaemonEndpoint, error) {
	// Explicit --server flag takes precedence over auto-discovery
	if serverAddr != "" {
		if parsedServerEndpoint != nil {
			return []daemon.DaemonEndpoint{*parsedServerEndpoint}, nil
		}
		ep, err := daemon.ParseEndpoint(serverAddr)
		if err != nil {
			return failedDaemonSelection(err)
		}
		return []daemon.DaemonEndpoint{ep}, nil
	}
	// No explicit flag: discover running daemon
	info, err := getAnyRunningDaemon()
	if err == nil {
		return info.Endpoints(), nil
	}
	// Client config errors can also wrap os.ErrNotExist, for example when
	// a configured TLS certificate is missing.
	if daemon.IsDaemonAccessError(err) || !errors.Is(err, os.ErrNotExist) {
		return failedDaemonSelection(err)
	}
	// The default port belongs to the host, not to this account. Do not send
	// requests there unless a runtime record or --server selected it.
	return failedDaemonSelection(ErrDaemonNotRunning)
}

// failedDaemonSelection pairs a selection failure with the fallback endpoint,
// whose clients report the failure instead of dialing.
func failedDaemonSelection(cause error) ([]daemon.DaemonEndpoint, error) {
	fallback := []daemon.DaemonEndpoint{fallbackDaemonEndpoint()}
	return fallback, &daemonEndpointSelectionError{cause: cause}
}

// errDaemonEndpointChanged means discovery selected a different endpoint than
// the URL a command saved earlier, usually because the daemon restarted.
var errDaemonEndpointChanged = errors.New("daemon endpoint changed")

// daemonEndpointSelectionError means no endpoint was selected for a request.
// Its cause is ErrDaemonNotRunning, errDaemonEndpointChanged, or a discovery
// failure such as an unreadable runtime directory or client config.
type daemonEndpointSelectionError struct {
	cause error
}

func (e *daemonEndpointSelectionError) Error() string { return e.cause.Error() }

func (e *daemonEndpointSelectionError) Unwrap() error { return e.cause }

// isRecoverableSelectionError reports whether starting or rediscovering the
// daemon can select a usable endpoint. Discovery failures need user action.
func isRecoverableSelectionError(err error) bool {
	return errors.Is(err, ErrDaemonNotRunning) || errors.Is(err, errDaemonEndpointChanged)
}

// getDaemonHTTPClientForURL pairs address-based helpers with the URL they use.
// Only endpoints the selected daemon publishes receive requests. Discovery may
// answer on the Unix socket after a command saved the same daemon's TCP URL,
// so either published endpoint is accepted. A URL saved before the daemon
// stopped or moved may name a port that another local account owns, so its
// client fails with a selection error before dialing.
func getDaemonHTTPClientForURL(baseURL string, timeout time.Duration) *http.Client {
	endpoints, selectionErr := selectDaemonEndpoints()
	for _, ep := range endpoints {
		if baseURL == ep.BaseURL() {
			return ep.WithAccessError(selectionErr).HTTPClient(timeout)
		}
	}
	if selectionErr == nil {
		changed := fmt.Errorf("%w from %s to %s",
			errDaemonEndpointChanged, baseURL, endpoints[0].BaseURL())
		selectionErr = &daemonEndpointSelectionError{cause: changed}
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

// isTransportError returns true if err indicates a transport-level failure
// (connection refused, timeout, DNS resolution, etc.) where the daemon is
// likely not reachable. Returns false for malformed URLs, TLS config errors,
// and other non-transport url.Error cases that deserve explicit reporting.
func isTransportError(err error) bool {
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

// registerRepo registers the checkout with the daemon so the CI poller and
// other components find it after a restart. The response says whether the
// checkout's commits can be reviewed; an empty or unreadable body reports no
// problem. The daemon probes review agents before answering, and several
// probes can run in turn, so the limit sits well above one probe's deadline.
func registerRepo(repoPath string) (daemon.RegisterRepoResponse, error) {
	var out daemon.RegisterRepoResponse
	body, err := json.Marshal(map[string]string{"repo_path": repoPath})
	if err != nil {
		return out, err
	}
	ep := getDaemonEndpoint()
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
		return daemon.RegisterRepoResponse{}, nil
	}
	return out, nil
}

// ensureDaemon checks if daemon is running, starts it if not.
// If daemon is running but has different version, restart it.
// Set ROBOREV_SKIP_VERSION_CHECK=1 to accept any daemon version without
// restarting (useful for development with go run).
func ensureDaemon() error { return ensureDaemonWith(false) }

func ensureDaemonForHook() error { return ignoreUpgradeDeferred(ensureDaemonWith(true)) }

// errUpgradeDeferred reports that a hook left an old daemon running because
// it was busy with reviews. The daemon still serves requests.
var errUpgradeDeferred = errors.New("daemon upgrade deferred")

func ignoreUpgradeDeferred(err error) error {
	if errors.Is(err, errUpgradeDeferred) {
		return nil
	}
	return err
}

func clientConfigHint() string {
	return "fix " + config.GlobalConfigPath() + ", or the auth key, TLS file, or environment variable named in the error, and try again"
}

func ensureDaemonWith(keepBusy bool) (err error) {
	defer func() {
		if err == nil {
			return
		}
		if exit, ok := errors.AsType[*exitError](err); ok && exit.code != 1 {
			return
		}
		hint := "start the local daemon with 'roborev daemon start', or run 'roborev doctor' to diagnose setup"
		if errors.Is(err, daemon.ErrClientConfig) {
			hint = clientConfigHint()
		} else if errors.Is(err, daemon.ErrDaemonAccessDenied) {
			hint = ""
		} else if serverAddr != "" {
			hint = "check the --server address and that daemon's availability, or omit --server to use the local daemon"
		}
		if exit, ok := errors.AsType[*exitError](err); ok && exit.hint != "" {
			hint = exit.hint
		}
		if _, ok := errors.AsType[*managedRecoveryError](err); ok {
			hint = ""
		}
		err = &exitError{code: 1, cause: err, kind: "daemon_unreachable", hint: hint}
	}()
	// An explicit endpoint is caller-managed. The command reports its request
	// error without discovering, starting, or restarting a local daemon.
	if serverAddr != "" {
		ep, err := daemon.ParseEndpoint(serverAddr)
		if err != nil {
			return invalidValue(fmt.Errorf("invalid --server address %q: %w", serverAddr, err))
		}
		_, err = daemon.ProbeDaemon(ep, 2*time.Second)
		return err
	}
	skipVersionCheck := os.Getenv("ROBOREV_SKIP_VERSION_CHECK") == "1"

	// First check runtime files for any running daemon
	info, discoveryErr := getAnyRunningDaemon()
	if discoveryErr != nil {
		if daemon.IsDaemonAccessError(discoveryErr) || !errors.Is(discoveryErr, os.ErrNotExist) {
			return discoveryErr
		}
	}
	if discoveryErr == nil {
		if !skipVersionCheck {
			// The probe can outlast the daemon, so read its cgroup first.
			outsideService := discoveredOutsideService(info.PID)
			probe, err := probeDaemonForEnsure(info.Endpoint(), 2*time.Second)
			if err != nil {
				if daemon.IsDaemonAccessError(err) {
					return fmt.Errorf("probe daemon: %w", err)
				}
				if verbose {
					fmt.Fprintf(lifecycleOut, "Daemon probe failed; checking service ownership...\n")
				}
				return recoverDaemon(info, err, outsideService)
			}
			daemonVersion := probe.Version
			if daemonVersion == "" {
				if verbose {
					fmt.Fprintf(lifecycleOut, "Daemon version unknown; checking service ownership...\n")
				}
				return recoverDaemon(info, nil, outsideService)
			}
			if daemonVersion != version.Version {
				if keepBusy {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					status, statusErr := fetchStatusForEnsure(ctx, info.Endpoint())
					cancel()
					if statusErr != nil {
						return errUpgradeDeferred
					}
					if status.RunningJobs > 0 {
						fmt.Fprintln(lifecycleOut, "Daemon upgrade deferred; reviews are running. Run roborev daemon restart to upgrade now.")
						return errUpgradeDeferred
					}
					// A review can start after this check; graceful shutdown waits for it.
				}
				if verbose {
					fmt.Fprintf(lifecycleOut, "Daemon version mismatch (daemon: %s, cli: %s); checking service ownership...\n", daemonVersion, version.Version)
				}
				return recoverDaemon(info, nil, outsideService)
			}
		}

		return nil
	}

	// Legacy pre-kit daemons are invisible to kit discovery because they do
	// not serve /api/ping, but they can still hold the default port and DB.
	// Cleanup uses only this data directory's runtime records. Never adopt
	// an unpublished daemon by probing the shared default loopback port.
	cleanupZombieDaemons(fallbackDaemonEndpoint())

	runtimes, err := liveDaemonRuntimes()
	if err != nil {
		return err
	}
	if keepBusy && len(runtimes) > 0 {
		// Recovery can wait minutes on the silent daemon, so a git hook leaves it alone.
		return fmt.Errorf("daemon (pid %d) is running but not answering; stop that process", runtimes[0].PID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), daemonStartTimeout)
	defer cancel()
	for _, info := range runtimes {
		outside := discoveredOutsideService(info.PID)
		owner, err := snapshotDaemonService(ctx, info.PID, outside)
		if err == nil && owner == nil {
			continue
		}
		return recoverDaemonWithSnapshot(info, kitdaemon.ErrDaemonUnreachable, owner, err)
	}

	if service, managed := managedDaemon(); managed {
		wait := managedDaemonWait
		if keepBusy {
			wait = 0 // git hooks: never hold up the commit
		}
		return awaitManagedDaemon(service, wait)
	}
	// Start daemon in background
	return startDaemonForEnsure()
}

// managedDaemonWait bounds how long a CLI call waits for a service-managed
// daemon. Measured: a launchd job's daemon (fresh data dir, Apple silicon
// Mac) answered 1.2s after launch. 10s leaves room for a slower start while
// capping how long a call can sit out a launchd ThrottleInterval (default
// 10s, often set higher), during which the job cannot start.
var managedDaemonWait = 10 * time.Second

var errManagedDaemonDown = errors.New("daemon is managed externally (daemon_managed or ROBOREV_NO_AUTOSTART) and is not running")

// managedDaemon reports whether a service manager owns the daemon, and the
// service unit to start when it is down.
func managedDaemon() (service string, managed bool) {
	if cfg, err := config.LoadGlobal(); err == nil {
		service, managed = cfg.DaemonServiceUnit, cfg.DaemonManaged
	}
	return service, managed || os.Getenv("ROBOREV_NO_AUTOSTART") == "1"
}

func daemonStartAdvice() (command, advice string) {
	if serverAddr != "" {
		return "", "check the --server address, or omit --server to use the local daemon"
	}
	service, managed := managedDaemon()
	if !managed {
		return "roborev daemon start", "run roborev daemon start"
	}
	return managedStartAdvice(serviceUnit(service))
}

func managedStartAdvice(unit string) (string, string) {
	if unit == "" {
		return "", "start the daemon through its service manager"
	}
	if strings.Trim(unit, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@._:/-") != "" {
		unit = daemon.ShellEscape(unit)
	}
	command := serviceStartCommand + " " + unit
	return command, "run " + command
}

func serviceUnit(service string) string {
	if runtime.GOOS == "darwin" && service != "" && !strings.Contains(service, "/") {
		return fmt.Sprintf("gui/%d/%s", os.Getuid(), service)
	}
	return service
}

// launchctl kickstart can block while throttled, so it shares the wait's deadline.
func awaitManagedDaemon(service string, wait time.Duration) error {
	unit := serviceUnit(service)
	_, hint := managedStartAdvice(unit)
	if pendingStartPause != nil && *pendingStartPause {
		// The service starts its daemon unpaused, so its workers could claim
		// queued jobs before the pause request lands.
		hint += ", then retry roborev pause"
		return &exitError{code: 1, cause: errManagedDaemonDown, kind: "daemon_unreachable", hint: hint}
	}
	// ensureDaemon callers pass no context yet; the wait is bounded here.
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if unit != "" && wait > 0 {
		_ = startDaemonService(ctx, unit)
	}
	for {
		if _, err := getAnyRunningDaemon(); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return &exitError{code: 1, cause: errManagedDaemonDown, kind: "daemon_unreachable", hint: hint}
}

func liveDaemonRuntimes() ([]*daemon.RuntimeInfo, error) {
	runtimes, err := listAllRuntimes()
	if err != nil {
		return nil, err
	}
	var live []*daemon.RuntimeInfo
	for _, info := range runtimes {
		if info.Stale() {
			continue
		}
		live = append(live, info)
	}
	return live, nil
}

func startDaemon() error {
	if verbose {
		fmt.Fprintln(lifecycleOut, "Starting daemon...")
	}

	var launch daemonLaunch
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
		Store: daemon.RuntimeStore(),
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
			if pendingStartPause != nil {
				args = append(args, fmt.Sprintf("--queue-paused=%t", *pendingStartPause))
			}
			workDir, err := daemonWorkingDir()
			if err != nil {
				return err
			}
			launch, err = spawnDaemon(ctx, detachedDaemonOptions{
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
					return launch.failure(fmt.Errorf("daemon exited during startup: %w", childExit))
				case <-ctx.Done():
					return ctx.Err()
				case <-progress.C:
					fmt.Fprintf(lifecycleOut, "Still waiting for daemon startup (%s elapsed; timeout %s).%s\n",
						time.Since(started).Round(time.Second), daemonStartTimeout,
						launch.latestMessage())
				case <-time.After(50 * time.Millisecond):
				}
			}
		},
	}
	if _, _, err := manager.Ensure(startupCtx, daemonStartTimeout); err != nil {
		if childExit != nil && errors.Is(err, context.Canceled) {
			err = launch.failure(fmt.Errorf("daemon exited during startup: %w", childExit))
		}
		if errors.Is(err, context.DeadlineExceeded) && launch.logPath != "" {
			// A child that has logged no error is slow, and its latest
			// message says how far it got. A logged error joins the first line.
			var summary string
			if reason := launch.startupError(); reason != "" {
				err = fmt.Errorf("%w: %s", err, reason)
				summary = "\nStartup log: " + launch.logPath
			} else {
				summary = launch.latestMessage()
			}
			return withHint(fmt.Errorf("failed to start daemon: %w\nDaemon did not become ready within %s; it may still be initializing.%s",
				err, daemonStartTimeout, summary),
				"inspect the startup log, then run 'roborev doctor' or 'roborev daemon status' before retrying")
		}
		return withHint(fmt.Errorf("failed to start daemon: %w", err), "inspect the startup log and run 'roborev doctor' or 'roborev daemon status' before retrying")
	}
	return nil
}

// daemonLaunch locates what one spawned daemon writes to the startup log.
type daemonLaunch struct {
	logPath string
	offset  int64 // the log's size before the daemon started
}

// spawnDaemon starts a detached daemon with its output appended to the startup logs.
func spawnDaemon(ctx context.Context, opts detachedDaemonOptions) (daemonLaunch, error) {
	stdout, stderr, closeLogs, err := openDetachedDaemonLogs()
	if err != nil {
		return daemonLaunch{}, err
	}
	defer closeLogs()
	offset, err := stderr.Seek(0, io.SeekEnd)
	if err != nil {
		return daemonLaunch{}, fmt.Errorf("locate daemon startup log: %w", err)
	}
	opts.Stdout, opts.Stderr = stdout, stderr
	if err := startDaemonDetached(ctx, opts); err != nil {
		return daemonLaunch{}, err
	}
	return daemonLaunch{logPath: stderr.Name(), offset: offset}, nil
}

// startupError returns the error the daemon logged, or "" when it logged none.
func (l daemonLaunch) startupError() string {
	// An unreadable log yields no reason; callers still name the log.
	reason, _ := kitdaemon.StartupError(l.logPath, l.offset)
	return strings.TrimPrefix(reason, "Error: ")
}

// failure adds the daemon's logged error and the log path to err. The reason
// joins the first line, which is all the hook warning and doctor show. With no
// logged error, such as after a panic, the latest message stands in.
func (l daemonLaunch) failure(err error) error {
	if reason := l.startupError(); reason != "" {
		return fmt.Errorf("%w: %s\nStartup log: %s", err, reason, l.logPath)
	}
	return fmt.Errorf("%w%s", err, l.latestMessage())
}

// latestMessage reports the startup log's last line from this launch.
func (l daemonLaunch) latestMessage() string {
	summary := "\nStartup log: " + l.logPath
	file, err := os.Open(l.logPath)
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

// stoppedDaemonLog returns the startup log to name when the local daemon is not
// running, or "" when there is none or a service manager holds the daemon's log.
func stoppedDaemonLog() string {
	if _, managed := managedDaemon(); managed || serverAddr != "" {
		return ""
	}
	path := daemonStderrLogPath()
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

func findDaemonForStart(ctx context.Context) (*daemon.RuntimeInfo, error) {
	info, err := getAnyRunningDaemonForStart(ctx)
	if errors.Is(err, os.ErrNotExist) && !daemon.IsDaemonAccessError(err) {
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

func daemonStderrLogPath() string {
	return filepath.Join(config.DataDir(), "logs", "daemon.stderr.log")
}

func openDetachedDaemonLogs() (*os.File, *os.File, func(), error) {
	stderrPath := daemonStderrLogPath()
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

// stopDaemon stops any running daemons.
// Returns ErrDaemonNotRunning if no daemon runtime files are found.
func stopDaemon() error {
	return stopDaemonRuntimes(listAllRuntimes, daemon.KillDaemon, os.Stderr)
}

const daemonShutdownWaitMessage = "Waiting for daemon shutdown; no new reviews will start, and any running reviews will finish first..."

func stopDaemonRuntimes(list func() ([]*daemon.RuntimeInfo, error), drain func(*daemon.RuntimeInfo) error, out io.Writer) error {
	return stopDaemonRuntimesWithMessage(list, drain, out, daemonShutdownWaitMessage)
}

func stopDaemonRuntimesWithMessage(list func() ([]*daemon.RuntimeInfo, error), drain func(*daemon.RuntimeInfo) error, out io.Writer, message string) error {
	runtimes, err := list()
	if err != nil {
		// Check if it's just a "not exist" type error
		if os.IsNotExist(err) {
			return ErrDaemonNotRunning
		}
		// Propagate other errors (permission, IO, etc.)
		return fmt.Errorf("failed to list daemon runtimes: %w", err)
	}
	return stopDaemonSnapshotWithMessage(runtimes, drain, out, message)
}

func stopDaemonSnapshotWithMessage(runtimes []*daemon.RuntimeInfo, drain func(*daemon.RuntimeInfo) error, out io.Writer, message string) error {
	if len(runtimes) == 0 {
		return ErrDaemonNotRunning
	}

	// Kill all found daemons, track failures
	var lastErr error
	for _, info := range runtimes {
		fmt.Fprintln(out, message)
		if err := drain(info); err != nil {
			lastErr = fmt.Errorf("failed to stop daemon (pid %d): %w", info.PID, err)
			if errors.Is(err, daemon.ErrDaemonAccessDenied) {
				lastErr = fmt.Errorf("%w; restore the daemon's startup auth_key or stop PID %d manually", lastErr, info.PID)
			}
		}
	}

	return lastErr
}
