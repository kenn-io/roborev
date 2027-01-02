//go:build integration

package workerpool

import (
	"context"
	"encoding/xml"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	gitpkg "go.kenn.io/roborev/internal/git"
	promptpkg "go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// These tests verify the end-to-end prompt snapshot flow: the worker
// writes a snapshot file, passes the path to the agent via the prompt,
// and cleans up afterward. They use FakeAgent to capture exactly what
// the agent sees without making real AI calls.

func commitLargeChange(t *testing.T, repo *testutil.TestRepo) string {
	t.Helper()
	var content strings.Builder
	for range 20000 {
		content.WriteString("line ")
		content.WriteString(strings.Repeat("x", 20))
		content.WriteString(" ")
		content.WriteString(strings.Repeat("y", 20))
		content.WriteString("\n")
	}
	return repo.CommitFile("large.txt", content.String(), "large change")
}

func registerFakeAgent(t *testing.T, name string, fn func(ctx context.Context, repoPath, sha, prompt string, w io.Writer) (string, error)) {
	t.Helper()
	orig, err := agent.Get(name)
	require.NoError(t, err)
	agent.Register(&agent.FakeAgent{NameStr: name, ReviewFn: fn})
	t.Cleanup(func() { agent.Register(orig) })
}

func promptSnapshotPath(t *testing.T, repoPath, prompt string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoPath, ".roborev", "*", "prompt.md"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Contains(t, prompt, strconv.Quote(files[0]))
	return files[0]
}

func TestSnapshotFlow_SmallDiffInlinesWithoutFile(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := testutil.GetHeadSHA(t, tc.TmpDir)

	var receivedPrompt string
	registerFakeAgent(t, "test", func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
		receivedPrompt = p
		return string(testutil.ReviewFixtureJSON("No issues found.")), nil
	})

	job := tc.createAndClaimJob(t, sha, jobtest.TestWorkerID)
	tc.Pool.ProcessJob(jobtest.TestWorkerID, job)

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	require.NotEmpty(t, receivedPrompt)

	// Small diff should be inlined
	assert.Contains(t, receivedPrompt, "```diff",
		"small diff should be inlined in prompt")
	assert.NotContains(t, receivedPrompt, "written to a file",
		"small diff should not reference a snapshot file")
	assert.NotContains(t, receivedPrompt, "Read the complete task prompt",
		"small diff should not have file read instructions")
}

func TestSnapshotFlow_LargeDiffWritesFileAndReferencesInPrompt(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := commitLargeChange(t, tc.GitRepo)

	var receivedPrompt string
	registerFakeAgent(t, "test", func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
		receivedPrompt = p
		return string(testutil.ReviewFixtureJSON("No issues found.")), nil
	})

	commit, err := tc.DB.GetOrCreateCommit(
		tc.Repo.ID, sha, "Author", "large change", time.Now(),
	)
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, CommitID: commit.ID,
		GitRef: sha, Agent: "test",
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)

	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	require.NotEmpty(t, receivedPrompt)

	// Prompt should reference a file, not inline the diff
	assert.NotContains(t, receivedPrompt, "```diff",
		"large diff should not be inlined")
	assert.Contains(t, receivedPrompt, "Read the complete task prompt",
		"large diff should reference snapshot file")
	assert.Contains(t, receivedPrompt, "roborev-snapshot-",
		"prompt should contain the snapshot filename")
}

func TestSnapshotFlow_SnapshotFileCleanedUpAfterReview(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := commitLargeChange(t, tc.GitRepo)

	var snapshotPath string
	registerFakeAgent(t, "test", func(_ context.Context, repoPath, _, p string, _ io.Writer) (string, error) {
		snapshotPath = promptSnapshotPath(t, repoPath, p)
		return string(testutil.ReviewFixtureJSON("No issues found.")), nil
	})

	commit, err := tc.DB.GetOrCreateCommit(
		tc.Repo.ID, sha, "Author", "large", time.Now(),
	)
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, CommitID: commit.ID,
		GitRef: sha, Agent: "test",
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)

	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)

	require.NotEmpty(t, snapshotPath, "agent should have received a snapshot file path")

	// The snapshot file should have existed during the review.
	// After ProcessJob returns, cleanup runs and deletes it.
	// Verify the file was not hidden under .git, where sandboxed agents
	// may be unable to read it.
	gitDir, err := gitpkg.ResolveGitDir(tc.TmpDir)
	require.NoError(t, err)
	assert.False(t, strings.HasPrefix(snapshotPath, gitDir),
		"snapshot should not be in git dir: got %s, git dir %s",
		snapshotPath, gitDir)

	// Verify it was cleaned up
	_, err = os.Stat(snapshotPath)
	assert.ErrorIs(t, err, os.ErrNotExist, "snapshot file should be cleaned up after review")
}

func TestSnapshotFlow_SnapshotFileReadableDuringReview(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	sha := commitLargeChange(t, tc.GitRepo)

	var fileContent string
	var fileReadErr error
	registerFakeAgent(t, "test", func(_ context.Context, repoPath, _, p string, _ io.Writer) (string, error) {
		data, err := os.ReadFile(promptSnapshotPath(t, repoPath, p))
		fileContent, fileReadErr = string(data), err
		return string(testutil.ReviewFixtureJSON("No issues found.")), nil
	})

	commit, err := tc.DB.GetOrCreateCommit(
		tc.Repo.ID, sha, "Author", "large", time.Now(),
	)
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, CommitID: commit.ID,
		GitRef: sha, Agent: "test",
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)

	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)

	require.NoError(t, fileReadErr,
		"agent should be able to read the snapshot file during review")
	assert.NotEmpty(t, fileContent,
		"snapshot file should contain diff content")

	// Verify it contains actual diff content
	expectedDiff, err := gitpkg.GetDiffCtx(t.Context(), tc.TmpDir, sha)
	require.NoError(t, err)
	assert.Contains(t, fileContent, expectedDiff,
		"complete prompt should preserve the entire git diff")
	stored, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	assert.Equal(t, stored.Prompt, fileContent, "snapshot should contain the complete stored prompt")
}

func TestSnapshotFlow_ExcludePatternsAppliedToSnapshot(t *testing.T) {
	tc := newWorkerTestContext(t, 1)

	sha := tc.GitRepo.CommitFiles(map[string]string{
		"code.go":       strings.Repeat("package main\n", 15000),
		"generated.dat": strings.Repeat("gen\n", 5000),
	}, "mixed change")

	// Configure exclude patterns via global config
	cfg := tc.Pool.CfgGetter.Config()
	cfg.ExcludePatterns = []string{"generated.dat"}
	tc.Pool.CfgGetter = daemontest.NewStaticConfig(cfg)

	var fileContent string
	registerFakeAgent(t, "test", func(_ context.Context, repoPath, _, p string, _ io.Writer) (string, error) {
		data, err := os.ReadFile(promptSnapshotPath(t, repoPath, p))
		require.NoError(t, err)
		fileContent = string(data)
		return string(testutil.ReviewFixtureJSON("No issues found.")), nil
	})

	commit, err := tc.DB.GetOrCreateCommit(
		tc.Repo.ID, sha, "Author", "mixed", time.Now(),
	)
	require.NoError(t, err)
	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, CommitID: commit.ID,
		GitRef: sha, Agent: "test",
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
	require.NoError(t, err)

	tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)

	require.NotEmpty(t, fileContent, "snapshot should have been written")
	assert.Contains(t, fileContent, "code.go",
		"snapshot should contain non-excluded file")
	assert.NotContains(t, fileContent, "generated.dat",
		"snapshot should exclude configured patterns")
}

func TestSnapshotFlow_PriorRangeReviews(t *testing.T) {
	for _, prebuilt := range []bool{false, true} {
		name := "built by worker"
		if prebuilt {
			name = "prebuilt prompt"
		}
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			tc := newWorkerTestContext(t, 1)
			base := testutil.GetHeadSHA(t, tc.TmpDir)
			first := tc.GitRepo.CommitFile("first.go", "package first\n", "first")
			second := tc.GitRepo.CommitFile("second.go", "package second\n", "second")
			prior, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: base + ".." + first, Agent: "test", JobType: storage.JobTypeRange})
			require.NoError(t, err)
			_, err = tc.DB.ClaimJob(jobtest.TestWorkerID)
			require.NoError(t, err)
			require.NoError(t, testutil.CompleteReviewFixture(tc.DB, prior.ID, "test", "old prompt", "earlier range finding"))
			ref := base + ".." + second
			var storedPrompt string
			if prebuilt {
				storedPrompt, err = promptpkg.NewBuilder(tc.DB).ForRepo(tc.TmpDir, tc.Repo.ID).Build(ref, 3, "test", "", "")
				require.NoError(t, err)
				require.Contains(t, storedPrompt, promptpkg.PriorRangeReviewsFilePathPlaceholder)
			}
			var snapshotPath string
			registerFakeAgent(t, "test", func(_ context.Context, _, _, p string, _ io.Writer) (string, error) {
				start := strings.Index(p, "<prior-range-reviews ")
				require.NotEqual(t, -1, start)
				var reference struct {
					File string `xml:"file,attr"`
				}
				require.NoError(t, xml.NewDecoder(strings.NewReader(p[start:])).Decode(&reference))
				snapshotPath = reference.File
				content, err := os.ReadFile(snapshotPath)
				require.NoError(t, err)
				assert.Contains(string(content), "earlier range finding")
				assert.NotContains(p, "earlier range finding")
				return string(testutil.ReviewFixtureJSON("No issues found.")), nil
			})
			job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: ref, Agent: "test", JobType: storage.JobTypeRange, Prompt: storedPrompt, PromptPrebuilt: prebuilt})
			require.NoError(t, err)
			claimed, err := tc.DB.ClaimJob(jobtest.TestWorkerID)
			require.NoError(t, err)
			require.NotNil(t, claimed)
			tc.Pool.ProcessJob(jobtest.TestWorkerID, claimed)
			tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
			require.NotEmpty(t, snapshotPath)
			_, err = os.Stat(snapshotPath)
			assert.ErrorIs(err, os.ErrNotExist)
			if prebuilt {
				saved, err := tc.DB.GetJobByID(job.ID)
				require.NoError(t, err)
				assert.Equal(storedPrompt, saved.Prompt)
			}
		})
	}
}

func TestPreparePrebuiltPromptUsesSecurityDiffAttributePolicy(t *testing.T) {
	if exec.CommandContext(t.Context(), "git", "--attr-source="+gitpkg.EmptyTreeSHA, "--version").Run() != nil {
		t.Skip("git binary lacks --attr-source (requires Git 2.42+)")
	}
	repo := testutil.NewTestRepoWithCommit(t)
	repo.CommitFiles(map[string]string{
		".gitattributes": "helper.py -diff\n",
		"helper.py":      "safe = True\n",
	}, "base")
	sha := repo.CommitFile("helper.py", "safe = False\n", "edit hidden file")

	prebuilt := "Review the diff in " + promptpkg.DiffFilePathPlaceholder

	secPrompt, secCleanup, err := preparePrebuiltPrompt(
		t.Context(), repo.Path(), promptpkg.SnapshotTarget{},
		&storage.ReviewJob{GitRef: sha, ReviewType: "security"},
		prebuilt, nil,
	)
	require.NoError(t, err)
	require.NotNil(t, secCleanup)
	defer secCleanup()

	secPath := strings.TrimPrefix(secPrompt, "Review the diff in ")
	secData, err := os.ReadFile(secPath)
	require.NoError(t, err)
	assert.Contains(t, string(secData), "+safe = False",
		"prebuilt security prompt diff snapshot must ignore base -diff")

	defPrompt, defCleanup, err := preparePrebuiltPrompt(
		t.Context(), repo.Path(), promptpkg.SnapshotTarget{},
		&storage.ReviewJob{GitRef: sha, ReviewType: ""},
		prebuilt, nil,
	)
	require.NoError(t, err)
	require.NotNil(t, defCleanup)
	defer defCleanup()

	defPath := strings.TrimPrefix(defPrompt, "Review the diff in ")
	defData, err := os.ReadFile(defPath)
	require.NoError(t, err)
	assert.Contains(t, string(defData), "Binary files a/helper.py",
		"prebuilt default prompt diff snapshot honors base -diff")
	assert.NotContains(t, string(defData), "+safe = False")
}
