package agenthook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	kitagenthook "go.kenn.io/kit/agenthook"
)

func registrationProfiles(opts InstallOptions) ([]kitagenthook.Agent, error) {
	name := strings.TrimSpace(opts.Agent)
	if opts.ConfigPath != "" && (name == "" || strings.EqualFold(name, "all")) {
		return nil, errors.New("--config requires one explicit agent")
	}
	return SelectProfiles(name)
}

// RunCheck reports registration readiness without installing hooks or granting trust.
func RunCheck(ctx context.Context, opts InstallOptions, stdout io.Writer) error {
	if opts.Timeout < 0 {
		return errors.New("timeout must be >= 0")
	}
	if opts.Command != "" && (strings.TrimSpace(opts.Agent) == "" || strings.EqualFold(strings.TrimSpace(opts.Agent), "all")) {
		return errors.New("--command requires one explicit agent")
	}
	agents, err := registrationProfiles(opts)
	if err != nil {
		return err
	}
	var errs []error
	for _, agent := range agents {
		result, err := checkRegistration(ctx, agent, opts)
		if err != nil {
			errs = append(errs, profileError(agent, opts.ConfigPath, err))
			continue
		}
		fmt.Fprintf(stdout, "%s (%s): %s - %s\n", profileDisplayName(agent), result.ConfigPath, result.State, result.Reason)
		if result.NextStep != "" {
			fmt.Fprintln(stdout, "  "+result.NextStep)
		}
		if result.State != kitagenthook.CheckOK && result.State != registered {
			errs = append(errs, fmt.Errorf("%s hooks: %s", profileDisplayName(agent), result.State))
		}
	}
	return errors.Join(errs...)
}

// Registration alone cannot establish harness loading or trust.
const registered kitagenthook.CheckState = "registered"

func registrationStatus(agent kitagenthook.Agent, path string, present bool) kitagenthook.CheckResult {
	result := kitagenthook.CheckResult{Agent: agent, ConfigPath: path}
	if present {
		result.State = registered
		result.Reason = "Found roborev hooks. Harness loading and trust were not checked."
	} else {
		result.State = kitagenthook.CheckMissing
		result.Reason = "No roborev hooks registered."
	}
	return result
}

func checkRegistration(ctx context.Context, agent kitagenthook.Agent, opts InstallOptions) (kitagenthook.CheckResult, error) {
	if _, local := localProfile(string(agent)); local {
		if opts.Command != "" {
			if _, err := hookRunCommand(agent, opts); err != nil {
				return kitagenthook.CheckResult{}, err
			}
		}
		return checkLocalRegistration(agent, opts)
	}
	kitOpts, err := KitInstallOptions(agent, opts)
	if err != nil {
		return kitagenthook.CheckResult{}, err
	}
	result, err := kitagenthook.Check(ctx, agent, kitOpts)
	if err != nil {
		return result, err
	}
	switch result.State {
	case kitagenthook.CheckForeign:
		// Kit's generic advice suggests takeover and its reason includes raw commands.
		result.Reason = "Found hooks with roborev's marker that roborev does not own."
		result.NextStep = "Inspect the agent configuration."
	case kitagenthook.CheckUnknown:
		// Kit has native readiness checks only for active Claude and Codex
		// configs among our profiles. Use its ownership rules for the rest.
		plan, err := kitagenthook.PlanUninstall(agent, kitOpts)
		if err != nil {
			return result, err
		}
		if !plan.Changed || (agent != kitagenthook.AgentClaude && agent != kitagenthook.AgentCodex) {
			return registrationStatus(agent, plan.ConfigPath, plan.Changed), nil
		}
		result.Reason = "Roborev hooks registered. " + result.Reason
	}
	return result, nil
}

// RunUninstall removes only registrations. Kit uses the ownership record
// beside the config even if the executable recorded there is gone.
func RunUninstall(opts InstallOptions, stdout io.Writer) error {
	if strings.TrimSpace(opts.Agent) == "" {
		return errors.New("uninstall requires --agent <name> or --agent all")
	}
	agents, err := registrationProfiles(opts)
	if err != nil {
		return err
	}
	var errs []error
	for _, agent := range agents {
		var preview []string
		var collector *[]string
		if opts.DryRun {
			collector = &preview
		}
		result, err := uninstallRegistration(agent, opts, collector)
		if err == nil && opts.DryRun {
			for _, item := range preview {
				fmt.Fprintf(stdout, "  %s: %s\n", result.ConfigPath, item)
			}
		}
		if err != nil {
			errs = append(errs, profileError(agent, opts.ConfigPath, err))
			if !errors.Is(err, kitagenthook.ErrForeignHook) {
				continue
			}
			// Kit can remove owned hooks and report foreign ones in the same call.
			fmt.Fprintf(stdout, "kept %d foreign %s hooks in %s\n", len(result.Foreign), profileDisplayName(agent), result.ConfigPath)
		}
		name := profileDisplayName(agent)
		switch {
		case !result.Changed:
			fmt.Fprintf(stdout, "no roborev %s hooks to remove in %s\n", name, result.ConfigPath)
		case opts.DryRun:
			fmt.Fprintf(stdout, "would remove roborev %s hooks from %s\n", name, result.ConfigPath)
		default:
			fmt.Fprintf(stdout, "removed roborev %s hooks from %s\n", name, result.ConfigPath)
		}
	}
	return errors.Join(errs...)
}

func uninstallRegistration(agent kitagenthook.Agent, opts InstallOptions, preview *[]string) (kitagenthook.Result, error) {
	if _, local := localProfile(string(agent)); local {
		return uninstallLocalRegistration(agent, opts, preview)
	}
	kitOpts, err := KitInstallOptions(agent, opts)
	if err != nil {
		return kitagenthook.Result{}, err
	}
	if opts.DryRun {
		return kitagenthook.PlanUninstall(agent, kitOpts)
	}
	return kitagenthook.Uninstall(agent, kitOpts)
}
