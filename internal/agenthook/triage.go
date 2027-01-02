package agenthook

import "strings"

// DefaultInstruction is the built-in workflow used unless the user supplies one.
const DefaultInstruction = `Triage the review job IDs named in this reminder with the roborev-fix skill:

~~~dot
digraph roborev_triage {
  node [shape=box];
  start [shape=oval label="Agent Hook reminder"];
  busy [shape=diamond label="User's request unfinished?"];
  finish [label="Finish it first"];
  scope [label="Open only the named job IDs;\nnever look for others"];
  hold [shape=diamond label="User asked to see findings first,\nto pause, or waiting on the user's answer?"];
  report [label="Open only the named job IDs;\nnever look for others;\ntriage without editing;\nreport each disposition,\nunder any pending question"];
  triage [shape=diamond label="Which disposition fits\neach finding?"];
  fix [label="Fix: smallest change, tested"];
  decline [label="Decline: record why"];
  invalid [label="Invalid: record evidence"];
  ask [label="Ask user: recommend"];
  record [label="Comment per finding;\nclose reviews with no Ask"];
  done [label="Run the completion command\nor tool, if given"];
  resume [shape=oval label="Return to the interrupted work"];
  held [label="Run the completion command\nor tool, if given"];
  wait [shape=oval label="Wait for the user's decision"];
  start -> busy;
  busy -> finish [label="yes"];
  busy -> hold [label="no"];
  finish -> hold;
  hold -> report [label="yes"];
  hold -> scope [label="no"];
  scope -> triage;
  triage -> fix [label="reachable defect,\nsmall fix in the task"];
  triage -> decline [label="true, not worth it now"];
  triage -> invalid [label="stale, unreachable, wrong"];
  triage -> ask [label="outside the task, unclear,\nor new surface"];
  fix -> record; decline -> record; invalid -> record; ask -> record;
  record -> done; done -> resume;
  report -> held; held -> wait;
}
~~~`

// These are exact defaults shipped by earlier releases. Saved copies follow
// the current workflow, just like an unset instruction.
var legacyDefaultInstructions = []string{
	"Invoke the $roborev-fix skill now.",
	"Invoke the /roborev-fix skill now.",
	"Run the roborev-fix skill to address the unresolved roborev findings, then continue.",
	"Resolve open roborev findings now. Use the roborev-fix skill if available; " +
		"otherwise run `roborev fix --open --list`, inspect each job with " +
		"`roborev show --job <id> --json`, fix and verify all findings, record each fix with " +
		"`roborev comment --commenter agent-hook --job <id> \"<summary>\"`, then run " +
		"`roborev close <id>` before continuing.",
	`Invoke the roborev-fix skill for only the review job IDs named in this reminder.
Do not discover or address any other reviews. Before editing, independently validate every finding
against the current code and the user's current task; a review finding is not proof that a problem
exists. Never expand the scope of that task. Fix and verify valid findings only when they are clearly
within scope. For invalid, stale, already-resolved, or inapplicable findings, make no code change,
record the evidence, and close the review. If a valid finding is outside the task or its scope is
unclear, leave it open and ask the user for direction. Then continue the task that this hook interrupted.`,
	`Triage the review job IDs named in this reminder with the roborev-fix skill,
and only those IDs. Fix reachable defects with the smallest change that stays
inside the user's current task, decline or disprove the rest with a recorded
reason, and ask the user about anything that would grow the task. Then return
to the work this reminder interrupted.`,
	`Triage the review job IDs named in this reminder with the roborev-fix skill:

~~~dot
digraph roborev_triage {
  node [shape=box];
  start [shape=oval label="Agent Hook reminder"];
  busy [shape=diamond label="User's request unfinished?"];
  finish [label="Finish it first"];
  scope [label="Open only the named job IDs;\nnever roborev fix --open or --list"];
  hold [shape=diamond label="User asked to see findings first,\nto pause, or waiting on the user's answer?"];
  report [label="Open only the named job IDs;\nnever roborev fix --open or --list;\ntriage without editing;\nreport each disposition,\nunder any pending question"];
  triage [shape=diamond label="Which disposition fits\neach finding?"];
  fix [label="Fix: smallest change, tested"];
  decline [label="Decline: record why"];
  invalid [label="Invalid: record evidence"];
  ask [label="Ask user: recommend"];
  record [label="Comment per finding;\nclose reviews with no Ask"];
  done [label="Run the completion command\nor tool, if given"];
  resume [shape=oval label="Return to the interrupted work"];
  held [label="Run the completion command\nor tool, if given"];
  wait [shape=oval label="Wait for the user's decision"];
  start -> busy;
  busy -> finish [label="yes"];
  busy -> hold [label="no"];
  finish -> hold;
  hold -> report [label="yes"];
  hold -> scope [label="no"];
  scope -> triage;
  triage -> fix [label="reachable defect,\nsmall fix in the task"];
  triage -> decline [label="true, not worth it now"];
  triage -> invalid [label="stale, unreachable, wrong"];
  triage -> ask [label="outside the task, unclear,\nor new surface"];
  fix -> record; decline -> record; invalid -> record; ask -> record;
  record -> done; done -> resume;
  report -> held; held -> wait;
}
~~~`,
}

// IsBuiltinInstruction reports whether s is empty or a shipped default.
// The current diagram must match apart from outer whitespace; historical
// defaults also allow hand wrapping.
func IsBuiltinInstruction(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || trimmed == DefaultInstruction {
		return true
	}
	normalized := normalizeInstruction(s)
	for _, legacy := range legacyDefaultInstructions {
		if normalized == normalizeInstruction(legacy) {
			return true
		}
	}
	return false
}

func normalizeInstruction(s string) string { return strings.Join(strings.Fields(s), " ") }
func effectiveInstruction(s string) string {
	if IsBuiltinInstruction(s) {
		return DefaultInstruction
	}
	return strings.TrimSpace(s)
}

// CustomInstruction returns the trimmed custom instruction, or "" when s is
// empty or matches a built-in default.
func CustomInstruction(s string) string {
	if IsBuiltinInstruction(s) {
		return ""
	}
	return strings.TrimSpace(s)
}
