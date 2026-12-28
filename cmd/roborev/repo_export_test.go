package main

import (
	"testing"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/data"
	"go.kenn.io/roborev/cmd/roborev/jobs"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
)

var (
	NewTestGitRepo        = clitest.NewGitRepo
	SetupWorktree         = clitest.SetupWorktree
	RepoCmd               = data.RepoCmd
	NewRootCmd            = newRootCmd
	CaptureOutput         = clitest.CaptureOutput
	SetupRepoWithWorktree = clitest.SetupRepoWithWorktree
	TUICmd                = tuiCmd
	ResolveTUIFilters     = resolveTUIFilters
)

func KnownRepo(t *testing.T, path string) (string, error) {
	cmd := jobs.ListCmd()
	cmd.SetContext(t.Context())
	return session.ResolveKnownRepo(cmd, lifecycle.GetDaemonEndpoint(), path)
}
