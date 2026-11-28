package provenance

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}
func TestProducerResponseAndTrailerFallback(t *testing.T) {
	sha := strings.Repeat("a", 64)
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "/api/v1/commits/sessions", r.URL.Path)
		var body struct {
			SHAs []string `json:"shas"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		require.Equal(t, []string{sha}, body.SHAs)
		return response(200, `{"commits":[{"sha":"`+sha+`","links":[{"sha":"`+sha+`","session_id":"codex:abc","source":"transcript","turn":{"ordinal":1,"text":"<untrusted>","heuristic":true}},{"sha":"`+sha+`","session_id":"claude:missing","missing":true,"turn":{"text":"secret"}}]}]}`), nil
	})}
	got, err := Lookup(t.Context(), client, "http://fixture.invalid", "", []Input{{SHA: sha, Message: "Agent-Session: claude:abc_123"}})
	require.NoError(t, err)
	require.Contains(t, got, "claude:abc_123")
	require.Contains(t, got, "<untrusted>")
	require.Contains(t, got, "estimated")
	require.NotContains(t, got, "secret")
}
func TestFallbackOnProviderError(t *testing.T) {
	for _, status := range []int{404, 501, 400} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) { return response(status, ""), nil })}
			got, err := Lookup(t.Context(), client, "http://fixture.invalid", "", []Input{{SHA: strings.Repeat("a", 40), Message: "Agent-Session: claude:fixture"}})
			require.Contains(t, got, "claude:fixture")
			if status == 400 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
func TestRejectUnrelatedAndAmbiguousTurns(t *testing.T) {
	sha := strings.Repeat("a", 40)
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return response(200, `{"commits":[{"sha":"`+sha+`","links":[{"sha":"`+strings.Repeat("b", 40)+`","session_id":"wrong","turn":{"text":"wrong text"}},{"sha":"`+sha+`","session_id":"ambiguous","ambiguous":true,"turn":{"text":"ambiguous text"}}]}]}`), nil
	})}
	got, err := Lookup(t.Context(), client, "http://fixture.invalid", "", []Input{{SHA: sha}})
	require.NoError(t, err)
	require.NotContains(t, got, "wrong text")
	require.NotContains(t, got, "ambiguous text")
}
func TestDeadlineStopsBatchesAndKeepsTrailers(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, context.DeadlineExceeded })}
	inputs := make([]Input, 201)
	for i := range inputs {
		inputs[i] = Input{SHA: fmt.Sprintf("%040x", i), Message: "Agent-Session: codex:fixture"}
	}
	got, err := Lookup(t.Context(), client, "http://fixture.invalid", "", inputs)
	require.Error(t, err)
	require.Equal(t, 1, calls)
	require.Contains(t, got, "codex:fixture")
}

func TestBatchLimitAndRedirect(t *testing.T) {
	inputs := make([]Input, 201)
	for i := range inputs {
		inputs[i].SHA = fmt.Sprintf("%040x", i)
	}
	var sizes []int
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		var body struct {
			SHAs []string `json:"shas"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		sizes = append(sizes, len(body.SHAs))
		return response(200, `{"commits":[]}`), nil
	})}
	_, err := Lookup(t.Context(), client, "http://fixture.invalid", "", inputs)
	require.NoError(t, err)
	require.Equal(t, []int{200, 1}, sizes)
	calls := 0
	client.Transport = transportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		r := response(302, "")
		r.Header.Set("Location", "http://other.invalid")
		return r, nil
	})
	_, err = Lookup(t.Context(), client, "http://fixture.invalid", "secret", inputs[:1])
	require.Error(t, err)
	require.Equal(t, 1, calls)
}
