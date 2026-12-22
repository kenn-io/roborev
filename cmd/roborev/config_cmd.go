package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
)

// configScope represents which configuration source to read/write.
type configScope int

const (
	scopeMerged configScope = iota
	scopeGlobal
	scopeLocal
)

var errNotGitRepository = errors.New("not in a git repository")

// RepoResolver provides filesystem and git context.
type RepoResolver interface {
	RepoRoot() (string, error)
	WorkingDir() (string, error)
}

type defaultRepoResolver struct {
	ctx context.Context //nolint:containedctx // built per command from cmd.Context()
}

func (r defaultRepoResolver) RepoRoot() (string, error) {
	return gitrepo.Root(r.ctx, ".")
}

func (defaultRepoResolver) WorkingDir() (string, error) {
	return os.Getwd()
}

// determineScope returns the scope based on --global and --local flags.
func determineScope(globalFlag, localFlag bool) (configScope, error) {
	if globalFlag && localFlag {
		return 0, fmt.Errorf("cannot use both --global and --local")
	}
	if globalFlag {
		return scopeGlobal, nil
	}
	if localFlag {
		return scopeLocal, nil
	}
	return scopeMerged, nil
}

// repoRoot returns the git repo root for the current directory.
// Returns ("", nil) when the repo root is optional and not found.
func repoRoot(resolver RepoResolver) (string, error) {
	if root, err := resolver.RepoRoot(); err == nil {
		return root, nil
	}

	root, err := findRepoRoot(resolver)
	if err != nil {
		if errors.Is(err, errNotGitRepository) {
			return "", nil
		}
		return "", err
	}
	return root, nil
}

// requireRepoRoot returns the git repo root or an actionable error.
func requireRepoRoot(resolver RepoResolver) (string, error) {
	root, err := repoRoot(resolver)
	if err != nil {
		return "", fmt.Errorf("determine repository root: %w", err)
	}
	if root == "" {
		return "", errNotGitRepository
	}
	return root, nil
}

// findRepoRoot walks up from the current directory to find a git repo root.
func findRepoRoot(resolver RepoResolver) (string, error) {
	dir, err := resolver.WorkingDir()
	if err != nil {
		return "", err
	}
	return findRepoRootFrom(dir)
}

func findRepoRootFrom(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		ok, err := hasGitMetadata(dir)
		if err != nil {
			return "", err
		}
		if ok {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errNotGitRepository
		}
		dir = parent
	}
}

func hasGitMetadata(dir string) (bool, error) {
	gitPath := filepath.Join(dir, ".git")
	info, err := os.Stat(gitPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !info.IsDir() {
		data, err := os.ReadFile(gitPath)
		if err != nil {
			return false, err
		}
		return hasGitFileMetadata(dir, data)
	}

	return hasGitDirMetadata(gitPath)
}

func hasGitFileMetadata(dir string, data []byte) (bool, error) {
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return false, nil
	}
	gitDir = strings.TrimSpace(gitDir)
	if gitDir == "" {
		return false, nil
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}
	return hasGitDirMetadata(gitDir)
}

func hasGitDirMetadata(gitPath string) (bool, error) {
	headInfo, err := os.Stat(filepath.Join(gitPath, "HEAD"))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return !headInfo.IsDir(), nil
}

// getValueForScope retrieves a single config key value from the appropriate scope.
func getValueForScope(resolver RepoResolver, key string, scope configScope) (string, error) {
	switch scope {
	case scopeGlobal:
		cfg, err := loadClientConfig()
		if err != nil {
			return "", fmt.Errorf("load global config: %w", err)
		}
		val, err := config.GetConfigValue(cfg, key)
		if err != nil {
			return "", err
		}
		raw, _ := config.LoadRawGlobal()
		if raw == nil || !config.IsKeyInTOMLFile(raw, key) {
			return "", fmt.Errorf("key %q is not set in global config", key)
		}
		return val, nil

	case scopeLocal:
		repoPath, err := requireRepoRoot(resolver)
		if err != nil {
			return "", err
		}
		repoCfg, err := config.LoadRepoConfig(repoPath)
		if err != nil {
			return "", fmt.Errorf("load repo config: %w", err)
		}
		if repoCfg == nil {
			return "", fmt.Errorf("no local config (.roborev.toml) found")
		}
		val, err := config.GetConfigValue(repoCfg, key)
		if err != nil {
			return "", err
		}
		raw, _ := config.LoadRawRepo(repoPath)
		if raw == nil || !config.IsKeyInTOMLFile(raw, key) {
			return "", fmt.Errorf("key %q is not set in local config", key)
		}
		return val, nil

	default: // scopeMerged
		if !config.IsValidKey(key) {
			return "", fmt.Errorf("unknown config key: %q", key)
		}
		// Try local first, then global
		repoPath, err := repoRoot(resolver)
		if err != nil {
			return "", fmt.Errorf("determine repository root: %w", err)
		}
		if repoPath != "" {
			raw, err := config.LoadRawRepo(repoPath)
			if err != nil {
				return "", fmt.Errorf("load repo config: %w", err)
			}
			if raw != nil {
				if config.IsKeyInTOMLFile(raw, key) {
					repoCfg, err := config.LoadRepoConfig(repoPath)
					if err != nil {
						return "", fmt.Errorf("load repo config: %w", err)
					}
					val, err := config.GetConfigValue(repoCfg, key)
					if err != nil {
						return "", err
					}
					return val, nil
				}

				parts := strings.SplitN(key, ".", 3)
				if len(parts) == 3 && parts[0] == "acp" &&
					config.IsKeyInTOMLFile(raw, strings.Join(parts[:2], ".")) {
					return "", fmt.Errorf("key %q is not set in local config", key)
				}
			}
		}
		// Key not found in local config — check if it's a repo-only key
		if !config.IsGlobalKey(key) {
			return "", fmt.Errorf("key %q is not set in local config", key)
		}
		cfg, err := loadClientConfig()
		if err != nil {
			return "", fmt.Errorf("load global config: %w", err)
		}
		parts := strings.SplitN(key, ".", 3)
		if (len(parts) == 3 && parts[0] == "acp") || strings.HasPrefix(key, "budget.agent_costs.") {
			raw, err := config.LoadRawGlobal()
			if err != nil {
				return "", fmt.Errorf("load global config: %w", err)
			}
			if raw == nil || !config.IsKeyInTOMLFile(raw, key) {
				return "", fmt.Errorf("key %q is not set in global config", key)
			}
		}
		return config.GetConfigValue(cfg, key)
	}
}

func configCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Get and set roborev configuration",
		Long:  "Inspect or modify roborev configuration values. Similar to git config.",
	}

	cmd.AddCommand(configGetCmd())
	cmd.AddCommand(configSetCmd())
	cmd.AddCommand(configListCmd())
	cmd.AddCommand(configValidateCmd())

	return cmd
}

func configValidateCmd() *cobra.Command {
	var globalFlag, localFlag bool

	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate roborev configuration and experiments",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			scope, err := determineScope(globalFlag, localFlag)
			if err != nil {
				return usageErr(cmd, err)
			}
			if err := validateConfigForScope(
				defaultRepoResolver{ctx: cmd.Context()}, scope,
			); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "configuration is valid")
			return err
		},
	}
	cmd.Flags().BoolVar(&globalFlag, "global", false, "validate global config only")
	cmd.Flags().BoolVar(&localFlag, "local", false, "validate local repo config only")

	return cmd
}

func validateConfigForScope(resolver RepoResolver, scope configScope) error {
	switch scope {
	case scopeGlobal:
		globalCfg, err := config.LoadGlobalFrom(config.GlobalConfigPath())
		if err != nil {
			return fmt.Errorf("load global config: %w", err)
		}
		if err := globalCfg.Validate(); err != nil {
			return fmt.Errorf("validate global config: %w", err)
		}
		if err := agent.ValidateStructuredReviewConfig(nil, globalCfg, nil); err != nil {
			return fmt.Errorf("validate global config: %w", err)
		}
		if err := config.ValidateExperimentConfigs(
			globalCfg, nil, nil, structuredReviewExperimentCheck(globalCfg),
		); err != nil {
			return fmt.Errorf("validate global config: %w", err)
		}
		return nil

	case scopeLocal:
		repoPath, err := requireRepoRoot(resolver)
		if err != nil {
			return err
		}
		repoCfg, rawRepo, err := config.LoadRepoConfigWithRaw(repoPath)
		if err != nil {
			return fmt.Errorf("load local config: %w", err)
		}
		if repoCfg == nil {
			return fmt.Errorf("no local config (.roborev.toml) found")
		}
		if err := repoCfg.Validate(); err != nil {
			return fmt.Errorf("validate local config: %w", err)
		}
		if err := config.ValidateEffectiveReviewConfig(nil, repoCfg); err != nil {
			return fmt.Errorf("validate local config: %w", err)
		}
		if err := agent.ValidateStructuredReviewConfig(repoCfg, nil, rawRepo); err != nil {
			return fmt.Errorf("validate local config: %w", err)
		}
		if err := config.ValidateRepoExperimentConfigs(
			repoCfg, rawRepo, structuredReviewExperimentCheck(nil),
		); err != nil {
			return fmt.Errorf("validate local config: %w", err)
		}
		return nil

	default:
		globalCfg, err := config.LoadGlobalFrom(config.GlobalConfigPath())
		if err != nil {
			return fmt.Errorf("load global config: %w", err)
		}
		repoPath, err := repoRoot(resolver)
		if err != nil {
			return fmt.Errorf("determine repository root: %w", err)
		}
		var repoCfg *config.RepoConfig
		var rawRepo map[string]any
		if repoPath != "" {
			repoCfg, rawRepo, err = config.LoadRepoConfigWithRaw(repoPath)
			if err != nil {
				return fmt.Errorf("load local config: %w", err)
			}
		}
		if err := globalCfg.Validate(); err != nil {
			return fmt.Errorf("validate merged config: %w", err)
		}
		if err := repoCfg.Validate(); err != nil {
			return fmt.Errorf("validate merged config: %w", err)
		}
		if err := config.ValidateEffectiveReviewConfig(globalCfg, repoCfg); err != nil {
			return fmt.Errorf("validate merged config: %w", err)
		}
		if err := agent.ValidateStructuredReviewConfig(repoCfg, globalCfg, rawRepo); err != nil {
			return fmt.Errorf("validate merged config: %w", err)
		}
		if err := config.ValidateExperimentConfigs(
			globalCfg, repoCfg, rawRepo, structuredReviewExperimentCheck(globalCfg),
		); err != nil {
			return fmt.Errorf("validate merged config: %w", err)
		}
		return nil
	}
}

// structuredReviewExperimentCheck applies the custom review type agent check
// to each experiment's config, since an experiment can move a review type or
// panel member onto an agent that cannot run it.
func structuredReviewExperimentCheck(globalCfg *config.Config) config.ExperimentConfigCheck {
	return func(effective *config.RepoConfig, raw map[string]any) error {
		return agent.ValidateStructuredReviewConfig(effective, globalCfg, raw)
	}
}

func configGetCmd() *cobra.Command {
	var globalFlag, localFlag bool

	cmd := &cobra.Command{
		Use:   "get <key>",
		Short: "Get a configuration value",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			scope, err := determineScope(globalFlag, localFlag)
			if err != nil {
				return usageErr(cmd, err)
			}
			if !config.IsValidKey(args[0]) {
				return withHint(invalidValue(fmt.Errorf("unknown config key: %q", args[0])), "inspect configured keys with 'roborev config list'; see 'roborev config set --help' for key examples")
			}
			val, err := getValueForScope(defaultRepoResolver{ctx: cmd.Context()}, args[0], scope)
			if err != nil {
				return err
			}
			if config.IsSensitiveKey(args[0]) && val != "" {
				val = config.MaskValue(val)
			}
			fmt.Println(val)
			return nil
		},
	}
	cmd.Flags().BoolVar(&globalFlag, "global", false, "get from global config only")
	cmd.Flags().BoolVar(&localFlag, "local", false, "get from local repo config only")

	return cmd
}

func configSetCmd() *cobra.Command {
	var globalFlag, localFlag bool

	cmd := &cobra.Command{
		Use:   "set <key> <value>",
		Short: "Set a configuration value",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			key, value := args[0], args[1]
			if !config.IsValidKey(key) {
				return withHint(invalidValue(fmt.Errorf("unknown config key: %q", key)), "inspect configured keys with 'roborev config list'; see 'roborev config set --help' for key examples")
			}

			scope, err := determineScope(globalFlag, localFlag)
			if err != nil {
				return usageErr(cmd, err)
			}

			if scope == scopeGlobal {
				return setConfigKey(config.GlobalConfigPath(), key, value, true)
			}

			// Default (and --local): set in local config
			repoPath, err := requireRepoRoot(defaultRepoResolver{ctx: cmd.Context()})
			if err != nil {
				if errors.Is(err, errNotGitRepository) {
					return fmt.Errorf("%w (use --global for global config)", errNotGitRepository)
				}
				return err
			}
			localPath := filepath.Join(repoPath, ".roborev.toml")
			return setConfigKey(localPath, key, value, false)
		},
	}

	cmd.Flags().BoolVar(&globalFlag, "global", false, "set in global config")
	cmd.Flags().BoolVar(&localFlag, "local", false, "set in local repo config (default)")

	return cmd
}

func configListCmd() *cobra.Command {
	var globalFlag, localFlag, showOrigin bool

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List configuration values",
		RunE: func(cmd *cobra.Command, args []string) error {
			scope, err := determineScope(globalFlag, localFlag)
			if err != nil {
				return usageErr(cmd, err)
			}

			switch scope {
			case scopeGlobal:
				return listGlobalConfig()
			case scopeLocal:
				return listLocalConfig(defaultRepoResolver{ctx: cmd.Context()})
			default:
				return listMergedConfig(defaultRepoResolver{ctx: cmd.Context()}, showOrigin)
			}
		},
	}
	cmd.Flags().BoolVar(&globalFlag, "global", false, "list global config only")
	cmd.Flags().BoolVar(&localFlag, "local", false, "list local repo config only")
	cmd.Flags().BoolVar(&showOrigin, "show-origin", false, "show where each value comes from (global/local/default)")

	return cmd
}

func listGlobalConfig() error {
	cfg, err := loadClientConfig()
	if err != nil {
		return fmt.Errorf("load global config: %w", err)
	}
	raw, err := config.LoadRawGlobal()
	if err != nil {
		return fmt.Errorf("load global config: %w", err)
	}
	printKeyValues(config.ListExplicitKeys(cfg, raw))
	return nil
}

func listLocalConfig(resolver RepoResolver) error {
	repoPath, err := requireRepoRoot(resolver)
	if err != nil {
		return err
	}
	repoCfg, err := config.LoadRepoConfig(repoPath)
	if err != nil {
		return fmt.Errorf("load repo config: %w", err)
	}
	if repoCfg == nil {
		return fmt.Errorf("no local config (.roborev.toml) found")
	}
	raw, err := config.LoadRawRepo(repoPath)
	if err != nil {
		return fmt.Errorf("load repo config: %w", err)
	}
	printKeyValues(config.ListExplicitKeys(repoCfg, raw))
	return nil
}

func listMergedConfig(resolver RepoResolver, showOrigin bool) error {
	cfg, err := loadClientConfig()
	if err != nil {
		return fmt.Errorf("load global config: %w", err)
	}
	rawGlobal, _ := config.LoadRawGlobal()

	var repoCfg *config.RepoConfig
	var rawRepo map[string]any
	repoPath, err := repoRoot(resolver)
	if err != nil {
		return fmt.Errorf("determine repository root: %w", err)
	}
	if repoPath != "" {
		repoCfg, err = config.LoadRepoConfig(repoPath)
		if err != nil {
			return fmt.Errorf("load repo config: %w", err)
		}
		rawRepo, err = config.LoadRawRepo(repoPath)
		if err != nil {
			return fmt.Errorf("load repo config: %w", err)
		}
	}

	kvos := config.MergedConfigWithOrigin(cfg, repoCfg, rawGlobal, rawRepo)
	if showOrigin {
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		for _, kvo := range kvos {
			val := kvo.Value
			if config.IsSensitiveKey(kvo.Key) {
				val = config.MaskValue(val)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\n", kvo.Origin, kvo.Key, val)
		}
		return w.Flush()
	}

	for _, kvo := range kvos {
		val := kvo.Value
		if config.IsSensitiveKey(kvo.Key) {
			val = config.MaskValue(val)
		}
		fmt.Printf("%s=%s\n", kvo.Key, val)
	}
	return nil
}

// printKeyValues prints key-value pairs, masking sensitive values
func printKeyValues(kvs []config.KeyValue) {
	for _, kv := range kvs {
		val := kv.Value
		if config.IsSensitiveKey(kv.Key) {
			val = config.MaskValue(val)
		}
		fmt.Printf("%s=%s\n", kv.Key, val)
	}
}

// setConfigKey sets a key in a TOML config file.
func setConfigKey(path, key, value string, isGlobal bool) error {
	err := validateKeyForScope(key, value, isGlobal)
	if err != nil {
		return withHint(invalidValue(err), "run 'roborev config list' for keys; use --global for global settings")
	}

	if isGlobal {
		cfg, err := config.LoadGlobalClientFrom(path)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		if err := config.SetConfigValue(cfg, key, value); err != nil {
			return err
		}
		if err := checkGlobalAssignment(path, cfg, key, value); err != nil {
			return err
		}
		return config.SaveGlobalTo(path, cfg)
	}

	repoDir := filepath.Dir(path)
	repoCfg, err := config.LoadRepoConfig(repoDir)
	if err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if repoCfg == nil {
		repoCfg = &config.RepoConfig{}
	}
	if err := config.SetConfigValue(repoCfg, key, value); err != nil {
		return err
	}
	if err := checkRepoAssignment(path, repoCfg, key, value); err != nil {
		return err
	}
	return config.SaveRepoConfigToWithExplicitKeys(path, repoCfg, key)
}

// checkGlobalAssignment rejects problems that assigning key adds to the global
// config at path. Problems already in the file don't block the write.
func checkGlobalAssignment(path string, after *config.Config, key, value string) error {
	before, err := config.LoadGlobalClientFrom(path)
	if err != nil {
		return err
	}
	defs := &config.Config{Review: reviewDefinitions(after.Review)}
	assigned := &config.Config{Review: reviewDefinitions(after.Review)}
	if err := config.SetConfigValue(assigned, key, value); err != nil {
		return err
	}
	err = errors.Join(
		addedProblems(
			config.ValidateReviewReferences(defs, nil),
			config.ValidateReviewReferences(assigned, nil),
		),
		addedProblems(before.ValidateAuthKeySource(), after.ValidateAuthKeySource()),
		addedProblems(
			structuredReviewProblems(before, nil, nil),
			structuredReviewProblems(after, nil, nil),
		),
	)
	if err != nil {
		return invalidValue(fmt.Errorf("%s: %w", key, err))
	}
	return nil
}

// checkRepoAssignment is checkGlobalAssignment for a repo config. A global file
// that doesn't load fails only assignments that need it.
func checkRepoAssignment(path string, cfg *config.RepoConfig, key, value string) error {
	before, raw, err := config.LoadRepoConfigWithRaw(filepath.Dir(path))
	if err != nil {
		return err
	}
	after, afterRaw, err := config.PreviewRepoConfig(path, cfg, key)
	if err != nil {
		return err
	}
	globalCfg, globalErr := config.LoadGlobalClientFrom(config.GlobalConfigPath())
	var globalReview config.ReviewConfig
	if globalCfg != nil {
		globalReview = reviewDefinitions(globalCfg.Review)
	}
	globalDefs := &config.Config{Review: globalReview}
	defs := &config.RepoConfig{Review: reviewDefinitions(after.Review)}
	assigned := &config.RepoConfig{Review: reviewDefinitions(after.Review)}
	if err := config.SetConfigValue(assigned, key, value); err != nil {
		return err
	}
	err = errors.Join(
		addedProblems(
			config.ValidateReviewReferences(globalDefs, defs),
			config.ValidateReviewReferences(globalDefs, assigned),
		),
		addedProblems(
			structuredReviewProblems(globalCfg, before, raw),
			structuredReviewProblems(globalCfg, after, afterRaw),
		),
	)
	if err == nil {
		return nil
	}
	if globalErr != nil {
		return globalErr
	}
	return invalidValue(fmt.Errorf("%s: %w", key, err))
}

// reviewDefinitions keeps what review references point at, without the references.
func reviewDefinitions(review config.ReviewConfig) config.ReviewConfig {
	return config.ReviewConfig{Types: review.Types, Subagents: review.Subagents, Panels: review.Panels}
}

// structuredReviewProblems runs the agent check on the configured settings and
// on each experiment's overlay of them.
func structuredReviewProblems(global *config.Config, repo *config.RepoConfig, raw map[string]any) error {
	return errors.Join(
		agent.ValidateStructuredReviewConfig(repo, global, raw),
		config.ValidateExperimentConfigs(global, repo, raw, structuredReviewExperimentCheck(global)),
	)
}

// addedProblems returns the lines of after's message that before's doesn't have.
func addedProblems(before, after error) error {
	if after == nil {
		return nil
	}
	var old []string
	if before != nil {
		old = strings.Split(before.Error(), "\n")
	}
	var added []error
	for line := range strings.SplitSeq(after.Error(), "\n") {
		if !slices.Contains(old, line) {
			added = append(added, errors.New(line))
		}
	}
	return errors.Join(added...)
}

// validateKeyForScope validates a key against the appropriate config scope.
func validateKeyForScope(key, value string, isGlobal bool) error {
	if isGlobal {
		cfg := config.DefaultConfig()
		if err := config.SetConfigValue(cfg, key, value); err != nil {
			repoCfg := &config.RepoConfig{}
			if key != "kata_rubrics.mode" && config.SetConfigValue(repoCfg, key, value) == nil {
				return fmt.Errorf("key %q is a per-repo setting (use without --global, or set in .roborev.toml)", key)
			}
			return err
		}
		return cfg.ValidateValues()
	}

	repoCfg := &config.RepoConfig{}
	if err := config.SetConfigValue(repoCfg, key, value); err != nil {
		cfg := config.DefaultConfig()
		if key != "kata_rubrics.mode" && config.SetConfigValue(cfg, key, value) == nil {
			return fmt.Errorf("key %q is a global setting (use --global to set in %s)", key, config.GlobalConfigPath())
		}
		return err
	}
	return nil
}
