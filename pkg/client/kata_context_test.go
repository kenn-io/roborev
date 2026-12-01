package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/pkg/client/generated"
)

func TestKataContextErrorThroughGeneratedClient(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		want    error
		notWant error
	}{
		{"unauthorized", http.StatusUnauthorized, "", ErrKataAuthentication, nil},
		{"forbidden", http.StatusForbidden, "", ErrKataAccess, nil},
		{"canceled", http.StatusRequestTimeout, "", context.Canceled, nil},
		{"deadline", http.StatusGatewayTimeout, "", context.DeadlineExceeded, nil},
		{"middleware authentication", http.StatusUnauthorized, `{"error":"daemon authentication required"}`, ErrKataAuthentication, ErrKataAccess},
		{"HTTP status overrides body", http.StatusUnauthorized, `{"status":403}`, ErrKataAuthentication, ErrKataAccess},
		{"nonfatal HTTP status overrides body", http.StatusServiceUnavailable, `{"status":401}`, nil, ErrKataAuthentication},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, contentType := tc.body, "application/json"
			if body == "" {
				status := int64(tc.status)
				problem := generated.ErrorModel{Status: &status}
				require.ErrorIs(t, ClassifyKataContextError(problem), tc.want)
				require.ErrorIs(t, ClassifyKataContextError(runtime.NewClientAPIError(problem)), tc.want)
				body = fmt.Sprintf(`{"status":%d,"detail":"read failed"}`, tc.status)
				contentType = "application/problem+json"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", contentType)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, body)
			}))
			t.Cleanup(server.Close)
			api, err := NewWithHTTPClient(server.URL, server.Client())
			require.NoError(t, err)
			_, err = api.KataPublication(t.Context(), &generated.KataPublicationRequestOptions{Query: &generated.KataPublicationQuery{Issue: new("issue")}})
			require.Error(t, err)
			classified := ClassifyKataContextError(fmt.Errorf("read publication: %w", err))
			if tc.want != nil {
				require.ErrorIs(t, classified, tc.want)
			}
			if tc.notWant != nil {
				require.NotErrorIs(t, classified, tc.notWant)
			}
			require.ErrorIs(t, classified, err)
		})
	}
}
