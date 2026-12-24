package jobtest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

// QuietWindow resolves a quiet-hours window that either contains or
// excludes the instant at (in UTC), for driving throttlePR deterministically.
func QuietWindow(t *testing.T, at time.Time, interval string, active bool) *config.QuietHoursWindow {
	t.Helper()
	u := at.UTC()
	start, end := u.Add(-time.Hour), u.Add(2*time.Hour)
	if !active {
		start, end = u.Add(2*time.Hour), u.Add(3*time.Hour)
	}
	w, err := (&config.QuietHoursConfig{
		Start:            start.Format("15:04"),
		End:              end.Format("15:04"),
		Timezone:         "UTC",
		ThrottleInterval: interval,
	}).Resolve()
	require.NoError(t, err)
	require.NotNil(t, w)
	require.Equal(t, active, w.Active(at), "window activity sanity check")
	return w
}
