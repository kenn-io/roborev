package cipoll

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkCIPollSkippedPRs(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			b.Setenv("GH_TOKEN", "test-token")
			h := newCIPollerHarness(b, "https://github.com/acme/api.git")
			h.Cfg.CI.SkipDrafts = true
			prs := make([]GhPR, n)
			for i := range prs {
				prs[i] = GhPR{Number: i + 1, HeadRefOid: fmt.Sprintf("head-%d", i), Draft: true}
			}
			h.Poller.ListOpenPRsFn = func(context.Context, string) ([]GhPR, error) { return prs, nil }
			var reads atomic.Int64
			api := httptest.NewTestServer(b, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/status"):
					reads.Add(1)
					fmt.Fprint(w, `{"statuses":[{"context":"roborev","state":"success","description":"Review skipped: draft"}]}`)
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/check-runs"):
					reads.Add(1)
					fmt.Fprint(w, `{"check_runs":[{"id":1,"status":"completed","conclusion":"skipped","output":{"summary":"Review skipped: draft"}}]}`)
				default:
					b.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			transport := http.DefaultTransport
			http.DefaultTransport = api.Client().Transport
			b.Cleanup(func() { http.DefaultTransport = transport })
			h.Poller.GithubAPIURL = api.URL + "/api/v3"
			h.Poller.SetCommitStatusFn = nil
			// Exercise the real Checks API without provisioning GitHub App credentials.
			h.Poller.SetSkippedCheckFn = func(repo, sha, summary string) error {
				client, err := h.Poller.githubClientForRepo(repo)
				if err != nil {
					return err
				}
				return client.EnsureSkippedCheckRun(b.Context(), repo, sha, 0, summary)
			}
			require.NoError(b, h.Poller.PollRepo(b.Context(), "acme/api", h.Cfg))
			require.Equal(b, int64(2*n), reads.Swap(0), "warm poll reads both GitHub channels")
			for b.Loop() {
				require.NoError(b, h.Poller.PollRepo(b.Context(), "acme/api", h.Cfg))
			}
			b.ReportMetric(float64(reads.Load())/float64(b.N), "GETs/poll")
		})
	}
}
