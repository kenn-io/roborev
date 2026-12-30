package daemon

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemonapi"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
	"go.kenn.io/roborev/internal/storage/reports"
	"go.kenn.io/roborev/internal/testutil"
)

func TestSynthesisAvailabilityFallbackExperimentReport(t *testing.T) {
	for _, tc := range []struct{ name, planned, selected string }{
		{"backup", "report-synthesis-unavailable", "report-synthesis-backup"},
		{"alias", "claude", "claude-code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wc := newWorkerTestContext(t, 1)
			const clean = `{"schema_version":4,"summary":"No issues found.","verdict":"pass","findings":[]}`
			backup := &jobtest.SynthesisEntrypointTestAgent{NameValue: "report-synthesis-backup", Result: clean}
			agent.RegisterForTest(t, backup)
			switch tc.name {
			case "backup":
				agent.RegisterForTest(t, &jobtest.UnavailableSynthesisCommandAgent{NameValue: tc.planned, Command: "roborev-test-missing-report-primary"})
			case "alias":
				original, err := agent.Get("claude-code")
				require.NoError(t, err)
				t.Cleanup(func() { agent.Register(original) })
				agent.Register(&jobtest.SynthesisEntrypointTestAgent{NameValue: tc.selected, Result: clean})
			}
			run := uuid.New()
			sha := testutil.GetHeadSHA(t, wc.TmpDir)
			opts, err := panelSynthesisOpts(cipoll.TargetDescriptor{}, "example", run, config.SynthesisSpec{Agent: tc.planned, Model: "primary-model", BackupAgent: "report-synthesis-backup", BackupModel: "backup-model"}, nil, wc.Pool.CfgGetter.Config())
			require.NoError(t, err)
			opts.RepoID, opts.GitRef = wc.Repo.ID, sha
			memberOpts := []storage.EnqueueOpts{
				{RepoID: wc.Repo.ID, GitRef: sha, Agent: "test", PanelRunUUID: &run, PanelMemberName: "voter"},
				{RepoID: wc.Repo.ID, GitRef: sha, Agent: "test", PanelRunUUID: &run, PanelMemberName: "second", PanelMemberIndex: 1},
			}
			plan, err := cipoll.ExperimentPlanForPanel(memberOpts, opts)
			require.NoError(t, err)
			opts.Experiment, err = cipoll.StorageAssignmentForExperiment(&config.ExperimentAssignment{ID: "synthesis-v1", DefinitionHash: "definition", DefinitionJSON: `{"ratio":0.5}`, Arm: config.ExperimentArmExperimental, SubjectHash: "topic"}, plan)
			require.NoError(t, err)
			members, synth, err := wc.DB.EnqueuePanelRun(memberOpts, opts)
			require.NoError(t, err)
			for i, member := range members {
				markMemberRunning(t, wc, member.ID)
				require.NoError(t, wc.DB.MarkJobAgentInvoked(member.ID, jobtest.TestWorkerID, "test"))
				output := "No issues found."
				if i == 0 {
					output = `{"schema_version":4,"summary":"Found an issue.","verdict":"fail","findings":[{"severity":"high","kind":"defect","confidence":0.8,"problem":"A value is lost.","fix":"Preserve the value.","file":"test.txt","start_line":1,"end_line":1}]}`
				}
				require.NoError(t, testutil.CompleteReviewFixture(wc.DB, member.ID, "test", "", output))
			}
			job := releaseAndClaimSynthesis(t, wc, run)
			wc.Pool.ProcessSynthesisJob(t.Context(), jobtest.TestWorkerID, job)
			stored, err := wc.DB.GetJobByID(synth.ID)
			require.NoError(t, err)
			assert.Equal(t, storage.JobStatusDone, stored.Status)
			assert.Equal(t, tc.planned, stored.Agent)
			assert.Equal(t, "primary-model", stored.Model)
			review, err := wc.DB.GetReviewByJobID(synth.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.selected, review.Agent)
			assert.NotEmpty(t, review.StructuredOutput)
		})
	}
}

func TestSynthesisSingleSuccessPassthrough(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-single"
	jobtest.RegisterPassingAgent(t, memberAgent)

	var synthCalled bool
	const synthAgent = "synth-single"
	jobtest.RegisterNeverCalledAgent(t, synthAgent, &synthCalled)

	runUUID, members, _ := enqueuePanelRun(t, tc, "single-success-panel", []jobtest.MemberSpec{
		{Name: "m0", Agent: memberAgent},
		{Name: "m1", Agent: memberAgent, AllowFailure: true},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	_, err := tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET model = 'synthesis-model' WHERE panel_run_uuid = ? AND job_type = 'synthesis'", runUUID)
	require.NoError(t, err)
	const memberAOutput = "## Review\nNo issues found."
	completeMember(t, tc, members[0].ID, memberAgent, memberAOutput)
	failMember(t, tc, members[1].ID)
	_, err = tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET agent_invoked=1,token_usage=? WHERE id=?", `{"has_cost":true,"cost_usd":0.01}`, members[0].ID)
	require.NoError(t, err)

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.ProcessSynthesisJob(t.Context(), jobtest.TestWorkerID, synth)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	review, err := tc.DB.GetReviewByJobID(synth.ID)
	require.NoError(t, err)
	assert.Equal(memberAOutput+"\n\n**Reviewers:** m0 completed; m1 failed, allowed to fail.",
		review.StructuredOutput["summary"], "passthrough retains the member document and lists the missing reviewer")
	assert.Equal(storage.VerdictPass, storage.ParseVerdict(review.Output), "verdict carried from member output")
	assert.Equal(memberAgent, review.Agent, "review labeled with the surviving member's agent")
	assert.False(synthCalled, "passthrough must not invoke an agent")
	parent, err := tc.DB.GetJobByID(synth.ID)
	require.NoError(t, err)
	assert.Empty(parent.TokenUsage, "passthrough must not copy member usage into the no-agent parent")
	assert.False(jobAgentInvoked(t, tc, synth.ID))
	assert.Equal(synthAgent, parent.Agent)
	assert.Equal("synthesis-model", parent.Model)

	server := &Server{db: tc.DB}
	lookup, err := server.humaListJobs(t.Context(), &daemonapi.ListJobsInput{ID: synth.ID})
	require.NoError(t, err)
	require.Len(t, lookup.Body.Jobs, 1)
	assert.Equal(memberAgent, lookup.Body.Jobs[0].Agent)
	assert.Empty(lookup.Body.Jobs[0].Model)
	web, err := server.humaGetReviewProjection(t.Context(), &ReviewProjectionInput{JobID: synth.ID})
	require.NoError(t, err)
	assert.Equal(memberAgent, web.Body.Job.Agent)
	assert.Empty(web.Body.Job.Model)
	source, err := tc.DB.GetSearchDocumentForJob(t.Context(), synth.ID)
	require.NoError(t, err)
	require.NotNil(t, source)
	assert.Equal(memberAgent, source.Agent)

	jobs, err := listing.ListJobs(tc.DB, "", "", 0, 0, storage.WithExcludePanelRole(storage.PanelRoleMember))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(memberAgent, jobs[0].Agent)
	assert.Empty(jobs[0].Model)
	page, err := reports.ExportReviews(tc.DB, reports.ExportReviewsOptions{Profile: reports.ExportProfileContent})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	assert.Equal(memberAgent, page.Reviews[0].Agent)
	assert.Nil(page.Reviews[0].Model)
	summary, err := reports.GetSummary(tc.DB, reports.SummaryOptions{})
	require.NoError(t, err)
	require.Len(t, summary.Agents, 1)
	stats := summary.Agents[0]
	assert.Equal(memberAgent, stats.Agent)
	assert.Equal(2, stats.Total)
	assert.Equal(1, stats.Passed)
	assert.Zero(stats.Failed)
	assert.Equal(1, stats.Errors)
}

// TestSynthesisRequiredMemberFailureBlocksLocalPass verifies a local panel
// follows CI's rule: a failed or canceled member without allow_failure keeps
// the review from passing and from being auto-closed, while quota, timeout,
// and outage failures count as skips. Every case lists the reviewers.
func TestSynthesisRequiredMemberFailureBlocksLocalPass(t *testing.T) {
	t.Parallel()
	const passing = `{"schema_version":4,"summary":"Looks fine.","verdict":"pass","findings":[]}`
	tests := []struct {
		name         string
		members      int
		allowFailure bool
		fail         func(t *testing.T, tc *workerTestContext, jobID int64)
		source       string
		wantPass     bool
		wantLine     string
		wantAgentRun bool
	}{
		{
			name:     "required failure fails single survivor",
			members:  2,
			fail:     failMember,
			wantLine: "**Reviewers:** m0 completed; m1 failed. A required reviewer failed, so this review does not pass.",
		},
		{
			name:    "required cancellation fails single survivor",
			members: 2,
			fail: func(t *testing.T, tc *workerTestContext, jobID int64) {
				t.Helper()
				_, err := tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET status = 'canceled' WHERE id = ?", jobID)
				require.NoError(t, err)
			},
			wantLine: "**Reviewers:** m0 completed; m1 canceled. A required reviewer failed, so this review does not pass.",
		},
		{
			name:         "required failure fails synthesized survivors",
			members:      3,
			fail:         failMember,
			wantLine:     "**Reviewers:** m0 completed; m1 completed; m2 failed. A required reviewer failed, so this review does not pass.",
			wantAgentRun: true,
		},
		{
			name:         "allowed failure passes",
			members:      3,
			allowFailure: true,
			fail:         failMember,
			wantPass:     true,
			wantLine:     "**Reviewers:** m0 completed; m1 completed; m2 failed, allowed to fail.",
		},
		{
			name:    "quota failure is a skip",
			members: 2,
			fail: func(t *testing.T, tc *workerTestContext, jobID int64) {
				t.Helper()
				failMemberWithError(t, tc, jobID, reviewpkg.QuotaErrorPrefix+"agent quota exhausted")
			},
			wantPass: true,
			wantLine: "**Reviewers:** m0 completed; m1 skipped (quota).",
		},
		{
			name:    "outage failure is a skip",
			members: 2,
			fail: func(t *testing.T, tc *workerTestContext, jobID int64) {
				t.Helper()
				failMemberWithError(t, tc, jobID, reviewpkg.OutageError("provider unavailable"))
			},
			wantPass: true,
			wantLine: "**Reviewers:** m0 completed; m1 skipped (unavailable).",
		},
		{
			name:     "CI keeps its commit status rule",
			members:  2,
			fail:     failMember,
			source:   storage.JobSourceCI,
			wantPass: true,
		},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			tc := newWorkerTestContext(t, 1)
			cfg := config.DefaultConfig()
			cfg.AutoClosePassingReviews = true
			tc.reconfigurePool(cfg)

			memberAgent := fmt.Sprintf("panel-required-failure-%d", i)
			jobtest.RegisterPassingAgent(t, memberAgent)
			synthAgent := memberAgent + "-synth"
			agentRan := false
			agent.RegisterForTest(t, &agent.FakeAgent{
				NameStr: synthAgent,
				ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
					agentRan = true
					return passing, nil
				},
			})

			specs := make([]jobtest.MemberSpec, tt.members)
			for j := range specs {
				specs[j] = jobtest.MemberSpec{Name: fmt.Sprintf("m%d", j), Agent: memberAgent}
			}
			specs[len(specs)-1].AllowFailure = tt.allowFailure
			runUUID, members, synthJob := enqueuePanelRun(t, tc, fmt.Sprintf("required-failure-%d", i), specs)
			setSynthesisAgent(t, tc, runUUID, synthAgent)
			if tt.source != "" {
				_, err := tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET source = ? WHERE id = ?", tt.source, synthJob.ID)
				require.NoError(t, err)
			}
			for _, m := range members[:len(members)-1] {
				completeMember(t, tc, m.ID, memberAgent, "No issues found.")
			}
			tt.fail(t, tc, members[len(members)-1].ID)

			synth := releaseAndClaimSynthesis(t, tc, runUUID)
			tc.Pool.ProcessSynthesisJob(t.Context(), jobtest.TestWorkerID, synth)

			tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
			review, err := tc.DB.GetReviewByJobID(synth.ID)
			require.NoError(t, err)
			require.NotNil(t, review.VerdictBool)
			assert.Equal(tt.wantPass, *review.VerdictBool == 1, "panel verdict")
			assert.Equal(tt.wantPass, review.Closed, "only a passing review is auto-closed")
			assert.Equal(tt.wantPass, strings.Contains(review.Output, "No issues found."), review.Output)
			if tt.wantLine == "" {
				assert.NotContains(review.Output, "**Reviewers:**")
			} else {
				assert.Contains(review.Output, tt.wantLine)
			}
			assert.Equal(tt.wantAgentRun, agentRan, "synthesis agent invocation")
			if !tt.wantPass {
				if tt.members == 2 {
					assert.Equal(tt.wantLine, review.StructuredOutput["summary"])
				}
				w := serve(NewServer(tc.DB, cfg, ""), testutil.MakeJSONRequest(
					t, http.MethodPost, "/api/job/fix", fixJobRequest{ParentJobID: synth.ID},
				))
				assertHandlerStatus(t, w, http.StatusBadRequest)
				assert.Contains(w.Body.String(), "rerun the panel")
			}
		})
	}
}

func TestRequiredMemberFailuresMatchesCICommitStatus(t *testing.T) {
	assert := assert.New(t)
	results := []reviewpkg.ReviewResult{
		{Status: reviewpkg.ResultDone},
		{Status: reviewpkg.ResultFailed, Error: "boom"},
		{Status: "canceled", Error: "user canceled"},
		{Status: reviewpkg.ResultFailed, Error: "boom", AllowFailure: true},
		{Status: reviewpkg.ResultFailed, Error: reviewpkg.QuotaErrorPrefix + "exhausted"},
		{Status: "canceled", Error: reviewpkg.TimeoutErrorPrefix + "batch timed out"},
		{Status: reviewpkg.ResultFailed, Error: reviewpkg.OutageError("down")},
	}
	failed, skipped := reviewpkg.RequiredMemberFailures(results)
	assert.Equal(2, failed)
	assert.Equal(3, skipped)
}
