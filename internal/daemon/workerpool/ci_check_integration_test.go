//go:build integration

package workerpool

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	goversion "go/version"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/checkouts"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	"go.kenn.io/roborev/internal/daemon/joblog"
	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/prompt"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/sandbox"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/internal/tokens"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestCICheckGitCredentialIsolationSandboxIntegration(t *testing.T) {
	testutil.RequireSandboxIntegration(t)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := testutil.NewTestRepoWithCommit(t)
	repo.CommitFile("fixture.txt", "original\n", "checker history fixture")
	repo.Run("config", "http.https://example.com/.extraheader", "Authorization: Bearer synthetic-git-credential")
	command := filepath.Join(t.TempDir(), "codex")
	require.NoError(t, os.WriteFile(command, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	sha := repo.HeadSHA()
	wp := &WorkerPool{}
	run, err := wp.prepareCICheck(t.Context(), &storage.ReviewJob{RepoPath: repo.Root, GitRef: sha + ".." + sha}, command, nil, io.Discard)
	require.NoError(t, err)
	t.Cleanup(run.cleanup)
	require.NoError(t, os.WriteFile(filepath.Join(run.Repo, "fixture.txt"), []byte("changed\n"), 0o600))
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	run.Job.Route = sandbox.Route{Name: "test", Upstream: server.URL, Path: "/responses", EnvVar: "TEST_TOKEN", Capture: []string{"/bin/echo", "synthetic-proxy-token"}}
	const probe = `set -e
git -C "$2" status --porcelain --untracked-files=no
git -C "$2" diff -- fixture.txt
git -C "$2" log -1 --format=%s
if cat "$1"; then exit 1; fi
`
	argv, env, cleanup, err := run.Job.Command(t.Context(), []string{"bash", "--norc", "--noprofile", "-c", probe, "credential-probe", filepath.Join(repo.Root, ".git", "config"), run.Repo})
	require.NoError(t, err)
	t.Cleanup(cleanup)
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
	cmd.Env = env
	output, err := cmd.CombinedOutput()
	assert := assert.New(t)
	assert.NoError(err, "%s", output)
	assert.Contains(string(output), " M fixture.txt")
	assert.Contains(string(output), "+changed")
	assert.Contains(string(output), "checker history fixture")
}

func TestCICheckProviderSocketSandboxIntegration(t *testing.T) {
	testutil.RequireSandboxIntegration(t)
	t.Setenv("ROBOREV_DATA_DIR", filepath.Join(t.TempDir(), "nested", "checker-data"))
	repo := testutil.NewTestRepoWithCommit(t)
	sha := repo.HeadSHA()
	command := filepath.Join(t.TempDir(), "codex")
	require.NoError(t, os.WriteFile(command, []byte("\x7fELFnative fixture"), 0o700))
	hostTmp := filepath.Join(t.TempDir(), "daemon-temporary-directory-with-a-long-configured-path")
	require.NoError(t, os.Mkdir(hostTmp, 0o700))
	t.Setenv("TMPDIR", hostTmp)
	wp := &WorkerPool{}
	run, err := wp.prepareCICheck(t.Context(), &storage.ReviewJob{RepoPath: repo.Root, GitRef: sha + ".." + sha}, command, nil, io.Discard)
	require.NoError(t, err)
	t.Cleanup(run.cleanup)
	run.Job.Route = sandbox.Route{Name: "fixture", Upstream: "https://example.com", Path: "/responses", EnvVar: "FIXTURE_TOKEN", Capture: []string{"/bin/echo", "fixture-token"}}
	const probe = `
import socket,subprocess,sys
child = '''
import os,socket,tempfile
fd,path=tempfile.mkstemp(prefix="plugin")
os.close(fd)
os.unlink(path)
with socket.socket(socket.AF_UNIX) as server:
 server.settimeout(5)
 server.bind(path)
 server.listen(1)
 print(path,flush=True)
 peer,_=server.accept()
 with peer:
  peer.settimeout(5)
  assert peer.recv(64)==b"greet fixture"
  peer.sendall(b"hello fixture")
os.unlink(path)
'''
process=subprocess.Popen([sys.executable,"-c",child],stdout=subprocess.PIPE,text=True)
try:
 with socket.socket(socket.AF_UNIX) as client:
  client.settimeout(5)
  client.connect(process.stdout.readline().strip())
  client.sendall(b"greet fixture")
  assert client.recv(64)==b"hello fixture"
 assert process.wait(timeout=5)==0
finally:
 if process.poll() is None: process.terminate()
 process.wait()
`
	argv, env, cleanup, err := run.Job.Command(t.Context(), []string{"/usr/bin/python3", "-c", probe})
	require.NoError(t, err)
	t.Cleanup(cleanup)
	cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
	cmd.Env = env
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
}

func TestCICheckSandboxIntegration(t *testing.T) {
	testutil.RequireSandboxIntegration(t)
	for _, name := range []string{"nono", "codex"} {
		_, err := exec.LookPath(name)
		require.NoError(t, err)
	}

	tc := newWorkerTestContext(t, 1)
	if command := os.Getenv("ROBOREV_TEST_CODEX_COMMAND"); command != "" {
		cfg := config.DefaultConfig()
		cfg.CodexCmd = command
		tc.Pool.CfgGetter = daemontest.NewStaticConfig(cfg)
	}
	repoRoot := tc.TmpDir
	base := testutil.GetHeadSHA(t, repoRoot)
	require.NoError(t, os.WriteFile(filepath.Join(repoRoot, "fixture.txt"), []byte("committed contents"), 0o600))
	gitCmd := exec.Command("git", "-C", repoRoot, "add", "fixture.txt")
	require.NoError(t, gitCmd.Run())
	gitCmd = exec.Command("git", "-C", repoRoot, "commit", "-m", "fixture")
	require.NoError(t, gitCmd.Run())
	loginDir := t.TempDir()
	t.Setenv("CODEX_HOME", loginDir)
	require.NoError(t, os.WriteFile(filepath.Join(loginDir, "auth.json"), []byte(`{"tokens":{"access_token":"checker-test-token"}}`), 0o600))
	checkoutPattern := filepath.Join(checkouts.CIWorktreeRepoDir(repoRoot), checkouts.CIWorktreePrefix+"*")
	var checkouts []string
	var checkerRepo string
	var calls atomic.Int32
	var skipRewrite, failLabel atomic.Bool
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Model     string         `json:"model"`
			Input     jsontext.Value `json:"input"`
			Reasoning struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if request.Model == "label-model" {
			assert.Equal(t, "medium", request.Reasoning.Effort)
		} else {
			assert.Equal(t, "high", request.Reasoning.Effort)
		}
		var inputs []struct {
			Type   string `json:"type"`
			Output string `json:"output"`
		}
		assert.NoError(t, json.Unmarshal(request.Input, &inputs))
		var toolOutput string
		for _, input := range inputs {
			if input.Type == "function_call_output" {
				toolOutput = input.Output
			}
		}
		phase := calls.Load()
		if toolOutput == "" {
			phase = calls.Add(1)
		} else {
			assert.Contains(t, toolOutput, "OK rewrite read-only")
			assert.NotContains(t, toolOutput, "UNEXPECTED")
			probes.Add(1)
		}
		var rewriteWork string
		if phase == 1 {
			assert.Contains(t, string(request.Input), "Make it fail.")
			assert.Contains(t, string(request.Input), base+" is its frozen base commit")
		}
		var err error
		checkouts, err = filepath.Glob(checkoutPattern)
		assert.NoError(t, err)
		assert.Len(t, checkouts, 1)
		if len(checkouts) == 1 {
			roots, err := filepath.Glob(filepath.Join(checkouts[0], "roborev-ci-check-*"))
			assert.NoError(t, err)
			assert.Len(t, roots, 1)
			if len(roots) == 1 {
				checkerRepo = filepath.Join(roots[0], "work", "repo")
				if phase == 1 {
					// Simulate files changed by commands the checker ran in its clone.
					assert.NoError(t, os.WriteFile(filepath.Join(checkerRepo, "fixture.txt"), []byte("checker dirtied this"), 0o600))
					if skipRewrite.Load() {
						// Any attempted rewrite setup must fail and appear in the log.
						assert.NoError(t, os.WriteFile(filepath.Join(roots[0], "rewrite"), []byte("setup blocked"), 0o600))
					}
				} else if phase == 2 {
					assert.Equal(t, "label-model", request.Model)
					labelRepo := filepath.Join(roots[0], "source", "repo")
					content, err := os.ReadFile(filepath.Join(labelRepo, "fixture.txt"))
					assert.NoError(t, err)
					assert.Equal(t, "committed contents", string(content))
					assert.Contains(t, string(request.Input), labelRepo)
					assert.Contains(t, string(request.Input), "1. save.go:4: data loss Suggested fix: fix")
					assert.Contains(t, string(request.Input), "HEAD against "+base)
					if failLabel.Load() {
						http.Error(w, "label failed", http.StatusBadRequest)
						return
					}
				} else {
					rewriteRepo := filepath.Join(roots[0], "source", "repo")
					rewriteWork = filepath.Join(roots[0], "rewrite")
					assert.NotEqual(t, checkerRepo, rewriteRepo)
					content, err := os.ReadFile(filepath.Join(rewriteRepo, "fixture.txt"))
					assert.NoError(t, err)
					assert.Equal(t, "committed contents", string(content))
					assert.Contains(t, string(request.Input), rewriteRepo)
					assert.NotContains(t, string(request.Input), "distinctive checker evidence")
					assert.NotContains(t, string(request.Input), "distinctive checker reason")
					assert.NotContains(t, string(request.Input), "checker dirtied this")
					assert.Contains(t, string(request.Input), "Export files")
				}
			}
		}
		final := `{"verdicts":[{"finding":1,"keep":false,"evidence":"go build succeeded","reason":"Build claim refuted"},{"finding":2,"keep":true,"evidence":"distinctive checker evidence","reason":"distinctive checker reason"}]}`
		if phase == 2 {
			final = `{"labels":[{"comment":1,"label":"nit","why":"Can wait."}]}`
		} else if phase == 3 {
			final = `{"findings":[{"finding":1,"problem":"Users lose their files.","fix":"Preserve data in saveFile."}]}`
		} else if phase == 4 {
			final = `{"findings":[{"finding":1,"fix":"Keep the saved files. **Where:** ` + "`saveFile`" + `"}]}`
		}
		// Distinct counts expose a missing checker or rewrite invocation.
		usage := map[string]any{"input_tokens": 11, "output_tokens": 2, "total_tokens": 13, "input_tokens_details": map[string]int{"cached_tokens": 3}}
		if phase == 3 {
			usage = map[string]any{"input_tokens": 23, "output_tokens": 5, "total_tokens": 28, "input_tokens_details": map[string]int{"cached_tokens": 7}}
		} else if phase == 4 {
			usage = map[string]any{"input_tokens": 41, "output_tokens": 7, "total_tokens": 48, "input_tokens_details": map[string]int{"cached_tokens": 13}}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		item := map[string]any{"type": "message", "role": "assistant", "id": "msg_test", "content": []any{map[string]any{"type": "output_text", "text": final}}}
		if phase > 2 && toolOutput == "" {
			// Run through Codex's tool so the writes originate inside its sandbox.
			probe := fmt.Sprintf(`set -e
test "$(cat fixture.txt)" = 'committed contents'
if printf 'rewrite edit' > fixture.txt; then echo 'UNEXPECTED write'; exit 1; fi
chmod u+w fixture.txt || true
if printf 'rewrite edit' > fixture.txt; then echo 'UNEXPECTED write after chmod'; exit 1; fi
if touch new-file; then echo 'UNEXPECTED create'; exit 1; fi
printf 'scratch edit' > %q/probe.txt
echo 'OK rewrite read-only'
`, rewriteWork)
			args, err := json.Marshal(map[string]any{"cmd": probe, "yield_time_ms": 10000})
			assert.NoError(t, err)
			item = map[string]any{"type": "function_call", "id": "tool_test", "call_id": "tool_test", "name": "exec_command", "arguments": string(args)}
		}
		for _, event := range []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": "resp_test"}},
			{"type": "response.output_item.done", "item": item},
			{"type": "response.completed", "response": map[string]any{"id": "resp_test", "usage": usage}},
		} {
			encoded, err := json.Marshal(event)
			assert.NoError(t, err) //nolint:testifylint // Runs in the HTTP server goroutine.
			_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], encoded)
			assert.NoError(t, err)
		}
	}))
	defer server.Close()
	sha := testutil.GetHeadSHA(t, repoRoot)
	doc := structuredreview.Document{SchemaVersion: 3, SourceLabels: []string{"test"}, Summary: "The build claim and data loss need fixes", Verdict: "fail", Findings: []structuredreview.Finding{{Severity: "high", Kind: "defect", Confidence: .9, Problem: "build claim", Fix: "fix", Sources: []int{1}}, {Severity: "medium", Kind: "defect", Confidence: .9, Location: "save.go:4", Problem: "data loss", Fix: "fix", Sources: []int{1}}, {Severity: "low", Kind: "defect", Confidence: .9, Problem: "minor issue", Fix: "minor fix", Sources: []int{1}}}}
	run, members, _ := enqueuePanelRun(t, tc, "checker-integration", []jobtest.MemberSpec{{Name: "one", Agent: "test"}})
	completeMember(t, tc, members[0].ID, "test", "findings")
	job := releaseAndClaimSynthesis(t, tc, run)
	job.CheckLogLabel = "experiment/run"
	logDir := t.TempDir()
	tc.Pool.CfgGetter.Config().CI.CheckLogDir = logDir
	job.GitRef = base + ".." + sha
	job.MinSeverity = "medium"
	// Supplied panels report each model call; CI panels report only the job.
	job.Source, job.PanelMemberConfigJSON = storage.JobSourceReviewPrompt, `{"supplied":{}}`
	tc.Pool.ciCheckUpstream = server.URL
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	check := reviewplan.CiCheckConfig{Model: "test-model", Reasoning: "high", Label: &reviewplan.CiLabelConfig{Model: "label-model", Reasoning: "medium"}, Rewrite: true, PullRequest: prompt.PullRequestBlock(prompt.PullRequest{Title: "Export files"})}
	tc.Pool.checkAndCompleteSynthesis(t.Context(), jobtest.TestWorkerID, job, synthesisResult{review: reviewpkg.ReviewResult{Agent: "test", Output: doc.Markdown(""), StructuredOutput: raw, Verdict: storage.VerdictFail}}, doc, &check)
	rollouts, err := filepath.Glob(filepath.Join(logDir, "experiment", "run", ".codex-run-v1-*", "sessions", "*", "*", "*", "rollout-*.jsonl"))
	require.NoError(t, err)
	assert.Len(t, rollouts, 4)
	log, err := os.ReadFile(joblog.JobLogPath(job.ID))
	require.NoError(t, err)
	require.NotEmpty(t, checkouts, string(log))
	for _, checkout := range checkouts {
		assert.NoDirExists(t, checkout)
	}
	stored, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	finished, err := tc.DB.GetJobByID(job.ID)
	require.NoError(t, err)
	usage := tokens.ParseJSON(finished.TokenUsage)
	require.NotNil(t, usage)
	// The checker and labeler each have one response; each rewrite has a tool call and a final response.
	assert.EqualValues(t, 150, usage.InputTokens)
	assert.EqualValues(t, 46, usage.CachedInputTokens)
	assert.EqualValues(t, 28, usage.OutputTokens)
	assert.False(t, usage.HasCost)
	assert.Empty(t, finished.SessionID)
	var invoked bool
	require.NoError(t, tc.DB.QueryRow("SELECT agent_invoked FROM review_jobs WHERE id = ?", job.ID).Scan(&invoked))
	assert.True(t, invoked)
	assert.NotEmpty(t, finished.CommandLine)

	encoded, err := json.Marshal(stored.StructuredOutput)
	require.NoError(t, err)
	checked, err := reviewpkg.DecodeStructuredReview(encoded)
	require.NoError(t, err)
	require.Len(t, checked.Findings, 2)
	assert.EqualValues(t, 4, calls.Load())
	assert.EqualValues(t, 2, probes.Load())
	assert.Equal(t, "Users lose their files.", checked.Findings[0].Problem)
	assert.Equal(t, "Keep the saved files. **Where:** `saveFile`", checked.Findings[0].Fix)
	assert.NotContains(t, string(log), "CI checker failed;")
	// The stored record keeps the refuted finding and the text the checker tried, not the rewrite.
	require.NotNil(t, checked.Check)
	assert.Equal(t, structuredreview.CheckCompleted, checked.Check.Status)
	require.Len(t, checked.Check.Findings, 3)
	refuted := checked.Check.Findings[0]
	assert.Equal(t, structuredreview.CheckDropped, refuted.Outcome)
	assert.Equal(t, "build claim", refuted.Finding.Problem)
	assert.Equal(t, []structuredreview.CheckVerdict{{Keep: new(false), Evidence: "go build succeeded", Reason: "Build claim refuted"}}, refuted.Verdicts)
	assert.Equal(t, structuredreview.CheckKept, checked.Check.Findings[1].Outcome)
	assert.Equal(t, "data loss", checked.Check.Findings[1].Finding.Problem)

	assert.True(t, checked.Findings[0].Nit)
	assert.Equal(t, []structuredreview.CheckLabel{{Label: "nit", Reason: "Can wait."}}, checked.Check.Findings[1].Labels)

	reports, err := tc.DB.ListReviewInvocations(t.Context(), job.ID)
	require.NoError(t, err)
	require.Len(t, reports, 4, "the check, the labels, and both rewrite calls")
	for i, want := range []struct {
		model, reasoning string
		inputTokens      int64
	}{{"test-model", "high", 11}, {"label-model", "medium", 11}, {"test-model", "high", 46}, {"test-model", "high", 82}} {
		assert.Equal(t, "succeeded", reports[i].Status)
		assert.Equal(t, "codex", reports[i].Agent)
		assert.Equal(t, want.model, reports[i].Model)
		assert.Equal(t, want.reasoning, reports[i].Reasoning)
		require.NotNil(t, reports[i].Usage)
		assert.Equal(t, want.inputTokens, reports[i].Usage.InputTokens)
	}
	job.Source, job.PanelMemberConfigJSON = "", ""

	// A single commit is checked against its parent, the same base as the range.
	job.GitRef = sha
	calls.Store(0)
	failLabel.Store(true)
	rewritten, err := tc.Pool.runCICheck(t.Context(), job, check, doc, nil, io.Discard)
	require.NoError(t, err)
	assert.False(t, rewritten.Findings[0].Nit)
	assert.Equal(t, "Users lose their files.", rewritten.Findings[0].Problem)

	calls.Store(0)
	kept, err := tc.Pool.runCICheck(t.Context(), job, reviewplan.CiCheckConfig{Model: "test-model", Reasoning: "high"}, doc, nil, io.Discard)
	require.NoError(t, err)
	assert.EqualValues(t, 1, calls.Load(), "rewrite off only calls the checker")
	assert.Equal(t, doc.Findings[1:], kept.Findings)

	calls.Store(0)
	skipRewrite.Store(true)
	job.MinSeverity = "high"
	var output bytes.Buffer
	_, err = tc.Pool.runCICheck(t.Context(), job, reviewplan.CiCheckConfig{Model: "test-model", Reasoning: "high", Rewrite: true}, doc, nil, &output)
	require.NoError(t, err)
	assert.EqualValues(t, 1, calls.Load(), "kept findings below the threshold only call the checker")
	assert.NotContains(t, output.String(), "CI rewrite failed;")

	// Four findings take two sessions, which must be open at the same time.
	bothOpen := make(chan struct{})
	var sessions atomic.Int32
	parallelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		final := `{"verdicts":[{"finding":2,"keep":true,"evidence":"","reason":""},{"finding":4,"keep":false,"evidence":"refuted","reason":"refuted"}]}`
		if strings.Contains(string(body), "by their numbers in that file: 1, 3.") {
			final = `{"verdicts":[{"finding":1,"keep":false,"evidence":"refuted","reason":"refuted"},{"finding":3,"keep":true,"evidence":"","reason":""}]}`
		} else {
			assert.Contains(t, string(body), "by their numbers in that file: 2, 4.")
		}
		if sessions.Add(1) == 2 {
			close(bothOpen)
		}
		select {
		case <-bothOpen:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []map[string]any{
			{"type": "response.created", "response": map[string]any{"id": "resp_test"}},
			{"type": "response.output_item.done", "item": map[string]any{"type": "message", "role": "assistant", "id": "msg_test", "content": []any{map[string]any{"type": "output_text", "text": final}}}},
			{"type": "response.completed", "response": map[string]any{"id": "resp_test", "usage": map[string]any{"input_tokens": 11, "output_tokens": 2, "total_tokens": 13}}},
		} {
			encoded, err := json.Marshal(event)
			assert.NoError(t, err) //nolint:testifylint // Runs in the HTTP server goroutine.
			_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], encoded)
			assert.NoError(t, err)
		}
	}))
	defer parallelServer.Close()
	tc.Pool.ciCheckUpstream = parallelServer.URL
	four := doc
	four.Findings = append(slices.Clone(doc.Findings), structuredreview.Finding{Severity: "high", Kind: "defect", Confidence: .9, Problem: "fourth issue", Fix: "fix", Sources: []int{1}})
	usageLog := tokens.NewCodexUsageCaptureWriter()
	split, err := tc.Pool.runCICheck(t.Context(), job, reviewplan.CiCheckConfig{Model: "test-model", Reasoning: "high"}, four, nil, usageLog)
	require.NoError(t, err)
	assert.Equal(t, doc.Findings[1:], split.Findings)
	require.NotNil(t, usageLog.Usage())
	assert.EqualValues(t, 22, usageLog.Usage().InputTokens)

	failureServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "synthetic provider failure", http.StatusBadRequest)
	}))
	defer failureServer.Close()
	tc.Pool.ciCheckUpstream = failureServer.URL
	for _, commandLine := range []string{"", "synthesis-agent --model test-model"} {
		t.Run("provider failure/"+commandLine, func(t *testing.T) {
			run, members, _ := enqueuePanelRun(t, tc, "checker-failure", []jobtest.MemberSpec{{Name: "one", Agent: "test"}})
			completeMember(t, tc, members[0].ID, "test", "findings")
			job := releaseAndClaimSynthesis(t, tc, run)
			job.GitRef = sha + ".." + sha
			if commandLine != "" {
				require.NoError(t, tc.DB.MarkJobAgentInvoked(job.ID, jobtest.TestWorkerID, commandLine))
			}
			_, err := tc.Pool.runCICheck(t.Context(), job, reviewplan.CiCheckConfig{Model: "test-model", Reasoning: "high"}, doc, nil, io.Discard)
			require.ErrorContains(t, err, "run CI checker")
			if commandLine == "" {
				require.NoError(t, tc.DB.QueryRow("SELECT agent_invoked FROM review_jobs WHERE id = ?", job.ID).Scan(&invoked))
				assert.True(t, invoked)
			}
			finished, err := tc.DB.GetJobByID(job.ID)
			require.NoError(t, err)
			if commandLine != "" {
				assert.Equal(t, commandLine, finished.CommandLine)
			}
		})
	}
}

func TestCICheckToolchainsSandboxIntegration(t *testing.T) {
	testutil.RequireSandboxIntegration(t)
	for _, name := range []string{"direct runtime", "linked mise"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			repo := testutil.NewTestRepoWithCommit(t)
			probe, want := "node", "runtime ready\n"
			if name == "direct runtime" {
				daemontest.CICheckMiseFixture(t)
			} else {
				mise, err := exec.LookPath("mise")
				if err != nil {
					t.Skip("requires mise")
				}
				versionCmd := exec.CommandContext(t.Context(), mise, "exec", "--", "go", "env", "GOVERSION")
				versionCmd.Env = testenv.UserEnv()
				versionCmd.Dir = "/"
				version, err := versionCmd.Output()
				if err != nil {
					t.Skipf("requires a globally selected installed Go version: %v", err)
				}
				language := goversion.Lang(strings.TrimSpace(string(version)))
				if language == "" {
					t.Skip("requires a released Go version")
				}
				pin := strings.TrimPrefix(language, "go")
				// The executable target sits outside the PATH directory and installed tool roots.
				binary, err := os.ReadFile(mise)
				require.NoError(t, err)
				target := filepath.Join(t.TempDir(), "mise")
				require.NoError(t, os.WriteFile(target, binary, 0o700))
				commands := t.TempDir()
				require.NoError(t, os.Symlink(target, filepath.Join(commands, "mise")))
				t.Setenv("PATH", commands+string(os.PathListSeparator)+os.Getenv("PATH"))
				repo.CommitFile("mise.toml", fmt.Sprintf("[tools]\ngo = %q\n[env]\nCHECKER_MISE = 'trusted config'\n", pin), "mise fixture")
				probe = `mise exec -- sh -c 'go version && printf "%s\n" "$CHECKER_MISE"'`
				want = "go version " + language
			}
			sha := repo.HeadSHA()
			command := filepath.Join(t.TempDir(), "codex")
			require.NoError(t, os.WriteFile(command, []byte("#!/bin/sh\nexit 0\n"), 0o700))
			run, err := (&WorkerPool{}).prepareCICheck(t.Context(), &storage.ReviewJob{RepoPath: repo.Root, GitRef: sha + ".." + sha}, command, nil, io.Discard)
			require.NoError(t, err)
			t.Cleanup(run.cleanup)
			server := httptest.NewServer(http.NotFoundHandler())
			t.Cleanup(server.Close)
			run.Job.Route = sandbox.Route{Name: "test", Upstream: server.URL, Path: "/responses", EnvVar: "TEST_TOKEN", Capture: []string{"/bin/echo", "synthetic-proxy-token"}}
			argv, env, cleanup, err := run.Job.Command(t.Context(), []string{"bash", "--norc", "--noprofile", "-c", `cd "$1"; ` + probe, "toolchain-probe", run.Repo})
			require.NoError(t, err)
			t.Cleanup(cleanup)
			cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
			cmd.Env = env
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
			if name == "direct runtime" {
				assert.Equal(t, want, string(output))
			} else {
				assert.Contains(t, string(output), want)
				assert.Contains(t, string(output), "trusted config\n")
			}
		})
	}
}
