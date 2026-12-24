package clitest

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func RespondJSON(
	w http.ResponseWriter, status int, payload any,
) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func SetupTestEnvironment(
	t *testing.T,
) (*GitRepo, *http.ServeMux) {
	t.Helper()
	mux := http.NewServeMux()
	DaemonFromHandler(t, mux)
	return NewGitRepo(t), mux
}

type capturedEnqueue struct {
	RepoPath  string `json:"repo_path"`
	GitRef    string `json:"git_ref"`
	Branch    string `json:"branch"`
	Reasoning string `json:"reasoning"`
}

func MockEnqueue(
	t *testing.T, mux *http.ServeMux,
) <-chan capturedEnqueue {
	t.Helper()
	ch := make(chan capturedEnqueue, 1)
	mux.HandleFunc("/api/enqueue", func(
		w http.ResponseWriter, r *http.Request,
	) {
		var req capturedEnqueue
		err := json.NewDecoder(r.Body).Decode(&req)
		assert.NoError(t, err, "decode enqueue request")
		select {
		case ch <- req:
		default:
			assert.Condition(t, func() bool {
				return false
			}, "mockEnqueue: unexpected extra enqueue request")
			http.Error(w, "duplicate request", http.StatusConflict)
			return
		}
		RespondJSON(w, http.StatusCreated, storage.ReviewJob{
			ID: 1, GitRef: req.GitRef, Agent: "test",
		})
	})
	return ch
}

func MockEnqueueQueued(
	mux *http.ServeMux, gitRef string,
) {
	mux.HandleFunc("/api/enqueue", func(
		w http.ResponseWriter, r *http.Request,
	) {
		RespondJSON(w, http.StatusCreated, storage.ReviewJob{
			ID: 1, GitRef: gitRef, Agent: "test",
			Status: "queued",
		})
	})
}

func HandleJobsDone(
	w http.ResponseWriter, _ *http.Request, status storage.JobStatus,
) {
	job := storage.ReviewJob{
		ID: 1, GitRef: "abc123", Agent: "test",
		Status: status,
	}
	RespondJSON(w, http.StatusOK, map[string]any{
		"jobs": []storage.ReviewJob{job}, "has_more": false,
	})
}

func MockWaitableReview(
	t *testing.T, mux *http.ServeMux, output string, verdict int,
) {
	t.Helper()
	MockEnqueueQueued(mux, "abc123")
	mux.HandleFunc("/api/jobs", func(
		w http.ResponseWriter, r *http.Request,
	) {
		HandleJobsDone(w, r, storage.JobStatusDone)
	})
	mux.HandleFunc("/api/review", func(
		w http.ResponseWriter, r *http.Request,
	) {
		RespondJSON(w, http.StatusOK, storage.Review{
			ID: 1, JobID: 1, Agent: "test", Output: output,
			VerdictBool: new(verdict),
		})
	})
}

func WriteRoborevConfig(t *testing.T, repo *GitRepo, content string) {
	t.Helper()
	err := os.WriteFile(
		filepath.Join(repo.Dir, ".roborev.toml"),
		[]byte(content), 0o644,
	)
	require.NoError(t, err, "write .roborev.toml: %v")
}

func CompleteReview(t *testing.T, db *storage.DB, opts storage.EnqueueOpts, output string) int64 {
	t.Helper()
	opts.Agent = "test"
	job, err := db.EnqueueJob(opts)
	require.NoError(t, err)
	_, err = db.ClaimJob("worker")
	require.NoError(t, err)
	require.NoError(t, testutil.CompleteReviewFixture(db, job.ID, "worker", "", output))
	return job.ID
}
