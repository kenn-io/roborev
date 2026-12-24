package daemon

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/structuredreview"
)

const unableToReviewJSON = `{"schema_version":%d,"summary":"The prompt exceeds the available context; I could not read it in full.","verdict":"unable_to_review","findings":[]}`

func registerUnableAgent(t *testing.T, name string) {
	t.Helper()
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: name,
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			return fmt.Sprintf(unableToReviewJSON, structuredreview.SchemaVersion), nil
		},
	})
}

// An agent that cannot read a prompt delivered as a file fails the same way on
// every retry, so the job fails at once with the too-large code. The same
// verdict on an inline prompt keeps the ordinary retry.
func TestUnableToReviewFilePromptFailsWithoutRetry(t *testing.T) {
	for _, tt := range []struct {
		name          string
		maxPromptSize int
		wantStatus    storage.JobStatus
		wantTooLarge  bool
	}{
		{name: "prompt delivered as a file", maxPromptSize: 1, wantStatus: storage.JobStatusFailed, wantTooLarge: true},
		{name: "inline prompt", wantStatus: storage.JobStatusQueued},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			tc := newWorkerTestContext(t, 1)
			if tt.maxPromptSize > 0 {
				tc.GitRepo.CommitFile(".roborev.toml", fmt.Sprintf("max_prompt_size = %d\n", tt.maxPromptSize), "limit prompt size")
			}
			const agentName = "unable-file-prompt"
			registerUnableAgent(t, agentName)
			sha := tc.GitRepo.CommitFile("change.go", "package main\n", "change")
			job := tc.createAndClaimJobWithAgent(t, sha, testWorkerID, agentName)

			tc.Pool.processJob(testWorkerID, job)

			updated := tc.assertJobStatus(t, job.ID, tt.wantStatus)
			if tt.wantTooLarge {
				assert.True(strings.HasPrefix(updated.Error, reviewpkg.TooLargeErrorPrefix), updated.Error)
				assert.Contains(updated.Error, "too large for agent "+agentName+" to read in full")
				assert.Contains(updated.Error, "could not read it in full")
				assert.Equal(0, updated.RetryCount)
			} else {
				assert.Equal(1, updated.RetryCount, "an inline unable_to_review keeps its retry")
			}
		})
	}
}

// A CI panel member whose prompt is too large to read is replaced by two
// members that each review part of its diff, and they split again until a
// part holds one file. A one-file part that is still too large fails.
func TestPromptTooLargeSplitsCIPanelMember(t *testing.T) {
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)
	tc.GitRepo.CommitFile(".roborev.toml", "max_prompt_size = 1\n", "limit prompt size")
	base := tc.GitRepo.HeadSHA()
	head := tc.GitRepo.CommitFiles(map[string]string{
		"a.go": "package a\n", "b.go": "package b\n", "c.go": "package c\n",
	}, "add files")
	const agentName = "split-member"
	var prompts []string
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: agentName,
		ReviewFn: func(_ context.Context, _, _, reviewPrompt string, _ io.Writer) (string, error) {
			// The prompt is delivered as a file; record what the file says.
			quoted := strings.TrimPrefix(reviewPrompt, "Read the complete task prompt from ")
			path, err := strconv.QuotedPrefix(quoted)
			if err != nil {
				return "", err
			}
			path, err = strconv.Unquote(path)
			if err != nil {
				return "", err
			}
			content, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			prompts = append(prompts, string(content))
			return fmt.Sprintf(unableToReviewJSON, structuredreview.SchemaVersion), nil
		},
	})
	whole := "Review the change.\n\n### Combined Diff\n\n```diff\n" +
		tc.GitRepo.Run("diff", base, head) + "\n```\n"

	created, _, synth, err := tc.DB.CreateCIPanelRun("o/r", 1, head, []storage.EnqueueOpts{{
		RepoID: tc.Repo.ID, GitRef: base + ".." + head, Agent: agentName,
		JobType: storage.JobTypeRange, PanelMemberName: "default",
		Prompt: whole, PromptPrebuilt: true,
	}}, storage.EnqueueOpts{RepoID: tc.Repo.ID, GitRef: base + ".." + head, Agent: agentName})
	require.NoError(t, err)
	require.True(t, created)

	run := func() *storage.ReviewJob {
		job := claimNext(t, tc)
		tc.Pool.processJob(testWorkerID, job)
		return job
	}
	member := run()
	original := tc.assertJobStatus(t, member.ID, storage.JobStatusSkipped)
	assert.Equal(splitReviewReason, original.SkipReason)

	// Parts: [a], [b, c]. The first holds one file and fails; the second splits.
	first := run()
	failed := tc.assertJobStatus(t, first.ID, storage.JobStatusFailed)
	assert.True(strings.HasPrefix(failed.Error, reviewpkg.TooLargeErrorPrefix), failed.Error)
	assert.Equal(0, failed.RetryCount)
	assert.Equal(base+".."+head, first.GitRef)
	assert.True(first.PromptPrebuilt)

	synthRow, err := tc.DB.GetJobByID(synth.ID)
	require.NoError(t, err)
	assert.True(synthRow.ClaimBlocked, "synthesis waits for the second part")

	second := run()
	tc.assertJobStatus(t, second.ID, storage.JobStatusSkipped)
	for range 2 {
		tc.assertJobStatus(t, run().ID, storage.JobStatusFailed)
	}
	synthRow, err = tc.DB.GetJobByID(synth.ID)
	require.NoError(t, err)
	assert.False(synthRow.ClaimBlocked, "synthesis runs once every part is terminal")

	var reviewed []string
	for _, p := range prompts {
		if strings.Count(p, "diff --git") == 1 {
			reviewed = append(reviewed, p[strings.Index(p, "diff --git"):])
		}
	}
	require.Len(t, reviewed, 3, "each file reached a reviewer on its own")
	for i, file := range []string{"a.go", "b.go", "c.go"} {
		assert.Contains(reviewed[i], file)
	}
}

func TestConfiguredPanelMembersDropsSplitParts(t *testing.T) {
	members := []storage.ReviewJob{
		{ID: 1, PanelMemberName: "default", PanelMemberIndex: 0, Status: storage.JobStatusSkipped, SkipReason: splitReviewReason},
		{ID: 2, PanelMemberName: "security", PanelMemberIndex: 1, Status: storage.JobStatusDone},
		{ID: 3, PanelMemberName: "default", PanelMemberIndex: 0, Status: storage.JobStatusDone},
		{ID: 4, PanelMemberName: "default", PanelMemberIndex: 0, Status: storage.JobStatusSkipped, SkipReason: splitReviewReason},
		{ID: 5, PanelMemberName: "default", PanelMemberIndex: 0, Status: storage.JobStatusDone},
	}
	var ids []int64
	for _, m := range configuredPanelMembers(members) {
		ids = append(ids, m.ID)
	}
	assert.Equal(t, []int64{1, 2}, ids, "each configured member reruns once, as the whole change")

	unsplit := members[1:3]
	assert.Equal(t, unsplit, configuredPanelMembers(unsplit))
}
