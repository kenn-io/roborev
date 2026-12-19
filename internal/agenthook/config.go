package agenthook

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	kitagenthook "go.kenn.io/kit/agenthook"

	"go.kenn.io/roborev/internal/config"
)

const (
	DefaultTurnThreshold         = 5
	DefaultCommitThreshold       = 0
	DefaultFailedReviewThreshold = 4

	TurnThresholdEnv         = "ROBOREV_AGENT_HOOK_TURN_THRESHOLD"
	CommitThresholdEnv       = "ROBOREV_AGENT_HOOK_COMMIT_THRESHOLD"
	FailedReviewThresholdEnv = "ROBOREV_AGENT_HOOK_FAILED_REVIEW_THRESHOLD"
	InstructionEnv           = "ROBOREV_AGENT_HOOK_INSTRUCTION"
	RoborevServerEnv         = "ROBOREV_AGENT_HOOK_ROBOREV_ADDR"

	DroidTurnThresholdEnv         = "ROBOREV_DROID_HOOK_TURN_THRESHOLD"
	DroidCommitThresholdEnv       = "ROBOREV_DROID_HOOK_COMMIT_THRESHOLD"
	DroidFailedReviewThresholdEnv = "ROBOREV_DROID_HOOK_FAILED_REVIEW_THRESHOLD"
	DroidInstructionEnv           = "ROBOREV_DROID_HOOK_INSTRUCTION"
	DroidRoborevServerEnv         = "ROBOREV_DROID_HOOK_ROBOREV_ADDR"
)

type optionEnvKeys struct {
	turnThreshold         string
	commitThreshold       string
	failedReviewThreshold string
	instruction           string
	roborevServer         string
}

var (
	agentHookEnvKeys = optionEnvKeys{
		turnThreshold:         TurnThresholdEnv,
		commitThreshold:       CommitThresholdEnv,
		failedReviewThreshold: FailedReviewThresholdEnv,
		instruction:           InstructionEnv,
		roborevServer:         RoborevServerEnv,
	}
	droidHookEnvKeys = optionEnvKeys{
		turnThreshold:         DroidTurnThresholdEnv,
		commitThreshold:       DroidCommitThresholdEnv,
		failedReviewThreshold: DroidFailedReviewThresholdEnv,
		instruction:           DroidInstructionEnv,
		roborevServer:         DroidRoborevServerEnv,
	}
)

type Options struct {
	MCP                   bool
	ConfigPath            string
	TurnThreshold         int
	CommitThreshold       int
	FailedReviewThreshold int
	Instruction           string
	FixGuidelines         string
	RoborevServerAddr     string
}

func DefaultOptions() Options {
	return Options{
		ConfigPath:            config.GlobalConfigPath(),
		TurnThreshold:         DefaultTurnThreshold,
		CommitThreshold:       DefaultCommitThreshold,
		FailedReviewThreshold: DefaultFailedReviewThreshold,
		Instruction:           DefaultInstruction,
	}
}

func ResolveOptionsForAgent(agent string, cli Options, changed map[string]bool) (Options, error) {
	agent = strings.ToLower(strings.TrimSpace(agent))
	isDroid := false
	if agent != "" {
		if _, ok := localProfile(agent); !ok {
			profile, err := kitagenthook.ParseAgent(agent)
			if err != nil {
				return Options{}, err
			}
			isDroid = profile == kitagenthook.AgentDroid
		}
	}
	opts, err := resolveOptions(cli, changed, isDroid)
	opts.MCP = cli.MCP
	if err != nil {
		return Options{}, err
	}
	if opts.ConfigPath == config.GlobalConfigPath() {
		return opts, nil
	}
	cfg, err := config.LoadGlobal()
	if err != nil {
		return Options{}, fmt.Errorf("load roborev config %s: %w", config.GlobalConfigPath(), err)
	}
	opts.FixGuidelines = cfg.FixGuidelines
	return opts, nil
}

func resolveOptions(cli Options, changed map[string]bool, isDroid bool) (Options, error) {
	opts := DefaultOptions()
	if changed["config"] {
		opts.ConfigPath = cli.ConfigPath
	}
	if err := applyConfig(&opts, isDroid); err != nil {
		return Options{}, err
	}
	envKeys := agentHookEnvKeys
	if isDroid {
		envKeys = droidHookEnvKeys
	}
	applyEnv(&opts, envKeys)
	if changed["turn-threshold"] {
		opts.TurnThreshold = cli.TurnThreshold
	}
	if changed["commit-threshold"] {
		opts.CommitThreshold = cli.CommitThreshold
	}
	if changed["failed-review-threshold"] {
		opts.FailedReviewThreshold = cli.FailedReviewThreshold
	}
	if changed["instruction"] {
		opts.Instruction = cli.Instruction
	}
	if changed["roborev-server"] {
		opts.RoborevServerAddr = cli.RoborevServerAddr
	}
	if opts.TurnThreshold < 0 {
		return Options{}, fmt.Errorf("turn threshold must be >= 0")
	}
	if opts.CommitThreshold < 0 {
		return Options{}, fmt.Errorf("commit threshold must be >= 0")
	}
	if opts.FailedReviewThreshold < 0 {
		return Options{}, fmt.Errorf("failed review threshold must be >= 0")
	}
	return opts, nil
}

func applyConfig(opts *Options, isDroid bool) error {
	cfg, err := config.LoadGlobalClientFrom(opts.ConfigPath)
	if err != nil {
		return fmt.Errorf("load roborev config %s: %w", opts.ConfigPath, err)
	}
	turn, commit, failed, instruction := cfg.AgentHook.TurnThreshold, cfg.AgentHook.CommitThreshold, cfg.AgentHook.FailedReviewThreshold, cfg.AgentHook.Instruction
	if isDroid {
		turn, commit, failed, instruction = cfg.DroidHook.TurnThreshold, cfg.DroidHook.CommitThreshold, cfg.DroidHook.FailedReviewThreshold, cfg.DroidHook.Instruction
	}
	opts.TurnThreshold = turn
	opts.CommitThreshold = commit
	opts.FailedReviewThreshold = failed
	if instruction != "" {
		opts.Instruction = instruction
	}
	if opts.ConfigPath == config.GlobalConfigPath() {
		opts.FixGuidelines = cfg.FixGuidelines
	}
	return nil
}

func applyEnv(opts *Options, keys optionEnvKeys) {
	if v, ok := envIntValue(keys.turnThreshold); ok {
		opts.TurnThreshold = v
	}
	if v, ok := envIntValue(keys.commitThreshold); ok {
		opts.CommitThreshold = v
	}
	if v, ok := envIntValue(keys.failedReviewThreshold); ok {
		opts.FailedReviewThreshold = v
	}
	if v := os.Getenv(keys.instruction); v != "" {
		opts.Instruction = v
	}
	if v := os.Getenv(keys.roborevServer); v != "" {
		opts.RoborevServerAddr = v
	}
}

func envIntValue(name string) (int, bool) {
	raw := os.Getenv(name)
	if raw == "" {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return n, true
}
