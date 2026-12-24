// Package realdaemon holds command test fixtures that run the real daemon server.
// They are apart from clitest so that a server edit does not retest every command.
package realdaemon

import (
	"net/http/httptest"
	"testing"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func SetupExperimentServer(t *testing.T) (*storage.DB, *storage.Repo, *httptest.Server) {
	t.Helper()
	db := testutil.OpenTestDB(t)
	repo := testutil.CreateTestRepo(t, db)
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	clitest.PatchServerAddr(t, httpServer.URL)
	return db, repo, httpServer
}
