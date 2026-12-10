package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cenkalti/backoff/v7"
	googlegithub "github.com/google/go-github/v93/github"
	"golang.org/x/net/http2"
)

var errSecondaryCooldown = errors.New("rate limit cooldown")

var secondaryCooldowns = struct {
	sync.Mutex
	until map[cooldownKey]time.Time
}{until: make(map[cooldownKey]time.Time)}

type cooldownKey struct{ base, token string }

type limitTransport struct {
	next http.RoundTripper
	key  cooldownKey
}

func (t *limitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	secondaryCooldowns.Lock()
	until := secondaryCooldowns.until[t.key]
	if time.Now().Before(until) {
		secondaryCooldowns.Unlock()
		return nil, errSecondaryCooldown
	}
	delete(secondaryCooldowns.until, t.key)
	secondaryCooldowns.Unlock()

	resp, err := t.next.RoundTrip(req)
	if err == nil && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) {
		body := resp.Body
		failure := googlegithub.CheckResponse(resp)
		// CheckResponse replaces the body with a readable copy.
		body.Close()
		if _, ok := errors.AsType[*googlegithub.AbuseRateLimitError](failure); ok {
			response := &googlegithub.Response{Response: resp}
			delay, ok := readRetryAfter(nil, response)
			if !ok {
				// GitHub requires at least one minute without Retry-After.
				// https://github.com/github/docs/blob/29d8e509cb8d1d94269e27f3a23d8fc364c14e82/content/rest/using-the-rest-api/best-practices-for-using-the-rest-api.md#handle-rate-limit-errors-appropriately
				delay = time.Minute
			}
			until := time.Now().Add(delay)
			secondaryCooldowns.Lock()
			if until.After(secondaryCooldowns.until[t.key]) {
				secondaryCooldowns.until[t.key] = until
			}
			secondaryCooldowns.Unlock()
		}
	}
	return resp, err
}

// readFailure retains typed SDK errors for callers while keeping provider text,
// URLs, and credentials out of daemon diagnostics.
type readFailure struct {
	operation string
	detail    string
	err       error
	// retryable failures are retried at once; recoverable ones may succeed on a
	// later poll, which also covers secondary rate limits and their cooldown.
	retryable   bool
	recoverable bool
}

func (e *readFailure) Error() string { return e.operation + ": " + e.detail }
func (e *readFailure) Unwrap() error { return e.err }

// ReadErrorSummary returns safe operation and failure details for GitHub reads.
// Unknown errors have no summary; their text may contain subprocess output.
func ReadErrorSummary(err error) string {
	if failure, ok := errors.AsType[*readFailure](err); ok {
		return failure.Error()
	}
	return ""
}

// IsRecoverableRead reports whether err is a GitHub read failure that a later
// poll may resolve: a timeout, connection interruption, rate limit (including
// secondary limits and their cooldown), or HTTP 5xx. Canceled reads and
// permanent failures return false.
func IsRecoverableRead(err error) bool {
	failure, ok := errors.AsType[*readFailure](err)
	return ok && failure.recoverable
}

// readGitHub owns retries for SDK GET calls. Each invocation creates its own
// response decoder and HTTP timeout, so partial bodies never escape an attempt.
func readGitHub[T any](ctx context.Context, operation string, read func() (T, *googlegithub.Response, error)) (T, *googlegithub.Response, error) {
	var response *googlegithub.Response
	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval = time.Second
	policy.MaxInterval = 8 * time.Second
	result, err := backoff.Retry(ctx, func() (T, error) {
		var zero T
		if err := ctx.Err(); err != nil {
			return zero, backoff.Permanent(err)
		}
		value, resp, err := read()
		response = resp
		if err == nil {
			return value, nil
		}
		retryable := retryableRead(err, resp)
		_, secondaryLimit := errors.AsType[*googlegithub.AbuseRateLimitError](err)
		failure := &readFailure{
			operation: operation, detail: readFailureDetail(err, resp), err: err,
			retryable: retryable, recoverable: retryable || secondaryLimit || errors.Is(err, errSecondaryCooldown),
		}
		if ctx.Err() != nil {
			return zero, backoff.Permanent(&readFailure{operation: operation, detail: readFailureDetail(ctx.Err(), nil), err: ctx.Err()})
		}
		if !failure.retryable {
			return zero, backoff.Permanent(failure)
		}
		if delay, ok := readRetryAfter(err, resp); ok {
			return zero, backoff.RetryAfter(delay, failure)
		}
		return zero, failure
	}, backoff.WithBackOff(policy), backoff.WithMaxTries(4), backoff.WithMaxElapsedTime(2*time.Minute), backoff.WithNotify(func(err error, delay time.Duration) {
		log.Printf("GitHub read retry: %s; retrying in %s", ReadErrorSummary(err), delay.Round(time.Millisecond))
	}))
	if err != nil {
		if ctx.Err() != nil {
			return result, response, &readFailure{operation: operation, detail: readFailureDetail(ctx.Err(), nil), err: ctx.Err()}
		}
		return result, response, backoff.AsRetryError(err).LastErr
	}
	return result, response, nil
}

// IsConnectionInterruption reports whether err is a non-timeout connection or
// HTTP/2 stream interruption (such as an evicted dead pooled connection) where
// redialing immediately can succeed. Client timeouts return false so callers
// holding shared locks do not repeat a full wait against a slow server.
func IsConnectionInterruption(err error) bool {
	if isHTTP2StreamInterruption(err) || isHTTP2ConnectionLost(err) {
		return true
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok {
		return !opErr.Timeout()
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

func retryableRead(err error, resp *googlegithub.Response) bool {
	if IsConnectionInterruption(err) {
		return true
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return true
	}
	if _, ok := errors.AsType[*googlegithub.RateLimitError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*googlegithub.AbuseRateLimitError](err); ok {
		_, hasDelay := readRetryAfter(err, resp)
		return hasDelay
	}
	if resp != nil {
		return RetryableHTTPStatus(resp.StatusCode)
	}
	return false
}

// RetryableHTTPStatus reports whether an HTTP response may succeed on retry.
func RetryableHTTPStatus(code int) bool {
	switch code {
	case 408, 429, 500, 502, 503, 504:
		return true
	}
	return false
}

func readFailureDetail(err error, resp *googlegithub.Response) string {
	var networkError net.Error
	switch {
	case errors.Is(err, errSecondaryCooldown):
		return "rate limit cooldown"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &networkError) && networkError.Timeout():
		return "timeout"
	case isHTTP2StreamInterruption(err), isHTTP2ConnectionLost(err), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "network interruption"
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return "network interruption"
	}
	if resp != nil {
		status := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if resp.StatusCode == 429 {
			return "rate limit (" + status + ")"
		}
		if _, ok := errors.AsType[*googlegithub.RateLimitError](err); ok {
			return "rate limit (" + status + ")"
		}
		if _, ok := errors.AsType[*googlegithub.AbuseRateLimitError](err); ok {
			return "rate limit (" + status + ")"
		}
		if resp.StatusCode >= 400 {
			return status
		}
	}
	return "invalid response"
}

func readRetryAfter(err error, resp *googlegithub.Response) (time.Duration, bool) {
	if resp != nil {
		value := resp.Header.Get("Retry-After")
		if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
			return time.Duration(seconds) * time.Second, true
		}
		if at, err := http.ParseTime(value); err == nil {
			return max(time.Until(at), 0), true
		}
	}
	if rate, ok := errors.AsType[*googlegithub.RateLimitError](err); ok {
		return max(time.Until(rate.Rate.Reset.Time), 0), true
	}
	return 0, false
}

func isHTTP2StreamInterruption(err error) bool {
	if stream, ok := errors.AsType[http2.StreamError](err); ok {
		switch stream.Code {
		case http2.ErrCodeCancel, http2.ErrCodeRefusedStream, http2.ErrCodeInternal:
			return true
		}
	}
	return false
}

// isHTTP2ConnectionLost matches net/http's unexported lost-ping close error
// ("http2: client connection lost"), which has no exported sentinel or type.
func isHTTP2ConnectionLost(err error) bool {
	return err != nil && strings.Contains(err.Error(), "http2: client connection lost")
}
