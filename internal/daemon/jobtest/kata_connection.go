package jobtest

import (
	"testing"

	"go.kenn.io/roborev/internal/kata/katafake"
	"go.kenn.io/roborev/internal/testutil"
)

// BindToReviews commits a Kata binding to repo and registers the alias Kata
// derives from its Git remote for project "reviews", as `kata init` does.
func BindToReviews(t *testing.T, repo *testutil.TestRepo, fake *katafake.Server) {
	t.Helper()
	repo.RunGit("remote", "add", "origin", "https://code.example/team/feature.git")
	repo.WriteFile(".kata.toml", "version = 1\n[project]\nname = \"reviews\"\n")
	fake.RegisterAlias("code.example/team/feature", 7)
}
