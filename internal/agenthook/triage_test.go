package agenthook

import (
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agentguide"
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
	}
	for _, text := range legacyDefaultInstructions {
		assert.True(t, IsBuiltinInstruction(text), "%q", text)
	}
	for _, text := range legacy {
		assert.True(t, IsBuiltinInstruction(text), "%q", text)
		assert.Empty(t, customInstruction(text), "%q", text)
		assert.Equal(t, DefaultInstruction, effectiveInstruction(text), "%q", text)
		for _, ws := range []string{" ", "\n", "\r\n", "\t", "  \n  "} {
			rewrapped := ws + strings.Join(strings.Fields(text), ws) + ws
			assert.True(t, IsBuiltinInstruction(rewrapped), "instruction=%q whitespace=%q", text, ws)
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
		assert.Equal(t, tc.builtin, IsBuiltinInstruction(tc.instruction), "%q", tc.instruction)
	}
	for _, tc := range []struct{ input, effective, custom string }{
		{legacy[0], DefaultInstruction, ""},
		{DefaultInstruction, DefaultInstruction, ""},
		{"  Ask me.  ", "Ask me.", "Ask me."},
		{customDOT, customDOT, customDOT},
		{"Invoke the /roborev-fix skill after asking me.", "Invoke the /roborev-fix skill after asking me.", "Invoke the /roborev-fix skill after asking me."},
	} {
		assert.Equal(t, tc.effective, effectiveInstruction(tc.input))
		assert.Equal(t, tc.custom, customInstruction(tc.input))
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

// renderDefaultDOT runs Graphviz on the built-in flow and returns its output.
func renderDefaultDOT(t *testing.T, format string) string {
	t.Helper()
	path, err := exec.LookPath("dot")
	if err != nil {
		t.Skip("Graphviz dot is not installed")
	}
	_, body, ok := strings.Cut(DefaultInstruction, "~~~dot\n")
	require.True(t, ok)
	body, _, ok = strings.Cut(body, "\n~~~")
	require.True(t, ok)
	cmd := exec.CommandContext(t.Context(), path, format)
	cmd.Stdin = strings.NewReader(body)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	return string(output)
}

func TestDefaultInstructionDOTSemantics(t *testing.T) {
	graph, err := agentguide.LintDOT(DefaultInstruction)
	require.NoError(t, err)
	assert.Equal(t, "roborev_triage", graph.Name)
	assert.Equal(t, "hold", graph.Out("start")[0].To, "pause/wait guard precedes instructions to work")
	assert.Empty(t, graph.Out("resume"))
	assert.Len(t, graph.Out("triage"), 4)
	body, err := agentguide.ExtractDOT(DefaultInstruction)
	require.NoError(t, err)
	err = agentguide.CanonWithGraphviz(t.Context(), body)
	if errors.Is(err, agentguide.ErrGraphvizUnavailable) {
		t.Skip("graphviz not installed")
	}
	require.NoError(t, err)
}

func TestDefaultInstructionDOTSyntax(t *testing.T) {
	renderDefaultDOT(t, "-Tcanon")
}

// A report-only hold must end waiting for the user, while ordinary triage
// returns to the interrupted work.
func TestDefaultInstructionHoldPathWaits(t *testing.T) {
	edges := map[string][]string{}
	for line := range strings.SplitSeq(renderDefaultDOT(t, "-Tplain"), "\n") {
		if fields := strings.Fields(line); len(fields) > 2 && fields[0] == "edge" {
			edges[fields[1]] = append(edges[fields[1]], fields[2])
		}
	}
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
	reached, terminals := reach("report")
	assert.NotContains(reached, "resume")
	assert.Equal([]string{"wait"}, terminals)
	_, terminals = reach("record")
	assert.Equal([]string{"resume"}, terminals)
}

var updateGolden = flag.Bool("update-golden", false, "regenerate agent hook golden files")

func TestDefaultStopReasonGolden(t *testing.T) {
	reason := buildStopReason(Request{}, 5, reviewIDSet{1201: {}, 1204: {}, 1207: {}})
	path := filepath.Join("testdata", "golden", "stop_reason_default.golden")
	if *updateGolden {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(reason), 0o600))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(want), reason)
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
