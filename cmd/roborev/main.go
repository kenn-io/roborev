package main

import (
	"os"
	// Embed the IANA timezone database as a last-resort fallback for
	// time.LoadLocation: releases are static CGO_ENABLED=0 binaries, and
	// Windows and minimal container images have no system zoneinfo, which
	// would make named timezones (e.g. [ci.quiet_hours] timezone) fail.
	_ "time/tzdata"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/ci"
	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/data"
	"go.kenn.io/roborev/cmd/roborev/export"
	"go.kenn.io/roborev/cmd/roborev/fix"
	"go.kenn.io/roborev/cmd/roborev/hooks"
	"go.kenn.io/roborev/cmd/roborev/internal/clihelp"
	"go.kenn.io/roborev/cmd/roborev/jobs"
	"go.kenn.io/roborev/cmd/roborev/report"
	"go.kenn.io/roborev/cmd/roborev/review"
	"go.kenn.io/roborev/cmd/roborev/service"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/cmd/roborev/setup"
)

func main() {
	if code := session.Run(newRootCmd(), os.Args[1:]); code != 0 {
		os.Exit(code)
	}
}

func newRootCmd() *cobra.Command {
	rootCmd := session.NewRoot()

	rootCmd.AddCommand(signingInitCmd())
	rootCmd.AddCommand(setup.InitCmd())
	rootCmd.AddCommand(setup.QuickstartCmd())
	rootCmd.AddCommand(review.ReviewCmd())
	rootCmd.AddCommand(hooks.PostCommitCmd())
	rootCmd.AddCommand(hooks.EnqueueCmd()) // hidden alias for backward compatibility
	rootCmd.AddCommand(jobs.WaitCmd())
	rootCmd.AddCommand(service.StatusCmd())
	rootCmd.AddCommand(jobs.SnoozeCmd())
	rootCmd.AddCommand(service.PauseCmd())
	rootCmd.AddCommand(service.UnpauseCmd())
	rootCmd.AddCommand(jobs.ListCmd())
	rootCmd.AddCommand(jobs.ShowCmd())
	rootCmd.AddCommand(jobs.SearchCmd())
	rootCmd.AddCommand(jobs.CommentCmd())
	rootCmd.AddCommand(jobs.RespondCmd()) // hidden alias for backward compatibility
	rootCmd.AddCommand(jobs.CloseCmd())
	rootCmd.AddCommand(jobs.CancelCmd())
	rootCmd.AddCommand(setup.InstallHookCmd())
	rootCmd.AddCommand(setup.UninstallHookCmd())
	rootCmd.AddCommand(service.DaemonCmd())
	rootCmd.AddCommand(jobs.StreamCmd())
	rootCmd.AddCommand(tuiCmd())
	rootCmd.AddCommand(service.UICmd())
	rootCmd.AddCommand(setup.MCPCmd())
	rootCmd.AddCommand(fix.RefineCmd())
	rootCmd.AddCommand(review.RunCmd())
	rootCmd.AddCommand(fix.AnalyzeCmd())
	rootCmd.AddCommand(report.InsightsCmd())
	rootCmd.AddCommand(fix.FixCmd())
	rootCmd.AddCommand(fix.CompactCmd())
	rootCmd.AddCommand(review.PromptCmd()) // hidden alias for backward compatibility
	rootCmd.AddCommand(export.ExportCmd())
	rootCmd.AddCommand(data.RepoCmd())
	rootCmd.AddCommand(setup.SkillsCmd())
	rootCmd.AddCommand(data.SyncCmd())
	rootCmd.AddCommand(hooks.RemapCmd())
	rootCmd.AddCommand(hooks.AgentHookCmd())
	rootCmd.AddCommand(review.CheckAgentsCmd())
	rootCmd.AddCommand(setup.DoctorCmd())
	rootCmd.AddCommand(fix.KataCmd())
	rootCmd.AddCommand(ci.Cmd())
	rootCmd.AddCommand(jobs.LogCmd())
	rootCmd.AddCommand(report.SummaryCmd())
	rootCmd.AddCommand(report.CostCmd())
	rootCmd.AddCommand(data.BackfillVerdictsCmd())
	rootCmd.AddCommand(data.LegacyReviewsCmd())
	rootCmd.AddCommand(setup.ConfigCmd())
	rootCmd.AddCommand(data.BackfillTokensCmd())
	rootCmd.AddCommand(service.UpdateCmd())
	rootCmd.AddCommand(versionCmd())
	rootCmd.AddCommand(verifyWebAssetsCmd())

	applyCommandGrammar(rootCmd)
	rootCmd.AddCommand(cliSearchCmd(rootCmd))
	clihelp.Apply(rootCmd, cli.StableCommandPath, canonicalCommandText)
	cli.ConfigureErrors(rootCmd)
	return rootCmd
}
