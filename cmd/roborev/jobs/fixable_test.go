package jobs

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
)

func TestListFixable(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"f.txt": "x"})
	repo.Run("checkout", "-b", "other")
	otherSHA := repo.CommitFile("other.txt", "o", "other work")
	repo.Run("checkout", "-b", "feature", "HEAD~1")
	featureSHA := repo.CommitFile("feature.txt", "f", "feature work")
	unpulledSHA := repo.Run("commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "fetched")
	missingSHA := strings.Repeat("a", 40)
	otherClone := filepath.Join(t.TempDir(), "clone")

	const (
		rebased = iota + 1
		branchlessOther
		branchlessHere
		branchlessDirty
		compactHere
		compactClone
		pullRequest
		otherBranch
		passing
		unpulled
		cloneMissing
		cloneHere
	)
	job := func(id int64, branch, ref string, edit func(*storage.ReviewJob)) storage.ReviewJob {
		j := storage.ReviewJob{
			ID: id, RepoPath: repo.Dir, Branch: branch, GitRef: ref, Agent: "test",
			Status: storage.JobStatusDone, JobType: storage.JobTypeReview, Verdict: new("F"),
		}
		if edit != nil {
			edit(&j)
		}
		return j
	}
	compact := func(j *storage.ReviewJob) { j.JobType = storage.JobTypeCompact }
	fromClone := func(j *storage.ReviewJob) { j.RepoPath = otherClone }
	jobs := []storage.ReviewJob{
		job(rebased, "feature", missingSHA, nil),
		job(branchlessOther, "", otherSHA, nil),
		job(branchlessHere, "(none)", featureSHA, nil),
		job(branchlessDirty, "", "dirty", nil),
		job(compactHere, "", "compact-all", compact),
		job(compactClone, "", "compact-all", func(j *storage.ReviewJob) { compact(j); fromClone(j) }),
		job(pullRequest, "feature", featureSHA, func(j *storage.ReviewJob) { j.Source = "ci" }),
		job(otherBranch, "other", otherSHA, nil),
		job(passing, "feature", featureSHA, func(j *storage.ReviewJob) { j.Verdict = new("P") }),
		job(unpulled, "feature", unpulledSHA, func(j *storage.ReviewJob) { j.Source = storage.JobSourceCIBranch }),
		job(cloneMissing, "feature", missingSHA, fromClone),
		job(cloneHere, "feature", "HEAD~1..."+featureSHA, fromClone),
	}
	var query url.Values
	clitest.NewMockDaemonBuilder(t).WithHandler("/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		clitest.WriteJobs(w, jobs)
	}).Build()

	list := func(t *testing.T) (ids []int64, stderr string) {
		t.Helper()
		var errOut bytes.Buffer
		var runErr error
		_, err := clitest.RunWithOutput(t, repo.Dir, func(*cobra.Command) error {
			out := clitest.CaptureStdout(t, func() {
				cmd := ListCmd()
				cmd.SetErr(&errOut)
				cmd.SetArgs([]string{"--fixable", "--json"})
				runErr = cmd.ExecuteContext(t.Context())
			})
			if runErr != nil {
				return runErr
			}
			var jobs []storage.ReviewJob
			if err := json.Unmarshal([]byte(out), &jobs); err != nil {
				return err
			}
			for _, j := range jobs {
				ids = append(ids, j.ID)
			}
			return nil
		})
		require.NoError(t, err)
		return ids, errOut.String()
	}

	ids, stderr := list(t)
	assert.Equal(t, "done", query.Get("status"))
	assert.Equal(t, "false", query.Get("closed"))
	assert.Equal(t, "true", query.Get("shared_history"))
	assert.Equal(t, "0", query.Get("limit"))
	assert.Empty(t, query.Get("branch"))
	assert.ElementsMatch(t, []int64{rebased, branchlessHere, branchlessDirty, compactHere, cloneHere}, ids)
	assert.Contains(t, stderr, "Skipped 1 default-branch review")

	repo.Run("checkout", "--detach")
	ids, _ = list(t)
	assert.ElementsMatch(t, []int64{branchlessHere, compactHere}, ids)
}

func TestDropOtherCloneJobsMatchingPath(t *testing.T) {
	repo := clitest.CreateTestRepo(t, map[string]string{"file": "text"})
	local, remote := clitest.UUID("local"), clitest.UUID("remote")
	clitest.NewMockDaemon(t, clitest.MockDaemonHooks{
		OnStatus: func(w http.ResponseWriter, _ *http.Request, _ *clitest.MockDaemonState) bool {
			clitest.WriteJSON(w, storage.DaemonStatus{MachineID: &local})
			return true
		},
	})
	roots := cli.RepoRoots{MainRepoRoot: repo.Dir, WorktreeRoot: repo.Dir}
	missing := strings.Repeat("a", 40)
	jobs, _, err := dropOtherCloneJobsMissingHere(t.Context(), roots, []storage.ReviewJob{
		{ID: 1, RepoPath: repo.Dir, GitRef: missing, SourceMachineID: &remote},
		{ID: 2, RepoPath: repo.Dir, GitRef: missing, SourceMachineID: &local},
		{ID: 3, RepoPath: repo.Dir, GitRef: missing},
	})
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	assert.Equal(t, int64(2), jobs[0].ID)
	assert.Equal(t, int64(3), jobs[1].ID)
}

func TestFilterFixablePatchIDFallbackAcrossRebasedClones(t *testing.T) {
	cloneA := clitest.CreateTestRepo(t, map[string]string{"base.txt": "base\n"})
	cloneA.Run("checkout", "-b", "feature")
	shaA := cloneA.CommitFile("feat.txt", "same change\n", "feature work")
	patchID := git.GetPatchID(cloneA.Dir, shaA)
	require.NotEmpty(t, patchID)

	// Clone B has the same branch rebased onto a newer main commit (different SHA, same patch-id).
	cloneB := clitest.CreateTestRepo(t, map[string]string{"base.txt": "base\n"})
	cloneB.CommitFile("main2.txt", "main advance\n", "advance main")
	cloneB.Run("checkout", "-b", "feature")
	shaB := cloneB.CommitFile("feat.txt", "same change\n", "feature work")
	require.NotEqual(t, shaA, shaB)
	require.Equal(t, patchID, git.GetPatchID(cloneB.Dir, shaB))

	otherJob := storage.ReviewJob{
		ID:       42,
		RepoPath: cloneA.Dir,
		Branch:   "feature",
		GitRef:   shaA,
		PatchID:  patchID,
		Agent:    "test",
		Status:   storage.JobStatusDone,
		JobType:  storage.JobTypeReview,
		Verdict:  new("F"),
	}
	staleJob := otherJob
	staleJob.ID = 43
	staleJob.PatchID = strings.Repeat("b", 40)

	var notices bytes.Buffer
	kept, err := filterFixable(t.Context(), cli.RepoRoots{MainRepoRoot: cloneB.Dir, WorktreeRoot: cloneB.Dir}, []storage.ReviewJob{otherJob, staleJob}, &notices)
	require.NoError(t, err)
	require.Len(t, kept, 1)
	assert.Equal(t, int64(42), kept[0].ID)
}
