package main

import (
	"os"
	// Embed the IANA timezone database as a last-resort fallback for
	// time.LoadLocation: releases are static CGO_ENABLED=0 binaries, and
	// Windows and minimal container images have no system zoneinfo, which
	// would make named timezones (e.g. [ci.quiet_hours] timezone) fail.
	_ "time/tzdata"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/fix"
	"go.kenn.io/roborev/cmd/roborev/internal/clihelp"
	"go.kenn.io/roborev/cmd/roborev/session"
)

func main() {
	session.SnapshotCLIConsent()
	code := cli.Execute(newRootCmd(), os.Args[1:])
	session.WaitCLIUse()
	if code != 0 {
		os.Exit(code)
	}
}

func newRootCmd() *cobra.Command {
	rootCmd := session.NewRoot()

	rootCmd.AddCommand(signingInitCmd())
	rootCmd.AddCommand(initCmd())
	rootCmd.AddCommand(quickstartCmd())
	rootCmd.AddCommand(reviewCmd())
	rootCmd.AddCommand(postCommitCmd())
	rootCmd.AddCommand(enqueueCmd()) // hidden alias for backward compatibility
	rootCmd.AddCommand(waitCmd())
	rootCmd.AddCommand(statusCmd())
	rootCmd.AddCommand(snoozeCmd())
	rootCmd.AddCommand(pauseCmd())
	rootCmd.AddCommand(unpauseCmd())
	rootCmd.AddCommand(listCmd())
	rootCmd.AddCommand(showCmd())
	rootCmd.AddCommand(searchCmd())
	rootCmd.AddCommand(commentCmd())
	rootCmd.AddCommand(respondCmd()) // hidden alias for backward compatibility
	rootCmd.AddCommand(closeCmd())
	rootCmd.AddCommand(cancelCmd())
	rootCmd.AddCommand(installHookCmd())
	rootCmd.AddCommand(uninstallHookCmd())
	rootCmd.AddCommand(daemonCmd())
	rootCmd.AddCommand(streamCmd())
	rootCmd.AddCommand(tuiCmd())
	rootCmd.AddCommand(uiCmd())
	rootCmd.AddCommand(mcpCmd())
	rootCmd.AddCommand(fix.RefineCmd())
	rootCmd.AddCommand(runCmd())
	rootCmd.AddCommand(fix.AnalyzeCmd())
	rootCmd.AddCommand(insightsCmd())
	rootCmd.AddCommand(fix.FixCmd())
	rootCmd.AddCommand(fix.CompactCmd())
	rootCmd.AddCommand(promptCmd()) // hidden alias for backward compatibility
	rootCmd.AddCommand(exportCmd())
	rootCmd.AddCommand(repoCmd())
	rootCmd.AddCommand(skillsCmd())
	rootCmd.AddCommand(syncCmd())
	rootCmd.AddCommand(remapCmd())
	rootCmd.AddCommand(agentHookCmd())
	rootCmd.AddCommand(checkAgentsCmd())
	rootCmd.AddCommand(doctorCmd())
	rootCmd.AddCommand(fix.KataCmd())
	rootCmd.AddCommand(ciCmd())
	rootCmd.AddCommand(logCmd())
	rootCmd.AddCommand(summaryCmd())
	rootCmd.AddCommand(costCmd())
	rootCmd.AddCommand(backfillVerdictsCmd())
	rootCmd.AddCommand(legacyReviewsCmd())
	rootCmd.AddCommand(configCmd())
	rootCmd.AddCommand(backfillTokensCmd())
	rootCmd.AddCommand(updateCmd())
	rootCmd.AddCommand(versionCmd())
	rootCmd.AddCommand(verifyWebAssetsCmd())

	applyCommandGrammar(rootCmd)
	rootCmd.AddCommand(cliSearchCmd(rootCmd))
	clihelp.Apply(rootCmd, cli.StableCommandPath, canonicalCommandText)
	cli.ConfigureErrors(rootCmd)
	return rootCmd
}
