// Package browser holds the sessions and access policy of the browser interface.
package browser

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"

	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/roborev/internal/config"
)

type BrowserEndpoint struct {
	Listener       net.Listener
	Address        string
	DialAddress    string
	Origin         string
	AllowedOrigins []string
	Enabled        bool
	NonLoopback    bool
	Authentication string
}

// ResolveBrowserEndpoint checks the bind against the credentials resolved at
// startup before opening the browser listener.
func ResolveBrowserEndpoint(ctx context.Context, web config.WebConfig, hasCredential bool) (BrowserEndpoint, error) {
	if !web.Enabled {
		return BrowserEndpoint{}, nil
	}
	host, _, err := net.SplitHostPort(web.Listen)
	if err != nil {
		return BrowserEndpoint{}, fmt.Errorf("browser listener address: %w", err)
	}
	nonLoopback := !isLoopbackListenerHost(host)
	if nonLoopback && len(web.AllowedOrigins) == 0 {
		return BrowserEndpoint{}, fmt.Errorf("non-loopback browser listener requires allowed_origins")
	}
	if len(web.AllowedOrigins) != 0 && (!hasCredential || web.AuthMode != "") {
		return BrowserEndpoint{}, fmt.Errorf("allowed_origins requires token or shared key authentication")
	}
	listener, err := kitdaemon.ListenWithSavedPort(ctx, web.Listen, filepath.Join(config.DataDir(), "web.port"), nil)
	if err != nil {
		return BrowserEndpoint{}, fmt.Errorf("listen for browser traffic: %w", err)
	}
	address := listener.Addr().String()
	dial := dialAddress(listener.Addr())
	origin := web.PublicOrigin
	if origin == "" && nonLoopback {
		origin = web.AllowedOrigins[0]
	} else if origin == "" {
		origin = "http://" + address
	}
	authentication := "local"
	if web.AuthMode == config.WebAuthModeProxy {
		authentication = "proxy"
	} else if hasCredential {
		authentication = "token"
	}
	return BrowserEndpoint{
		Listener:       listener,
		Address:        address,
		DialAddress:    dial.Host,
		Origin:         origin,
		AllowedOrigins: web.AllowedOrigins,
		Enabled:        true,
		NonLoopback:    nonLoopback,
		Authentication: authentication,
	}, nil
}

func isLoopbackListenerHost(host string) bool {
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func dialAddress(address net.Addr) *url.URL {
	host, port, err := net.SplitHostPort(address.String())
	if err != nil {
		return &url.URL{}
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip != nil && ip.IsUnspecified() {
		if ip.To4() != nil {
			host = "127.0.0.1"
		} else {
			host = "::1"
		}
	}
	return &url.URL{Scheme: "http", Host: net.JoinHostPort(host, port)}
}
