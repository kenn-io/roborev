package skills

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type stringReplacement struct {
	Old string
	New string
}

type agentDerivationSpec struct {
	agent                  Agent
	skills                 []string
	selectionLabel         string
	sandboxEscalation      string
	extraReplacements      []stringReplacement
	disableModelInvocation func(skillName string) bool
	checkedIn              bool
}

var derivedFullSkills = []string{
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

var derivedClaudeSkills = []string{
	"roborev-fix",
	"roborev-kata-swarm",
	"roborev-refine",
	"roborev-respond",
	"roborev-setup-review",
	"roborev-snooze",
	"roborev-superpowers",
}

var agentDerivations = []agentDerivationSpec{
	{
		agent:             AgentDroid,
		skills:            derivedFullSkills,
		selectionLabel:    "Factory",
		sandboxEscalation: "the runtime's supported sandbox escalation mechanism",
		disableModelInvocation: func(skillName string) bool {
			return skillName == "roborev-snooze"
		},
	},
	{
		agent:             AgentClaude,
		skills:            derivedClaudeSkills,
		selectionLabel:    "Claude Code",
		sandboxEscalation: "`dangerouslyDisableSandbox: true`",
		extraReplacements: []stringReplacement{
			{Old: "AGENTS.md", New: "CLAUDE.md"},
			{Old: "Retry the same command with", New: "Retry the same Bash command with"},
		},
		// roborev-fix must stay model-invocable: the agent-hook Stop hook
		// instructs the model to invoke it, and disable-model-invocation would
		// block that path.
		disableModelInvocation: func(skillName string) bool {
			return skillName != "roborev-fix"
		},
		checkedIn: true,
	},
	{
		// Grok Build uses slash-style invocation and shares Droid's full
		// derived surface so /roborev-* cross-links resolve cleanly.
		agent:             AgentGrok,
		skills:            derivedFullSkills,
		selectionLabel:    "Grok Build",
		sandboxEscalation: "the runtime's supported sandbox escalation mechanism",
		disableModelInvocation: func(skillName string) bool {
			return skillName != "roborev-fix"
		},
	},
}

func lookupDerivationSpec(agent Agent) (agentDerivationSpec, bool) {
	for _, spec := range agentDerivations {
		if spec.agent == agent {
			return spec, true
		}
	}
	return agentDerivationSpec{}, false
}

func sharedSkill(name string, content []byte, disable bool) []byte {
	spec := agentDerivationSpec{
		disableModelInvocation: func(string) bool { return disable },
		sandboxEscalation:      "the agent's supported sandbox escalation mechanism",
		extraReplacements: []stringReplacement{
			{Old: "AGENTS.md", New: "AGENTS.md or CLAUDE.md"},
			{Old: "structured Codex skill selection", New: "structured skill selection"},
			{Old: "invokes /" + name, New: "invokes /" + name + " or $" + name},
		},
	}
	rendered := applySkillDerivation(spec, name, content)
	return []byte(strings.Replace(string(rendered), "\n---\n", "\n---\n\nThese instructions write skill names as `/roborev-*`. Use `$roborev-*` in Codex\nand `/skill:roborev-*` in Pi and omp. If your shell tool has a time limit, run\ncommands with `--wait` in the background. In Claude Code, run them directly\nwith Bash using `run_in_background: true` and `timeout: 7200000` (two hours).\n", 1))
}

func applySkillDerivation(spec agentDerivationSpec, skillName string, content []byte) []byte {
	rendered := string(content)
	if spec.disableModelInvocation != nil && spec.disableModelInvocation(skillName) {
		rendered = strings.ReplaceAll(
			rendered,
			"invokes $"+skillName+"\n---",
			"invokes /"+skillName+"\ndisable-model-invocation: true\n---",
		)
	}
	if spec.selectionLabel != "" {
		rendered = strings.ReplaceAll(
			rendered,
			", plugin\n`$roborev:"+skillName+"`, or structured Codex skill selection",
			", or structured\n"+spec.selectionLabel+" skill selection",
		)
	}
	rendered = strings.ReplaceAll(rendered, "$roborev-", "/roborev-")
	for _, r := range spec.extraReplacements {
		rendered = strings.ReplaceAll(rendered, r.Old, r.New)
	}
	rendered = strings.ReplaceAll(rendered, "`sandbox_permissions: \"require_escalated\"`", spec.sandboxEscalation)
	return []byte(rendered)
}

func renderDerivedSkills(fsys fs.FS, checkedInOnly bool) (map[string][]byte, error) {
	out := make(map[string][]byte)
	for _, spec := range agentDerivations {
		if checkedInOnly && !spec.checkedIn {
			continue
		}
		if _, ok := lookupAgent(spec.agent); !ok {
			return nil, fmt.Errorf("unknown target agent %q", spec.agent)
		}
		for _, skillName := range spec.skills {
			content, err := fs.ReadFile(fsys, path.Join("codex", skillName, "SKILL.md"))
			if err != nil {
				return nil, fmt.Errorf("read source skill %s: %w", skillName, err)
			}
			out[path.Join(string(spec.agent), skillName, "SKILL.md")] = applySkillDerivation(spec, skillName, content)
		}
	}
	return out, nil
}

// WriteDerivedSkillFiles rewrites checked-in derived skill files under skillRoot.
func WriteDerivedSkillFiles(skillRoot string) error {
	derived, err := renderDerivedSkills(os.DirFS(skillRoot), true)
	if err != nil {
		return err
	}

	for relPath, content := range derived {
		dest := filepath.Join(skillRoot, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", filepath.Dir(dest), err)
		}
		if err := os.WriteFile(dest, content, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", relPath, err)
		}
	}
	return nil
}
