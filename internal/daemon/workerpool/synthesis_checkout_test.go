package workerpool

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestLocalSynthesisCheckoutSurvivesCallerRemoval(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)
	tc.Pool.CfgGetter.Config().IsolateReviews = true
	tc.GitRepo.CommitFile("marker.txt", "reviewed\n", "head")
	caller := filepath.Join(t.TempDir(), "caller")
	tc.GitRepo.Run("worktree", "add", "--detach", caller, "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(caller, ".roborev.toml"), []byte("max_prompt_size=4096\nsnapshot_dir='review-snapshots'"), 0o600))
	started := make(chan string, 1)
	release := make(chan struct{})
	done := make(chan struct{})
	const synthAgent = "isolated-synthesis-reader"
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: synthAgent, ReviewFn: func(ctx context.Context, path, ref, prompt string, out io.Writer) (string, error) {
		if _, err := io.WriteString(out, "{\"session_id\":\"fresh-synthesis-session\"}\n"); err != nil {
			return "", err
		}
		started <- path
		<-release
		data, err := os.ReadFile(filepath.Join(path, "marker.txt"))
		if err != nil {
			return "", err
		}
		if string(data) != "reviewed\n" {
			return "", fmt.Errorf("wrong synthesis checkout")
		}
		files, err := filepath.Glob(filepath.Join(path, "review-snapshots", "*", "prompt.md"))
		if err != nil {
			return "", err
		}
		if len(files) != 1 {
			return "", fmt.Errorf("expected one synthesis snapshot")
		}
		data, err = os.ReadFile(files[0])
		if err != nil {
			return "", err
		}
		if !strings.Contains(string(data), "member finding") {
			return "", fmt.Errorf("missing member review input")
		}
		return `{"schema_version":4,"summary":"Done.","verdict":"pass","findings":[]}`, nil
	}})
	run, members, _ := enqueuePanelRun(t, tc, "isolated-panel", []jobtest.MemberSpec{{Name: "first", Agent: "test"}, {Name: "second", Agent: "test"}})
	setSynthesisAgent(t, tc, run, synthAgent)
	_, err := tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET worktree_path=? WHERE panel_run_uuid=?", caller, run)
	require.NoError(t, err)
	completeMember(t, tc, members[0].ID, "test", strings.Repeat("member finding ", 1000))
	completeMember(t, tc, members[1].ID, "test", strings.Repeat("another member finding ", 1000))
	synth := releaseAndClaimSynthesis(t, tc, run)
	_, err = tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET session_id='old-synthesis-session',session_resumed=1,resume_source_job_uuid=uuid WHERE id=?", synth.ID)
	require.NoError(t, err)
	synth.SessionID = "old-synthesis-session"
	go func() { defer close(done); tc.Pool.ProcessJob(jobtest.TestWorkerID, synth) }()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Minute):
		}
	})
	var path string
	select {
	case path = <-started:
	case <-done:
	case <-time.After(2 * time.Minute):
	}
	require.NotEmpty(t, path, "synthesis must start")
	require.NotEqual(t, caller, path)
	tc.GitRepo.Run("worktree", "remove", "--force", caller)
	close(release)
	finished := false
	select {
	case <-done:
		finished = true
	case <-time.After(2 * time.Minute):
	}
	require.True(t, finished, "synthesis must finish")
	got, err := tc.DB.GetJobByID(synth.ID)
	require.NoError(t, err)
	require.Equal(t, storage.JobStatusDone, got.Status)
	assert.Equal(t, "fresh-synthesis-session", got.SessionID)
	assert.Nil(t, got.ResumeSourceJobUUID)
	var resumed int
	require.NoError(t, tc.DB.QueryRowContext(t.Context(), "SELECT session_resumed FROM review_jobs WHERE id=?", synth.ID).Scan(&resumed))
	assert.Zero(t, resumed)
	assert.Equal(t, caller, got.WorktreePath)
	assert.NoDirExists(t, path)
}

func TestUnsafeSynthesisRemovedWorktree(t *testing.T) {
	previous := agent.AllowUnsafeAgents()
	t.Cleanup(func() { agent.SetAllowUnsafeAgents(previous) })
	agent.SetAllowUnsafeAgents(true)
	tc := newWorkerTestContext(t, 1)
	tc.Pool.CfgGetter.Config().IsolateReviews = false
	caller := filepath.Join(t.TempDir(), "caller")
	tc.GitRepo.Run("worktree", "add", "--detach", caller, "HEAD")
	var ran bool
	const name = "removed-worktree-synthesis"
	agent.RegisterForTest(t, &agent.FakeAgent{NameStr: name, ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
		ran = true
		return string(testutil.ReviewFixtureJSON("No issues found.")), nil
	}})
	run, members, _ := enqueuePanelRun(t, tc, "panel", []jobtest.MemberSpec{{Name: "first", Agent: "test"}, {Name: "second", Agent: "test"}})
	setSynthesisAgent(t, tc, run, name)
	completeMember(t, tc, members[0].ID, "test", "First finding")
	completeMember(t, tc, members[1].ID, "test", "Second finding")
	_, err := tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET git_ref='dirty', worktree_path=? WHERE panel_run_uuid=?", caller, run)
	require.NoError(t, err)
	tc.GitRepo.Run("worktree", "remove", caller)
	synth := releaseAndClaimSynthesis(t, tc, run)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, synth)
	updated := tc.assertJobStatus(t, synth.ID, storage.JobStatusFailed)
	assert.Zero(t, updated.RetryCount)
	assert.Contains(t, updated.Error, caller)
	assert.Contains(t, updated.Error, "worktree is missing or no longer valid")
	assert.False(t, ran)
}
