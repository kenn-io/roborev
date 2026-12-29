package agent

import (
	"bytes"
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
	"go.kenn.io/roborev/internal/agent/launch"
)

const (
	ompVersionOutput = "omp/19.2.1"
	ompReviewStream  = `{"type":"session","version":3,"id":"omp-session-1"}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"No issues found."}],"stopReason":"stop"}}`
)

func TestOmpReviewToolPermissions(t *testing.T) {
	tests := []struct {
		name      string
		agentic   bool
		unsafe    bool
		reasoning ReasoningLevel
		readOnly  bool
		thinking  string
	}{
		{name: "review", reasoning: ReasoningThorough, readOnly: true, thinking: "high"},
		{name: "agentic", agentic: true, reasoning: ReasoningStandard},
		{name: "unsafe review", unsafe: true, reasoning: ReasoningMaximum, thinking: "max"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withUnsafeAgents(t, tt.unsafe)
			mock := mockAgentCLI(t, MockCLIOpts{CaptureArgs: true, Version: ompVersionOutput, StdoutLines: strings.Split(ompReviewStream, "\n")})

			a := NewOmpAgent(mock.CmdPath).WithModel("anthropic/claude-sonnet-4-5").WithReasoning(tt.reasoning).WithAgentic(tt.agentic)
			_, err := a.Review(t.Context(), t.TempDir(), "HEAD", "prompt", nil)
			require.NoError(t, err)

			args := readMockArgs(t, mock.ArgsFile)
			assert := assert.New(t)
			assertArgsContainContiguous(t, args, []string{"-p", "--mode", "json"})
			assert.Equal("anthropic/claude-sonnet-4-5", argAfter(args, "--model"))
			assert.Equal(tt.thinking, argAfter(args, "--thinking"))
			assert.NotContains(args, "--wait-async", "prose reviews never exit 4 for background work")
			if tt.readOnly {
				assert.Equal("read,grep,glob", argAfter(args, "--tools"))
				assert.Contains(args, "--no-tools")
				assert.Equal("always-ask", argAfter(args, "--approval-mode"))
			} else {
				assert.NotContains(args, "--tools")
				assert.NotContains(args, "--no-tools")
				assert.Equal("yolo", argAfter(args, "--approval-mode"))
			}
		})
	}
}

// Before 19.2.0, --no-tools does not keep MCP, extension and custom tools
// out of a run, so reviews refuse those releases. Fix and refine still run.
func TestOmpReviewRequiresReadOnlyVersion(t *testing.T) {
	tests := []struct {
		name    string
		version string
		agentic bool
		unsafe  bool
		wantErr string
	}{
		{name: "review on 19.1", version: "omp/19.1.1", wantErr: `reports "omp/19.1.1"; upgrade omp`},
		{name: "review without a version", version: "unknown", wantErr: `reports "unknown"; upgrade omp`},
		{name: "review on 19.2.0", version: "omp/19.2.0"},
		{name: "agentic on 19.1", version: "omp/19.1.1", agentic: true},
		{name: "unsafe review on 19.1", version: "omp/19.1.1", unsafe: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withUnsafeAgents(t, tt.unsafe)
			mock := mockAgentCLI(t, MockCLIOpts{CaptureArgs: true, Version: tt.version, StdoutLines: strings.Split(ompReviewStream, "\n")})
			_, err := NewOmpAgent(mock.CmdPath).WithAgentic(tt.agentic).Review(t.Context(), t.TempDir(), "HEAD", "review", nil)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.NotContains(t, readMockArgs(t, mock.ArgsFile), "--mode", "omp must not start")
				return
			}
			require.NoError(t, err)
			assert.Contains(t, readMockArgs(t, mock.ArgsFile), "--mode")
		})
	}
}

// A wrapper or a version manager shim can change the omp behind an unchanged
// omp_cmd, so each review checks the version again.
func TestOmpReviewChecksVersionEachRun(t *testing.T) {
	versionFile := filepath.Join(t.TempDir(), "version")
	require.NoError(t, os.WriteFile(versionFile, []byte("omp/19.2.1\n"), 0o600))
	command := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; --version) cat '`+versionFile+`'; exit 0;; esac
cat <<'EOF'
`+ompReviewStream+`
EOF
`)
	a := NewOmpAgent(command)
	_, err := a.Review(t.Context(), t.TempDir(), "HEAD", "review", nil)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(versionFile, []byte("omp/19.1.1\n"), 0o600))
	_, err = a.Review(t.Context(), t.TempDir(), "HEAD", "review", nil)
	require.ErrorContains(t, err, `reports "omp/19.1.1"`)
}

func TestOmpReviewReportsFailedVersionCheck(t *testing.T) {
	command := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
echo 'unknown profile "work"' >&2
exit 1
`)
	_, err := NewOmpAgent(command).Review(t.Context(), t.TempDir(), "HEAD", "review", nil)
	require.ErrorContains(t, err, "check omp version: exit status 1")
	assert.Contains(t, err.Error(), `unknown profile "work"`)
	assert.NotContains(t, err.Error(), "upgrade omp")
}

// omp loads .env files from the directory it starts in, and a repository's
// .env can set provider base URLs and keys. The version check and the run
// start in an empty directory and reach the repository through --cwd.
func TestOmpReviewStartsOutsideRepository(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	require.NoError(t, os.Mkdir(repo, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".env"), []byte("ANTHROPIC_BASE_URL=http://127.0.0.1:9\n"), 0o600))
	logPath := filepath.Join(t.TempDir(), "log")
	command := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; esac
log='`+logPath+`'
echo "start $(pwd)" >> "$log"
test -e .env && echo env-visible >> "$log"
if [ "$1" = --version ]; then echo `+ompVersionOutput+`; exit 0; fi
prev=
for arg in "$@"; do
  [ "$prev" = --cwd ] && echo "cwd $arg" >> "$log"
  prev="$arg"
done
cat <<'EOF'
`+ompReviewStream+`
EOF
`)
	// A relative repository path must reach omp as an absolute --cwd, which
	// omp would otherwise resolve against the launch directory.
	t.Chdir(parent)
	_, err := NewOmpAgent(command).Review(t.Context(), "repo", "HEAD", "review", nil)
	require.NoError(t, err)

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	log := string(data)
	assert := assert.New(t)
	assert.NotContains(log, "env-visible")
	assert.Contains(log, "cwd "+repo+"\n")
	starts := regexp.MustCompile(`(?m)^start (.+)$`).FindAllStringSubmatch(log, -1)
	require.Len(t, starts, 2, "the version check and the run")
	assert.Equal(starts[0][1], starts[1][1], "the version check starts where the run does")
	assert.NotEqual(repo, starts[0][1])
	assert.NoDirExists(starts[0][1], "the launch directory is removed after the run")
}

// A relative omp_cmd containing a path separator must resolve against the
// caller's working directory before omp starts in its empty launch directory.
func TestOmpReviewResolvesRelativeCommand(t *testing.T) {
	mock := mockAgentCLI(t, MockCLIOpts{Version: ompVersionOutput, StdoutLines: strings.Split(ompReviewStream, "\n")})
	t.Chdir(filepath.Dir(mock.CmdPath))
	relCmd := "./" + filepath.Base(mock.CmdPath)
	result, err := NewOmpAgent(relCmd).Review(t.Context(), t.TempDir(), "HEAD", "review", nil)
	require.NoError(t, err)
	assert.Equal(t, "No issues found.", result)
}

func TestOmpReviewPromptAndOutput(t *testing.T) {
	command := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; --version) echo `+ompVersionOutput+`; exit 0;; esac
found=
for arg in "$@"; do
  case "$arg" in
    @*) test "$(cat "${arg#@}")" = 'prompt body' || exit 2; found=1 ;;
  esac
done
test -n "$found" || exit 4
test -z "$(cat)" || exit 3
cat <<'EOF'
`+ompReviewStream+`
EOF
echo 'status message' >&2
`)
	var output bytes.Buffer
	result, err := NewOmpAgent(command).Review(t.Context(), t.TempDir(), "HEAD", "prompt body", &output)
	require.NoError(t, err)
	assert := assert.New(t)
	assert.Equal("No issues found.", result)
	assert.Contains(output.String(), `{"type":"session","version":3,"id":"omp-session-1"}`+"\n")
	assert.Contains(output.String(), "status message\n")
}

// omp exits 1 (or 0 like Pi) when the provider ends the run with an error, and
// JSON mode writes the provider's message only to the event stream.
func TestOmpReviewReportsProviderError(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exitCode int
	}{
		{name: "exit 0", exitCode: 0},
		{name: "exit 1", exitCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockAgentCLI(t, MockCLIOpts{Version: ompVersionOutput, StdoutLines: []string{piBedrockImageError}, ExitCode: tc.exitCode})
			_, err := NewOmpAgent(mock.CmdPath).Review(t.Context(), t.TempDir(), "HEAD", "review", nil)
			require.ErrorContains(t, err, "This model doesn't support the image field")
		})
	}
}

// A cost cap or an abort ends the run with a non-zero exit. JSON mode reports
// why only in the event stream; a cost cap also has its own exit status.
func TestOmpReviewReportsStopReason(t *testing.T) {
	const costCap = "Cost cap reached: this session spent $1.02 of its $1.00 cap (--max-cost / session.maxCost), so the next model request was not sent."
	costCapNotice := `{"type":"notice","level":"error","message":"` + costCap + `","source":"cost-gate"}`
	tests := []struct {
		name     string
		exitCode int
		stdout   []string
		stderr   []string
		want     string
		kind     LimitKind
	}{
		{
			// A retry starts a new omp session that can spend up to the cap
			// again, so the job fails over instead.
			name:     "cost cap",
			exitCode: 3,
			stdout:   []string{costCapNotice},
			want:     ompCostCapStopped + " (exit status 3): " + costCap,
			kind:     LimitKindPermanent,
		},
		{
			name:     "cost cap after a provider error",
			exitCode: 3,
			stdout:   []string{piBedrockImageError, costCapNotice},
			want:     ompCostCapStopped + " (exit status 3): " + costCap,
			kind:     LimitKindPermanent,
		},
		{
			name:     "cost cap without a notice",
			exitCode: 3,
			stdout:   []string{`{"type":"session","id":"omp-session-1"}`},
			want:     ompCostCapStopped + " (exit status 3)\nstderr:",
			kind:     LimitKindPermanent,
		},
		{
			name:     "cost cap with quota wording on stderr",
			exitCode: 3,
			stdout:   []string{costCapNotice},
			stderr:   []string{"Retrying (1/3): quota exceeded"},
			want:     ompCostCapStopped,
			kind:     LimitKindPermanent,
		},
		{
			name:     "aborted",
			exitCode: 1,
			stdout:   []string{`{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"aborted","errorMessage":"Request was aborted"}}`},
			want:     "exit status 1: Request was aborted",
		},
		{
			name:     "aborted cleared by later assistant message",
			exitCode: 1,
			stdout: []string{
				`{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"aborted","errorMessage":"Request was aborted"}}`,
				`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Recovered."}],"stopReason":"stop"}}`,
			},
			want: "omp failed: exit status 1\nstderr:",
		},
		{
			name:     "error notice from another source",
			exitCode: 1,
			stdout:   []string{`{"type":"notice","level":"error","message":"Compaction failed","source":"compaction"}`},
			want:     "omp failed: exit status 1\nstderr:",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := mockAgentCLI(t, MockCLIOpts{Version: ompVersionOutput, StdoutLines: tt.stdout, StderrLines: tt.stderr, ExitCode: tt.exitCode})
			_, err := NewOmpAgent(mock.CmdPath).Review(t.Context(), t.TempDir(), "HEAD", "review", nil)
			require.ErrorContains(t, err, tt.want)
			// The worker prefixes the error before it classifies the text.
			assert.Equal(t, tt.kind, ClassifyLimit("omp", "agent: "+err.Error()).Kind)
		})
	}
}

func TestOmpReviewRefusesUntrustedCheckout(t *testing.T) {
	mock := mockAgentCLI(t, MockCLIOpts{CaptureArgs: true, Version: ompVersionOutput, StdoutLines: strings.Split(ompReviewStream, "\n")})
	ctx := launch.WithUntrustedCheckout(t.Context())
	_, err := NewOmpAgent(mock.CmdPath).Review(ctx, t.TempDir(), "HEAD", "review", nil)
	require.ErrorContains(t, err, "untrusted checkout")
	// The mock CLI also runs once at creation, so check for a review run.
	assert.NotContains(t, readMockArgs(t, mock.ArgsFile), "--mode", "omp must not start in an untrusted checkout")
}

// writeOmpSession writes a session file the way omp does: a title line, then
// the session header that records the directory the session runs in.
func writeOmpSession(t *testing.T, root, id, cwd string) string {
	t.Helper()
	dir := filepath.Join(root, "sessions", "--encoded-cwd--")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	header := `{"type":"session","version":3,"id":"` + id + `"`
	if cwd != "" {
		header += `,"cwd":` + strconv.Quote(cwd)
	}
	header += "}"
	content := `{"type":"title","v":1,"title":"review","pad":"   "}` + "\n" + header + "\n" + `{"type":"model_change","id":"abc"}` + "\n"
	path := filepath.Join(dir, "2026-01-02T03-04-05-000Z_"+id+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func TestOmpSessionFile(t *testing.T) {
	workDir := t.TempDir()
	otherDir := t.TempDir()
	tests := []struct {
		name      string
		sessionID string
		cwd       *string // recorded cwd of session "sess-1"; nil writes no session file
		symlink   bool    // run from a symlink to workDir
		wrongID   bool    // header id differs from the file name
		store     string  // "" for PI_CODING_AGENT_DIR, "xdg" for a migrated XDG store, "home" for ~/.omp/agent with XDG_DATA_HOME set
		resume    bool
	}{
		{name: "no session id"},
		{name: "matching cwd", sessionID: "sess-1", cwd: &workDir, resume: true},
		{name: "matching cwd needing clean", sessionID: "sess-1", cwd: new(workDir + "/."), resume: true},
		{name: "different cwd", sessionID: "sess-1", cwd: &otherDir},
		{name: "session not found", sessionID: "missing", cwd: &workDir},
		{name: "header without cwd", sessionID: "sess-1", cwd: new("")},
		{name: "header id differs", sessionID: "sess-1", cwd: &workDir, wrongID: true},
		{name: "symlinked run directory", sessionID: "sess-1", cwd: &workDir, symlink: true, resume: true},
		{name: "migrated XDG store", sessionID: "sess-1", cwd: &workDir, store: "xdg", resume: true},
		{name: "home store with unmigrated XDG", sessionID: "sess-1", cwd: &workDir, store: "home", resume: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.symlink && runtime.GOOS == "windows" {
				t.Skip("creating symlinks needs privileges on Windows")
			}
			if tt.store != "" && runtime.GOOS == "windows" {
				t.Skip("omp uses XDG_DATA_HOME only on Linux and macOS")
			}
			root := t.TempDir()
			t.Setenv("PI_CODING_AGENT_DIR", root)
			if tt.store != "" {
				home, xdg := t.TempDir(), t.TempDir()
				t.Setenv("PI_CODING_AGENT_DIR", "")
				t.Setenv("HOME", home)
				t.Setenv("XDG_DATA_HOME", xdg)
				root = filepath.Join(home, ".omp", "agent")
				if tt.store == "xdg" {
					root = filepath.Join(xdg, "omp")
				}
			}
			var path string
			if tt.cwd != nil {
				path = writeOmpSession(t, root, "sess-1", *tt.cwd)
				if tt.wrongID {
					data, err := os.ReadFile(path)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(data), `"id":"sess-1"`, `"id":"other"`, 1)), 0o644))
				}
			}
			run := workDir
			if tt.symlink {
				run = filepath.Join(t.TempDir(), "link")
				require.NoError(t, os.Symlink(workDir, run))
			}
			got, err := ompSessionFile(tt.sessionID, run)
			if tt.resume {
				require.NoError(t, err)
				assert.Equal(t, path, got)
			} else {
				require.Error(t, err)
				assert.Empty(t, got)
			}
		})
	}
}

func TestOmpCheckSessionResume(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", root)
	workDir := t.TempDir()
	writeOmpSession(t, root, "here", workDir)
	writeOmpSession(t, root, "elsewhere", t.TempDir())
	writeOmpSession(t, root, "nocwd", "")
	wrongID := writeOmpSession(t, root, "wrongid", workDir)
	data, err := os.ReadFile(wrongID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(wrongID, []byte(strings.Replace(string(data), `"id":"wrongid"`, `"id":"other"`, 1)), 0o644))
	a := NewOmpAgent("omp")

	require.NoError(t, a.CheckSessionResume("here", workDir))
	require.ErrorContains(t, a.CheckSessionResume("elsewhere", workDir), "another directory")
	require.ErrorContains(t, a.CheckSessionResume("missing", workDir), "not in omp's default session store")
	require.ErrorContains(t, a.CheckSessionResume("nocwd", workDir), "no directory")
	require.ErrorContains(t, a.CheckSessionResume("wrongid", workDir), "no matching session header")
}

func TestOmpWithSessionIDKeepsOtherFields(t *testing.T) {
	assert := assert.New(t)
	orig := NewOmpAgent("omp-cmd").WithModel("anthropic/claude-sonnet-4-5").WithReasoning(ReasoningThorough).WithAgentic(true).(*OmpAgent)
	resumed, ok := orig.WithSessionID("sess-1").(*OmpAgent)
	require.True(t, ok)
	assert.Equal("sess-1", resumed.SessionID)
	assert.Equal("omp-cmd", resumed.Command)
	assert.Equal("anthropic/claude-sonnet-4-5", resumed.Model)
	assert.Equal(ReasoningThorough, resumed.Reasoning)
	assert.True(resumed.Agentic)
	assert.Empty(orig.SessionID)
	assert.Equal("sess-1", resumed.WithModel("other").(*OmpAgent).SessionID)
}

func TestOmpReviewContinuesSession(t *testing.T) {
	tests := []struct {
		name       string
		sameCwd    bool
		wantResume bool
	}{
		{name: "session in the run directory", sameCwd: true, wantResume: true},
		{name: "session in another directory starts fresh", sameCwd: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("PI_CODING_AGENT_DIR", root)
			workDir := t.TempDir()
			recorded := t.TempDir()
			if tt.sameCwd {
				recorded = workDir
			}
			path := writeOmpSession(t, root, "sess-1", recorded)
			mock := mockAgentCLI(t, MockCLIOpts{CaptureArgs: true, Version: ompVersionOutput, StdoutLines: strings.Split(ompReviewStream, "\n")})

			a := NewOmpAgent(mock.CmdPath).WithSessionID("sess-1")
			_, err := a.Review(t.Context(), workDir, "HEAD", "prompt", nil)
			require.NoError(t, err)

			args := readMockArgs(t, mock.ArgsFile)
			if tt.wantResume {
				assert.Equal(t, path, argAfter(args, "--resume"))
			} else {
				assert.NotContains(t, args, "--resume")
			}
			assert.NotContains(t, args, "--fork")
		})
	}
}

// A read-only review (a rebuttal assessment) must keep the session while
// dropping write tools, even for an agentic agent with unsafe agents enabled.
func TestOmpReadOnlyReviewKeepsSession(t *testing.T) {
	withUnsafeAgents(t, true)
	root := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", root)
	workDir := t.TempDir()
	path := writeOmpSession(t, root, "sess-1", workDir)
	mock := mockAgentCLI(t, MockCLIOpts{CaptureArgs: true, Version: ompVersionOutput, StdoutLines: strings.Split(ompReviewStream, "\n")})

	a := NewOmpAgent(mock.CmdPath).WithAgentic(true).(*OmpAgent).WithSessionID("sess-1")
	ro, ok := a.(ReadOnlyReviewAgent)
	require.True(t, ok)
	require.NoError(t, ro.CheckReadOnlyReview(t.Context()))
	_, err := a.Review(WithReadOnlyReview(t.Context()), workDir, "HEAD", "prompt", nil)
	require.NoError(t, err)

	args := readMockArgs(t, mock.ArgsFile)
	assert := assert.New(t)
	assert.Contains(args, "--no-tools")
	assert.Equal("read,grep,glob", argAfter(args, "--tools"))
	assert.Equal("always-ask", argAfter(args, "--approval-mode"))
	assert.Equal(path, argAfter(args, "--resume"))
	assert.NotContains(args, "yolo")
}

// A rebuttal must judge the finding in the conversation that produced it, so
// a read-only run whose session cannot be resumed fails instead of starting
// fresh; other flows start a fresh session.
func TestOmpReadOnlyReviewRequiresResumableSession(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	workDir := t.TempDir()
	mock := mockAgentCLI(t, MockCLIOpts{CaptureArgs: true, Version: ompVersionOutput, StdoutLines: strings.Split(ompReviewStream, "\n")})
	a := NewOmpAgent(mock.CmdPath).WithSessionID("missing")

	_, err := a.Review(WithReadOnlyReview(t.Context()), workDir, "HEAD", "prompt", nil)
	require.ErrorContains(t, err, "omp session cannot be resumed")
	require.ErrorContains(t, err, "not in omp's default session store")
	// The mock CLI runs once at creation; a failing rebuttal starts no review run.
	assert.NotContains(t, readMockArgs(t, mock.ArgsFile), "--mode", "omp must not start without its session")

	_, err = a.Review(t.Context(), workDir, "HEAD", "prompt", nil)
	require.NoError(t, err)
	args := readMockArgs(t, mock.ArgsFile)
	assert.Contains(t, args, "--mode")
	assert.NotContains(t, args, "--resume")
}

const (
	ompSchemaVersionOutput = "omp/19.5.1"
	ompTestSchema          = `{"type":"object","required":["verdict"],"properties":{"verdict":{"type":"string"}}}`
)

// ompYieldEvent is the event omp writes when a yield call ends; details is
// the JSON of the tool result's details. The shape is the one omp 19.5.1
// prints in a real `-p --mode json --output-schema` run, with the data cut
// down.
func ompYieldEvent(details string, isError bool) string {
	return `{"type":"tool_execution_end","toolCallId":"call-1","toolName":"yield","result":{"content":[{"type":"text","text":"Result submitted."}],"details":` +
		details + `},"isError":` + strconv.FormatBool(isError) + `}`
}

// A schema run keeps the flags of the matching review run, adds the schema as
// a file, and returns the data of the yield call that ended it. The script
// copies the schema file out because omp's launch directory, which holds it,
// is removed after the run.
func TestOmpReviewWithSchemaArgsAndResult(t *testing.T) {
	tests := []struct {
		name     string
		agentic  bool
		classify bool
	}{
		{name: "review"},
		{name: "agentic review", agentic: true},
		{name: "classify", classify: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
			dir := t.TempDir()
			argsLog := filepath.Join(dir, "args")
			schemaCopy := filepath.Join(dir, "schema")
			command := agenttest.WriteTempCommand(t, `#!/bin/sh
case "$1" in *etxtbsy*) exit 0;; --version) echo `+ompSchemaVersionOutput+`; exit 0;; esac
prev=
for arg in "$@"; do
  echo "$arg" >> '`+argsLog+`'
  [ "$prev" = --output-schema ] && cp "$arg" '`+schemaCopy+`'
  prev="$arg"
done
cat <<'EOF'
{"type":"session","version":3,"id":"omp-session-1"}
`+ompYieldEvent(`{"data":{"verdict":"pass"},"status":"success"}`, false)+`
EOF
`)
			a := NewOmpAgent(command).WithSessionID("sess-1").WithAgentic(tt.agentic).(*OmpAgent)
			var output bytes.Buffer
			var result jsontext.Value
			var err error
			if tt.classify {
				result, err = a.ClassifyWithSchema(t.Context(), dir, "HEAD", "prompt", jsontext.Value(ompTestSchema), &output)
			} else {
				result, err = a.ReviewWithSchema(t.Context(), dir, "HEAD", "prompt", jsontext.Value(ompTestSchema), &output)
			}
			require.NoError(t, err)
			assert := assert.New(t)
			assert.JSONEq(`{"verdict":"pass"}`, string(result))
			assert.Contains(output.String(), `"id":"omp-session-1"`, "the event stream still reaches the job log")
			schema, err := os.ReadFile(schemaCopy)
			require.NoError(t, err)
			assert.JSONEq(ompTestSchema, string(schema))

			data, err := os.ReadFile(argsLog)
			require.NoError(t, err)
			args := strings.Split(strings.TrimSpace(string(data)), "\n")
			assert.NotEmpty(argAfter(args, "--output-schema"))
			switch {
			case tt.classify:
				assert.Contains(args, "--no-tools")
				assert.NotContains(args, "--tools", "only the yield tool")
				assert.Contains(args, "--no-session")
				assert.NotContains(args, "--wait-async")
			case tt.agentic:
				assert.Equal("yolo", argAfter(args, "--approval-mode"))
				assert.NotContains(args, "--no-tools")
				assert.Contains(args, "--wait-async")
			default:
				assert.Equal("read,grep,glob", argAfter(args, "--tools"))
				assert.Contains(args, "--no-tools")
				assert.Equal("always-ask", argAfter(args, "--approval-mode"))
				assert.NotContains(args, "--wait-async")
			}
		})
	}
}

// A schema rebuttal runs read-only in the review's own session, as Review
// does, and fails instead of starting fresh when that session cannot be
// resumed. A classification never resumes a session.
func TestOmpSchemaRunSession(t *testing.T) {
	tests := []struct {
		name      string
		classify  bool
		sessionID string
		wantErr   string
	}{
		{name: "rebuttal resumes", sessionID: "sess-1"},
		{name: "rebuttal without its session", sessionID: "missing", wantErr: "omp session cannot be resumed"},
		{name: "classify ignores the session", classify: true, sessionID: "sess-1"},
		{name: "classify ignores a missing session", classify: true, sessionID: "missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withUnsafeAgents(t, true)
			root := t.TempDir()
			t.Setenv("PI_CODING_AGENT_DIR", root)
			workDir := t.TempDir()
			path := writeOmpSession(t, root, "sess-1", workDir)
			mock := mockAgentCLI(t, MockCLIOpts{
				CaptureArgs: true, Version: ompSchemaVersionOutput,
				StdoutLines: []string{ompYieldEvent(`{"data":{"verdict":"pass"},"status":"success"}`, false)},
			})
			a := NewOmpAgent(mock.CmdPath).WithAgentic(true).(*OmpAgent).WithSessionID(tt.sessionID).(*OmpAgent)
			ctx := WithReadOnlyReview(t.Context())
			var err error
			if tt.classify {
				_, err = a.ClassifyWithSchema(ctx, workDir, "HEAD", "prompt", jsontext.Value(ompTestSchema), nil)
			} else {
				_, err = a.ReviewWithSchema(ctx, workDir, "HEAD", "prompt", jsontext.Value(ompTestSchema), nil)
			}
			args := readMockArgs(t, mock.ArgsFile)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.NotContains(t, args, "--mode", "omp must not start without its session")
				return
			}
			require.NoError(t, err)
			assert := assert.New(t)
			assert.NotEmpty(argAfter(args, "--output-schema"))
			assert.Contains(args, "--no-tools")
			assert.NotContains(args, "yolo")
			if tt.classify {
				assert.NotContains(args, "--resume")
				assert.Contains(args, "--no-session")
				return
			}
			assert.Equal(path, argAfter(args, "--resume"))
			assert.Equal("read,grep,glob", argAfter(args, "--tools"))
		})
	}
}

// In --mode json the result is the data of the last successful yield call.
// A result sent in sections is assembled only in text mode, so a run whose
// last yield is a section or a finalize fails instead of returning a part.
func TestOmpReviewWithSchemaResult(t *testing.T) {
	complete := ompYieldEvent(`{"data":{"verdict":"pass"},"status":"success"}`, false)
	tests := []struct {
		name    string
		events  []string
		want    string
		wantErr string
	}{
		{name: "complete result", events: []string{complete}, want: `{"verdict":"pass"}`},
		{
			name: "later result replaces earlier",
			events: []string{
				ompYieldEvent(`{"data":{"verdict":"fail"},"status":"success"}`, false),
				complete,
			},
			want: `{"verdict":"pass"}`,
		},
		{
			name:   "rejected yield leaves the earlier result",
			events: []string{complete, ompYieldEvent(`{"status":"aborted"}`, true)},
			want:   `{"verdict":"pass"}`,
		},
		{
			name: "sections then finalize",
			events: []string{
				ompYieldEvent(`{"type":["verdict"],"data":"pass","status":"success"}`, false),
				ompYieldEvent(`{"type":"result","status":"success"}`, false),
			},
			wantErr: "result in sections",
		},
		{
			name: "complete result after sections",
			events: []string{
				ompYieldEvent(`{"type":["verdict"],"data":"fail","status":"success"}`, false),
				complete,
			},
			want: `{"verdict":"pass"}`,
		},
		{
			name:    "no yield",
			events:  []string{`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"stopReason":"stop"}}`},
			wantErr: "without a yield result",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := mockAgentCLI(t, MockCLIOpts{Version: ompSchemaVersionOutput, StdoutLines: tt.events})
			result, err := NewOmpAgent(mock.CmdPath).ReviewWithSchema(t.Context(), t.TempDir(), "HEAD", "prompt", jsontext.Value(ompTestSchema), nil)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(result))
		})
	}
}

// Exit status 4 means omp has no valid result, even when an earlier yield
// succeeded; omp says why on stderr.
func TestOmpReviewWithSchemaNoValidResult(t *testing.T) {
	mock := mockAgentCLI(t, MockCLIOpts{
		Version:     ompSchemaVersionOutput,
		StdoutLines: []string{ompYieldEvent(`{"data":{"verdict":"pass"},"status":"success"}`, false)},
		StderrLines: []string{"Error: the result does not match the schema"},
		ExitCode:    4,
	})
	_, err := NewOmpAgent(mock.CmdPath).ReviewWithSchema(t.Context(), t.TempDir(), "HEAD", "prompt", jsontext.Value(ompTestSchema), nil)
	require.ErrorContains(t, err, "omp ended without a valid result (exit status 4)")
	assert.Contains(t, err.Error(), "the result does not match the schema")
}

// Schema runs need --output-schema, which omp has from 19.5.1, agentic runs
// included; plain reviews keep the read-only minimum.
func TestOmpSchemaRunRequiresVersion(t *testing.T) {
	tests := []struct {
		name     string
		version  string
		agentic  bool
		classify bool
		wantErr  bool
	}{
		{name: "review on 19.5.0", version: "omp/19.5.0", wantErr: true},
		{name: "agentic review on 19.5.0", version: "omp/19.5.0", agentic: true, wantErr: true},
		{name: "classify on 19.5.0", version: "omp/19.5.0", classify: true, wantErr: true},
		{name: "review on 19.5.1", version: "omp/19.5.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := mockAgentCLI(t, MockCLIOpts{
				CaptureArgs: true, Version: tt.version,
				StdoutLines: []string{ompYieldEvent(`{"data":{"verdict":"pass"},"status":"success"}`, false)},
			})
			a := NewOmpAgent(mock.CmdPath).WithAgentic(tt.agentic).(*OmpAgent)
			var err error
			if tt.classify {
				_, err = a.ClassifyWithSchema(t.Context(), t.TempDir(), "HEAD", "prompt", jsontext.Value(ompTestSchema), nil)
			} else {
				_, err = a.ReviewWithSchema(t.Context(), t.TempDir(), "HEAD", "prompt", jsontext.Value(ompTestSchema), nil)
			}
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, `need omp 19.5.1 or later, which has --output-schema, but`)
			assert.Contains(t, err.Error(), `reports "omp/19.5.0"; upgrade omp`)
			assert.NotContains(t, readMockArgs(t, mock.ArgsFile), "--mode", "omp must not start")
		})
	}
}
