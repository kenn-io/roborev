package main

import (
	"testing"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
)

var (
	NewTestGitRepo        = clitest.NewGitRepo
	SetupWorktree         = clitest.SetupWorktree
	RepoCmd               = repoCmd
	ExecuteSearchCmd      = executeSearchCmd
	WriteSearchResponse   = writeSearchResponse
	EmptySearchResponse   = emptySearchResponse
	NewRootCmd            = newRootCmd
	ExecuteCLI            = cli.Execute
	DoctorCmd             = doctorCmd
	DoctorRepoRoot        = doctorRepoRoot
	SetupConfigEnv        = clitest.SetupConfigEnv
	MissingGooseConfig    = missingGooseConfig
	CheckAgentsCmd        = checkAgentsCmd
	CaptureOutput         = clitest.CaptureOutput
	SetupRepoWithWorktree = setupRepoWithWorktree
	TUICmd                = tuiCmd
	ResolveTUIFilters     = resolveTUIFilters
)

func KnownRepo(t *testing.T, path string) (string, error) {
	cmd := listCmd()
	cmd.SetContext(t.Context())
	return resolveKnownRepo(cmd, lifecycle.GetDaemonEndpoint(), path)
}
