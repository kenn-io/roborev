package daemon

import (
	"encoding/json"
	"net/http"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/promo"
)

const promoClaimPath = "/api/ui/promo/claim"

// handlePromoClaim gives the bundled web UI the one-time Kenn app notice. Only
// the person who owns this daemon gets it, not visitors of a shared one.
func (s *Server) handlePromoClaim(w http.ResponseWriter, r *http.Request) {
	principal, ok := BrowserPrincipalFromContext(r.Context())
	if !ok || !principal.Local || !promo.Claim(config.DataDir(), s.configWatcher.Config().DisablePromo) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Text string `json:"text"`
		URL  string `json:"url"`
	}{promo.Text, promo.URL})
}
