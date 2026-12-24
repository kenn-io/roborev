package session

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestAuthCLIJobLookup(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`auth_key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`), 0o600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jobs":[{"id":23,"status":"done"}]}`))
	}))
	defer server.Close()
	oldAddr, oldEndpoint := lifecycle.ServerAddr, lifecycle.ParsedServerEndpoint
	lifecycle.ServerAddr = strings.TrimPrefix(server.URL, "http://")
	lifecycle.ParsedServerEndpoint = nil
	t.Cleanup(func() { lifecycle.ServerAddr = oldAddr; lifecycle.ParsedServerEndpoint = oldEndpoint })
	job, err := FindJobForCommit(t.Context(), t.TempDir(), "abc123")
	require.NoError(t, err)
	require.NotNil(t, job)
	assert.EqualValues(t, 23, job.ID)
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`auth_key = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"`), 0o600))
	_, err = FindJobForCommit(t.Context(), t.TempDir(), "abc123")
	require.ErrorContains(t, err, "401 Unauthorized")
}

func TestFoldedReviewFollowupServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("[remote_client]\nexternal_url='https://example.org/history'\n"), 0o600))
	doc := structuredreview.Document{Summary: "Summary", Findings: []structuredreview.Finding{{Severity: "low", Nit: true, Problem: "nit", Fix: "fix"}}}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	var structured storage.StructuredOutput
	require.NoError(t, json.Unmarshal(raw, &structured))
	review := &storage.Review{JobID: 7, Job: &storage.ReviewJob{ID: 7}, Output: doc.Markdown(""), StructuredOutput: structured}
	oldAddr, oldSkill := lifecycle.ServerAddr, FromSkill
	t.Cleanup(func() { lifecycle.ServerAddr, FromSkill = oldAddr, oldSkill })
	FromSkill = false
	for _, addr := range []string{"127.0.0.1:7374", "unix:///tmp/review's socket", "https://example.org/history"} {
		t.Run(addr, func(t *testing.T) {
			ep, err := daemonapi.ParseEndpoint(addr)
			require.NoError(t, err)
			lifecycle.ServerAddr = addr
			_, command, found := strings.Cut(ReviewText(review, false, ep), "\n  ")
			require.True(t, found)
			out, err := exec.CommandContext(t.Context(), "sh", "-c", "roborev() { printf '%s\\n' \"$@\"; }; "+command).Output()
			require.NoError(t, err)
			assert.Equal(t, []string{"--server", addr, "job", "show", "--job", "7", "--all"}, strings.Split(strings.TrimSpace(string(out)), "\n"))
		})
	}
}
