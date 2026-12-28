package skills

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/autofix"
	"go.kenn.io/roborev/internal/testutil"
)

type agentCase struct {
	agent       Agent
	configDir   string
	legacyDir   string
	displayName string
}

var agentCases = []agentCase{
	{agent: AgentClaude, configDir: ".claude", legacyDir: ".claude", displayName: string(AgentClaude)},
	{agent: AgentCodex, configDir: ".codex", legacyDir: ".codex", displayName: string(AgentCodex)},
	{agent: AgentDroid, configDir: ".factory", legacyDir: ".factory", displayName: string(AgentDroid)},
}

func setupTestEnv(t *testing.T) string {
	t.Helper()
	tmpHome := t.TempDir()

	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)
	t.Setenv("HOMEDRIVE", "")
	t.Setenv("HOMEPATH", "")

	// Clear config-dir overrides so tests never touch a real agent config.
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")

	return tmpHome
}

func createMockSkill(t *testing.T, homeDir string, agent Agent, skill string) {
	t.Helper()
	spec, ok := lookupAgent(agent)
	require.True(t, ok, "unsupported agent %s", agent)
	dir := filepath.Join(homeDir, spec.configDirName, "skills", skill)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("old"), 0o644))
}

func expectedSkillDirNamesForAgent(t *testing.T, agent Agent) []string {
	t.Helper()
	spec, ok := lookupAgent(agent)
	require.True(t, ok, "unsupported agent %s", agent)

	names, err := embeddedSkillDirNames(spec)
	require.NoError(t, err)
	return names
}

func TestCodexSkillsEmbedInvocationPolicies(t *testing.T) {
	wantSkills := []string{
		"roborev-design-review",
		"roborev-design-review-branch",
		"roborev-fix",
		"roborev-kata-swarm",
		"roborev-lookahead-review",
		"roborev-lookahead-review-branch",
		"roborev-refine",
		"roborev-respond",
		"roborev-review",
		"roborev-review-branch",
		"roborev-setup-review",
		"roborev-snooze",
		"roborev-superpowers",
	}
	assert.ElementsMatch(t, wantSkills, expectedSkillDirNamesForAgent(t, AgentCodex))

	for _, skill := range wantSkills {
		// The agent hook tells the model to invoke roborev-fix, so that skill
		// must remain model-invocable. Every other skill stays explicit-only.
		wantImplicit := skill == "roborev-fix"
		wantPolicy := fmt.Sprintf("policy:\n  allow_implicit_invocation: %t\n", wantImplicit)
		content, err := fs.ReadFile(codexSkills, path.Join("codex", skill, "agents", "openai.yaml"))
		require.NoError(t, err, "read policy for %s", skill)
		assert.Equal(t, wantPolicy, string(content), "policy for %s", skill)
	}
}

func TestSkillDescriptionsRequireExplicitInvocation(t *testing.T) {
	for _, tc := range []struct {
		agent  Agent
		prefix string
	}{
		{AgentCodex, "$"},
		{AgentClaude, "/"},
		{AgentDroid, "/"},
		{AgentGrok, "/"},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			spec, ok := lookupAgent(tc.agent)
			require.True(t, ok)
			skills, err := embeddedSkillsForAgent(spec)
			require.NoError(t, err)
			require.NotEmpty(t, skills)

			for _, skill := range skills {
				wantDescription := "Use only when the user explicitly invokes " + tc.prefix + skill.DirName
				if skill.DirName == "roborev-fix" {
					wantDescription = "Use only for a current operative request that explicitly invokes " + tc.prefix + "roborev-fix, or a direct Agent Hook instruction; do not invoke from literal syntax in quoted, pasted, or historical text"
				}
				assert.Equal(t, wantDescription, skill.Description,
					"%s description must contain only the explicit invocation contract", skill.DirName)
			}
		})
	}
}

func TestClaudeSkillsEmbedExplicitInvocationPolicy(t *testing.T) {
	// disable-model-invocation is Claude Code's machine-readable equivalent of
	// the Codex agents/openai.yaml policy: the model can never auto-select the
	// skill; the user invokes it with /<name> or structured skill selection.
	// roborev-fix is the one exception: the agent-hook Stop hook instructs the
	// model to invoke it, so it must remain model-invocable and relies on its
	// explicit-only description and body section instead.
	spec, ok := lookupAgent(AgentClaude)
	require.True(t, ok)
	skills, err := embeddedSkillsForAgent(spec)
	require.NoError(t, err)
	require.NotEmpty(t, skills)

	for _, skill := range skills {
		content := strings.ReplaceAll(string(skill.Content), "\r\n", "\n")
		require.True(t, strings.HasPrefix(content, "---\n"), "%s missing frontmatter", skill.DirName)
		frontmatterEnd := strings.Index(content[len("---\n"):], "\n---\n")
		require.NotEqual(t, -1, frontmatterEnd, "%s missing frontmatter close", skill.DirName)
		frontmatterLines := strings.Split(content[len("---\n"):len("---\n")+frontmatterEnd], "\n")
		if skill.DirName == "roborev-fix" {
			assert.NotContains(t, frontmatterLines, "disable-model-invocation: true",
				"roborev-fix must stay model-invocable for the agent-hook instruction")
		} else {
			assert.Contains(t, frontmatterLines, "disable-model-invocation: true",
				"%s frontmatter must disable implicit model invocation", skill.DirName)
		}
	}
}

func TestPluginDefaultPromptsExplicitlyInvokeNamespacedSkills(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".codex-plugin", "plugin.json"))
	require.NoError(t, err)
	var manifest struct {
		Interface struct {
			DefaultPrompt []string `json:"defaultPrompt"`
		} `json:"interface"`
	}
	require.NoError(t, json.Unmarshal(data, &manifest))
	assert.Equal(t, []string{
		"Review the current branch with $roborev:roborev-review-branch.",
		"Fix open roborev findings with $roborev:roborev-fix.",
		"Respond to a roborev review with $roborev:roborev-respond.",
	}, manifest.Interface.DefaultPrompt)
}

func findResultByAgent(t *testing.T, results []InstallResult, agent Agent) *InstallResult {
	t.Helper()
	for i := range results {
		if results[i].Agent == agent {
			return &results[i]
		}
	}
	require.Condition(t, func() bool { return false }, "missing install result: no result found for agent %s", agent)
	return nil
}

func findStatusByAgent(t *testing.T, statuses []AgentStatus, agent Agent) AgentStatus {
	t.Helper()
	for _, status := range statuses {
		if status.Agent == agent {
			return status
		}
	}
	require.Condition(t, func() bool { return false }, "missing status for agent %s", agent)
	return AgentStatus{}
}

func requireResultCount(t *testing.T, results []InstallResult, want int) {
	t.Helper()

	require.Len(t, results, want, "unexpected install result count")
}

func resultMap(results []InstallResult) map[Agent]InstallResult {
	out := make(map[Agent]InstallResult, len(results))
	for _, result := range results {
		out[result.Agent] = result
	}
	return out
}

func assertSkillsInstalled(t *testing.T, homeDir string, tc agentCase) {
	t.Helper()

	skillsDir := filepath.Join(homeDir, tc.configDir, "skills")
	for _, skill := range expectedSkillDirNamesForAgent(t, tc.agent) {
		path := filepath.Join(skillsDir, skill, "SKILL.md")
		_, err := os.Stat(path)
		require.NoError(t, err, "expected %s to exist", path)
	}
}

func TestInstallClaudeSkipsWhenDirMissing(t *testing.T) {
	setupTestEnv(t)

	results, err := Install(nil)
	require.NoError(t, err, "Install failed")

	claudeResult := findResultByAgent(t, results, AgentClaude)
	assert.True(t, claudeResult.Skipped, "expected Claude to be skipped when ~/.claude doesn't exist")
	assert.Empty(t, claudeResult.Installed, "expected no installed skills")
}

func TestSharedSkillsDirectory(t *testing.T) {
	for _, mcp := range []bool{false, true} {
		t.Run(fmt.Sprintf("Claude-Codex/mcp=%t", mcp), func(t *testing.T) {
			home := setupTestEnv(t)
			dir := filepath.Join(home, ".claude", "skills")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			codex := filepath.Join(home, ".codex")
			require.NoError(t, os.MkdirAll(codex, 0o755))
			if err := os.Symlink(dir, filepath.Join(codex, "skills")); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			results, err := Install(&mcp)
			require.NoError(t, err)
			for _, agent := range []Agent{AgentClaude, AgentCodex} {
				result := findResultByAgent(t, results, agent)
				assert.Empty(t, result.Kept)
				status, ok := StatusForAgentMode(agent, &mcp)
				require.True(t, ok)
				require.NotEmpty(t, status.Skills)
				for name, state := range status.Skills {
					assert.Equal(t, SkillCurrent, state, name)
				}
			}
			path := skillInstallPath(dir, "roborev-fix")
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(data), "/roborev-fix or $roborev-fix")
			assert.Contains(t, string(data), "`$roborev:roborev-fix`, or structured skill selection")
			assert.NotContains(t, string(data), "disable-model-invocation:")
			assert.FileExists(t, filepath.Join(dir, "roborev-fix", "agents", "openai.yaml"))
			require.NoError(t, os.WriteFile(path, []byte("edited"), 0o644))
			results, err = Install(&mcp)
			require.NoError(t, err)
			for _, agent := range []Agent{AgentClaude, AgentCodex} {
				assert.Contains(t, findResultByAgent(t, results, agent).Kept, "roborev-fix")
			}
			data, err = os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, "edited", string(data))
		})
	}
	t.Run("Droid-Cursor", func(t *testing.T) {
		home := setupTestEnv(t)
		dir := filepath.Join(home, ".factory", "skills")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(home, ".cursor"), 0o755))
		if err := os.Symlink(dir, filepath.Join(home, ".cursor", "skills")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		policy := filepath.Join(dir, "roborev-fix", "agents", "openai.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(policy), 0o755))
		require.NoError(t, os.WriteFile(policy, []byte("private"), 0o644))
		_, err := Install(nil, Replace)
		require.NoError(t, err)
		got, err := os.ReadFile(policy)
		require.NoError(t, err)
		assert.Equal(t, "private", string(got))
		for _, name := range []string{"roborev-review", "roborev-snooze"} {
			data, err := os.ReadFile(skillInstallPath(dir, name))
			require.NoError(t, err)
			assert.Equal(t, name == "roborev-snooze", strings.Contains(string(data), "disable-model-invocation: true"), name)
		}
	})
	t.Run("Pi-Omp", func(t *testing.T) {
		home := setupTestEnv(t)
		for _, key := range []string{"PI_CONFIG_DIR", "PI_CODING_AGENT_DIR", "OMP_PROFILE", "PI_PROFILE"} {
			t.Setenv(key, "")
		}
		pi, _ := lookupAgent(AgentPi)
		omp, _ := lookupAgent(AgentOmp)
		dir, err := agentSkillsDir(home, pi)
		require.NoError(t, err)
		peer, err := agentSkillsDir(home, omp)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.MkdirAll(filepath.Dir(peer), 0o755))
		if err := os.Symlink(dir, peer); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		want, err := embeddedSkillsForAgent(pi)
		require.NoError(t, err)
		got, err := skillsForDir(omp, peer)
		require.NoError(t, err)
		require.Len(t, got, len(want))
		for i := range want {
			assert.Equal(t, want[i].Content, got[i].Content)
		}
	})
}

func TestInstallWhenDirExists(t *testing.T) {
	for _, tc := range agentCases {
		t.Run(tc.displayName, func(t *testing.T) {
			expectedSkills := expectedSkillDirNamesForAgent(t, tc.agent)
			tmpHome := setupTestEnv(t)
			agentDir := filepath.Join(tmpHome, tc.configDir)
			require.NoError(t, os.MkdirAll(agentDir, 0o755))

			results, err := Install(nil)
			require.NoError(t, err, "Install failed")

			res := findResultByAgent(t, results, tc.agent)
			assert.False(t, res.Skipped, "expected not to be skipped")
			assert.Len(t, res.Installed, len(expectedSkills))
			assertSkillsInstalled(t, tmpHome, tc)
		})
	}
}

func TestInstallWritesCodexInvocationPolicies(t *testing.T) {
	tmpHome := setupTestEnv(t)
	for _, tc := range agentCases {
		require.NoError(t, os.MkdirAll(filepath.Join(tmpHome, tc.configDir), 0o755))
	}

	_, err := Install(nil)
	require.NoError(t, err)

	for _, skill := range expectedSkillDirNamesForAgent(t, AgentCodex) {
		wantImplicit := skill == "roborev-fix"
		wantPolicy := fmt.Sprintf("policy:\n  allow_implicit_invocation: %t\n", wantImplicit)
		policyPath := filepath.Join(tmpHome, ".codex", "skills", skill, "agents", "openai.yaml")
		content, err := os.ReadFile(policyPath)
		require.NoError(t, err, "read installed policy for %s", skill)
		assert.Equal(t, wantPolicy, string(content), "installed policy for %s", skill)
	}
	for _, tc := range []agentCase{agentCases[0], agentCases[2]} {
		for _, skill := range expectedSkillDirNamesForAgent(t, tc.agent) {
			policyPath := filepath.Join(tmpHome, tc.configDir, "skills", skill, "agents", "openai.yaml")
			_, err := os.Stat(policyPath)
			assert.ErrorIs(t, err, os.ErrNotExist, "%s should not install Codex policy", tc.agent)
		}
	}
}

func TestCodexStatusRequiresCurrentPolicy(t *testing.T) {
	tmpHome := setupTestEnv(t)
	require.NoError(t, os.MkdirAll(filepath.Join(tmpHome, ".codex"), 0o755))
	_, err := Install(nil)
	require.NoError(t, err)

	skill := expectedSkillDirNamesForAgent(t, AgentCodex)[0]
	policyPath := filepath.Join(tmpHome, ".codex", "skills", skill, "agents", "openai.yaml")
	require.NoError(t, os.Remove(policyPath))
	status := findStatusByAgent(t, Status(), AgentCodex)
	assert.Equal(t, SkillOutdated, status.Skills[skill], "missing policy should be outdated when SKILL.md is present")
	assert.True(t, IsInstalled(AgentCodex), "SKILL.md should remain the installed-presence signal")

	require.NoError(t, os.MkdirAll(filepath.Dir(policyPath), 0o755))
	require.NoError(t, os.WriteFile(policyPath, []byte("policy:\n  allow_implicit_invocation: true\n"), 0o644))
	status = findStatusByAgent(t, Status(), AgentCodex)
	assert.Equal(t, SkillOutdated, status.Skills[skill], "changed policy should be outdated")
}

func TestUpdateAddsCodexPolicyToSkillOnlyInstall(t *testing.T) {
	tmpHome := setupTestEnv(t)
	skill := expectedSkillDirNamesForAgent(t, AgentCodex)[0]
	createMockSkill(t, tmpHome, AgentCodex, skill)

	results, err := Update(nil, Replace)
	require.NoError(t, err)
	findResultByAgent(t, results, AgentCodex)

	policyPath := filepath.Join(tmpHome, ".codex", "skills", skill, "agents", "openai.yaml")
	content, err := os.ReadFile(policyPath)
	require.NoError(t, err)
	assert.Equal(t, "policy:\n  allow_implicit_invocation: false\n", string(content))
}

func TestInstallHonorsConfigDirEnvOverride(t *testing.T) {
	tests := []struct {
		agent  Agent
		envVar string
	}{
		{agent: AgentClaude, envVar: "CLAUDE_CONFIG_DIR"},
		{agent: AgentCodex, envVar: "CODEX_HOME"},
	}

	for _, tt := range tests {
		t.Run(tt.envVar, func(t *testing.T) {
			expectedSkills := expectedSkillDirNamesForAgent(t, tt.agent)
			tmpHome := setupTestEnv(t)
			configDir := t.TempDir()
			t.Setenv(tt.envVar, configDir)

			results, err := Install(nil)
			require.NoError(t, err, "Install failed")

			res := findResultByAgent(t, results, tt.agent)
			assert.False(t, res.Skipped, "expected not to be skipped")
			assert.Equal(t, configDir, res.ConfigDir)
			assert.Len(t, res.Installed, len(expectedSkills))

			for _, skill := range expectedSkills {
				path := filepath.Join(configDir, "skills", skill, "SKILL.md")
				_, err := os.Stat(path)
				require.NoError(t, err, "expected %s to exist", path)
			}

			spec, ok := lookupAgent(tt.agent)
			require.True(t, ok)
			_, err = os.Stat(filepath.Join(tmpHome, spec.configDirName))
			assert.True(t, os.IsNotExist(err), "expected nothing under the home config dir")

			assert.True(t, IsInstalled(tt.agent), "expected IsInstalled to honor the override")

			for _, status := range Status() {
				if status.Agent != tt.agent {
					continue
				}
				assert.True(t, status.Available, "expected Status to honor the override")
				for _, skill := range expectedSkills {
					assert.Equal(t, SkillCurrent, status.Skills[skill])
				}
			}
		})
	}
}

func TestInstallSkipsWhenConfigDirEnvOverrideMissing(t *testing.T) {
	tmpHome := setupTestEnv(t)

	// The home config dir exists, but the override takes precedence.
	require.NoError(t, os.MkdirAll(filepath.Join(tmpHome, ".claude"), 0o755))
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("CLAUDE_CONFIG_DIR", missing)

	results, err := Install(nil)
	require.NoError(t, err, "Install failed")

	claudeResult := findResultByAgent(t, results, AgentClaude)
	assert.True(t, claudeResult.Skipped, "expected Claude to be skipped when the override dir doesn't exist")
	assert.Equal(t, missing, claudeResult.ConfigDir)

	_, err = os.Stat(filepath.Join(tmpHome, ".claude", "skills"))
	assert.True(t, os.IsNotExist(err), "expected no skills under the home config dir")
}

func TestInstallIdempotent(t *testing.T) {
	tmpHome := setupTestEnv(t)

	err := os.MkdirAll(filepath.Join(tmpHome, ".claude"), 0o755)
	require.NoError(t, err)

	results1, err := Install(nil)
	require.NoError(t, err, "First install failed: %v", err)

	expectedSkills := expectedSkillDirNamesForAgent(t, AgentClaude)

	claude1 := findResultByAgent(t, results1, AgentClaude)
	require.Len(t, claude1.Installed, len(expectedSkills), "first install: expected %d installed, got %d", len(expectedSkills), len(claude1.Installed))
	require.Empty(t, claude1.Updated, "first install: expected 0 updated, got %d", len(claude1.Updated))

	results2, err := Install(nil)
	require.NoError(t, err, "Second install failed: %v", err)

	claude2 := findResultByAgent(t, results2, AgentClaude)
	require.Empty(t, claude2.Installed, "second install: expected 0 installed, got %d", len(claude2.Installed))
	require.Len(t, claude2.Updated, len(expectedSkills), "second install: expected %d updated, got %d", len(expectedSkills), len(claude2.Updated))
}

func TestInstallToPathDefaultsToSelectedAgentDestination(t *testing.T) {
	for _, agent := range []Agent{AgentClaude, AgentDroid} {
		t.Run(string(agent), func(t *testing.T) {
			skillsDir := filepath.Join(t.TempDir(), "custom", "skills")
			expectedSkills := expectedSkillDirNamesForAgent(t, agent)

			result, err := InstallToPath(agent, skillsDir, nil)
			require.NoError(t, err)
			assert.Equal(t, agent, result.Agent)
			assert.Len(t, result.Installed, len(expectedSkills))
			assert.Empty(t, result.Updated)

			for _, skill := range expectedSkills {
				_, err := os.Stat(filepath.Join(skillsDir, skill, "SKILL.md"))
				require.NoError(t, err, "expected %s skill to be installed", skill)
			}
		})
	}
}

func TestInstallToPathWritesCodexPolicies(t *testing.T) {
	skillsDir := filepath.Join(t.TempDir(), "custom", "skills")

	result, err := InstallToPath(AgentCodex, skillsDir, nil)
	require.NoError(t, err)
	assert.Equal(t, AgentCodex, result.Agent)

	for _, skill := range expectedSkillDirNamesForAgent(t, AgentCodex) {
		policyPath := filepath.Join(skillsDir, skill, "agents", "openai.yaml")
		_, err := os.Stat(policyPath)
		require.NoError(t, err, "expected Codex policy for %s", skill)
	}
}

func TestInstallToPathIsIdempotent(t *testing.T) {
	skillsDir := filepath.Join(t.TempDir(), "skills")
	expectedSkills := expectedSkillDirNamesForAgent(t, AgentClaude)

	first, err := InstallToPath(AgentClaude, skillsDir, nil)
	require.NoError(t, err)
	assert.Len(t, first.Installed, len(expectedSkills))
	assert.Empty(t, first.Updated)

	second, err := InstallToPath(AgentClaude, skillsDir, nil)
	require.NoError(t, err)
	assert.Empty(t, second.Installed)
	assert.Len(t, second.Updated, len(expectedSkills))
}

func TestInstallToPathRemovesLegacySkills(t *testing.T) {
	skillsDir := filepath.Join(t.TempDir(), "skills")
	legacyDir := filepath.Join(skillsDir, "roborev-address")
	require.NoError(t, os.MkdirAll(legacyDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(legacyDir, "SKILL.md"), []byte("old"), 0o644))

	_, err := InstallToPath(AgentClaude, skillsDir, nil)
	require.NoError(t, err)

	_, err = os.Stat(legacyDir)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestInstallToPathRejectsUnsupportedAgentWithoutCreatingDestination(t *testing.T) {
	skillsDir := filepath.Join(t.TempDir(), "skills")

	_, err := InstallToPath(Agent("unknown"), skillsDir, nil)
	require.EqualError(t, err, `unsupported agent "unknown" (expected a supported hook agent)`)

	_, statErr := os.Stat(skillsDir)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestIsInstalled(t *testing.T) {
	type testCase struct {
		name        string
		agent       Agent
		setup       func(t *testing.T, home string)
		shouldExist bool
	}

	tests := []testCase{
		{
			name:        "Claude missing dir",
			agent:       AgentClaude,
			setup:       func(t *testing.T, h string) {},
			shouldExist: false,
		},
		{
			name:  "Claude dir exists no skills",
			agent: AgentClaude,
			setup: func(t *testing.T, h string) {
				err := os.MkdirAll(filepath.Join(h, ".claude"), 0o755)
				require.NoError(t, err)
			},
			shouldExist: false,
		},
		{
			name:        "Codex missing dir",
			agent:       AgentCodex,
			setup:       func(t *testing.T, h string) {},
			shouldExist: false,
		},
		{
			name:  "Codex dir exists no skills",
			agent: AgentCodex,
			setup: func(t *testing.T, h string) {
				err := os.MkdirAll(filepath.Join(h, ".codex"), 0o755)
				require.NoError(t, err)
			},
			shouldExist: false,
		},
	}

	for _, tc := range agentCases {
		for _, skill := range expectedSkillDirNamesForAgent(t, tc.agent) {
			s := skill
			agent := tc.agent
			tests = append(tests, testCase{
				name:        tc.displayName + " with skill " + s,
				agent:       agent,
				setup:       func(t *testing.T, h string) { createMockSkill(t, h, agent, s) },
				shouldExist: true,
			})
		}
	}

	tests = append(tests, testCase{
		name:  "unsupported agent",
		agent: Agent("unknown"),
		setup: func(t *testing.T, h string) {
			createMockSkill(t, h, AgentClaude, "roborev-fix")
			createMockSkill(t, h, AgentCodex, "roborev-fix")
		},
		shouldExist: false,
	})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpHome := setupTestEnv(t)
			if tt.setup != nil {
				tt.setup(t, tmpHome)
			}
			require.Equal(t, tt.shouldExist, IsInstalled(tt.agent), "IsInstalled(%s) = %v, want %v", tt.agent, IsInstalled(tt.agent), tt.shouldExist)
		})
	}
}

func TestInstallRemovesLegacySkills(t *testing.T) {
	for _, tc := range agentCases {
		t.Run(tc.displayName, func(t *testing.T) {
			tmpHome := setupTestEnv(t)

			require.NoError(t, os.MkdirAll(filepath.Join(tmpHome, tc.configDir), 0o755))
			createMockSkill(t, tmpHome, tc.agent, "roborev-address")

			_, err := Install(nil)
			require.NoError(t, err)

			legacyDir := filepath.Join(tmpHome, tc.legacyDir, "skills", "roborev-address")
			_, err = os.Stat(legacyDir)
			assert.True(t, os.IsNotExist(err), "expected legacy dir to be removed after install")

			assertSkillsInstalled(t, tmpHome, tc)
		})
	}
}

func TestUpdateRemovesLegacySkills(t *testing.T) {
	tmpHome := setupTestEnv(t)

	// Install a current skill so IsInstalled returns true
	createMockSkill(t, tmpHome, AgentClaude, "roborev-fix")

	// Plant the legacy skill
	legacyDir := filepath.Join(tmpHome, ".claude", "skills", "roborev-address")
	require.NoError(t, os.MkdirAll(legacyDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(legacyDir, "SKILL.md"), []byte("old"), 0o644))

	_, err := Update(nil)
	require.NoError(t, err)

	// Legacy skill should be removed
	_, err = os.Stat(legacyDir)
	assert.True(t, os.IsNotExist(err), "expected legacy roborev-address dir to be removed")
}

func TestUpdateLegacyOnlyInstall(t *testing.T) {
	for _, tc := range agentCases {
		t.Run(tc.displayName, func(t *testing.T) {
			expectedSkills := expectedSkillDirNamesForAgent(t, tc.agent)
			tmpHome := setupTestEnv(t)

			// User only has the deprecated skill — no current skills
			createMockSkill(t, tmpHome, tc.agent, "roborev-address")

			results, err := Update(nil)
			require.NoError(t, err)

			require.Len(t, results, 1)
			res := findResultByAgent(t, results, tc.agent)
			assert.Len(t, res.Installed, len(expectedSkills))

			// Legacy dir should be removed
			legacyDir := filepath.Join(tmpHome, tc.legacyDir, "skills", "roborev-address")
			_, err = os.Stat(legacyDir)
			assert.True(t, os.IsNotExist(err), "expected legacy dir to be removed")
		})
	}
}

func TestUpdateOnlyUpdatesInstalled(t *testing.T) {
	expectedSkillCount := len(expectedSkillDirNamesForAgent(t, AgentClaude))

	tests := []struct {
		name          string
		setup         func(t *testing.T, homeDir string)
		wantResults   int
		wantAgents    []Agent
		wantUpdated   int
		wantInstalled int
	}{
		{
			name: "updates Claude with fix skill only",
			setup: func(t *testing.T, homeDir string) {
				createMockSkill(t, homeDir, AgentClaude, "roborev-fix")

				err := os.MkdirAll(filepath.Join(homeDir, ".codex"), 0o755)
				require.NoError(t, err)
			},
			wantResults:   1,
			wantAgents:    []Agent{AgentClaude},
			wantUpdated:   1,
			wantInstalled: expectedSkillCount - 1,
		},
		{
			name: "updates Claude with respond skill only",
			setup: func(t *testing.T, homeDir string) {
				createMockSkill(t, homeDir, AgentClaude, "roborev-respond")
			},
			wantResults:   1,
			wantAgents:    []Agent{AgentClaude},
			wantUpdated:   1,
			wantInstalled: expectedSkillCount - 1,
		},
		{
			name: "updates Codex with fix skill only",
			setup: func(t *testing.T, homeDir string) {
				createMockSkill(t, homeDir, AgentCodex, "roborev-fix")
			},
			wantResults:   1,
			wantAgents:    []Agent{AgentCodex},
			wantUpdated:   1,
			wantInstalled: expectedSkillCount - 1,
		},
		{
			name: "updates Codex with respond skill only",
			setup: func(t *testing.T, homeDir string) {
				createMockSkill(t, homeDir, AgentCodex, "roborev-respond")
			},
			wantResults:   1,
			wantAgents:    []Agent{AgentCodex},
			wantUpdated:   1,
			wantInstalled: expectedSkillCount - 1,
		},
		{
			name: "updates both agents when both have skills",
			setup: func(t *testing.T, homeDir string) {
				createMockSkill(t, homeDir, AgentClaude, "roborev-fix")
				createMockSkill(t, homeDir, AgentCodex, "roborev-respond")
			},
			wantResults:   2,
			wantAgents:    []Agent{AgentClaude, AgentCodex},
			wantUpdated:   1,
			wantInstalled: expectedSkillCount - 1,
		},
		{
			name: "skips both when neither has skills",
			setup: func(t *testing.T, homeDir string) {
				err := os.MkdirAll(filepath.Join(homeDir, ".claude"), 0o755)
				require.NoError(t, err)
				err = os.MkdirAll(filepath.Join(homeDir, ".codex"), 0o755)
				require.NoError(t, err)
			},
			wantResults:   0,
			wantAgents:    []Agent{},
			wantUpdated:   0,
			wantInstalled: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpHome := setupTestEnv(t)
			tt.setup(t, tmpHome)

			results, err := Update(nil, Replace)
			require.NoError(t, err, "Update failed: %v", err)
			requireResultCount(t, results, tt.wantResults)

			if tt.wantResults > 0 {
				resultsByAgent := resultMap(results)
				for _, want := range tt.wantAgents {
					r, ok := resultsByAgent[want]
					require.True(t, ok, "expected %s in results", want)
					require.Len(t, r.Updated, tt.wantUpdated, "expected %d updated for %s, got %d", tt.wantUpdated, r.Agent, len(r.Updated))
					require.Len(t, r.Installed, tt.wantInstalled, "expected %d installed for %s, got %d", tt.wantInstalled, r.Agent, len(r.Installed))
				}
			}

			if tt.wantResults == 0 {
				assert.Empty(t, results)
			}
		})
	}
}

func TestListSkillsDeduplicatesAcrossAgents(t *testing.T) {
	skills, err := ListSkills()
	require.NoError(t, err)

	seen := make(map[string]bool)
	for _, skill := range skills {
		assert.False(t, seen[skill.DirName], "duplicate skill in ListSkills output: %s", skill.DirName)
		seen[skill.DirName] = true
	}
}

func TestListSkillsUsesFirstAgentMetadata(t *testing.T) {
	// When frontmatter differs across agents for the same skill,
	// ListSkills should return the first agent's (Claude's) metadata.
	skills, err := ListSkills()
	require.NoError(t, err)

	claudeSkillsByDir := make(map[string]embeddedSkill)
	claudeSpec := supportedAgents[0]
	require.Equal(t, AgentClaude, claudeSpec.agent, "first agent must be Claude for this test")

	embedded, err := embeddedSkillsForAgent(claudeSpec)
	require.NoError(t, err)
	for _, s := range embedded {
		claudeSkillsByDir[s.DirName] = s
	}

	for _, skill := range skills {
		cs, ok := claudeSkillsByDir[skill.DirName]
		if !ok {
			continue
		}
		assert.Equal(t, cs.Name, skill.Name,
			"skill %s: name should match first agent (Claude)", skill.DirName)
		assert.Equal(t, cs.Description, skill.Description,
			"skill %s: description should match first agent (Claude)", skill.DirName)
	}
}

func TestListSkillsReportsSupportedAgents(t *testing.T) {
	skills, err := ListSkills()
	require.NoError(t, err)

	skillsByDir := make(map[string]SkillInfo, len(skills))
	for _, skill := range skills {
		skillsByDir[skill.DirName] = skill
	}

	assert.ElementsMatch(t,
		[]Agent{AgentClaude, AgentCodex, AgentDroid, AgentGrok, AgentCopilot, AgentCursor, AgentGemini, AgentHermes, AgentOmp, AgentPi, AgentQwen, AgentZcode},
		skillsByDir["roborev-review"].SupportedAgents)
	assert.ElementsMatch(t,
		[]Agent{AgentClaude, AgentCodex, AgentDroid, AgentGrok, AgentCopilot, AgentCursor, AgentGemini, AgentHermes, AgentOmp, AgentPi, AgentQwen, AgentZcode},
		skillsByDir["roborev-lookahead-review"].SupportedAgents)
	assert.ElementsMatch(t,
		[]Agent{AgentClaude, AgentCodex, AgentDroid, AgentGrok, AgentCopilot, AgentCursor, AgentGemini, AgentHermes, AgentOmp, AgentPi, AgentQwen, AgentZcode},
		skillsByDir["roborev-lookahead-review-branch"].SupportedAgents)
}

func TestDirNameEnumerationDoesNotReadContent(t *testing.T) {
	// embeddedSkillDirNames only enumerates directories, so it must
	// succeed even when SKILL.md files are absent. This guards against
	// regressions that would make IsInstalled/Update depend on file reads.
	mockFS := fstest.MapFS{
		"agent/skill-a/.keep": &fstest.MapFile{Data: []byte("")},
		"agent/skill-b/.keep": &fstest.MapFile{Data: []byte("")},
	}
	spec := agentSpec{
		agent:         "mock",
		configDirName: ".mock",
		embedFS:       mockFS,
		embedDir:      "agent",
	}

	// embeddedSkillDirNames should succeed (only reads directory entries)
	names, err := embeddedSkillDirNames(spec)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"skill-a", "skill-b"}, names)

	// embeddedSkillsForAgent should fail (reads SKILL.md content)
	_, err = embeddedSkillsForAgent(spec)
	require.Error(t, err, "embeddedSkillsForAgent should fail when SKILL.md is missing")

	// currentInstalledSkillFilePaths should succeed via embeddedSkillDirNames
	home := t.TempDir()
	paths, err := currentInstalledSkillFilePaths(home, spec)
	require.NoError(t, err)
	require.Len(t, paths, 2)
	for _, p := range paths {
		assert.Contains(t, p, filepath.Join(home, ".mock", "skills"),
			"path should be under agent skills dir: %s", p)
		assert.Contains(t, p, "SKILL.md",
			"path should end with SKILL.md: %s", p)
	}
}

func TestCodexSkillsUseCodexProjectInstructions(t *testing.T) {
	spec, ok := lookupAgent(AgentCodex)
	require.True(t, ok)
	skills, err := embeddedSkillsForAgent(spec)
	require.NoError(t, err)
	require.NotEmpty(t, skills)
	for _, skill := range skills {
		assert.Contains(t, string(skill.Content), "AGENTS.md",
			"codex skill %s should reference Codex project instructions", skill.DirName)
	}
}

func TestDroidSkillsUseDroidAdaptations(t *testing.T) {
	// Droid skills are derived from the Codex skills (agent-agnostic, synchronous
	// --wait, no Claude-specific Task tool) with two Factory-specific
	// adaptations: slash invocation (/roborev-X, matching Factory's /skill-name
	// convention) and Factory-specific sandbox escalation wording.
	spec, ok := lookupAgent(AgentDroid)
	require.True(t, ok)
	skills, err := embeddedSkillsForAgent(spec)
	require.NoError(t, err)
	require.NotEmpty(t, skills)
	for _, s := range skills {
		content := string(s.Content)
		assert.NotContains(t, content, "$roborev", "droid skill %s must use /roborev slash invocation, not $roborev", s.DirName)
		assert.NotContains(t, content, "CLAUDE.md", "droid skill %s must reference AGENTS.md, not CLAUDE.md", s.DirName)
		assert.Contains(t, content, "AGENTS.md", "droid skill %s should reference AGENTS.md", s.DirName)
		assert.Contains(t, content, "/roborev-", "droid skill %s should use /roborev- slash invocation", s.DirName)
	}
}

func TestDerivedSkillFilesAreCurrent(t *testing.T) {
	derived, err := renderDerivedSkills(os.DirFS("."), true)
	require.NoError(t, err)
	// Skill generation should produce checked-in derived agent files.
	require.NotEmpty(t, derived)

	for relPath, want := range derived {
		got, err := os.ReadFile(filepath.FromSlash(relPath))
		require.NoError(t, err, "read checked-in derived skill %s", relPath)
		assert.Equal(t, string(want), string(got), "derived skill %s is stale; run `go generate ./internal/skills`", relPath)
	}
}

func TestGrokSkillsCapabilityParityAndLinks(t *testing.T) {
	// Capability set matches Droid (full derived surface), not the smaller
	// Claude install set — so review/design/lookahead cross-links resolve.
	droidSpec, ok := lookupAgent(AgentDroid)
	require.True(t, ok)
	droidNames, err := embeddedSkillDirNames(droidSpec)
	require.NoError(t, err)

	spec, ok := lookupAgent(AgentGrok)
	require.True(t, ok)
	grokNames, err := embeddedSkillDirNames(spec)
	require.NoError(t, err)
	assert.ElementsMatch(t, droidNames, grokNames)

	skills, err := embeddedSkillsForAgent(spec)
	require.NoError(t, err)
	require.NotEmpty(t, skills)

	installed := make(map[string]struct{}, len(skills))
	for _, s := range skills {
		installed[s.DirName] = struct{}{}
		content := string(s.Content)
		assert.NotContains(t, content, "$roborev", "grok skill %s must use /roborev slash invocation", s.DirName)
		assert.NotContains(t, content, "CLAUDE.md", "grok skill %s must reference AGENTS.md", s.DirName)
		assert.NotContains(t, content, "plugin\n`$roborev", "no Codex plugin namespace remains")
		assert.Contains(t, content, "/roborev-", "grok skill %s should use /roborev- slash invocation", s.DirName)
		assert.Contains(t, content, "AGENTS.md", "grok skill %s should reference AGENTS.md", s.DirName)
		if s.DirName == "roborev-fix" {
			assert.NotContains(t, content, "disable-model-invocation: true",
				"roborev-fix must stay model-invocable for agent hooks")
		} else {
			assert.Contains(t, content, "disable-model-invocation: true",
				"non-fix grok skills must be explicit-only")
		}
	}

	// Every /roborev-* cross-link in Grok skills must resolve to an installed skill.
	linkRE := regexp.MustCompile(`/roborev-[a-z0-9-]+`)
	for _, s := range skills {
		for _, m := range linkRE.FindAllString(string(s.Content), -1) {
			name := strings.TrimPrefix(m, "/")
			// Strip optional suffixes already matched as full skill names.
			_, ok := installed[name]
			assert.True(t, ok, "dangling skill link %s in %s", m, s.DirName)
		}
	}
}

func TestDerivedExplicitInvocationWordingUsesTargetAgent(t *testing.T) {
	derived, err := renderDerivedSkills(os.DirFS("."), false)
	require.NoError(t, err)

	for relPath, content := range derived {
		text := strings.Join(strings.Fields(string(content)), " ")
		skillName := path.Base(path.Dir(relPath))
		assert.NotContains(t, text, "structured Codex skill selection", "%s retains Codex-specific wording", relPath)
		assert.NotContains(t, text, "roborev:", "%s retains Codex plugin namespace", relPath)
		switch {
		case strings.HasPrefix(relPath, "droid/"):
			assert.Contains(t, text, "`/"+skillName+"`, or structured Factory skill selection", relPath)
			if skillName == "roborev-snooze" {
				assert.Contains(t, text, "disable-model-invocation: true",
					"roborev-snooze must be human-triggered only")
			} else {
				assert.NotContains(t, text, "disable-model-invocation",
					"%s must not carry model-invocation policy", relPath)
			}
		case strings.HasPrefix(relPath, "grok/"):
			assert.Contains(t, text, "`/"+skillName+"`, or structured Grok Build skill selection", relPath)
			if skillName == "roborev-fix" {
				assert.NotContains(t, text, "disable-model-invocation",
					"roborev-fix must stay model-invocable for the agent-hook instruction")
			} else {
				assert.Contains(t, text, "disable-model-invocation: true", "%s missing frontmatter policy", relPath)
			}
		default:
			assert.Contains(t, text, "`/"+skillName+"`, or structured Claude Code skill selection", relPath)
			if skillName == "roborev-fix" {
				assert.NotContains(t, text, "disable-model-invocation",
					"roborev-fix must stay model-invocable for the agent-hook instruction")
			} else {
				assert.Contains(t, text, "disable-model-invocation: true", "%s missing Claude frontmatter policy", relPath)
			}
		}
	}
}

func TestDerivedSandboxWordingUsesTargetAgent(t *testing.T) {
	derived, err := renderDerivedSkills(os.DirFS("."), false)
	require.NoError(t, err)

	for relPath, content := range derived {
		text := strings.Join(strings.Fields(string(content)), " ")
		if strings.HasPrefix(relPath, "droid/") || strings.HasPrefix(relPath, "grok/") {
			assert.Contains(t, text, "runtime's supported sandbox escalation mechanism", relPath)
			assert.NotContains(t, text, `sandbox_permissions: "require_escalated"`, relPath)
			assert.NotContains(t, text, "dangerouslyDisableSandbox: true", relPath)
		} else {
			assert.Contains(t, text, "dangerouslyDisableSandbox: true", relPath)
			assert.NotContains(t, text, `sandbox_permissions: "require_escalated"`, relPath)
		}
	}
}

// If the runtime policy heading and shipped skill drift apart, an Agent Hook
// invocation can supply policy the selected skill does not recognize.
func TestFixSkillsRecognizeRuntimeAutofixGuidelines(t *testing.T) {
	for _, agent := range []Agent{AgentClaude, AgentCodex, AgentDroid, AgentGrok} {
		t.Run(string(agent), func(t *testing.T) {
			spec, ok := lookupAgent(agent)
			require.True(t, ok)
			skills, err := embeddedSkillsForAgent(spec)
			require.NoError(t, err)

			var content string
			for _, skill := range skills {
				if skill.DirName == "roborev-fix" {
					content = string(skill.Content)
				}
			}
			require.NotEmpty(t, content)
			assert.Contains(t, content, autofix.GuidelinesHeading)
		})
	}
}

const wantReviewBranchRefSnippet = `read -r branch <<'ROBOREV_REF'
<branch>
ROBOREV_REF
if ! git rev-parse --verify --quiet --end-of-options "$branch" >/dev/null; then
  remote=
  remote_branch="${branch##*/}"
  remote_candidate="${branch%/*}"
  while :; do
    if [ "$remote_candidate" != "$branch" ] && git config --get "remote.$remote_candidate.url" >/dev/null; then
      remote="$remote_candidate"
      break
    fi
    case "$remote_candidate" in
      */*)
        remote_branch="${remote_candidate##*/}/$remote_branch"
        remote_candidate="${remote_candidate%/*}"
        ;;
      *)
        break
        ;;
    esac
  done
  if [ -n "$remote" ]; then
    git check-ref-format --branch "$remote_branch" >/dev/null || exit 1
    git fetch --quiet --refmap= -- "$remote" "refs/heads/$remote_branch:refs/remotes/$remote/$remote_branch" || exit 1
    branch="refs/remotes/$remote/$remote_branch"
  fi
  git rev-parse --verify --end-of-options "$branch" >/dev/null || exit 1
fi
roborev review --from-skill --branch --wait --base "$branch" [--type <type>] [--panel <name>|none]`

const wantReviewBranchFetchCommand = `git fetch --quiet --refmap= -- "$remote" "refs/heads/$remote_branch:refs/remotes/$remote/$remote_branch" || exit 1`

func reviewBranchRefSnippets(t *testing.T, agent Agent) []string {
	t.Helper()
	spec, ok := lookupAgent(agent)
	require.True(t, ok)
	skills, err := embeddedSkillsForAgent(spec)
	require.NoError(t, err)

	var snippets []string
	for _, skill := range skills {
		if skill.DirName != "roborev-review-branch" {
			continue
		}
		content := strings.ReplaceAll(string(skill.Content), "\r\n", "\n")
		for _, block := range strings.Split(content, "```bash\n")[1:] {
			body, _, ok := strings.Cut(block, "\n```")
			if ok && strings.Contains(body, "ROBOREV_REF") {
				snippets = append(snippets, body)
			}
		}
	}
	return snippets
}

type reviewBranchIssueArtifact struct {
	Body         string `json:"body"`
	Number       int    `json:"number"`
	URL          string `json:"url"`
	Reproduction struct {
		BaseRef string `json:"base_ref"`
	} `json:"reproduction"`
	ReproductionRef string `json:"-"`
}

//go:embed testdata/roborev-issue-442.json
var reviewBranchIssueFixture []byte

func loadReviewBranchIssueArtifact(t *testing.T) reviewBranchIssueArtifact {
	t.Helper()
	var artifact reviewBranchIssueArtifact
	require.NoError(t, json.Unmarshal(reviewBranchIssueFixture, &artifact))
	require.Equal(t, 442, artifact.Number)
	require.Equal(t, "https://github.com/kenn-io/roborev/issues/442", artifact.URL)

	refRE := regexp.MustCompile(`git rev-parse --verify -- ([A-Za-z0-9._/-]+)`)
	var reproductionRef string
	for _, match := range refRE.FindAllStringSubmatch(artifact.Body, -1) {
		if len(match) == 2 && match[1] == "upstream/main" {
			reproductionRef = match[1]
		}
	}
	require.Equal(t, "upstream/main", reproductionRef, "issue fixture must preserve the valid upstream/main reproduction")
	require.Equal(t, reproductionRef, artifact.Reproduction.BaseRef, "issue fixture base must bind to its declared reproduction")
	artifact.ReproductionRef = artifact.Reproduction.BaseRef
	return artifact
}

func TestReviewBranchSkillsShareOneRefValidationSnippet(t *testing.T) {
	wantCounts := map[Agent]int{
		AgentClaude: 2,
		AgentCodex:  1,
		AgentDroid:  1,
		AgentGrok:   1,
	}

	for _, agent := range []Agent{AgentClaude, AgentCodex, AgentDroid, AgentGrok} {
		t.Run(string(agent), func(t *testing.T) {
			snippets := reviewBranchRefSnippets(t, agent)
			require.Len(t, snippets, wantCounts[agent])
			for _, snippet := range snippets {
				assert.Equal(t, wantReviewBranchRefSnippet, snippet)
				assert.Contains(t, snippet, wantReviewBranchFetchCommand)
			}

			spec, ok := lookupAgent(agent)
			require.True(t, ok)
			skills, err := embeddedSkillsForAgent(spec)
			require.NoError(t, err)
			for _, skill := range skills {
				if skill.DirName == "roborev-review-branch" {
					assert.NotContains(t, string(skill.Content), "--verify -- ")
				}
			}
		})
	}
}

func TestReviewBranchSkillRefValidationBehavior(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skipf("bash unavailable: %v", err)
	}

	issueArtifact := loadReviewBranchIssueArtifact(t)
	upstreamRepo := testutil.InitTestRepo(t)
	upstreamRepo.CheckoutNewBranch("feature/x")
	upstreamRepo.CommitFile("nested-feature.txt", "nested feature", "nested feature commit")
	upstreamMainSHA := upstreamRepo.RevParse("main")
	upstreamFeatureSHA := upstreamRepo.HeadSHA()
	upstreamRepo.RunGit("tag", "upstream/feature/x", upstreamMainSHA)

	snippets := reviewBranchRefSnippets(t, AgentCodex)
	require.Len(t, snippets, 1)

	pwnPath := filepath.Join(t.TempDir(), "pwn")
	cases := []struct {
		name                      string
		ref                       string
		prepareFetchedRef         bool
		localTag                  bool
		maliciousFetchDestination bool
		wantSuccess               bool
		wantRun                   bool
		wantFetches               int
		wantRemoteRefs            map[string]string
	}{
		{name: "upstream_main", ref: issueArtifact.ReproductionRef, wantFetches: 1, wantSuccess: true, wantRun: true, wantRemoteRefs: map[string]string{"refs/remotes/upstream/main": upstreamMainSHA}},
		{name: "upstream_feature_x", ref: "upstream/feature/x", wantFetches: 1, wantSuccess: true, wantRun: true, wantRemoteRefs: map[string]string{"refs/remotes/upstream/feature/x": upstreamFeatureSHA}},
		{name: "slash_remote_main", ref: "team/upstream/main", wantFetches: 1, wantSuccess: true, wantRun: true, wantRemoteRefs: map[string]string{"refs/remotes/team/upstream/main": upstreamMainSHA}},
		{name: "origin_main_fetched", ref: "origin/main", prepareFetchedRef: true, wantSuccess: true, wantRun: true, wantRemoteRefs: map[string]string{"refs/remotes/origin/main": upstreamMainSHA}},
		{name: "malicious_remote_fetch_destination", ref: "origin/main", maliciousFetchDestination: true, wantFetches: 1, wantSuccess: true, wantRun: true, wantRemoteRefs: map[string]string{"refs/remotes/origin/main": upstreamMainSHA}},
		{name: "feat", ref: "feat", wantSuccess: true, wantRun: true},
		{name: "main", ref: "main", wantSuccess: true, wantRun: true},
		{name: "local_tag", ref: "release-v1", localTag: true, wantSuccess: true, wantRun: true},
		{name: "develop", ref: "develop"},
		{name: "upstream_ghost", ref: "upstream/ghost", wantFetches: 1},
		{name: "release_1_2", ref: "release/1.2"},
		{name: "nosuchremote_main", ref: "nosuchremote/main"},
		{name: "empty", ref: ""},
		{name: "slash_main", ref: "/main"},
		{name: "exec_id", ref: "--exec=id"},
		{name: "upload_pack", ref: "origin/--upload-pack=touch " + pwnPath},
		{name: "substitution_shape", ref: "origin/$(touch " + pwnPath + ")"},
		{name: "malformed_destination", ref: "origin/main:foo"},
		{name: "malformed_heads_destination", ref: "origin/main:refs/heads/pwn"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			work := testutil.InitTestRepo(t)
			work.CheckoutNewBranch("feat")
			work.CommitFile("feature.txt", "feature", "feature commit")
			work.AddRemote("upstream", filepath.ToSlash(upstreamRepo.Path()))
			work.AddRemote("origin", filepath.ToSlash(upstreamRepo.Path()))
			work.AddRemote("team/upstream", filepath.ToSlash(upstreamRepo.Path()))
			if tc.maliciousFetchDestination {
				work.RunGit("config", "remote.origin.fetch", "+refs/heads/main:refs/heads/pwn")
				work.RunGit("update-ref", "refs/heads/pwn", work.HeadSHA())
			}

			require.Empty(t, refsUnder(t, work, "refs/remotes/"), "remote refs must start unfetched")
			if tc.localTag {
				work.RunGit("tag", tc.ref, "main")
			}
			if tc.prepareFetchedRef {
				work.RunGit("fetch", "--quiet", "--", "origin", "main")
			}

			beforeHeadRefs := refsUnder(t, work, "refs/heads/")

			script := "fetch_log=.fetch-invocations\n" +
				"git() {\n" +
				"  if [ \"$1\" = fetch ]; then\n" +
				"    printf '%s\\n' \"$*\" >> \"$fetch_log\"\n" +
				"  fi\n" +
				"  command git \"$@\"\n" +
				"}\n" +
				strings.Replace(snippets[0], "<branch>", tc.ref, 1)
			script = strings.Replace(script, "roborev review --from-skill --branch --wait --base \"$branch\" [--type <type>] [--panel <name>|none]", `printf "ROBOREV_WOULD_RUN %s\n" "$branch"; git rev-parse --verify --end-of-options "$branch" > .review-base-sha`, 1)
			scriptPath := filepath.Join(t.TempDir(), "review-branch.sh")
			require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o600))

			var stdout, stderr strings.Builder
			cmd := exec.CommandContext(t.Context(), bash, scriptPath)
			cmd.Dir = work.Path()
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			runErr := cmd.Run()
			assert.Equal(t, tc.wantSuccess, runErr == nil, "stderr: %s", stderr.String())
			assert.Equal(t, tc.wantRun, strings.Contains(stdout.String(), "ROBOREV_WOULD_RUN"), "stdout: %s", stdout.String())

			if tc.wantRun {
				wantBase := tc.ref
				if tc.wantFetches > 0 {
					wantBase = "refs/remotes/" + tc.ref
				}
				assert.Equal(t, "ROBOREV_WOULD_RUN "+wantBase+"\n", stdout.String())
				baseSHA, err := os.ReadFile(filepath.Join(work.Path(), ".review-base-sha"))
				require.NoError(t, err)
				assert.Equal(t, work.RevParse(wantBase), strings.TrimSpace(string(baseSHA)))
			}
			if tc.name == "upstream_feature_x" {
				assert.Equal(t, upstreamMainSHA, work.RevParse("refs/tags/upstream/feature/x"))
				assert.NotEqual(t, upstreamMainSHA, upstreamFeatureSHA)
			}

			gotRemoteRefs := refsUnder(t, work, "refs/remotes/")
			if len(tc.wantRemoteRefs) == 0 {
				assert.Empty(t, gotRemoteRefs)
			} else {
				assert.Equal(t, tc.wantRemoteRefs, gotRemoteRefs)
			}
			assert.Equal(t, beforeHeadRefs, refsUnder(t, work, "refs/heads/"), "snippet must not change refs/heads")
			fetchLog, err := os.ReadFile(filepath.Join(work.Path(), ".fetch-invocations"))
			if err != nil {
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			gotFetches := strings.Count(string(fetchLog), "\n")
			assert.Equal(t, tc.wantFetches, gotFetches, "fetch invocation count")
			_, err = os.Stat(pwnPath)
			assert.Error(t, err)
		})
	}
}

// refsUnder returns the commit of each ref whose name starts with prefix.
func refsUnder(t *testing.T, repo *testutil.TestRepo, prefix string) map[string]string {
	t.Helper()
	opened, err := gogit.PlainOpen(repo.Root)
	require.NoError(t, err)
	refs, err := opened.References()
	require.NoError(t, err)
	found := map[string]string{}
	require.NoError(t, refs.ForEach(func(ref *plumbing.Reference) error {
		if strings.HasPrefix(ref.Name().String(), prefix) {
			found[ref.Name().String()] = ref.Hash().String()
		}
		return nil
	}))
	return found
}

// Every shipped block that validates a user-supplied ref must accept a real
// ref and reject a missing one. `git rev-parse --verify -- <ref>` treats the
// ref as a pathspec and rejects both, so the block could never succeed.
func TestSkillRefValidationBlocksAcceptValidRefs(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skipf("bash unavailable: %v", err)
	}

	work := testutil.InitTestRepo(t)
	work.CheckoutNewBranch("feat")
	work.CommitFile("feature.txt", "feature", "feature commit")

	fenceRE := regexp.MustCompile("(?s)```[a-z]*\n(.*?)\n```")
	refLineRE := regexp.MustCompile(`<<'ROBOREV_REF'\n[^\n]*\n`)
	roborevLineRE := regexp.MustCompile(`(?m)^roborev .*$`)

	run := func(t *testing.T, block, ref string) (bool, string) {
		script := refLineRE.ReplaceAllLiteralString(block, "<<'ROBOREV_REF'\n"+ref+"\n")
		script = roborevLineRE.ReplaceAllLiteralString(script, `printf 'ROBOREV_WOULD_RUN\n'`)
		cmd := exec.CommandContext(t.Context(), bash, "-c", script)
		cmd.Dir = work.Path()
		out, err := cmd.CombinedOutput()
		return err == nil && strings.Contains(string(out), "ROBOREV_WOULD_RUN"), string(out)
	}

	exercised := map[string]bool{}
	for _, agent := range []Agent{AgentClaude, AgentCodex, AgentDroid, AgentGrok} {
		spec, ok := lookupAgent(agent)
		require.True(t, ok)
		skills, err := embeddedSkillsForAgent(spec)
		require.NoError(t, err)
		for _, skill := range skills {
			content := strings.ReplaceAll(string(skill.Content), "\r\n", "\n")
			for i, match := range fenceRE.FindAllStringSubmatch(content, -1) {
				block := match[1]
				if !strings.Contains(block, "ROBOREV_REF") {
					continue
				}
				exercised[skill.DirName] = true
				t.Run(fmt.Sprintf("%s/%s/%d", agent, skill.DirName, i), func(t *testing.T) {
					ran, out := run(t, block, "main")
					assert.True(t, ran, "valid ref must pass validation: %s", out)
					ran, out = run(t, block, "no-such-ref")
					assert.False(t, ran, "missing ref must fail validation: %s", out)
				})
			}
		}
	}

	for _, name := range []string{
		"roborev-review",
		"roborev-design-review",
		"roborev-design-review-branch",
		"roborev-lookahead-review",
		"roborev-lookahead-review-branch",
		"roborev-refine",
		"roborev-review-branch",
	} {
		assert.True(t, exercised[name], "%s ref validation was not exercised", name)
	}
}

func TestDroidSkillsInstallToFactoryDir(t *testing.T) {
	// Droid skills install under ~/.factory/skills (Factory's personal skills
	// location), not ~/.droid, and are skipped when ~/.factory is absent so the
	// install stays opt-in for Factory users.
	t.Run("installs under .factory when present", func(t *testing.T) {
		tmpHome := setupTestEnv(t)
		require.NoError(t, os.MkdirAll(filepath.Join(tmpHome, ".factory"), 0o755))

		results, err := Install(nil)
		require.NoError(t, err)
		res := findResultByAgent(t, results, AgentDroid)
		assert.False(t, res.Skipped)
		for _, name := range expectedSkillDirNamesForAgent(t, AgentDroid) {
			_, err := os.Stat(filepath.Join(tmpHome, ".factory", "skills", name, "SKILL.md"))
			require.NoError(t, err, "expected %s skill to install under .factory", name)
		}
		_, err = os.Stat(filepath.Join(tmpHome, ".droid"))
		assert.True(t, os.IsNotExist(err), "no .droid dir should be created")
	})

	t.Run("skipped when .factory absent", func(t *testing.T) {
		setupTestEnv(t)
		results, err := Install(nil)
		require.NoError(t, err)
		res := findResultByAgent(t, results, AgentDroid)
		assert.True(t, res.Skipped, "Droid should be skipped when ~/.factory does not exist")
	})
}

func TestDroidSkillOperationsUseHomeEnvWhenUserHomeDirDiffers(t *testing.T) {
	envHome := t.TempDir()
	userHome := t.TempDir()
	t.Setenv("HOME", envHome)
	stubUserHomeDir(t, userHome)
	require.NoError(t, os.MkdirAll(filepath.Join(envHome, ".factory"), 0o755))

	results, err := Install(nil)
	require.NoError(t, err)
	droidInstall := findResultByAgent(t, results, AgentDroid)
	require.False(t, droidInstall.Skipped, "Droid should use HOME for Factory config discovery")
	assertSkillsInstalled(t, envHome, agentCase{
		agent:       AgentDroid,
		configDir:   ".factory",
		displayName: string(AgentDroid),
	})
	_, err = os.Stat(filepath.Join(userHome, ".factory"))
	require.ErrorIs(t, err, os.ErrNotExist)

	assert.True(t, IsInstalled(AgentDroid), "Droid installed detection should use HOME")

	updates, err := Update(nil)
	require.NoError(t, err)
	droidUpdate := findResultByAgent(t, updates, AgentDroid)
	assert.NotEmpty(t, droidUpdate.Updated, "Droid update should use HOME")

	var droidStatus AgentStatus
	for _, status := range Status() {
		if status.Agent == AgentDroid {
			droidStatus = status
		}
	}
	assert.True(t, droidStatus.Available, "Droid status should use HOME")
	for _, name := range expectedSkillDirNamesForAgent(t, AgentDroid) {
		assert.Equal(t, SkillCurrent, droidStatus.Skills[name])
	}
}

func stubUserHomeDir(t *testing.T, home string) {
	t.Helper()
	old := userHomeDir
	userHomeDir = func() (string, error) {
		return home, nil
	}
	t.Cleanup(func() {
		userHomeDir = old
	})
}

// MCP-mode skills still invoke the review CLI with agent attribution.
func TestBundledMCPSkillCommandsCarryFromSkill(t *testing.T) {
	for _, spec := range supportedAgents {
		t.Run(string(spec.agent), func(t *testing.T) {
			skills, err := embeddedSkillsForAgent(spec)
			require.NoError(t, err)
			dir := filepath.Join(t.TempDir(), "skills")
			_, err = InstallToPath(spec.agent, dir, new(true))
			require.NoError(t, err)
			mcpTotal := 0
			for _, skill := range skills {
				content, err := os.ReadFile(skillInstallPath(dir, skill.DirName))
				require.NoError(t, err)
				// MCP-mode instructions still shell out to roborev review, named in inline code spans.
				_, instructions, found := strings.Cut(string(content), mcpModeMarker)
				require.True(t, found, "MCP-mode %s", skill.DirName)
				spans := strings.Split(instructions, "`")
				for i := 1; i < len(spans); i += 2 {
					command := strings.Fields(spans[i])
					if len(command) == 0 || command[0] != "roborev" {
						continue
					}
					mcpTotal++
					require.GreaterOrEqual(t, len(command), 3, "MCP-mode %s: %s", skill.DirName, spans[i])
					assert.Equal(t, "--from-skill", command[2], "MCP-mode %s: %s", skill.DirName, spans[i])
				}
			}
			assert.NotZero(t, mcpTotal)
		})
	}
}

func TestStatusForAgentMode(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", home)
	dir := filepath.Join(home, "skills")
	_, err := InstallToPath(AgentClaude, dir, new(false))
	require.NoError(t, err)
	status, found := StatusForAgentMode(AgentClaude, new(true))
	require.True(t, found)
	assert.Contains(t, status.Skills, "roborev-review")
	assert.Equal(t, SkillOutdated, status.Skills["roborev-review"])
}

func TestOmpSkillsUseSkillPrefixedInvocations(t *testing.T) {
	render := func(agent Agent) string {
		spec, ok := lookupAgent(agent)
		require.True(t, ok)
		embedded, err := embeddedSkillsForAgent(spec)
		require.NoError(t, err)
		var out strings.Builder
		for _, skill := range embedded {
			out.Write(skill.Content)
		}
		return out.String()
	}

	omp := render(AgentOmp)
	assert.Contains(t, omp, "/skill:roborev-fix")
	assert.NotRegexp(t, `(^|[^:])/roborev-`, omp)
	assert.Equal(t, omp, render(AgentPi), "Pi and omp can share a skills directory")
	assert.Contains(t, render(AgentQwen), "/roborev-fix")
}

func TestInstallPreservesDifferingSkills(t *testing.T) {
	for _, tc := range []struct {
		name  string
		agent Agent
		file  string
	}{
		{"skill", AgentClaude, "SKILL.md"},
		{"policy", AgentCodex, "agents/openai.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			_, err := InstallToPath(tc.agent, dir, nil)
			require.NoError(t, err)
			file := filepath.Join(dir, "roborev-review", tc.file)
			require.NoError(t, os.WriteFile(file, []byte("personal"), 0o644))
			result, err := InstallToPath(tc.agent, dir, nil)
			require.NoError(t, err)
			assert.Equal(t, []string{"roborev-review"}, result.Kept)
			got, err := os.ReadFile(file)
			require.NoError(t, err)
			assert.Equal(t, "personal", string(got))
			result, err = InstallToPath(tc.agent, dir, nil, Replace)
			require.NoError(t, err)
			assert.Empty(t, result.Kept)
			got, err = os.ReadFile(file)
			require.NoError(t, err)
			assert.NotEqual(t, "personal", string(got))
		})
	}
}

func TestInstallReportsKeptSkillsAfterWriteFailure(t *testing.T) {
	dir := t.TempDir()
	_, err := InstallToPath(AgentClaude, dir, nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "roborev-review", "SKILL.md"), []byte("personal"), 0o644))
	blocked := filepath.Join(dir, "roborev-design-review-branch", "SKILL.md")
	require.NoError(t, os.Chmod(blocked, 0o444))
	if os.WriteFile(blocked, nil, 0o444) == nil {
		t.Skip("file permissions do not prevent writes")
	}
	result, err := InstallToPath(AgentClaude, dir, nil)
	require.ErrorContains(t, err, "roborev-design-review-branch/SKILL.md")
	assert.Equal(t, []string{"roborev-review"}, result.Kept)
}

func TestInstallPreservesUnreadableSkill(t *testing.T) {
	dir := t.TempDir()
	_, err := InstallToPath(AgentClaude, dir, nil)
	require.NoError(t, err)
	path := filepath.Join(dir, "roborev-review", "SKILL.md")
	require.NoError(t, os.WriteFile(path, []byte("personal"), 0o200))
	require.NoError(t, os.Chmod(path, 0o200))
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("file permissions do not prevent reading")
	}
	result, err := InstallToPath(AgentClaude, dir, nil)
	require.NoError(t, err)
	assert.Contains(t, result.Kept, "roborev-review")
	require.NoError(t, os.Chmod(path, 0o600))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "personal", string(got))
}

// Every shipped block that records a comment must deliver the text unchanged,
// whatever shell metacharacters it holds. The system bash is tested as well as
// the one on PATH because macOS ships bash 3.2, which misparses a heredoc
// nested in $(...).
func TestSkillCommentBlocksDeliverTextUnchanged(t *testing.T) {
	var shells []string
	if bash, err := exec.LookPath("bash"); err == nil {
		shells = append(shells, bash)
	}
	if _, err := os.Stat("/bin/bash"); err == nil && !slices.Contains(shells, "/bin/bash") {
		shells = append(shells, "/bin/bash")
	}
	if len(shells) == 0 {
		t.Skip("bash unavailable")
	}

	messages := map[string]string{
		"plain":                "- High a.go: Fix: go test ./... passes",
		"apostrophe":           "- High a.go: Fix: don't panic on nil",
		"double_quote":         `- High a.go: Fix: reject a lone " in names`,
		"parenthesis":          "- High a.go: Decline: a) intended, see `x`",
		"unbalanced_backtick":  "- High a.go: Invalid: the ` is literal",
		"command_substitution": "- High a.go: Fix: escape $(touch pwn) and `touch pwn`",
		"variable_backslash":   `- High a.go: Fix: keep $HOME and C:\new\table`,
		"multiline":            "- High a.go: Fix: isn't nil\n\n- Low b.go: Decline: (b) \"ok\"",
	}

	fenceRE := regexp.MustCompile("(?s)```[a-z]*\n(.*?)\n```")
	bodyRE := regexp.MustCompile(`(?s)(<<'ROBOREV_COMMENT'[^\n]*\n).*?(\nROBOREV_COMMENT\n)`)
	jobRE := regexp.MustCompile(`<(resolved_)?job_id>`)
	const stub = `roborev() {
  case "$1 $2" in
    "job comment")
      while [ "$#" -gt 1 ]; do
        if [ "$1" = -m ]; then printf '%s' "$2" > comment; fi
        shift
      done
      ;;
    "job close") : > closed ;;
  esac
}
`

	run := func(t *testing.T, shell, block, message string) {
		dir := t.TempDir()
		parts := bodyRE.FindStringSubmatchIndex(block)
		require.NotNil(t, parts, "comment text must be passed via a heredoc:\n%s", block)
		script := stub + jobRE.ReplaceAllLiteralString(block[:parts[3]]+message+block[parts[4]:], "7")

		cmd := exec.CommandContext(t.Context(), shell, "-c", script)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)

		got, err := os.ReadFile(filepath.Join(dir, "comment"))
		require.NoError(t, err, "comment was not recorded: %s", out)
		assert.Equal(t, message, strings.TrimSuffix(string(got), "\n"))
		assert.FileExists(t, filepath.Join(dir, "closed"))
		assert.NoFileExists(t, filepath.Join(dir, "pwn"), "comment text must not run as code")
	}

	exercised := map[string]bool{}
	for _, agent := range []Agent{AgentClaude, AgentCodex, AgentDroid, AgentGrok} {
		spec, ok := lookupAgent(agent)
		require.True(t, ok)
		skills, err := embeddedSkillsForAgent(spec)
		require.NoError(t, err)
		for _, skill := range skills {
			content := strings.ReplaceAll(string(skill.Content), "\r\n", "\n")
			for i, match := range fenceRE.FindAllStringSubmatch(content, -1) {
				if !strings.Contains(match[1], "roborev job comment") {
					continue
				}
				exercised[skill.DirName] = true
				for _, shell := range shells {
					for name, message := range messages {
						t.Run(fmt.Sprintf("%s/%s/%d/%s/%s", agent, skill.DirName, i, shell, name), func(t *testing.T) {
							run(t, shell, match[1], message)
						})
					}
				}
			}
		}
	}

	for _, name := range []string{"roborev-fix", "roborev-refine", "roborev-respond"} {
		assert.True(t, exercised[name], "%s comment block was not exercised", name)
	}
}

func TestAgentsWithFixAndRefine_UnknownAgentNoBlankLabel(t *testing.T) {
	// Unknown agent enum still produces a non-empty label (never "for ").
	statuses := []AgentStatus{
		{
			Agent:     Agent("future-agent"),
			Available: true,
			Skills: map[string]SkillState{
				"roborev-fix":    SkillCurrent,
				"roborev-refine": SkillCurrent,
			},
		},
	}
	got := AgentsWithFixAndRefine(statuses)
	require.Len(t, got, 1)
	assert.Equal(t, "future-agent", got[0])
	assert.NotContains(t, strings.Join(got, " and "), "  ")
}
