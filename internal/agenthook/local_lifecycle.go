package agenthook

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	kitagenthook "go.kenn.io/kit/agenthook"

	"go.kenn.io/roborev/internal/agentconfig"
)

// Inspect and preview use the same in-memory removal as uninstall. Only the
// selected config is a registration target, including ZCode's plugins.dirs.
func planLocalRemoval(agent kitagenthook.Agent, opts InstallOptions, preview *[]string) (kitagenthook.Result, bool, error) {
	if agent == kitagenthook.AgentPi {
		return planPiRemoval(opts, preview)
	}
	var path string
	if agent == AgentZcode {
		path = zcodeTargetConfigPath(opts)
	} else {
		path = grokTargetConfigPath(opts)
	}
	result := kitagenthook.Result{Agent: agent, ConfigPath: path}
	if path == "" {
		return result, false, errors.New("could not resolve hook config path")
	}
	root, err := readHooksConfig(path, profileDisplayName(agent))
	if err != nil {
		return result, false, err
	}
	var plugin bool
	if agent == AgentZcode {
		plugin, err = unregisterZcodePlugin(root, path, preview)
		if err != nil {
			return result, false, err
		}
		result.Changed, err = removeLegacyZcodeHooks(root, path, preview)
		result.Changed = result.Changed || plugin
	} else {
		result.Changed, err = removeLocalHooks(root, path, agent, preview)
	}
	if err == nil && result.Changed {
		result.Data, err = marshalHooksConfig(root)
	}
	return result, plugin, err
}

func removeLocalHooks(root map[string]any, path string, agent kitagenthook.Agent, preview *[]string) (bool, error) {
	hooks, err := hooksObject(root, path, profileDisplayName(agent))
	if err != nil {
		return false, err
	}
	return removeOwnedHooks(hooks, path, agent, preview)
}

func unregisterZcodePlugin(root map[string]any, path string, preview *[]string) (bool, error) {
	if root["plugins"] == nil {
		return false, nil
	}
	plugins, err := objectField(root, "plugins", path, "ZCode")
	if err != nil || plugins["dirs"] == nil {
		return false, err
	}
	dirs, ok := plugins["dirs"].([]any)
	if !ok {
		return false, fmt.Errorf("invalid ZCode config %s: field %q must be an array", path, "plugins.dirs")
	}
	target := zcodePluginRoot(path)
	if preview != nil {
		for i, dir := range dirs {
			if dir == target {
				*preview = append(*preview, fmt.Sprintf("plugin path %s (position %d)", target, i+1))
			}
		}
	}
	kept := slices.DeleteFunc(dirs, func(dir any) bool { return dir == target })
	plugins["dirs"] = kept
	return len(kept) != len(dirs), nil
}

func uninstallLocalRegistration(agent kitagenthook.Agent, opts InstallOptions, preview *[]string) (kitagenthook.Result, error) {
	result, _, err := planLocalRemoval(agent, opts, preview)
	if err == nil && result.Changed && !opts.DryRun {
		if agent == kitagenthook.AgentPi {
			if removeErr := os.Remove(result.ConfigPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = fmt.Errorf("remove Pi extension %s: %w", result.ConfigPath, removeErr)
			}
		} else {
			err = agentconfig.Write(result.ConfigPath, result.Data)
		}
	}
	return result, err
}

func checkLocalRegistration(agent kitagenthook.Agent, opts InstallOptions) (kitagenthook.CheckResult, error) {
	plan, plugin, err := planLocalRemoval(agent, opts, nil)
	result := registrationStatus(agent, plan.ConfigPath, plan.Changed)
	if err != nil || !plan.Changed || agent != AgentZcode {
		return result, err
	}
	result.State = kitagenthook.CheckOutdated
	result.Reason = "Only legacy ZCode hooks are configured."
	if !plugin {
		return result, nil
	}
	dir := zcodePluginRoot(plan.ConfigPath)
	manifest, err := readHooksConfig(filepath.Join(dir, ".zcode-plugin", "plugin.json"), "ZCode")
	if err != nil {
		return result, err
	}
	result.Reason = "ZCode plugin manifest or hooks missing or invalid."
	if manifest["name"] != "roborev" || manifest["hooks"] != "hooks" {
		return result, nil
	}
	path := filepath.Join(dir, "hooks", "hooks.json")
	root, err := readHooksConfig(path, "ZCode")
	if err != nil {
		return result, err
	}
	found, err := removeLocalHooks(root, path, agent, nil)
	if found {
		return registrationStatus(agent, plan.ConfigPath, true), nil
	}
	return result, err
}
