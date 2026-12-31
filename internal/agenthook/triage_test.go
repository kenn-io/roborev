package agenthook

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestIsBuiltinInstruction(t *testing.T) {
	// Literal copies protect every shipped default if the production list changes.
	legacy := []string{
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
	assert := assert.New(t)
	for _, text := range legacy {
		assert.True(IsBuiltinInstruction(text), "%q", text)
		assert.Empty(CustomInstruction(text), "%q", text)
		assert.Equal(DefaultInstruction, effectiveInstruction(text), "%q", text)
		for _, ws := range []string{" ", "\n", "\r\n", "\t", "  \n  "} {
			rewrapped := ws + strings.Join(strings.Fields(text), ws) + ws
			assert.True(IsBuiltinInstruction(rewrapped), "instruction=%q whitespace=%q", text, ws)
		}
	}
	customDOT := strings.Replace(DefaultInstruction, "Finish it first", "Finish it\nfirst", 1)
	for _, tc := range []struct {
		instruction string
		builtin     bool
	}{
		{"", true},
		{DefaultInstruction, true},
		{" \n" + DefaultInstruction + "\n ", true},
		{customDOT, false},
		{"Ask me.", false},
		{"Resolve open roborev findings now.", false},
	} {
		assert.Equal(tc.builtin, IsBuiltinInstruction(tc.instruction), "%q", tc.instruction)
	}
	for _, tc := range []struct{ input, effective, custom string }{
		{DefaultInstruction, DefaultInstruction, ""},
		{"  Ask me.  ", "Ask me.", "Ask me."},
		{customDOT, customDOT, customDOT},
		{"Invoke the /roborev-fix skill after asking me.", "Invoke the /roborev-fix skill after asking me.", "Invoke the /roborev-fix skill after asking me."},
	} {
		assert.Equal(tc.effective, effectiveInstruction(tc.input))
		assert.Equal(tc.custom, CustomInstruction(tc.input))
	}
}

func TestDeferredReminderInstructionDelivery(t *testing.T) {
	repo := testutil.NewGitRepo(t)
	repo.CommitFile("main.go", "package main\n", "initial")
	custom := strings.Replace(DefaultInstruction, "Finish it first", "Finish it\nfirst", 1)
	for _, tc := range []struct{ name, saved, want string }{
		{"legacy", legacyDefaultInstructions[0], DefaultInstruction},
		{"custom DOT label", custom, custom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := 1
			store := &StateStore{reviews: newDeferredReminderSource(t, repo.Path(), &count), path: filepath.Join(t.TempDir(), "state.json"), sessions: map[string]SessionState{}}
			pending := PendingReminder{TriggeredBy: "failed_reviews", Instruction: tc.saved, TrackedRepoRoot: repo.Path(), WorktreeRoot: repo.Path(), Branch: "main", LineageKey: "repo", FailedReviewCount: 1}
			state := SessionState{}
			queuePendingReminder(&state, pending)
			store.sessions["session-1"] = state
			seedOwnedCommitFixtures(t, store, []string{"session-1"}, repo.Path())
			resp, err := store.Record(Request{Event: Input{SessionID: "session-1", CWD: repo.Path(), HookEventName: "Stop"}})
			require.NoError(t, err)
			require.True(t, resp.Triggered)
			assert.Contains(t, resp.Reason, tc.want)
		})
	}
}

// parseDefaultDOTEdges extracts directed edges from DefaultInstruction's DOT
// block without requiring Graphviz on PATH, and also validates Graphviz syntax
// when dot is installed.
func parseDefaultDOTEdges(t *testing.T) map[string][]string {
	t.Helper()
	_, body, ok := strings.Cut(DefaultInstruction, "~~~dot\n")
	require.True(t, ok)
	body, _, ok = strings.Cut(body, "\n~~~")
	require.True(t, ok)
	if path, err := exec.LookPath("dot"); err == nil {
		cmd := exec.CommandContext(t.Context(), path, "-Tplain")
		cmd.Stdin = strings.NewReader(body)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
	}
	_, inner, ok := strings.Cut(body, "{")
	require.True(t, ok)
	inner, _, ok = strings.Cut(inner, "}")
	require.True(t, ok)
	edges := map[string][]string{}
	for stmt := range strings.SplitSeq(inner, ";") {
		lhs, rhs, hasArrow := strings.Cut(stmt, "->")
		if !hasArrow || strings.ContainsAny(lhs, "[\"") {
			continue
		}
		if idx := strings.IndexByte(rhs, '['); idx >= 0 {
			rhs = rhs[:idx]
		}
		from := strings.TrimSpace(lhs)
		to := strings.TrimSpace(rhs)
		require.NotEmpty(t, from)
		require.NotEmpty(t, to)
		edges[from] = append(edges[from], to)
	}
	require.NotEmpty(t, edges)
	return edges
}

// An unfinished user request must finish before the hold gate, a report-only
// hold must end waiting for the user, and ordinary triage returns to work.
func TestDefaultInstructionHoldPathWaits(t *testing.T) {
	edges := parseDefaultDOTEdges(t)
	reach := func(from string) (reached, terminals []string) {
		seen := map[string]bool{from: true}
		for queue := []string{from}; len(queue) > 0; queue = queue[1:] {
			node := queue[0]
			reached = append(reached, node)
			if len(edges[node]) == 0 {
				terminals = append(terminals, node)
			}
			for _, next := range edges[node] {
				if !seen[next] {
					seen[next] = true
					queue = append(queue, next)
				}
			}
		}
		return reached, terminals
	}
	assert := assert.New(t)
	assert.Equal([]string{"busy"}, edges["start"])
	assert.Equal([]string{"finish", "hold"}, edges["busy"])
	assert.Equal([]string{"hold"}, edges["finish"])
	reached, terminals := reach("report")
	assert.NotContains(reached, "resume")
	assert.Equal([]string{"wait"}, terminals)
	_, terminals = reach("record")
	assert.Equal([]string{"resume"}, terminals)
}

func TestReasonsCloseFenceOnOwnLine(t *testing.T) {
	ids := reviewIDSet{7: {}}
	req := Request{}
	for name, reason := range map[string]string{
		"deferred": deferredReminderReason(buildStopReason(req, 5, ids), "/workspace/demo"),
		"injected": buildUserPromptReason(req, hookScope{TrackedRepoRoot: "/workspace/demo"}, []storage.ReviewJob{{ID: 7, GitRef: "abc"}}, ids),
	} {
		t.Run(name, func(t *testing.T) {
			for line := range strings.SplitSeq(reason, "\n") {
				if strings.Contains(line, "~~~") {
					assert.True(t, slices.Contains([]string{"~~~dot", "~~~"}, line), line)
				}
			}
		})
	}
}
