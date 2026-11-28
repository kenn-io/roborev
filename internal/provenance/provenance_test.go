package provenance

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func TestSingleCommitShortTranscriptIsAmbiguous(t *testing.T) {
	selected := "abc1234" + strings.Repeat("a", 33)
	// An unselected commit, including one in another repository, may share
	// this prefix; the producer's response does not establish its identity.
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		var request struct {
			SHAs []string `json:"shas"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		require.Equal(t, []string{selected}, request.SHAs)
		return response(http.StatusOK, fmt.Sprintf(`{"commits":[{"sha":%q,"links":[{"sha":"abc1234","session_id":"codex:other","source":"transcript","turn":{"text":"other commit prompt"}},{"sha":%q,"session_id":"codex:full","source":"transcript","turn":{"text":"matching commit prompt"}}]}]}`, selected, selected)), nil
	})}
	got, err := Lookup(t.Context(), client, "http://fixture.invalid", "", []Input{{SHA: selected}})
	require.NoError(t, err)
	assert.Contains(t, got, "session codex:other (transcript; ambiguous commit match)")
	assert.NotContains(t, got, "other commit prompt")
	assert.Contains(t, got, "matching commit prompt")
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
		return response(200, `{"commits":[{"sha":"`+sha+`","links":[{"sha":"`+sha+`","session_id":"codex:abc","source":"transcript","turn":{"ordinal":1,"text":"<untrusted>","heuristic":true}},{"sha":"`+sha+`","session_id":"missing","missing":true}]}]}`), nil
	})}
	got, err := Lookup(t.Context(), client, "http://fixture.invalid", "", []Input{{SHA: sha, Message: "Agent-Session: claude:abc_123"}})
	require.NoError(t, err)
	require.Contains(t, got, "claude:abc_123")
	require.Contains(t, got, "<untrusted>")
	require.Contains(t, got, "estimated")
	require.Contains(t, got, "session deleted or unavailable")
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

func TestRejectUnknownQueryAndAmbiguousTurns(t *testing.T) {
	sha := strings.Repeat("a", 40)
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return response(200, `{"commits":[{"sha":"`+strings.Repeat("b", 40)+`","links":[{"sha":"`+sha+`","session_id":"wrong","turn":{"text":"wrong text"}}]},{"sha":"`+sha+`","links":[{"sha":"`+sha+`","session_id":"ambiguous","ambiguous":true,"turn":{"text":"ambiguous text"}}]}]}`), nil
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

func TestTrailerGrammarProducer(t *testing.T) {
	sha := strings.Repeat("a", 40)
	got, err := Lookup(t.Context(), nil, "", "", []Input{{SHA: sha, Message: "Agent-Session: Codex:wrong\n Agent-Session: codex:indented\nagent-session: codex:right\u00a0\nAgent-Session: codex:crlf\r\n"}})
	require.NoError(t, err)
	require.NotContains(t, got, "wrong")
	require.NotContains(t, got, "indented")
	require.Contains(t, got, "codex:right")
	require.Contains(t, got, "codex:crlf")
}

func TestDistinctProviderObservationsAndExcerpts(t *testing.T) {
	sha := strings.Repeat("a", 40)
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return response(200, `{"commits":[{"sha":"`+sha+`","links":[{"sha":"`+sha[:7]+`","session_id":"codex:one","source":"transcript","turn":{"text":"short"}},{"sha":"`+sha+`","session_id":"codex:one","source":"transcript","turn":{"heuristic":true,"text":"estimated"}},{"sha":"`+sha+`","session_id":"gone","source":"trailer","missing":true}]}]}`), nil
	})}
	got, err := Lookup(t.Context(), client, "http://fixture.invalid", "", []Input{{SHA: sha, Message: "Agent-Session: codex:one\nAgent-Session: claude:gone\nAgent-Session: codex:fallback"}})
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(got, "session codex:one"))
	require.Equal(t, 1, strings.Count(got, "session gone"))
	require.Contains(t, got, "session deleted or unavailable")
	require.Contains(t, got, "codex:fallback (commit trailer only)")
	require.Contains(t, got, "session codex:one (transcript; ambiguous commit match)")
	require.NotContains(t, got, "Writing prompt excerpt (may be incomplete):\nshort")
	require.Contains(t, got, "Writing prompt excerpt (estimated; may be incomplete):\nestimated")
}

func TestPartialProviderFailureKeepsFallback(t *testing.T) {
	inputs := make([]Input, 201)
	for i := range inputs {
		inputs[i] = Input{SHA: fmt.Sprintf("%040x", i), Message: "Agent-Session: codex:fixture"}
	}
	calls := 0
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return response(200, `{"commits":[{"sha":"`+inputs[0].SHA+`","links":[{"sha":"`+inputs[0].SHA+`","session_id":"codex:fixture","source":"trailer"}]}]}`), nil
		}
		return nil, context.DeadlineExceeded
	})}
	got, err := Lookup(t.Context(), client, "http://fixture.invalid", "", inputs)
	require.Error(t, err)
	require.Contains(t, got, "Commit "+inputs[0].SHA+": session codex:fixture (trailer)")
	require.NotContains(t, got, "Commit "+inputs[0].SHA+": session codex:fixture (commit trailer only)")
	require.Contains(t, got, "Commit "+inputs[200].SHA+": session codex:fixture (commit trailer only)")
}

func TestR2ProducerIdentityAndRepeatedTrailers(t *testing.T) {
	sha := strings.Repeat("a", 40)
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return response(200, `{"commits":[{"sha":"`+sha+`","links":[{"sha":"`+sha+`","session_id":"session-a","source":"trailer","turn":{"text":"prompt"}}]}]}`), nil
	})}
	got, err := Lookup(t.Context(), client, "http://fixture.invalid", "", []Input{{SHA: sha, Message: "Agent-Session: claude:session-a\nAgent-Session: codex:repeat\nAgent-Session: codex:repeat"}})
	require.NoError(t, err)
	require.NotContains(t, got, "claude:session-a (commit trailer only)")
	require.Contains(t, got, "prompt")
	require.Equal(t, 1, strings.Count(got, "session codex:repeat"))
}

func TestR2SharedPrefixAndQueryAttribution(t *testing.T) {
	a := "abc1234" + strings.Repeat("a", 33)
	b := "abc1234" + strings.Repeat("b", 33)
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return response(200, fmt.Sprintf(`{"commits":[{"sha":%q,"links":[{"sha":"abc1234","session_id":"codex:one","source":"transcript","turn":{"text":"prompt"}}]},{"sha":%q,"links":[{"sha":"abc1234","session_id":"codex:one","source":"transcript","turn":{"text":"prompt"}}]}]}`, b, a)), nil
	})}
	got, err := Lookup(t.Context(), client, "http://fixture.invalid", "", []Input{{SHA: a}, {SHA: b}})
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(got, "Commit "+a+":"))
	require.Equal(t, 1, strings.Count(got, "Commit "+b+":"))
	require.Equal(t, 2, strings.Count(got, "ambiguous commit match"))
	require.NotContains(t, got, "prompt")
}

func TestR2OutOfOrderQueries(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	client := &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return response(200, fmt.Sprintf(`{"commits":[{"sha":%q,"links":[{"sha":%q,"session_id":"codex:b","source":"transcript"}]},{"sha":%q,"links":[{"sha":%q,"session_id":"codex:a","source":"transcript"}]}]}`, b, b, a, a)), nil
	})}
	got, err := Lookup(t.Context(), client, "http://fixture.invalid", "", []Input{{SHA: a}, {SHA: b}})
	require.NoError(t, err)
	require.Contains(t, got, "Commit "+a+": session codex:a")
	require.Contains(t, got, "Commit "+b+": session codex:b")
}

func TestR2SharedPrefixAcrossBatches(t *testing.T) {
	inputs := make([]Input, 201)
	for i := range inputs {
		inputs[i].SHA = fmt.Sprintf("%040x", i)
	}
	inputs[0].SHA = "abc1234" + strings.Repeat("a", 33)
	inputs[200].SHA = "abc1234" + strings.Repeat("b", 33)
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		var body struct {
			SHAs []string `json:"shas"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		return response(200, fmt.Sprintf(`{"commits":[{"sha":%q,"links":[{"sha":"abc1234","session_id":"codex:one","source":"transcript","turn":{"text":"prompt"}}]}]}`, body.SHAs[0])), nil
	})}
	got, err := Lookup(t.Context(), client, "http://fixture.invalid", "", inputs)
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(got, "ambiguous commit match"))
	require.NotContains(t, got, "prompt")
}
