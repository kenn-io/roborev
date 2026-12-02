package daemon

import (
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
)

func upgradeCutServer(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "reviews.db")
	testenv.CreateV071Database(t, path)
	db, err := storage.Open(path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE reviews SET output = '', structured_output = '{"schema_version":4}' WHERE job_id = 7;
INSERT INTO legacy_reviews (id, job_id, agent, output, created_at, closed, structured_output, migration_error) VALUES (9, 9, 'test', 'archived uniqueword', datetime('now'), 0, '{"schema_version":4}', 'pending')`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	source, err := storage.OpenUpgradeSource(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	ep := DaemonEndpoint{Network: "tcp", Address: listener.Addr().String()}
	server, err := StartUpgradeServer(listener, ep, &config.Config{}, source)
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.Drain(t.Context()) })
	return ep.BaseURL()
}

func TestUpgradeSearchFindsArchivedReview(t *testing.T) {
	base := upgradeCutServer(t)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/search?q=uniqueword&mode=lexical&state=all&limit=20", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var result storage.SearchResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
	require.Len(t, result.Hits, 1)
	assert.EqualValues(t, 9, result.Hits[0].JobID)
}

func TestUpgradeReadInvalidReviewJSON(t *testing.T) {
	base := upgradeCutServer(t)
	for _, tc := range []struct{ path, want string }{
		{"/api/review?job_id=7", `schema_version`},
		{"/api/ui/review-projection?job_id=7", `schema_version`},
		{"/api/review?job_id=9", "archived uniqueword"},
		{"/api/ui/review-projection?job_id=9", "archived uniqueword"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+tc.path, nil)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var body struct {
				Output string `json:"output"`
				Review *struct {
					Output string `json:"output"`
				} `json:"review"`
			}
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
			output := body.Output
			if body.Review != nil {
				output = body.Review.Output
			}
			assert.Contains(t, output, tc.want)
		})
	}
}
