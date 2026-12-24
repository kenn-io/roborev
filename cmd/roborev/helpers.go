package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/githook"
)

var clientConfigWarnings sync.Map

// cliWarningOut follows lifecycle diagnostics when JSON errors are buffered.
var cliWarningOut io.Writer

// cliWarningWriter returns cliWarningOut when set, otherwise fallback.
func cliWarningWriter(fallback io.Writer) io.Writer {
	if cliWarningOut != nil {
		return cliWarningOut
	}
	return fallback
}

func loadClientConfig() (*config.Config, error) {
	cfg, err := config.LoadGlobal()
	if err == nil {
		agent.SetAnthropicAPIKey(cfg.AnthropicAPIKey)
		for _, warning := range cfg.DaemonConfigWarnings() {
			message := fmt.Sprintf("Warning: ignoring invalid daemon config %v\n", warning)
			if _, loaded := clientConfigWarnings.LoadOrStore(message, struct{}{}); !loaded {
				fmt.Fprint(cliWarningWriter(os.Stderr), message)
			}
		}
	}
	return cfg, withHint(err, "fix "+config.GlobalConfigPath()+" and try again")
}

// exitError carries a process status and optional CLI recovery metadata.
// A cause-less result or an explicitly silent result has already been displayed.
type exitError struct {
	code   int
	cause  error
	hint   string
	kind   string
	silent bool
	noHelp bool
}

func (e *exitError) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	return fmt.Sprintf("exit code %d", e.code)
}

func (e *exitError) Unwrap() error { return e.cause }

// silentExit returns an exitError and silences cobra's error output for
// the given command. Use when the caller has already printed any user-
// facing message and just needs the process to exit with a specific code.
// Must only be called from a single-threaded context (RunE, post-join code),
// not from goroutines that share cmd.
func silentExit(cmd *cobra.Command, code int) error {
	cmd.SilenceErrors = true
	return &exitError{code: code, silent: true}
}

// silenceIfExit silences cobra's error output for cmd when err is an
// *exitError, then returns err unchanged. Use at top-level RunE return
// points whose error may have originated in concurrent code that could
// not safely mutate cmd itself.
func silenceIfExit(cmd *cobra.Command, err error) error {
	if exit, ok := errors.AsType[*exitError](err); ok && (exit.cause == nil || exit.silent) {
		cmd.SilenceErrors = true
	}
	return err
}

// usageErr marks missing arguments and conflicting options as invocation errors.
// Typed validation failures keep their own status when passed through this helper.
func usageErr(cmd *cobra.Command, err error) error {
	cmd.SilenceUsage = true
	return commandError(cmd, err, 2, "usage")
}

// quietExit prepares a --quiet command's error for return. It silences
// the usage block (so an upstream usageErr doesn't print a help wall
// in quiet mode) and wraps plain errors in *exitError{code: 1} so the
// process exits non-zero, but it does NOT silence cobra's "Error: ..."
// line — runtime failures (daemon down, bad git ref, polling errors)
// should still tell the user what went wrong. Verdict-based exits use
// the bare *exitError sentinel; their callers silence cobra separately
// via silenceIfExit because that path has already shown the review
// output (or chose not to in quiet mode).
func quietExit(cmd *cobra.Command, err error) error {
	if err == nil {
		return nil
	}
	cmd.SilenceUsage = true
	if _, ok := errors.AsType[*exitError](err); ok {
		return err
	}
	return &exitError{code: 1, cause: err}
}

func shortRef(ref string) string {
	return git.ShortRef(ref)
}

// resolveReasoningWithFast returns the effective reasoning value, applying
// the --fast shorthand only when --reasoning wasn't explicitly set.
func resolveReasoningWithFast(reasoning string, fast bool, reasoningExplicitlySet bool) string {
	if fast && !reasoningExplicitlySet {
		return "fast"
	}
	return reasoning
}

// autoInstallHooks upgrades outdated hooks and installs
// companion hooks (e.g. post-rewrite and pre-push when post-commit
// exists). It does NOT install hooks from scratch so that
// explicit uninstall-hook is respected. Like daemon startup repair, automatic
// maintenance must leave working-tree and external shared hooks alone.
func autoInstallHooks(ctx context.Context, repoPath string) {
	insideGitDir, err := githook.HooksInsideGitDir(ctx, repoPath)
	if err != nil || !insideGitDir {
		return
	}
	hooksDir, err := gitrepo.HooksPath(ctx, repoPath)
	if err != nil {
		return
	}
	for _, name := range githook.HookNames {
		marker := githook.VersionMarker(name)
		missing := githook.MissingInDir(hooksDir, name)
		if missing || githook.NeedsUpgradeInDir(hooksDir, name, marker) {
			binary := githook.WorkingBinary(filepath.Join(hooksDir, name))
			if binary == "" && missing {
				binary = githook.WorkingBinary(filepath.Join(hooksDir, "post-commit"))
			}
			opts := githook.InstallOptions{BinaryPath: binary}
			if err := githook.InstallWithOptions(hooksDir, name, opts); err != nil {
				// Non-shell hooks are a persistent condition;
				// don't warn on every invocation.
				if !errors.Is(err, githook.ErrNonShellHook) {
					fmt.Fprintf(os.Stderr,
						"Warning: auto-install %s hook: %v\n",
						name, err)
				}
			}
		}
	}
}
