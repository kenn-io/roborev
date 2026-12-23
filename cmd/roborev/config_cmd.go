package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/tokens"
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

func globalConfigLoadError(err error) error {
	return withHint(fmt.Errorf("load global config: %w", err), "fix "+config.GlobalConfigPath()+" and try again")
}

// getValueForScope retrieves a single config key value from the appropriate scope.
func getValueForScope(ctx context.Context, resolver RepoResolver, key string, scope configScope) (string, error) {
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
		rows, rawRepo, err := loadMergedConfig(ctx, resolver, key)
		if err != nil {
			return "", err
		}
		for _, row := range rows {
			if row.Key == key {
				return row.Value, nil
			}
		}
		parts := strings.SplitN(key, ".", 3)
		acp := len(parts) == 3 && parts[0] == "acp"
		if !config.IsGlobalKey(key) || (acp && config.IsKeyInTOMLFile(rawRepo, strings.Join(parts[:2], "."))) {
			return "", fmt.Errorf("key %q is not set in local config", key)
		}
		if acp || strings.HasPrefix(key, "budget.agent_costs.") {
			return "", fmt.Errorf("key %q is not set in global config", key)
		}
		return config.GetConfigValue(&config.Config{}, key)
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
				defaultRepoResolver{ctx: cmd.Context()}, scope, cmd.ErrOrStderr(),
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

func validateConfigForScope(resolver RepoResolver, scope configScope, warnings io.Writer) error {
	switch scope {
	case scopeGlobal:
		globalCfg, err := config.LoadGlobalFrom(config.GlobalConfigPath())
		if err != nil {
			return globalConfigLoadError(err)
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
		return checkSettings(warnings, "", nil, globalCfg)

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
		return checkSettings(warnings, repoPath, repoCfg, nil)

	default:
		globalCfg, err := config.LoadGlobalFrom(config.GlobalConfigPath())
		if err != nil {
			return globalConfigLoadError(err)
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
		return checkSettings(warnings, repoPath, repoCfg, globalCfg)
	}
}

func checkSettings(warnings io.Writer, repoPath string, repo *config.RepoConfig, global *config.Config) error {
	warn := func(path string, keys []string) {
		if len(keys) > 0 {
			fmt.Fprintf(warnings, "Warning: %s: %s\n", unknownKeysCheck("", path, keys).Summary, strings.Join(keys, ", "))
		}
	}
	if global != nil {
		path := config.GlobalConfigPath()
		warn(path, ignoredGlobalKeys(path, global))
		if err := checkGlobalValues(global); err != nil {
			return err
		}
	}
	if repo != nil {
		keys, _ := config.UnknownRepoKeys(repoPath)
		warn(config.RepoConfigPath(repoPath), keys)
		if err := config.CheckRepoSettings(repo); err != nil {
			return fmt.Errorf("validate local config: %w", err)
		}
	}
	if err := checkRepoSnapshotDir(repoPath); err != nil {
		return err
	}
	if global != nil && repoPath != "" {
		var local config.ScheduleConfig
		if repo != nil {
			local = repo.Schedule
		}
		if _, err := config.ResolveSchedule(global.Schedule, local); err != nil {
			return err
		}
	}
	return prompt.CheckCustomReviewTypes(repoPath, repo, global)
}

// checkRepoSnapshotDir applies even without a .roborev.toml, since reviews
// then use the default snapshot directory. repoPath is empty outside a repo.
func checkRepoSnapshotDir(repoPath string) error {
	if repoPath == "" {
		return nil
	}
	return checkSnapshotDir(repoPath)
}

// checkSnapshotDir checks that reviews can use the repo's snapshot directory.
func checkSnapshotDir(repoPath string) error {
	dir, err := config.ResolveSnapshotDir(repoPath)
	if err != nil {
		return err
	}
	if err := git.ValidateRepoLocalPathNoSymlinks(repoPath, dir); err != nil {
		return err
	}
	if err := git.EnsureNoTrackedFilesUnder(repoPath, dir); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("snapshot_dir: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("snapshot_dir is not a directory: %s", dir)
	}
	return nil
}

// checkGlobalValues is shared by config validate and config set --global.
func checkGlobalValues(global *config.Config) error {
	if err := config.CheckGlobalSettings(global); err != nil {
		return fmt.Errorf("validate global config: %w", err)
	}
	if global.Cost.Endpoint != "" {
		if err := tokens.ValidateEndpoint(global.Cost.Endpoint); err != nil {
			return fmt.Errorf("cost.endpoint: %w", err)
		}
	}
	return nil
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
			val, err := getValueForScope(cmd.Context(), defaultRepoResolver{ctx: cmd.Context()}, args[0], scope)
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
				return listMergedConfig(cmd.Context(), defaultRepoResolver{ctx: cmd.Context()}, showOrigin)
			}
		},
	}
	cmd.Flags().BoolVar(&globalFlag, "global", false, "list global config only")
	cmd.Flags().BoolVar(&localFlag, "local", false, "list local repo config only")
	cmd.Flags().BoolVar(&showOrigin, "show-origin", false, "show where each value comes from (local, project, global, default, or local+global)")

	return cmd
}

func listGlobalConfig() error {
	cfg, err := loadClientConfig()
	if err != nil {
		return fmt.Errorf("load global config: %w", err)
	}
	raw, err := config.LoadRawGlobal()
	if err != nil {
		return globalConfigLoadError(err)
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

func loadMergedConfig(ctx context.Context, resolver RepoResolver, key string) ([]config.KeyValueOrigin, map[string]any, error) {
	var repoCfg *config.RepoConfig
	var rawRepo map[string]any
	repoPath, err := repoRoot(resolver)
	if err != nil {
		return nil, nil, fmt.Errorf("determine repository root: %w", err)
	}
	if repoPath != "" {
		repoCfg, err = config.LoadRepoConfig(repoPath)
		if err != nil {
			return nil, nil, fmt.Errorf("load repo config: %w", err)
		}
		rawRepo, err = config.LoadRawRepo(repoPath)
		if err != nil {
			return nil, nil, fmt.Errorf("load repo config: %w", err)
		}
	}

	cfg, err := loadClientConfig()
	if err != nil {
		if value, ok := config.LocalOnlyValue(repoCfg, rawRepo, key); ok {
			return []config.KeyValueOrigin{{Key: key, Value: value, Origin: "local"}}, rawRepo, nil
		}
		return nil, nil, fmt.Errorf("load global config: %w", err)
	}
	// List expands these maps into leaves, but get also accepts the whole map.
	if key == "acp" || key == "budget.agent_costs" {
		merged := *cfg
		merged.ACP = config.ResolveACPAgentConfigsFromConfig(repoCfg, cfg)
		value, err := config.GetConfigValue(&merged, key)
		return []config.KeyValueOrigin{{Key: key, Value: value}}, rawRepo, err
	}
	rawGlobal, _ := config.LoadRawGlobal()
	cfg = cfg.ForRepoCtx(ctx, repoPath)
	rows := config.MergedConfigWithOrigin(cfg, repoCfg, rawGlobal, rawRepo)
	for i := range rows {
		row := &rows[i]
		workflow, suffix, ok := strings.Cut(row.Key, "_model")
		if !ok {
			continue
		}
		switch workflow {
		case "review", "fix", "refine", "security", "design", "analyze":
			level := strings.TrimPrefix(suffix, "_")
			selected := config.ResolveAgentForWorkflowFromConfig("", repoCfg, cfg, workflow, level)
			model := agent.ResolveWorkflowModelForAgentFromConfig(selected, "", repoCfg, cfg, workflow, level)
			if model != row.Value {
				row.Value, row.Origin = model, "global"
				if model == "" {
					row.Origin = "default"
				} else if workflow == "review" && cfg.HasProjectReviewModel() {
					row.Origin = "project"
				}
			}
		}
	}
	if repoPath != "" {
		rows = slices.DeleteFunc(rows, func(row config.KeyValueOrigin) bool {
			return row.Key == "review_guidelines" || row.Key == "display_name"
		})
		if key == "" || key == "review_guidelines" {
			if guidelines, local := prompt.LocalGuidelinesFromConfig(repoPath, repoCfg, cfg); guidelines != "" {
				origin := "local+global"
				switch local {
				case guidelines:
					origin = "local"
				case "":
					origin = "global"
				}
				rows = append(rows, config.KeyValueOrigin{Key: "review_guidelines", Value: guidelines, Origin: origin})
			}
		}
		if row := config.DisplayNameFromConfig(repoCfg, cfg, ""); row.Value != "" {
			rows = append(rows, row)
		}
	}
	return rows, rawRepo, nil
}

func listMergedConfig(ctx context.Context, resolver RepoResolver, showOrigin bool) error {
	kvos, _, err := loadMergedConfig(ctx, resolver, "")
	if err != nil {
		return err
	}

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
		cfg, err := config.LoadGlobalForEdit(path)
		if err != nil {
			return withHint(fmt.Errorf("parse %s: %w", path, err), "fix "+path+" and try again")
		}
		before := reviewProblems(cfg, nil, nil)
		if err := config.SetConfigValue(cfg, key, value); err != nil {
			return err
		}
		if key == "auth_key" || key == "auth_key_file" {
			if err := cfg.ResolveAuthKey(); err != nil {
				return invalidValue(fmt.Errorf("%s: %w", key, err))
			}
		}
		if err := checkReviewAssignment(cfg, nil, nil, key, value, before); err != nil {
			return err
		}
		return config.UpdateGlobalField(path, cfg, key)
	}
	assignment := &config.RepoConfig{}
	if err := config.SetConfigValue(assignment, key, value); err != nil {
		return err
	}
	if key == "snapshot_dir" {
		root := filepath.Dir(path)
		dir, err := assignment.ResolveSnapshotDir(root)
		if err != nil {
			return invalidValue(err)
		}
		if err := prompt.ValidateSnapshotRoot(root, dir); err != nil {
			return invalidValue(fmt.Errorf("snapshot_dir: %w", err))
		}
	}
	return config.UpdateRepoFieldChecked(path, assignment, key, func(old *config.RepoConfig, oldRaw map[string]any, next *config.RepoConfig, raw map[string]any) error {
		global, err := config.LoadGlobalForEdit(config.GlobalConfigPath())
		if err != nil {
			switch key {
			case "ci.review_types", "ci.panel", "review.default_panel", "review.hook_review_panel":
				return err
			}
			global = config.DefaultConfig()
		}
		if key == "ci.panel" && strings.TrimSpace(value) == "" && config.ResolveCIPanelName(old, global) == config.ResolveCIPanelName(next, global) {
			return nil
		}
		return checkReviewAssignment(global, next, raw, key, value, reviewProblems(global, old, oldRaw))
	})
}

func reviewProblems(global *config.Config, repo *config.RepoConfig, raw map[string]any) []string {
	err := errors.Join(agent.ValidateStructuredReviewConfig(repo, global, raw),
		config.ValidateExperimentConfigs(global, repo, raw, structuredReviewExperimentCheck(global)))
	if err == nil {
		return nil
	}
	return strings.Split(err.Error(), "\n")
}

func checkReviewAssignment(global *config.Config, repo *config.RepoConfig, raw map[string]any, key, value string, before []string) error {
	var err error
	switch key {
	case "ci.review_types":
		types := global.CI.ReviewTypes
		if repo != nil {
			types = repo.CI.ReviewTypes
		}
		_, err = config.ValidateReviewTypesFromConfig(types, repo, global)
	case "ci.panel", "review.default_panel", "review.hook_review_panel":
		if key == "ci.panel" {
			value = config.ResolveCIPanelName(repo, global)
		}
		if value != "" {
			_, _, err = config.ResolveCIPanel(value, repo, global)
		}
	}
	if err != nil {
		return invalidValue(fmt.Errorf("%s: %w", key, err))
	}
	for _, problem := range reviewProblems(global, repo, raw) {
		if !slices.Contains(before, problem) {
			return invalidValue(fmt.Errorf("%s: %s", key, problem))
		}
	}
	return nil
}

// validateKeyForScope validates a key against the appropriate config scope.
func validateKeyForScope(key, value string, isGlobal bool) error {
	if isGlobal {
		return validateGlobalKey(key, value)
	}
	return validateRepoKey(key, value)
}

func validateGlobalKey(key, value string) error {
	cfg := config.DefaultConfig()
	if err := config.SetConfigValue(cfg, key, value); err != nil {
		repoCfg := &config.RepoConfig{}
		if key != "kata_rubrics.mode" && config.SetConfigValue(repoCfg, key, value) == nil {
			return fmt.Errorf("key %q is a per-repo setting (use without --global, or set in .roborev.toml)", key)
		}
		return err
	}
	if err := config.ValidateAgentReferences(cfg); err != nil {
		return err
	}
	if key == "auth_key_file" {
		return nil
	} // Check the active key after applying the edit.
	if err := cfg.ValidateValues(); err != nil {
		return err
	}
	return assignmentError(key, checkGlobalValues(cfg))
}

func validateRepoKey(key, value string) error {
	repoCfg := &config.RepoConfig{}
	if err := config.SetConfigValue(repoCfg, key, value); err != nil {
		cfg := config.DefaultConfig()
		if key != "kata_rubrics.mode" && config.SetConfigValue(cfg, key, value) == nil {
			return fmt.Errorf("key %q is a global setting (use --global to set in %s)", key, config.GlobalConfigPath())
		}
		return err
	}
	if err := config.ValidateAgentReferences(repoCfg); err != nil {
		return err
	}
	return assignmentError(key, config.CheckRepoSettings(repoCfg))
}

// assignmentError names key in err. The checked config holds only defaults plus
// the assignment, so any failure belongs to key.
func assignmentError(key string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return nil
}
