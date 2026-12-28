package clitest

import (
	"bytes"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/daemonapi"
)

// ClearCLIUseState forgets the observer, the once and any started post, as a new process would.
func ClearCLIUseState() {
	DrainCLIReports()
	daemonapi.SetClientResponseObserver(nil)
	session.CLIUseOnce = sync.Once{}
	session.CLIGate.Reset()
	session.CLIUseEndpoint.Store(nil)
	session.CLIUseAgent = false
}

// DrainCLIReports waits until every scheduled send has returned, unlike the production exit budget.
// Each send ends by its request deadline; the go test timeout reports a send that never returns.
func DrainCLIReports() {
	session.CLISends.Wait(math.MaxInt64)
}

// ResetCLIUse gives a test a fresh CLI telemetry state with telemetry on and restores every seam afterwards.
func ResetCLIUse(t *testing.T) {
	t.Helper()
	origEnabled, origTimeout, origPost := session.CLITelemetryEnabled, session.CLIUseTimeout, session.CLIUsePost
	origAgentPost := session.CLIAgentPost
	origTerminal := session.CLIOutputIsTerminal
	origServer, origParsed, origVerbose, origFromSkill := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint, cli.Verbose, session.FromSkill
	ClearCLIUseState()
	session.CLITelemetryEnabled = func() bool { return true }
	t.Cleanup(func() {
		session.WaitCLIUse()
		ClearCLIUseState()
		session.CLITelemetryEnabled, session.CLIUseTimeout, session.CLIUsePost = origEnabled, origTimeout, origPost
		session.CLIAgentPost = origAgentPost
		session.CLIOutputIsTerminal = origTerminal
		lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint, cli.Verbose, session.FromSkill = origServer, origParsed, origVerbose, origFromSkill
	})
}

type recordedTelemetry struct {
	Method      string
	ContentType string
	Body        string
}

// cliUseRecorder records every request a mock daemon receives, in order, and the telemetry posts separately.
type cliUseRecorder struct {
	mu        sync.Mutex
	paths     []string
	telemetry []recordedTelemetry
}

func (r *cliUseRecorder) note(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.paths = append(r.paths, req.Method+" "+req.URL.Path)
}

func (r *cliUseRecorder) TelemetryPosts() []recordedTelemetry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.telemetry)
}

// BusinessPaths lists the recorded requests other than telemetry posts.
func (r *cliUseRecorder) BusinessPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, p := range r.paths {
		if !strings.HasSuffix(p, " "+daemonapi.TelemetryEventsPath) && !strings.HasSuffix(p, " "+daemonapi.TelemetryAgentCallPath) {
			out = append(out, p)
		}
	}
	return out
}

func (r *cliUseRecorder) AllPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.paths)
}

func (r *cliUseRecorder) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.paths, r.telemetry = nil, nil
}

// noting wraps a mock hook so the recorder sees the request before the hook or the default handler answers it.
func (r *cliUseRecorder) noting(next mockHook) mockHook {
	return func(w http.ResponseWriter, req *http.Request, state *MockRefineState) bool {
		r.note(req)
		return next != nil && next(w, req, state)
	}
}

// NewCLIUseDaemon starts NewMockDaemon with every route recorded; telemetry posts reach onTelemetry, or get kit's queued answer when nil.
func NewCLIUseDaemon(t *testing.T, hooks MockRefineHooks, onTelemetry http.HandlerFunc) (*MockDaemon, *cliUseRecorder) {
	t.Helper()
	rec := &cliUseRecorder{}
	unhandled := hooks.OnUnhandled
	hooks.OnGetJobs = rec.noting(hooks.OnGetJobs)
	hooks.OnEnqueue = rec.noting(hooks.OnEnqueue)
	hooks.OnReview = rec.noting(hooks.OnReview)
	hooks.OnComments = rec.noting(hooks.OnComments)
	hooks.OnPing = rec.noting(hooks.OnPing)
	hooks.OnStatus = rec.noting(hooks.OnStatus)
	hooks.OnComment = rec.noting(hooks.OnComment)
	hooks.OnReviewClose = rec.noting(hooks.OnReviewClose)
	routes := make(map[string]http.HandlerFunc, len(hooks.Routes))
	for path, h := range hooks.Routes {
		routes[path] = func(w http.ResponseWriter, req *http.Request) {
			rec.note(req)
			h(w, req)
		}
	}
	hooks.Routes = routes
	hooks.OnUnhandled = func(w http.ResponseWriter, req *http.Request, state *MockRefineState) bool {
		rec.note(req)
		if req.URL.Path == daemonapi.TelemetryEventsPath || req.URL.Path == daemonapi.TelemetryAgentCallPath {
			body, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(body))
			rec.mu.Lock()
			rec.telemetry = append(rec.telemetry, recordedTelemetry{
				Method: req.Method, ContentType: req.Header.Get("Content-Type"), Body: string(body),
			})
			rec.mu.Unlock()
			if onTelemetry != nil {
				onTelemetry(w, req)
				return true
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, "{\"status\":\"queued\"}\n")
			return true
		}
		return unhandled != nil && unhandled(w, req, state)
	}
	return NewMockDaemon(t, hooks), rec
}
