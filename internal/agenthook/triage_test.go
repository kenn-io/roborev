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
	"testing/quick"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agentguide"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestIsBuiltinInstructionLegacy(t *testing.T) {
	for _, s := range legacyDefaultInstructions {
		assert.True(t, IsBuiltinInstruction(s), s)
	}
	assert.True(t, IsBuiltinInstruction(""))
	assert.True(t, IsBuiltinInstruction(DefaultInstruction))
	assert.True(t, IsBuiltinInstruction(" \n"+DefaultInstruction+"\n "))
	assert.False(t, IsBuiltinInstruction("Resolve open roborev findings now."))
	assert.Equal(t, DefaultInstruction, effectiveInstruction("Invoke the $roborev-fix skill now."))
	assert.Empty(t, customInstruction(DefaultInstruction))
	assert.Equal(t, "Ask me.", effectiveInstruction("  Ask me.  "))
}

func TestIsBuiltinInstructionLegacyWhitespaceProperty(t *testing.T) {
	property := func(textIndex, whitespaceIndex uint8) bool {
		text := legacyDefaultInstructions[int(textIndex)%len(legacyDefaultInstructions)]
		whitespace := []string{" ", "\n", "\r\n", "\t", "  \n  "}
		ws := whitespace[int(whitespaceIndex)%len(whitespace)]
		rewrapped := ws + strings.Join(strings.Fields(text), ws) + ws
		return assert.True(t, IsBuiltinInstruction(rewrapped), "instruction=%q whitespace=%q", text, ws)
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 1000}))
}

func TestBuildPromptReasonLegacyUsesCurrentInstruction(t *testing.T) {
	reason := buildStopReason(Request{Instruction: "Invoke the $roborev-fix skill now."}, 5, nil)
	assert.Contains(t, reason, DefaultInstruction)
	assert.NotContains(t, reason, "Invoke the $roborev-fix skill now.")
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
func TestDefaultInstructionDOTSyntax(t *testing.T) { renderDefaultDOT(t, "-Tcanon") }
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
		"stop":     buildStopReason(req, 5, ids),
		"commit":   buildCommitReason(req, 2, "/workspace/demo", ids),
		"failed":   buildFailedReviewReason(req, SessionState{FailedReviewCount: 1}, ids),
		"deferred": deferredReminderReason(buildStopReason(req, 5, ids), "/workspace/demo"),
		"injected": buildUserPromptReason(req, hookScope{TrackedRepoRoot: "/workspace/demo"}, []storage.ReviewJob{{ID: 7, GitRef: "abc"}}, ids),
	} {
		t.Run(name, func(t *testing.T) {
			for line := range strings.SplitSeq(reason, "\n") {
				if strings.Contains(line, "~~~") {
					assert.True(t, slices.Contains([]string{"~~~dot", "~~~"}, line), line)
				}
			}
			_, err := agentguide.LintDOT(reason)
			require.NoError(t, err)
		})
	}
}

func TestBuildPromptReasonCustomInstructionWithFenceIsVerbatim(t *testing.T) {
	custom := "Do this:\n\n~~~dot\ndigraph mine { a -> b; }\n~~~"
	assert.Equal(t, reminderPreamble+"\n\n"+custom+"\n\n5 Stop hooks reached.", buildStopReason(Request{Instruction: custom}, 5, nil))
}

func TestCustomDOTLabelWhitespaceIsPreserved(t *testing.T) {
	custom := strings.Replace(DefaultInstruction, "Finish it first", "Finish it\nfirst", 1)
	assert.False(t, IsBuiltinInstruction(custom))
	assert.Equal(t, custom, customInstruction(custom))
	assert.Equal(t, reminderPreamble+"\n\n"+custom+"\n\n5 Stop hooks reached.", buildStopReason(Request{Instruction: custom}, 5, nil))
}

func TestSavedShippedInstructionsUseCurrentWorkflow(t *testing.T) {
	for name, saved := range map[string]string{
		"former Grok": "Invoke the /roborev-fix skill now.",
		"current main": `Triage the review job IDs named in this reminder with the roborev-fix skill,
and only those IDs. Fix reachable defects with the smallest change that stays
inside the user's current task, decline or disprove the rest with a recorded
reason, and ask the user about anything that would grow the task. Then return
to the work this reminder interrupted.`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, buildStopReason(Request{Instruction: saved}, 5, nil), DefaultInstruction)
			assert.Empty(t, customInstruction(saved))
		})
	}
	custom := "Invoke the /roborev-fix skill after asking me."
	assert.Equal(t, custom, effectiveInstruction(custom))
}
