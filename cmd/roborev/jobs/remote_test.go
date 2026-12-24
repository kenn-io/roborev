package jobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/requestsigning"
)

func TestRemoteCLIStreamReconnectsWithFreshSignature(t *testing.T) {
	oldStart, oldMax := lifecycle.PollStartInterval, lifecycle.PollMaxInterval
	lifecycle.PollStartInterval, lifecycle.PollMaxInterval = time.Second, 5*time.Second
	t.Cleanup(func() { lifecycle.PollStartInterval, lifecycle.PollMaxInterval = oldStart, oldMax })
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	secret := make([]byte, 64)
	_, err := rand.Read(secret)
	require.NoError(t, err)
	key := requestsigning.Key{ID: "reader", Secret: secret}
	var mu sync.Mutex
	var nonces []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v, err := requestsigning.VerifyHeaders(r, "https://"+r.Host+r.URL.RequestURI(), map[string]requestsigning.Key{key.ID: key}, time.Now())
		assert.NoError(t, err)
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/history/api/ping":
			_, _ = w.Write([]byte(`{"ok":true,"service":"roborev","version":"test"}`))
		case "/history/api/stream/events":
			mu.Lock()
			nonces = append(nonces, v.Nonce)
			attempt := len(nonces)
			mu.Unlock()
			if attempt >= 10 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if attempt <= 6 || attempt == 9 {
				return
			}
			_, _ = w.Write([]byte("{\"type\":\"review.completed\",\"job_id\":42}\n"))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600))
	t.Setenv("TEST_REMOTE_STREAM_SECRET", hex.EncodeToString(secret))
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), fmt.Appendf(nil, "[remote_client]\nexternal_url='%s'\nkey_id='reader'\nsecret_env='TEST_REMOTE_STREAM_SECRET'\nca_file='%s'\n", server.URL+"/history", caFile), 0o600))
	oldAddr, oldEndpoint := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
	lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = server.URL+"/history", nil
	t.Cleanup(func() { lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = oldAddr, oldEndpoint })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var delays []time.Duration
	// Exercise real TLS signing without wall-clock backoff. Timer behavior is
	// covered separately under synctest; external sockets cannot drive that clock.
	cmd := streamCmdWithWait(func(ctx context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		return ctx.Err()
	})
	cmd.SetContext(ctx)
	var output, notices bytes.Buffer
	cmd.SetErr(&notices)
	cmd.SetOut(clitest.StreamOutputFunc(func(p []byte) (int, error) {
		n, err := output.Write(p)
		if strings.Count(output.String(), "\n") == 2 {
			cancel()
		}
		return n, err
	}))
	require.NoError(t, cmd.Execute())
	t.Run("refused on reconnect", func(t *testing.T) {
		retry := streamCmdWithWait(func(context.Context, time.Duration) error { return nil })
		retry.SilenceUsage = true
		retry.SetErr(&bytes.Buffer{})
		err := retry.Execute()
		require.ErrorContains(t, err, "HTTP 401")
		require.ErrorContains(t, err, "[remote_client]")
	})
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, nonces, 10)
	assert := assert.New(t)
	unique := map[string]bool{}
	for _, nonce := range nonces {
		unique[nonce] = true
	}
	assert.Len(unique, 10)
	assert.Equal(2, strings.Count(output.String(), "\n"))
	assert.Equal([]time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second, 5 * time.Second, time.Second}, delays)
	assert.Equal(1, strings.Count(notices.String(), "reconnect"), "the reconnect notice prints once per stream")
}

func TestRemoteStreamRejectsLocalPathBeforeConnecting(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	t.Chdir(t.TempDir())
	// No client credentials: path filters must fail before daemon probing.
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("[remote_client]\nexternal_url='https://reviews.example.com/history'\n"), 0o600))
	oldAddr, oldEndpoint := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
	lifecycle.ServerAddr = "https://reviews.example.com/history"
	lifecycle.ParsedServerEndpoint = nil
	t.Cleanup(func() { lifecycle.ServerAddr = oldAddr; lifecycle.ParsedServerEndpoint = oldEndpoint })
	cmd := StreamCmd()
	cmd.SetArgs([]string{"--repo", "."})
	require.ErrorContains(t, cmd.Execute(), "remote stream uses server repository grants; local path filters are unavailable")
}

func TestRemoteListAndShowRejectUsageBeforeConnecting(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("[remote_client]\nexternal_url='https://reviews.example.com/history'\n"), 0o600))
	oldAddr, oldEndpoint := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
	lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = "https://reviews.example.com/history", nil
	t.Cleanup(func() { lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint = oldAddr, oldEndpoint })
	for _, tc := range []struct {
		name string
		cmd  func() *cobra.Command
		args []string
		want string
	}{
		{"list_repo", ListCmd, []string{"--repo", "."}, "remote list uses server repository grants"},
		{"list_file", ListCmd, []string{"--file", "example.go"}, "remote list uses server repository grants"},
		{"show_default", ShowCmd, nil, "remote show requires --job"},
		{"show_ref", ShowCmd, []string{"HEAD"}, "remote show requires --job"},
		{"show_invalid_id", ShowCmd, []string{"--job", "invalid"}, "remote show requires a positive numeric job ID"},
		{"show_zero", ShowCmd, []string{"--job", "0"}, "remote show requires a positive numeric job ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := tc.cmd()
			cmd.SetArgs(tc.args)
			require.ErrorContains(t, cmd.Execute(), tc.want)
		})
	}
}

func TestRemoteCLIListOutsideGitUsesNativeSigning(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	t.Chdir(t.TempDir())
	secret := make([]byte, 64)
	_, err := rand.Read(secret)
	require.NoError(t, err)
	key := requestsigning.Key{ID: "reader", Secret: secret}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := requestsigning.VerifyHeaders(r, "https://"+r.Host+r.URL.RequestURI(), map[string]requestsigning.Key{key.ID: key}, time.Now())
		assert.NoError(t, err)
		if err != nil {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/history/api/ping":
			_, _ = w.Write([]byte(`{"ok":true,"service":"roborev","version":"test"}`))
		case "/history/api/jobs":
			assert.Empty(t, r.URL.Query().Get("repo_prefix"))
			assert.Empty(t, r.URL.Query().Get("repo"))
			assert.Empty(t, r.URL.Query().Get("branch"))
			if r.URL.Query().Has("repo_prefix") {
				w.WriteHeader(403)
				return
			}
			_, _ = w.Write([]byte(`{"jobs":[],"has_more":false}`))
		default:
			w.WriteHeader(403)
		}
	}))
	defer server.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600))
	t.Setenv("TEST_REMOTE_SIGNING_SECRET", hex.EncodeToString(secret))
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), fmt.Appendf(nil, "[remote_client]\nexternal_url='%s'\nkey_id='reader'\nsecret_env='TEST_REMOTE_SIGNING_SECRET'\nca_file='%s'\n", server.URL+"/history", caFile), 0o600))
	oldAddr, oldEndpoint := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
	lifecycle.ServerAddr = server.URL + "/history"
	lifecycle.ParsedServerEndpoint = nil
	t.Cleanup(func() { lifecycle.ServerAddr = oldAddr; lifecycle.ParsedServerEndpoint = oldEndpoint })
	cmd := ListCmd()
	cmd.SetArgs([]string{"--json"})
	output := clitest.CaptureStdout(t, func() { require.NoError(t, cmd.Execute()) })
	assert.Contains(t, output, "[]")
}
