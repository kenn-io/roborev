package workerpool

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	gitcmd "go.kenn.io/kit/git/cmd"
	"go.kenn.io/kit/pathenv"
	"go.kenn.io/kit/pathresolve"
	"golang.org/x/sync/errgroup"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/daemon/checkouts"
	"go.kenn.io/roborev/internal/daemon/cicheck"
	"go.kenn.io/roborev/internal/daemon/events"
	"go.kenn.io/roborev/internal/daemon/joblog"
	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/daemonapi"
	gitpkg "go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/proctrack"
	reviewpkg "go.kenn.io/roborev/internal/review"
	"go.kenn.io/roborev/internal/sandbox"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
	"go.kenn.io/roborev/internal/tokens"
	"go.kenn.io/roborev/pkg/structuredreview"
)

var ciCheckSchema = jsontext.Value(`{"type":"object","additionalProperties":false,"required":["verdicts"],"properties":{"verdicts":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["finding","keep","evidence","reason"],"properties":{"finding":{"type":"integer"},"keep":{"type":"boolean"},"evidence":{"type":"string"},"reason":{"type":"string"}}}}}}`)

const ciCheckPrompt = `An automated reviewer posted the findings in ../findings.md on this project's pull request for its maintainers to review before merging. You are its last step before the comment posts: keep each finding only if it holds up. The worktree you're in is the PR head; %s is its frozen base commit.

Check only these findings, by their numbers in that file: %s. Other sessions check any others.

Work in a scratch copy (cp -a . ../check-%d-$$). Leave this worktree unchanged.

For each finding:
1. Make it fail. Write a test or command that shows the failure, starting from a state the product, its users, or an outside system can create: a file a user imports, a config value they type, and a server's reply all count. For an order of events, force that order. For a security control such as authentication, permissions, path or input validation, or secret handling, write a regression test in the project's test style that feeds the named input to its code and asserts the safe behavior, such as rejecting the request, refusing the path, or keeping the secret out of output. The test should fail on the head if the control is missing. Do not use exploit payloads, scanning, or access outside the scratch copy.
2. Keep it if it fails that way and either a user on a normal workflow hits it, or the harm is lost data, a silently saved wrong result, or a security hole. Keep a finding about the project's own tests or CI when a test can't catch the bug it exists for and the fix is small.
3. Drop it if it doesn't fail, if nothing but a hand-built state reaches it, or if only rare timing or unusual input reaches it and the fix would add new machinery. Count everyone the failure reaches: in a library, a rare input in one consumer is still a broken build or wrong result in every repo that uses it. A bug that predates this PR still counts when the PR's code runs into it. Keep a finding that a test is redundant or tests code the project doesn't own only when no change to the project's code fails that test alone.

If the sandbox stops a finding from running, or the code it needs can't build or run here, keep it, unless it asks to remove a test.
Return a JSON object with verdicts: [{"finding": 1, "keep": true, "evidence": "the command and its output, or what refutes it", "reason": "one sentence"}].
Work alone: no sub-agents or background jobs.`

func (wp *WorkerPool) checkAndCompleteSynthesis(ctx context.Context, workerID string, job *storage.ReviewJob, res synthesisResult, doc structuredreview.Document, check *reviewplan.CiCheckConfig) {
	res, ran := wp.checkSynthesis(ctx, job, res, doc, check)
	if ran && errors.Is(ctx.Err(), context.Canceled) {
		wp.HandleUpdateInterruption(ctx, workerID, job)
		return
	}
	wp.completeSynthesisContext(workerID, job, res)
}

func (wp *WorkerPool) checkSynthesis(ctx context.Context, job *storage.ReviewJob, res synthesisResult, doc structuredreview.Document, check *reviewplan.CiCheckConfig) (synthesisResult, bool) {
	if check != nil && !doc.Passed(job.MinSeverity) {
		jobLog := joblog.NewAppendingJobLogWriter(job.ID)
		defer jobLog.Close()
		// Persist readable checker output because the job log keeps the synthesis provider.
		outputWriter := wp.outputBuffers.Writer(job.ID, func(line string) *daemonapi.OutputLine {
			normalized := joblog.NormalizeCodexOutput(line)
			if normalized != nil {
				fmt.Fprintln(jobLog, normalized.Text)
			}
			return normalized
		})
		defer outputWriter.Flush()
		var env []string
		if wp.CiGitEnv != nil {
			if panel, err := cistore.GetCIPanelBySynthesisJobID(wp.db, job.ID); err == nil && panel != nil {
				env = wp.CiGitEnv(panel.GithubRepo)
			} else if review, err := cistore.GetCIBranchReviewBySynthesisJobID(ctx, wp.db, job.ID); err == nil {
				env = wp.CiGitEnv(review.GithubRepo)
			}
		}
		checker := wp.CiCheck
		if checker == nil {
			checker = wp.runCICheck
		}
		capture := tokens.NewCodexUsageCaptureWriter()
		// The checker runs in its own phase: a memory breach there stops and
		// cancels only the checker, so the finished review is still completed.
		checkCtx, checkScope := proctrack.OpenScope(ctx)
		checked, checkErr := checker(checkCtx, job, *check, doc, env, io.MultiWriter(outputWriter, capture))
		// Close first: a sample taken while the checker's processes were
		// exiting can still record a breach. A breach discards the checker's
		// verdicts even if it returned them, so the review keeps one outcome.
		if err := checkScope.Close(); err != nil {
			log.Printf("CI checker for job %d: %v", job.ID, err)
		}
		if b := checkScope.Breach(); b != nil {
			checkErr = b
		}
		capture.Flush()
		res.checkerUsage = capture.Usage()
		if res.checkerUsage != nil {
			// The checker's disposable CODEX_HOME cannot supply provider costs.
			res.checkerUsage.ThreadID = ""
			res.checkerUsage.ProviderSessionIDs = nil
			res.checkerUsage.ExpectedProviderSessions = 0
		}
		if checkErr != nil {
			fmt.Fprintf(outputWriter, "CI checker failed; keeping original review: %v\n", checkErr)
			checked = doc
			checked.Check = &structuredreview.Check{Status: structuredreview.CheckFailed}
		} else if len(checked.Findings) < len(doc.Findings) {
			// Dropping a finding replaced the summary, which named failed reviewers.
			annotateLocalPanelOutcome(job, &checked, res.outcome)
			checked.Verdict = map[bool]string{true: structuredreview.VerdictPass, false: structuredreview.VerdictFail}[reviewpkg.SynthesisVerdict(checked, job.MinSeverity).Passed()]
		}
		if reflect.DeepEqual(checked.Findings, doc.Findings) {
			// Only the check record changed, so keep the review's rendering and verdict.
			if raw, err := json.Marshal(checked); err == nil {
				res.review.StructuredOutput = raw
			}
		} else if result, err := synthesisDocumentResult(job, checked); err == nil {
			result.Agent = res.review.Agent
			res.review = result
		}
		return res, true
	}
	return res, false
}

func (wp *WorkerPool) ciCheckSandbox(job *storage.ReviewJob, sandboxJob sandbox.Job) *agent.CodexSandbox {
	label := job.CheckLogLabel
	if label == "" {
		label = fmt.Sprintf("job-%d", job.ID)
	}
	return &agent.CodexSandbox{Job: sandboxJob, Upstream: wp.ciCheckUpstream, LogDir: wp.CfgGetter.Config().CI.CheckLogDir, Label: label}
}

// runCICheck owns the disposable checkout and every process used by the checker.
func (wp *WorkerPool) runCICheck(ctx context.Context, job *storage.ReviewJob, cfg reviewplan.CiCheckConfig, doc structuredreview.Document, gitEnv []string, out io.Writer) (structuredreview.Document, error) {
	baseAgent, err := agent.GetAvailableExactWithConfigFromConfig(nil, "codex", wp.CfgGetter.Config())
	if err != nil {
		return structuredreview.Document{}, fmt.Errorf("get checker codex: %w", err)
	}
	codex, ok := baseAgent.(*agent.CodexAgent)
	if !ok {
		return structuredreview.Document{}, fmt.Errorf("checker requires Codex, got %T", baseAgent)
	}
	run, err := wp.prepareCICheck(ctx, job, codex.Command, gitEnv, out)
	if err != nil {
		return structuredreview.Document{}, err
	}
	defer run.cleanup()
	if err := os.WriteFile(filepath.Join(run.Job.WorkDir, "findings.md"), []byte(doc.Markdown(job.MinSeverity)), 0o600); err != nil {
		return structuredreview.Document{}, err
	}
	a := codex.WithSandbox(wp.ciCheckSandbox(job, run.Job))
	a.Command = run.Command
	a.Model = cfg.Model
	a.Reasoning = agent.ParseReasoningLevel(cfg.Reasoning)
	base, _, isRange := gitpkg.ParseRange(job.GitRef)
	if !isRange {
		// A supplied panel can review one commit, which names no base.
		if base, err = gitpkg.CommitBaseCtx(ctx, job.RepoPath, job.GitRef); err != nil {
			return structuredreview.Document{}, err
		}
	}
	current, err := wp.db.GetJobByID(job.ID)
	if err != nil {
		return structuredreview.Document{}, err
	}
	// An earlier synthesis invocation already recorded its command line.
	if current.CommandLine == "" {
		wp.markAgentInvoked(job.WorkerID, job, a)
	}
	// Label and rewrite read a clean clone, because the checker can change its own.
	var source string
	var sourceErr error
	sourceReady := make(chan struct{})
	go func() {
		defer close(sourceReady)
		if cfg.Label != nil || cfg.Rewrite {
			source, sourceErr = cloneCICheckRepo(ctx, run.checkout, filepath.Join(filepath.Dir(run.Job.WorkDir), "source"))
		}
	}()
	// The clone must stop writing before cleanup removes the checkout.
	defer func() { <-sourceReady }()
	raw, err := checkFindingGroups(ctx, len(doc.Findings), out, func(ctx context.Context, group int, findings string, out io.Writer) (jsontext.Value, error) {
		return wp.runCheckerCall(ctx, job, cfg, out, func(out io.Writer) (jsontext.Value, error) {
			return a.ReviewWithSchema(ctx, run.Repo, job.GitRef, fmt.Sprintf(ciCheckPrompt, base, findings, group), ciCheckSchema, out)
		})
	})
	if err != nil {
		return structuredreview.Document{}, fmt.Errorf("run CI checker: %w", err)
	}
	checked, err := ApplyCICheck(doc, raw, out)
	if err != nil {
		return doc, err
	}
	// Each optional step gets its own working directory and memory scope.
	step := func(name, model, reasoning string, process func(ciAsk) (structuredreview.Document, error)) {
		stepCtx, scope := proctrack.OpenScope(ctx)
		var stepAgent *agent.CodexAgent
		phase := 0
		result, err := process(func(text string, schema jsontext.Value) (jsontext.Value, error) {
			// The rewrite may select no findings.
			if phase == 0 {
				root := filepath.Dir(run.Job.WorkDir)
				stepJob := run.Job
				stepJob.WorkDir = filepath.Join(root, name)
				stepJob.Env = append(slices.Clone(run.Job.Env), "TMPDIR="+stepJob.WorkDir, "GOCACHE="+filepath.Join(stepJob.WorkDir, "gocache"), "MISE_STATE_DIR="+filepath.Join(stepJob.WorkDir, "mise-state"), "MISE_SYSTEM_DIR="+filepath.Join(stepJob.WorkDir, "mise-system"))
				<-sourceReady
				if sourceErr != nil {
					return nil, sourceErr
				}
				if err := os.Mkdir(stepJob.WorkDir, 0o700); err != nil {
					return nil, err
				}
				stepJob.ReadPaths = append(slices.Clone(run.Job.ReadPaths), source)
				stepAgent = a.WithSandbox(wp.ciCheckSandbox(job, stepJob))
				stepAgent.Model = model
				stepAgent.Reasoning = agent.ParseReasoningLevel(reasoning)
			}
			phase++
			fmt.Fprintf(out, "CI %s phase %d\n", name, phase)
			return wp.runCheckerCall(stepCtx, job, reviewplan.CiCheckConfig{Model: model, Reasoning: reasoning}, out, func(out io.Writer) (jsontext.Value, error) {
				return stepAgent.ReviewWithSchema(stepCtx, source, job.GitRef, text, schema, out)
			})
		})
		if closeErr := scope.Close(); closeErr != nil {
			log.Printf("CI %s for job %d: %v", name, job.ID, closeErr)
		}
		if b := scope.Breach(); b != nil {
			err = b
		}
		if err != nil {
			fmt.Fprintf(out, "CI %s failed; keeping checked review: %v\n", name, err)
			return
		}
		checked = result
	}
	if cfg.Label != nil && len(checked.Findings) > 0 {
		step("label", cfg.Label.Model, cfg.Label.Reasoning, func(ask ciAsk) (structuredreview.Document, error) {
			return labelCIFindings(checked, base, out, ask)
		})
	}
	if cfg.Rewrite {
		step("rewrite", cfg.Model, cfg.Reasoning, func(ask ciAsk) (structuredreview.Document, error) {
			return cicheck.RewriteCIFindings(checked, job.MinSeverity, cfg.PullRequest, ask)
		})
	}
	return checked, nil
}

const (
	ciCheckFindingsPerSession = 3
	ciCheckMaxSessions        = 4
)

// checkFindingGroups splits findings between checker sessions that run at the
// same time and returns their verdicts as one response. A session's verdicts
// count only for the findings it was given. One failed session fails the check.
func checkFindingGroups(ctx context.Context, findings int, out io.Writer,
	check func(ctx context.Context, group int, findings string, out io.Writer) (jsontext.Value, error),
) (jsontext.Value, error) {
	sessions := min((findings+ciCheckFindingsPerSession-1)/ciCheckFindingsPerSession, ciCheckMaxSessions)
	type verdict struct {
		Finding  int    `json:"finding"`
		Keep     *bool  `json:"keep"`
		Evidence string `json:"evidence"`
		Reason   string `json:"reason"`
	}
	type response struct {
		Verdicts []verdict `json:"verdicts"`
	}
	responses := make([]response, sessions)
	var outMu sync.Mutex
	group, ctx := errgroup.WithContext(ctx)
	for session := range sessions {
		group.Go(func() error {
			var numbers []string
			for finding := session + 1; finding <= findings; finding += sessions {
				numbers = append(numbers, strconv.Itoa(finding))
			}
			// Usage is read from the log by position, so sessions must not interleave there.
			sessionOut := out
			if sessions > 1 {
				var log bytes.Buffer
				sessionOut = &log
				defer func() {
					outMu.Lock()
					defer outMu.Unlock()
					_, _ = out.Write(log.Bytes())
				}()
			}
			raw, err := check(ctx, session+1, strings.Join(numbers, ", "), sessionOut)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(raw, &responses[session]); err != nil {
				return fmt.Errorf("decode checker verdicts: %w", err)
			}
			responses[session].Verdicts = slices.DeleteFunc(responses[session].Verdicts, func(v verdict) bool {
				return !slices.Contains(numbers, strconv.Itoa(v.Finding))
			})
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	var merged response
	for _, r := range responses {
		merged.Verdicts = append(merged.Verdicts, r.Verdicts...)
	}
	return json.Marshal(merged)
}

// runCheckerCall makes one check, label, or rewrite call. A supplied panel reports
// every model call its jobs make, so the call gets its own invocation record,
// even when it fails and the review keeps its earlier findings.
func (wp *WorkerPool) runCheckerCall(ctx context.Context, job *storage.ReviewJob, cfg reviewplan.CiCheckConfig, out io.Writer,
	call func(io.Writer) (jsontext.Value, error),
) (jsontext.Value, error) {
	if !events.HasSuppliedReviewSettings(job) {
		return call(out)
	}
	checkerJob := *job
	checkerJob.Model, checkerJob.Provider, checkerJob.Reasoning = cfg.Model, "", cfg.Reasoning
	var record storage.ReviewInvocation
	var err error
	skipped := wp.runAttemptTransition(job.WorkerID, job, func() {
		record, err = wp.db.BeginReviewInvocation(ctx, &checkerJob, "codex")
	})
	if err != nil {
		return nil, fmt.Errorf("record checker invocation: %w", err)
	}
	if skipped || record.ID == 0 {
		// The attempt already ended, so the call must not start.
		return nil, context.Canceled
	}
	var emitted invocationOutput
	raw, err := call(io.MultiWriter(&emitted, out))
	// The checker's session lives in a disposable CODEX_HOME, so none is kept.
	result := reviewpkg.ReviewResult{Output: string(raw), RawOutput: string(raw)}
	if recordErr := wp.finishReviewInvocation(ctx, record, result, err, "", emitted.String()); recordErr != nil {
		return nil, fmt.Errorf("record checker invocation outcome: %w", recordErr)
	}
	return raw, err
}

type ciAsk func(string, jsontext.Value) (jsontext.Value, error)

type ciCheckRun struct {
	Command  string
	Repo     string
	Job      sandbox.Job
	checkout string
	cleanup  func()
}

// prepareCICheck checks out the committed input before warming can update metadata.
// Its caller owns both checkouts until cleanup returns.
func (wp *WorkerPool) prepareCICheck(ctx context.Context, job *storage.ReviewJob, command string, gitEnv []string, out io.Writer) (run ciCheckRun, err error) {
	command, codexPath, err := cicheck.ResolveCICheckCodex(ctx, "/", command)
	if err != nil {
		return
	}
	checkout, closeCheckout, err := wp.createExactCheckout(ctx, "ci-checker", job, gitcmd.Runner{})
	if err != nil {
		return
	}
	run.checkout = checkout
	run.cleanup = ciCheckCleanup(checkout, closeCheckout)
	defer func() {
		if err != nil {
			run.cleanup()
		}
	}()
	// Startup recovery owns the warming checkout and everything beneath it,
	// including the checker checkout, caches, and scratch files.
	root, err := os.MkdirTemp(checkout, "roborev-ci-check-*")
	if err != nil {
		return
	}
	run.Command = command
	readPaths := []string{codexPath}
	miseRoots, miseBins, miseData := ciCheckMisePaths(ctx, out)
	readPaths = append(readPaths, miseRoots...)
	toolPath := ciSandboxToolPath(miseBins)
	run.Job.WorkDir = filepath.Join(root, "work")
	if run.Repo, err = cloneCICheckRepo(ctx, checkout, run.Job.WorkDir); err != nil {
		return
	}
	var goPaths []string
	goPaths, err = warmGoModules(ctx, checkout, gitEnv, out)
	if err != nil {
		return
	}
	readPaths = append(readPaths, goPaths...)
	pythonBin := cicheck.PrepareCICheckPackages(ctx, run.Repo, root, toolPath, gitEnv, out)
	if err = validateCICheckReadPaths(readPaths); err != nil {
		return
	}
	// Keep plugin socket names within Linux's 107-byte pathname capacity.
	// /tmp stays short independently of host TMPDIR; recovery owns the linked contents.
	tmpAlias, err := os.MkdirTemp("/tmp", "roborev-ci-tmp-*")
	if err != nil {
		return
	}
	closeCheckoutAndScratch := run.cleanup
	run.cleanup = func() {
		_ = os.RemoveAll(tmpAlias)
		closeCheckoutAndScratch()
	}
	if err = os.Symlink(filepath.Join(run.Job.WorkDir, "tmp"), filepath.Join(tmpAlias, "t")); err != nil {
		return
	}
	env, err := ciSandboxEnv(root, run.Job.WorkDir, filepath.Join(tmpAlias, "t"), miseBins, miseData)
	if err != nil {
		return
	}
	if len(goPaths) == 2 {
		env[0] = "PATH=" + filepath.Join(goPaths[0], "bin") + string(os.PathListSeparator) + toolPath
		env = append(env, "GOMODCACHE="+goPaths[1])
	}
	if pythonBin != "" {
		env[0] = "PATH=" + pythonBin + string(os.PathListSeparator) + strings.TrimPrefix(env[0], "PATH=")
	}
	run.Job.ReadPaths = readPaths
	run.Job.MemoryMax = ciSandboxMemoryMax
	run.Job.Env = env
	return
}

// ciSandboxMemoryMax matches the checker evaluation's 8 GiB process budget.
const ciSandboxMemoryMax = 8 << 30

func ciSandboxToolPath(miseBins []string) string {
	return strings.Join(append(slices.Clone(miseBins), os.Getenv("PATH")), string(os.PathListSeparator))
}

// ciSandboxEnv creates a sandboxed job's private directories and returns the
// environment that points at them, with PATH first. tmp may be a link to workDir/tmp.
func ciSandboxEnv(root, workDir, tmp string, miseBins []string, miseData string) ([]string, error) {
	// nono protects HOME/.nono, so HOME sits outside its writable grant.
	for _, dir := range []string{filepath.Join(root, "home"), filepath.Join(workDir, "tmp"), filepath.Join(workDir, "gocache")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	env := []string{"PATH=" + ciSandboxToolPath(miseBins), "HOME=" + filepath.Join(root, "home"), "TMPDIR=" + tmp, "GOCACHE=" + filepath.Join(workDir, "gocache"), "GOPROXY=off", "LANG=C.UTF-8", "TERM=dumb"}
	if miseData != "" {
		env = append(env, "MISE_DATA_DIR="+miseData, "MISE_STATE_DIR="+filepath.Join(workDir, "mise-state"), "MISE_SYSTEM_DIR="+filepath.Join(workDir, "mise-system"), "MISE_CEILING_PATHS="+root)
	}
	return env, nil
}

// cloneCICheckRepo copies only the checked-out commit and its history. The shared repository stays
// outside the sandbox, because its config can hold credentials and its object store can hold
// unpublished branches and stashes.
func cloneCICheckRepo(ctx context.Context, checkout, dir string) (string, error) {
	repo := filepath.Join(dir, "repo")
	cmd := gitcmd.New().WithConfig("core.hooksPath", os.DevNull).Command(ctx, "", "clone", "--quiet", "--no-local", "--single-branch", "--no-tags", checkout, repo)
	// A partial clone must fetch the objects it lacks, which Git turns off when serving a clone.
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=0")
	if output, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("clone checker repository: %w: %s", err, output)
	}
	return repo, nil
}

func ciCheckCleanup(checkout string, closeCheckout func()) func() {
	return func() {
		if err := checkouts.MakeCIWorktreeWritable(checkout); err != nil {
			log.Printf("Warning: restore checker worktree permissions: %v", err)
		}
		closeCheckout()
	}
}

// Every read grant must leave the host home outside the checker's filesystem.
// The sandbox self-check already refuses grants that expose the Codex login.
func validateCICheckReadPaths(paths []string) error {
	home, err := os.UserHomeDir()
	if err == nil {
		home, err = filepath.Abs(home)
	}
	if err == nil {
		home, err = pathresolve.EvalSymlinksAllowMissing(home)
	}
	if err != nil {
		return err
	}
	for _, path := range paths {
		grant, err := filepath.Abs(path)
		if err == nil {
			grant, err = pathresolve.EvalSymlinksAllowMissing(grant)
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(grant, home)
		if err != nil {
			return err
		}
		if filepath.IsLocal(rel) {
			return fmt.Errorf("checker read grant contains host home: %q", path)
		}
	}
	return nil
}

// Discover host-selected tools before the sandbox substitutes a disposable HOME.
func ciCheckMisePaths(ctx context.Context, out io.Writer) (roots, bins []string, dataDir string) {
	mise, err := pathenv.LookPath("mise")
	if errors.Is(err, exec.ErrNotFound) {
		return nil, nil, ""
	}
	if err == nil {
		mise, err = sandbox.ResolvePath(mise)
	}
	if err != nil {
		fmt.Fprintf(out, "CI checker mise discovery failed: %v\n", err)
		return nil, nil, ""
	}
	var results [][]byte
	for _, args := range [][]string{{"ls", "--current", "--installed", "--json"}, {"bin-paths"}, {"doctor", "--json"}} {
		cmd := daemonapi.HiddenCommand(ctx, mise, args...)
		// Temporary directory ancestors can contain mise config; select global host tools from /.
		cmd.Dir = "/"
		var stderr strings.Builder
		cmd.Stderr = &stderr
		data, err := cmd.Output()
		// doctor still reports directories when its diagnostic checks fail.
		var exitErr *exec.ExitError
		if err != nil && (args[0] != "doctor" || !errors.As(err, &exitErr)) {
			fmt.Fprintf(out, "CI checker mise discovery failed: %v: %s\n", err, stderr.String())
			return nil, nil, ""
		}
		results = append(results, data)
	}
	var inventory map[string][]struct {
		InstallPath string `json:"install_path"`
	}
	if err := json.Unmarshal(results[0], &inventory); err != nil {
		fmt.Fprintf(out, "CI checker mise discovery failed: %v\n", err)
		return nil, nil, ""
	}
	var doctor struct {
		Dirs struct {
			Data string `json:"data"`
		} `json:"dirs"`
	}
	if err := json.Unmarshal(results[2], &doctor); err != nil {
		fmt.Fprintf(out, "CI checker mise discovery failed: %v\n", err)
		doctor.Dirs.Data = ""
	}
	roots = append(roots, mise)
	if doctor.Dirs.Data != "" {
		installs, err := sandbox.ResolvePath(filepath.Join(doctor.Dirs.Data, "installs"))
		if err != nil {
			fmt.Fprintf(out, "CI checker mise discovery failed: %v\n", err)
		} else {
			roots = append(roots, installs)
		}
	}
	for _, versions := range inventory {
		for _, version := range versions {
			root, err := sandbox.ResolvePath(version.InstallPath)
			if err != nil {
				fmt.Fprintf(out, "CI checker mise discovery failed: %v\n", err)
				continue
			}
			roots = append(roots, root)
		}
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(results[1])), "\n") {
		if line == "" {
			continue
		}
		bin, err := sandbox.ResolvePath(strings.TrimSpace(line))
		if err != nil {
			fmt.Fprintf(out, "CI checker mise discovery failed: %v\n", err)
			continue
		}
		bins = append(bins, bin)
	}
	return roots, bins, doctor.Dirs.Data
}

func warmGoModules(ctx context.Context, checkout string, gitEnv []string, out io.Writer) ([]string, error) {
	info, err := os.Lstat(filepath.Join(checkout, "go.mod"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("checker root go.mod must be a regular file")
	}
	// Downloads run on the host and can read or rewrite workspace and checksum files.
	for _, name := range []string{"go.sum", "go.work", "go.work.sum"} {
		info, err := os.Lstat(filepath.Join(checkout, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("checker root %s must be a regular file", name)
		}
	}
	goEnv := daemonapi.HiddenCommand(ctx, "go", "env", "GOROOT", "GOMODCACHE")
	// Resolve Go globally without loading checkout or temporary directory ancestor config.
	goEnv.Dir = "/"
	var stderr strings.Builder
	goEnv.Stderr = &stderr
	data, err := goEnv.Output()
	if err != nil {
		fmt.Fprintf(out, "CI checker go env failed: %v: %s\n", err, stderr.String())
		return nil, nil
	}
	paths := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(paths) != 2 || paths[0] == "" || paths[1] == "" {
		return nil, fmt.Errorf("checker go env returned incomplete paths")
	}
	// Dependency-free modules leave the cache absent, but sandbox read grants require it.
	if err := os.MkdirAll(paths[1], 0o755); err != nil {
		return nil, fmt.Errorf("create checker module cache: %w", err)
	}
	warm := daemonapi.HiddenCommand(ctx, filepath.Join(paths[0], "bin", "go"), "mod", "download")
	warm.Dir = checkout
	warm.Env = gitEnv
	if output, err := proctrack.CombinedOutput(ctx, warm); err != nil {
		fmt.Fprintf(out, "CI checker module warming failed: %v: %s\n", err, output)
	}

	return paths, nil
}

func ApplyCICheck(doc structuredreview.Document, raw jsontext.Value, out io.Writer) (structuredreview.Document, error) {
	var response struct {
		Verdicts []struct {
			Finding  int    `json:"finding"`
			Keep     *bool  `json:"keep"`
			Evidence string `json:"evidence"`
			Reason   string `json:"reason"`
		} `json:"verdicts"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return doc, fmt.Errorf("decode checker verdicts: %w", err)
	}
	verdicts := make(map[int][]structuredreview.CheckVerdict)
	for _, v := range response.Verdicts {
		encoded, _ := json.Marshal(v)
		fmt.Fprintf(out, "CI checker verdict: %s\n", encoded)
		verdicts[v.Finding] = append(verdicts[v.Finding], structuredreview.CheckVerdict{
			Keep: v.Keep, Evidence: strings.TrimSpace(v.Evidence), Reason: strings.TrimSpace(v.Reason),
		})
	}
	check := &structuredreview.Check{Status: structuredreview.CheckCompleted}
	kept := make([]structuredreview.Finding, 0, len(doc.Findings))
	for i, f := range doc.Findings {
		// Drop only on one verdict that refutes the finding with evidence and a reason.
		entry := structuredreview.CheckedFinding{Outcome: structuredreview.CheckKept, Finding: f, Verdicts: verdicts[i+1]}
		if v := entry.Verdicts; len(v) == 1 && v[0].Keep != nil && !*v[0].Keep && v[0].Evidence != "" && v[0].Reason != "" {
			entry.Outcome = structuredreview.CheckDropped
		} else {
			kept = append(kept, f)
		}
		check.Findings = append(check.Findings, entry)
	}
	doc.Check = check
	if len(kept) == len(doc.Findings) {
		return doc, nil
	}
	doc.Findings = kept
	doc.Summary = fmt.Sprintf("%d findings.", len(kept))
	if len(kept) == 1 {
		doc.Summary = "1 finding."
	} else if len(kept) == 0 {
		doc.Summary = "No issues found."
	}
	return doc, nil
}
