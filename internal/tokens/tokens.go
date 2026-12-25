package tokens

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/pathenv"

	"go.kenn.io/roborev/internal/procutil"
)

// ErrUsageProviderUnavailable marks a required usage provider that cannot be
// invoked. Callers can distinguish it from a missing session without treating
// the optional provider as a user-visible failure.
var ErrUsageProviderUnavailable = errors.New("usage provider unavailable")

// ErrUsageProviderOutage marks a provider-wide HTTP failure.
var ErrUsageProviderOutage = errors.New("usage provider outage")

// ErrBatchUnsupported asks callers to use their ordered single-session path.
var ErrBatchUnsupported = errors.New("batch usage unsupported")

// ErrSessionWithoutUsage reports that the usage provider has the session but
// it carries no token or cost data. A session the provider has not indexed
// yet is not this error: lookups report it as nil usage with no error.
var ErrSessionWithoutUsage = errors.New("session has no usage data")

// Usage holds token consumption data for a single review job.
// Stored as JSON in the review_jobs.token_usage column.
// Fields align with agentsview's session-usage output.
type Usage struct {
	InputTokens int64 `json:"input_tokens,omitempty"`
	// CachedInputTokens counts cache *reads*. Note the provider difference:
	// OpenAI's input_tokens includes cached_input_tokens, while Anthropic
	// reports the two as disjoint sets.
	CachedInputTokens int64 `json:"cached_input_tokens,omitempty"`
	// CacheCreationTokens counts tokens written into the prompt cache, which
	// is priced separately from cache reads.
	CacheCreationTokens int64 `json:"cache_creation_tokens,omitempty"`
	OutputTokens        int64 `json:"total_output_tokens,omitempty"`
	PeakContextTokens   int64 `json:"peak_context_tokens,omitempty"`
	// CostUSD is written unconditionally. Omitting a zero would make a run
	// priced at exactly $0 byte-identical to the drifted rows that recorded
	// has_cost with no amount, which is the ambiguity this field exists to
	// resolve.
	CostUSD     float64 `json:"cost_usd"`
	HasCost     bool    `json:"has_cost,omitempty"`
	UsageSource string  `json:"usage_source,omitempty"`
	ThreadID    string  `json:"thread_id,omitempty"`
	EventOffset int64   `json:"event_offset,omitempty"`
	// ProviderSessionIDs lists fresh sessions whose usage is included in this
	// aggregate, so delayed cost reconciliation can price every phase.
	ProviderSessionIDs []string `json:"provider_session_ids,omitempty"`
	// ExpectedProviderSessions prevents partial aggregates from being marked
	// priced when a phase did not emit a session ID.
	ExpectedProviderSessions int `json:"expected_provider_sessions,omitempty"`
}

// FetchConfig configures session usage lookup. When Endpoint is set,
// roborev fetches usage over HTTP using a URL template containing
// "{session_id}". AgentsViewURL selects the authenticated AgentsView API.
// With neither URL configured, lookup uses the agentsview CLI.
type FetchConfig struct {
	AgentsViewURL   string
	AgentsViewToken string
	Endpoint        string
	Timeout         time.Duration
	Client          *http.Client
	// RequireCLI reports a missing agentsview binary as an error when
	// neither HTTP provider is configured. By default CLI lookup is best-effort.
	RequireCLI bool
}

type usageSource uint8

const (
	sourceCLI usageSource = iota
	sourceAgentsView
	sourceEndpoint
)

func (cfg FetchConfig) source() usageSource {
	switch {
	case cfg.AgentsViewURL != "":
		return sourceAgentsView
	case cfg.Endpoint != "":
		return sourceEndpoint
	default:
		return sourceCLI
	}
}

// agentsviewResponse is the JSON shape returned by
// `agentsview session usage <id> --format json` and the deprecated
// `agentsview token-use <id>` command.
type agentsviewResponse struct {
	SessionID         string        `json:"session_id"`
	Agent             string        `json:"agent"`
	Project           string        `json:"project"`
	OutputTokens      int64         `json:"total_output_tokens"`
	PeakContextTokens int64         `json:"peak_context_tokens"`
	HasTokenData      bool          `json:"has_token_data"`
	CostUSD           *float64      `json:"cost_usd"`
	Cost              *costEnvelope `json:"cost"`
	HasCost           bool          `json:"has_cost"`
}

// costEnvelope is the integer-cost shape agentsview adopted in v0.39.0:
// `"cost": {"microdollars": 131767}`. Microdollars is a pointer so an explicit
// null is distinguishable from a genuine zero-cost run.
type costEnvelope struct {
	Microdollars *int64 `json:"microdollars,omitempty"`
}

// resolveCostUSD converts either cost shape to dollars, reporting whether a
// cost was actually present. An explicit `"cost_usd": null` is absent, not $0;
// a real 0 (or 0 microdollars) is a valid free run. The microdollar envelope
// wins when both are populated because it is the current agentsview format.
func resolveCostUSD(costUSD *float64, cost *costEnvelope) (float64, bool) {
	if cost != nil && cost.Microdollars != nil {
		return float64(*cost.Microdollars) / 1e6, true
	}
	if costUSD != nil {
		return *costUSD, true
	}
	return 0, false
}

// SessionUsagePayload is the JSON shape returned by AgentsView's
// session-usage API and accepted by roborev's token backfill endpoint.
type SessionUsagePayload struct {
	SessionID         string        `json:"session_id"`
	Agent             string        `json:"agent,omitempty"`
	Project           string        `json:"project,omitempty"`
	InputTokens       *int64        `json:"input_tokens,omitempty"`
	CachedInputTokens *int64        `json:"cached_input_tokens,omitempty"`
	OutputTokens      *int64        `json:"total_output_tokens,omitempty"`
	PeakContextTokens *int64        `json:"peak_context_tokens,omitempty"`
	HasTokenData      *bool         `json:"has_token_data"`
	CostUSD           *float64      `json:"cost_usd,omitempty"`
	Cost              *costEnvelope `json:"cost,omitempty"`
	HasCost           *bool         `json:"has_cost"`
}

// FormatSummary returns a compact human-readable summary like
// "118.0k ctx · 28.8k out · ~$0.42". The cost segment is appended only
// when a cost estimate is available. Returns empty string when there
// is neither token nor cost data.
func (u Usage) FormatSummary() string {
	inputTokens := u.PeakContextTokens
	inputLabel := "ctx"
	if inputTokens == 0 && u.InputTokens != 0 {
		inputTokens = u.InputTokens
		inputLabel = "in"
	}
	hasTokens := inputTokens != 0 || u.OutputTokens != 0 ||
		u.CachedInputTokens != 0 || u.CacheCreationTokens != 0
	if !hasTokens {
		// No token counts: show the cost alone when present.
		return u.FormatCost()
	}
	// Cache reads and cache writes are priced differently, so they are
	// reported separately rather than summed.
	var notes []string
	if u.CachedInputTokens != 0 {
		notes = append(notes, formatCount(u.CachedInputTokens)+" cached")
	}
	if u.CacheCreationTokens != 0 {
		notes = append(notes, formatCount(u.CacheCreationTokens)+" written")
	}
	s := fmt.Sprintf("%s %s", formatCount(inputTokens), inputLabel)
	if len(notes) > 0 {
		s += " (" + strings.Join(notes, ", ") + ")"
	}
	s += " · " + formatCount(u.OutputTokens) + " out"
	if cost := u.FormatCost(); cost != "" {
		s += " · " + cost
	}
	return s
}

// FormatUSD renders a dollar amount to the cent after prefix. A spend above
// zero and under a cent drops the prefix and reads "<$0.01", so it is not
// mistaken for free, or ">$0.00" when partial, since unpriced work may have
// cost more.
func FormatUSD(prefix string, usd float64, partial bool) string {
	if usd > 0 && usd < 0.01 {
		if partial {
			return ">$0.00"
		}
		return "<$0.01"
	}
	return fmt.Sprintf("%s$%.2f", prefix, usd)
}

// FormatCost returns the cost estimate like "~$0.42", or "" when no
// estimate is available. The tilde marks it as a model-pricing
// estimate, matching agentsview's own rendering.
func (u Usage) FormatCost() string {
	if !u.HasCost {
		return ""
	}
	return FormatUSD("~", u.CostUSD, !u.CostComplete())
}

// CostComplete reports whether the recorded dollars cover every expected
// provider session. A row can carry known dollars for some phases while
// another phase's session, and so its cost, is missing; such a row counts
// toward spend but leaves coverage partial.
func (u Usage) CostComplete() bool {
	return u.HasCost && u.ExpectedProviderSessions <= len(u.ProviderSessionIDs)
}

func formatCount(n int64) string {
	switch {
	// 999,950 and up would print as "1000.0k".
	case n >= 999_950:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func resolveAgentsview() (string, error) {
	return pathenv.LookPath("agentsview")
}

// FetchForSessionWithConfig queries a configured HTTP endpoint when
// provided; otherwise it uses the agentsview CLI path. It returns nil usage
// both for a session the provider has not indexed and for one it has with no
// usage; LookupSessionUsage tells the two apart.
func FetchForSessionWithConfig(
	ctx context.Context, sessionID string, cfg FetchConfig,
) (*Usage, error) {
	usage, err := LookupSessionUsage(ctx, sessionID, cfg)
	if errors.Is(err, ErrSessionWithoutUsage) {
		return nil, nil
	}
	return usage, err
}

// LookupSessionUsage is FetchForSessionWithConfig, except that a session the
// provider has with no token or cost data returns ErrSessionWithoutUsage.
// Nil usage with no error means the provider does not have the session.
func LookupSessionUsage(
	ctx context.Context, sessionID string, cfg FetchConfig,
) (*Usage, error) {
	switch cfg.source() {
	case sourceAgentsView:
		return fetchForSessionAgentsView(ctx, sessionID, cfg)
	case sourceEndpoint:
		return fetchForSessionHTTP(ctx, sessionID, cfg)
	default:
		return fetchForSessionCLI(ctx, sessionID, cfg)
	}
}

// SessionUsageResult holds one requested session's usage or lookup error.
type SessionUsageResult struct {
	Usage *Usage
	Err   error
}

// FetchForSessionsWithConfig uses one CLI invocation for a page.
// Unsupported providers return ErrBatchUnsupported for ordered single-session lookup.
func FetchForSessionsWithConfig(
	ctx context.Context, sessionIDs []string, cfg FetchConfig,
) (map[string]SessionUsageResult, error) {
	results := make(map[string]SessionUsageResult, len(sessionIDs))
	var ids []string
	for _, id := range sessionIDs {
		if _, seen := results[id]; !seen {
			ids = append(ids, id)
			results[id] = SessionUsageResult{}
		}
	}
	if cfg.source() != sourceCLI {
		return nil, ErrBatchUnsupported
	}
	binPath, err := resolveAgentsview()
	if err != nil {
		return nil, ErrBatchUnsupported
	}
	args := append([]string{"session", "usage-batch"}, ids...)
	args = append(args, "--format", "json", "--no-sync")
	out, err := runAgentsviewCommand(ctx, cfg.Timeout, binPath, args...)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if shouldFallbackFromBatch(err) {
			return nil, ErrBatchUnsupported
		}
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return nil, fmt.Errorf("agentsview batch usage: %w: %s", err, exitErr.Stderr)
		}
		return nil, fmt.Errorf("agentsview batch usage: %w", err)
	}
	var response struct {
		Results []struct {
			RequestedID string              `json:"requested_id"`
			ExitCode    int                 `json:"exit_code"`
			Usage       *agentsviewResponse `json:"usage"`
			Error       string              `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		return nil, fmt.Errorf("parse agentsview batch output: %w", err)
	}
	seen := make(map[string]struct{}, len(response.Results))
	for _, result := range response.Results {
		if _, requested := results[result.RequestedID]; !requested {
			return nil, fmt.Errorf("agentsview batch usage returned unexpected session %q", result.RequestedID)
		}
		if _, duplicate := seen[result.RequestedID]; duplicate {
			return nil, fmt.Errorf("agentsview batch usage returned duplicate session %q", result.RequestedID)
		}
		seen[result.RequestedID] = struct{}{}
		if result.ExitCode == 0 && result.Usage != nil {
			usage, err := result.Usage.tokenUsage()
			results[result.RequestedID] = SessionUsageResult{Usage: usage, Err: err}
		} else if result.ExitCode == 0 {
			return nil, fmt.Errorf("agentsview batch usage omitted usage for session %q", result.RequestedID)
		} else {
			results[result.RequestedID] = SessionUsageResult{
				Err: agentsviewExitResult("usage", result.ExitCode, result.Error),
			}
		}
	}
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			return nil, fmt.Errorf("agentsview batch usage omitted session %q", id)
		}
	}
	return results, nil
}

func fetchForSessionCLI(
	ctx context.Context, sessionID string, cfg FetchConfig,
) (*Usage, error) {
	if sessionID == "" {
		return nil, nil
	}

	binPath, err := resolveAgentsview()
	if err != nil {
		if cfg.RequireCLI {
			return nil, fmt.Errorf(
				"%w: agentsview lookup: %w",
				ErrUsageProviderUnavailable, err,
			)
		}
		return nil, nil
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	out, err := runAgentsviewCommand(
		ctx, timeout, binPath,
		"session", "usage", sessionID, "--format", "json", "--no-sync",
	)
	// Older CLIs can still report costs, but their usage queries may sync sources.
	if exitStderrContains(err, "unknown flag: --no-sync") {
		out, err = runAgentsviewCommand(
			ctx, timeout, binPath,
			"session", "usage", sessionID, "--format", "json",
		)
	}
	if err != nil {
		if exitStderrContains(err, "unknown command", "unknown subcommand") {
			out, err = runAgentsviewCommand(ctx, timeout, binPath, "token-use", sessionID)
			if err != nil {
				return nil, handleAgentsviewCLIError("token-use", out, err, true)
			}
		} else {
			return nil, handleAgentsviewCLIError("usage", nil, err, false)
		}
	}

	var resp agentsviewResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("parse agentsview output: %w", err)
	}

	return resp.tokenUsage()
}

func (resp agentsviewResponse) tokenUsage() (*Usage, error) {
	// A has_cost flag with no accompanying amount carries no dollars, so it is
	// not treated as cost data: recording it would price the review at $0 and
	// silently deflate every aggregate it lands in.
	costUSD, hasCost := 0.0, false
	if resp.HasCost {
		costUSD, hasCost = resolveCostUSD(resp.CostUSD, resp.Cost)
	}

	if resp.OutputTokens == 0 && resp.PeakContextTokens == 0 && !hasCost {
		return nil, ErrSessionWithoutUsage
	}
	return &Usage{
		OutputTokens:      resp.OutputTokens,
		PeakContextTokens: resp.PeakContextTokens,
		CostUSD:           costUSD,
		HasCost:           hasCost,
	}, nil
}

// agentsviewWaitDelay bounds how long a lookup waits for its output pipes to
// close after agentsview exits or is killed. Killing agentsview does not kill
// processes it started, and a descendant that inherited the pipes would
// otherwise keep Output blocked until that descendant exits.
const agentsviewWaitDelay = 250 * time.Millisecond

func buildAgentsviewCmd(ctx context.Context, binPath string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, binPath, args...)
	procutil.HideConsole(cmd)
	cmd.WaitDelay = agentsviewWaitDelay
	return cmd
}

func runAgentsviewCommand(
	ctx context.Context, timeout time.Duration, binPath string, args ...string,
) ([]byte, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := agentsviewOutput(buildAgentsviewCmd(cmdCtx, binPath, args...))
	// ErrWaitDelay means agentsview exited successfully but a descendant kept
	// the pipes open; the output agentsview wrote is complete.
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return out, err
}

func shouldFallbackFromBatch(err error) bool {
	return exitStderrContains(err, "unknown command", "unknown subcommand", "unknown flag: --no-sync")
}

func exitStderrContains(err error, substrs ...string) bool {
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok || (exitErr.ExitCode() != 1 && exitErr.ExitCode() != 64) {
		return false
	}
	stderr := strings.ToLower(string(exitErr.Stderr))
	for _, s := range substrs {
		if strings.Contains(stderr, s) {
			return true
		}
	}
	return false
}

func handleAgentsviewCLIError(subcmd string, out []byte, err error, allowExit1NotFound bool) error {
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return fmt.Errorf("agentsview %s: %w", subcmd, err)
	}
	// Earlier token-use versions signalled not-found with exit 1 and
	// empty output; later versions use the same 2/3 codes as session usage.
	if allowExit1NotFound && exitErr.ExitCode() == 1 && len(out) == 0 && len(exitErr.Stderr) == 0 {
		return nil
	}
	return agentsviewExitResult(subcmd, exitErr.ExitCode(), string(exitErr.Stderr))
}

func agentsviewExitResult(subcmd string, code int, message string) error {
	// Codes 2 and 3 mean a missing session or missing usage data.
	switch code {
	case 2:
		return nil
	case 3:
		return ErrSessionWithoutUsage
	default:
		return fmt.Errorf("agentsview %s: exit %d: %s", subcmd, code, message)
	}
}

func fetchForSessionHTTP(
	ctx context.Context, sessionID string, cfg FetchConfig,
) (*Usage, error) {
	if sessionID == "" {
		return nil, nil
	}
	endpoint, err := expandEndpoint(cfg.Endpoint, sessionID)
	if err != nil {
		return nil, err
	}

	reqCtx, cancel := cfg.requestContext(ctx)
	defer cancel()

	resp, err := cfg.request(reqCtx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("usage endpoint request: %w", providerRequestError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		detail := strings.TrimSpace(string(body))
		if providerOutageStatus(resp.StatusCode) {
			return nil, fmt.Errorf("%w: usage endpoint HTTP %s: %s", ErrUsageProviderOutage, resp.Status, detail)
		}
		if detail == "" {
			return nil, fmt.Errorf("usage endpoint HTTP %s", resp.Status)
		}
		return nil, fmt.Errorf("usage endpoint HTTP %s: %s", resp.Status, detail)
	}

	var respBody SessionUsagePayload
	if err := json.UnmarshalRead(resp.Body, &respBody); err != nil {
		return nil, fmt.Errorf("parse usage endpoint output: %w", err)
	}
	return foundSessionUsage(respBody)
}

// foundSessionUsage converts the payload of a session the provider returned,
// so a valid payload without usage reports ErrSessionWithoutUsage.
func foundSessionUsage(payload SessionUsagePayload) (*Usage, error) {
	usage, err := UsageFromSessionPayload(payload)
	if err == nil && usage == nil {
		return nil, ErrSessionWithoutUsage
	}
	return usage, err
}

// ValidateEndpoint checks the usage URL without making a request.
func ValidateEndpoint(endpoint string) error {
	_, err := expandEndpoint(endpoint, "example")
	return err
}

func expandEndpoint(template, sessionID string) (string, error) {
	const placeholder = "{session_id}"
	if !strings.Contains(template, placeholder) {
		return "", fmt.Errorf("usage endpoint missing %s placeholder", placeholder)
	}
	endpoint := strings.ReplaceAll(
		template, placeholder, url.PathEscape(sessionID),
	)
	if err := checkRequestURL(endpoint); err != nil {
		return "", fmt.Errorf("usage endpoint URL: %w", err)
	}
	return endpoint, nil
}

// checkRequestURL reports whether an HTTP client can send a request to rawURL.
func checkRequestURL(rawURL string) error {
	u, err := url.ParseRequestURI(rawURL)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("must be an http or https URL with a host, got %q", rawURL)
	}
	return checkRequestPort(u.Port())
}

func checkRequestPort(port string) error {
	if port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return fmt.Errorf("invalid port %q: %w", port, err)
		}
	}
	return nil
}

// UsageFromSessionPayload validates an AgentsView session-usage payload
// and converts it to roborev's stored usage shape. A zero count is valid
// data: some sources record has_token_data with zero totals, and AgentsView's
// HTTP response has no top-level input_tokens, so peak_context_tokens alone
// stands in for the input side.
func UsageFromSessionPayload(resp SessionUsagePayload) (*Usage, error) {
	if resp.HasTokenData == nil {
		return nil, fmt.Errorf("usage endpoint schema: missing has_token_data")
	}
	if resp.HasCost == nil {
		return nil, fmt.Errorf("usage endpoint schema: missing has_cost")
	}

	usage := &Usage{}
	if *resp.HasTokenData {
		if resp.OutputTokens == nil ||
			(resp.PeakContextTokens == nil && resp.InputTokens == nil) {
			return nil, fmt.Errorf("usage endpoint schema: missing token counts")
		}
		usage.OutputTokens = *resp.OutputTokens
		if resp.PeakContextTokens != nil {
			usage.PeakContextTokens = *resp.PeakContextTokens
		}
		if resp.InputTokens != nil {
			usage.InputTokens = *resp.InputTokens
		}
		if resp.CachedInputTokens != nil {
			usage.CachedInputTokens = *resp.CachedInputTokens
		}
	}
	if *resp.HasCost {
		costUSD, ok := resolveCostUSD(resp.CostUSD, resp.Cost)
		if !ok {
			return nil, fmt.Errorf(
				"usage endpoint schema: missing cost_usd or cost.microdollars",
			)
		}
		usage.CostUSD = costUSD
		usage.HasCost = true
	}
	if !usage.HasUsageData() {
		return nil, nil
	}
	return usage, nil
}

// ParseJSON deserializes a token_usage JSON blob from the database.
// Returns nil for empty/null values or a blob carrying no usage data.
func ParseJSON(data string) *Usage {
	if data == "" {
		return nil
	}
	var u Usage
	if err := json.Unmarshal([]byte(data), &u); err != nil {
		return nil
	}
	// Historical rows written during the agentsview cost-shape transition can
	// carry has_cost without cost_usd. Normalize that drift at the parse
	// boundary so every consumer agrees that HasCost means an amount was
	// actually recorded. A non-nil RawMessage preserves an explicit zero while
	// treating both an absent key and JSON null as unpriced.
	if u.HasCost {
		var raw struct {
			CostUSD *jsontext.Value `json:"cost_usd"`
		}
		if err := json.Unmarshal([]byte(data), &raw); err != nil ||
			raw.CostUSD == nil {
			u.HasCost = false
		}
	}
	if !u.HasUsageData() && len(u.ProviderSessionIDs) == 0 && u.ExpectedProviderSessions == 0 {
		return nil
	}
	return &u
}

// HasUsageData reports whether the usage value carries counts or cost data.
func (u Usage) HasUsageData() bool {
	return u.InputTokens != 0 ||
		u.CachedInputTokens != 0 ||
		u.CacheCreationTokens != 0 ||
		u.OutputTokens != 0 ||
		u.PeakContextTokens != 0 ||
		u.HasCost
}

// ParseCodexUsageFile extracts the final Codex turn.completed usage event
// from a raw JSONL job log.
func ParseCodexUsageFile(path string) (*Usage, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	return ParseCodexUsageJSONL(f)
}

type codexUsageEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread_id,omitempty"`
	Usage    struct {
		InputTokens int64 `json:"input_tokens"`
		// OpenAI's input_tokens is inclusive of cached_input_tokens; the
		// two are not disjoint. Stored as-is to stay faithful to the
		// source event.
		CachedInputTokens     int64 `json:"cached_input_tokens"`
		CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
		OutputTokens          int64 `json:"output_tokens"`
	} `json:"usage,omitempty"`
}

// CodexUsageCaptureWriter keeps the last turn.completed usage event written
// to it without retaining the full event stream. Flush processes a trailing
// line that does not end in a newline.
type CodexUsageCaptureWriter struct {
	mu            sync.Mutex
	pending       []byte
	offset        int64
	threadID      string
	usage         *Usage
	usageByThread map[string]*Usage
}

// NewCodexUsageCaptureWriter starts a streaming capture of Codex usage events.
func NewCodexUsageCaptureWriter() *CodexUsageCaptureWriter {
	return &CodexUsageCaptureWriter{}
}

func (w *CodexUsageCaptureWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	written := len(p)
	for len(p) > 0 {
		lineEnd := bytes.IndexByte(p, '\n')
		if lineEnd < 0 {
			w.pending = append(w.pending, p...)
			break
		}
		lineEnd++
		line := p[:lineEnd]
		if len(w.pending) > 0 {
			w.pending = append(w.pending, line...)
			line = w.pending
		}
		w.captureLine(line)
		w.pending = w.pending[:0]
		p = p[lineEnd:]
	}
	return written, nil
}

// Flush captures a final event when the stream ended without a newline.
func (w *CodexUsageCaptureWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		return
	}
	w.captureLine(w.pending)
	w.pending = w.pending[:0]
}

// Usage returns the aggregated usage captured for each thread in the stream.
func (w *CodexUsageCaptureWriter) Usage() *Usage {
	return w.aggregateUsage()
}

func (w *CodexUsageCaptureWriter) aggregateUsage() *Usage {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.usageByThread) == 0 {
		return nil
	}
	aggregate := &Usage{}
	for _, usage := range w.usageByThread {
		aggregate.InputTokens += usage.InputTokens
		aggregate.CachedInputTokens += usage.CachedInputTokens
		aggregate.CacheCreationTokens += usage.CacheCreationTokens
		aggregate.OutputTokens += usage.OutputTokens
		if usage.PeakContextTokens > aggregate.PeakContextTokens {
			aggregate.PeakContextTokens = usage.PeakContextTokens
		}
	}
	if w.usage != nil {
		aggregate.ThreadID = w.usage.ThreadID
		aggregate.EventOffset = w.usage.EventOffset
		aggregate.UsageSource = w.usage.UsageSource
	}
	aggregate.ProviderSessionIDs = make([]string, 0, len(w.usageByThread))
	for sessionID := range w.usageByThread {
		if sessionID != "" {
			aggregate.ProviderSessionIDs = append(aggregate.ProviderSessionIDs, sessionID)
		}
	}
	sort.Strings(aggregate.ProviderSessionIDs)
	aggregate.ExpectedProviderSessions = len(w.usageByThread)
	return aggregate
}

func (w *CodexUsageCaptureWriter) captureLine(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) > 0 {
		var ev codexUsageEvent
		if json.Unmarshal(trimmed, &ev) == nil {
			if ev.ThreadID != "" {
				w.threadID = ev.ThreadID
			}
			if ev.Type == "turn.completed" {
				u := Usage{
					InputTokens:         ev.Usage.InputTokens,
					CachedInputTokens:   ev.Usage.CachedInputTokens,
					CacheCreationTokens: ev.Usage.CacheWriteInputTokens,
					OutputTokens:        ev.Usage.OutputTokens,
					UsageSource:         "job_log_turn_completed",
					ThreadID:            w.threadID,
					EventOffset:         w.offset,
				}
				if ev.ThreadID != "" {
					u.ThreadID = ev.ThreadID
				}
				if u.HasUsageData() {
					w.usage = &u
					if w.usageByThread == nil {
						w.usageByThread = make(map[string]*Usage)
					}
					w.usageByThread[u.ThreadID] = &u
				}
			}
		}
	}
	w.offset += int64(len(line))
}

// ParseCodexUsageJSONL extracts the final Codex turn.completed usage event
// for each thread in an event stream and aggregates their usage. Non-JSON lines
// and unrelated JSON events are ignored.
func ParseCodexUsageJSONL(r io.Reader) (*Usage, error) {
	capture := NewCodexUsageCaptureWriter()
	if _, err := io.Copy(capture, r); err != nil {
		return nil, err
	}
	capture.Flush()
	return capture.aggregateUsage(), nil
}

// ToJSON serializes token usage to JSON for database storage.
func ToJSON(u *Usage) string {
	if u == nil {
		return ""
	}
	data, err := json.Marshal(u)
	if err != nil {
		return ""
	}
	return string(data)
}
