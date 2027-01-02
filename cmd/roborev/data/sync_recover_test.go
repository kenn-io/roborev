package data

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/version"
	"go.kenn.io/roborev/pkg/client/generated"
)

func TestSyncRecoverPreparesAndBindsConfirmation(t *testing.T) {
	const (
		dbID   = "11111111-1111-1111-1111-111111111111"
		digest = "deadbeef0123456789"
	)
	var sawPrepare, sawRecover bool
	var gotReq generated.SyncRecoverRequest
	var sawStream string

	clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		switch r.URL.Path {
		case "/api/sync/recover/prepare":
			sawPrepare = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"already_held":true,"target_database_id":%q,"preview_digest":%q,"conflicts":[]}`, dbID, digest)
		case "/api/sync/recover":
			sawRecover = true
			sawStream = r.URL.Query().Get("stream")
			assert.NoError(t, json.UnmarshalRead(r.Body, &gotReq))
			_, _ = fmt.Fprintln(w, `{"type":"progress","phase":"pull","total_jobs":3,"total_revs":2,"total_resps":1}`)
			_, _ = fmt.Fprintln(w, `{"type":"complete","message":"Sync completed","pushed":{"jobs":1,"reviews":1,"responses":0},"pulled":{"jobs":3,"reviews":2,"responses":1}}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	cmd := syncRecoverCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	require.NoError(t, cmd.Execute())

	assert.True(t, sawPrepare)
	assert.True(t, sawRecover)
	assert.Equal(t, "1", sawStream)
	assert.Equal(t, dbID, gotReq.TargetDatabaseID)
	assert.Equal(t, digest, gotReq.PreviewDigest)
	assert.False(t, lifecycle.PendingStartSyncRecoveryHold, "cold-start hold flag must reset after command returns")
	assert.Contains(t, out.String(), "Recovery completed")
	assert.Contains(t, out.String(), "Pushed: 1 jobs, 1 reviews, 0 comments")
	assert.Contains(t, out.String(), "Pulled: 3 jobs, 2 reviews, 1 comments")
}

func TestSyncRecoverDeclineBehaviorRespectsAlreadyHeld(t *testing.T) {
	const conflictsJSON = `[
		{"kind":"close","job_id":10,"job_uuid":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","review_uuid":"bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb","repo_name":"demo","git_ref":"abc1234567890","local_closed":true,"server_closed":false},
		{"kind":"reopen","job_id":11,"job_uuid":"cccccccc-cccc-cccc-cccc-cccccccccccc","review_uuid":"dddddddd-dddd-dddd-dddd-dddddddddddd","repo_name":"demo","git_ref":"def1234567890","local_closed":false,"server_closed":true},
		{"kind":"rerun","job_id":12,"job_uuid":"eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee","repo_name":"demo","git_ref":"9876543210abc","local_status":"queued","server_status":"done"}
	]`

	for _, tc := range []struct {
		name           string
		alreadyHeld    bool
		wantClearHold  bool
		wantOutContain string
	}{
		{
			name:           "pre-existing hold stays on when user declines",
			alreadyHeld:    true,
			wantClearHold:  false,
			wantOutContain: "recovery hold remains active",
		},
		{
			name:           "newly taken hold is released when user declines",
			alreadyHeld:    false,
			wantClearHold:  true,
			wantOutContain: "recovery hold has been released",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sawClearHold, sawRecover bool
			clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/sync/recover/prepare":
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"already_held":%t,"target_database_id":"11111111-1111-1111-1111-111111111111","preview_digest":"abc","conflicts":%s}`, tc.alreadyHeld, conflictsJSON)
				case "/api/sync/recover/clear-hold":
					sawClearHold = true
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"cleared":true}`)
				case "/api/sync/recover":
					sawRecover = true
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))

			cmd := syncRecoverCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetIn(strings.NewReader("n\n"))
			require.NoError(t, cmd.Execute())

			assert.Equal(t, tc.wantClearHold, sawClearHold)
			assert.False(t, sawRecover, "recover must not run when user declines")
			assert.Contains(t, out.String(), "local close")
			assert.Contains(t, out.String(), "local reopen")
			assert.Contains(t, out.String(), "local rerun")
			assert.Contains(t, out.String(), tc.wantOutContain)
		})
	}
}

func TestSyncRecoverYesFlagBypassesConflictPrompt(t *testing.T) {
	var sawRecover bool
	clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sync/recover/prepare":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"already_held":false,"target_database_id":"11111111-1111-1111-1111-111111111111","preview_digest":"abc","conflicts":[{"kind":"close","job_id":10,"job_uuid":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","local_closed":true,"server_closed":false}]}`)
		case "/api/sync/recover":
			sawRecover = true
			_, _ = fmt.Fprintln(w, `{"type":"complete","message":"Recovery completed","pushed":{"jobs":0,"reviews":0,"responses":0},"pulled":{"jobs":1,"reviews":1,"responses":0}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	cmd := syncRecoverCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--yes"})
	require.NoError(t, cmd.Execute())
	assert.True(t, sawRecover)
	assert.Contains(t, out.String(), "local close")
	assert.Contains(t, out.String(), "Recovery completed")
}

func TestSyncRecoverOlderDaemonAndSyncDisabledErrors(t *testing.T) {
	t.Run("older daemon returns 404 without fallback", func(t *testing.T) {
		var sawSyncNow bool
		clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/sync/now" {
				sawSyncNow = true
			}
			w.WriteHeader(http.StatusNotFound)
		}))

		cmd := syncRecoverCmd()
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "older release")
		assert.False(t, sawSyncNow, "must not fall back to /api/sync/now")
	})

	t.Run("sync disabled returns 503", func(t *testing.T) {
		clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"detail":"PostgreSQL sync is not enabled on daemon"}`)
		}))

		cmd := syncRecoverCmd()
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not enabled")
	})

	t.Run("clear-hold calls clear-hold endpoint directly", func(t *testing.T) {
		var sawClearHold bool
		clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/sync/recover/clear-hold" {
				sawClearHold = true
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"cleared":true}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))

		cmd := syncRecoverCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--clear-hold"})
		require.NoError(t, cmd.Execute())
		assert.True(t, sawClearHold)
		assert.Contains(t, out.String(), "cleared")
	})
}

func TestSyncRecoverHelpWarnsAboutDeletedRepos(t *testing.T) {
	cmd := syncRecoverCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"--help"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, buf.String(), "deleted")
	assert.Contains(t, buf.String(), "Older roborev versions ignore the recovery hold")
}

func TestSyncRecoverShowsUpdatedPreviewAndAbortsWhenServerChanges(t *testing.T) {
	clitest.DaemonFromHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sync/recover/prepare":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"already_held":true,"target_database_id":"11111111-1111-1111-1111-111111111111","preview_digest":"old-digest","conflicts":[]}`)
		case "/api/sync/recover":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = fmt.Fprint(w, `{"error":"recovery preview is stale","preview":{"already_held":true,"target_database_id":"11111111-1111-1111-1111-111111111111","preview_digest":"new-digest","conflicts":[{"kind":"close","job_id":42,"job_uuid":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","repo_name":"demo","git_ref":"abc123","local_closed":true,"server_closed":false}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	cmd := syncRecoverCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "recovery preview is stale")
	assert.Contains(t, out.String(), "changed since the preview")
	assert.Contains(t, out.String(), "job #42")
	assert.Contains(t, out.String(), "local close (server is open)")
}

func TestSyncRecoverRefusesOlderOrMultipleLocalDaemons(t *testing.T) {
	origServerAddr, origParsed := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
	origList := lifecycle.ListAllRuntimes
	origStale := lifecycle.RuntimeStale
	origProbe := lifecycle.ProbeDaemonForEnsure
	t.Cleanup(func() {
		lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = origServerAddr, origParsed
		lifecycle.ListAllRuntimes = origList
		lifecycle.RuntimeStale = origStale
		lifecycle.ProbeDaemonForEnsure = origProbe
	})
	lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = "", nil
	lifecycle.RuntimeStale = func(*daemonapi.RuntimeInfo) bool { return false }

	t.Run("older daemon refused before connecting", func(t *testing.T) {
		lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
			return []*daemonapi.RuntimeInfo{{PID: os.Getpid(), Network: "tcp", Address: "127.0.0.1:1", Version: "v0.0.1-old"}}, nil
		}
		lifecycle.ProbeDaemonForEnsure = func(daemonapi.DaemonEndpoint, time.Duration) (*daemonapi.PingInfo, error) {
			return &daemonapi.PingInfo{OK: true, Service: "roborev", Version: "v0.0.1-old"}, nil
		}

		cmd := syncRecoverCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "older or mismatched")
		assert.Contains(t, err.Error(), "ignore the recovery hold")
		assert.Contains(t, out.String(), "older roborev versions ignore the recovery hold")
	})

	t.Run("multiple daemons refused before connecting", func(t *testing.T) {
		lifecycle.ListAllRuntimes = func() ([]*daemonapi.RuntimeInfo, error) {
			return []*daemonapi.RuntimeInfo{
				{PID: os.Getpid(), Network: "tcp", Address: "127.0.0.1:1", Version: version.Version},
				{PID: os.Getpid() + 1, Network: "tcp", Address: "127.0.0.1:2", Version: version.Version},
			}, nil
		}
		lifecycle.ProbeDaemonForEnsure = func(daemonapi.DaemonEndpoint, time.Duration) (*daemonapi.PingInfo, error) {
			return &daemonapi.PingInfo{OK: true, Service: "roborev", Version: version.Version}, nil
		}

		cmd := syncRecoverCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "running roborev daemons")
	})
}
