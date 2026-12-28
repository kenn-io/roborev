package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	ghtransport "github.com/bored-engineer/github-conditional-http-transport"
	"github.com/bored-engineer/github-conditional-http-transport/memory"
	googlegithub "github.com/google/go-github/v93/github"

	"go.kenn.io/roborev/internal/procutil"
)

type ClientOption func(*clientOptions) error

type clientOptions struct {
	baseURL    *url.URL
	httpClient *http.Client
}

type Client struct {
	api *googlegithub.Client
}

const (
	defaultHTTPTimeout          = 30 * time.Second
	defaultHTTP2SendPingTimeout = 15 * time.Second
	defaultHTTP2PingTimeout     = 5 * time.Second
)

var (
	defaultTransportMu     sync.Mutex
	defaultTransportSource *http.Transport
	defaultTransportCached http.RoundTripper
)

// DefaultHTTPTransport returns a shared HTTP transport with HTTP/2 ping health
// checks and failed-read timing logs when http.DefaultTransport is an
// *http.Transport. Non-standard
// http.DefaultTransport wrappers (such as test guards) are returned as-is.
func DefaultHTTPTransport() http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}
	defaultTransportMu.Lock()
	defer defaultTransportMu.Unlock()
	if base == defaultTransportSource && defaultTransportCached != nil {
		return defaultTransportCached
	}
	cloned := base.Clone()
	configureHTTP2HealthCheck(cloned)
	defaultTransportSource = base
	defaultTransportCached = readTimingTransport{next: cloned}
	return defaultTransportCached
}

// configureHTTP2HealthCheck enables HTTP/2 ping health checks on transport when
// they are not already configured. Without them, a silently dropped connection
// (such as after a host IP or NAT change) stays in the pool until TCP retries
// expire, causing pooled requests to time out repeatedly on the same socket.
func configureHTTP2HealthCheck(transport *http.Transport) {
	if transport == nil {
		return
	}
	if transport.HTTP2 == nil {
		transport.HTTP2 = &http.HTTP2Config{}
	} else {
		cfg := *transport.HTTP2
		transport.HTTP2 = &cfg
	}
	if transport.HTTP2.SendPingTimeout == 0 {
		transport.HTTP2.SendPingTimeout = defaultHTTP2SendPingTimeout
	}
	if transport.HTTP2.PingTimeout == 0 {
		transport.HTTP2.PingTimeout = defaultHTTP2PingTimeout
	}
}

// NewConditionalHTTPClient revalidates unchanged GETs with quota-free 304 responses.
func NewConditionalHTTPClient() *http.Client {
	return NewConditionalHTTPClientWithTransport(DefaultHTTPTransport())
}

// NewConditionalHTTPClientWithTransport revalidates unchanged GETs with
// quota-free 304 responses over the supplied RoundTripper.
func NewConditionalHTTPClientWithTransport(parent http.RoundTripper) *http.Client {
	if parent == nil {
		parent = DefaultHTTPTransport()
	}
	return &http.Client{
		Timeout:   defaultHTTPTimeout,
		Transport: ghtransport.NewTransport(memory.NewStorage(), parent),
	}
}

var ghAuthTokenFn = func(ctx context.Context, hostname string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	args := []string{"auth", "token"}
	if hostname != "" && !strings.EqualFold(hostname, "github.com") {
		args = append(args, "--hostname", hostname)
	}
	out, err := buildGhAuthCmd(ctx, args).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func buildGhAuthCmd(ctx context.Context, args []string) *exec.Cmd {
	cmd := procutil.CommandContext(ctx, "gh", args...)
	procutil.HideConsole(cmd)
	return cmd
}

func ptr[T any](value T) *T {
	p := new(T)
	*p = value
	return p
}

func WithBaseURL(raw string) ClientOption {
	return func(opts *clientOptions) error {
		if strings.TrimSpace(raw) == "" {
			return nil
		}
		parsed, err := url.Parse(raw)
		if err != nil {
			return fmt.Errorf("parse base URL: %w", err)
		}
		if !strings.HasSuffix(parsed.Path, "/") {
			parsed.Path += "/"
		}
		opts.baseURL = parsed
		return nil
	}
}

func WithHTTPClient(httpClient *http.Client) ClientOption {
	return func(opts *clientOptions) error {
		opts.httpClient = httpClient
		return nil
	}
}

func EnvironmentToken() string {
	token := strings.TrimSpace(os.Getenv("GH_TOKEN"))
	if token != "" {
		return token
	}
	return strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
}

// ResolveAuthToken returns the first non-empty token from: the
// provided token, GH_TOKEN/GITHUB_TOKEN env vars (via EnvironmentToken),
// or `gh auth token`. When hostname is provided and is not "github.com",
// the gh CLI fallback uses `--hostname` to request the correct token
// for GitHub Enterprise instances.
func ResolveAuthToken(ctx context.Context, token string, hostname ...string) string {
	token = strings.TrimSpace(token)
	if token != "" {
		return token
	}

	host := ""
	if len(hostname) > 0 {
		host = hostname[0]
	}
	token, err := ghAuthTokenFn(ctx, host)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(token)
}

// DefaultGitHubHost returns the GitHub hostname from GH_HOST, or
// "github.com" when unset. Callers can pass the result to
// ResolveAuthToken so the gh CLI fallback targets the correct host.
func DefaultGitHubHost() string {
	return defaultGitHubHost()
}

// HostnameFromAPIBaseURL extracts the hostname from a resolved API
// base URL (e.g., "https://api.github.com/" → "github.com",
// "https://ghe.example.com/api/v3/" → "ghe.example.com"). Falls
// back to DefaultGitHubHost when the URL is empty or unparseable.
func HostnameFromAPIBaseURL(apiBaseURL string) string {
	apiBaseURL = strings.TrimSpace(apiBaseURL)
	if apiBaseURL == "" {
		return defaultGitHubHost()
	}
	parsed, err := url.Parse(apiBaseURL)
	if err != nil || parsed.Host == "" {
		return defaultGitHubHost()
	}
	if strings.EqualFold(parsed.Hostname(), "api.github.com") {
		return "github.com"
	}
	return parsed.Host
}

func NewClient(token string, opts ...ClientOption) (*Client, error) {
	cfg := clientOptions{}
	for _, opt := range opts {
		if err := opt(&cfg); err != nil {
			return nil, err
		}
	}

	httpClient := cfg.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	next := httpClient.Transport
	if next == nil {
		next = DefaultHTTPTransport()
	}
	transport := &limitTransport{next: next, key: cooldownKey{token: strings.TrimSpace(token)}}

	apiOpts := []googlegithub.ClientOptionsFunc{
		googlegithub.WithHTTPClient(httpClient),
		googlegithub.WithTransport(transport),
	}
	if cfg.baseURL != nil {
		base := cfg.baseURL.String()
		apiOpts = append(apiOpts, googlegithub.WithEnterpriseURLs(base, base))
	}
	if strings.TrimSpace(token) != "" {
		apiOpts = append(apiOpts, googlegithub.WithAuthToken(strings.TrimSpace(token)))
	}

	api, err := googlegithub.NewClient(apiOpts...)
	if err != nil {
		return nil, err
	}
	transport.key.base = api.BaseURL()
	return &Client{api: api}, nil
}

func GitHubAPIBaseURL(rawBase string) (string, error) {
	rawBase = strings.TrimSpace(rawBase)
	if rawBase == "" {
		host := defaultGitHubHost()
		if strings.EqualFold(host, "github.com") {
			return "https://api.github.com/", nil
		}
		return "https://" + host + "/api/v3/", nil
	}

	parsed, err := url.Parse(rawBase)
	if err != nil {
		return "", fmt.Errorf("parse GitHub API base URL: %w", err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("invalid GitHub API base URL %q", rawBase)
	}
	if !strings.HasSuffix(parsed.Path, "/") {
		parsed.Path += "/"
	}
	return parsed.String(), nil
}

func GitHubWebBaseURL(rawBase string) (string, error) {
	apiBase, err := GitHubAPIBaseURL(rawBase)
	if err != nil {
		return "", err
	}

	parsed, err := url.Parse(apiBase)
	if err != nil {
		return "", fmt.Errorf("parse GitHub API base URL: %w", err)
	}
	if strings.EqualFold(parsed.Hostname(), "api.github.com") {
		parsed.Host = "github.com"
	}
	parsed.Path = "/"
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}

func defaultGitHubHost() string {
	host := strings.TrimSpace(os.Getenv("GH_HOST"))
	if host == "" {
		return "github.com"
	}
	if strings.Contains(host, "://") {
		if parsed, err := url.Parse(host); err == nil && parsed.Host != "" {
			return parsed.Host
		}
	}
	return strings.TrimSuffix(host, "/")
}

func parseRepo(ghRepo string) (string, string, error) {
	owner, repo, ok := strings.Cut(strings.TrimSpace(ghRepo), "/")
	if !ok || owner == "" || repo == "" {
		return "", "", fmt.Errorf("invalid GitHub repo %q", ghRepo)
	}
	return owner, repo, nil
}
