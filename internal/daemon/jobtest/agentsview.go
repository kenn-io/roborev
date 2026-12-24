package jobtest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/config"
)

func AgentsViewFixture(t *testing.T) *config.Config {
	t.Helper()
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "fixture-token")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer fixture-token", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/api/v1/sessions/raw-id/usage":
			w.WriteHeader(404)
		case "/api/v1/session-ids/resolve":
			assert.Equal(t, "raw-id", r.URL.Query().Get("partial"))
			fmt.Fprint(w, `{"raw_suffix":true,"ids":["codex:raw-id"]}`)
		case "/api/v1/sessions/codex:raw-id/usage":
			assert.Equal(t, "true", r.URL.Query().Get("subagents"))
			fmt.Fprint(w, `{"has_token_data":false,"has_cost":true,"cost_usd":0.75}`)
		default:
			assert.Contains(t, []string{"/api/v1/sessions/raw-id/usage", "/api/v1/session-ids/resolve", "/api/v1/sessions/codex:raw-id/usage"}, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := config.DefaultConfig()
	cfg.AgentsView.URL = srv.URL
	return cfg
}
