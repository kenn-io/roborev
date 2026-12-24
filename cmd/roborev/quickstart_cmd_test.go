package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/skills"
)

func TestCheckConfiguredAgentRequiresNonEmptyGlobalDefault(t *testing.T) {
	assert := assert.New(t)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := newTempGitRepo(t)

	// No global config and no repo agent: not configured.
	assert.Equal(statusMissing, checkConfiguredAgent(repo, true, "codex").Status)

	// Global config present but default_agent empty: still not configured
	// (must match the repo check, which requires a non-empty agent).
	cfgPath := config.GlobalConfigPath()
	require.NoError(t, os.WriteFile(cfgPath, []byte("default_agent = \"\"\n"), 0o600))
	assert.Equal(statusMissing, checkConfiguredAgent(repo, true, "codex").Status)

	// Global config with a non-empty default_agent: configured.
	require.NoError(t, os.WriteFile(cfgPath, []byte("default_agent = \"codex\"\n"), 0o600))
	assert.Equal(statusOK, checkConfiguredAgent(repo, true, "codex").Status)
}

func TestDetectStateUsesGlobalWorkflowReviewAgent(t *testing.T) {
	setupFastPolling(t)
	assert := assert.New(t)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := newTempGitRepo(t)

	require.NoError(t, os.WriteFile(
		config.GlobalConfigPath(),
		[]byte("review_agent = \"claude-code\"\n"),
		0o600,
	))

	state := detectState(t.Context(), repo, true)
	configured := quickstartCheckByID(t, state, "configured_agent")
	repoConfig := quickstartCheckByID(t, state, "repo_config")

	assert.Equal(statusOK, configured.Status)
	assert.Contains(configured.Details, "claude-code")
	assert.Equal("roborev init --agent claude-code", repoConfig.FixCommand)
}

func TestCheckConfiguredAgentAcceptsRepoLevelReviewAgent(t *testing.T) {
	repo := newTempGitRepo(t)
	require.NoError(t, os.WriteFile(
		filepath.Join(repo, ".roborev.toml"),
		[]byte("review_agent_thorough = \"claude-code\"\n"),
		0o644,
	))

	check := checkConfiguredAgent(repo, true, "claude-code")

	assert.Equal(t, statusOK, check.Status)
	assert.Contains(t, check.Details, "claude-code")
}

func TestCheckRepoConfigUsesResolvedRepoConfigPath(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	mainRepo := newTempGitRepo(t)
	configureTempGitIdentity(t, mainRepo)
	require.NoError(t, os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("test\n"), 0o644))
	cmd := exec.CommandContext(t.Context(), "git", "add", "README.md")
	cmd.Dir = mainRepo
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	cmd = exec.CommandContext(t.Context(), "git", "commit", "-m", "initial")
	cmd.Dir = mainRepo
	output, err = cmd.CombinedOutput()
	require.NoError(t, err, string(output))

	require.NoError(t, os.WriteFile(
		filepath.Join(mainRepo, ".roborev.toml"),
		[]byte("agent = \"codex\"\n"),
		0o644,
	))

	worktree := filepath.Join(t.TempDir(), "linked")
	cmd = exec.CommandContext(t.Context(), "git", "worktree", "add", worktree)
	cmd.Dir = mainRepo
	output, err = cmd.CombinedOutput()
	require.NoError(t, err, string(output))

	check := checkRepoConfig(worktree, true, "codex")

	assert.Equal(t, statusOK, check.Status)
	assert.Contains(t, check.Details, ".roborev.toml present")
}

func TestCheckRepoConfigReportsInvalidConfigAsUnknown(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := newTempGitRepo(t)
	require.NoError(t, os.WriteFile(
		filepath.Join(repo, ".roborev.toml"),
		[]byte("agent = \n"),
		0o644,
	))

	check := checkRepoConfig(repo, true, "codex")

	assert.Equal(t, statusUnknown, check.Status)
	assert.Contains(t, check.Details, "could not read .roborev.toml")
}

func TestCheckSkillsRequiresFixAndRefineSkillNamesForOneAgent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOMEDRIVE", "")
	t.Setenv("HOMEPATH", "")

	writeQuickstartSkill(t, home, ".claude", "roborev-address")
	assert.Equal(t, statusMissing, checkSkills().Status)

	writeQuickstartSkill(t, home, ".claude", "roborev-fix")
	assert.Equal(t, statusMissing, checkSkills().Status)

	writeQuickstartSkill(t, home, ".claude", "roborev-refine")
	check := checkSkills()
	assert.Equal(t, statusOK, check.Status)
	assert.Contains(t, check.Details, "Claude Code")
}

func TestCheckSkillsAcceptsAgentFixAndRefine(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dir         string
		envKey      string
		wantDetails string
	}{
		{name: "codex", dir: ".codex", wantDetails: "Codex"},
		{name: "grok", dir: ".grok", envKey: "GROK_HOME", wantDetails: "Grok Build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("HOMEDRIVE", "")
			t.Setenv("HOMEPATH", "")
			if tc.envKey != "" {
				t.Setenv(tc.envKey, filepath.Join(home, tc.dir))
			}

			writeQuickstartSkill(t, home, tc.dir, "roborev-fix")
			writeQuickstartSkill(t, home, tc.dir, "roborev-refine")

			check := checkSkills()

			assert.Equal(t, statusOK, check.Status)
			assert.Contains(t, check.Details, tc.wantDetails)
		})
	}
}

func TestAgentsWithRequiredQuickstartSkills_UnknownAgentNoBlankLabel(t *testing.T) {
	// Unknown agent enum still produces a non-empty label (never "for ").
	statuses := []skills.AgentStatus{
		{
			Agent:     skills.Agent("future-agent"),
			Available: true,
			Skills: map[string]skills.SkillState{
				"roborev-fix":    skills.SkillCurrent,
				"roborev-refine": skills.SkillCurrent,
			},
		},
	}
	got := agentsWithRequiredQuickstartSkills(statuses)
	require.Len(t, got, 1)
	assert.Equal(t, "future-agent", got[0])
	assert.NotContains(t, strings.Join(got, " and "), "  ")
}

func TestQuickstartCheckIDsStableNine(t *testing.T) {
	assert.Equal(t, []string{
		"daemon_running",
		"post_commit_hook",
		"repo_registered",
		"repo_config",
		"configured_agent",
		"agent_hook_claude",
		"agent_hook_codex",
		"agent_hook_grok",
		"skills_installed",
	}, quickstartCheckIDs)
}

func TestCheckAgentHookGrokFixCommand(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing-hooks.json")
	check := checkAgentHook("agent_hook_grok", path, "grok", "roborev agent-hook install --agent grok")
	assert.Equal(t, statusMissing, check.Status)
	assert.Equal(t, "roborev agent-hook install --agent grok", check.FixCommand)
}

func TestCheckAgentHookRecognizesInstalledGrokHook(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	content := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"roborev agent-hook run --agent grok"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	check := checkAgentHook(
		"agent_hook_grok",
		path,
		"grok",
		"roborev agent-hook install --agent grok",
	)
	assert.Equal(t, statusOK, check.Status)
}

func writeQuickstartSkill(t *testing.T, home, configDir, name string) {
	t.Helper()
	path := filepath.Join(home, configDir, "skills", name, "SKILL.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("---\nname: "+name+"\n---\n"), 0o644))
}

func quickstartCheckByID(t *testing.T, state quickstartState, id string) quickstartCheck {
	t.Helper()
	var found *quickstartCheck
	for i := range state.Checks {
		if state.Checks[i].ID == id {
			found = &state.Checks[i]
			break
		}
	}
	require.NotNil(t, found, "missing quickstart check %q", id)
	return *found
}

func configureTempGitIdentity(t *testing.T, repo string) {
	t.Helper()
	for _, args := range [][]string{
		{"config", "user.name", "Test User"},
		{"config", "user.email", "test@example.invalid"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, string(output))
	}
}

func newTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "git", "init")
	cmd.Dir = dir
	require.NoError(t, cmd.Run())
	return dir
}

func TestDetectStateMissingHookOnExcludedBranch(t *testing.T) {
	setupFastPolling(t)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := newTempGitRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte(`excluded_branch_patterns = ["*"]`), 0o600))
	got := quickstartCheckByID(t, detectState(t.Context(), repo, true), "post_commit_hook")
	assert.Equal(t, statusMissing, got.Status)
	assert.Equal(t, "roborev install-hook", got.FixCommand)
	assert.Contains(t, got.Details, "commits are not auto-reviewed; branch")
	assert.Contains(t, got.Details, "excluded")
}

func TestDetectStateAutomaticReviews(t *testing.T) {
	setupFastPolling(t)
	for _, tc := range []struct{ name, cfg, state string }{
		{"pattern", `excluded_branch_patterns = ["ma*"]`, ""},
		{"removed", "", "removed"},
		{"paused", "", "paused"},
		{"paused and excluded", `excluded_branches = ["main"]`, "paused"},
		{"removed and excluded", `excluded_branches = ["main"]`, "removed"},
		{"offline", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			repo := newTempGitRepo(t)
			require.NoError(t, exec.CommandContext(t.Context(), "git", "-C", repo, "symbolic-ref", "HEAD", "refs/heads/main").Run())
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".roborev.toml"), []byte(tc.cfg), 0o600))
			require.NoError(t, githook.Install(filepath.Join(repo, ".git", "hooks"), "post-commit", false))
			if tc.name != "offline" {
				newMockDaemonBuilder(t).WithHandler("/api/repos/resolve", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"tracked":true,"repo":{"review_state":%q}}`, tc.state)
				}).Build()
			}
			got := quickstartCheckByID(t, detectState(t.Context(), repo, true), "post_commit_hook")
			if tc.state == "" && tc.cfg == "" {
				assert.Equal(t, statusOK, got.Status)
				assert.Equal(t, "post-commit hook installed", got.Details)
			} else {
				assert.Equal(t, checkStatus("disabled"), got.Status)
				if tc.cfg != "" {
					assert.Contains(t, got.Details, "excluded")
				}
				if tc.state != "" {
					assert.Contains(t, got.Details, tc.state)
				}
			}
		})
	}
}

func TestDetectStateSchema(t *testing.T) {
	setupFastPolling(t)
	assert := assert.New(t)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := newTempGitRepo(t)

	state := detectState(t.Context(), repo, true)

	assert.True(state.InGitRepo)

	// Exactly the nine stable IDs, in order (includes agent_hook_grok).
	var ids []string
	for _, c := range state.Checks {
		ids = append(ids, c.ID)
	}
	assert.Equal(quickstartCheckIDs, ids)
	assert.Len(ids, 9)
	assert.Contains(ids, "agent_hook_grok")

	for _, c := range state.Checks {
		assert.Contains([]checkStatus{statusOK, statusMissing, statusUnknown}, c.Status, c.ID)
		if c.Status == statusMissing {
			assert.NotEmpty(c.FixCommand, "missing check %s must have a fix_command", c.ID)
			assert.NotContains(c.FixCommand, "<agent>", "fix_command must be fully substituted")
		}
	}
}

func TestDetectStateOutsideRepoMarksRepoChecksUnknown(t *testing.T) {
	setupFastPolling(t)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	state := detectState(t.Context(), "", false)

	assert.False(t, state.InGitRepo)
	repoDependent := map[string]bool{
		"post_commit_hook": true, "repo_registered": true,
		"repo_config": true, "configured_agent": true,
	}
	for _, c := range state.Checks {
		if repoDependent[c.ID] {
			assert.Equal(t, statusUnknown, c.Status, c.ID)
		}
	}
}

func TestDetectStateIsReadOnly(t *testing.T) {
	setupFastPolling(t)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := newTempGitRepo(t)
	hookPath := filepath.Join(repo, ".git", "hooks", "post-commit")

	_, errBefore := os.Stat(hookPath)
	require.True(t, os.IsNotExist(errBefore), "precondition: no hook yet")

	_ = detectState(t.Context(), repo, true)

	// Detection must not create a post-commit hook.
	_, errAfter := os.Stat(hookPath)
	assert.True(t, os.IsNotExist(errAfter), "detectState must not create a post-commit hook")
}

func TestRenderHumanIncludesGuideAndState(t *testing.T) {
	var buf bytes.Buffer
	renderHuman(&buf, quickstartState{
		InGitRepo: true,
		Checks:    []quickstartCheck{{ID: "daemon_running", Status: statusOK, Details: "daemon is running"}},
	})
	out := buf.String()
	assert.Contains(t, out, "How roborev works") // embedded guide
	assert.Contains(t, out, "daemon_running")    // detected state
	buf.Reset()
	renderHuman(&buf, quickstartState{Checks: []quickstartCheck{{ID: "agent_hook_codex", Status: checkStatus("untrusted"), FixCommand: "open codex and run /hooks"}}})
	assert.Contains(t, buf.String(), "needs you")
	assert.Contains(t, buf.String(), "open codex and run /hooks")
}

func TestQuickstartJSONOmitsGuide(t *testing.T) {
	setupFastPolling(t)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	repo := newTempGitRepo(t)

	cmd := quickstartCmd()
	cmd.SetArgs([]string{"--json"})
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	// Run from the repo dir.
	t.Chdir(repo)
	require.NoError(t, cmd.Execute())

	out := buf.String()
	assert.NotContains(t, out, "How roborev works")
	var state quickstartState
	require.NoError(t, json.Unmarshal([]byte(out), &state))
	assert.Len(t, state.Checks, len(quickstartCheckIDs))
}

func TestQuickstartOutsideGitRepo(t *testing.T) {
	setupFastPolling(t)
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	t.Chdir(t.TempDir())

	t.Run("json exits 0 with in_git_repo false", func(t *testing.T) {
		cmd := quickstartCmd()
		cmd.SetArgs([]string{"--json"})
		var outBuf, errBuf bytes.Buffer
		cmd.SetOut(&outBuf)
		cmd.SetErr(&errBuf)
		require.NoError(t, cmd.Execute())

		var state quickstartState
		require.NoError(t, json.Unmarshal(outBuf.Bytes(), &state))
		assert.False(t, state.InGitRepo)
	})

	t.Run("human returns silentExit error", func(t *testing.T) {
		cmd := quickstartCmd()
		cmd.SetArgs(nil)
		var outBuf, errBuf bytes.Buffer
		cmd.SetOut(&outBuf)
		cmd.SetErr(&errBuf)
		require.Error(t, cmd.Execute())
	})
}

func TestQuickstartCodexTrust(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	fakeAgent(t, "codex")
	t.Setenv("ROBOREV_TEST_HOOK_TRUST", "trusted")
	_, err := runSetup("--agent", "codex", "--mcp")
	require.NoError(t, err)
	marker := filepath.Join(t.TempDir(), "mcp-probe")
	t.Setenv("ROBOREV_TEST_MCP_MARKER", marker)
	check := checkNativeAgentHook(t.Context(), "agent_hook_codex", "codex")
	assert.Equal(t, statusOK, check.Status)
	assert.NotContains(t, check.Details, "mcp roborev")
	t.Setenv("ROBOREV_TEST_HOOK_TRUST", "untrusted")
	check = checkNativeAgentHook(t.Context(), "agent_hook_codex", "codex")
	assert.Equal(t, checkStatus("untrusted"), check.Status)
	assert.Contains(t, check.FixCommand, "/hooks")
	t.Setenv("ROBOREV_TEST_HOOK_TRUST", "trusted")
	require.NoError(t, os.RemoveAll(filepath.Join(os.Getenv("CODEX_HOME"), "skills")))
	check = checkNativeAgentHook(t.Context(), "agent_hook_codex", "codex")
	assert.Equal(t, statusOK, check.Status, check.Details)
	_, err = os.Stat(marker)
	assert.True(t, os.IsNotExist(err))
}
