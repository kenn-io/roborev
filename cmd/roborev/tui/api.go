package tui

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"go.kenn.io/kit/textcut"

	"go.kenn.io/roborev/internal/daemonapi"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

// errNotFound is returned for 404 daemon API responses.
// Callers can detect it with errors.Is(err, errNotFound).
var errNotFound = errors.New("not found")

// readErrorBody reads a JSON error response body and returns the "error" or "detail" field,
// falling back to the raw body text or HTTP status.
func readErrorBody(body io.Reader, status string) string {
	data, err := io.ReadAll(io.LimitReader(body, 1024+utf8.UTFMax))
	if err != nil || len(data) == 0 {
		return status
	}
	var errResp struct {
		Error  string `json:"error"`
		Detail string `json:"detail"`
	}
	if json.Unmarshal(data, &errResp) == nil {
		if msg := cmp.Or(errResp.Error, errResp.Detail); msg != "" {
			return msg
		}
	}
	if s := strings.TrimSpace(textcut.PrefixBytes(string(data), 1024)); s != "" {
		return s
	}
	return status
}

func newDaemonAPI(
	ep daemonapi.DaemonEndpoint,
	httpClient *http.Client,
) *roborevclient.Client {
	client, err := roborevclient.NewWithHTTPClient(
		ep.BaseURL(),
		httpClient,
	)
	if err != nil {
		panic(fmt.Sprintf("create daemon API client for %q: %v", ep.BaseURL(), err))
	}
	return client
}

// apiStatusError builds the error for a failed daemon API response. A 404
// wraps errNotFound.
func apiStatusError(statusCode int, body []byte) error {
	msg := readErrorBody(bytes.NewReader(body), fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)))
	if statusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %s", errNotFound, msg)
	}
	return errors.New(msg)
}

func decodeAPIBody(body []byte, out any) error {
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

func (m model) apiContext() context.Context {
	return context.Background()
}
