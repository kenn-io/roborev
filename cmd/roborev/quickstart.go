package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	kitagenthook "go.kenn.io/kit/agenthook"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/skills"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/client/generated"
)

type checkStatus string

const (
	statusOK      checkStatus = "ok"
	statusMissing checkStatus = "missing"
	statusUnknown checkStatus = "unknown"
)

type quickstartCheck struct {
	ID         string      `json:"id"`
	Status     checkStatus `json:"status"`
	Details    string      `json:"details,omitempty"`
	FixCommand string      `json:"fix_command,omitempty"`
}

type quickstartState struct {
	InGitRepo     bool              `json:"in_git_repo"`
	DaemonRunning bool              `json:"daemon_running"`
	Checks        []quickstartCheck `json:"checks"`
}

// quickstartCheckIDs is the stable, ordered set of check IDs (JSON contract).
var quickstartCheckIDs = []string{
	"daemon_running",
	"post_commit_hook",
	"repo_registered",
	"repo_config",
	"configured_agent",
	"agent_hook_claude",
	"agent_hook_codex",
	"agent_hook_grok",
	"skills_installed",
}

func detectState(ctx context.Context, repoRoot string, inGitRepo bool) quickstartState {
	_, probeErr := probeDaemonWithRetry(getDaemonEndpoint(), time.Second)
	daemonUp := probeErr == nil
	global, _ := loadClientConfig()
	agent := resolveQuickstartReviewAgent(repoRoot, global)
	grokPath := agenthook.DefaultGrokHooksPath()

	registered, repo := checkRepoRegistered(ctx, repoRoot, inGitRepo, daemonUp)
	hook := checkPostCommitHook(ctx, repoRoot, inGitRepo)
	if inGitRepo {
		var reasons []string
		var state string
		if repo != nil && repo.ReviewState != nil {
			state = *repo.ReviewState
		}
		switch state {
		case storage.RepoReviewsPaused:
			reasons = append(reasons, "automatic reviews are paused for this repository; resume them in the web UI under Settings")
		case storage.RepoReviewsRemoved:
			reasons = append(reasons, "automatic reviews are off because this repository was removed in the web UI")
		}
		if branch := gitrepo.CurrentBranch(ctx, repoRoot); branch != "" && daemon.PostCommitBranchExcluded(repoRoot, branch) {
			reasons = append(reasons, fmt.Sprintf("branch %q is excluded from automatic reviews in .roborev.toml", branch))
		}
		if len(reasons) > 0 {
			hook.Details += "; " + strings.Join(reasons, "; ")
			if hook.Status == statusOK {
				hook.Status = "disabled"
			}
		}
	}
	checks := []quickstartCheck{
		checkDaemon(probeErr),
		hook,
		registered,
		checkRepoConfig(repoRoot, inGitRepo, agent),
		checkConfiguredAgent(repoRoot, inGitRepo, agent),
		checkNativeAgentHook(ctx, "agent_hook_claude", "claude"),
		checkNativeAgentHook(ctx, "agent_hook_codex", "codex"),
		checkAgentHook("agent_hook_grok", grokPath, "grok",
			"roborev agent-hook install --agent grok"),
		checkSkills(),
	}

	return quickstartState{InGitRepo: inGitRepo, DaemonRunning: daemonUp, Checks: checks}
}

func checkNativeAgentHook(ctx context.Context, id, agent string) quickstartCheck {
	// Kit bounds its native hook probe at 10 seconds.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	worst, details := agentReadiness(ctx, agent, true)
	return quickstartCheck{ID: id, Status: checkStatus(worst.State), Details: strings.Join(details, "; "), FixCommand: worst.NextStep}
}

func resolveQuickstartReviewAgent(repoRoot string, global *config.Config) string {
	reasoning, err := config.ResolveReviewReasoning("", repoRoot, global)
	if err != nil {
		reasoning = ""
	}
	return config.ResolveAgentForWorkflow("", repoRoot, global, "review", reasoning)
}

func checkDaemon(err error) quickstartCheck {
	if err == nil {
		return quickstartCheck{ID: "daemon_running", Status: statusOK, Details: "daemon is running"}
	}
	c := quickstartCheck{ID: "daemon_running", Status: statusMissing, Details: "daemon is not reachable"}
	if errors.Is(err, daemon.ErrDaemonAccessDenied) {
		c.Details = "the daemon refused the key because it is missing or wrong"
		c.FixCommand = getDaemonEndpoint().AuthKeyHint()
	} else if daemon.IsDaemonAccessError(err) {
		c.Details = err.Error()
		if errors.Is(err, daemon.ErrClientConfig) {
			c.Details += "; " + clientConfigHint()
		}
	} else {
		command, advice := daemonStartAdvice()
		c.FixCommand = command
		if command == "" {
			c.Details += "; " + advice
		}
	}
	return c
}

func checkPostCommitHook(ctx context.Context, repoRoot string, inGitRepo bool) quickstartCheck {
	c := quickstartCheck{ID: "post_commit_hook"}
	if !inGitRepo {
		c.Status = statusUnknown
		return c
	}
	warning := githook.IgnoredHooksWarning(ctx, repoRoot)
	if !githook.HookActive(ctx, repoRoot, "post-commit") {
		c.Status = statusMissing
		c.Details = "commits are not auto-reviewed"
		if githook.NotInstalled(ctx, repoRoot, "post-commit") {
			if githook.NonShellHook(ctx, repoRoot, "post-commit") {
				c.Details += "; make the post-commit hook run 'roborev post-commit'"
			} else {
				c.FixCommand = "roborev install-hook"
			}
		} else if runtime.GOOS == "windows" {
			c.Details += "; make the post-commit hook readable"
		} else if dir, err := gitrepo.HooksPath(ctx, repoRoot); err == nil {
			command, _ := kitagenthook.BuildCommand("chmod", "+rx", filepath.Join(dir, "post-commit"))
			c.FixCommand = command.POSIX
		}
		if warning != "" {
			c.Details += "\n" + warning
		}
		return c
	}
	if warning != "" {
		c.Status = statusUnknown
		c.Details = warning
		return c
	}
	c.Status = statusOK
	c.Details = "post-commit hook installed"
	return c
}

func checkRepoRegistered(ctx context.Context, repoRoot string, inGitRepo, daemonUp bool) (quickstartCheck, *generated.ResolvedRepo) {
	c := quickstartCheck{ID: "repo_registered"}
	if !inGitRepo {
		c.Status = statusUnknown
		return c, nil
	}
	if !daemonUp {
		c.Status = statusUnknown
		c.Details = "daemon unreachable; cannot verify registration"
		return c, nil
	}
	resolved, err := repoTracked(ctx, repoRoot)
	if err != nil {
		c.Status = statusUnknown
		c.Details = fmt.Sprintf("could not query daemon: %v", err)
		return c, nil
	}
	if resolved.Tracked {
		c.Status = statusOK
		c.Details = "repo is registered with the daemon"
		return c, resolved.Repo
	}
	c.Status = statusMissing
	c.Details = "repo is not registered with the daemon"
	c.FixCommand = "roborev init"
	return c, nil
}

func repoTracked(ctx context.Context, repoRoot string) (*generated.ResolveRepoResponse, error) {
	return getDaemonEndpoint().APIClient(5*time.Second).ResolveRepo(ctx, &generated.ResolveRepoRequestOptions{
		Query: &generated.ResolveRepoQuery{Path: new(repoRoot)},
	})
}

func checkRepoConfig(repoRoot string, inGitRepo bool, agent string) quickstartCheck {
	c := quickstartCheck{ID: "repo_config"}
	if !inGitRepo {
		c.Status = statusUnknown
		return c
	}
	if repoCfg, err := config.LoadRepoConfig(repoRoot); err != nil {
		c.Status = statusUnknown
		c.Details = fmt.Sprintf("could not read .roborev.toml: %v", err)
		return c
	} else if repoCfg != nil {
		c.Status = statusOK
		c.Details = ".roborev.toml present"
		return c
	}
	c.Status = statusMissing
	c.Details = "no per-repo .roborev.toml (using global defaults)"
	c.FixCommand = fmt.Sprintf("roborev init --agent %s", agent)
	return c
}

func checkConfiguredAgent(repoRoot string, inGitRepo bool, agent string) quickstartCheck {
	c := quickstartCheck{ID: "configured_agent"}
	if !inGitRepo {
		c.Status = statusUnknown
		return c
	}
	explicit := false
	global, _ := loadClientConfig()
	global = global.ForRepo(repoRoot)
	if repoCfg, err := config.LoadRepoConfig(repoRoot); err == nil {
		reasoning := ""
		if resolved, resolveErr := config.ResolveReviewReasoningFromConfig("", repoCfg, global); resolveErr == nil {
			reasoning = resolved
		}
		if repoCfg != nil && strings.TrimSpace(repoCfg.Agent) != "" {
			explicit = true
		}
		if config.HasWorkflowAgentOverrideFromConfig(repoCfg, global, "review", reasoning) {
			explicit = true
		}
	}
	if raw, err := config.LoadRawGlobal(); err == nil {
		if v, ok := raw["default_agent"].(string); ok && strings.TrimSpace(v) != "" {
			explicit = true
		}
	}
	if explicit {
		c.Status = statusOK
		c.Details = fmt.Sprintf("review agent: %s", agent)
		return c
	}
	c.Status = statusMissing
	c.Details = fmt.Sprintf("no agent configured; defaulting to %s", agent)
	c.FixCommand = fmt.Sprintf("roborev config set --local agent %s", agent)
	return c
}

func checkAgentHook(id, path, agent, fix string) quickstartCheck {
	c := quickstartCheck{ID: id}
	installed, err := agenthook.InstalledForAgent(path, agent)
	if err != nil {
		c.Status = statusUnknown
		c.Details = fmt.Sprintf("could not read %s: %v", path, err)
		return c
	}
	if installed {
		c.Status = statusOK
		c.Details = "agent hook installed"
		return c
	}
	c.Status = statusMissing
	c.Details = "agent hook not installed (no mid-session fix nudges)"
	c.FixCommand = fix
	return c
}

func checkSkills() quickstartCheck {
	c := quickstartCheck{ID: "skills_installed"}
	installedFor := agentsWithRequiredQuickstartSkills(skills.Status())
	if len(installedFor) > 0 {
		c.Status = statusOK
		c.Details = "roborev fix/refine skills installed for " + strings.Join(installedFor, " and ")
		return c
	}
	c.Status = statusMissing
	c.Details = "roborev fix/refine skills not installed"
	c.FixCommand = "roborev skills install"
	return c
}

func agentsWithRequiredQuickstartSkills(statuses []skills.AgentStatus) []string {
	required := []string{"roborev-fix", "roborev-refine"}
	labels := map[skills.Agent]string{
		skills.AgentClaude: "Claude Code",
		skills.AgentCodex:  "Codex",
		skills.AgentDroid:  "Factory Droid",
		skills.AgentGrok:   "Grok Build",
		skills.AgentPi:     "Pi",
		skills.AgentZcode:  "ZCode",
	}
	var installedFor []string
	for _, status := range statuses {
		if !status.Available {
			continue
		}
		complete := true
		for _, name := range required {
			if status.Skills[name] == skills.SkillMissing {
				complete = false
				break
			}
		}
		if !complete {
			continue
		}
		label := labels[status.Agent]
		if label == "" {
			label = string(status.Agent)
		}
		if label != "" {
			installedFor = append(installedFor, label)
		}
	}
	return installedFor
}
