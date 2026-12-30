//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/jobcost"
	"go.kenn.io/roborev/internal/storage/pgsync"
	"go.kenn.io/roborev/internal/storage/reports"
	"go.kenn.io/roborev/internal/testutil"
)

func TestExplicitRepoFilters(t *testing.T) {
	db := testutil.OpenTestDB(t)
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	clitest.DaemonFromHandler(t, server.Handler())
	_, linked := clitest.SetupWorktree(t)
	linked, err := filepath.EvalSymlinks(linked)
	require.NoError(t, err)
	repo, err := db.GetOrCreateRepo(linked)
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "HEAD", Branch: "wt-branch", Agent: "test"})
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, db.MarkJobAgentInvoked(job.ID, "worker", "test"))
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "test", "prompt", "review"))
	t.Chdir(linked)
	const synced = "github.com/org/synced"
	_, err = pgsync.GetOrCreateRepoByIdentity(db, synced, "")
	require.NoError(t, err)
	gone := t.TempDir()
	for _, path := range []string{gone, "C:/archives/project"} {
		_, err := db.GetOrCreateRepo(path)
		require.NoError(t, err)
	}
	require.NoError(t, os.Remove(gone))
	unknown := testutil.NewGitRepo(t)
	for _, cmd := range [][]string{{"report", "cost"}, {"report", "summary"}, {"job", "list"}} {
		for _, tc := range []struct {
			name, path string
			code       int
		}{
			{"dot", ".", 0},
			{"missing", filepath.Join(linked, "missing"), 4},
			{"unknown", unknown.Root, 4},
			{"removed", gone, 0},
			{"synced", synced, 0},
			{"windows", "C:/archives/project", 0},
		} {
			if cmd[0] == "report" && tc.name != "dot" && tc.name != "unknown" {
				continue
			}
			t.Run(strings.Join(cmd, " ")+"/"+tc.name, func(t *testing.T) {
				root := newRootCmd()
				var stderr, stdout bytes.Buffer
				root.SetErr(&stderr)
				root.SetOut(&stdout)
				out := clitest.CaptureStdout(t, func() {
					assert.Equal(t, tc.code, cli.Execute(root, append(cmd, "--json", "--repo", tc.path)), stderr.String())
				})
				if tc.code != 0 {
					assert.Empty(t, out+stdout.String())
					var failure struct {
						Error struct {
							Message string `json:"message"`
							Hint    string `json:"hint"`
						} `json:"error"`
					}
					require.NoError(t, json.Unmarshal(stderr.Bytes(), &failure), stderr.String())
					assert.Contains(t, failure.Error.Message, tc.path)
					assert.Contains(t, failure.Error.Hint, "roborev repo list")
				} else if tc.name == "dot" {
					switch cmd[1] {
					case "cost":
						var cost jobcost.CostAggregate
						require.NoError(t, json.Unmarshal([]byte(out), &cost))
						assert.Equal(t, 1, cost.JobsTotal)
					case "summary":
						var summary reports.Summary
						require.NoError(t, json.Unmarshal([]byte(out), &summary))
						assert.Equal(t, 1, summary.Overview.Total)
					case "list":
						var jobs []storage.ReviewJob
						require.NoError(t, json.Unmarshal([]byte(out), &jobs))
						require.Len(t, jobs, 1)
						assert.Equal(t, job.ID, jobs[0].ID)
					}
				}
			})
		}
	}
}
