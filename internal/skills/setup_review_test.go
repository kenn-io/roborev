package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
)

func TestInstallSetupReviewWorkflow(t *testing.T) {
	for _, agent := range Agents() {
		t.Run(string(agent), func(t *testing.T) {
			destination := t.TempDir()
			result, err := InstallToPath(agent, destination, nil)
			require.NoError(t, err)
			assert.Contains(t, result.Installed, "roborev-setup-review")
			content, err := os.ReadFile(filepath.Join(destination, "roborev-setup-review", "SKILL.md"))
			require.NoError(t, err)
			name, _ := parseFrontmatter(content)
			assert.Equal(t, "roborev-setup-review", name)
		})
	}
}

// Agents copy the setup skill's example into real configuration, so it must
// load and validate as roborev reads it, and its hook panel must resolve to the
// custom review types it names.
func TestSetupReviewConfigExampleValidates(t *testing.T) {
	repo := setupReviewExampleRepo(t, AgentCodex, "# .roborev.toml")
	repoCfg, err := config.LoadRepoConfig(repo)
	require.NoError(t, err)
	require.NotNil(t, repoCfg)
	require.NoError(t, config.ValidateEffectiveReviewConfig(nil, repoCfg))

	panel, ok := repoCfg.Review.Panels[repoCfg.Review.HookPanel]
	require.True(t, ok, "example hook panel %q is not defined", repoCfg.Review.HookPanel)
	require.NotEmpty(t, panel.Members)
	for _, member := range panel.Members {
		subagent, ok := repoCfg.Review.Subagents[member]
		require.True(t, ok, "panel member %s is not defined", member)
		_, ok = config.ResolveCustomReviewTypeFromConfig(subagent.ReviewType, repoCfg, nil)
		require.True(t, ok, "member %s uses undefined custom type %q", member, subagent.ReviewType)
	}

	// Custom types do not inherit review_agent. Resolve the example with
	// different generic defaults to ensure it follows the selected default
	// rather than pinning a reviewer in the example.
	for _, defaultAgent := range []string{"grok", "pi"} {
		t.Run(defaultAgent, func(t *testing.T) {
			assert := assert.New(t)
			members, _, err := config.ResolveCIPanel(
				repoCfg.Review.HookPanel,
				repoCfg,
				(&config.Config{ReviewAgent: "codex", DefaultAgent: defaultAgent}).ForRepo(repo),
			)
			require.NoError(t, err)
			require.NotEmpty(t, members)
			for _, member := range members {
				assert.Equal(defaultAgent, member.Agent,
					"custom reviewer %s should follow default_agent", member.Name)
			}
		})
	}
}

func setupReviewExampleRepo(t *testing.T, agent Agent, marker string) string {
	t.Helper()
	spec, ok := lookupAgent(agent)
	require.True(t, ok)
	embedded, err := embeddedSkillsForAgent(spec)
	require.NoError(t, err)
	var content []byte
	for _, skill := range embedded {
		if skill.DirName == "roborev-setup-review" {
			content = skill.Content
			break
		}
	}
	require.NotEmpty(t, content, "roborev-setup-review skill not found for %s", agent)
	example := setupReviewTOMLExample(t, string(content), marker)
	repo := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte(example), 0o644))
	return repo
}

// setupReviewTOMLExample returns the one fenced TOML block whose first line is
// the given file marker comment.
func setupReviewTOMLExample(t *testing.T, content, marker string) string {
	t.Helper()
	var matches []string
	var block []string
	inTOML := false
	for line := range strings.SplitSeq(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		switch {
		case !inTOML && strings.TrimSpace(line) == "```toml":
			inTOML = true
			block = block[:0]
		case inTOML && strings.TrimSpace(line) == "```":
			inTOML = false
			if len(block) > 0 && strings.TrimSpace(block[0]) == marker {
				matches = append(matches, strings.Join(block, "\n")+"\n")
			}
		case inTOML:
			block = append(block, line)
		}
	}
	require.Len(t, matches, 1, "want exactly one TOML example marked %q", marker)
	return matches[0]
}

// Each distinct embedded setup workflow proposes loadable experiment settings.
func TestSetupReviewExperimentExampleValidates(t *testing.T) {
	for _, agent := range []Agent{AgentClaude, AgentCodex, AgentDroid, AgentGrok} {
		t.Run(string(agent), func(t *testing.T) {
			repo := setupReviewExampleRepo(t, agent, "# Experiment with an immutable success bar")
			cfg, raw, err := config.LoadRepoConfigWithRaw(repo)
			require.NoError(t, err)
			require.NoError(t, config.ValidateRepoExperimentConfigs(cfg, raw, nil))
			selection, err := config.SelectReviewExperiment(config.ExperimentSelectionInput{Workflow: config.ExperimentWorkflowReview, Subject: config.ExperimentSubject{Repository: "example/project", Branch: "topic"}, Repo: cfg, RawRepo: raw})
			require.NoError(t, err)
			require.NotNil(t, selection.Assignment)
			require.NotNil(t, cfg.Experiments["session-v1"].Success)
		})
	}
}
