package data

import (
	"bytes"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
)

func TestSyncRecoverSendsRecoverQueryAndPrintsTotals(t *testing.T) {
	var sawRecover, sawStream string
	clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/sync/now", r.URL.Path)
		sawRecover = r.URL.Query().Get("recover")
		sawStream = r.URL.Query().Get("stream")
		_, err := fmt.Fprintln(w, `{"type":"progress","phase":"pull","total_jobs":3,"total_revs":2,"total_resps":1}`)
		assert.NoError(t, err)
		_, err = fmt.Fprintln(w, `{"type":"complete","message":"Sync completed","pushed":{"jobs":1,"reviews":1,"responses":0},"pulled":{"jobs":3,"reviews":2,"responses":1}}`)
		assert.NoError(t, err)
	}))

	var err error
	out := clitest.CaptureStdout(t, func() { err = syncRecoverCmd().Execute() })
	require.NoError(t, err)
	assert.Equal(t, "1", sawRecover)
	assert.Equal(t, "1", sawStream)
	assert.False(t, lifecycle.PendingStartSyncRecoveryHold, "cold-start hold flag must reset after command returns")
	assert.Contains(t, out, "Recovery completed")
	assert.Contains(t, out, "Pushed: 1 jobs, 1 reviews, 0 comments")
	assert.Contains(t, out, "Pulled: 3 jobs, 2 reviews, 1 comments")
}

func TestSyncRecoverHelpWarnsAboutDeletedRepos(t *testing.T) {
	cmd := syncRecoverCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"--help"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, buf.String(), "deleted")
}
