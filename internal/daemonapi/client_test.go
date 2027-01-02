package daemonapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mockAPI(t *testing.T, handler http.HandlerFunc) *HTTPClient {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	ep, err := ParseEndpoint(s.URL)
	require.NoError(t, err, "ParseEndpoint")
	return NewHTTPClient(ep)
}

func writeTestJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	require.NoError(t, json.NewEncoder(w).Encode(v), "encode response")
}

func TestGoalGateClientRetainsRejectionDetails(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"version":1,"status":"error","mode":"block","blocked":true,"findings":[],"error":"Synthetic gate rejection"}`))
			}))
			defer server.Close()
			client := &HTTPClient{baseURL: server.URL, httpClient: server.Client()}
			response, err := client.GoalReview(t.Context(), GoalGateRequest{RepoPath: "/workspace/project"})
			require.ErrorContains(t, err, "Synthetic gate rejection")
			require.NotNil(t, response)
			assert.Equal(t, "error", response.Status)
			assert.True(t, response.Blocked)
		})
	}
}
