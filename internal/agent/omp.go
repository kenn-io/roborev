package agent

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"go.kenn.io/roborev/internal/agent/launch"
	"go.kenn.io/roborev/internal/procutil"
)

// ompReadOnlyTools are the built-in omp tools a non-agentic run may use. omp
// has no ls tool (read lists directories), and its find tool is a semantic
// search that calls a second model, so glob takes its place.
const ompReadOnlyTools = "read,grep,glob"

// ompReadOnlyMinVersion is the first omp release whose --no-tools limits a run
// to the tools --tools names. Earlier releases accept --no-tools but still
// add MCP, extension and custom tools, and a user's tools.approval allow rule
// lets them run under --approval-mode always-ask (omp 19.2.0 changelog,
// Breaking Changes).
const ompReadOnlyMinVersion = "19.2.0"

// ompSchemaMinVersion is the first omp release with --output-schema, which
// ends a print-mode run with a yield tool call whose data matches the schema
// (omp 19.5.1 changelog, Added).
const ompSchemaMinVersion = "19.5.1"

// ompNoResultExit is the exit status of an --output-schema run that ended
// without a valid result (omp 19.5.1 cli/output-schema.ts).
const ompNoResultExit = 4

// ompCostCapExit is the exit status of an omp print-mode run that its cost
// cap stopped (omp 19.2.1 modes/print-mode.ts).
const ompCostCapExit = 3

// ompCostCapStopped starts the error of a run that omp's cost cap stopped;
// defaultLimitRules matches it.
const ompCostCapStopped = "omp stopped at its cost cap"

// OmpAgent runs code reviews using the omp (oh-my-pi) CLI. omp is a fork of
// Pi that writes the same --mode json event stream. It is a separate agent
// because its tools, flags, exit codes and session store differ from Pi's.
type OmpAgent struct {
	Command   string
	Model     string // bare name (fuzzy match) or provider/model (exact)
	Reasoning ReasoningLevel
	Agentic   bool
	SessionID string // Existing session ID to resume
}

func NewOmpAgent(command string) *OmpAgent {
	if command == "" {
		command = "omp"
	}
	return &OmpAgent{Command: command, Reasoning: ReasoningStandard}
}

func (a *OmpAgent) WithSessionID(sessionID string) Agent {
	return cloneAgent(a, func(c *OmpAgent) { c.SessionID = sessionID })
}

// SessionCLI lets the worker replace the queued session id with the one omp
// reports when it starts a fresh session (see ompSessionFile), and keeps
// sessions apart by CLI as for Gemini.
func (a *OmpAgent) SessionCLI() string { return "omp" }

func (a *OmpAgent) Name() string        { return "omp" }
func (a *OmpAgent) CommandName() string { return a.Command }

func (a *OmpAgent) WithReasoning(level ReasoningLevel) Agent {
	return cloneAgent(a, func(c *OmpAgent) { c.Reasoning = level })
}

func (a *OmpAgent) WithAgentic(agentic bool) Agent {
	return cloneAgent(a, func(c *OmpAgent) { c.Agentic = agentic })
}

func (a *OmpAgent) WithModel(model string) Agent {
	if model == "" {
		return a
	}
	return cloneAgent(a, func(c *OmpAgent) { c.Model = model })
}

func (a *OmpAgent) WithCommand(command string) Agent {
	return cloneAgent(a, func(c *OmpAgent) { c.Command = command })
}

// buildArgs returns the flags for one print-mode run. Non-agentic runs name
// their tools with --tools, and --no-tools keeps MCP, extension, custom and
// memory tools out and stops extensions and LSP from loading.
// --approval-mode always-ask also refuses any tool call that needs approval,
// such as a read of an ssh:// path, since print mode has nobody to answer the
// prompt. Agentic runs use omp's default tools in yolo mode, whatever approval
// mode the user's settings choose; per-tool deny rules and restricted folders
// in those settings still apply.
func (a *OmpAgent) buildArgs(agentic bool) []string {
	args := []string{"-p", "--mode", "json"}
	if agentic {
		args = append(args, "--approval-mode", "yolo")
	} else {
		args = append(args, "--tools", ompReadOnlyTools, "--no-tools", "--approval-mode", "always-ask")
	}
	return a.appendModelArgs(args)
}

// classifyArgs returns the flags for a classification turn: --no-tools
// without --tools leaves only the yield tool that --output-schema adds, and
// the turn saves no session.
func (a *OmpAgent) classifyArgs() []string {
	return a.appendModelArgs([]string{"-p", "--mode", "json", "--no-tools", "--approval-mode", "always-ask", "--no-session"})
}

func (a *OmpAgent) appendModelArgs(args []string) []string {
	if a.Model != "" {
		args = append(args, "--model", a.Model)
	}
	if level := reasoningEffort(a.Reasoning); level != "" {
		args = append(args, "--thinking", level)
	}
	return args
}

func (a *OmpAgent) CommandLine() string {
	return a.Command + " " + strings.Join(a.buildArgs(a.Agentic || AllowUnsafeAgents()), " ")
}

func (a *OmpAgent) PlanningCommandLine() string {
	return a.Command + " " + strings.Join(a.buildArgs(false), " ")
}

// ompSessionFile returns the path of session sessionID in omp's default
// session store when a run in workDir can resume it, and otherwise an error
// saying why not; Review passes the path as --resume and turns the error into
// a fresh session, or a failure for read-only (rebuttal) runs. omp resumes in
// the directory recorded in the session and ignores --cwd, so the file's
// header cwd must be workDir (after resolving symlinks); a session recorded in
// another checkout would make omp work in the wrong directory. Such a session
// starts fresh rather than forking into workDir, because a fork copies the
// earlier conversation, and its cost, into the new session. An id with no file
// here also starts fresh: the session may live in another omp store (a profile
// or PI_CONFIG_DIR). The path, not the id, is passed so omp opens exactly the
// file checked here; omp treats an argument containing a path separator as a
// path.
func ompSessionFile(sessionID, workDir string) (string, error) {
	return ompSessionFileForEnv(context.Background(), sessionID, workDir)
}

func ompSessionFileForEnv(ctx context.Context, sessionID, workDir string) (string, error) {
	matches, err := filepath.Glob(filepath.Join(ompDataDirForEnv(ctx), "sessions", "*", "*_"+sessionID+".jsonl"))
	if err != nil || len(matches) == 0 {
		return "", errors.New("the session is not in omp's default session store")
	}
	id, cwd := ompSessionHeader(matches[0])
	switch {
	case id != sessionID:
		return "", errors.New("the session file has no matching session header")
	case cwd == "":
		return "", errors.New("the session header records no directory")
	case resolveOmpDir(cwd) != resolveOmpDir(workDir):
		return "", errors.New("the session was recorded in another directory")
	}
	return matches[0], nil
}

// CheckSessionResume reports why a run in dir cannot resume sessionID, or nil
// when it can.
func (a *OmpAgent) CheckSessionResume(sessionID, dir string) error {
	workDir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("resolve omp working directory: %w", err)
	}
	_, err = ompSessionFile(sessionID, workDir)
	return err
}

// resolveOmpDir returns dir with symlinks resolved, or cleaned when they
// cannot be.
func resolveOmpDir(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return filepath.Clean(dir)
}

// ompDataDirForEnv is the directory holding the sessions directory of omp's
// default profile under the effective agent environment: PI_CODING_AGENT_DIR
// when allowlisted and set, otherwise $XDG_DATA_HOME/omp on Linux and macOS
// once that directory exists (omp config migrate moves the data there),
// otherwise ~/.omp/agent (omp 19.4.6 packages/utils/src/dirs.ts, DirResolver).
func ompDataDirForEnv(ctx context.Context) string {
	if dir := launch.EnvValue(ctx, "PI_CODING_AGENT_DIR"); dir != "" {
		return dir
	}
	if xdg := launch.EnvValue(ctx, "XDG_DATA_HOME"); xdg != "" && (runtime.GOOS == "linux" || runtime.GOOS == "darwin") {
		if _, err := os.Stat(filepath.Join(xdg, "omp")); err == nil {
			return filepath.Join(xdg, "omp")
		}
	}
	return filepath.Join(launch.EffectiveHomeDir(ctx), ".omp", "agent")
}

// ompSessionHeader returns the id and directory recorded in the session
// header of an omp session file, or empty strings when the file has none. The
// header is the first line of type "session"; a title line may precede it.
func ompSessionHeader(path string) (id, cwd string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for {
		line, readErr := r.ReadBytes('\n')
		var header struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Cwd  string `json:"cwd"`
		}
		if json.Unmarshal(line, &header) == nil && header.Type == "session" {
			return header.ID, header.Cwd
		}
		if readErr != nil {
			return "", ""
		}
	}
}

func (a *OmpAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	result, _, err := a.run(ctx, repoPath, prompt, nil, false, output)
	if err != nil {
		return "", err
	}
	if result.ParseErr != nil {
		return result.Result, result.ParseErr
	}
	if result.Result == "" {
		return "No review output generated", nil
	}
	return result.Result, nil
}

// ReviewWithSchema runs a review with omp's --output-schema and returns the
// data of the yield call that ended it. It uses Review's tools, session and
// agentic settings.
func (a *OmpAgent) ReviewWithSchema(
	ctx context.Context,
	repoPath, gitRef, prompt string,
	schema jsontext.Value,
	out io.Writer,
) (jsontext.Value, error) {
	return a.runSchema(ctx, repoPath, prompt, schema, false, out)
}

// ClassifyWithSchema runs one omp turn whose only tool is yield and returns
// the data of the yield call that ended it.
func (a *OmpAgent) ClassifyWithSchema(
	ctx context.Context,
	repoPath, gitRef, prompt string,
	schema jsontext.Value,
	out io.Writer,
) (jsontext.Value, error) {
	return a.runSchema(ctx, repoPath, prompt, schema, true, out)
}

func (a *OmpAgent) runSchema(ctx context.Context, repoPath, prompt string, schema jsontext.Value, classify bool, out io.Writer) (jsontext.Value, error) {
	result, stream, err := a.run(ctx, repoPath, prompt, schema, classify, out)
	if err != nil {
		return nil, err
	}
	if result.ParseErr != nil {
		return nil, result.ParseErr
	}
	switch {
	case stream.Sectioned:
		// --mode json prints each yield call but not the result omp
		// assembles from sections; only text mode prints that.
		return nil, errors.New("omp returned its result in sections, which its JSON event stream does not assemble")
	case stream.Result == nil:
		return nil, errors.New("omp ended without a yield result")
	}
	return stream.Result, nil
}

// run starts one omp print-mode run in repoPath. A non-nil schema adds
// --output-schema; classify runs a turn with no tools apart from yield and no
// session.
func (a *OmpAgent) run(ctx context.Context, repoPath, prompt string, schema jsontext.Value, classify bool, output io.Writer) (launch.StreamingCLIResult, ompStream, error) {
	var stream ompStream
	// omp has no mode that ignores project configuration: it reads the
	// checkout's SYSTEM.md, which replaces its system prompt, and merges its
	// .omp/config.yml.
	if launch.UntrustedCheckout(ctx) {
		return launch.StreamingCLIResult{}, stream, errors.New("omp cannot review an untrusted checkout: it has no mode that ignores project configuration")
	}
	// --cwd is resolved against the launch directory, so it gets an absolute
	// path.
	workDir, err := filepath.Abs(repoPath)
	if err != nil {
		return launch.StreamingCLIResult{}, stream, fmt.Errorf("resolve omp working directory: %w", err)
	}
	var resumeArgs []string
	if a.SessionID != "" && !classify {
		sessionPath, reason := ompSessionFileForEnv(ctx, a.SessionID, workDir)
		if reason == nil {
			resumeArgs = []string{"--resume", sessionPath}
		} else if planningReadOnly(ctx) {
			// Only rebuttal assessments run read-only with a session id
			// (planning clears it), and a fresh session would judge a
			// finding it never produced.
			return launch.StreamingCLIResult{}, stream, fmt.Errorf("omp session cannot be resumed (%w); a rebuttal needs the original review conversation", reason)
		}
	}
	command := a.Command
	if !filepath.IsAbs(command) && strings.ContainsAny(command, `/\`) {
		absCmd, err := filepath.Abs(command)
		if err != nil {
			return launch.StreamingCLIResult{}, stream, fmt.Errorf("resolve omp command: %w", err)
		}
		command = absCmd
	}
	// omp loads the .env in the directory it starts in (omp 19.2.1
	// packages/utils/src/env.ts), before --cwd moves it into the repository.
	// That file can set provider base URLs and keys, so omp starts in a
	// directory of its own, which holds at most the output schema.
	launchDir, err := os.MkdirTemp("", "roborev-omp-")
	if err != nil {
		return launch.StreamingCLIResult{}, stream, fmt.Errorf("create omp launch directory: %w", err)
	}
	defer os.RemoveAll(launchDir)
	agentic := !classify && effectiveAgentic(ctx, a.Agentic)
	switch {
	case schema != nil:
		if err := ompCheckVersion(ctx, command, launchDir, ompSchemaMinVersion,
			"schema-constrained omp runs need omp "+ompSchemaMinVersion+" or later, which has --output-schema"); err != nil {
			return launch.StreamingCLIResult{}, stream, err
		}
	case !agentic:
		if err := ompCheckVersion(ctx, command, launchDir, ompReadOnlyMinVersion,
			"omp reviews need omp "+ompReadOnlyMinVersion+" or later, which limits a run to read-only tools"); err != nil {
			return launch.StreamingCLIResult{}, stream, err
		}
	}
	// omp reads a non-TTY stdin as prompt text, so the prompt goes in a file
	// and stdin stays empty.
	promptPath, cleanup, err := createPromptFile("omp", prompt)
	if err != nil {
		return launch.StreamingCLIResult{}, stream, err
	}
	defer cleanup()
	var args []string
	if classify {
		args = a.classifyArgs()
	} else {
		args = append(a.buildArgs(agentic), resumeArgs...)
	}
	if schema != nil {
		// A file keeps a large schema out of argv. omp reads a value that does
		// not start with "{" as a path.
		schemaPath := filepath.Join(launchDir, "output-schema.json")
		if err := os.WriteFile(schemaPath, schema, 0o600); err != nil {
			return launch.StreamingCLIResult{}, stream, fmt.Errorf("write omp output schema: %w", err)
		}
		args = append(args, "--output-schema", schemaPath)
		if agentic {
			// An agentic run can leave managed background work running, such
			// as a background task subagent. With async.printWake off, omp
			// exits 4 there (omp 19.5.1 modes/print-mode.ts). --wait-async
			// makes omp wait for that work, and also for background shell
			// jobs with a finite timeout, which it otherwise only watches
			// (omp 19.5.1 main.ts waitShellJobs). The job timeout bounds the
			// wait.
			args = append(args, "--wait-async")
		}
	}
	instruction := "Please follow the instructions in the attached file to review the code."
	if classify {
		instruction = "Please follow the instructions in the attached file."
	}
	args = append(args, "--cwd", workDir, "@"+promptPath, instruction)

	result, err := launch.RunStreamingCLI(ctx, launch.StreamingCLISpec{
		Name: "omp", Command: command, Args: args,
		Dir: launchDir, Output: output, StreamStderr: true, DrainStdout: true,
		Parse: func(r io.Reader, sw *launch.SyncWriter) (string, error) {
			if err := scanStreamJSONLines(r, sw, stream.observe); err != nil {
				return stream.Text, fmt.Errorf("read omp stream: %w", err)
			}
			return stream.Text, nil
		},
	})
	if err != nil {
		return result, stream, err
	}
	return result, stream, ompRunError(result, stream)
}

// ompRunError reports why an omp run failed. JSON mode writes the provider's
// message and the reason for a stop only to the event stream.
func ompRunError(result launch.StreamingCLIResult, stream ompStream) error {
	var reason string
	if stream.StopReason != "" {
		reason = ": " + stream.StopReason
	}
	exitErr, exited := errors.AsType[*exec.ExitError](result.WaitErr)
	switch {
	case exited && exitErr.ExitCode() == ompCostCapExit:
		// The cost cap's exit status outranks a provider error earlier in the
		// stream. A retry can spend up to the cap again, so the error must
		// classify as permanent.
		return fmt.Errorf("%s (%w)%s\nstderr: %s", ompCostCapStopped, result.WaitErr, reason, result.Stderr)
	case stream.Error != "":
		return fmt.Errorf("omp provider error: %s", stream.Error)
	case exited && exitErr.ExitCode() == ompNoResultExit:
		// omp writes why to stderr: no yield call in time, a yield with an
		// error, or a result that fails the schema.
		return fmt.Errorf("omp ended without a valid result (%w)%s\nstderr: %s", result.WaitErr, reason, result.Stderr)
	case result.WaitErr == nil:
		return nil
	case reason != "":
		return fmt.Errorf("omp failed: %w%s\nstderr: %s", result.WaitErr, reason, result.Stderr)
	default:
		return launch.FormatStreamingCLIWaitError("omp", result, result.Stderr)
	}
}

// ompStream is what an omp --mode json event stream reports: Pi's events, why
// omp stopped a run early, and the result of an --output-schema run.
type ompStream struct {
	piStream
	StopReason string
	// Result is the data of the last successful yield call. Sectioned
	// reports that the last one was a section or a data-less finalize
	// instead, whose assembled result the stream does not carry.
	Result    jsontext.Value
	Sectioned bool
}

func (s *ompStream) observe(line string) error {
	s.observeStopReason(line)
	s.observeYield(line)
	return s.piStream.observe(line)
}

// observeYield records the outcome of each successful yield call. A later
// successful yield replaces an earlier one (omp 19.5.1 docs/cli-reference.md,
// "Structured output").
func (s *ompStream) observeYield(line string) {
	if !strings.Contains(line, `"tool_execution_end"`) || !strings.Contains(line, `"yield"`) {
		return
	}
	var ev struct {
		Type     string `json:"type"`
		ToolName string `json:"toolName"`
		IsError  bool   `json:"isError"`
		Result   struct {
			Details struct {
				Status string         `json:"status"`
				Type   jsontext.Value `json:"type"`
				Data   jsontext.Value `json:"data"`
			} `json:"details"`
		} `json:"result"`
	}
	if json.Unmarshal([]byte(line), &ev) != nil || ev.Type != "tool_execution_end" ||
		ev.ToolName != "yield" || ev.IsError || ev.Result.Details.Status != "success" {
		return
	}
	details := ev.Result.Details
	if len(details.Data) == 0 || details.Type.Kind() == '[' {
		s.Result, s.Sectioned = nil, true
		return
	}
	s.Result, s.Sectioned = details.Data, false
}

// observeStopReason records the cost gate's refusal or an aborted assistant
// message's error, and clears a prior stop reason once a later assistant
// message completes without aborting.
func (s *ompStream) observeStopReason(line string) {
	if !strings.Contains(line, `"cost-gate"`) && !strings.Contains(line, `"message_end"`) {
		return
	}
	var ev struct {
		Type    string         `json:"type"`
		Level   string         `json:"level"`
		Source  string         `json:"source"`
		Message jsontext.Value `json:"message"`
	}
	if json.Unmarshal([]byte(line), &ev) != nil {
		return
	}
	switch ev.Type {
	case "notice":
		var message string
		if ev.Level == "error" && ev.Source == "cost-gate" && json.Unmarshal(ev.Message, &message) == nil {
			if reason := strings.TrimSpace(message); reason != "" {
				s.StopReason = reason
			}
		}
	case "message_end":
		var message struct {
			Role         string `json:"role"`
			StopReason   string `json:"stopReason"`
			ErrorMessage string `json:"errorMessage"`
		}
		if json.Unmarshal(ev.Message, &message) == nil && message.Role == "assistant" {
			if message.StopReason == "aborted" {
				if reason := strings.TrimSpace(message.ErrorMessage); reason != "" {
					s.StopReason = reason
				}
			} else {
				s.StopReason = ""
			}
		}
	}
}

// ompCheckVersion returns an error unless command is omp minVersion or later;
// need says what the run needs that version for. omp prints its version as
// "omp/19.2.1". The probe runs before every run that needs it, not from a
// cache keyed on the command file: a wrapper script or a version manager shim
// can switch the omp behind an unchanged file, or pick a version by
// directory. It starts in launchDir with the run's environment, so it
// resolves the same omp as the run.
func ompCheckVersion(ctx context.Context, command, launchDir, minVersion, need string) error {
	cmd := procutil.CommandContext(ctx, command, "--version")
	cmd.Dir = launchDir
	launch.ConfigureSubprocess(ctx, cmd)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("check omp version: %w", procutil.WithStderr(err))
	}
	version := strings.TrimSpace(string(out))
	if !versionAtLeast(strings.ReplaceAll(version, "/", " "), minVersion) {
		return fmt.Errorf("%s, but %q reports %q; upgrade omp", need, command, version)
	}
	return nil
}

func init() { Register(NewOmpAgent("")) }

var (
	_ StructuredReviewAgent = (*OmpAgent)(nil)
	_ SchemaAgent           = (*OmpAgent)(nil)
)
