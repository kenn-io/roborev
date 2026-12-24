package workerpool

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/tokens"
)

func TestProcessJobRejectsStrictToolsBeforeInvokingAgent(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	const agentName = "strict-tools-worker"
	invoked := false
	agent.RegisterForTest(t, &jobtest.StructuredWorkerTestAgent{
		NameValue: agentName,
		OnPrompt:  func(string, string) { invoked = true },
	})
	require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, ".roborev.toml"), []byte(jobtest.StrictCustomTypeConfig), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, "custom.md"), []byte("Check the citations.\n"), 0o644))

	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, CommitID: commit.ID, GitRef: sha, Agent: agentName, ReviewType: "custom",
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)

	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)

	failed := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.Contains(t, failed.Error, "does not support strict review tools")
	assert.False(t, invoked, "a strict review must not run unrestricted")
}

func TestProcessJobRunsStrictReviewInFreshSession(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{{name: "success"}, {name: "agent failure", err: errors.New("agent crashed")}} {
		t.Run(tt.name, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, ".roborev.toml"), []byte(jobtest.StrictCustomTypeConfig), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, "custom.md"), []byte("Check the citations.\n"), 0o644))
			sha := testutil.GetHeadSHA(t, tc.TmpDir)
			commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
			require.NoError(t, err)
			job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
				RepoID: tc.Repo.ID, CommitID: commit.ID, GitRef: sha, Agent: "strict-tools-session", ReviewType: "custom",
			})
			require.NoError(t, err)
			claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
			require.NoError(t, err)
			_, err = tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET session_id = 'old-session' WHERE id = ?", job.ID)
			require.NoError(t, err)
			claimed.SessionID = "old-session"

			var mcpConfig string
			agent.RegisterForTest(t, &jobtest.StrictWorkerTestAgent{
				StructuredWorkerTestAgent: &jobtest.StructuredWorkerTestAgent{
					NameValue: "strict-tools-session",
					Result:    jsontext.Value(`{"schema_version":4,"summary":"No findings.","verdict":"pass","findings":[]}`),
				},
				Err: tt.err,
				OnReview: func(path string) {
					mcpConfig = path
					assert.FileExists(t, path)
					row, err := tc.DB.GetJobByID(job.ID)
					require.NoError(t, err)
					assert.Empty(t, row.SessionID, "a strict review must not resume a session")
					isolated, err := tc.DB.JobSessionIsolated(t.Context(), job.ID)
					require.NoError(t, err)
					assert.True(t, isolated)
				},
			})

			tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)

			require.NotEmpty(t, mcpConfig, "the worker must prepare the strict agent")
			assert.NoFileExists(t, mcpConfig)
			if tt.err == nil {
				tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
			}
		})
	}
}

func TestProcessJobRecordsStrictClaudeUsageWithoutSavedSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake command uses POSIX permissions")
	}
	tc, claimed := claimStrictClaudeUsageJob(t, `{\"schema_version\":4,\"summary\":\"No findings.\",\"verdict\":\"pass\",\"findings\":[]}`)

	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)

	stored := tc.assertJobStatus(t, claimed.ID, storage.JobStatusDone)
	jobtest.AssertStrictClaudeUsage(t, stored)
}

func TestProcessJobRecordsStrictClaudeUsageWhenReviewFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fake command uses POSIX permissions")
	}
	tc, claimed := claimStrictClaudeUsageJob(t, "not a review")
	claimed = tc.exhaustRetries(t, claimed, jobtest.TestWorkerID, "claude-code")

	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)

	stored := tc.assertJobStatus(t, claimed.ID, storage.JobStatusFailed)
	jobtest.AssertStrictClaudeUsage(t, stored)
}

// claimStrictClaudeUsageJob claims a strict custom review run by a fake
// Claude whose result event carries the given result text, 100 input
// tokens, 20 output tokens, and a $0.25 cost.
func claimStrictClaudeUsageJob(t *testing.T, result string) (*workerTestContext, *storage.ReviewJob) {
	t.Helper()
	tc := newWorkerTestContext(t, 1)
	// Keep the strict review from reading the developer's Claude settings.
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, ".roborev.toml"), []byte(jobtest.StrictCustomTypeConfig), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, "custom.md"), []byte("Check the citations.\n"), 0o644))
	bin := t.TempDir()
	stream := filepath.Join(bin, "stream.jsonl")
	require.NoError(t, os.WriteFile(stream, []byte(
		`{"type":"system","subtype":"init","session_id":"unsaved","permissionMode":"dontAsk","tools":["Read","Glob","Grep","StructuredOutput"],"mcp_servers":[]}`+"\n"+
			`{"type":"result","session_id":"unsaved","result":"`+result+`","usage":{"input_tokens":100,"output_tokens":20},"total_cost_usd":0.25}`+"\n",
	), 0o600))
	claude := filepath.Join(bin, "claude")
	require.NoError(t, os.WriteFile(claude, []byte(`#!/bin/sh
case "$1" in
  *etxtbsy*) exit 0 ;;
  --help) echo '--restricted --tools --allowedTools --strict-mcp-config --mcp-config --permission-mode --permission-prompts --no-session-persistence --disable-slash-commands --json-schema'; exit 0 ;;
esac
cat '`+stream+`'
`), 0o700))
	cfg := config.DefaultConfig()
	cfg.ClaudeCodeCmd = claude
	tc.reconfigurePool(cfg)
	// Strict sessions are not saved, so a session lookup finds nothing.
	tc.Pool.TokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
		return nil, tokens.ErrUsageProviderUnavailable
	}
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	commit, err := tc.DB.GetOrCreateCommit(tc.Repo.ID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)
	_, err = tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, CommitID: commit.ID, GitRef: sha, Agent: "claude-code", ReviewType: "custom",
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)
	return tc, claimed
}
