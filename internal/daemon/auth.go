package daemon

import (
	"context"
	"encoding/json/v2"
	"net"
	"net/http"
	"strings"

	"go.kenn.io/roborev/internal/auth"
	"go.kenn.io/roborev/internal/daemon/browser"
	"go.kenn.io/roborev/internal/daemonapi"
)

// withAuthentication captures the startup key so a config reload or deletion
// cannot weaken authentication on an already running daemon.
func withAuthentication(next http.Handler, key string) http.Handler {
	if key == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the browser session boundary and the signed remote listener can
		// set these internal principals.
		if _, authenticated := BrowserPrincipalFromContext(r.Context()); authenticated || remoteScoped(r.Context()) {
			next.ServeHTTP(w, r)
			return
		}
		headers := r.Header.Values("Authorization")
		authorized := false
		if len(headers) == 1 {
			scheme, credential, ok := strings.Cut(headers[0], " ")
			authorized = ok && strings.EqualFold(scheme, "Bearer") && auth.EqualKey(key, credential)
		}
		if !authorized {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.MarshalWrite(w, daemonapi.ErrorResponse{Error: "daemon authentication required"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

type verifiedCallerKey struct{}

// callerVerified reports whether the API request presented the daemon's
// credentials. Liveness routes also answer callers without credentials and
// must not return more than identity and coarse health to them.
func callerVerified(ctx context.Context) bool {
	verified, _ := ctx.Value(verifiedCallerKey{}).(bool)
	return verified
}

// livenessRoutes answer callers that present no credentials, so a monitor or
// another account can confirm that the daemon is running.
var livenessRoutes = map[string]bool{"/api/ping": true, "/api/health": true}

// webPageRequests recognizes writes a browser sends for another origin's page.
// It believes Sec-Fetch-Site before Origin, so an application that proxies its
// own page's writes to the daemon works although Origin names the application.
var webPageRequests = http.NewCrossOriginProtection()

// webPageRefusal says why a daemon without auth_key must not trust r, or ""
// when it may. Listening on loopback does not keep web pages out, because a
// page open in a local browser can reach loopback too.
func webPageRefusal(r *http.Request) string {
	// Browsers cannot connect to a Unix socket.
	if local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); !ok || local.Network() == "unix" {
		return ""
	}
	// A page can point its own host name at loopback and then read responses as
	// same-origin. A TLS client has already checked the name.
	if r.TLS == nil && !browser.IsLoopbackAuthority(r.Host) {
		return "without auth_key the daemon accepts only loopback host names: use 127.0.0.1 or localhost, or set auth_key"
	}
	if webPageRequests.Check(r) != nil {
		return "without auth_key the daemon refuses requests from web pages"
	}
	return ""
}

// withAPIAuthentication guards the daemon API listeners. A caller is verified
// when it presents auth_key (or, without one, is not a web page) and, on the
// mutual TLS listener, a client certificate. A wrong key is always rejected so
// clients can report it, but an unverified caller without credentials may still
// read the liveness routes.
func withAPIAuthentication(next http.Handler, key string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the browser session boundary and the signed remote listener can
		// set these internal principals.
		if _, authenticated := BrowserPrincipalFromContext(r.Context()); authenticated || remoteScoped(r.Context()) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), verifiedCallerKey{}, true)))
			return
		}
		headers := r.Header.Values("Authorization")
		keyOK := key == ""
		if !keyOK && len(headers) == 1 {
			scheme, credential, ok := strings.Cut(headers[0], " ")
			keyOK = ok && strings.EqualFold(scheme, "Bearer") && auth.EqualKey(key, credential)
		}
		// r.TLS is set only on the mutual TLS listener, which verifies any
		// certificate a client presents during the handshake.
		certOK := r.TLS == nil || len(r.TLS.VerifiedChains) > 0
		refusal := ""
		if key == "" {
			refusal = webPageRefusal(r)
		}
		switch {
		case keyOK && certOK && refusal == "":
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), verifiedCallerKey{}, true)))
		case (keyOK || len(headers) == 0) && r.Method == http.MethodGet && livenessRoutes[r.URL.Path]:
			next.ServeHTTP(w, r)
		case refusal != "":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.MarshalWrite(w, daemonapi.ErrorResponse{Error: refusal})
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.MarshalWrite(w, daemonapi.ErrorResponse{Error: "daemon authentication required"})
		}
	})
}
