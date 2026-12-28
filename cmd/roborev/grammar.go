package main

import (
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/data"
	"go.kenn.io/roborev/cmd/roborev/fix"
	"go.kenn.io/roborev/cmd/roborev/hooks"
	"go.kenn.io/roborev/cmd/roborev/jobs"
	"go.kenn.io/roborev/cmd/roborev/report"
	"go.kenn.io/roborev/cmd/roborev/review"
	"go.kenn.io/roborev/cmd/roborev/service"
	"go.kenn.io/roborev/cmd/roborev/setup"
)

// Constructors give both spellings independent flag values, completion
// callbacks, and execution state, without copying Cobra's private state.
var commandMoves = []struct {
	legacy, canonical string
	newCommand        func() *cobra.Command
}{
	{"list", "job list", jobs.ListCmd},
	{"show", "job show", jobs.ShowCmd},
	{"wait", "job wait", jobs.WaitCmd},
	{"search", "job search", jobs.SearchCmd},
	{"comment", "job comment", jobs.CommentCmd},
	{"close", "job close", jobs.CloseCmd},
	{"cancel", "job cancel", jobs.CancelCmd},
	{"stream", "job stream", jobs.StreamCmd},
	{"log", "job log", jobs.LogCmd},
	{"compact", "job compact", fix.CompactCmd},
	{"status", "daemon status", service.StatusCmd},
	{"pause", "daemon pause", service.PauseCmd},
	{"unpause", "daemon resume", service.UnpauseCmd},
	{"install-hook", "hook install", setup.InstallHookCmd},
	{"uninstall-hook", "hook uninstall", setup.UninstallHookCmd},
	{"check-agents", "agent check", review.CheckAgentsCmd},
	{"skills", "agent skills", setup.SkillsCmd},
	{"agent-hook", "agent hook", hooks.AgentHookCmd},
	{"snooze", "agent hook snooze", jobs.SnoozeCmd},
	{"summary", "report summary", report.SummaryCmd},
	{"cost", "report cost", report.CostCmd},
	{"insights", "report insights", report.InsightsCmd},
	{"backfill-tokens", "storage backfill-tokens", data.BackfillTokensCmd},
	{"backfill-verdicts", "storage backfill-verdicts", data.BackfillVerdictsCmd},
	{"legacy-reviews", "storage legacy-reviews", data.LegacyReviewsCmd},
	{"signing-init", "signing init", signingInitCmd},
}

func applyCommandGrammar(root *cobra.Command) {
	for _, group := range []struct{ name, short, long, example string }{
		{"job", "Find, read and manage review jobs", "Inspect review jobs and their findings, wait for completion, and record how findings were resolved. Job IDs belong to the selected daemon.", "  roborev job list\n  roborev job show --job 42"},
		{"hook", "Manage automatic review Git hooks", "Install or remove Git hooks that enqueue reviews after commits. Coding-agent harness callbacks live under agent hook.", "  roborev hook install\n  roborev hook install repair"},
		{"agent", "Check agents and manage their integrations", "Check available AI providers and manage bundled skills and coding-agent harness callbacks. Git hooks live under hook.", "  roborev agent check\n  roborev agent hook status"},
		{"report", "Summarize review activity, costs and insights", "Read aggregate review activity and cost reports, or ask an agent for insights grounded in review history.", "  roborev report summary\n  roborev report cost"},
		{"storage", "Repair and migrate stored review data", "Backfill missing review metadata or convert historical Markdown reviews through the daemon. Inspect each command's help before changing stored data.", "  roborev storage backfill-tokens --dry-run\n  roborev storage legacy-reviews export"},
		{"signing", "Set up remote reader signing keys", "Create private signing keys for remote readers. Configure server grants separately before enabling remote access.", "  roborev signing init --secret-file ./reader.key"},
	} {
		root.AddCommand(&cobra.Command{Use: group.name, Short: group.short, Long: group.long, Example: group.example})
	}
	cli.DirectCommand(root, "agent").AddCommand(setup.AgentSetupCmd())
	cli.DirectCommand(root, "report").AddCommand(report.ReportExperimentCmd())
	for _, move := range commandMoves {
		legacy := cli.DirectCommand(root, move.legacy)
		if legacy == nil {
			panic("missing legacy command: " + move.legacy)
		}
		legacy.Hidden = true
		if legacy.Annotations == nil {
			legacy.Annotations = map[string]string{}
		}
		legacy.Annotations[cli.ReplacementAnnotation] = move.canonical

		parts := strings.Fields(move.canonical)
		parent := root
		for _, name := range parts[:len(parts)-1] {
			parent = cli.DirectCommand(parent, name)
			if parent == nil {
				panic("missing command group: " + move.canonical)
			}
		}
		name := parts[len(parts)-1]
		canonical := cli.DirectCommand(parent, name)
		if canonical == nil {
			canonical = move.newCommand()
			_, synopsis, _ := strings.Cut(canonical.Use, " ")
			canonical.Use = name
			if synopsis != "" {
				canonical.Use += " " + synopsis
			}
			parent.AddCommand(canonical)
		} else if move.canonical != "daemon status" {
			panic("duplicate command: " + move.canonical)
		}
		if canonical.Annotations == nil {
			canonical.Annotations = map[string]string{}
		}
		canonical.Annotations[cli.LegacyPathAnnotation] = "roborev " + move.legacy
	}
	// Keep the existing respond alias alongside the moved comment command.
	respond := cli.DirectCommand(root, "respond")
	respond.Hidden = true
	respond.Annotations = map[string]string{cli.ReplacementAnnotation: "job comment"}
}

// Rewrite command references in help, including commands embedded in examples.
// Canonical paths begin with domain nouns, so replacements do not cascade.
func canonicalCommandText(text string) string {
	for _, move := range commandMoves {
		text = strings.ReplaceAll(text, "roborev "+move.legacy, "roborev "+move.canonical)
	}
	return text
}
