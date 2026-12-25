package daemon

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/tokens"
)

type observingBroadcaster struct {
	Broadcaster
	observe func(Event)
}

func (b *observingBroadcaster) Broadcast(event Event) {
	b.observe(event)
	b.Broadcaster.Broadcast(event)
}

// markMemberRunning transitions a queued member job to running so that the
// status-guarded CompleteJob/FailJob transitions take effect by ID.
func markMemberRunning(t *testing.T, tc *workerTestContext, jobID int64) {
	t.Helper()
	_, err := tc.DB.ExecContext(t.Context(),
		"UPDATE review_jobs SET status = 'running', worker_id = ? WHERE id = ?",
		testWorkerID, jobID,
	)
	require.NoError(t, err)
}

// completeMember drives a specific member to a done review with the given output.
func completeMember(t *testing.T, tc *workerTestContext, jobID int64, ag, output string) {
	t.Helper()
	markMemberRunning(t, tc, jobID)
	require.NoError(t, testutil.CompleteReviewFixture(tc.DB, jobID, ag, "", output))
}

// failMember drives a specific member to terminal failure.
func failMember(t *testing.T, tc *workerTestContext, jobID int64) {
	t.Helper()
	failMemberWithError(t, tc, jobID, "boom")
}

func failMemberWithError(t *testing.T, tc *workerTestContext, jobID int64, errMsg string) {
	t.Helper()
	markMemberRunning(t, tc, jobID)
	ok, err := tc.DB.FailJob(jobID, testWorkerID, errMsg)
	require.NoError(t, err)
	require.True(t, ok, "FailJob should mark the running member failed")
}

// setSynthesisAgent points the run's synthesis job at a specific agent so tests
// can attach a uniquely-named FakeAgent without clobbering the global "test"
// agent that the rest of the package relies on.
func setSynthesisAgent(t *testing.T, tc *workerTestContext, runUUID uuid.UUID, agentName string) {
	t.Helper()
	_, err := tc.DB.ExecContext(t.Context(),
		"UPDATE review_jobs SET agent = ? WHERE panel_run_uuid = ? AND panel_role = 'synthesis'",
		agentName, runUUID,
	)
	require.NoError(t, err)
}

// setSynthesisInstructions stores panel synthesis instructions on the run's
// synthesis job in the same encoding production writes.
func setSynthesisInstructions(t *testing.T, tc *workerTestContext, runUUID uuid.UUID, instructions string) {
	t.Helper()
	raw, err := synthesisJobConfig{Instructions: instructions}.encode()
	require.NoError(t, err)
	_, err = tc.DB.ExecContext(t.Context(),
		"UPDATE review_jobs SET panel_member_config_json = ? WHERE panel_run_uuid = ? AND panel_role = 'synthesis'",
		raw, runUUID,
	)
	require.NoError(t, err)
}

// releaseAndClaimSynthesis releases the gated synthesis job for the run and
// claims it, asserting the claimed job is the synthesis row.
func releaseAndClaimSynthesis(
	t *testing.T, tc *workerTestContext, runUUID uuid.UUID,
) *storage.ReviewJob {
	t.Helper()
	require.NoError(t, tc.DB.MaybeReleasePanelSynthesis(runUUID))
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed, "expected the released synthesis job to be claimable")
	require.True(t, claimed.IsSynthesisJob(), "claimed job must be the synthesis row")
	return claimed
}

// registerNeverCalledAgent registers a FakeAgent that flips *called and fails
// the test if it is ever invoked. Used to prove the no-agent branches.
func registerNeverCalledAgent(t *testing.T, name string, called *bool) {
	t.Helper()
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: name,
		ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
			*called = true
			assert.Fail(t, "synthesis agent must not be invoked in the no-agent branch")
			return "", nil
		},
	})
}

func TestAllMembersPassedIgnoresAllowedFailure(t *testing.T) {
	results := []reviewpkg.ReviewResult{
		{Status: reviewpkg.ResultDone, Output: "High: no actionable findings.", Verdict: storage.VerdictPass},
		{Status: reviewpkg.ResultFailed, Error: "pi host disappeared", AllowFailure: true},
	}
	succeeded := filterSucceeded(results)

	assert.True(t, allMembersPassed(results, succeeded))
}

// A member split into smaller ranges is represented by its halves, so a panel
// whose halves all passed still skips the synthesis agent.
func TestAllMembersPassedIgnoresSplitMember(t *testing.T) {
	passed := reviewpkg.ReviewResult{Status: reviewpkg.ResultDone, Output: "No issues found.", Verdict: storage.VerdictPass}
	results := []reviewpkg.ReviewResult{
		{Status: reviewpkg.ResultSkipped, Skipped: true, SkipReason: splitReviewReason},
		passed,
		passed,
	}
	assert.True(t, allMembersPassed(results, filterSucceeded(results)))

	results[0].SkipReason = "nothing to review"
	assert.False(t, allMembersPassed(results, filterSucceeded(results)))
}

// TestSynthesisExcludesNonVotingMember verifies a non_voting member's findings
// never reach synthesis or the verdict: with one voting member that passed and
// one non-voting member that failed the review, the panel passes without ever
// invoking the synthesis agent, while the non-voting review stays stored.
func TestSynthesisExcludesNonVotingMember(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-non-voting-member"
	registerPassingAgent(t, memberAgent)

	var synthCalled bool
	const synthAgent = "synth-non-voting"
	registerNeverCalledAgent(t, synthAgent, &synthCalled)

	runUUID, members, _ := enqueuePanelRun(t, tc, "trial-panel", []memberSpec{
		{name: "voter", agent: memberAgent},
		{name: "observer", agent: memberAgent, nonVoting: true},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	completeMember(t, tc, members[0].ID, memberAgent, "No issues found.")
	completeMember(t, tc, members[1].ID, memberAgent, "- High: nil deref in a.go:1")

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	review, err := tc.DB.GetReviewByJobID(synth.ID)
	require.NoError(t, err)
	assert.Equal(storage.VerdictPass, storage.ParseVerdict(review.Output))
	assert.NotContains(review.Output, "nil deref")
	assert.False(synthCalled, "a lone voting member passes through; the observer must not trigger synthesis")

	observer, err := tc.DB.GetReviewByJobID(members[1].ID)
	require.NoError(t, err)
	assert.Contains(observer.Output, "nil deref", "the non-voting review itself is still stored")
}

func TestFilterSucceededRejectsEmptyOutputPlaceholder(t *testing.T) {
	results := []reviewpkg.ReviewResult{
		{Status: reviewpkg.ResultDone, Output: "No review output generated"},
		{Status: reviewpkg.ResultDone, Output: "Finding A"},
	}

	assert.Equal(t, results[1:], filterSucceeded(results))
}

func TestFilterSucceededRejectsUnreadableDiffWithoutVerdict(t *testing.T) {
	const unreadable = "I am unable to read the diff file because it is ignored by configured ignore patterns."
	results := []reviewpkg.ReviewResult{
		{Status: reviewpkg.ResultDone, Output: unreadable},
		{Status: reviewpkg.ResultDone, Output: unreadable, Verdict: storage.VerdictFail},
		{Status: reviewpkg.ResultDone, Output: "- High: nil deref in a.go:1"},
	}

	assert.Equal(t, results[2:], filterSucceeded(results),
		"a done member with unreadable output never reviewed the code, whatever verdict was stored")
}

// jobAgentInvoked reads the raw agent_invoked cost-eligibility marker for a job.
func jobAgentInvoked(t *testing.T, tc *workerTestContext, jobID int64) bool {
	t.Helper()
	var invoked int
	require.NoError(t, tc.DB.QueryRowContext(t.Context(),
		`SELECT agent_invoked FROM review_jobs WHERE id = ?`, jobID).Scan(&invoked))
	return invoked == 1
}

// TestRunSynthesisAgentMarksInvokedOnlyWhenAgentRuns is the regression for the
// pre-agent over-count: a synthesis job whose checkout fails before the agent
// runs must not be marked agent_invoked, while one whose agent actually runs
// must be. The marker moved out of configureSynthesisAgent (which precedes the
// checkout gate) to immediately before each agent call.
func TestRunSynthesisAgentMarksInvokedOnlyWhenAgentRuns(t *testing.T) {
	t.Parallel()
	t.Run("checkout failure is not counted as an agent run", func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		const synthAgent = "synth-checkout-fail"
		registerPassingAgent(t, synthAgent)

		_, _, synth := enqueuePanelRun(t, tc, "checkout-fail-panel", []memberSpec{
			{name: "m0", agent: "test"},
		})
		// Synthesis uses the regular Review path, which runs prepareJobCheckout. Force a CI exact checkout (source=ci) at a head
		// that cannot resolve so the checkout fails before the agent runs, with
		// retries pre-exhausted and no backup so the failure is terminal: FailJob
		// preserves agent_invoked, whereas a requeue would clear it and mask a
		// marker leaked during agent configuration.
		_, err := tc.DB.ExecContext(t.Context(),
			`UPDATE review_jobs SET status='running', worker_id=?, retry_count=?, agent=?, backup_agent='', source=?, git_ref=? WHERE id=?`,
			testWorkerID, maxRetries, synthAgent, storage.JobSourceCI,
			"deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", synth.ID)
		require.NoError(t, err)
		job, err := tc.DB.GetJobByID(synth.ID)
		require.NoError(t, err)

		_, _, _, runErr := tc.Pool.runSynthesisAgent(t.Context(), testWorkerID, job, nil, "prompt")
		require.Error(t, runErr, "checkout must fail before the agent runs")

		failed, err := tc.DB.GetJobByID(synth.ID)
		require.NoError(t, err)
		assert.Equal(t, storage.JobStatusFailed, failed.Status, "retries exhausted -> terminal failed")
		assert.False(t, jobAgentInvoked(t, tc, synth.ID),
			"a checkout failure that never ran an agent must not be counted, even at terminal failure")
	})

	t.Run("successful synthesis run is counted", func(t *testing.T) {
		tc := newWorkerTestContext(t, 1)
		const synthAgent = "synth-runs-ok"
		agent.RegisterForTest(t, &agent.FakeAgent{
			NameStr: synthAgent,
			ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
				return `{"schema_version":4,"summary":"No issues found.","verdict":"pass","findings":[]}`, nil
			},
		})

		_, _, synth := enqueuePanelRun(t, tc, "runs-ok-panel", []memberSpec{
			{name: "m0", agent: "test"},
		})
		sha := testutil.GetHeadSHA(t, tc.TmpDir)
		_, err := tc.DB.ExecContext(t.Context(),
			`UPDATE review_jobs SET status='running', worker_id=?, agent=?, source='', git_ref=? WHERE id=?`,
			testWorkerID, synthAgent, sha, synth.ID)
		require.NoError(t, err)
		job, err := tc.DB.GetJobByID(synth.ID)
		require.NoError(t, err)

		_, _, _, runErr := tc.Pool.runSynthesisAgent(t.Context(), testWorkerID, job, nil, "prompt")
		require.NoError(t, runErr)
		assert.True(t, jobAgentInvoked(t, tc, synth.ID),
			"a synthesis agent that actually runs must be marked agent_invoked")
	})
}

type synthesisEntrypointTestAgent struct {
	name         string
	model        string
	streamLine   string
	result       string
	synthPrompt  string
	reviewCalled bool
}

func (a *synthesisEntrypointTestAgent) Name() string { return a.name }

func (a *synthesisEntrypointTestAgent) Review(_ context.Context, _, _, prompt string, output io.Writer) (string, error) {
	a.reviewCalled = true
	a.synthPrompt = prompt
	if output != nil && a.streamLine != "" {
		if _, err := io.WriteString(output, a.streamLine+"\n"); err != nil {
			return "", err
		}
	}
	if a.result != "" {
		return a.result, nil
	}
	return `{"schema_version":4,"summary":"synthesized output","verdict":"pass","findings":[{"severity":"medium","kind":"defect","confidence":0.8,"problem":"combined","fix":"fix","file":"test.txt","start_line":1,"end_line":1,"sources":[1]}]}`, nil
}

func (a *synthesisEntrypointTestAgent) WithReasoning(agent.ReasoningLevel) agent.Agent { return a }

func (a *synthesisEntrypointTestAgent) WithAgentic(bool) agent.Agent { return a }

func (a *synthesisEntrypointTestAgent) WithModel(model string) agent.Agent {
	a.model = model
	return a
}

func (a *synthesisEntrypointTestAgent) CommandLine() string { return a.name }

type unavailableSynthesisCommandAgent struct {
	name    string
	command string
}

func (a *unavailableSynthesisCommandAgent) Name() string { return a.name }

func (a *unavailableSynthesisCommandAgent) Review(context.Context, string, string, string, io.Writer) (string, error) {
	return "", fmt.Errorf("unavailable synthesis primary should not run")
}

func (a *unavailableSynthesisCommandAgent) WithReasoning(agent.ReasoningLevel) agent.Agent {
	return a
}

func (a *unavailableSynthesisCommandAgent) WithAgentic(bool) agent.Agent { return a }

func (a *unavailableSynthesisCommandAgent) WithModel(string) agent.Agent { return a }

func (a *unavailableSynthesisCommandAgent) CommandLine() string { return a.command }

func (a *unavailableSynthesisCommandAgent) CommandName() string { return a.command }

func TestHeadOf(t *testing.T) {
	assert := assert.New(t)
	assert.Equal("headsha", headOf("basesha..headsha"), "range returns the head side")
	assert.Equal("plainsha", headOf("plainsha"), "plain ref is unchanged")
	assert.Equal("c", headOf("a..b..c"), "uses the part after the last ..")
	assert.Empty(headOf(""), "empty ref stays empty")
}

// runningSynthesisJob enqueues a one-member panel and returns its synthesis
// job running on testWorkerID with the given execution and backup agents.
func runningSynthesisJob(
	t *testing.T, tc *workerTestContext, panel, agentName, model, backupAgent, backupModel string,
) *storage.ReviewJob {
	t.Helper()
	_, _, synthJob := enqueuePanelRun(t, tc, panel, []memberSpec{{name: "m0", agent: "test"}})
	_, err := tc.DB.ExecContext(t.Context(),
		`UPDATE review_jobs
		 SET status = 'running', worker_id = ?, agent = ?, model = ?, backup_agent = ?, backup_model = ?
		 WHERE id = ?`,
		testWorkerID, agentName, model, backupAgent, backupModel, synthJob.ID,
	)
	require.NoError(t, err)
	job, err := tc.DB.GetJobByID(synthJob.ID)
	require.NoError(t, err)
	return job
}

func TestConfigureSynthesisAgentUsesStoredBackupWhenPrimaryUnavailable(t *testing.T) {
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const primaryAgent = "synth-primary-unavailable"
	agent.RegisterForTest(t, &unavailableSynthesisCommandAgent{
		name:    primaryAgent,
		command: "roborev-test-missing-synthesis-primary",
	})

	const backupAgent = "synth-explicit-backup"
	backup := &synthesisEntrypointTestAgent{name: backupAgent}
	agent.RegisterForTest(t, backup)

	t.Setenv("PATH", t.TempDir())
	originalCodex, err := agent.Get("codex")
	require.NoError(t, err)
	agent.Register(&agent.FakeAgent{NameStr: "codex"})
	t.Cleanup(func() { agent.Register(originalCodex) })

	synth := runningSynthesisJob(t, tc, "backup-panel", primaryAgent, "primary-model", backupAgent, "backup-model")

	configured, agentName, err := tc.Pool.configureSynthesisAgentContext(t.Context(), testWorkerID, synth)
	require.NoError(t, err)

	assert.Equal(backupAgent, agentName)
	assert.Equal(backupAgent, configured.Name())
	configuredBackup, ok := configured.(*synthesisEntrypointTestAgent)
	require.True(t, ok)
	assert.Equal("backup-model", configuredBackup.model)
}

func TestSynthesisAvailabilityFallbackExperimentReport(t *testing.T) {
	for _, tc := range []struct{ name, planned, selected string }{
		{"backup", "report-synthesis-unavailable", "report-synthesis-backup"},
		{"alias", "claude", "claude-code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wc := newWorkerTestContext(t, 1)
			const clean = `{"schema_version":4,"summary":"No issues found.","verdict":"pass","findings":[]}`
			backup := &synthesisEntrypointTestAgent{name: "report-synthesis-backup", result: clean}
			agent.RegisterForTest(t, backup)
			switch tc.name {
			case "backup":
				agent.RegisterForTest(t, &unavailableSynthesisCommandAgent{name: tc.planned, command: "roborev-test-missing-report-primary"})
			case "alias":
				original, err := agent.Get("claude-code")
				require.NoError(t, err)
				t.Cleanup(func() { agent.Register(original) })
				agent.Register(&synthesisEntrypointTestAgent{name: tc.selected, result: clean})
			}
			run := uuid.New()
			sha := testutil.GetHeadSHA(t, wc.TmpDir)
			opts, err := panelSynthesisOpts(targetDescriptor{}, "example", run, config.SynthesisSpec{Agent: tc.planned, Model: "primary-model", BackupAgent: "report-synthesis-backup", BackupModel: "backup-model"}, nil, wc.Pool.cfgGetter.Config())
			require.NoError(t, err)
			opts.RepoID, opts.GitRef = wc.Repo.ID, sha
			memberOpts := []storage.EnqueueOpts{
				{RepoID: wc.Repo.ID, GitRef: sha, Agent: "test", PanelRunUUID: &run, PanelMemberName: "voter"},
				{RepoID: wc.Repo.ID, GitRef: sha, Agent: "test", PanelRunUUID: &run, PanelMemberName: "second", PanelMemberIndex: 1},
			}
			plan, err := experimentPlanForPanel(memberOpts, opts)
			require.NoError(t, err)
			opts.Experiment, err = storageAssignmentForExperiment(&config.ExperimentAssignment{ID: "synthesis-v1", DefinitionHash: "definition", DefinitionJSON: `{"ratio":0.5}`, Arm: config.ExperimentArmExperimental, SubjectHash: "topic"}, plan)
			require.NoError(t, err)
			members, synth, err := wc.DB.EnqueuePanelRun(memberOpts, opts)
			require.NoError(t, err)
			for i, member := range members {
				markMemberRunning(t, wc, member.ID)
				require.NoError(t, wc.DB.MarkJobAgentInvoked(member.ID, testWorkerID, "test"))
				output := "No issues found."
				if i == 0 {
					output = `{"schema_version":4,"summary":"Found an issue.","verdict":"fail","findings":[{"severity":"high","kind":"defect","confidence":0.8,"problem":"A value is lost.","fix":"Preserve the value.","file":"test.txt","start_line":1,"end_line":1}]}`
				}
				require.NoError(t, testutil.CompleteReviewFixture(wc.DB, member.ID, "test", "", output))
			}
			job := releaseAndClaimSynthesis(t, wc, run)
			wc.Pool.processSynthesisJob(t.Context(), testWorkerID, job)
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

func TestConfigureSynthesisAgentKeepsPrimaryModelWhenBackupMatchesPrimary(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const synthAgent = "synth-primary-is-backup"
	synth := &synthesisEntrypointTestAgent{name: synthAgent}
	agent.RegisterForTest(t, synth)

	job := runningSynthesisJob(t, tc, "same-agent-backup-panel", synthAgent, "primary-model", synthAgent, "backup-model")

	configured, agentName, err := tc.Pool.configureSynthesisAgentContext(t.Context(), testWorkerID, job)
	require.NoError(t, err)

	assert.Equal(synthAgent, agentName)
	assert.Equal(synthAgent, configured.Name())
	configuredSynth, ok := configured.(*synthesisEntrypointTestAgent)
	require.True(t, ok)
	assert.Equal("primary-model", configuredSynth.model)
}

func TestConfigureSynthesisAgentACPModel(t *testing.T) {
	for _, tc := range []struct {
		name, acpName, command, primary, backup string
		// onlyACPOnPath hides every other binary so the primary is unavailable.
		onlyACPOnPath        bool
		wantAgent, wantModel string
	}{
		{"configured ACP alias keeps primary model", "primary-acp", "primary-acp", "acp.primary-acp", "acp", false, "acp.primary-acp", "primary-model"},
		{"named ACP backup uses backup model", "goose", "backup-acp", "codex", "acp.goose", true, "acp.goose", "backup-model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			wc := newWorkerTestContext(t, 1)

			binDir := t.TempDir()
			acpBinary := tc.command
			if runtime.GOOS == "windows" {
				acpBinary += ".exe"
			}
			require.NoError(t, os.WriteFile(filepath.Join(binDir, acpBinary), []byte("#!/bin/sh\nexit 0\n"), 0o755))
			path := binDir
			if !tc.onlyACPOnPath {
				path += string(os.PathListSeparator) + os.Getenv("PATH")
			}
			t.Setenv("PATH", path)
			wc.Pool.cfgGetter.Config().ACP = config.ACPAgentConfigs{tc.acpName: {Command: tc.command}}

			job := runningSynthesisJob(t, wc, tc.acpName+"-panel", tc.primary, "primary-model", tc.backup, "backup-model")

			configured, agentName, err := wc.Pool.configureSynthesisAgentContext(t.Context(), testWorkerID, job)
			require.NoError(t, err)

			assert.Equal(tc.wantAgent, agentName)
			configuredACP, ok := configured.(*agent.ACPAgent)
			require.True(t, ok)
			assert.Equal(tc.wantModel, configuredACP.Model)
		})
	}
}

func TestConfigureSynthesisAgentUsesCISnapshottedACPConfig(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	binDir := t.TempDir()
	frozenCommand := filepath.Join(binDir, "frozen-synthesis-goose")
	liveCommand := filepath.Join(binDir, "live-synthesis-goose")
	if runtime.GOOS == "windows" {
		frozenCommand += ".cmd"
		liveCommand += ".cmd"
	}
	script := []byte("#!/bin/sh\nexit 0\n")
	require.NoError(t, os.WriteFile(frozenCommand, script, 0o755))
	require.NoError(t, os.WriteFile(liveCommand, script, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, ".roborev.toml"),
		fmt.Appendf(nil, "[acp.goose]\ncommand = %q\n", liveCommand), 0o644))
	snapshot, err := json.Marshal(struct {
		ACP config.ACPAgentConfigs `json:"acp"`
	}{ACP: config.ACPAgentConfigs{"goose": {Command: frozenCommand}}})
	require.NoError(t, err)

	_, _, synthJob := enqueuePanelRun(t, tc, "ci-acp-synthesis", []memberSpec{
		{name: "m0", agent: "test"},
	})
	_, err = tc.DB.ExecContext(t.Context(),
		`UPDATE review_jobs
		 SET status = 'running', worker_id = ?, source = ?, agent = ?, panel_member_config_json = ?
		 WHERE id = ?`,
		testWorkerID, storage.JobSourceCI, "acp.goose", string(snapshot), synthJob.ID,
	)
	require.NoError(t, err)
	job, err := tc.DB.GetJobByID(synthJob.ID)
	require.NoError(t, err)

	configured, agentName, err := tc.Pool.configureSynthesisAgentContext(t.Context(), testWorkerID, job)
	require.NoError(t, err)
	assert.Equal(t, "acp.goose", agentName)
	configuredACP, ok := configured.(*agent.ACPAgent)
	require.True(t, ok)
	assert.Equal(t, frozenCommand, configuredACP.CommandName())
}

func TestSynthesisAllFailed(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-all-failed"
	registerPassingAgent(t, memberAgent)

	var synthCalled bool
	const synthAgent = "synth-all-failed"
	registerNeverCalledAgent(t, synthAgent, &synthCalled)

	runUUID, members, _ := enqueuePanelRun(t, tc, "all-failed-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	for _, m := range members {
		failMember(t, tc, m.ID)
	}

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	_, output, cancelOutput := tc.Pool.SubscribeJobOutput(synth.ID)
	defer cancelOutput()
	tc.Pool.processJob(testWorkerID, synth)

	requireOutputChannelClosed(t, output)
	tc.assertJobStatus(t, synth.ID, storage.JobStatusFailed)
	_, err := tc.DB.GetReviewByJobID(synth.ID)
	require.Error(t, err, "a failed panel must not store a completed review")
	assert.False(synthCalled, "no agent should run when every member failed")
}

func TestSynthesisAllQuotaSkippedDoesNotStoreFailReview(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-all-quota-member"
	registerPassingAgent(t, memberAgent)

	var synthCalled bool
	const synthAgent = "synth-all-quota"
	registerNeverCalledAgent(t, synthAgent, &synthCalled)

	runUUID, members, _ := enqueuePanelRun(t, tc, "all-quota-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	for _, m := range members {
		failMemberWithError(t, tc, m.ID, reviewpkg.QuotaErrorPrefix+"agent quota exhausted")
	}

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	got := tc.assertJobStatus(t, synth.ID, storage.JobStatusFailed)
	assert.Contains(got.Error, reviewpkg.QuotaErrorPrefix)
	_, err := tc.DB.GetReviewByJobID(synth.ID)
	require.Error(t, err, "all-quota synthesis must not store a verdict-bearing review")
	assert.False(synthCalled, "no agent should run when every member was skipped")
}

func TestSynthesisSingleSuccessPassthrough(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-single"
	registerPassingAgent(t, memberAgent)

	var synthCalled bool
	const synthAgent = "synth-single"
	registerNeverCalledAgent(t, synthAgent, &synthCalled)

	runUUID, members, _ := enqueuePanelRun(t, tc, "single-success-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent, allowFailure: true},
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
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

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
	lookup, err := server.humaListJobs(t.Context(), &ListJobsInput{ID: synth.ID})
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

	jobs, err := tc.DB.ListJobs("", "", 0, 0, storage.WithExcludePanelRole(storage.PanelRoleMember))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(memberAgent, jobs[0].Agent)
	assert.Empty(jobs[0].Model)
	page, err := tc.DB.ExportReviews(storage.ExportReviewsOptions{Profile: storage.ExportProfileContent})
	require.NoError(t, err)
	require.Len(t, page.Reviews, 1)
	assert.Equal(memberAgent, page.Reviews[0].Agent)
	assert.Nil(page.Reviews[0].Model)
	summary, err := tc.DB.GetSummary(storage.SummaryOptions{})
	require.NoError(t, err)
	require.Len(t, summary.Agents, 1)
	stats := summary.Agents[0]
	assert.Equal(memberAgent, stats.Agent)
	assert.Equal(2, stats.Total)
	assert.Equal(1, stats.Passed)
	assert.Zero(stats.Failed)
	assert.Equal(1, stats.Errors)
}

// TestSynthesisInstructionsRunAgentForSingleSuccess verifies a panel with
// synthesis instructions runs the synthesis agent even when only one member
// succeeded, and that the agent receives the instructions in place of the
// merge-only rules.
func TestSynthesisInstructionsRunAgentForSingleSuccess(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-instructed-member"
	registerPassingAgent(t, memberAgent)

	var captured string
	const synthAgent = "synth-instructed"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: synthAgent,
		ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
			captured = prompt
			return `{"schema_version":4,"summary":"Verified","verdict":"fail","findings":[{"severity":"high","kind":"defect","confidence":0.9,"problem":"Label: just fix. Nil map write.","fix":"Initialize the map.","file":"alpha.go","start_line":3,"end_line":3,"sources":[1]}]}`, nil
		},
	})

	runUUID, members, _ := enqueuePanelRun(t, tc, "instructed-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	setSynthesisInstructions(t, tc, runUUID, "Label each finding just fix or needs the user.")
	completeMember(t, tc, members[0].ID, memberAgent, "High: nil map write in alpha.go:3")
	failMember(t, tc, members[1].ID)

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	review, err := tc.DB.GetReviewByJobID(synth.ID)
	require.NoError(t, err)
	assert.Equal(synthAgent, review.Agent, "the synthesis agent, not a passthrough, produced the review")
	assert.Contains(review.Output, "Label: just fix. Nil map write.")

	assert.Contains(captured, "## Additional synthesis instructions\nLabel each finding just fix or needs the user.\n")
	assert.Contains(captured, "High: nil map write in alpha.go:3")
	assert.NotContains(captured, "or inspect the repository")
}

func TestSynthesisSingleSuccessWithMinSeverityPassesThroughBelowThreshold(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-single-minsev-member"
	registerPassingAgent(t, memberAgent)

	var synthCalled bool
	const synthAgent = "panel-single-minsev-synth"
	registerNeverCalledAgent(t, synthAgent, &synthCalled)

	runUUID, members, synthJob := enqueuePanelRun(t, tc, "single-success-minsev-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent, allowFailure: true},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	_, err := tc.DB.ExecContext(t.Context(),
		"UPDATE review_jobs SET min_severity = ? WHERE id = ?",
		"medium", synthJob.ID,
	)
	require.NoError(t, err)
	const memberOutput = "## Review Findings\n\n- Severity: Low\n- Location: low.go:1\n- Problem: low-only\n- Fix: low fix"
	completeMember(t, tc, members[0].ID, memberAgent, memberOutput)
	failMember(t, tc, members[1].ID)

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	review, err := tc.DB.GetReviewByJobID(synth.ID)
	require.NoError(t, err)
	assert.Contains(review.Output, memberOutput, "low findings stay in the output")
	require.NotNil(t, review.VerdictBool)
	assert.Equal(1, *review.VerdictBool, "a low-only review passes a medium threshold")
	assert.Equal(memberAgent, review.Agent, "passthrough remains labeled with the surviving member")
	assert.False(synthCalled, "single-success panels never need a synthesis agent")
}

func TestSynthesisSinglePassingSuccessWithMinSeverityPassthrough(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-single-minsev-pass-member"
	registerPassingAgent(t, memberAgent)

	var synthCalled bool
	const synthAgent = "panel-single-minsev-pass-synth"
	registerNeverCalledAgent(t, synthAgent, &synthCalled)

	runUUID, members, synthJob := enqueuePanelRun(t, tc, "single-success-minsev-pass-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent, allowFailure: true},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	_, err := tc.DB.ExecContext(t.Context(),
		"UPDATE review_jobs SET min_severity = CASE WHEN id = ? THEN 'low' ELSE 'medium' END WHERE id IN (?, ?)",
		members[0].ID, members[0].ID, synthJob.ID,
	)
	require.NoError(t, err)
	const memberOutput = "## Review Findings\n\nThe summary claims a high issue.\n\n### 1. Low\n\n**Problem:** low-only\n\n**Fix:** low fix"
	structured := jsontext.Value(`{
  "schema_version": 2,
  "summary": "The summary claims a high issue.",
  "verdict": "pass",
  "findings": [
    {"severity":"low","problem":"low-only","fix":"low fix","location":null}
  ]
}`)
	markMemberRunning(t, tc, members[0].ID)
	require.NoError(t, tc.DB.CompleteJobResult(
		members[0].ID, memberAgent, storage.ReviewCompletion{
			Output:           memberOutput,
			Verdict:          storage.VerdictFail,
			StructuredOutput: structured,
		}))
	failMember(t, tc, members[1].ID)

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	review, err := tc.DB.GetReviewByJobID(synth.ID)
	require.NoError(t, err)
	assert.Contains(review.Output, "No findings at or above medium severity.")
	assert.Contains(review.Output, "low-only", "findings below the threshold are still rendered")
	require.NotNil(t, review.VerdictBool)
	assert.Equal(1, *review.VerdictBool, "panel threshold must use the structured findings")
	assert.Equal(memberAgent, review.Agent, "passthrough remains labeled with the surviving member")
	require.NotNil(t, review.StructuredOutput, "passthrough keeps the member's structured findings")
	assert.Equal("The summary claims a high issue.\n\n**Reviewers:** m0 completed; m1 failed, allowed to fail.",
		review.StructuredOutput["summary"])
	assert.False(synthCalled, "passing single-success min-severity panel must not invoke synthesis")
	memberReview, err := tc.DB.GetReviewByJobID(members[0].ID)
	require.NoError(t, err)
	assert.Equal("The summary claims a high issue.", memberReview.StructuredOutput["summary"])
}

func TestSynthesisPassingMembersWithRetainedFindingsStillSynthesize(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-retained-findings-member"
	registerPassingAgent(t, memberAgent)

	synthAgent := &synthesisEntrypointTestAgent{
		name:   "panel-retained-findings-synth",
		result: `{"schema_version":4,"summary":"Combined.","verdict":"pass","findings":[{"severity":"low","kind":"improvement","confidence":0.6,"problem":"shared nit","fix":"tidy","file":null,"start_line":null,"end_line":null,"sources":[1,2]}]}`,
	}
	agent.RegisterForTest(t, synthAgent)

	runUUID, members, synthJob := enqueuePanelRun(t, tc, "retained-findings-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent.name)
	_, err := tc.DB.ExecContext(t.Context(),
		"UPDATE review_jobs SET min_severity = ? WHERE id = ?", "medium", synthJob.ID,
	)
	require.NoError(t, err)
	structured := jsontext.Value(`{
  "schema_version": 2,
  "summary": "One nit.",
  "verdict": "pass",
  "findings": [
    {"severity":"low","problem":"shared nit","fix":"tidy","location":null}
  ]
}`)
	for _, m := range members {
		markMemberRunning(t, tc, m.ID)
		require.NoError(t, tc.DB.CompleteJobResult(
			m.ID, memberAgent, storage.ReviewCompletion{
				Output:           "## Summary\n\nOne nit.\n\n## Findings\n\n### 1. Low\n\n**Problem:** shared nit\n\n**Fix:** tidy\n",
				Verdict:          storage.VerdictFail,
				StructuredOutput: structured,
			}))
	}

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	review, err := tc.DB.GetReviewByJobID(synth.ID)
	require.NoError(t, err)
	assert.Contains(synthAgent.synthPrompt, "shared nit", "retained findings reach the synthesis agent")
	assert.NotContains(synthAgent.synthPrompt, "at or above", "the threshold is hidden from synthesis")
	assert.Contains(review.Output, "shared nit", "retained findings survive synthesis")
	assert.NotEqual("No issues found.", review.Output)
	require.NotNil(t, review.VerdictBool)
	assert.Equal(1, *review.VerdictBool, "low-only findings pass a medium threshold")
}

func TestSynthesisAllPassingSkipsAgent(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-all-pass"
	registerPassingAgent(t, memberAgent)

	var synthCalled bool
	const synthAgent = "synth-all-pass"
	registerNeverCalledAgent(t, synthAgent, &synthCalled)

	runUUID, members, _ := enqueuePanelRun(t, tc, "all-pass-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	completeMember(t, tc, members[0].ID, memberAgent, "No issues found.")
	completeMember(t, tc, members[1].ID, memberAgent, "No findings to report.")
	_, err := tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET agent_invoked=1,token_usage=? WHERE id=?", `{"has_cost":true,"cost_usd":0.01}`, members[0].ID)
	require.NoError(t, err)

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	review, err := tc.DB.GetReviewByJobID(synth.ID)
	require.NoError(t, err)
	assert.Equal("No issues found.", review.StructuredOutput["summary"])
	assert.Equal(1, strings.Count(review.Output, "No issues found."))
	assert.Equal(storage.VerdictPass, storage.ParseVerdict(review.Output))
	assert.False(synthCalled, "clean panels must not invoke an extra synthesis agent")
	parent, err := tc.DB.GetJobByID(synth.ID)
	require.NoError(t, err)
	assert.Empty(parent.TokenUsage, "clean synthesis must not copy member usage into the no-agent parent")
	assert.False(jobAgentInvoked(t, tc, synth.ID))
}

func TestSynthesisUsesReviewEntrypoint(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-synthesis-entrypoint-member"
	registerPassingAgent(t, memberAgent)

	synthAgent := &synthesisEntrypointTestAgent{name: "panel-synthesis-entrypoint"}
	agent.RegisterForTest(t, synthAgent)

	runUUID, members, synth := enqueuePanelRun(t, tc, "entrypoint-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent.name)
	completeMember(t, tc, members[0].ID, memberAgent, "Review #1\n\n## Review Findings\n\n- Severity: Medium\n- Location: a.go:1\n- Problem: A\n- Fix: Fix A")
	completeMember(t, tc, members[1].ID, memberAgent, "Review #2\n\n## Review Findings\n\n- Severity: Medium\n- Location: b.go:2\n- Problem: B\n- Fix: Fix B")

	claimed := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, claimed)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	review, err := tc.DB.GetReviewByJobID(synth.ID)
	require.NoError(t, err)
	assert.Contains(review.Output, "combined")
	require.NotNil(t, review.VerdictBool)
	assert.Equal(0, *review.VerdictBool)
	assert.True(synthAgent.reviewCalled, "synthesis uses the ordinary review entrypoint")
	assert.Contains(synthAgent.synthPrompt, "Review #1")
	assert.NotContains(synthAgent.synthPrompt, "Review the code changes in commit")
}

func TestSynthesisInvalidJSONRetriesWithoutStoringReview(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-invalid-json-member"
	registerPassingAgent(t, memberAgent)
	synthAgent := &synthesisEntrypointTestAgent{
		name:   "panel-invalid-json-synth",
		result: "Markdown without structured synthesis JSON.",
	}
	agent.RegisterForTest(t, synthAgent)

	runUUID, members, synth := enqueuePanelRun(t, tc, "invalid-json-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent.name)
	completeMember(t, tc, members[0].ID, memberAgent, "**Verdict**: FAIL\n\nFinding A")
	completeMember(t, tc, members[1].ID, memberAgent, "**Verdict**: FAIL\n\nFinding B")

	claimed := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, claimed)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusQueued)
	_, err := tc.DB.GetReviewByJobID(synth.ID)
	require.Error(t, err)
}

func TestSynthesisCapturesReplacementSessionAndTokenUsage(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-synthesis-token-member"
	registerPassingAgent(t, memberAgent)

	const synthAgentName = "panel-synthesis-token"
	geminiStream, err := os.ReadFile(filepath.Join("..", "agent", "testdata", "gemini-stream.jsonl"))
	require.NoError(t, err)
	geminiInit, _, found := strings.Cut(string(geminiStream), "\n")
	require.True(t, found)
	synthAgent := &agent.FakeAgent{
		NameStr: synthAgentName,
		ReviewFn: func(_ context.Context, _, _, _ string, output io.Writer) (string, error) {
			firstInit := strings.Replace(geminiInit, "d91bc4f1-01d9-4c9f-9b07-23ae0ecb39f2", "abandoned-session", 1)
			if _, err := io.WriteString(output, firstInit+"\n"); err != nil {
				return "", err
			}
			resetter, ok := output.(interface{ ResetSessionID() error })
			if !ok {
				return "", fmt.Errorf("session output does not support reset")
			}
			if err := resetter.ResetSessionID(); err != nil {
				return "", err
			}
			secondInit := strings.Replace(geminiInit, "d91bc4f1-01d9-4c9f-9b07-23ae0ecb39f2", "successful-session", 1)
			if _, err := io.WriteString(output, secondInit+"\n"); err != nil {
				return "", err
			}
			return `{"schema_version":4,"summary":"No issues found.","verdict":"pass","findings":[]}`, nil
		},
	}
	agent.RegisterForTest(t, synthAgent)

	fetching := make(chan string, 1)
	fetchCtx, unblockFetch := context.WithCancel(t.Context())
	defer unblockFetch()
	tc.Pool.tokenUsageFetcher = func(ctx context.Context, sessionID string) (*tokens.Usage, error) {
		fetching <- sessionID
		<-fetchCtx.Done()
		return &tokens.Usage{CostUSD: 0.03, HasCost: true}, nil
	}
	var usageAtCompletion string
	tc.Pool.broadcaster = &observingBroadcaster{
		Broadcaster: tc.Broadcaster,
		observe: func(event Event) {
			if event.Type != "review.completed" {
				return
			}
			completed, err := tc.DB.GetJobByID(event.JobID)
			require.NoError(t, err)
			usageAtCompletion = completed.TokenUsage
		},
	}

	runUUID, members, synth := enqueuePanelRun(t, tc, "synthesis-token-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgentName)
	completeMember(t, tc, members[0].ID, memberAgent, "Review #1\n\n## Review Findings\n\n- Severity: Medium\n- Location: a.go:1\n- Problem: A\n- Fix: Fix A")
	completeMember(t, tc, members[1].ID, memberAgent, "Review #2\n\n## Review Findings\n\n- Severity: Medium\n- Location: b.go:2\n- Problem: B\n- Fix: Fix B")

	claimed := releaseAndClaimSynthesis(t, tc, runUUID)
	processed := make(chan struct{})
	go func() {
		defer close(processed)
		tc.Pool.processSynthesisJob(t.Context(), testWorkerID, claimed)
	}()
	defer func() {
		unblockFetch()
		<-processed
	}()

	var fetchedSession string
	select {
	case fetchedSession = <-fetching:
	case <-processed:
	}
	require.Equal(t, "successful-session", fetchedSession, "synthesis must reach the blocked usage lookup with the replacement session")

	next := tc.createAndClaimJobWithAgent(t, claimed.GitRef, "worker-next", "test")
	// Wall-clock bound: StartJobAttempt reads the claimed row from SQLite.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release, err := tc.DB.StartJobAttempt(ctx, next, "worker-next", cancel)
	require.NoError(t, err, "the next attempt waited for synthesis usage collection")
	release()

	unblockFetch()
	<-processed

	updated := tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	assert.Equal("successful-session", updated.SessionID)
	assert.Contains(updated.TokenUsage, `"cost_usd":0.03`)
	assert.Contains(updated.TokenUsage, `"has_cost":true`)
	assert.Contains(usageAtCompletion, `"cost_usd":0.03`)
}

func TestSynthesisRejectsProviderCostForReusedSession(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-synthesis-reused-token-member"
	registerPassingAgent(t, memberAgent)

	synthAgent := &synthesisEntrypointTestAgent{
		name:       "panel-synthesis-reused-token",
		streamLine: `{"type":"thread.started","thread_id":"shared-synth-session"}`,
	}
	agent.RegisterForTest(t, synthAgent)

	tc.Pool.tokenUsageFetcher = func(context.Context, string) (*tokens.Usage, error) {
		return &tokens.Usage{CostUSD: 0.03, HasCost: true}, nil
	}

	runUUID, members, synth := enqueuePanelRun(t, tc, "synthesis-reused-token-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent.name)
	completeMember(t, tc, members[0].ID, memberAgent, "Medium issue in a.go")
	completeMember(t, tc, members[1].ID, memberAgent, "Medium issue in b.go")

	reused := tc.createAndClaimJobWithAgent(t, "other-synthesis-ref", "worker-reuse", "codex")
	require.NoError(t, tc.DB.SaveJobSessionID(
		reused.ID, "worker-reuse", "shared-synth-session",
	))
	synthesis := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synthesis)

	updated := tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	usage := tokens.ParseJSON(updated.TokenUsage)
	assert.False(t, usage != nil && usage.HasCost)
}

func TestSynthesisAutoClosesPassingReview(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		enabled    bool
		wantClosed bool
	}{
		{name: "enabled", enabled: true, wantClosed: true},
		{name: "disabled", enabled: false, wantClosed: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			cfg := config.DefaultConfig()
			cfg.AutoClosePassingReviews = tt.enabled
			tc.reconfigurePool(cfg)

			const memberAgent = "panel-auto-close"
			registerPassingAgent(t, memberAgent)

			runUUID, members, _ := enqueuePanelRun(t, tc, "auto-close", []memberSpec{
				{name: "only", agent: memberAgent},
			})
			completeMember(t, tc, members[0].ID, memberAgent, "No issues found.")

			synth := releaseAndClaimSynthesis(t, tc, runUUID)
			_, events := tc.Broadcaster.Subscribe("")
			tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)
			assertCompletionEvents(t, events, synth.ID, "review", tt.wantClosed)

			review, err := tc.DB.GetReviewByJobID(synth.ID)
			require.NoError(t, err)
			assert.Equal(t, tt.wantClosed, review.Closed)
		})
	}
}

func TestSynthesisMultiVerifyDedupe(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-multi-member"
	registerPassingAgent(t, memberAgent)

	var captured string
	const synthAgent = "synth-multi"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: synthAgent,
		ReviewFn: func(_ context.Context, _, _, prompt string, _ io.Writer) (string, error) {
			captured = prompt
			return `{"schema_version":4,"summary":"Combined","verdict":"pass","findings":[{"severity":"high","kind":"defect","confidence":0.9,"problem":"Consolidated finding.","fix":"Fix it.","file":"alpha.go","start_line":1,"end_line":1,"sources":[1,2]}]}`, nil
		},
	})

	sub, ch := tc.Broadcaster.Subscribe("")
	defer tc.Broadcaster.Unsubscribe(sub)

	runUUID, members, _ := enqueuePanelRun(t, tc, "multi-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	completeMember(t, tc, members[0].ID, memberAgent, "Finding A in alpha.go")
	completeMember(t, tc, members[1].ID, memberAgent, "Finding B in beta.go")

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	review, err := tc.DB.GetReviewByJobID(synth.ID)
	require.NoError(t, err)
	assert.Contains(review.Output, "Consolidated finding.")
	assert.Contains(review.Output, "**Reported by:** "+memberAgent)

	assert.Contains(captured, "Only combine the input review results according to these rules")
	assert.Contains(captured, "Finding A in alpha.go")
	assert.Contains(captured, "Finding B in beta.go")

	assertCompletedBroadcast(t, ch, synth.ID)
}

// assertCompletedBroadcast drains the channel until it sees a review.completed
// event for jobID, failing if none arrives within a short deadline. A deadline
// (rather than a fail-on-first-empty default) keeps the helper correct even if
// the broadcast is not already buffered when it is called.
func assertCompletedBroadcast(t *testing.T, ch <-chan Event, jobID int64) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.Type == "review.completed" && ev.JobID == jobID {
				return
			}
		case <-deadline:
			assert.Fail(t, "expected a review.completed event for the synthesis job")
			return
		}
	}
}

func TestSynthesisPassthroughIgnoresAgentCooldown(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-cooldown-member"
	registerPassingAgent(t, memberAgent)

	var synthCalled bool
	const synthAgent = "synth-cooldown"
	registerNeverCalledAgent(t, synthAgent, &synthCalled)

	// Put the synthesis agent in cooldown — the passthrough branch must ignore
	// it because it never invokes the agent.
	tc.Pool.cooldownAgent(synthAgent, time.Now().Add(time.Hour))

	runUUID, members, _ := enqueuePanelRun(t, tc, "cooldown-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	completeMember(t, tc, members[0].ID, memberAgent, "## Review\nNo issues found.")
	failMember(t, tc, members[1].ID)

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	assert.False(synthCalled, "cooldown must not block the no-agent passthrough branch")
}

func TestSynthesisMemberFetchErrorRetries(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-fetch-err"
	registerPassingAgent(t, memberAgent)
	const synthAgent = "synth-fetch-err"
	registerPassingAgent(t, synthAgent)

	runUUID, members, _ := enqueuePanelRun(t, tc, "fetch-err-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	completeMember(t, tc, members[0].ID, memberAgent, "Finding")

	synth := releaseAndClaimSynthesis(t, tc, runUUID)

	// Rename reviews so GetPanelMemberReviews fails to load it. SQLite updates
	// trigger references to the new name, keeping review_jobs updates and the
	// retry path intact.
	_, err := tc.DB.ExecContext(t.Context(), "ALTER TABLE reviews RENAME TO unavailable_reviews")
	require.NoError(t, err)

	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	// A storage error must retry (queued), never complete the synthesis job as
	// an all-failed review.
	got, err := tc.DB.GetJobByID(synth.ID)
	require.NoError(t, err)
	assert.NotEqual(t, storage.JobStatusDone, got.Status, "load error must not complete the job")
	assert.Equal(t, storage.JobStatusQueued, got.Status, "load error should retry the job")
}

// TestSynthesisMultiSuccessRespectsCooldown verifies the agent-backed synthesis
// branch honors the quota cooldown gate (the no-agent branches intentionally do
// not — see TestSynthesisPassthroughIgnoresAgentCooldown).
func TestSynthesisMultiSuccessRespectsCooldown(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-cd-member"
	registerPassingAgent(t, memberAgent)

	var called bool
	const synthAgent = "synth-cd-multi"
	registerNeverCalledAgent(t, synthAgent, &called)

	// Cool the synthesis agent: the multi-success branch must divert instead of
	// invoking a quota-exhausted agent.
	tc.Pool.cooldownAgent(synthAgent, time.Now().Add(time.Hour))

	runUUID, members, _ := enqueuePanelRun(t, tc, "cd-multi-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	completeMember(t, tc, members[0].ID, memberAgent, "Finding A")
	completeMember(t, tc, members[1].ID, memberAgent, "Finding B")

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	assert.False(t, called, "multi-success synthesis must not invoke an agent in cooldown")
	got, err := tc.DB.GetJobByID(synth.ID)
	require.NoError(t, err)
	assert.NotEqual(t, storage.JobStatusDone, got.Status,
		"cooldown must divert before completing the synthesis")
}

func TestSynthesisCIReviewCooldownFailsOverToBackup(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-ci-cd-member"
	registerPassingAgent(t, memberAgent)

	var called bool
	const synthAgent = "synth-ci-cd"
	registerNeverCalledAgent(t, synthAgent, &called)

	tc.Pool.cooldownAgent(synthAgent, time.Now().Add(time.Hour))

	runUUID, members, _ := enqueuePanelRun(t, tc, "ci-cd-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	_, err := tc.DB.ExecContext(t.Context(),
		`UPDATE review_jobs
		 SET source = ?, ci_base_branch = ?, backup_agent = ?
		 WHERE panel_run_uuid = ? AND panel_role = 'synthesis'`,
		storage.JobSourceCI, "main", "test", runUUID,
	)
	require.NoError(t, err)
	completeMember(t, tc, members[0].ID, memberAgent, "Finding A")
	completeMember(t, tc, members[1].ID, memberAgent, "Finding B")

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	assert.False(t, called, "CI synthesis must not invoke an agent in cooldown")
	got := tc.assertJobStatus(t, synth.ID, storage.JobStatusQueued)
	assert.Equal(t, "test", got.Agent)
	assert.Empty(t, got.Error)
}

// TestSynthesisRunsAgainstWorktree verifies the synthesis agent runs against the
// reviewed checkout: synthesis uses the source worktree by default and a
// daemon-owned checkout when isolation is enabled.
func TestSynthesisRunsAgainstWorktree(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	for _, isolated := range []bool{false, true} {
		t.Run(fmt.Sprintf("isolated=%t", isolated), func(t *testing.T) {
			assert := assert.New(t)
			tc := newWorkerTestContext(t, 1)

			worktreePath := filepath.Join(t.TempDir(), "wt")
			out, err := exec.CommandContext(t.Context(),
				"git", "-C", tc.TmpDir, "worktree", "add", "--detach", worktreePath, "HEAD",
			).CombinedOutput()
			require.NoError(t, err, "git worktree add failed: %s", out)

			require.NoError(t, os.WriteFile(filepath.Join(worktreePath, ".roborev.toml"), []byte(fmt.Sprintf("isolate_reviews = %t\nmax_prompt_size = 4096\nsnapshot_dir = \".review-inputs\"\n", isolated)), 0o600))

			const memberAgent = "panel-wt-member"
			registerPassingAgent(t, memberAgent)

			var capturedPath string
			const synthAgent = "synth-wt"
			agent.RegisterForTest(t, &agent.FakeAgent{
				NameStr: synthAgent,
				ReviewFn: func(_ context.Context, repoPath, _, prompt string, _ io.Writer) (string, error) {
					capturedPath = repoPath
					if isolated {
						require.NotEqual(t, worktreePath, repoPath)
						tc.GitRepo.Run("worktree", "remove", "--force", worktreePath)
					}
					assert.Contains(prompt, "Read the complete task prompt")
					files, err := filepath.Glob(filepath.Join(repoPath, ".review-inputs", "*", "prompt.md"))
					require.NoError(t, err)
					require.Len(t, files, 1)
					for _, file := range files {
						content, err := os.ReadFile(file)
						require.NoError(t, err)
						assert.Contains(string(content), strings.TrimSpace(strings.Repeat("finding ", 1000)))
					}
					return `{"schema_version":4,"summary":"Done.","verdict":"pass","findings":[]}`, nil
				},
			})

			runUUID, members, _ := enqueuePanelRun(t, tc, "wt-panel", []memberSpec{
				{name: "m0", agent: memberAgent},
				{name: "m1", agent: memberAgent},
			})
			setSynthesisAgent(t, tc, runUUID, synthAgent)
			_, err = tc.DB.ExecContext(t.Context(),
				"UPDATE review_jobs SET worktree_path = ? WHERE panel_run_uuid = ? AND panel_role = 'synthesis'",
				worktreePath, runUUID,
			)
			require.NoError(t, err)

			completeMember(t, tc, members[0].ID, memberAgent, "Finding A "+strings.TrimSpace(strings.Repeat("finding ", 1000)))
			completeMember(t, tc, members[1].ID, memberAgent, "Finding B "+strings.TrimSpace(strings.Repeat("finding ", 1000)))

			synth := releaseAndClaimSynthesis(t, tc, runUUID)
			require.Equal(t, worktreePath, synth.WorktreePath, "precondition: synthesis carries the worktree")
			tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

			tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
			if isolated {
				require.NotEmpty(t, capturedPath)
				assert.NotEqual(worktreePath, capturedPath)
				assert.NoDirExists(capturedPath)
			} else {
				assert.Equal(worktreePath, capturedPath)
			}
		})
	}
}

// TestInstructedSynthesisReadsReviewedCommit verifies synthesis with
// instructions reads files at the reviewed commit even when isolate_reviews is
// off and the working tree has since changed, so verifying a finding cannot
// pass on code the review never saw.
func TestInstructedSynthesisReadsReviewedCommit(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	tc := newWorkerTestContext(t, 1)

	alpha := filepath.Join(tc.TmpDir, "alpha.go")
	require.NoError(t, os.WriteFile(alpha, []byte("reviewed\n"), 0o600))
	tc.GitRepo.Run("add", "alpha.go")
	tc.GitRepo.Run("commit", "-m", "add alpha")

	const memberAgent = "panel-commit-member"
	registerPassingAgent(t, memberAgent)
	var seen string
	const synthAgent = "synth-commit"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: synthAgent,
		ReviewFn: func(_ context.Context, repoPath, _, _ string, _ io.Writer) (string, error) {
			content, err := os.ReadFile(filepath.Join(repoPath, "alpha.go"))
			require.NoError(t, err)
			seen = string(content)
			return `{"schema_version":4,"summary":"Done.","verdict":"pass","findings":[]}`, nil
		},
	})

	runUUID, members, _ := enqueuePanelRun(t, tc, "commit-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	setSynthesisInstructions(t, tc, runUUID, "Verify each finding against the code.")
	completeMember(t, tc, members[0].ID, memberAgent, "High: bug in alpha.go:1")
	completeMember(t, tc, members[1].ID, memberAgent, "High: other bug in alpha.go:1")
	require.NoError(t, os.WriteFile(alpha, []byte("edited after review\n"), 0o600))

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	assert.Equal(t, "reviewed\n", seen)
}

func TestSynthesisStoresFindingWithoutLocation(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-null-location-member"
	registerPassingAgent(t, memberAgent)

	const synthAgent = "synth-null-location"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: synthAgent,
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			return `{"schema_version":4,"summary":"One finding without a location.","verdict":"pass","findings":[{"severity":"medium","kind":"improvement","confidence":0.7,"problem":"Missing test","fix":"Add one","file":null,"start_line":null,"end_line":null,"sources":[1]}]}`, nil
		},
	})

	runUUID, members, _ := enqueuePanelRun(t, tc, "null-location-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	completeMember(t, tc, members[0].ID, memberAgent, "Finding A")
	completeMember(t, tc, members[1].ID, memberAgent, "Finding B")

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	review, err := tc.DB.GetReviewByJobID(synth.ID)
	require.NoError(t, err)
	assert.Contains(review.Output, "Missing test")
	assert.NotContains(review.Output, "**Location:**")
	require.NotNil(t, review.VerdictBool)
	assert.Equal(0, *review.VerdictBool)
}

func TestSynthesisNoVerdictOutputFailsWithoutRetry(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)

	const memberAgent = "panel-noverdict-member"
	registerPassingAgent(t, memberAgent)

	const synthAgent = "synth-noverdict"
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: synthAgent,
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			return "I am unable to read the diff file because it is ignored by configured ignore patterns.", nil
		},
	})

	runUUID, members, _ := enqueuePanelRun(t, tc, "noverdict-panel", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	completeMember(t, tc, members[0].ID, memberAgent, "Finding A")
	completeMember(t, tc, members[1].ID, memberAgent, "Finding B")

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	updated := tc.assertJobStatus(t, synth.ID, storage.JobStatusFailed)
	assert.True(strings.HasPrefix(updated.Error, reviewpkg.NoVerdictErrorPrefix), updated.Error)
	assert.Contains(updated.Error, "unable to read the diff file")
	assert.Equal(0, updated.RetryCount, "no-verdict synthesis output must not burn same-agent retries")
}

func TestSynthesisImportedUnableReview(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	runID, members, _ := enqueuePanelRun(t, tc, "imported-unable", []memberSpec{{name: "member", agent: "test"}})
	member := members[0]
	_, err := tc.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status='done' WHERE id=?`, member.ID)
	require.NoError(t, err)
	_, archiveErr := tc.DB.ExecContext(t.Context(), `INSERT INTO legacy_reviews (job_id, agent, output, created_at, closed, uuid, migration_error) VALUES (?, 'test', ?, datetime('now'), 0, ?, 'AI conversion required')`, member.ID, "Legacy failed attempt", uuid.New())
	require.NoError(t, archiveErr)
	records, err := tc.DB.UnresolvedLegacyReviews()
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.NoError(t, tc.DB.ResolveLegacyReview(records[0].ID, jsontext.Value(`{"schema_version":2,"summary":"The provider was unavailable.","verdict":"unable_to_review","findings":[]}`)))
	rows, err := tc.DB.GetPanelMemberReviews(runID)
	require.NoError(t, err)
	results := toReviewResults(rows)
	require.Len(t, results, 1)
	results[0] = results[0].ApplyMinSeverity("medium")
	assert.Equal(t, storage.VerdictUnknown, results[0].Verdict)
	assert.Empty(t, filterSucceeded(results))
	synth := releaseAndClaimSynthesis(t, tc, runID)
	tc.Pool.processJob(testWorkerID, synth)
	tc.assertJobStatus(t, synth.ID, storage.JobStatusFailed)
	_, err = tc.DB.GetReviewByJobID(synth.ID)
	require.Error(t, err, "an imported unavailable result must not become a completed review")
}

func TestSynthesisNeutralFramingUsesVotingMembers(t *testing.T) {
	for _, tt := range []struct {
		name        string
		observer    bool
		wantNeutral bool
	}{
		{name: "failed custom voter", wantNeutral: true},
		{name: "custom observer only", observer: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			memberAgent := "neutral-framing-member"
			registerPassingAgent(t, memberAgent)
			synthAgent := &synthesisEntrypointTestAgent{name: "neutral-framing-synth"}
			agent.RegisterForTest(t, synthAgent)
			run, members, _ := enqueuePanelRun(t, tc, "draft-panel", []memberSpec{
				{name: "citations", agent: memberAgent, nonVoting: tt.observer},
				{name: "security", agent: memberAgent},
				{name: "design", agent: memberAgent},
			})
			setSynthesisAgent(t, tc, run, synthAgent.Name())
			for i, rubric := range []string{"citations", "security", "design"} {
				_, err := tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET review_type = ? WHERE id = ?", rubric, members[i].ID)
				require.NoError(t, err)
			}
			if tt.observer {
				completeMember(t, tc, members[0].ID, memberAgent, "Observer finding.")
			} else {
				failMember(t, tc, members[0].ID)
			}
			completeMember(t, tc, members[1].ID, memberAgent, "Security finding.")
			completeMember(t, tc, members[2].ID, memberAgent, "Design finding.")

			synth := releaseAndClaimSynthesis(t, tc, run)
			tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)
			tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
			require.True(t, synthAgent.reviewCalled)

			assert := assert.New(t)
			prompt := synthAgent.synthPrompt
			if tt.wantNeutral {
				assert.Contains(prompt, "combined review of the reviewed material")
				assert.Contains(prompt, "Rubric: security")
				assert.Contains(prompt, "Rubric: design")
				assert.NotContains(prompt, "code review outputs")
			} else {
				assert.Contains(prompt, "multiple code review outputs")
				assert.NotContains(prompt, "Rubric:")
				assert.NotContains(prompt, "Observer finding.")
			}
		})
	}
}

// TestCombinedResultsReportCallerWorktree verifies that combined results name
// the caller's linked checkout, as member results do, so hooks resolve that
// checkout's configuration instead of the main checkout's.
func TestCombinedResultsReportCallerWorktree(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	for _, tt := range []struct {
		name, event  string
		failMembers  bool
		removeCaller bool
	}{
		{name: "completed", event: "review.completed"},
		{name: "failed", event: "review.failed", failMembers: true},
		{name: "caller gone", event: "review.completed", removeCaller: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			worktreePath := filepath.Join(t.TempDir(), "wt")
			tc.GitRepo.Run("worktree", "add", "--detach", worktreePath, "HEAD")

			const memberAgent = "panel-caller-member"
			registerPassingAgent(t, memberAgent)
			const synthAgent = "synth-caller"
			agent.RegisterForTest(t, &agent.FakeAgent{
				NameStr: synthAgent,
				ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
					return `{"schema_version":4,"summary":"Done.","verdict":"pass","findings":[]}`, nil
				},
			})
			runUUID, members, _ := enqueuePanelRun(t, tc, "caller-panel", []memberSpec{
				{name: "m0", agent: memberAgent},
				{name: "m1", agent: memberAgent},
			})
			setSynthesisAgent(t, tc, runUUID, synthAgent)
			_, err := tc.DB.ExecContext(t.Context(),
				"UPDATE review_jobs SET worktree_path = ? WHERE panel_run_uuid = ? AND panel_role = 'synthesis'",
				worktreePath, runUUID)
			require.NoError(t, err)
			for i, m := range members {
				if tt.failMembers {
					failMember(t, tc, m.ID)
				} else {
					completeMember(t, tc, m.ID, memberAgent, fmt.Sprintf("Finding %d", i))
				}
			}
			if tt.removeCaller {
				tc.GitRepo.Run("worktree", "remove", "--force", worktreePath)
			}

			subID, events := tc.Broadcaster.Subscribe("")
			defer tc.Broadcaster.Unsubscribe(subID)
			synth := releaseAndClaimSynthesis(t, tc, runUUID)
			tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

			var got *Event
			for got == nil {
				select {
				case event := <-events:
					if event.JobID == synth.ID && event.Type == tt.event {
						got = &event
					}
				case <-time.After(time.Minute):
					require.FailNow(t, "no combined result event")
				}
			}
			if tt.removeCaller {
				assert.Empty(t, got.WorktreePath, "a vanished checkout falls back to the main repository")
			} else {
				assert.Equal(t, worktreePath, got.WorktreePath)
			}
		})
	}
}

// When every member found nothing to review, there is nothing to synthesize.
// The run is skipped with the members' reason rather than failed.
func TestSynthesisAllMembersSkippedSkipsRun(t *testing.T) {
	t.Parallel()
	tc := newWorkerTestContext(t, 1)

	var synthCalled bool
	const synthAgent = "synth-all-skipped"
	registerNeverCalledAgent(t, synthAgent, &synthCalled)

	runUUID, members, _ := enqueuePanelRun(t, tc, "all-skipped-panel", []memberSpec{
		{name: "m0", agent: "test"},
		{name: "m1", agent: "test"},
	})
	setSynthesisAgent(t, tc, runUUID, synthAgent)
	const reason = "nothing to review in abc1234: the diff is empty"
	for _, m := range members {
		_, err := tc.DB.ExecContext(t.Context(),
			`UPDATE review_jobs SET status = 'skipped', skip_reason = ? WHERE id = ?`, reason, m.ID)
		require.NoError(t, err)
	}

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processJob(testWorkerID, synth)

	stored := tc.assertJobStatus(t, synth.ID, storage.JobStatusSkipped)
	assert.Equal(t, reason, stored.SkipReason)
	assert.False(t, synthCalled, "no agent should run when every member was skipped")
}

func TestSynthesisTimeoutFailsOver(t *testing.T) {
	const backup = "synthesis-timeout-backup"
	// An unavailable primary resolves to the backup, which then must not run again.
	for _, tt := range []struct{ primary, wantBackup string }{{"synthesis-timeout", backup}, {"synthesis-timeout-unavailable", ""}} {
		t.Run(tt.primary, func(t *testing.T) {
			tc := newWorkerTestContext(t, 1)
			require.NoError(t, os.WriteFile(filepath.Join(tc.TmpDir, ".roborev.toml"), []byte("job_timeout_minutes = 2\n"), 0o600))
			calls := 0
			registerTimeoutAgents(t, &calls, "synthesis-timeout", backup)
			agent.RegisterForTest(t, &unavailableSynthesisCommandAgent{name: "synthesis-timeout-unavailable", command: "roborev-test-missing-timeout-primary"})
			runUUID, members, synth := enqueuePanelRun(t, tc, "timeout-panel", []memberSpec{{name: "m0", agent: "test"}, {name: "m1", agent: "test"}})
			setSynthesisAgent(t, tc, runUUID, tt.primary)
			_, err := tc.DB.ExecContext(t.Context(), `UPDATE review_jobs SET backup_agent = ? WHERE id = ?`, backup, synth.ID)
			require.NoError(t, err)
			for _, member := range members {
				completeMember(t, tc, member.ID, "test", "## Review Findings\n\n- Severity: Medium\n- Location: a.go:1\n- Problem: A\n- Fix: Fix A")
			}
			assertTimeoutFailsOver(t, tc, releaseAndClaimSynthesis(t, tc, runUUID), tt.wantBackup, &calls)
		})
	}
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
			registerPassingAgent(t, memberAgent)
			synthAgent := memberAgent + "-synth"
			agentRan := false
			agent.RegisterForTest(t, &agent.FakeAgent{
				NameStr: synthAgent,
				ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
					agentRan = true
					return passing, nil
				},
			})

			specs := make([]memberSpec, tt.members)
			for j := range specs {
				specs[j] = memberSpec{name: fmt.Sprintf("m%d", j), agent: memberAgent}
			}
			specs[len(specs)-1].allowFailure = tt.allowFailure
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
			tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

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

func TestSynthesisSignInFailureMarksAgentAndSuccessClearsIt(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	const synthAgent = "synth-signed-out"
	t.Cleanup(func() { agent.ClearSignInNeeded(synthAgent) })
	signedIn := false
	agent.RegisterForTest(t, &agent.FakeAgent{
		NameStr: synthAgent,
		ReviewFn: func(context.Context, string, string, string, io.Writer) (string, error) {
			if !signedIn {
				return "", errors.New("stderr: Error: Not logged in")
			}
			return `{"schema_version":4,"summary":"No issues found.","verdict":"pass","findings":[]}`, nil
		},
	})
	_, _, synth := enqueuePanelRun(t, tc, "signed-out-panel", []memberSpec{{name: "m0", agent: "test"}})
	sha := testutil.GetHeadSHA(t, tc.TmpDir)
	_, err := tc.DB.ExecContext(t.Context(),
		`UPDATE review_jobs SET status='running', worker_id=?, agent=?, backup_agent='', source='', git_ref=? WHERE id=?`,
		testWorkerID, synthAgent, sha, synth.ID)
	require.NoError(t, err)
	job, err := tc.DB.GetJobByID(synth.ID)
	require.NoError(t, err)

	_, _, _, runErr := tc.Pool.runSynthesisAgent(t.Context(), testWorkerID, job, nil, "prompt")
	require.Error(t, runErr)
	assert.True(t, agent.SignInNeeded(synthAgent))
	failed, err := tc.DB.GetJobByID(synth.ID)
	require.NoError(t, err)
	assert.Equal(t, storage.JobStatusFailed, failed.Status)
	assert.Contains(t, failed.Error, "isn't signed in")

	signedIn = true
	_, err = tc.DB.ExecContext(t.Context(), `UPDATE review_jobs SET status='running', worker_id=?, error='' WHERE id=?`, testWorkerID, synth.ID)
	require.NoError(t, err)
	job, err = tc.DB.GetJobByID(synth.ID)
	require.NoError(t, err)
	_, _, _, runErr = tc.Pool.runSynthesisAgent(t.Context(), testWorkerID, job, nil, "prompt")
	require.NoError(t, runErr)
	assert.False(t, agent.SignInNeeded(synthAgent))
}

// A clean panel whose member was split names the reviews it used, so member
// statistics can credit the parts instead of reading the split as a skip.
func TestSynthesisWithoutAgentKeepsPanelTotalComplete(t *testing.T) {
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)
	const memberAgent = "clean-priced-member"
	registerPassingAgent(t, memberAgent)
	runUUID, members, _ := enqueuePanelRun(t, tc, "clean-priced", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
	})
	for _, member := range members {
		completeMember(t, tc, member.ID, memberAgent, "No issues found.")
		_, err := tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET agent_invoked=1,token_usage=? WHERE id=?",
			`{"has_cost":true,"cost_usd":0.001}`, member.ID)
		require.NoError(t, err)
	}
	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)
	require.False(t, jobAgentInvoked(t, tc, synth.ID), "an all-clean panel combines without an agent")

	total := func() string {
		review, err := tc.DB.GetReviewByJobID(synth.ID)
		require.NoError(t, err)
		results, err := tc.DB.GetPanelMemberReviews(runUUID)
		require.NoError(t, err)
		return formatPanelTotal(review.Job, results, true)
	}
	assert.Contains(total(), "<$0.01")
	assert.NotContains(total(), "partial")

	// An invoked combining step that recorded no usage has an unknown cost.
	_, err := tc.DB.ExecContext(t.Context(), "UPDATE review_jobs SET agent_invoked=1 WHERE id=?", synth.ID)
	require.NoError(t, err)
	assert.Contains(total(), "cost partial >$0.00")
}

func TestSynthesisCleanSplitPanelNamesSources(t *testing.T) {
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)
	const memberAgent = "split-clean-member"
	registerPassingAgent(t, memberAgent)
	runUUID, members, _ := enqueuePanelRun(t, tc, "split-clean", []memberSpec{
		{name: "m0", agent: memberAgent},
		{name: "m1", agent: memberAgent},
		{name: "m2", agent: memberAgent},
	})
	markMemberRunning(t, tc, members[0].ID)
	_, err := tc.DB.SkipJob(t.Context(), members[0].ID, testWorkerID, splitReviewReason)
	require.NoError(t, err)
	completeMember(t, tc, members[1].ID, memberAgent, "No issues found.")
	completeMember(t, tc, members[2].ID, memberAgent, "No issues found.")

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)

	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)
	review, err := tc.DB.GetReviewByJobID(synth.ID)
	require.NoError(t, err)
	assert.Equal("pass", review.StructuredOutput["verdict"])
	assert.Equal([]any{memberAgent, memberAgent}, review.StructuredOutput["source_labels"])
}
