package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/prompt"
)

// securityGuidanceTerms are words whose presence suggests the guidelines tell
// a security reviewer what matters. Their absence is a hint, not a proof.
var securityGuidanceTerms = []string{"security", "threat", "trust boundar", "attack", "untrusted", "sensitive"}

func checkDoctorGuidelines(env *doctorEnv) []doctorCheck {
	if env.repoPath == "" {
		return nil
	}
	guidelines := strings.TrimSpace(prompt.LoadGuidelinesWithConfig(env.ctx, env.repoPath, env.global))
	security := securityReviewSources(env)

	branchNote := "the repository's default branch"
	if env.repoBranch != "" {
		branchNote = env.repoBranch
	}
	var hints []string
	if guidelines == "" {
		if _, err := os.Stat(filepath.Join(env.repoPath, "REVIEW.md")); err == nil {
			hints = append(hints, fmt.Sprintf("REVIEW.md exists in the working tree, but reviews read it from %s; commit and merge it there", branchNote))
		}
	}

	c := doctorCheck{ID: "repo.guidelines", Category: "repo"}
	switch {
	case guidelines == "" && len(security) > 0:
		c.Status = doctorFail
		c.Summary = "security reviews are enabled, but this repository has no review guidelines or threat model"
		c.Details = append(append(security,
			"without a threat model, security reviewers guess at what is trusted and report noise or miss real risks"),
			hints...)
		c.Fix = fmt.Sprintf("add a REVIEW.md at the repository root on %s describing the threat model: who and what is trusted, "+
			"where untrusted input enters, sensitive data, and what is out of scope (or set review_guidelines in .roborev.toml)", branchNote)
	case guidelines == "":
		c.Status = doctorWarn
		c.Summary = "no review guidelines; reviewers only see generic instructions"
		c.Details = hints
		c.Fix = fmt.Sprintf("add a REVIEW.md at the repository root on %s with project conventions and known non-issues "+
			"(or set review_guidelines in .roborev.toml)", branchNote)
	case len(security) > 0 && !mentionsAny(guidelines, securityGuidanceTerms):
		c.Status = doctorWarn
		c.Summary = "security reviews are enabled, but the review guidelines do not describe security or a threat model"
		c.Details = security
		c.Fix = "add a threat model section to REVIEW.md or review_guidelines: trust boundaries, untrusted inputs, sensitive data, and accepted risks"
	case len(security) > 0:
		c.Status = doctorOK
		c.Summary = "review guidelines include security guidance for the enabled security reviews"
	default:
		c.Status = doctorOK
		c.Summary = "review guidelines are configured"
	}
	// Reminders need repository guidelines at the tracked root. The summary says
	// so without changing the status: most repositories never use the hook.
	if strings.TrimSpace(prompt.LoadGuidelines(env.ctx, doctorTrackedRoot(env))) == "" {
		c.Summary += fmt.Sprintf("; Agent Hook reminders stay off here: they need repository review guidelines "+
			"(review_guidelines or REVIEW.md on %s), and none were found", branchNote)
	}
	return []doctorCheck{c}
}

// doctorTrackedRoot returns the main checkout root, which the daemon uses to
// look up the tracked repository, or the repository path when it has none.
func doctorTrackedRoot(env *doctorEnv) string {
	if root, err := gitrepo.MainRoot(env.ctx, env.repoPath); err == nil {
		return root
	}
	return env.repoPath
}

func mentionsAny(text string, terms []string) bool {
	lower := strings.ToLower(text)
	for _, t := range terms {
		if strings.Contains(lower, t) {
			return true
		}
	}
	return false
}

// securityReviewSources lists the review panels that run security reviews
// for the current repository: the panel for manual reviews and the panel for
// post-commit reviews, in the default config and in a review experiment's
// experimental arm.
func securityReviewSources(env *doctorEnv) []string {
	arms, err := config.WorkflowExperimentArms(config.ExperimentWorkflowReview, env.global, env.repoCfg, env.repoRaw)
	if err != nil {
		// The config checks report an experiment that does not apply.
		arms = []config.ExperimentArmConfig{{
			RepoConfig: env.repoCfg,
			Review:     config.MergeReviewConfigFromConfig(env.repoCfg, env.global),
		}}
	}
	var sources []string
	// The experimental arm repeats the default selections; report each
	// setting and panel once, under the first arm that selects it.
	seen := map[string]bool{}
	for _, arm := range arms {
		prefix := ""
		if arm.Arm == config.ExperimentArmExperimental {
			prefix = "experiments." + arm.ExperimentID + ": "
		}
		merged := arm.Review
		for _, sel := range []struct{ key, name string }{
			{"review.default_panel", merged.DefaultPanel},
			{"review.hook_review_panel", merged.HookPanel},
		} {
			if sel.name == "" || seen[sel.key+"/"+sel.name] || !panelHasSecurityMember(env, merged, sel.name) {
				continue
			}
			seen[sel.key+"/"+sel.name] = true
			sources = append(sources, fmt.Sprintf("%s%s = %q includes a security reviewer", prefix, sel.key, sel.name))
		}
	}
	return sources
}

func panelHasSecurityMember(env *doctorEnv, merged config.ReviewConfig, name string) bool {
	panel, ok := merged.Panels[name]
	if !ok {
		return false
	}
	for _, member := range panel.Members {
		if spec, ok := merged.Subagents[member]; ok && isSecurityReviewType(env, spec.ReviewType) {
			return true
		}
	}
	return false
}

func isSecurityReviewType(env *doctorEnv, reviewType string) bool {
	if reviewType == "" {
		return false
	}
	canonical, err := config.ValidateReviewTypesFromConfig([]string{reviewType}, env.repoCfg, env.global)
	return err == nil && len(canonical) == 1 && canonical[0] == config.ReviewTypeSecurity
}

// checkDoctorAgentHookFlow explains which repository flow reminders use and
// why a working tree flow is not used. It reads the trusted flow even when the
// working tree config fails, and reports its own trusted load errors.
func checkDoctorAgentHookFlow(env *doctorEnv) []doctorCheck {
	if env.repoPath == "" {
		return nil
	}
	c := doctorCheck{ID: "repo.agent_hook_flow", Category: "repo", Status: doctorOK}
	flow, err := config.LoadAgentHookReviewFlow(env.ctx, env.repoPath)
	if err != nil {
		c.Status = doctorWarn
		c.Summary = "Agent Hook review flow could not be loaded; reminders omit it"
		c.Details = []string{err.Error()}
		c.Fix = "fix agent_hook.review_flow in .roborev.toml"
		if flow.Ref != "" {
			c.Fix += " and merge the fix into " + flow.Ref
		}
		return []doctorCheck{c}
	}
	var working string
	var workingErr error
	// Reminders read only this checkout's own file, so skip a config that
	// ordinary loading inherited from the main checkout.
	if env.repoCfg != nil && config.RepoConfigPath(env.repoPath) == filepath.Join(env.repoPath, ".roborev.toml") {
		working, workingErr = config.AgentHookFlowValue(env.repoCfg.AgentHook.ReviewFlow)
	}
	switch {
	case flow.Text != "" && flow.Ref != "":
		c.Summary = "Agent Hook reminders include the review flow from " + flow.Ref + " when they are on"
	case flow.Text != "":
		c.Summary = "Agent Hook reminders include the review flow from the working tree when they are on"
	case working != "" || workingErr != nil:
		c.Summary = "Agent Hook reminders use no repository review flow"
	default:
		c.Summary = "Agent Hook review flow is not set (optional)"
	}
	switch {
	case workingErr != nil:
		c.Status = doctorWarn
		c.Details = append(c.Details, "the working tree agent_hook.review_flow is invalid and unused: "+workingErr.Error())
		c.Fix = "fix agent_hook.review_flow in .roborev.toml"
	case flow.Ref != "" && working != flow.Text && working != "":
		c.Status = doctorWarn
		if flow.Text == "" {
			c.Details = append(c.Details, "the working tree flow is not on "+flow.Ref+"; reminders use it after it is merged into "+flow.Ref)
		} else {
			c.Details = append(c.Details, "the working tree flow differs from the flow on "+flow.Ref+"; reminders use the flow on "+flow.Ref+" until the change is merged")
		}
	}
	if (flow.Text != "" || working != "") && env.global != nil {
		for _, profile := range []struct{ setting, key, envKey string }{
			{env.global.AgentHook.Instruction, "agent_hook.instruction", agenthook.InstructionEnv},
			{env.global.DroidHook.Instruction, "droid_hook.instruction", agenthook.DroidInstructionEnv},
		} {
			value := profile.setting
			if override := os.Getenv(profile.envKey); override != "" {
				value = override
			}
			if !agenthook.IsBuiltinInstruction(value) {
				c.Status = doctorWarn
				c.Details = append(c.Details, profile.key+" in global config or "+profile.envKey+" is a custom instruction, so that profile's reminders omit the repository flow")
			}
		}
	}
	return []doctorCheck{c}
}
