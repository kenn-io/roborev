package review

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gittest "go.kenn.io/kit/git/test"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

// reviewHarness encapsulates a test git repo, cobra command, and output buffer.
type reviewHarness struct {
	t   *testing.T
	Dir string
	Cmd *cobra.Command
	Out *bytes.Buffer
}

// newReviewHarness creates a harness with the real CLI command structure.
func newReviewHarness(t *testing.T) *reviewHarness {
	t.Helper()
	repo := testutil.NewTestRepoWithCommit(t)
	cmd := ReviewCmd() // Use real factory
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	return &reviewHarness{t: t, Dir: repo.Root, Cmd: cmd, Out: &out}
}

// writeConfig writes a .roborev.toml in the repo directory.
func (h *reviewHarness) writeConfig(content string) {
	h.t.Helper()
	path := filepath.Join(h.Dir, ".roborev.toml")
	err := os.WriteFile(path, []byte(content), 0o644)
	require.NoError(h.t, err)
}

// RunCmd executes the command with the given arguments.
func (h *reviewHarness) runCmd(args ...string) error {
	h.t.Helper()
	h.Cmd.SetArgs(args)
	return h.Cmd.Execute()
}

// assertOutputContains checks if the output contains the expected string.
func (h *reviewHarness) assertOutputContains(want string) {
	h.t.Helper()
	got := h.Out.String()
	assert.Contains(h.t, got, want, "Output missing %q. Got:\n%s", want, got)
}

// assertOutputNotContains checks if the output does not contain the forbidden string.
func (h *reviewHarness) assertOutputNotContains(want string) {
	h.t.Helper()
	got := h.Out.String()
	assert.NotContains(h.t, got, want, "Output should not contain %q. Got:\n%s", want, got)
}

// assertErrorContains checks if the error contains the expected string.
func (h *reviewHarness) assertErrorContains(err error, want string) {
	h.t.Helper()
	require.Error(h.t, err, "Expected error containing %q", want)
	assert.Contains(h.t, err.Error(), want, "Error missing %q. Got: %v", want, err)
}

// runOpts holds optional parameters for run, mapping to CLI flags.
type runOpts struct {
	Revision   string
	Agent      string
	Model      string
	Reasoning  string
	ReviewType string
	Quiet      bool
	Dirty      bool
}

// run converts opts to CLI flags and executes the command.
func (h *reviewHarness) run(opts runOpts) error {
	h.t.Helper()
	// Always enforce --local and --repo to ensure we target the test repo and don't need daemon
	args := []string{"--local", "--repo", h.Dir}

	if opts.Revision != "" {
		args = append(args, opts.Revision)
	}
	if opts.Dirty {
		args = append(args, "--dirty")
	}
	if opts.Agent != "" {
		args = append(args, "--agent", opts.Agent)
	}
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	if opts.Reasoning != "" {
		args = append(args, "--reasoning", opts.Reasoning)
	}
	if opts.ReviewType != "" {
		args = append(args, "--type", opts.ReviewType)
	}
	if opts.Quiet {
		args = append(args, "--quiet")
	}

	return h.runCmd(args...)
}

func TestLocalReviewWithDirtyDiff(t *testing.T) {
	h := newReviewHarness(t)

	// Create a new file to make the repo dirty
	newFile := filepath.Join(h.Dir, "newfile.go")
	err := os.WriteFile(newFile, []byte("package main\nfunc test() {}"), 0o644)
	require.NoError(t, err)

	err = h.run(runOpts{Dirty: true, Agent: "test", Reasoning: "fast"})
	require.NoError(t, err, "Expected no error, got: %v")

	h.assertOutputContains("Running test review (model: agent default, reasoning: fast)")
	h.assertOutputContains("No issues found.")
}

func TestLocalReviewBuiltInBinaryEvidence(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo.GitDir, "info", "attributes"), []byte("*.pdf -diff\n"), 0o644))
	head := repo.CommitFile("exhibit.pdf", "%PDF\x00committed", "add exhibit")
	require.NoError(t, os.WriteFile(filepath.Join(repo.Root, ".roborev.toml"), []byte("[review]\nbinary_evidence = true\n"), 0o644))

	var capturedPrompt string
	a := &agent.FakeAgent{
		NameStr: "local-evidence",
		ReviewFn: func(_ context.Context, _, _ string, prompt string, _ io.Writer) (string, error) {
			capturedPrompt = prompt
			return `{"schema_version":4,"verdict":"pass","summary":"No findings.","findings":[]}`, nil
		},
	}
	agent.RegisterForTest(t, a)
	cmd := ReviewCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--local", "--repo", repo.Root, "--agent", a.Name(), head})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, capturedPrompt, "Committed review evidence")
}

func TestLocalReviewRetainsLocationsForDirtyBranch(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	base := repo.HeadSHA()
	head := repo.CommitFile("added.go", "package main\nvar value = 1\n", "add file")
	repo.RunGit("branch", "dirty")
	repo.RunGit("checkout", "--detach", base)

	a := &agent.FakeAgent{
		NameStr: "test-dirty-branch",
		ReviewFn: func(_ context.Context, _, ref, _ string, _ io.Writer) (string, error) {
			assert.Equal(t, head, ref, "committed targets are resolved before invoking the agent")
			return `{"schema_version":4,"verdict":"fail","summary":"One problem.","findings":[{"severity":"medium","kind":"defect","confidence":0.9,"problem":"The value is incorrect.","fix":"Correct it.","file":"added.go","start_line":2,"end_line":2}]}`, nil
		},
	}
	agent.RegisterForTest(t, a)
	cmd := ReviewCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--local", "--repo", repo.Path(), "--agent", a.Name(), "dirty"})

	clitest.RequireExitCode(t, cmd.Execute(), 1)
	assert.NotContains(t, out.String(), "Error: exit code 1")
	assert.Contains(t, out.String(), "**Location:** added.go:2")
}

func TestLocalReviewConfigResolution(t *testing.T) {
	for _, tc := range []struct {
		name, config, reasoning, want string
	}{
		{"agent", `agent = "test"`, "fast", "Running test review"},
		{"model", "agent = \"test\"\nmodel = \"test-model\"", "fast", "model: test-model"},
		{"workflow-specific agent", "agent = \"codex\"\nreview_agent_fast = \"test\"", "fast", "Running test review"},
		{"workflow-specific model", "agent = \"test\"\nmodel = \"default-model\"\nreview_model_thorough = \"thorough-model\"", "", "model: thorough-model"},
		{"reasoning", "agent = \"test\"\nreview_reasoning = \"fast\"", "", "reasoning: fast"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReviewHarness(t)
			h.writeConfig(tc.config)

			require.NoError(t, h.run(runOpts{Reasoning: tc.reasoning}))
			h.assertOutputContains(tc.want)
		})
	}
}

func TestLocalReviewValidation(t *testing.T) {
	tests := []struct {
		name    string
		opts    runOpts
		wantErr string
	}{
		{
			name:    "Invalid Reasoning",
			opts:    runOpts{Agent: "test", Reasoning: "invalid-reasoning"},
			wantErr: "invalid reasoning",
		},
		{
			name:    "Invalid Type",
			opts:    runOpts{Agent: "test", Reasoning: "fast", ReviewType: "bogus"},
			wantErr: "invalid --type",
		},
		{
			name:    "Valid Security Type",
			opts:    runOpts{Agent: "test", Reasoning: "fast", ReviewType: "security", Dirty: true, Quiet: true},
			wantErr: "no uncommitted changes",
		},
		{
			name:    "Valid Design Type",
			opts:    runOpts{Agent: "test", Reasoning: "fast", ReviewType: "design", Dirty: true, Quiet: true},
			wantErr: "no uncommitted changes",
		},
		{
			name:    "Valid Lookahead Type",
			opts:    runOpts{Agent: "test", Reasoning: "fast", ReviewType: "lookahead", Dirty: true, Quiet: true},
			wantErr: "no uncommitted changes",
		},
		{
			name:    "Empty Type Accepted",
			opts:    runOpts{Agent: "test", Reasoning: "fast", ReviewType: "", Dirty: true, Quiet: true},
			wantErr: "no uncommitted changes",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newReviewHarness(t)
			err := h.run(tc.opts)
			if tc.wantErr != "" {
				h.assertErrorContains(err, tc.wantErr)
			} else {
				require.NoError(t, err, "Expected no error, got: %v")
			}
		})
	}
}

func TestLocalReviewQuietMode(t *testing.T) {
	h := newReviewHarness(t)

	err := h.run(runOpts{Agent: "test", Reasoning: "fast", Quiet: true})
	require.NoError(t, err, "Expected no error, got: %v")

	h.assertOutputNotContains("Running")
}

func TestLocalReviewProjectReasoning(t *testing.T) {
	for _, explicit := range []string{"", "high"} {
		t.Run(explicit, func(t *testing.T) {
			h := newReviewHarness(t)
			gitCmd := exec.CommandContext(t.Context(), "git", "-C", h.Dir, "remote", "add", "origin", "https://example.com/team/project-a.git")
			gitOutput, err := gitCmd.CombinedOutput()
			require.NoError(t, err, "%s", gitOutput)
			dataDir := testenv.SetDataDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(`
default_agent = "test"
review_model_medium = "medium-model"
review_model_high = "high-model"
[projects."example.com/team/project-a"]
review_reasoning = "medium"
`), 0o600))
			require.NoError(t, h.run(runOpts{Agent: "test", Reasoning: explicit}))
			want := "medium"
			if explicit != "" {
				want = explicit
			}
			h.assertOutputContains("model: " + want + "-model, reasoning: " + want)
		})
	}
}

func TestFreezeReviewRefRejectsShallowBoundary(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("a.txt", "a\n", "first")
	sha := repo.CommitFile("b.txt", "b\n", "second")
	clone := filepath.Join(t.TempDir(), "shallow")
	repo.RunGit("clone", "--quiet", "--depth", "1", "--no-local", "file://"+repo.Path(), clone)

	for _, ref := range []string{sha, sha + "^..HEAD"} {
		_, err := git.FreezeRef(t.Context(), clone, ref)
		require.ErrorContains(t, err, "fetch more history")
	}
}

func TestLocalReviewRangeFromRootCommit(t *testing.T) {
	repo := gittest.NewRepo(t, gittest.Options{InitArgs: []string{"init", "--object-format=sha256"}, ConfigureUser: true})
	repo.CommitFile("a.txt", "a\n", "first")
	cmd := ReviewCmd()
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{"--local", "--repo", repo.Root, "--agent", "test", "HEAD^..HEAD"})
	require.NoError(t, cmd.Execute())
}

// A local review of a commit whose only changes are excluded is skipped with a
// reason. It must not print the agent's "no issues" answer to an empty diff,
// which reads exactly like a passing review, and it is not a failure either.
func TestLocalReviewSkipsWhenNothingIsReviewable(t *testing.T) {
	repo := testutil.NewTestRepoWithCommit(t)
	repo.CommitFile(".roborev.toml", "exclude_patterns = [\"*.md\"]\n", "exclude docs")
	repo.CommitFile("README.md", "docs\n", "docs only")
	cmd := ReviewCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--local", "--repo", repo.Root, "--agent", "test"})

	require.NoError(t, cmd.Execute())

	assert.Contains(t, out.String(), "Skipped: nothing to review in")
	assert.Contains(t, out.String(), "the only changed file is excluded")
	assert.NotContains(t, out.String(), "No issues found")
}

func TestClaudeUsesConfiguredAPIKey(t *testing.T) {
	for _, tt := range []struct {
		name, response string
		run            func(*testing.T)
	}{
		{"goal review", `{"findings":[]}`, func(t *testing.T) {
			repo := clitest.NewGitRepo(t)
			spec := "design.md"
			require.NoError(t, os.WriteFile(filepath.Join(repo.Dir, spec), []byte("# Feature\n"), 0o600))
			cmd, output := clitest.NewTestCmd(t)
			cmd.SetContext(t.Context())

			err := runGoalReview(cmd, repo.Dir, goalreview.AgentOptions{Agent: "claude"}, true, false, false, false, &spec, nil)
			require.NoError(t, err)
			assert.Contains(t, output.String(), "No issues found.")
		}},
		{"local review", `{"schema_version":4,"summary":"OK","verdict":"pass","findings":[]}`, func(t *testing.T) {
			h := newReviewHarness(t)
			require.NoError(t, h.run(runOpts{Agent: "claude"}))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			keyFile := clitest.SetupClaudeKeyRecorder(t, tt.response)
			tt.run(t)
			key, err := os.ReadFile(keyFile)
			require.NoError(t, err)
			assert.Equal(t, "configured-test-key", string(key))
		})
	}
}

func TestLocalReviewMinSeverityUsesDefaultBranchForCommittedChanges(t *testing.T) {
	const mediumFinding = `{"schema_version":4,"verdict":"fail","summary":"Medium defect.","findings":[{"severity":"medium","kind":"defect","confidence":0.9,"problem":"Missing nil check.","fix":"Guard nil.","file":"app.go","start_line":1,"end_line":1}]}`

	repo := testutil.NewTestRepoWithCommit(t)
	repo.CommitFile(".roborev.toml", "review_min_severity = \"high\"\n", "default threshold")
	repo.RunGit("checkout", "-b", "feature")
	repo.CommitFile(".roborev.toml", "review_min_severity = \"low\"\n", "lower threshold on branch")
	head := repo.CommitFile("app.go", "package app\nfunc run() {}\n", "add code")

	a := &agent.FakeAgent{
		NameStr: "local-trusted-min-severity",
		ReviewFn: func(_ context.Context, _, _, _ string, _ io.Writer) (string, error) {
			return mediumFinding, nil
		},
	}
	agent.RegisterForTest(t, a)

	// Committed review must use default branch ("high"), so the medium finding passes.
	cmd := ReviewCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--local", "--repo", repo.Root, "--agent", a.Name(), head})
	require.NoError(t, cmd.Execute(), "committed local review must use default branch review_min_severity")

	// Explicit --min-severity flag still overrides the default branch.
	cmdExplicit := ReviewCmd()
	cmdExplicit.SetOut(io.Discard)
	cmdExplicit.SetErr(io.Discard)
	cmdExplicit.SetArgs([]string{"--local", "--repo", repo.Root, "--agent", a.Name(), "--min-severity", "low", head})
	clitest.RequireExitCode(t, cmdExplicit.Execute(), 1)

	// Uncommitted (--dirty) review keeps checkout review_min_severity ("low").
	require.NoError(t, os.WriteFile(filepath.Join(repo.Root, "dirty.go"), []byte("package app\n"), 0o600))
	cmdDirty := ReviewCmd()
	cmdDirty.SetOut(io.Discard)
	cmdDirty.SetErr(io.Discard)
	cmdDirty.SetArgs([]string{"--local", "--repo", repo.Root, "--agent", a.Name(), "--dirty"})
	clitest.RequireExitCode(t, cmdDirty.Execute(), 1)
}
