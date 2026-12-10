package github

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"
)

// readTimingTransport logs how far a GitHub response got when it fails. A
// timeout alone cannot show whether GitHub was slow to answer or the body was
// slow to arrive; the time to headers and the bytes received can.
type readTimingTransport struct{ next http.RoundTripper }

func (t readTimingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		if reason, ok := stopReason(req, err); ok {
			log.Printf("GitHub %s %s: no response after %s: %s",
				req.Method, req.URL.Path, time.Since(start).Round(time.Millisecond), reason)
		}
		return nil, err
	}
	resp.Body = &timedBody{
		ReadCloser: resp.Body, req: req, start: start,
		headers: time.Since(start), length: resp.ContentLength,
	}
	return resp, nil
}

// timedBody counts the bytes read so a failed read can report its progress.
type timedBody struct {
	io.ReadCloser
	req     *http.Request
	start   time.Time
	headers time.Duration
	length  int64
	read    int64
	logged  bool
}

func (b *timedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read += int64(n)
	if err == nil || errors.Is(err, io.EOF) || b.logged {
		return n, err
	}
	b.logged = true
	if reason, ok := stopReason(b.req, err); ok {
		total := "unknown"
		if b.length >= 0 {
			total = strconv.FormatInt(b.length, 10)
		}
		log.Printf("GitHub %s %s: body stopped after %s (headers after %s, %d of %s bytes): %s",
			b.req.Method, b.req.URL.Path, time.Since(b.start).Round(time.Millisecond),
			b.headers.Round(time.Millisecond), b.read, total, reason)
	}
	return n, err
}

// stopReason names why an exchange stopped. It prefers the request context's
// error. Once the request context's deadline has passed, the client's own
// cancel errors name a timeout, because its timer can cancel the transport
// before the context reports the deadline. Other errors keep their own name.
// It returns false when the caller canceled on purpose.
func stopReason(req *http.Request, err error) (string, bool) {
	if ctxErr := req.Context().Err(); ctxErr != nil {
		err = ctxErr
	}
	if errors.Is(err, context.Canceled) {
		return "", false
	}
	if isClientCancel(err) {
		if deadline, ok := req.Context().Deadline(); ok && !time.Now().Before(deadline) {
			return "timeout", true
		}
	}
	return readFailureDetail(err, nil), true
}

// isClientCancel matches the errors http.Client's own timer produces ahead of
// the context. net/http exports neither.
func isClientCancel(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return msg == "net/http: request canceled" ||
		msg == "net/http: request canceled while waiting for connection"
}
