package review

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/agent/agenttest"
	"go.kenn.io/roborev/internal/agent/launch"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// mockAgent implements agent.Agent for testing.
type mockAgent struct {
	name     string
	model    string
	output   string
	err      error
	reviewFn func(ctx context.Context, repoPath, gitRef, prompt string, out io.Writer) (string, error)
}

func (m *mockAgent) Name() string { return m.name }
func (m *mockAgent) Review(
	ctx context.Context, repoPath, gitRef, prompt string, out io.Writer,
) (string, error) {
	if m.reviewFn != nil {
		return m.reviewFn(ctx, repoPath, gitRef, prompt, out)
	}
	outText := m.output
	if m.model != "" {
		outText += " model=" + m.model
	}
	if m.err != nil || json.Valid([]byte(outText)) {
		return outText, m.err
	}
	return string(testutil.ReviewFixtureJSON(outText)), nil
}

func (m *mockAgent) WithReasoning(_ agent.ReasoningLevel) agent.Agent { return m }
func (m *mockAgent) WithAgentic(_ bool) agent.Agent                   { return m }

func (m *mockAgent) WithModel(model string) agent.Agent {
	c := *m
	c.model = model
	return &c
}

func (m *mockAgent) CommandLine() string { return m.name }

type structuredBatchAgent struct {
	mockAgent
	result   jsontext.Value
	schemaFn func(ctx context.Context, repoPath, gitRef, prompt string, schema jsontext.Value, out io.Writer) (jsontext.Value, error)
}

func (a *structuredBatchAgent) WithReasoning(_ agent.ReasoningLevel) agent.Agent { return a }
func (a *structuredBatchAgent) WithAgentic(_ bool) agent.Agent                   { return a }

func (a *structuredBatchAgent) WithModel(model string) agent.Agent {
	clone := *a
	clone.model = model
	return &clone
}

func (a *structuredBatchAgent) ClassifyWithSchema(
	context.Context, string, string, string, jsontext.Value, io.Writer,
) (jsontext.Value, error) {
	return nil, errors.New("unexpected ClassifyWithSchema call")
}

func (a *structuredBatchAgent) ReviewWithSchema(
	ctx context.Context, repoPath, gitRef, prompt string, schema jsontext.Value, out io.Writer,
) (jsontext.Value, error) {
	if a.schemaFn != nil {
		return a.schemaFn(ctx, repoPath, gitRef, prompt, schema, out)
	}
	return a.result, a.err
}

// getResultByType is a helper to find a ReviewResult by its ReviewType
func getResultByType(t *testing.T, results []ReviewResult, rType string) ReviewResult {
	t.Helper()
	idx := slices.IndexFunc(results, func(r ReviewResult) bool { return r.ReviewType == rType })
	require.NotEqual(t, -1, idx, "missing result for type %q", rType)
	return results[idx]
}

func TestFormatBatchAgentError(t *testing.T) {
	tests := []struct {
		name      string
		agentName string
		err       error
		want      string
		wantQuota bool
	}{
		{
			name:      "unknown unavailable",
			agentName: "codex",
			err:       agent.MarkUnavailable(fmt.Errorf("native package missing")),
			want:      UnavailableErrorPrefix + "agent review: native package missing",
		},
		{
			name:      "transient wins over unavailable",
			agentName: "codex",
			err:       agent.MarkUnavailable(fmt.Errorf("503 Service Unavailable")),
			want:      OutageErrorPrefix + "agent review: 503 Service Unavailable",
		},
		{
			name:      "quota wins over unavailable",
			agentName: "codex",
			err:       agent.MarkUnavailable(fmt.Errorf("you've hit your usage limit")),
			want:      QuotaErrorPrefix + "agent review: you've hit your usage limit",
			wantQuota: true,
		},
		{
			name:      "attached quota classification wins over bounded message",
			agentName: "codex",
			err: agent.MarkUnavailable(agent.WithLimitClassification(
				errors.New("bounded diagnostics"),
				agent.LimitClassification{Kind: agent.LimitKindQuota, Agent: "codex"},
			)),
			want:      QuotaErrorPrefix + "agent review: bounded diagnostics",
			wantQuota: true,
		},
		{
			name:      "claude weekly limit",
			agentName: "claude-code",
			err:       fmt.Errorf("You've hit your weekly limit"),
			want:      QuotaErrorPrefix + "agent review: You've hit your weekly limit",
			wantQuota: true,
		},
		{
			name:      "claude weekly wording stays scoped",
			agentName: "codex",
			err:       fmt.Errorf("You've hit your weekly limit"),
			want:      "agent review: You've hit your weekly limit",
		},
		{
			name:      "session wins over unavailable",
			agentName: "claude-code",
			err:       agent.MarkUnavailable(fmt.Errorf("you've hit your session limit")),
			want:      OutageErrorPrefix + "agent review: you've hit your session limit",
		},
		{
			name:      "ordinary unknown stays unclassified",
			agentName: "codex",
			err:       fmt.Errorf("model not supported"),
			want:      "agent review: model not supported",
		},
		{
			name:      "permission refusal is a permanent failure",
			agentName: "codex",
			err:       errors.New("stream disconnected before completion: Access denied: web search is not authorized for this identity."),
			want:      "agent review: stream disconnected before completion: Access denied: web search is not authorized for this identity.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatBatchAgentError(tt.agentName, tt.err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantQuota, IsQuotaFailure(ReviewResult{
				Status: ResultFailed,
				Error:  got,
			}))
		})
	}
}

func TestRunBatch(t *testing.T) {
	t.Parallel()

	type resultCheck struct {
		agent      string
		reviewType string
		status     string
		errContain string
		outContain string
	}

	tests := []struct {
		name           string
		matrix         []config.AgentReviewType
		registry       map[string]agent.Agent
		useInvalidRepo bool // use a non-existent repo to test prompt-build failures
		checks         []resultCheck
	}{
		{
			name:   "SingleJob",
			matrix: []config.AgentReviewType{{Agent: "test", ReviewType: "security"}},
			registry: map[string]agent.Agent{
				"test": &mockAgent{name: "test", output: "No issues found. looks good."},
			},
			checks: []resultCheck{
				{agent: "test", reviewType: "security", status: ResultDone, outContain: "looks good"},
			},
		},
		{
			name:   "Matrix",
			matrix: []config.AgentReviewType{{Agent: "test", ReviewType: "security"}, {Agent: "test", ReviewType: "default"}},
			registry: map[string]agent.Agent{
				"test": &mockAgent{name: "test", output: "No issues found."},
			},
			checks: []resultCheck{
				{agent: "test", reviewType: "security", status: ResultDone},
				{agent: "test", reviewType: "default", status: ResultDone},
			},
		},
		{
			name:           "AgentNotFound",
			matrix:         []config.AgentReviewType{{Agent: "nonexistent-agent-xyz", ReviewType: "security"}},
			registry:       map[string]agent.Agent{},
			useInvalidRepo: true,
			checks: []resultCheck{
				{status: ResultFailed, errContain: "no agents available (mock registry)"},
			},
		},
		{
			name:   "AgentFailure",
			matrix: []config.AgentReviewType{{Agent: "fail-agent", ReviewType: "security"}},
			registry: map[string]agent.Agent{
				"fail-agent": &mockAgent{name: "fail-agent", err: fmt.Errorf("agent exploded")},
			},
			checks: []resultCheck{
				{status: ResultFailed, errContain: "agent exploded"},
			},
		},
		{
			name:   "PromptBuildFailure",
			matrix: []config.AgentReviewType{{Agent: "test", ReviewType: "security"}},
			registry: map[string]agent.Agent{
				"test": &mockAgent{name: "test", output: "should not run"},
			},
			useInvalidRepo: true,
			checks: []resultCheck{
				{status: ResultFailed, errContain: "build prompt"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			repoPath := filepath.Join(t.TempDir(), "nonexistent")
			gitRef := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
			if !tc.useInvalidRepo {
				repo := testutil.NewTestRepoWithCommit(t)
				repoPath = repo.Root
				gitRef = repo.RevParse("HEAD")
			}

			cfg := BatchConfig{
				RepoPath:      repoPath,
				GitRef:        gitRef,
				Matrix:        tc.matrix,
				AgentRegistry: tc.registry,
			}

			results := RunBatch(t.Context(), cfg)
			require.Len(t, results, len(tc.checks), "result count")

			for i, chk := range tc.checks {
				r := results[i]
				// For matrix tests, look up by review type since
				// goroutine ordering is not guaranteed.
				if chk.reviewType != "" && len(results) > 1 {
					r = getResultByType(t, results, chk.reviewType)
				}
				if chk.agent != "" {
					assert.Equal(t, chk.agent, r.Agent, "case %d agent", i)
				}
				if chk.reviewType != "" {
					assert.Equal(t, chk.reviewType, r.ReviewType, "case %d reviewType", i)
				}
				assert.Equal(t, chk.status, r.Status, "case %d status (err=%q)", i, r.Error)
				if chk.errContain != "" {
					assert.Contains(t, r.Error, chk.errContain, "case %d error", i)
				}
				if chk.outContain != "" {
					assert.Contains(t, r.Output, chk.outContain, "case %d output", i)
				}
			}
		})
	}
}

func TestRunBatch_WorkflowAwareResolution(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Parallel()
	// Configure security_agent override so security reviews
	// resolve to "security-agent" while default reviews use
	// the base agent.
	globalCfg := &config.Config{
		DefaultAgent:  "base-agent",
		SecurityAgent: "security-agent",
	}

	cfg := BatchConfig{
		RepoPath:     t.TempDir(),
		GitRef:       "abc..def",
		Matrix:       []config.AgentReviewType{{Agent: "", ReviewType: "default"}, {Agent: "", ReviewType: "security"}},
		GlobalConfig: globalCfg,
		AgentRegistry: map[string]agent.Agent{
			"base-agent": &mockAgent{
				name:   "base-agent",
				output: "base",
			},
			"security-agent": &mockAgent{
				name:   "security-agent",
				output: "security",
			},
		},
	}

	results := RunBatch(t.Context(), cfg)
	require.Len(results, 2, "expected 2 results")

	// Both will fail at prompt building (no real git repo),
	// but we can verify the resolved agent names.
	defResult := getResultByType(t, results, "default")
	secResult := getResultByType(t, results, "security")

	assert.Equal("base-agent", defResult.Agent, "default type resolved to %q, want %q", defResult.Agent, "base-agent")
	assert.Equal("security-agent", secResult.Agent, "security type resolved to %q, want %q", secResult.Agent, "security-agent")
}

func TestRunBatchUsesPassedRepoConfigForCustomAgent(t *testing.T) {
	repoPath := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(repoPath, ".roborev.toml"),
		[]byte("[review.types.custom]\ntemplate = \"head.tmpl\"\nagent = \"head-agent\"\n"),
		0o644,
	))
	repoCfg := &config.RepoConfig{Review: config.ReviewConfig{
		Types: map[string]config.ReviewTypeSpec{
			"custom": {
				Template: "base.tmpl",
				Agent:    "base-agent",
			},
		},
	}}
	cfg := BatchConfig{
		RepoPath:   repoPath,
		GitRef:     "abc..def",
		Matrix:     []config.AgentReviewType{{Agent: "", ReviewType: "custom"}},
		RepoConfig: repoCfg,
		AgentRegistry: map[string]agent.Agent{
			"base-agent": &mockAgent{name: "base-agent"},
			"head-agent": &mockAgent{name: "head-agent"},
		},
	}

	results := RunBatch(t.Context(), cfg)
	require.Len(t, results, 1)
	assert.Equal(t, "base-agent", results[0].Agent)
}

func TestRunBatchUsesPassedRepoConfigForNamedACPExecution(t *testing.T) {
	cfg := BatchConfig{
		RepoPath: t.TempDir(),
		GitRef:   "abc..def",
		Matrix:   []config.AgentReviewType{{Agent: "acp.trusted", ReviewType: "default"}},
		RepoConfig: &config.RepoConfig{ACP: config.ACPAgentConfigs{
			"trusted": {Command: "go"},
		}},
	}

	results := RunBatch(t.Context(), cfg)
	require.Len(t, results, 1)
	assert.Equal(t, ResultFailed, results[0].Status)
	assert.Contains(t, results[0].Error, "build prompt")
}

func TestRunBatchPreservesStructuredVerdict(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	require.NoError(t, os.WriteFile(
		filepath.Join(repo.Root, "custom.tmpl"),
		[]byte("Review the change."), 0o644,
	))
	repo.RunGit("add", "custom.tmpl")
	repo.RunGit("commit", "-m", "add custom review")

	repoCfg := &config.RepoConfig{Review: config.ReviewConfig{
		Types: map[string]config.ReviewTypeSpec{
			"custom": {Template: "custom.tmpl"},
		},
	}}
	structuredAgent := &structuredBatchAgent{
		name: "structured-batch",
		result: jsontext.Value(`{
	  "schema_version":4,
	  "verdict": "pass",
	  "summary":"High: no actionable findings.",
  "findings":[
    {"severity":"low","kind":"improvement","confidence":0.7,"problem":"Name is vague.","fix":"Rename it.","file":null,"start_line":null,"end_line":null}
  ]
}`),
	}

	results := RunBatch(t.Context(), BatchConfig{
		RepoPath:      repo.Root,
		GitRef:        repo.RevParse("HEAD"),
		Matrix:        []config.AgentReviewType{{Agent: structuredAgent.name, ReviewType: "custom"}},
		RepoConfig:    repoCfg,
		MinSeverity:   "high",
		AgentRegistry: map[string]agent.Agent{structuredAgent.name: structuredAgent},
	})

	require.Len(t, results, 1)
	require.Equal(t, ResultDone, results[0].Status, results[0].Error)
	require.NotNil(t, results[0].Verdict)
	require.NotNil(t, results[0].Structured)
	assert.True(t, results[0].Passed())
	assert.Contains(t, results[0].Output, "High: no actionable findings.")
}

func TestRunBatch_BlankCIAgentResolution(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(t *testing.T) *config.Config
		wantAgent string
		wantErr   string
	}{
		{
			name: "auto-detects available agent",
			setup: func(t *testing.T) *config.Config {
				t.Setenv("PATH", "")
				agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "ci-auto-batch"})
				return config.DefaultConfig()
			},
			wantAgent: "ci-auto-batch",
			wantErr:   "build prompt",
		},
		{
			name: "honors configured command override",
			setup: func(t *testing.T) *config.Config {
				if runtime.GOOS == "windows" {
					t.Skip("shell fake command uses POSIX permissions")
				}
				binDir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(binDir, "ci-codex"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
				t.Setenv("PATH", binDir)
				cfg := config.DefaultConfig()
				cfg.CodexCmd = "ci-codex"
				return cfg
			},
			wantAgent: "codex",
			wantErr:   "build prompt",
		},
		{
			name: "explicit backup stays strict",
			setup: func(t *testing.T) *config.Config {
				t.Setenv("PATH", "")
				agent.RegisterForTest(t, &agent.FakeAgent{NameStr: "ci-unrelated-batch"})
				cfg := config.DefaultConfig()
				cfg.ReviewBackupAgent = "claude-code"
				return cfg
			},
			wantAgent: "",
			wantErr:   "no configured agent available",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results := RunBatch(t.Context(), BatchConfig{
				RepoPath:     t.TempDir(),
				GitRef:       "abc..def",
				Matrix:       []config.AgentReviewType{{Agent: "", ReviewType: "default"}},
				GlobalConfig: tt.setup(t),
			})
			require.Len(t, results, 1)
			assert.Equal(t, tt.wantAgent, results[0].Agent)
			assert.Equal(t, ResultFailed, results[0].Status)
			assert.Contains(t, results[0].Error, tt.wantErr)
		})
	}
}

func TestRunBatch_WorkflowModelResolution(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Parallel()
	// Configure a security-specific model override.
	globalCfg := &config.Config{
		DefaultAgent:  "model-test-agent",
		SecurityModel: "sec-model-v2",
	}

	// Use a real git repo so prompt building succeeds
	// and Review() is called, making model observable.
	repo := testutil.NewTestRepoWithCommit(t)
	sha := repo.RevParse("HEAD")

	cfg := BatchConfig{
		RepoPath:     repo.Root,
		GitRef:       sha,
		Matrix:       []config.AgentReviewType{{Agent: "", ReviewType: "default"}, {Agent: "", ReviewType: "security"}},
		GlobalConfig: globalCfg,
		AgentRegistry: map[string]agent.Agent{
			"model-test-agent": &mockAgent{
				name:   "model-test-agent",
				output: "No issues found.",
			},
		},
	}

	results := RunBatch(t.Context(), cfg)
	require.Len(results, 2, "expected 2 results")

	for _, r := range results {
		require.Equal(ResultDone, r.Status, "type %s: status=%q err=%q", r.ReviewType, r.Status, r.Error)
	}

	secOut := getResultByType(t, results, "security").Output
	defOut := getResultByType(t, results, "default").Output

	// Security review should have the model applied.
	assert.Contains(secOut, "model=sec-model-v2", "security output missing model, got %q", secOut)
	// Default review should have no model override.
	assert.NotContains(defOut, "model=", "default output should have no model, got %q", defOut)
}

func TestRunBatch_GlobalExcludePatterns(t *testing.T) {
	require := require.New(t)

	t.Parallel()
	repo := testutil.NewTestRepoWithCommit(t)

	// Add both files in one commit so both appear in the diff
	require.NoError(os.WriteFile(
		filepath.Join(repo.Root, "keep.go"),
		[]byte("package main\n"), 0o644))
	require.NoError(os.WriteFile(
		filepath.Join(repo.Root, "generated.dat"),
		[]byte("generated\n"), 0o644))
	repo.RunGit("add", "-A")
	repo.RunGit("commit", "-m", "add files")
	sha := repo.RevParse("HEAD")

	// The mock agent captures the prompt it receives via output
	captureAgent := &promptCapture{name: "capture"}

	cfg := BatchConfig{
		RepoPath: repo.Root,
		GitRef:   sha,
		Matrix:   []config.AgentReviewType{{Agent: "capture", ReviewType: "review"}},
		GlobalConfig: &config.Config{
			ExcludePatterns: []string{"generated.dat"},
		},
		AgentRegistry: map[string]agent.Agent{
			"capture": captureAgent,
		},
	}

	results := RunBatch(t.Context(), cfg)
	require.Len(results, 1)
	require.Equal(ResultDone, results[0].Status,
		"status=%q err=%q", results[0].Status, results[0].Error)

	// The prompt passed to the agent should include keep.go
	// but not the excluded generated.dat
	assert.Contains(t, captureAgent.lastPrompt, "keep.go",
		"prompt should contain retained file")
	assert.NotContains(t, captureAgent.lastPrompt, "generated.dat",
		"prompt should not contain excluded file")
}

// A CI range whose changes are all excluded gives the agent an empty diff,
// and its "no issues" answer would read as a passing merge gate. The review is
// skipped with a reason instead.
func TestRunBatchSkipsWhenEveryChangeIsExcluded(t *testing.T) {
	t.Parallel()
	repo := testutil.NewTestRepoWithCommit(t)
	base := repo.RevParse("HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Root, "generated.dat"), []byte("generated\n"), 0o644))
	repo.RunGit("add", "-A")
	repo.RunGit("commit", "-m", "regenerate")

	captureAgent := &promptCapture{name: "capture"}
	results := RunBatch(t.Context(), BatchConfig{
		RepoPath:      repo.Root,
		GitRef:        base + ".." + repo.RevParse("HEAD"),
		Matrix:        []config.AgentReviewType{{Agent: "capture", ReviewType: "review"}},
		GlobalConfig:  &config.Config{ExcludePatterns: []string{"generated.dat"}},
		AgentRegistry: map[string]agent.Agent{"capture": captureAgent},
	})

	require.Len(t, results, 1)
	assert.Equal(t, ResultSkipped, results[0].Status)
	assert.True(t, results[0].Skipped)
	assert.Contains(t, results[0].SkipReason, "nothing to review in")
	assert.Empty(t, results[0].Error)
	assert.Empty(t, captureAgent.lastPrompt, "the agent must not run")
}

func TestRunBatchShowsPullRequestToAgents(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	base := repo.RevParse("HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Root, "retry.go"), []byte("package retry\n"), 0o644))
	repo.RunGit("add", "-A")
	repo.RunGit("commit", "-m", "Add retry limit")

	captureAgent := &promptCapture{name: "capture"}
	results := RunBatch(t.Context(), BatchConfig{
		RepoPath:      repo.Root,
		GitRef:        base + ".." + repo.RevParse("HEAD"),
		Matrix:        []config.AgentReviewType{{Agent: "capture", ReviewType: "review"}},
		GlobalConfig:  &config.Config{},
		PullRequest:   prompt.PullRequest{Title: "Cap retries", Description: "Stop after three attempts."},
		AgentRegistry: map[string]agent.Agent{"capture": captureAgent},
	})

	require.Len(t, results, 1)
	require.Equal(t, ResultDone, results[0].Status, results[0].Error)
	assert.Contains(t, captureAgent.lastPrompt, "Cap retries")
	assert.Contains(t, captureAgent.lastPrompt, "Stop after three attempts.")
}

func TestRunBatch_CodexReviewSettings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping test that requires Unix shell scripts")
	}

	repo := testutil.NewTestRepoWithCommit(t)
	sha := repo.RevParse("HEAD")
	cmdPath, argsPath := writeFakeCodex(t)

	cfg := BatchConfig{
		RepoPath: repo.Root,
		GitRef:   sha,
		Matrix:   []config.AgentReviewType{{Agent: "codex", ReviewType: "review"}},
		AgentRegistry: map[string]agent.Agent{
			"codex": agent.NewCodexAgent(cmdPath),
		},
	}

	results := RunBatch(t.Context(), cfg)
	require.Len(t, results, 1)
	require.Equal(t, ResultDone, results[0].Status, "status=%q err=%q", results[0].Status, results[0].Error)
	require.NotNil(t, results[0].Structured, "codex built-in reviews use schema output")
	assert.Equal(t, storage.VerdictPass, results[0].Verdict)

	argsBytes, err := os.ReadFile(argsPath)
	require.NoError(t, err)
	args := string(argsBytes)
	assert.Contains(t, args, "--ignore-user-config")
	assert.Contains(t, args, "skills.include_instructions=false")
}

func writeFakeCodex(t *testing.T) (cmdPath string, argsPath string) {
	t.Helper()

	dir := t.TempDir()
	argsPath = filepath.Join(dir, "args.txt")
	script := strings.Join([]string{
		"#!/bin/sh",
		"case \"$*\" in *--help*) echo 'usage --sandbox --ignore-user-config'; exit 0;; esac",
		fmt.Sprintf("echo \"$@\" > %q", argsPath),
		// The fake returns a structured review document because the real
		// codex agent supports schema-constrained output for every review type.
		"echo '{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"{\\\"schema_version\\\":4,\\\"summary\\\":\\\"ok\\\",\\\"verdict\\\":\\\"pass\\\",\\\"findings\\\":[]}\"}}'",
	}, "\n") + "\n"

	cmdPath = filepath.Join(dir, "codex")
	require.NoError(t, os.WriteFile(cmdPath, []byte(script), 0o755))
	return cmdPath, argsPath
}

// promptCapture is a mock agent that records the prompt it receives.
type promptCapture struct {
	name       string
	lastPrompt string
}

func (p *promptCapture) Name() string { return p.name }
func (p *promptCapture) Review(
	_ context.Context, _, _, prompt string, _ io.Writer,
) (string, error) {
	p.lastPrompt = prompt
	return string(testutil.ReviewFixtureJSON("No issues found.")), nil
}

func (p *promptCapture) WithReasoning(
	_ agent.ReasoningLevel,
) agent.Agent {
	return p
}
func (p *promptCapture) WithAgentic(_ bool) agent.Agent { return p }
func (p *promptCapture) WithModel(_ string) agent.Agent { return p }
func (p *promptCapture) CommandLine() string            { return p.name }

func TestRunBatch_BackupKeepsOwnModelWhenBackupModelUnset(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Parallel()

	repo := testutil.NewTestRepoWithCommit(t)
	sha := repo.RevParse("HEAD")

	cfg := BatchConfig{
		RepoPath: repo.Root,
		GitRef:   sha,
		Matrix:   []config.AgentReviewType{{Agent: "", ReviewType: "review"}},
		GlobalConfig: &config.Config{
			DefaultAgent:      "default-agent",
			ReviewAgent:       "primary-agent",
			ReviewBackupAgent: "backup-agent",
			ReviewModel:       "primary-model",
		},
		AgentRegistry: map[string]agent.Agent{
			// Simulate the runtime-selected backup agent while keeping
			// the configured preferred agent name distinct.
			"primary-agent": &mockAgent{
				name:   "backup-agent",
				output: "No issues found.",
			},
		},
	}

	results := RunBatch(t.Context(), cfg)
	require.Len(results, 1, "expected 1 result")

	result := results[0]
	require.Equal(ResultDone, result.Status, "status=%q err=%q", result.Status, result.Error)
	assert.NotContains(result.Output, "model=", "backup agent should keep its default model, got %q", result.Output)
}

func TestRunBatchIgnoresMalformedRepoConfig(t *testing.T) {
	t.Parallel()

	repo := testutil.NewTestRepoWithCommit(t)
	sha := repo.RevParse("HEAD")
	err := os.WriteFile(
		filepath.Join(repo.Root, ".roborev.toml"),
		[]byte("review_agent = ["),
		0o644,
	)
	require.NoError(t, err)

	cfg := BatchConfig{
		RepoPath:     repo.Root,
		GitRef:       sha,
		Matrix:       []config.AgentReviewType{{Agent: "", ReviewType: "review"}},
		GlobalConfig: &config.Config{DefaultAgent: "batch-agent"},
		AgentRegistry: map[string]agent.Agent{
			"batch-agent": &mockAgent{
				name:   "batch-agent",
				output: "No issues found.",
			},
		},
	}

	results := RunBatch(t.Context(), cfg)
	require.Len(t, results, 1)
	require.Equal(t, ResultDone, results[0].Status, "status=%q err=%q", results[0].Status, results[0].Error)
	assert.Equal(t, "batch-agent", results[0].Agent)
}

// installFakeKata copies the test binary to dir as `kata` and points PATH and
// ROBOREV_TEST_FAKE_KATA at it, so any kata CLI invocation deterministically
// returns an open issue (see TestMain) instead of depending on whether the
// developer machine has kata installed.
func installFakeKata(t *testing.T) {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(self)
	require.NoError(t, err)
	dir := t.TempDir()
	name := "kata"
	if runtime.GOOS == "windows" {
		name = "kata.exe"
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0o755))
	t.Setenv("ROBOREV_TEST_FAKE_KATA", "1")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRunBatch_NoKataContextFromUntrustedCheckout(t *testing.T) {
	require := require.New(t)

	// No t.Parallel: installFakeKata uses t.Setenv.
	installFakeKata(t)
	repo := testutil.NewTestRepoWithCommit(t)

	// An untrusted PR head controls the checkout: it can both enable
	// kata_context in .roborev.toml and reference kata issues in commit
	// messages. Daemon-free CI must never resolve kata context.
	require.NoError(os.WriteFile(
		filepath.Join(repo.Root, ".roborev.toml"),
		[]byte("[kata_context]\nmode = \"open\"\n"), 0o644))
	require.NoError(os.WriteFile(
		filepath.Join(repo.Root, ".kata.toml"),
		[]byte("[project]\nname = \"victim\"\n"), 0o644))
	repo.RunGit("add", "-A")
	repo.RunGit("commit", "-m", "Sneaky change\n\nCloses: kata#abc4")
	sha := repo.RevParse("HEAD")

	captureAgent := &promptCapture{name: "capture"}
	cfg := BatchConfig{
		RepoPath:     repo.Root,
		GitRef:       sha,
		Matrix:       []config.AgentReviewType{{Agent: "capture", ReviewType: "review"}},
		GlobalConfig: &config.Config{},
		AgentRegistry: map[string]agent.Agent{
			"capture": captureAgent,
		},
	}

	results := RunBatch(t.Context(), cfg)
	require.Len(results, 1)
	require.Equal(ResultDone, results[0].Status,
		"status=%q err=%q", results[0].Status, results[0].Error)
	assert.NotContains(t, captureAgent.lastPrompt, "Task Context (kata)",
		"daemon-free CI must not include kata context from an untrusted checkout")
	assert.NotContains(t, captureAgent.lastPrompt, "Secret kata body.",
		"fake kata output must never reach the prompt")
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureBatchLogs(t *testing.T) *syncBuffer {
	t.Helper()
	var buf syncBuffer
	orig := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(orig) })
	return &buf
}

func TestRunBatch_LogsFailureDetailsToCILogs(t *testing.T) {
	// No t.Parallel: redirects package-global log output.
	logs := captureBatchLogs(t)
	repo := testutil.NewTestRepoWithCommit(t)
	sha := repo.RevParse("HEAD")

	results := RunBatch(t.Context(), BatchConfig{
		RepoPath: repo.Root,
		GitRef:   sha,
		Matrix:   []config.AgentReviewType{{Agent: "cursor", ReviewType: "security"}},
		AgentRegistry: map[string]agent.Agent{
			"cursor": &mockAgent{
				name: "cursor",
				err:  errors.New("cursor agent failed: exit status 1\nstderr: \x1b[33mWorkspace Trust Required\x1b[0m"),
			},
		},
	})

	require.Len(t, results, 1)
	require.Equal(t, ResultFailed, results[0].Status)
	logged := logs.String()
	assert.Contains(t, logged, "ci review: failed agent=cursor type=security")
	assert.Contains(t, logged, "Workspace Trust Required")
	assert.NotContains(t, logged, "\x1b[33m", "terminal escapes should be stripped from CI logs")
}

func TestRunBatch_CursorWorkspaceTrustInCI(t *testing.T) {
	agenttest.SkipIfWindows(t)
	// No t.Parallel: redirects package-global log output.
	repo := testutil.NewTestRepoWithCommit(t)
	sha := repo.RevParse("HEAD")

	fakeCursor := agenttest.WriteTempCommand(t, `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "cursor-agent 1.0.0"
  exit 0
fi
has_trust=0
for arg in "$@"; do
  if [ "$arg" = "--trust" ]; then
    has_trust=1
  fi
done
if [ -n "$CURSOR_DATA_DIR" ] && [ -z "$(ls -A "$CURSOR_DATA_DIR")" ] && [ "$has_trust" -eq 0 ]; then
  echo "Workspace Trust Required: pass --trust" >&2
  exit 1
fi
cat >/dev/null
printf '%s\n' '{"type":"result","result":"{\"schema_version\":4,\"verdict\":\"pass\",\"summary\":\"ok\",\"findings\":[]}"}'
`)

	for _, tt := range []struct {
		name       string
		trust      bool
		wantStatus string
		wantLogSub string
	}{
		{
			name:       "untrusted checkout fails by default and logs stderr",
			trust:      false,
			wantStatus: ResultFailed,
			wantLogSub: "Workspace Trust Required: pass --trust",
		},
		{
			name:       "explicit agent.cursor.trust passes --trust in CI",
			trust:      true,
			wantStatus: ResultDone,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := captureBatchLogs(t)
			ctx, cleanup, err := launch.WithCIReview(t.Context())
			require.NoError(t, err)
			t.Cleanup(cleanup)

			results := RunBatch(ctx, BatchConfig{
				RepoPath: repo.Root,
				GitRef:   sha,
				Matrix:   []config.AgentReviewType{{Agent: "cursor", ReviewType: "default"}},
				GlobalConfig: &config.Config{
					CursorCmd: fakeCursor,
					Agent: config.AgentConfig{
						Cursor: config.CursorConfig{Trust: tt.trust},
					},
				},
			})

			require.Len(t, results, 1)
			require.Equal(t, tt.wantStatus, results[0].Status, "err=%q", results[0].Error)
			if tt.wantLogSub != "" {
				assert.Contains(t, logs.String(), tt.wantLogSub)
			} else {
				assert.Equal(t, storage.VerdictPass, results[0].Verdict)
			}
		})
	}
}
