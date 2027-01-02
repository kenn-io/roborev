// Package service holds the commands that run, restart, update and inspect the daemon.
package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/spf13/cobra"
	"go.kenn.io/kit/secretref"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/daemonlog"
	"go.kenn.io/roborev/internal/procutil"
	"go.kenn.io/roborev/internal/searchdoc"
	"go.kenn.io/roborev/internal/searchindex"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/pgsync"
	"go.kenn.io/roborev/internal/telemetry"
	"go.kenn.io/roborev/internal/version"
)

var (
	daemonEnsure   = lifecycle.EnsureDaemon
	daemonRunning  = lifecycle.GetAnyRunningDaemon
	daemonStop     = lifecycle.StopDaemon
	daemonDiscover = uiRuntimeInfo
)

var openDaemonSearch = newDaemonSearch

type daemonSearch struct {
	path       string
	index      *searchindex.Index
	service    *searchindex.Service
	reconciler *searchindex.Reconciler
	closeOnce  sync.Once
	closeErr   error
}

func newDaemonTelemetry(owner *lifecycle.DaemonDatabaseOwner, opts telemetry.Options) *telemetry.Reporter {
	opts.Version = version.Version
	opts.DailyClaimsPath = telemetry.DailyClaimsPath(owner.Path)
	return telemetry.NewReporterOrDisabled(opts)
}

func newDaemonSearch(db *storage.DB, dbPath string, cfg *config.Config) (*daemonSearch, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate daemon config: %w", err)
	}

	var embedder searchindex.Embedder
	reconcilerConfig := searchindex.ReconcilerConfig{}
	if embeddings := cfg.Search.Embeddings; embeddings != nil && embeddings.Enabled() {
		// Config loading already rejected a malformed key, so an error here
		// means the configured source has no key. Search then stays
		// lexical-only and reports why; an endpoint with no key configured is
		// called without authentication.
		credential, credentialErr := embeddings.ResolveAPIKey()
		client, err := searchindex.NewEmbeddings(*embeddings, credential.Value, searchdoc.RecipeVersion)
		if err != nil {
			return nil, err
		}
		reconcilerConfig.CredentialSource = embeddingKeySource(embeddings.APIKey)
		legacyEnv, legacyNote := cfg.SearchEmbeddingsLegacyAPIKeyEnv()
		if legacyNote != "" && embeddings.APIKey.IsZero() {
			reconcilerConfig.CredentialReason = legacyNote
		} else if credentialErr != nil {
			reason := "no embedding API key (" +
				strings.TrimPrefix(credentialErr.Error(), "embed api_key: secretref: ") + ")"
			if legacyEnv != "" && embeddings.APIKey.Env == legacyEnv {
				reason += fmt.Sprintf("; search.embeddings.api_key_env is deprecated, use api_key = { env = %q }", legacyEnv)
			}
			reconcilerConfig.CredentialReason = reason
		} else {
			embedder = client
		}
	}

	path := searchindex.PathFor(dbPath)
	index := searchindex.New(path)
	reconciler := searchindex.NewReconciler(db, index, embedder, reconcilerConfig)
	service := searchindex.NewService(db, index, embedder, reconciler)
	return &daemonSearch{
		path: path, index: index, service: service, reconciler: reconciler,
	}, nil
}

// embeddingKeySource names where the embedding key comes from, without the
// key itself: "inline", "env:NAME", "file:PATH", or "" when none is set.
func embeddingKeySource(ref secretref.Ref) string {
	switch {
	case ref.Env != "":
		return "env:" + strings.TrimSpace(ref.Env)
	case ref.File != "":
		return "file:" + strings.TrimSpace(ref.File)
	case ref.Value != "":
		return "inline"
	default:
		return ""
	}
}

func logGlobalConfigDiagnostics(path string, cfg *config.Config) {
	for _, w := range cfg.DeprecationWarnings() {
		log.Printf("Warning: %s", w)
	}
	filtered := cli.IgnoredGlobalKeys(path, cfg)
	if len(filtered) > 0 {
		log.Printf("Warning: unknown key(s) in %s are ignored: %s", path, strings.Join(filtered, ", "))
	}
}

func (s *daemonSearch) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.index.Close()
	})
	return s.closeErr
}

type daemonLifecycle interface {
	Start(context.Context) error
	Stop() error
}

type searchCloser interface {
	Close() error
}

func runDaemonWithSearch(
	ctx context.Context, server daemonLifecycle, search searchCloser,
) error {
	startErr := server.Start(ctx)
	stopErr := server.Stop()
	closeErr := search.Close()
	return errors.Join(startErr, stopErr, closeErr)
}

var interruptDaemon = daemonapi.InterruptDaemon

func DaemonCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Manage the roborev daemon",
	}

	var startSyncRecoveryHold bool
	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Start the daemon",
		RunE: func(cmd *cobra.Command, args []string) error {
			if startSyncRecoveryHold {
				if info, err := daemonRunning(); err == nil && info != nil {
					return fmt.Errorf("daemon is already running (pid %d); stop it before restoring a backup, or run 'roborev sync recover' on the running daemon", info.PID)
				}
				lifecycle.PendingStartSyncRecoveryHold = true
				defer func() { lifecycle.PendingStartSyncRecoveryHold = false }()
			}
			if err := daemonEnsure(); err != nil {
				return err
			}
			writeDaemonLifecycleResult("Daemon started")
			return nil
		},
	}
	startCmd.Flags().BoolVar(&startSyncRecoveryHold, "sync-recovery-hold", false, "start with PostgreSQL sync, local mutations, and job processing held until 'roborev sync recover' finishes")
	cmd.AddCommand(startCmd)

	cmd.AddCommand(&cobra.Command{
		Use:   "stop",
		Short: "Stop the daemon",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := daemonStop(); errors.Is(err, lifecycle.ErrDaemonNotRunning) {
				fmt.Println("Daemon was not running")
				return nil
			} else if err != nil {
				return err
			}
			fmt.Println("Daemon stopped")
			return nil
		},
	})

	var runningPolicy string
	restartCmd := &cobra.Command{
		Use:   "restart [flags]",
		Short: "Restart the daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if runningPolicy != "wait" && runningPolicy != "interrupt" {
				return fmt.Errorf("invalid --running value %q (use wait or interrupt)", runningPolicy)
			}
			var owner *lifecycle.DaemonService
			var runtimes []*daemonapi.RuntimeInfo
			stop := daemonStop
			drain := lifecycle.DrainManagedDaemon
			message := lifecycle.DaemonShutdownWaitMessage
			if runningPolicy == "interrupt" {
				drain = interruptDaemon
				message = "Interrupting running jobs and waiting for daemon shutdown..."
				stop = func() error {
					return lifecycle.StopDaemonRuntimesWithMessage(lifecycle.ListAllRuntimes, drain, os.Stderr, message)
				}
			}
			var release func()
			if lifecycle.RestartThroughService {
				var err error
				owner, runtimes, release, err = lifecycle.RestartService(cmd.Context(), lifecycle.ListAllRuntimes)
				if err != nil {
					return err
				}
				if release != nil {
					defer release()
				}
				stop = func() error {
					return lifecycle.StopDaemonSnapshotWithMessage(runtimes, drain, os.Stderr, message)
				}
			}
			wasRunning := true
			if err := stop(); errors.Is(err, lifecycle.ErrDaemonNotRunning) {
				wasRunning = false
			} else if err != nil {
				return err
			}
			if owner != nil {
				if _, err := lifecycle.StartServiceReplacement(cmd.Context(), owner); err != nil {
					return err
				}
			} else if err := daemonEnsure(); err != nil {
				return err
			}
			if wasRunning {
				writeDaemonLifecycleResult("Daemon restarted")
			} else {
				writeDaemonLifecycleResult("Daemon started (was not running)")
			}
			return nil
		},
	}
	restartCmd.Flags().StringVar(&runningPolicy, "running", "wait", "how to handle running jobs: wait or interrupt")
	cmd.AddCommand(restartCmd)

	cmd.AddCommand(StatusCmd())
	cmd.AddCommand(daemonRunCmd())

	return cmd
}

func writeDaemonLifecycleResult(message string) {
	fmt.Println(message)
	fmt.Printf("Web UI: %s\n", displayWebUI(discoverWebUI(daemonDiscover)))
	cli.ShowPromo()
}

// webUIStatus describes the daemon's browser UI: either a reachable URL, or
// the daemon-published reason the listener is not running.
type webUIStatus struct {
	url            string
	disabledReason string
}

func discoverWebUI(discover func() (*daemonapi.RuntimeInfo, error)) webUIStatus {
	runtimeInfo, err := discover()
	if err != nil || runtimeInfo == nil {
		return webUIStatus{}
	}
	if runtimeInfo.WebOrigin == "" {
		return webUIStatus{disabledReason: runtimeInfo.WebDisabledReason}
	}
	webURL, err := browserRootURL(runtimeInfo.WebOrigin, runtimeInfo.WebBasePath)
	if err != nil {
		return webUIStatus{}
	}
	return webUIStatus{url: webURL}
}

func displayWebUI(status webUIStatus) string {
	if status.url != "" {
		return status.url
	}
	switch status.disabledReason {
	case daemonapi.WebDisabledReasonMissingAssets:
		return "disabled (this build has no embedded web assets; reinstall from an official release)"
	case daemonapi.WebDisabledReasonConfig:
		return "disabled ([web] enabled = false)"
	}
	return "unavailable"
}

var killDaemonWithAuth = daemonapi.KillDaemonWithAuth

// daemonRunCmd runs the daemon in the foreground (used by "daemon start" internally)
func daemonRunCmd() *cobra.Command {
	var (
		dbPath           string
		configPath       string
		addr             string
		workers          int
		webDevOrigin     string
		queuePaused      bool
		syncRecoveryHold bool
	)

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the daemon in foreground",
		Long:  "Run the daemon in the foreground. Usually invoked by 'daemon start' in the background.",
		RunE: func(cmd *cobra.Command, args []string) (runErr error) {
			// Defense-in-depth: clear git repo-context env vars that hooks may set.
			// The spawn sites (StartDaemon, upgrade) filter these out, but
			// clear them here too in case the daemon is started manually.
			for _, e := range os.Environ() {
				if procutil.IsGitRepoEnvKey(e) {
					key, _, _ := strings.Cut(e, "=")
					os.Unsetenv(key)
				}
			}

			// Resolve relative paths before switching working directory away
			// from the caller's directory (for example, a git worktree).
			if err := resolveDaemonStartupPaths(&dbPath, &configPath); err != nil {
				return err
			}
			// Defense-in-depth: switch into the data directory before loading
			// or validating config so manually started daemons do not hold a
			// worktree handle on Windows and all relative config paths resolve
			// from one consistent working directory across validation, runtime,
			// and reloads. Restoring on return keeps in-process tests from
			// being left in a deleted temporary directory.
			restoreDir, chdirErr := enterDaemonWorkingDir(config.DataDir())
			if restoreDir != nil {
				defer restoreDir()
			}

			// An explicitly selected config must exist; never silently start an
			// unauthenticated daemon because its credential file is missing.
			if cmd.Flags().Changed("config") {
				if _, err := os.Stat(configPath); err != nil {
					return fmt.Errorf("failed to read daemon config: %w", err)
				}
			}
			cfg, err := config.LoadGlobalFrom(configPath)
			if err != nil {
				return cli.WithHint(fmt.Errorf("failed to load config from %s: %w", configPath, err), "fix "+configPath+" and try again")
			}
			if addr != "" {
				cfg.ServerAddr = addr
			}
			if workers > 0 {
				cfg.MaxWorkers = workers
			}
			if err := cfg.Validate(); err != nil {
				return fmt.Errorf("validate daemon config: %w", err)
			}
			if syncRecoveryHold {
				if !cfg.Sync.Enabled {
					return fmt.Errorf("--sync-recovery-hold requires PostgreSQL sync to be enabled ([sync].enabled = true)")
				}
				pgURL, err := cfg.Sync.PostgresURLExpanded()
				if err != nil {
					return fmt.Errorf("--sync-recovery-hold: resolve postgres_url: %w", err)
				}
				if strings.TrimSpace(pgURL) == "" {
					return fmt.Errorf("--sync-recovery-hold requires [sync].postgres_url to be configured")
				}
			}
			if err := cfg.ResolveAuthKey(); err != nil {
				return fmt.Errorf("resolve auth_key: %w", err)
			}
			if cfg.AutoDesignReview.Enabled || cfg.AutoDesignReview.HookEnabled {
				globalHeuristics := config.ResolveGlobalAutoDesignHeuristics(cfg)
				if err := globalHeuristics.Validate(); err != nil {
					return fmt.Errorf("invalid [auto_design_review] config in %s: %w", configPath, err)
				}
			}
			preparedStartup, err := daemon.PrepareStartup(cfg)
			if err != nil {
				return fmt.Errorf("prepare daemon startup: %w", err)
			}
			defer func() { runErr = errors.Join(runErr, preparedStartup.Close()) }()
			if err := lifecycle.CheckDaemonDatabasePath(dbPath); err != nil {
				return fmt.Errorf("check database path: %w", err)
			}
			clientAuth := config.ClientAuth{Key: cfg.EffectiveAuthKey(), TLS: cfg.DaemonTLS}
			if err := lifecycle.TakeOverUnmanagedDaemons(cmd.Context(), func(info *daemonapi.RuntimeInfo) error {
				return killDaemonWithAuth(info, clientAuth)
			}); err != nil {
				return err
			}

			closeLogs, err := daemonlog.Setup(config.DataDir(), os.Stderr, daemonlog.MaxBytes)
			if err != nil {
				return err
			}
			defer func() { runErr = errors.Join(runErr, closeLogs()) }()
			if chdirErr != nil {
				log.Printf("Warning: could not change daemon working directory to %s: %v", config.DataDir(), chdirErr)
			}
			log.Printf("Starting roborev daemon (version %s)...", version.Version)
			lifecycle.ExtendDaemonPATH()

			// Silently clean up old roborevd binary if it exists (consolidated into roborev)
			if exePath, err := os.Executable(); err == nil {
				oldDaemonPath := filepath.Join(filepath.Dir(exePath), "roborevd")
				if runtime.GOOS == "windows" {
					oldDaemonPath += ".exe"
				}
				os.Remove(oldDaemonPath) // Ignore errors silently
			}

			logGlobalConfigDiagnostics(configPath, cfg)

			if runtime.GOOS == "windows" && cfg.AgentMemoryMaxMB > 0 {
				log.Printf("agent_memory_max_mb is set but has no effect on Windows")
			}

			// Establish database ownership before opening or migrating SQLite.
			owner, err := lifecycle.LockDaemonDatabase(dbPath)
			if err != nil {
				return err
			}
			defer owner.Close()

			// Open database
			db, err := storage.Open(dbPath)
			if err != nil {
				return fmt.Errorf("failed to open database: %w", err)
			}
			defer db.Close()
			if cmd.Flags().Changed("queue-paused") {
				if err := db.SetQueuePaused(queuePaused); err != nil {
					return fmt.Errorf("persist initial queue pause state: %w", err)
				}
			}
			if syncRecoveryHold {
				if err := db.SetSyncRecoveryHold(cmd.Context(), true); err != nil {
					return fmt.Errorf("persist sync recovery hold: %w", err)
				}
			}
			log.Printf("Database: %s", dbPath)

			search, err := openDaemonSearch(db, dbPath, cfg)
			if err != nil {
				return err
			}
			log.Printf("Search database: %s", search.path)

			telemetryReporter := newDaemonTelemetry(owner, telemetry.Options{
				Database: db,
			})
			defer telemetryReporter.Close()

			// Start sync worker if enabled
			var syncWorker *pgsync.SyncWorker
			if cfg.Sync.Enabled {
				// Validate sync config
				warnings := cfg.Sync.Validate()
				for _, w := range warnings {
					log.Printf("Sync warning: %s", w)
				}

				// Backfill machine IDs on existing rows
				if err := pgsync.BackfillSourceMachineID(db); err != nil {
					log.Printf("Warning: failed to backfill source_machine_id: %v", err)
				}

				// Backfill repo identities from git remotes
				if count, err := pgsync.BackfillRepoIdentities(db); err != nil {
					log.Printf("Warning: failed to backfill repo identities: %v", err)
				} else if count > 0 {
					log.Printf("Backfilled %d repo identities from git remotes", count)
				}

				syncWorker = pgsync.NewSyncWorker(db, cfg.Sync)
				search.reconciler.ShareVectors(syncWorker)
				syncWorker.SetAfterReviewPush(search.reconciler.ReviewsPushed)
			}

			// Create context for config watcher
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Create and start server
			var serverOptions []daemon.ServerOption
			serverOptions = append(serverOptions, daemon.WithPreparedStartup(preparedStartup))
			if webDevOrigin != "" {
				serverOptions = append(serverOptions, daemon.WithWebDevelopmentOrigin(webDevOrigin))
			}
			serverOptions = append(serverOptions, daemon.WithSearch(search.service, search.reconciler))
			if workers > 0 {
				serverOptions = append(serverOptions, daemon.WithPinnedMaxWorkers(workers))
			}
			server := daemon.NewServer(db, cfg, configPath, serverOptions...)
			server.SetTelemetry(telemetryReporter)
			if syncWorker != nil {
				server.SetSyncWorker(syncWorker)
				if err := syncWorker.Start(); err != nil {
					log.Printf("Warning: failed to start sync worker: %v", err)
				} else {
					log.Printf("Sync worker started (interval: %s)", cfg.Sync.Interval)
				}
			}

			ciPoller := cipoll.NewCIPoller(db, server.ConfigWatcher(), server.Broadcaster())
			server.SetCIPoller(ciPoller)
			if cfg.CI.Enabled {
				if err := ciPoller.Start(); err != nil {
					log.Printf("Warning: failed to start CI poller: %v", err)
				} else {
					interval := cfg.CI.PollInterval
					if interval == "" {
						interval = "5m"
					}
					log.Printf("CI poller started (interval: %s, repos: %v)", interval, cfg.CI.Repos)
				}
			}

			// Handle shutdown signals
			sigCh, stopSignals := lifecycle.SetupSignalHandler()
			defer stopSignals()

			go func() {
				select {
				case sig := <-sigCh:
					log.Printf("Received signal %v, shutting down...", sig)
					if sig == os.Interrupt {
						interruptRunningJobs(ctx, server)
					}
				case <-server.ShutdownRequested():
					log.Printf("Shutdown requested via API, shutting down...")
				case <-cmd.Context().Done():
					log.Printf("Context cancelled, shutting down...")
				}

				cancel() // Cancel context to stop config watcher
				stopDaemonWithRetry(server.Stop, time.Second)
				// Note: Don't call os.Exit here - let server.Start() return naturally
				// after Stop() is called. This allows proper cleanup and testability.
			}()

			// Start blocks until HTTP serving stops. Join Stop before returning so
			// the process cannot exit while workers are still finalizing.
			return runDaemonWithSearch(ctx, server, search)
		},
	}

	cmd.Flags().StringVar(&dbPath, "db", storage.DefaultDBPath(), "path to sqlite database")
	cmd.Flags().StringVar(&configPath, "config", config.GlobalConfigPath(), "path to config file")
	cmd.Flags().StringVar(&addr, "addr", "", "server address (overrides config)")
	cmd.Flags().IntVar(&workers, "workers", 0, "number of workers (overrides config)")
	cmd.Flags().BoolVar(&queuePaused, "queue-paused", false, "initial queue pause state before workers start")
	_ = cmd.Flags().MarkHidden("queue-paused")
	cmd.Flags().BoolVar(&syncRecoveryHold, "sync-recovery-hold", false, "start with PostgreSQL sync, local mutations, and job processing held until 'roborev sync recover' finishes")
	cmd.Flags().StringVar(&webDevOrigin, "web-dev-origin", "", "exact loopback origin for web development")
	if err := cmd.Flags().MarkHidden("web-dev-origin"); err != nil {
		panic(err)
	}

	return cmd
}

func resolveDaemonStartupPaths(dbPath, configPath *string) error {
	if rawDataDir := os.Getenv("ROBOREV_DATA_DIR"); rawDataDir != "" && !filepath.IsAbs(rawDataDir) {
		absDataDir, err := filepath.Abs(rawDataDir)
		if err != nil {
			return fmt.Errorf("resolve ROBOREV_DATA_DIR: %w", err)
		}
		if err := os.Setenv("ROBOREV_DATA_DIR", absDataDir); err != nil {
			return fmt.Errorf("set ROBOREV_DATA_DIR: %w", err)
		}
	}
	if dbPath != nil && *dbPath != "" && !filepath.IsAbs(*dbPath) {
		absDBPath, err := filepath.Abs(*dbPath)
		if err != nil {
			return fmt.Errorf("resolve database path: %w", err)
		}
		*dbPath = absDBPath
	}
	if configPath != nil && *configPath != "" && !filepath.IsAbs(*configPath) {
		absConfigPath, err := filepath.Abs(*configPath)
		if err != nil {
			return fmt.Errorf("resolve config path: %w", err)
		}
		*configPath = absConfigPath
	}
	return nil
}

// enterDaemonWorkingDir switches the daemon process's working directory to dir
// so a manually started daemon does not keep the caller's repository or
// worktree locked on Windows. It returns a cleanup function that restores the
// previous working directory if it still exists.
func enterDaemonWorkingDir(dir string) (func(), error) {
	if !filepath.IsAbs(dir) {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	origDir, origErr := os.Getwd()
	if origErr == nil {
		if origInfo, err1 := os.Stat(origDir); err1 == nil {
			if targetInfo, err2 := os.Stat(dir); err2 == nil && os.SameFile(origInfo, targetInfo) {
				return nil, nil
			}
		}
	}
	if err := os.Chdir(dir); err != nil {
		return nil, err
	}
	if origErr != nil {
		return nil, nil
	}
	return func() {
		_ = os.Chdir(origDir)
	}, nil
}

func stopDaemonWithRetry(stop func() error, retryDelay time.Duration) {
	_, _ = backoff.Retry(context.Background(), func() (struct{}, error) {
		return struct{}{}, stop()
	}, backoff.WithBackOff(backoff.NewConstantBackOff(retryDelay)),
		backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0),
		backoff.WithNotify(func(err error, _ time.Duration) {
			log.Printf("Prepare daemon shutdown failed; retrying: %v", err)
		}))
}

// interruptRunningJobs returns running attempts to the queue on Ctrl-C, so the
// daemon exits promptly. Agents run in their own process groups and do not
// receive the terminal's SIGINT themselves. If an update drain refuses the
// interrupt, the graceful stop that follows still shuts the daemon down.
func interruptRunningJobs(ctx context.Context, server *daemon.Server) {
	switch err := server.InterruptShutdown(context.WithoutCancel(ctx)); {
	case errors.Is(err, daemonapi.ErrUpdateDrainActive):
		log.Printf("An update drain is waiting for running jobs; they finish before the daemon exits")
	case err != nil:
		log.Printf("Interrupt shutdown failed (%v); running jobs finish before the daemon exits", err)
	}
}
