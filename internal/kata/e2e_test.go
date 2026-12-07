//go:build kata

package kata_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/kata/katatest"
)

// TestCLIClientE2E proves the isolation: with
// KATA_SERVER pointing at a closed port and a token and identity in the
// environment, the full client flow still reaches only the disposable daemon.
func TestCLIClientE2E(t *testing.T) {
	bin, err := exec.LookPath("kata")
	if err != nil {
		t.Skip("kata not on PATH")
	}
	t.Run("archive attachment reuse", func(t *testing.T) {
		for _, tc := range []struct {
			version string
			uploads int
		}{
			{"0.47.0", 1},
			{"0.46.0", 0},
		} {
			t.Run(tc.version, func(t *testing.T) {
				var project, body, reuse, name string
				uploads := 0
				var mu sync.Mutex
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/api/v1/health":
						fmt.Fprintf(w, `{"ok":true,"api_schema_version":%q}`, tc.version)
					case "/api/v1/projects/resolve":
						var req struct {
							Name string `json:"name"`
						}
						_ = json.NewDecoder(r.Body).Decode(&req)
						mu.Lock()
						project = req.Name
						mu.Unlock()
						_, _ = io.WriteString(w, `{"project":{"id":1,"name":"demo"}}`)
					case "/api/v1/projects/1/issues/abc4/attachments":
						data, _ := io.ReadAll(r.Body)
						mu.Lock()
						uploads++
						body = string(data)
						reuse = r.URL.Query().Get("reuse_existing")
						name = r.URL.Query().Get("name")
						mu.Unlock()
						_, _ = io.WriteString(w, `{"attachment_id":"attachment.test"}`)
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()

				home := t.TempDir()
				env := []string{
					"HOME=" + home,
					"XDG_CONFIG_HOME=" + home + "/config",
					"XDG_CACHE_HOME=" + home + "/cache",
					"KATA_SERVER=" + server.URL,
					"USER=fixture",
					"PATH=" + filepath.Dir(bin) + string(os.PathListSeparator) + os.Getenv("PATH"),
				}
				c := kata.NewCLIClientWithEnv(home, env)
				err := c.ArchiveRubric(t.Context(), "demo", kata.ArchiveIssue{UID: "uid1", ShortID: "abc4"}, "rubric.md", []byte("rubric\n"))
				if tc.uploads == 1 {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, kata.ErrDaemonAPITooOld)
				}
				mu.Lock()
				projectGot, uploadsGot := project, uploads
				bodyGot, reuseGot, nameGot := body, reuse, name
				mu.Unlock()
				assert.Equal(t, "demo", projectGot)
				assert.Equal(t, tc.uploads, uploadsGot)
				if tc.uploads == 1 {
					assert.Equal(t, "rubric\n", bodyGot)
					assert.Equal(t, "true", reuseGot)
					assert.Equal(t, "rubric.md", nameGot)
				}
			})
		}
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closedAddr := listener.Addr().String()
	require.NoError(t, listener.Close())

	t.Setenv("KATA_SERVER", "http://"+closedAddr)
	t.Setenv("KATA_AUTH_TOKEN", "inherited-token")
	t.Setenv("KATA_AUTHOR", "inherited-author")
	t.Setenv("KATA_TEAMMATE", "inherited-teammate")
	t.Setenv("KATA_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	k := katatest.StartReal(t, ctx)
	repo, env := k.Repo, k.Env

	c := kata.NewCLIClientWithEnv(repo, env)

	// Binding reads the .kata.toml that `kata init` wrote.
	b, err := c.Binding(ctx)
	require.NoError(t, err)
	assert.Equal(t, "e2etest", b.Project)

	// Create, then create again with the same idempotency key.
	req := kata.CreateReq{Title: "seed task", Body: "do the thing", Project: "e2etest", IdempotencyKey: "e2e:1"}
	res, err := c.Create(ctx, req)
	require.NoError(t, err)
	require.NotEmpty(t, res.ShortID)
	assert.False(t, res.Reused)

	res2, err := c.Create(ctx, req)
	require.NoError(t, err)
	assert.True(t, res2.Reused, "same idempotency-key must reuse")
	assert.Equal(t, res.ShortID, res2.ShortID)

	// List returns the created issue.
	issues, err := c.List(ctx, kata.ListOpts{Status: "open"})
	require.NoError(t, err)
	var found bool
	for _, iss := range issues {
		if iss.ShortID == res.ShortID {
			found = true
		}
	}
	assert.True(t, found, "created issue should appear in open list")

	// Show returns the issue detail.
	iss, err := c.Show(ctx, res.ShortID)
	require.NoError(t, err)
	assert.Equal(t, "seed task", iss.Title)
	assert.Contains(t, iss.Body, "do the thing")
}
