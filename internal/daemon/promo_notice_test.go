package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/browser"
	"go.kenn.io/roborev/internal/promo"
)

func TestPromoClaim(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(name, home)
	}
	t.Setenv(promo.OptOutEnv, "")
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	server, _, _ := newTestServer(t)
	require.NoError(t, os.MkdirAll(config.DataDir(), 0o700))

	claim := func(principal *browser.BrowserPrincipal) *httptest.ResponseRecorder {
		ctx := t.Context()
		if principal != nil {
			ctx = context.WithValue(ctx, browserPrincipalContextKey{}, *principal)
		}
		return serveTelemetryCapture(server.httpServer.Handler,
			httptest.NewRequestWithContext(ctx, http.MethodPost, promoClaimPath, nil))
	}
	local := &browser.BrowserPrincipal{Local: true}

	assert.Equal(t, http.StatusNoContent, claim(nil).Code, "not a browser session")
	assert.Equal(t, http.StatusNoContent, claim(&browser.BrowserPrincipal{}).Code, "visitor of a shared daemon")
	first := claim(local)
	assert.Equal(t, http.StatusOK, first.Code)
	assert.JSONEq(t, `{"text":"`+promo.Text+`","url":"`+promo.URL+`"}`, first.Body.String())
	assert.Equal(t, http.StatusNoContent, claim(local).Code, "already seen")
}
