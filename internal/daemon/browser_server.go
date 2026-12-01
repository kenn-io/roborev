package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"go.kenn.io/roborev/internal/config"
	webassets "go.kenn.io/roborev/internal/web"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

var browserCapabilities = []string{"web-ui-v1", "web-session-v1", "analytics-v1"}

func (s *Server) startBrowserServer(ctx context.Context, web config.WebConfig) (*BrowserRuntimeInfo, error) {
	if !web.Enabled {
		return &BrowserRuntimeInfo{DisabledReason: WebDisabledReasonConfig}, nil
	}
	if s.webDevOrigin == "" && !s.allowWebCompilationStub && !webassets.EmbeddedReleaseAvailable() {
		log.Printf("Browser application disabled: this binary does not contain production web assets (reinstall from an official release, or build with 'make build')")
		return &BrowserRuntimeInfo{DisabledReason: WebDisabledReasonMissingAssets}, nil
	}
	authToken, err := web.ResolveAuthToken()
	if err != nil {
		return nil, err
	}
	// An explicit browser token remains an independent login credential.
	// Proxy sessions authenticate the shared key at the session boundary.
	sharedKey := ""
	if authToken == "" && web.AuthMode != config.WebAuthModeProxy {
		sharedKey = s.authKey
	}
	var endpoint BrowserEndpoint
	if s.preparedBrowserEndpoint != nil {
		endpoint = *s.preparedBrowserEndpoint
	} else {
		endpoint, err = ResolveBrowserEndpoint(ctx, web)
	}
	if err != nil {
		return nil, err
	}
	if !endpoint.Enabled {
		// Unreachable: ResolveBrowserEndpoint only disables the endpoint for
		// !web.Enabled, which is handled above. Fail loudly rather than
		// publish a made-up disabled reason if that ever changes.
		return nil, fmt.Errorf("browser endpoint disabled for an unknown reason")
	}
	fail := func(err error) (*BrowserRuntimeInfo, error) {
		_ = endpoint.Listener.Close()
		return nil, err
	}
	if sharedKey != "" {
		endpoint.authentication = "token"
	}
	policy, err := NewBrowserPolicy(endpoint, s.webDevOrigin)
	if err != nil {
		return fail(err)
	}
	sessionOrigin := endpoint.Origin
	if s.webDevOrigin != "" {
		sessionOrigin = s.webDevOrigin
	}
	sessions := s.preparedBrowserSessions
	if sessions == nil {
		sessions, err = NewBrowserSessionManager(BrowserSessionConfig{
			Origin:     sessionOrigin,
			AuthToken:  authToken,
			AuthKey:    sharedKey,
			AllowLocal: endpoint.authentication == "local",
			AllowProxy: endpoint.authentication == "proxy",
			CookiePath: joinBrowserPath(web.BasePath, "/"),
			Entropy:    rand.Reader,
			Clock:      time.Now,
		})
	}
	if err != nil {
		return fail(err)
	}
	static, err := webassets.NewEmbeddedHandler(web.BasePath)
	if err != nil {
		return fail(fmt.Errorf("load embedded browser application: %w", err))
	}
	handler, err := s.newBrowserHandler(s.httpServer.Handler, static, policy, sessions, web.BasePath)
	if err != nil {
		return fail(err)
	}
	requestContext, cancelRequests := context.WithCancel(context.Background())
	server := &http.Server{
		Addr:              endpoint.Address,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		BaseContext: func(net.Listener) context.Context {
			return requestContext
		},
	}
	server.RegisterOnShutdown(cancelRequests)
	s.browserMu.Lock()
	if s.browserStopping {
		s.browserMu.Unlock()
		cancelRequests()
		return fail(http.ErrServerClosed)
	}
	if s.upgradeBrowser {
		endpoint.Listener = &handoffListener{Listener: endpoint.Listener}
	}
	s.browserEndpoint = endpoint
	s.browserSessions = sessions
	s.browserServer = server
	s.browserListener = endpoint.Listener
	s.browserMu.Unlock()
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- server.Serve(endpoint.Listener)
	}()
	if err := waitForBrowserReady(endpoint, web.BasePath, serveErrCh, s.authKey); err != nil {
		cancelRequests()
		_ = server.Close()
		return nil, err
	}
	go func() {
		if serveErr := <-serveErrCh; serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			log.Printf("Browser HTTP server stopped: %v", serveErr)
		}
	}()
	origin := endpoint.Origin
	if s.webDevOrigin != "" {
		origin = s.webDevOrigin
	}
	return &BrowserRuntimeInfo{
		Address:      endpoint.DialAddress,
		Origin:       origin,
		WebBasePath:  web.BasePath,
		Capabilities: append([]string(nil), browserCapabilities...),
	}, nil
}

func waitForBrowserReady(endpoint BrowserEndpoint, basePath string, serveErrCh <-chan error, startupKey string) error {
	client, err := roborevclient.NewWithHTTPClient("http://"+endpoint.DialAddress+basePath, &http.Client{Timeout: 200 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
	if err != nil {
		return err
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-serveErrCh:
			if err == nil {
				return fmt.Errorf("browser server exited before ready")
			}
			return err
		default:
		}
		response, err := client.PingRaw(context.Background(), func(_ context.Context, req *http.Request) error {
			req.Host = endpoint.Address
			if startupKey != "" {
				req.Header.Set("Authorization", "Bearer "+startupKey)
			}
			return nil
		})
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	return fmt.Errorf("browser server did not become ready")
}

// UsePreparedBrowser retains the listener and sessions across an upgrade.
func (s *Server) UsePreparedBrowser(endpoint BrowserEndpoint, sessions *BrowserSessionManager) {
	s.preparedBrowserEndpoint = &endpoint
	s.preparedBrowserSessions = sessions
}
