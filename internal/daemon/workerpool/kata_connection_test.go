package workerpool

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/kata/katafake"
	"go.kenn.io/roborev/internal/testutil"
)

// A review's prompt takes Kata context from the bound project through the
// connection. An unbound repository gets none, even though default_project
// names a project with open issues.
func TestProcessJobReadsKataContextThroughTheConnection(t *testing.T) {
	for _, tt := range []struct {
		name  string
		bound bool
	}{
		{"bound repository", true},
		{"unbound repository", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := katafake.New(t)
			fake.AddIssue(7, "abc4", "Task from the Kata project", "")
			tc := newWorkerTestContext(t, 1)
			cfg := tc.Pool.CfgGetter.Config()
			cfg.KataContext.Mode = config.KataModeOpen
			cfg.Integrations.Kata = config.KataIntegrationConfig{
				Enabled: true, Endpoint: fake.URL(), APIKey: "synthetic-kata-credential", DefaultProject: "reviews",
			}
			if tt.bound {
				jobtest.BindToReviews(t, tc.GitRepo, fake)
			}
			var captured string
			reviewer := &agent.FakeAgent{
				NameStr: "kata-context-" + strings.ReplaceAll(tt.name, " ", "-"),
				ReviewFn: func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
					captured = p
					return string(testutil.ReviewFixtureJSON("No issues found.")), nil
				},
			}
			agent.RegisterForTest(t, reviewer)
			sha := tc.GitRepo.CommitFile("feature.go", "package feature\n", "add feature")
			job := tc.createAndClaimJobWithAgent(t, sha, jobtest.TestWorkerID, reviewer.NameStr)
			tc.Pool.ProcessJob(jobtest.TestWorkerID, job)

			require.NotEmpty(t, captured, "the review ran")
			if tt.bound {
				assert.Contains(t, captured, "Task from the Kata project")
				return
			}
			assert.NotContains(t, captured, "Task from the Kata project")
			assert.Empty(t, fake.AllRequests(), "an unbound repository reads nothing from Kata")
		})
	}
}
