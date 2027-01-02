package agent

import (
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/roborev/internal/agentname"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/secretfile"
)

type agentSpec struct {
	Name            string
	DefaultCommand  string
	Aliases         []string
	FallbackRank    int
	CommandOverride func(*config.Config) string
	// ValidateCommand optionally rejects a LookPath hit that is not this
	// agent (e.g. Cursor's "agent" colliding with Grok's installer alias).
	// When nil, any existing executable is accepted.
	ValidateCommand func(command string) bool
}

var allAgentSpecs = []agentSpec{
	{
		Name:           "codex",
		DefaultCommand: "codex",
		FallbackRank:   1,
		CommandOverride: func(cfg *config.Config) string {
			return cfg.CodexCmd
		},
	},
	{
		Name:           "claude-code",
		DefaultCommand: "claude",
		Aliases:        []string{"claude"},
		FallbackRank:   2,
		CommandOverride: func(cfg *config.Config) string {
			return cfg.ClaudeCodeCmd
		},
	},
	{
		Name:           "gemini",
		DefaultCommand: "gemini",
		FallbackRank:   3,
		CommandOverride: func(cfg *config.Config) string {
			return cfg.GeminiCmd
		},
	},
	{
		Name:           "copilot",
		DefaultCommand: "copilot",
		FallbackRank:   4,
	},
	{
		Name:           "opencode",
		DefaultCommand: "opencode",
		FallbackRank:   5,
		CommandOverride: func(cfg *config.Config) string {
			return cfg.OpenCodeCmd
		},
	},
	{
		Name:           "cursor",
		DefaultCommand: "agent",
		Aliases:        []string{"agent"},
		FallbackRank:   6,
		CommandOverride: func(cfg *config.Config) string {
			return cfg.CursorCmd
		},
		// Grok Build's installer also creates an "agent" symlink/copy.
		// Only treat PATH "agent" as Cursor when it is not Grok.
		ValidateCommand: commandIsUsableCursorCandidate,
	},
	{
		Name:           "kiro",
		DefaultCommand: "kiro-cli",
		FallbackRank:   7,
	},
	{
		Name:           "kilo",
		DefaultCommand: "kilo",
		FallbackRank:   8,
	},
	{
		Name:           "droid",
		DefaultCommand: "droid",
		FallbackRank:   9,
		CommandOverride: func(cfg *config.Config) string {
			return cfg.DroidCmd
		},
	},
	{
		Name:           "pi",
		DefaultCommand: "pi",
		FallbackRank:   10,
		CommandOverride: func(cfg *config.Config) string {
			return cfg.PiCmd
		},
	},
	{
		Name:           "grok",
		DefaultCommand: "grok",
		Aliases:        []string{"grok-build"},
		FallbackRank:   11,
		CommandOverride: func(cfg *config.Config) string {
			return cfg.GrokCmd
		},
	},
	{
		Name:            "muse",
		DefaultCommand:  "muse",
		FallbackRank:    12,
		CommandOverride: func(cfg *config.Config) string { return cfg.MuseCmd },
	},
	{
		Name:            "omp",
		DefaultCommand:  "omp",
		FallbackRank:    13,
		CommandOverride: func(cfg *config.Config) string { return cfg.OmpCmd },
	},
	{
		Name:           defaultACPName,
		DefaultCommand: defaultACPCommand,
	},
	{
		Name: "test",
	},
}

var (
	agentSpecsByName   = buildAgentSpecsByName()
	fallbackAgentOrder = buildFallbackAgentOrder(allAgentSpecs)
)

func buildAgentSpecsByName() map[string]agentSpec {
	specs := make(map[string]agentSpec, len(allAgentSpecs))
	for _, spec := range allAgentSpecs {
		specs[spec.Name] = spec
		for _, alias := range spec.Aliases {
			specs[alias] = spec
		}
	}
	return specs
}

func buildFallbackAgentOrder(specs []agentSpec) []string {
	fallbackSpecs := make([]agentSpec, 0, len(specs))
	for _, spec := range specs {
		if spec.FallbackRank > 0 {
			fallbackSpecs = append(fallbackSpecs, spec)
		}
	}

	slices.SortFunc(fallbackSpecs, func(a, b agentSpec) int {
		if a.FallbackRank != b.FallbackRank {
			return a.FallbackRank - b.FallbackRank
		}
		return strings.Compare(a.Name, b.Name)
	})

	for i := 1; i < len(fallbackSpecs); i++ {
		if fallbackSpecs[i-1].FallbackRank == fallbackSpecs[i].FallbackRank {
			panic(fmt.Sprintf("duplicate fallback rank %d for %s and %s", fallbackSpecs[i].FallbackRank, fallbackSpecs[i-1].Name, fallbackSpecs[i].Name))
		}
	}

	fallbacks := make([]string, 0, len(fallbackSpecs))
	for i, spec := range fallbackSpecs {
		expectedRank := i + 1
		if spec.FallbackRank != expectedRank {
			panic(fmt.Sprintf("invalid fallback rank for %s: got %d, want %d", spec.Name, spec.FallbackRank, expectedRank))
		}
		fallbacks = append(fallbacks, spec.Name)
	}

	return fallbacks
}

func resolveAlias(name string) string {
	return agentname.Canonical(name)
}

func commandOverrideForAgent(name string, cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	spec, ok := agentSpecsByName[resolveAlias(name)]
	if !ok || spec.CommandOverride == nil {
		return ""
	}
	cmd := strings.TrimSpace(spec.CommandOverride(cfg))
	expanded, err := secretfile.ExpandHome(cmd)
	if err != nil {
		return cmd
	}
	return expanded
}

func applyCommandOverrides(a Agent, cfg *config.Config) Agent {
	if cfg == nil || a == nil {
		return a
	}
	cloner, ok := a.(commandCloner)
	if !ok {
		return a
	}
	override := commandOverrideForAgent(a.Name(), cfg)
	if override == "" {
		return a
	}
	return cloner.WithCommand(override)
}

func applyAgentConfigOverrides(a Agent, cfg *config.Config) Agent {
	if cfg == nil || a == nil {
		return a
	}
	switch agent := a.(type) {
	case *PiAgent:
		ext := strings.TrimSpace(cfg.Agent.Pi.JSONSchemaExtension)
		if ext == "" {
			ext = agent.JSONSchemaExtension
		}
		launchArgs := slices.Clone(cfg.Agent.Pi.LaunchArgs)
		if ext == agent.JSONSchemaExtension && slices.Equal(launchArgs, agent.LaunchArgs) {
			return a
		}
		clone := *agent
		clone.JSONSchemaExtension = ext
		clone.LaunchArgs = launchArgs
		return &clone
	case *GrokAgent:
		sandbox := strings.TrimSpace(cfg.Agent.Grok.Sandbox)
		if sandbox == agent.Sandbox {
			return a
		}
		clone := *agent
		clone.Sandbox = sandbox
		return &clone
	case *CodexAgent:
		overrides := cfg.Agent.Codex.ConfigOverrideArgs()
		if len(overrides) == 0 {
			return a
		}
		clone := *agent
		clone.ConfigOverrides = overrides
		return &clone
	case *CursorAgent:
		if cfg.Agent.Cursor.Trust == agent.Trust {
			return a
		}
		clone := *agent
		clone.Trust = cfg.Agent.Cursor.Trust
		return &clone
	}
	return a
}

func installHintAgentNames() []string {
	return slices.Clone(fallbackAgentOrder)
}
