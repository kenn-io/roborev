package daemon

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// backdatePanelPostClaim forces a panel row's posting_claimed_at older than the
// stale window so the reconcile (and ClaimPanelForPosting's CAS) treats the
// lease as a crashed poster's and reclaims it.
func (h *ciPollerHarness) backdatePanelPostClaim(t *testing.T, id int64) {
	t.Helper()
	_, err := h.DB.ExecContext(t.Context(),
		"UPDATE ci_pr_panels SET posting_claimed_at = datetime('now','-10 minutes') WHERE id = ?", id)
	require.NoError(t, err)
}
