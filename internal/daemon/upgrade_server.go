package daemon

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	systemddaemon "github.com/coreos/go-systemd/v22/daemon"
	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/mcpserver"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/version"
)

// RefuseRunningDaemon checks both responsive daemons and live runtime records,
// including daemons from releases before the database ownership lock.
func RefuseRunningDaemon(ctx context.Context, ep DaemonEndpoint, auth config.ClientAuth, ignorePID int, onCleanup func(int)) error {
	cleaned := 0
	if ignorePID == 0 {
		cleaned = CleanupZombieDaemons(ep)
	}
	if cleaned > 0 {
		log.Printf("Cleaned up %d zombie daemon(s)", cleaned)
		if onCleanup != nil {
			onCleanup(cleaned)
		}
	}
	runtimes, err := ListAllRuntimes()
	if err != nil {
		return fmt.Errorf("check existing daemon runtimes: %w", err)
	}
	records, err := runtimeStore().List()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if ignorePID != 0 {
		records = slices.DeleteFunc(records, func(r kitdaemon.RuntimeRecord) bool { return r.PID == ignorePID })
	}
	info, err := discoverRuntimeRecords(ctx, records, func(ctx context.Context, endpoint DaemonEndpoint) (*PingInfo, error) {
		return probeRuntimeRecordWithAuth(ctx, endpoint, auth)
	})
	if IsDaemonAccessError(err) {
		return err
	}
	if err == nil {
		return fmt.Errorf("daemon already running (pid %d on %s)", info.PID, info.Address)
	}
	for _, runtime := range runtimes {
		if runtime.PID == ignorePID {
			continue
		}
		if kitdaemon.RuntimeRecordBlocksStart(runtime.processRecord()) {
			return fmt.Errorf("daemon process still running (pid %d)", runtime.PID)
		}
	}
	return nil
}

// PrepareUpgradeListener acquires the endpoint used by both startup servers.
func PrepareUpgradeListener(ctx context.Context, cfg *config.Config, onCleanup func(int)) (net.Listener, DaemonEndpoint, bool, error) {
	listener, ep, err := getSystemdListenerForServer()
	if err != nil {
		return nil, ep, false, err
	}
	activated := listener != nil
	if !activated {
		ep, err = ParseEndpoint(cfg.ServerAddr)
		if err != nil {
			return nil, ep, false, err
		}
	}
	if err = RefuseRunningDaemon(ctx, ep, config.ClientAuth{Key: cfg.AuthKey, TLS: cfg.DaemonTLS}, 0, onCleanup); err != nil {
		if listener != nil {
			_ = listener.Close()
		}
		return nil, ep, false, err
	}
	if listener == nil {
		if ep.IsUnix() {
			listener, err = listenUnixEndpoint(ep)
		} else {
			var address string
			address, _, err = FindAvailablePort(ctx, ep.Address)
			if err == nil {
				ep = DaemonEndpoint{Network: "tcp", Address: address}
				listener, err = ep.Listener()
			}
			if err == nil {
				ep.Address = listener.Addr().String()
			}
		}
	}
	if err != nil {
		return nil, ep, false, err
	}
	return listener, ep, activated, nil
}

// RecordZombieCleanup retains the startup activity event after the database opens.
func (s *Server) RecordZombieCleanup(count int) {
	if count > 0 && s.activityLog != nil {
		s.activityLog.Log("daemon.zombie_cleanup", "server", fmt.Sprintf("cleaned up %d zombie daemon(s)", count), map[string]string{"count": strconv.Itoa(count)})
	}
}

// UsePreparedListener transfers the already-bound listener to normal startup.
func (s *Server) UsePreparedListener(listener net.Listener, ep DaemonEndpoint, activated bool, beforeServe func() error) {
	s.beforeServe = beforeServe
	s.preparedListener = listener
	s.preparedEndpoint = ep
	s.socketActivated = activated
}

// handoffListener stops an HTTP server's Accept without closing the socket.
type handoffListener struct {
	net.Listener
	closed atomic.Bool
}

func (l *handoffListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if l.closed.Load() {
		if conn != nil {
			_ = conn.Close()
		}
		return nil, net.ErrClosed
	}
	return conn, err
}

func (l *handoffListener) Close() error {
	l.closed.Store(true)
	return l.Listener.(interface{ SetDeadline(time.Time) error }).SetDeadline(time.Now())
}

// UpgradeServer serves the old database until the staged copy is ready.
type UpgradeServer struct {
	server         *http.Server
	listener       *handoffListener
	serveDone      chan error
	shutdown       chan struct{}
	shutdownOnce   sync.Once
	browser        *Server
	browserRuntime *BrowserRuntimeInfo
	drained        bool
	sourceMu       sync.Mutex
	sourceClosed   bool
	sourceReads    sync.WaitGroup
	activeReads    map[*upgradeRead]struct{}
}

func (u *UpgradeServer) ShutdownRequested() <-chan struct{} { return u.shutdown }

func StartUpgradeServer(listener net.Listener, ep DaemonEndpoint, cfg *config.Config, db *storage.DB, origins ...string) (*UpgradeServer, error) {
	if _, ok := listener.(interface{ SetDeadline(time.Time) error }); !ok {
		return nil, errors.New("listener does not support handoff")
	}
	s := &Server{db: db, authKey: cfg.AuthKey, endpoint: ep, daemonTLS: cfg.DaemonTLS, upgradeBrowser: true}
	if len(origins) > 0 {
		s.webDevOrigin = origins[0]
	}
	tlsConfig, err := s.listenerTLSConfig(ep)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	hc := humaConfig("roborev upgrade")
	hc.DocsPath, hc.OpenAPIPath, hc.SchemasPath = "", "", ""
	api := humago.New(mux, hc)
	u := &UpgradeServer{shutdown: make(chan struct{}), browser: s, activeReads: make(map[*upgradeRead]struct{})}
	huma.Get(api, "/api/ping", s.humaPing)
	huma.Get(api, "/api/status", s.humaUpgradeStatus)
	huma.Get(api, "/api/jobs", s.humaListJobs)
	huma.Get(api, "/api/review", s.humaGetReview)
	huma.Get(api, "/api/ui/review-projection", s.humaGetReviewProjection)
	huma.Get(api, "/api/comments", s.humaListComments)
	huma.Get(api, "/api/repos", s.humaListRepos)
	huma.Get(api, "/api/branches", s.humaListBranches)
	huma.Get(api, "/api/job/output", s.humaJobOutput)
	huma.Get(api, "/api/job/log", s.humaJobLog)
	shutdown := func(context.Context, *struct{}) (*ShutdownOutput, error) {
		u.shutdownOnce.Do(func() { close(u.shutdown) })
		out := &ShutdownOutput{}
		out.Body.Status = "shutting down"
		return out, nil
	}
	huma.Post(api, "/api/shutdown", shutdown)
	huma.Post(api, "/api/shutdown/interrupt", shutdown)
	if cfg.MCP.Enabled {
		s.mcpEnabled = true
		m := mcpserver.New(upgradeMCPBackend{mcpBackend{server: s}}, version.Version, func(context.Context) {})
		mux.Handle(mcpserver.HTTPPath, m.HTTPHandler())
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { upgradeRetry(w) })
	guarded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		shutdown := r.URL.Path == "/api/shutdown" || r.URL.Path == "/api/shutdown/interrupt"
		passthrough := shutdown || r.URL.Path == "/api/ping"
		// Unregistered GET paths reach the retry handler; other methods stop here.
		write := r.Method != http.MethodGet && !shutdown && !(cfg.MCP.Enabled && r.URL.Path == mcpserver.HTTPPath)
		if write || (r.URL.Path == "/api/jobs" && r.URL.Query().Get("search") != "") {
			upgradeRetry(w)
			return
		}
		if passthrough {
			mux.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		read := &upgradeRead{cancel: cancel, writer: w, method: r.Method, path: r.URL.Path, started: time.Now()}
		u.sourceMu.Lock()
		if u.sourceClosed {
			u.sourceMu.Unlock()
			cancel()
			upgradeRetry(w)
			return
		}
		u.sourceReads.Add(1)
		u.activeReads[read] = struct{}{}
		u.sourceMu.Unlock()
		defer func() {
			u.sourceMu.Lock()
			delete(u.activeReads, read)
			u.sourceMu.Unlock()
			cancel()
			u.sourceReads.Done()
		}()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
	wrapped := &handoffListener{Listener: listener}
	var serveListener net.Listener = wrapped
	if tlsConfig != nil {
		serveListener = tls.NewListener(wrapped, tlsConfig)
		s.tcpTLS = true
	}
	s.httpServer = newAPIHTTPServer(ep.Address, withAPIAuthentication(guarded, cfg.AuthKey))
	u.server, u.listener, u.serveDone = s.httpServer, wrapped, make(chan error, 1)
	go func() { u.serveDone <- u.server.Serve(serveListener) }()
	browserRuntime, err := s.startBrowserServer(context.Background(), cfg.Web)
	if err != nil {
		_ = u.Drain(context.Background())
		return nil, err
	}
	u.browserRuntime = browserRuntime
	_, _ = systemddaemon.SdNotify(false, "READY=1\nSTATUS=Upgrading database")
	return u, nil
}

// BrowserRuntime returns browser discovery information while conversion runs.
func (u *UpgradeServer) BrowserRuntime() *BrowserRuntimeInfo { return u.browserRuntime }

// BrowserHandoff returns the listener and sessions retained by the upgrade server.
func (u *UpgradeServer) BrowserHandoff() (BrowserEndpoint, *BrowserSessionManager) {
	ep := u.browser.browserEndpoint
	if wrapper, ok := ep.Listener.(*handoffListener); ok {
		ep.Listener = wrapper.Listener
	}
	return ep, u.browser.browserSessions
}

func (u *UpgradeServer) Drain(ctx context.Context) error {
	if u.drained {
		return nil
	}
	u.drained = true
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownCleanupTimeout)
	defer cancel()
	var browserErr error
	if u.browser.browserServer != nil {
		browserErr = u.browser.browserServer.Shutdown(shutdownCtx)
		_ = u.browser.browserServer.Close()
		if l, ok := u.browser.browserEndpoint.Listener.(*handoffListener); ok {
			_ = l.Listener.(interface{ SetDeadline(time.Time) error }).SetDeadline(time.Time{})
		}
	}
	err := u.server.Shutdown(shutdownCtx)
	_ = u.server.Close()
	serveErr := <-u.serveDone
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	deadlineErr := u.listener.Listener.(interface{ SetDeadline(time.Time) error }).SetDeadline(time.Time{})
	if errors.Is(err, context.DeadlineExceeded) {
		err = nil
	}
	if errors.Is(browserErr, context.DeadlineExceeded) {
		browserErr = nil
	}
	return errors.Join(err, browserErr, serveErr, deadlineErr)
}

func (s *Server) humaUpgradeStatus(_ context.Context, _ *GetStatusInput) (*GetStatusOutput, error) {
	queued, running, done, failed, canceled, applied, rebased, skipped, err := s.db.GetJobCounts()
	if err != nil {
		return nil, huma.Error500InternalServerError("get counts", err)
	}
	out := &GetStatusOutput{}
	out.Body = storage.DaemonStatus{DatabaseUpgrading: true, QueuePaused: true, Version: version.Version, QueuedJobs: queued, RunningJobs: running, CompletedJobs: done, FailedJobs: failed, CanceledJobs: canceled, AppliedJobs: applied, RebasedJobs: rebased, SkippedJobs: skipped, Network: s.endpoint.Network, Address: s.endpoint.Address, Port: s.endpoint.Port(), ActiveSnoozes: []storage.AgentHookSnooze{}, WebCapabilities: []string{"review-projection-v1"}}
	return out, nil
}

type upgradeRead struct {
	cancel  context.CancelFunc
	writer  http.ResponseWriter
	method  string
	path    string
	started time.Time
}

func upgradeRetry(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = io.WriteString(w, `{"error":"Database upgrade in progress. Try again shortly.","detail":"Database upgrade in progress. Try again shortly."}`)
}

// CloseSource stops new reads and interrupts responses before the source closes.
func (u *UpgradeServer) CloseSource(ctx context.Context) error {
	u.sourceMu.Lock()
	u.sourceClosed = true
	for read := range u.activeReads {
		read.cancel()
		_ = http.NewResponseController(read.writer).SetWriteDeadline(time.Now())
	}
	u.sourceMu.Unlock()
	done := make(chan struct{})
	go func() { u.sourceReads.Wait(); close(done) }()
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownCleanupTimeout)
	defer cancel()
	select {
	case <-done:
		return nil
	case <-wait.Done():
		u.sourceMu.Lock()
		reads := make([]string, 0, len(u.activeReads))
		for read := range u.activeReads {
			reads = append(reads, fmt.Sprintf("%s %s (%s)", read.method, read.path, time.Since(read.started).Round(time.Millisecond)))
		}
		u.sourceMu.Unlock()
		slices.Sort(reads)
		return fmt.Errorf("close upgrade source reads: %s: %w", strings.Join(reads, ", "), wait.Err())
	}
}
