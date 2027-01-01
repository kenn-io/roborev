// Package launch starts agent processes: it builds an environment that keeps
// credentials from untrusted checkouts, streams output, and stops process trees.
package launch

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/roborev/internal/procutil"
)

var SubprocessWaitDelay = 5 * time.Second

type subprocessTracker struct {
	// canceledByContext records that the context watcher's kill actually
	// terminated the process (Cancel ran and the kill succeeded).
	canceledByContext atomic.Bool
	// closedPipeOnContext records that CloseOnContextDone closed the
	// process's stdout pipe because the context fired. This is a separate
	// signal from canceledByContext on purpose: the pipe close can
	// SIGPIPE the process and Wait can reap it before the watcher's kill
	// runs, making the kill return os.ErrProcessDone -- so the kill-based
	// marker stays false even though context cancellation terminated the
	// process. Classification (contextProcessError) accepts either.
	closedPipeOnContext atomic.Bool
}

// subprocessConfig holds the options ConfigureSubprocess accepts.
type subprocessConfig struct {
	keepGitHubCredentials bool
}

type SubprocessOption func(*subprocessConfig)

// HookSuppressEnv is set on every agent roborev launches. The user's Agent
// Hook is registered globally, so without it the hook fires inside review,
// synthesis, and fix agents and asks them to triage roborev's own reviews.
// `roborev agent-hook run` exits as a no-op when it sees this variable.
const HookSuppressEnv = "ROBOREV_AGENT_HOOK_SUPPRESS"

// HookSuppressEnvEntry is appended to agent environments.
const HookSuppressEnvEntry = HookSuppressEnv + "=1"

// WithGitHubCredentials retains legacy GitHub authentication for local
// Copilot and Kiro launches. CI reviews always strip publishing tokens.
func WithGitHubCredentials() SubprocessOption {
	return func(cfg *subprocessConfig) {
		cfg.keepGitHubCredentials = true
	}
}

func ConfigureSubprocess(ctx context.Context, cmd *exec.Cmd, opts ...SubprocessOption) *subprocessTracker {
	var cfg subprocessConfig
	for _, opt := range opts {
		opt(&cfg)
	}

	procutil.HideConsole(cmd)
	cmd.WaitDelay = SubprocessWaitDelay

	// Prevent agents from taking .git/index.lock in the user's repo.
	// Git 2.15+ honours GIT_OPTIONAL_LOCKS=0: read-only commands like
	// "git status" and "git diff" skip the optional index lock they
	// normally take to refresh cached stat data. Without this, agent
	// processes running in the background contend with the user's own
	// git operations (staging, committing, etc.).
	if cmd.Env == nil {
		cmd.Env = ApplyEnvAllowlist(ctx, cmd.Environ())
	}
	// Single choke point for forge credential removal: agents process
	// untrusted PR/MR content and must not be able to read the tokens
	// roborev posts comments with. See forge_env.go.
	//
	// Logged for the same reason the ACP path logs it: an agentic fix job whose
	// plan shells out to gh fails with "authentication required" and nothing in
	// that error points at roborev having removed the token.
	cmd.Env = logRemovedUntrustedEnv(
		cmd.Env,
		stripUntrustedEnv(cmd.Env, cfg.keepGitHubCredentials && !IsCIReview(ctx)),
		"agent "+filepath.Base(cmd.Path))
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", HookSuppressEnvEntry)
	if IsCIReview(ctx) {
		cmd.Env = CIReviewEnv(cmd.Env, CIReviewDir(ctx), cmd.Dir)
	}
	cmd.Env = UntrustedCheckoutEnv(ctx, cmd.Env)

	tracker := &subprocessTracker{}
	// Ensure Cancel is always set. Go's exec.CommandContext only provides a
	// default Kill cancel when both Cancel==nil and WaitDelay==0. Since we
	// set WaitDelay above, the default is suppressed and context cancellation
	// would never signal the process without this.
	if cmd.Cancel == nil {
		cmd.Cancel = func() error {
			return cmd.Process.Kill()
		}
	}
	cancel := cmd.Cancel
	cmd.Cancel = func() error {
		err := cancel()
		if err == nil {
			tracker.canceledByContext.Store(true)
		}
		return err
	}
	return tracker
}

func ConfigureCapabilityProbe(ctx context.Context, cmd *exec.Cmd) {
	procutil.HideConsole(cmd)
	// A probe runs the agent binary (`claude --help` and friends) before any
	// review starts, so it needs the same environment scrub as the review
	// subprocess. Skipping it left the forge tokens readable to anything a
	// preload hook injected into that binary, ahead of the sanitized run.
	if cmd.Env == nil {
		cmd.Env = ApplyEnvAllowlist(ctx, cmd.Environ())
	}
	cmd.Env = logRemovedUntrustedEnv(
		cmd.Env,
		stripUntrustedEnv(cmd.Env, false),
		"agent probe "+filepath.Base(cmd.Path))
	if cmd.Path != "" &&
		!filepath.IsAbs(cmd.Path) &&
		strings.ContainsAny(cmd.Path, `/\`) {
		if absPath, err := filepath.Abs(cmd.Path); err == nil {
			cmd.Path = absPath
		}
	}
	if IsCIReview(ctx) {
		cmd.Env = CIReviewEnv(cmd.Env, CIReviewDir(ctx), "")
	}
	cmd.Dir = os.TempDir()
}

// CloseOnContextDone closes c when ctx fires (unless stopped first). When
// tracker is non-nil, a context-driven close is recorded on it BEFORE the
// close, so a SIGPIPE death it causes can never be observed by Wait ahead
// of the marker -- see subprocessTracker.closedPipeOnContext.
func CloseOnContextDone(ctx context.Context, c io.Closer, tracker *subprocessTracker) func() {
	if c == nil || ctx.Done() == nil {
		return func() {}
	}
	done := make(chan struct{})
	var once sync.Once
	var stopped atomic.Bool
	go func() {
		select {
		case <-ctx.Done():
			if stopped.Load() {
				return
			}
			if tracker != nil {
				tracker.closedPipeOnContext.Store(true)
			}
			_ = c.Close()
		case <-done:
		}
	}()
	return func() {
		stopped.Store(true)
		once.Do(func() {
			close(done)
		})
	}
}

func contextProcessError(
	ctx context.Context, tracker *subprocessTracker, runErr, parseErr error,
) error {
	ctxErr := ctx.Err()
	if ctxErr == nil {
		return nil
	}
	// Either marker proves context cancellation acted on the process: the
	// watcher's kill succeeded, or the context-driven pipe close ran --
	// which can SIGPIPE the process and get it reaped before the kill
	// (making the kill return os.ErrProcessDone and leaving the
	// kill-based marker false).
	ctxActed := tracker != nil &&
		(tracker.canceledByContext.Load() || tracker.closedPipeOnContext.Load())
	if runErr != nil {
		if errors.Is(runErr, ctxErr) ||
			errors.Is(runErr, exec.ErrWaitDelay) ||
			(ctxActed && processErrIndicatesContextTermination(runErr)) {
			return ctxErr
		}
		return nil
	}
	if parseErr != nil &&
		parseErrIndicatesClosedPipe(parseErr) &&
		ctxActed {
		return ctxErr
	}
	return nil
}

func parseErrIndicatesClosedPipe(err error) bool {
	return errors.Is(err, fs.ErrClosed) ||
		strings.Contains(err.Error(), "file already closed")
}

func processErrIndicatesContextTermination(err error) bool {
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	msg := err.Error()
	return ok && (strings.Contains(msg, "signal: killed") ||
		// A sandbox supervisor exits 128+SIGTERM after a graceful scope stop.
		strings.Contains(msg, "signal: terminated") || exitErr.ExitCode() == 143 ||
		// A subprocess that writes to its stdout pipe AFTER the
		// context-cancel path closed it dies of SIGPIPE before the kill
		// signal can land -- the same context-caused termination through a
		// different delivery race. Safe to classify here because the call
		// site additionally requires canceledByContext: a broken pipe is
		// only treated as context termination when WE closed the pipe.
		strings.Contains(msg, "signal: broken pipe"))
}
