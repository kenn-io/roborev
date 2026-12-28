package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"go.kenn.io/kit/textcut"

	"go.kenn.io/roborev/internal/agent"
)

var errStartFixSession = errors.New("could not start fix in the requested session")

// fixSessionTracker selects the session for each implementation call.
type fixSessionTracker struct {
	workflow          agent.WorkflowConfig
	firstFailure      error
	enabled           bool        // --resume or --resume-session passed
	base              agent.Agent // resolved once (already WithAgentic/WithReasoning/WithModel)
	last              string      // supplied session ID or latest non-empty captured ID
	initial           bool        // the supplied session has not completed its first call
	warned            bool        // emit "agent X doesn't support resume" only once
	warnedUnresumable bool        // emit "agent X cannot resume session" only once
	quiet             bool        // suppress warnings under --quiet
	out               io.Writer   // where to write the unsupported-agent warning
}

// Keep the first recoverable failure across discovery queries.
func (t *fixSessionTracker) recordFailure(err error) {
	if t.firstFailure == nil {
		t.firstFailure = err
	}
}

// NextAgent selects an agent for the next implementation call in dir. The
// returned flag reports whether the agent was configured to resume a session.
func (t *fixSessionTracker) NextAgent(dir string) (agent.Agent, bool, error) {
	if !t.enabled {
		return t.base, false, nil
	}
	sa, ok := t.base.(agent.SessionAgent)
	if !ok {
		if t.initial {
			return nil, false, fmt.Errorf("%w: agent %s does not support session resume", errStartFixSession, t.base.Name())
		}
		if !t.warned {
			t.warned = true
			if !t.quiet && t.out != nil {
				fmt.Fprintf(t.out,
					"Warning: agent %s does not support session resume; running fresh sessions\n",
					t.base.Name(),
				)
			}
		}
		return t.base, false, nil
	}
	if t.last == "" {
		return t.base, false, nil
	}
	if checker, ok := t.base.(agent.SessionResumeChecker); ok {
		if err := checker.CheckSessionResume(t.last, dir); err != nil {
			if t.initial {
				return nil, false, fmt.Errorf("%w: %s cannot resume session %s here: %w",
					errStartFixSession, t.base.Name(), shortSessionID(t.last), err)
			}
			if !t.warnedUnresumable {
				t.warnedUnresumable = true
				if !t.quiet && t.out != nil {
					fmt.Fprintf(t.out,
						"Warning: %s cannot resume session %s here (%v); starting a fresh session\n",
						t.base.Name(), shortSessionID(t.last), err,
					)
				}
			}
			return t.base, false, nil
		}
	}
	return sa.WithSessionID(t.last), true, nil
}

// CaptureWriter keeps an adapter from switching to a fresh session during
// the first call when the user supplied an existing session ID.
func (t *fixSessionTracker) CaptureWriter(out io.Writer) *agent.SessionCaptureWriter {
	if t.initial {
		return agent.NewSessionCaptureWriter(out, nil, func() error {
			return fmt.Errorf("agent %s did not resume the supplied session", t.base.Name())
		})
	}
	return agent.NewSessionCaptureWriter(out, nil, nil)
}

// Capture stores a non-empty provider session ID.
func (t *fixSessionTracker) Capture(id string) {
	t.initial = false
	if id == "" {
		return
	}
	t.last = id
}

// ResetAfterError clears the session so later calls can start fresh. A failure
// during the first call with a supplied ID aborts the fix run.
func (t *fixSessionTracker) ResetAfterError(err error) error {
	t.last = ""
	if t.initial {
		t.initial = false
		return fmt.Errorf("%w: %w", errStartFixSession, err)
	}
	return err
}

// shortSessionID returns the first 12 characters of id for log lines.
func shortSessionID(id string) string {
	return textcut.PrefixRunes(id, 12)
}

// ensureBaseAgent lazily resolves the fix agent and stores it on the
// tracker. Called by entry functions just before they need an agent so
// no-op paths (no eligible jobs, all jobs already passing) don't fail
// on agent resolution that would never be exercised.
func ensureBaseAgent(repoRoot string, opts fixOptions, tracker *fixSessionTracker) error {
	if tracker.base != nil {
		return nil
	}
	workflow, err := resolveFixWorkflow(repoRoot, opts)
	if err == nil {
		tracker.workflow = workflow
		tracker.base, err = buildFixAgent(workflow, opts)
	}
	if err != nil {
		if tracker.initial {
			return fmt.Errorf("%w: %w", errStartFixSession, err)
		}
		return err
	}
	return nil
}

func (t *fixSessionTracker) failover(ctx context.Context, opts fixOptions, stderr io.Writer) agent.Agent {
	if opts.resumeSession != "" || opts.goal {
		return nil
	}
	backup := foregroundBackup(ctx, stderr, t.workflow, t.base.Name())
	if backup == nil {
		return nil
	}
	t.base, t.last = backup.WithAgentic(true), ""
	return t.base
}
