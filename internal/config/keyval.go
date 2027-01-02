package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/bmatcuk/doublestar/v4"
	tomlv2 "github.com/pelletier/go-toml/v2"
	"go.kenn.io/kit/secretref"
)

// KeyValue represents a config key and its value
type KeyValue struct {
	Key   string
	Value string
}

// sensitiveKeys is populated at init time by scanning Config and RepoConfig
// struct tags for `sensitive:"true"`, so new sensitive fields are automatically
// detected without maintaining a separate list.
var (
	sensitiveKeys map[string]bool
	secretRefKeys map[string]bool
)

var secretRefType = reflect.TypeFor[secretref.Ref]()

func init() {
	sensitiveKeys = make(map[string]bool)
	secretRefKeys = make(map[string]bool)
	collectSensitiveKeys(reflect.TypeFor[Config](), "", sensitiveKeys, secretRefKeys)
	collectSensitiveKeys(reflect.TypeFor[RepoConfig](), "", sensitiveKeys, secretRefKeys)
}

// getTOMLKey extracts the TOML key name from a struct field's tag.
// Returns "" if the field has no toml tag.
func getTOMLKey(field reflect.StructField) string {
	tag := field.Tag.Get("toml")
	if tag == "" {
		return ""
	}
	return strings.Split(tag, ",")[0]
}

func structType(t reflect.Type) (reflect.Type, bool) {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() == reflect.Slice {
		t = t.Elem()
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
	}
	return t, t.Kind() == reflect.Struct && !isSelfEncoded(t)
}

// tomlValueMarshaler is a type that writes itself as one TOML value, such as
// a secret that is either a string or a table. Config keys treat it as a
// single value rather than a table of nested keys.
type tomlValueMarshaler interface {
	MarshalTOML() ([]byte, error)
}

var tomlValueMarshalerType = reflect.TypeFor[tomlValueMarshaler]()

func isSelfEncoded(t reflect.Type) bool {
	return t.Implements(tomlValueMarshalerType) || reflect.PointerTo(t).Implements(tomlValueMarshalerType)
}

// isInlineEmbeddedStructField identifies anonymous embedded structs that are
// represented inline (no TOML tag on the embedding field).
func isInlineEmbeddedStructField(field reflect.StructField) bool {
	if !field.Anonymous || getTOMLKey(field) != "" {
		return false
	}
	_, isStruct := structType(field.Type)
	return isStruct
}

// collectSensitiveKeys walks struct fields and records TOML keys tagged sensitive:"true".
func collectSensitiveKeys(t reflect.Type, prefix string, out, refs map[string]bool) {
	for field := range t.Fields() {
		tagKey := getTOMLKey(field)
		ft, ftIsStruct := structType(field.Type)

		if tagKey == "" {
			if isInlineEmbeddedStructField(field) {
				collectSensitiveKeys(ft, prefix, out, refs)
			}
			continue
		}
		fullKey := tagKey
		if prefix != "" {
			fullKey = prefix + "." + tagKey
		}
		if ftIsStruct {
			collectSensitiveKeys(ft, fullKey, out, refs)
			continue
		}
		if field.Tag.Get("sensitive") == "true" {
			out[fullKey] = true
			if ft == secretRefType {
				refs[fullKey] = true
			}
		}
	}
}

// IsValidKey returns true if the key is recognized by either Config or RepoConfig.
func IsValidKey(key string) bool {
	return hasLeafConfigKey(reflect.ValueOf(Config{}), key) || hasLeafConfigKey(reflect.ValueOf(RepoConfig{}), key)
}

// IsGlobalKey returns true if the key belongs to the global Config struct.
func IsGlobalKey(key string) bool {
	return hasLeafConfigKey(reflect.ValueOf(Config{}), key)
}

// IsSensitiveKey returns true if the key holds a secret that should be masked.
func IsSensitiveKey(key string) bool {
	return sensitiveKeys[key]
}

func hasLeafConfigKey(v reflect.Value, key string) bool {
	field, err := FindFieldByTOMLKey(v, key)
	if err != nil {
		return false
	}
	// Slices and maps are leaf values (e.g., []HookConfig is "hooks"); only
	// direct structs and pointer-to-structs require dot-traversal.
	t := field.Type()
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Kind() != reflect.Struct || isSelfEncoded(t)
}

// MaskValue returns a masked version of a sensitive value, showing only the last 4 chars.
func MaskValue(val string) string {
	if len(val) <= 4 {
		return "****"
	}
	return "****" + val[len(val)-4:]
}

// MaskConfigValue masks a formatted config value for display. For secretref.Ref
// keys, non-secret references such as { env = "NAME" } are returned verbatim
// while literal values are masked on the underlying secret without TOML quotes.
func MaskConfigValue(key, val string) string {
	if !IsSensitiveKey(key) {
		return val
	}
	if secretRefKeys[key] {
		if val == "" {
			return ""
		}
		var holder struct {
			V secretref.Ref `toml:"v"`
		}
		if _, err := toml.Decode("v = "+val, &holder); err != nil {
			return MaskValue(val)
		}
		if holder.V.Value != "" {
			return MaskValue(holder.V.Value)
		}
		if holder.V.IsZero() {
			return ""
		}
		return val
	}
	return MaskValue(val)
}

// KeyValueOrigin represents a config key, its value, and where it came from
type KeyValueOrigin struct {
	Key    string
	Value  string
	Origin string // "global", "local", "default"
}

// LoadRawGlobal loads the global config file as a raw TOML map.
func LoadRawGlobal() (map[string]any, error) {
	return LoadRawTOML(GlobalConfigPath())
}

// LoadRawRepo loads the repo config file as a raw TOML map. It applies the
// same linked-worktree fallback as LoadRepoConfig (via RepoConfigPath) so
// explicit-key detection sees the authoritative config even when it lives only
// in the main checkout.
func LoadRawRepo(repoPath string) (map[string]any, error) {
	return LoadRawTOML(RepoConfigPath(repoPath))
}

// LoadRawTOML loads a TOML file as a raw map.
func LoadRawTOML(path string) (map[string]any, error) {
	raw := make(map[string]any)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil, nil
	}
	if _, err := toml.DecodeFile(path, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// IsKeyInTOMLFile checks whether a dot-separated key was explicitly present
// in a raw TOML map (as returned by toml.Decode into map[string]interface{}).
// This correctly detects explicit false/0 values that IsZero would miss.
func IsKeyInTOMLFile(raw map[string]any, key string) bool {
	if name, ok := strings.CutPrefix(key, "budget.agent_costs."); ok {
		budget, _ := raw["budget"].(map[string]any)
		costs, _ := budget["agent_costs"].(map[string]any)
		_, exists := costs[name]
		return exists
	}
	parts := strings.SplitN(key, ".", 2)
	val, ok := raw[parts[0]]
	if !ok {
		return false
	}
	if len(parts) == 1 {
		return true
	}
	sub, ok := val.(map[string]any)
	if !ok {
		return false
	}
	return IsKeyInTOMLFile(sub, parts[1])
}

// GetConfigValue retrieves a value from a config struct by its TOML key.
// Supports dot-separated keys for nested structs (e.g., "sync.enabled").
func GetConfigValue(cfg any, key string) (string, error) {
	v := reflect.ValueOf(cfg)
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return "", fmt.Errorf("expected struct, got %s", v.Kind())
	}

	field, err := FindFieldByTOMLKey(v, key)
	if err != nil {
		return "", err
	}

	return formatValue(field), nil
}

// SetConfigValue sets a value on a config struct by its TOML key.
// Converts the string value to the appropriate Go type.
func SetConfigValue(cfg any, key string, value string) error {
	if key == "kata_rubrics.mode" {
		switch cfg.(type) {
		case *Config:
			if err := validateKataRubricsMode(value, true, true); err != nil {
				return err
			}
		case *RepoConfig:
			if err := validateKataRubricsMode(value, false, true); err != nil {
				return err
			}
		}
	}
	v := reflect.ValueOf(cfg)
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return fmt.Errorf("expected pointer to struct, got %s", v.Kind())
	}

	return setFieldByTOMLKey(v, key, value)
}

// ListExplicitKeys returns key-value pairs only for keys explicitly present
// in the raw TOML map. This avoids showing default values or dropping
// explicit zero/false/empty values.
func ListExplicitKeys(cfg any, raw map[string]any) []KeyValue {
	if raw == nil {
		return nil
	}
	v := reflect.ValueOf(cfg)
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return nil
	}

	all := listAllFields(v, "")
	var result []KeyValue
	for _, kv := range all {
		if IsKeyInTOMLFile(raw, kv.Key) {
			result = append(result, kv)
		}
	}
	return result
}

// kvMap builds a map from key to formatted value for all fields in a struct.
func kvMap(cfg any) map[string]string {
	v := reflect.ValueOf(cfg)
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	m := make(map[string]string)
	for _, kv := range listAllFields(v, "") {
		m[kv.Key] = kv.Value
	}
	return m
}

// determineOrigin decides the origin label for a global config key.
// It returns ("", false) if the key should be omitted from output.
func determineOrigin(key, value, defaultValue string, rawGlobal map[string]any) (string, bool) {
	isDefault := defaultValue == value
	isEmptyDefault := value == "" || value == "0" || value == "false" || value == "[]"
	explicitInGlobal := IsKeyInTOMLFile(rawGlobal, key)

	if isEmptyDefault && !explicitInGlobal {
		return "", false
	}
	if explicitInGlobal {
		return "global", true
	}
	if isDefault {
		return "default", true
	}
	return "global", true
}

// Some settings use an explicit empty value to clear a global choice.
func overridesGlobal(repo *RepoConfig, key, value string) bool {
	switch key {
	case "ci.reviews":
		return true
	case "post_commit_quiet_period", "post_commit_batch_size", "reuse_review_session_lookback",
		"fix_commit_author", "fix_commit_co_authored_by", "schedule.types", "schedule.paths",
		"auto_design_review.trigger_paths", "auto_design_review.skip_paths",
		"auto_design_review.trigger_message_patterns", "auto_design_review.skip_message_patterns":
		return true
	case "session_context.mode":
		return value == "off"
	case "ci.review_default_branch":
		return value == "false"
	}
	if strings.HasPrefix(key, "acp.") {
		return true
	}
	field, err := FindFieldByTOMLKey(reflect.ValueOf(repo).Elem(), key)
	if err != nil {
		return false
	}
	switch field.Kind() {
	case reflect.String:
		return strings.TrimSpace(value) != ""
	case reflect.Slice, reflect.Map:
		return field.Len() > 0
	case reflect.Int, reflect.Int64:
		return field.Int() > 0
	default:
		return true // Includes pointers explicitly set to zero or false.
	}
}

func projectValue(p ProjectConfig, key string) string {
	switch key {
	case "review_model":
		return strings.TrimSpace(p.ReviewModel)
	case "review_reasoning":
		return strings.TrimSpace(p.ReviewReasoning)
	case "ci.synthesis_model":
		return strings.TrimSpace(p.SynthesisModel)
	}
	return ""
}

func localValue(global *Config, repo *RepoConfig, key, value string) (string, string) {
	var merged any
	switch key {
	case "hooks":
		if len(global.Hooks) > 0 {
			merged = slices.Concat(global.Hooks, repo.Hooks)
		}
	case "review.types", "review.subagents", "review.panels":
		review := MergeReviewConfig(repo.Review, global.Review)
		switch key {
		case "review.types":
			if len(review.Types) > len(repo.Review.Types) {
				merged = review.Types
			}
		case "review.subagents":
			if len(review.Subagents) > len(repo.Review.Subagents) {
				merged = review.Subagents
			}
		case "review.panels":
			if len(review.Panels) > len(repo.Review.Panels) {
				merged = review.Panels
			}
		}
	}
	if merged != nil {
		return formatValue(reflect.ValueOf(merged)), "local+global"
	}
	return value, "local"
}

// mergedAnalyzeValue overlays the repository's analysis settings on the global
// ones. The origin is "local" when the global settings add nothing.
func mergedAnalyzeValue(global, repo map[string]AnalyzeConfig, repoValue string) (string, string) {
	merged := maps.Clone(global)
	for name, local := range repo {
		base := merged[name]
		merged[name] = AnalyzeConfig{
			Agent:     cmp.Or(strings.TrimSpace(local.Agent), base.Agent),
			Model:     cmp.Or(strings.TrimSpace(local.Model), base.Model),
			Reasoning: cmp.Or(strings.TrimSpace(local.Reasoning), base.Reasoning),
		}
	}
	value := formatValue(reflect.ValueOf(merged))
	if value == repoValue {
		return value, "local"
	}
	return value, "local+global"
}

// MergedConfigWithOrigin returns merged settings with their origins.
// Set requested to the key being read, or leave it empty to list all settings.
// global is the loaded global config (already has defaults applied by LoadGlobal).
// repo is the loaded repo config (nil if no .roborev.toml).
// rawGlobal and rawRepo are raw TOML maps for detecting explicit presence of
// false/0 values. Pass nil if not available.
func MergedConfigWithOrigin(global *Config, repo *RepoConfig, rawGlobal, rawRepo map[string]any, requested string) ([]KeyValueOrigin, error) {
	defaultMap := kvMap(DefaultConfig())
	repoValMap := make(map[string]string)
	if repo != nil {
		repoValMap = kvMap(repo)
	}

	globalKVs := listAllFields(reflect.ValueOf(global).Elem(), "")

	var result []KeyValueOrigin
	globalKeySet := make(map[string]bool)
	for _, kv := range globalKVs {
		key, value := kv.Key, kv.Value
		globalKeySet[key] = true
		origin, show := determineOrigin(key, value, defaultMap[key], rawGlobal)
		project := projectValue(global.project, key)
		acpKey, acp := acpAgentTableKey(key)
		switch {
		case key == "experiments" && requested != "" && requested != key:
			continue
		case key == "experiments" && repo != nil && len(repo.Experiments) > 0:
			defs, err := mergeExperimentDefinitions(global, repo)
			if err != nil {
				return nil, err
			}
			value, origin = formatValue(reflect.ValueOf(defs)), "local"
			if len(global.Experiments) > 0 {
				origin = "local+global"
			}
		case key == "analyze" && repo != nil && len(repo.Analyze) > 0 && len(global.Analyze) > 0:
			value, origin = mergedAnalyzeValue(global.Analyze, repo.Analyze, repoValMap[key])
		case key == "exclude_patterns":
			var local []string
			if repo != nil {
				local = mergePatterns(repo.ExcludePatterns, nil)
			}
			patterns := mergePatterns(local, global.ExcludePatterns)
			if len(local) > 0 {
				origin = "local"
				if len(mergePatterns(global.ExcludePatterns, nil)) > 0 {
					origin = "local+global"
				}
			} else if !show {
				continue
			}
			value = strings.Join(patterns, ",")
		case repo != nil && IsKeyInTOMLFile(rawRepo, key) && overridesGlobal(repo, key, repoValMap[key]):
			value, origin = localValue(global, repo, key, repoValMap[key])
		case acp && IsKeyInTOMLFile(rawRepo, acpKey):
			// Local ACP tables replace the whole agent, including omitted fields.
			continue
		case project != "":
			value, origin = project, "project"
		case (key == "tui.filter_repo" || key == "tui.filter_branch") && value == "":
			value, origin = "true", "default"
		case key == "review_reasoning" && strings.TrimSpace(value) == "":
			value, origin = "thorough", "default"
		case (key == "fix_reasoning" || key == "refine_reasoning") && strings.TrimSpace(value) == "":
			value, origin = "standard", "default"
		case !show:
			continue
		}
		result = append(result, KeyValueOrigin{Key: key, Value: value, Origin: origin})
	}

	// Add repo-only keys not in global (e.g., "agent", "review_guidelines")
	if name := strings.TrimSpace(global.project.DisplayName); name != "" && strings.TrimSpace(repoValMap["display_name"]) == "" {
		result = append(result, KeyValueOrigin{Key: "display_name", Value: name, Origin: "project"})
		globalKeySet["display_name"] = true
	}
	if row, ok := projectCIReasoning(global, repo); ok {
		result = append(result, row)
		globalKeySet[row.Key] = true
	}
	for _, key := range slices.Sorted(maps.Keys(repoValMap)) {
		if !globalKeySet[key] && IsKeyInTOMLFile(rawRepo, key) {
			result = append(result, KeyValueOrigin{Key: key, Value: repoValMap[key], Origin: "local"})
		}
	}

	return result, nil
}

// projectCIReasoning returns the ci.reasoning row when the project table decides it.
func projectCIReasoning(global *Config, repo *RepoConfig) (KeyValueOrigin, bool) {
	localWins := repo != nil && strings.TrimSpace(repo.CI.Reasoning) != "" && global.PanelReasoningOverride() == ""
	if localWins || strings.TrimSpace(global.project.ReviewReasoning) == "" {
		return KeyValueOrigin{}, false
	}
	value, err := ResolveCIReasoning("", repo, global)
	return KeyValueOrigin{Key: "ci.reasoning", Value: value, Origin: "project"}, err == nil
}

func acpAgentTableKey(key string) (string, bool) {
	parts := strings.Split(key, ".")
	if len(parts) < 3 || parts[0] != "acp" || parts[1] == "" {
		return "", false
	}
	return strings.Join(parts[:2], "."), true
}

// FindFieldByTOMLKey locates a struct field by its TOML tag, supporting dot notation.
// It never mutates the struct; nil pointer fields are resolved via a throwaway zero struct.
func FindFieldByTOMLKey(v reflect.Value, key string) (reflect.Value, error) {
	return findFieldByTOMLKey(v, key, false)
}

type unknownConfigKeyError struct {
	key string
}

func (e unknownConfigKeyError) Error() string {
	return fmt.Sprintf("unknown config key: %q", e.key)
}

func isUnknownConfigKeyError(err error) bool {
	var u unknownConfigKeyError
	return errors.As(err, &u)
}

// nestedStructValue resolves a field value to an underlying struct value.
// For nil pointers:
// - when initPointers=true, it initializes the pointer (if settable)
// - otherwise, it returns a throwaway zero struct for read-only traversal
func nestedStructValue(fieldVal reflect.Value, initPointers bool) (reflect.Value, bool) {
	if fieldVal.Kind() == reflect.Pointer {
		if fieldVal.IsNil() {
			elemType, isStruct := structType(fieldVal.Type())
			if !isStruct {
				return reflect.Value{}, false
			}
			if initPointers && fieldVal.CanSet() {
				fieldVal.Set(reflect.New(elemType))
			} else {
				return reflect.New(elemType).Elem(), true
			}
		}
		fieldVal = fieldVal.Elem()
	}
	if fieldVal.Kind() != reflect.Struct || isSelfEncoded(fieldVal.Type()) {
		return reflect.Value{}, false
	}
	return fieldVal, true
}

func findFieldByTOMLKey(v reflect.Value, key string, initPointers bool) (reflect.Value, error) {
	parts := strings.SplitN(key, ".", 2)
	tagName := parts[0]

	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		fieldVal := v.Field(i)

		// Anonymous embedded struct with no tag is treated inline.
		if isInlineEmbeddedStructField(field) {
			nested, ok := nestedStructValue(fieldVal, initPointers)
			if !ok {
				continue
			}
			found, err := findFieldByTOMLKey(nested, key, initPointers)
			if err == nil {
				return found, nil
			}
			if !isUnknownConfigKeyError(err) {
				return reflect.Value{}, err
			}
			continue
		}

		tagKey := getTOMLKey(field)
		if tagKey == "" || tagKey != tagName {
			continue
		}

		// If there's a remaining dot path, recurse into nested struct
		if len(parts) == 2 {
			if fieldVal.Type() == reflect.TypeFor[BudgetAgentCosts]() {
				entry := fieldVal.MapIndex(reflect.ValueOf(parts[1]))
				if !entry.IsValid() {
					entry = reflect.New(reflect.TypeFor[int]()).Elem()
				}
				return entry, nil
			}
			if fieldVal.Type() == reflect.TypeFor[ACPAgentConfigs]() {
				return findACPMapFieldByTOMLKey(fieldVal, parts[1], initPointers)
			}
			nested, ok := nestedStructValue(fieldVal, initPointers)
			if ok {
				return findFieldByTOMLKey(nested, parts[1], initPointers)
			}
			return reflect.Value{}, fmt.Errorf("key %q: %q is not a nested struct", key, tagName)
		}

		return fieldVal, nil
	}

	return reflect.Value{}, unknownConfigKeyError{key: key}
}

func findACPMapFieldByTOMLKey(
	fieldVal reflect.Value,
	key string,
	initMap bool,
) (reflect.Value, error) {
	parts := strings.SplitN(key, ".", 2)
	if parts[0] == "" || len(parts) != 2 {
		return reflect.Value{}, unknownConfigKeyError{key: "acp." + key}
	}
	if fieldVal.IsNil() && initMap && fieldVal.CanSet() {
		fieldVal.Set(reflect.MakeMap(fieldVal.Type()))
	}
	entry := fieldVal.MapIndex(reflect.ValueOf(parts[0]))
	if !entry.IsValid() {
		entry = reflect.New(fieldVal.Type().Elem()).Elem()
	}
	return findFieldByTOMLKey(entry, parts[1], false)
}

func setFieldByTOMLKey(v reflect.Value, key, value string) error {
	parts := strings.SplitN(key, ".", 2)
	tagName := parts[0]
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		fieldVal := v.Field(i)

		if isInlineEmbeddedStructField(field) {
			nested, ok := nestedStructValue(fieldVal, true)
			if !ok {
				continue
			}
			err := setFieldByTOMLKey(nested, key, value)
			if err == nil {
				return nil
			}
			if !isUnknownConfigKeyError(err) {
				return err
			}
			continue
		}

		if getTOMLKey(field) != tagName {
			continue
		}
		if len(parts) == 1 {
			if !fieldVal.CanSet() {
				return fmt.Errorf("cannot set field for key %q", key)
			}
			switch tagName {
			case "trigger_paths", "skip_paths", "paths":
				fieldVal.Set(reflect.ValueOf(splitPathGlobs(value)))
				return nil
			}
			return setFieldValue(fieldVal, value)
		}
		if fieldVal.Type() == reflect.TypeFor[BudgetAgentCosts]() {
			if value == "" {
				fieldVal.SetMapIndex(reflect.ValueOf(parts[1]), reflect.Value{})
				return nil
			}
			entry := reflect.New(reflect.TypeFor[int]()).Elem()
			if err := setFieldValue(entry, value); err != nil {
				return err
			}
			if fieldVal.IsNil() {
				fieldVal.Set(reflect.MakeMap(fieldVal.Type()))
			}
			fieldVal.SetMapIndex(reflect.ValueOf(parts[1]), entry)
			return nil
		}
		if fieldVal.Type() == reflect.TypeFor[ACPAgentConfigs]() {
			return setACPMapFieldByTOMLKey(fieldVal, parts[1], value)
		}
		nested, ok := nestedStructValue(fieldVal, true)
		if !ok {
			return fmt.Errorf("key %q: %q is not a nested struct", key, tagName)
		}
		return setFieldByTOMLKey(nested, parts[1], value)
	}
	return unknownConfigKeyError{key: key}
}

func setACPMapFieldByTOMLKey(fieldVal reflect.Value, key, value string) error {
	parts := strings.SplitN(key, ".", 2)
	if parts[0] == "" || len(parts) != 2 {
		return unknownConfigKeyError{key: "acp." + key}
	}
	if fieldVal.IsNil() {
		fieldVal.Set(reflect.MakeMap(fieldVal.Type()))
	}
	mapKey := reflect.ValueOf(parts[0])
	entry := fieldVal.MapIndex(mapKey)
	entryCopy := reflect.New(fieldVal.Type().Elem()).Elem()
	if entry.IsValid() {
		entryCopy.Set(entry)
	}
	if err := setFieldByTOMLKey(entryCopy, parts[1], value); err != nil {
		return err
	}
	fieldVal.SetMapIndex(mapKey, entryCopy)
	return nil
}

// formatValue converts a reflect.Value to its string representation
func formatValue(v reflect.Value) string {
	if v.CanInterface() {
		if marshaler, ok := reflect.TypeAssert[tomlValueMarshaler](v); ok {
			encoded, err := marshaler.MarshalTOML()
			if err != nil {
				return ""
			}
			return string(encoded)
		}
	}
	switch v.Kind() {
	case reflect.String:
		return v.String()
	case reflect.Int, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10)
	case reflect.Bool:
		return strconv.FormatBool(v.Bool())
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.String {
			strs := make([]string, v.Len())
			for i := 0; i < v.Len(); i++ {
				strs[i] = v.Index(i).String()
			}
			return strings.Join(strs, ",")
		}
		if hooks, ok := reflect.TypeAssert[[]HookConfig](v); ok {
			masked := slices.Clone(hooks)
			for i, hook := range masked {
				if hook.URL != "" {
					masked[i].URL = MaskValue(hook.URL)
				}
			}
			v = reflect.ValueOf(masked)
		}
		if v.Type().Elem().Kind() == reflect.Struct {
			if v.Len() == 0 {
				return "[]"
			}
			encoded, err := encodeInlineSetting(v.Interface())
			if err != nil {
				return ""
			}
			return string(encoded)
		}
		return fmt.Sprintf("%v", v.Interface())
	case reflect.Map:
		return formatMap(v)
	case reflect.Pointer:
		if v.IsNil() {
			return ""
		}
		return formatValue(v.Elem())
	default:
		return fmt.Sprintf("%v", v.Interface())
	}
}

// mapEntry pairs a stringified key with its original reflect.Value for
// collision-safe sorting. The val field stores the map value captured
// during iteration so we don't need to re-lookup via MapIndex (which
// fails for NaN keys since NaN != NaN).
type mapEntry struct {
	str string
	raw string
	val reflect.Value
}

func encodeInlineSetting(value any) ([]byte, error) {
	var buf bytes.Buffer
	err := tomlv2.NewEncoder(&buf).SetTablesInline(true).Encode(map[string]any{"value": value})
	if err != nil {
		return nil, err
	}
	_, literal, _ := bytes.Cut(buf.Bytes(), []byte("="))
	return bytes.TrimSpace(literal), nil
}

// formatMap returns a deterministic string representation of a map by sorting keys.
// Config structs only contain string-keyed maps (TOML tables); %#v breaks any
// tie if formatMap is ever called on another key type.
func formatMap(v reflect.Value) string {
	entries := make([]mapEntry, 0, v.Len())
	iter := v.MapRange()
	for iter.Next() {
		k := iter.Key().Interface()
		entries = append(entries, mapEntry{
			str: fmt.Sprint(k),
			raw: fmt.Sprintf("%#v", k),
			val: iter.Value(),
		})
	}
	slices.SortFunc(entries, func(a, b mapEntry) int {
		if c := cmp.Compare(a.str, b.str); c != 0 {
			return c
		}
		return cmp.Compare(a.raw, b.raw)
	})
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		parts = append(parts, e.str+":"+formatMapValue(e.val))
	}
	return strings.Join(parts, ",")
}

// formatMapValue shows a struct as its key=value fields, since %v prints
// optional (pointer) fields as addresses.
func formatMapValue(v reflect.Value) string {
	if v.Kind() != reflect.Struct || isSelfEncoded(v.Type()) {
		return fmt.Sprintf("%v", v.Interface())
	}
	var parts []string
	for _, kv := range listAllFields(v, "") {
		parts = append(parts, kv.Key+"="+kv.Value)
	}
	return "{" + strings.Join(parts, " ") + "}"
}

// Only split after a complete glob: commas inside alternatives and
// character classes belong to the pattern.
func splitPathGlobs(value string) []string {
	parts := []string{}
	if value == "" {
		return parts
	}
	start := 0
	for i, r := range value {
		if r == ',' && doublestar.ValidatePattern(value[start:i]) {
			parts = append(parts, strings.TrimSpace(value[start:i]))
			start = i + 1
		}
	}
	return append(parts, strings.TrimSpace(value[start:]))
}

// setFieldValue sets a reflect.Value from a string, handling type conversion
func setFieldValue(field reflect.Value, value string) error {
	if isSelfEncoded(field.Type()) {
		return setSelfEncodedValue(field, value)
	}
	switch field.Kind() {
	case reflect.String:
		field.SetString(value)
	case reflect.Int, reflect.Int64:
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid integer value: %q", value)
		}
		field.SetInt(n)
	case reflect.Float64:
		n, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return fmt.Errorf("invalid float value: %q", value)
		}
		field.SetFloat(n)
	case reflect.Bool:
		b, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid boolean value: %q", value)
		}
		field.SetBool(b)
	case reflect.Slice:
		if field.Type().Elem().Kind() == reflect.String {
			if value == "" {
				field.Set(reflect.MakeSlice(field.Type(), 0, 0))
			} else {
				parts := strings.Split(value, ",")
				for i := range parts {
					parts[i] = strings.TrimSpace(parts[i])
				}
				field.Set(reflect.ValueOf(parts))
			}
		} else {
			return fmt.Errorf("unsupported slice type for key")
		}
	case reflect.Pointer:
		// Handle optional scalar values.
		switch field.Type().Elem().Kind() {
		case reflect.Bool, reflect.Int, reflect.Float64:
			elem := reflect.New(field.Type().Elem())
			if err := setFieldValue(elem.Elem(), value); err != nil {
				return err
			}
			field.Set(elem)
		default:
			return fmt.Errorf("unsupported pointer type for key")
		}
	default:
		return fmt.Errorf("unsupported field type: %s", field.Kind())
	}
	return nil
}

// setSelfEncodedValue decodes value as a TOML value when it is written as
// one: an inline table or a quoted string. Any other input is taken as a
// plain string, so a bare token needs no quoting.
func setSelfEncodedValue(field reflect.Value, value string) error {
	holder := reflect.New(reflect.StructOf([]reflect.StructField{{
		Name: "V", Type: field.Type(), Tag: `toml:"v"`,
	}}))
	document := "v = " + value
	if trimmed := strings.TrimSpace(value); !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, `"`) {
		document = "v = " + strconv.Quote(value)
	}
	if _, err := toml.Decode(document, holder.Interface()); err != nil {
		return fmt.Errorf("invalid value: %w", err)
	}
	field.Set(holder.Elem().Field(0))
	return nil
}

// listAllFields walks a struct's fields recursively, building dot-separated
// keys from TOML tags for all fields (including zero) for merged config display.
func listAllFields(v reflect.Value, prefix string) []KeyValue {
	var result []KeyValue
	t := v.Type()

	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		fieldVal := v.Field(i)
		tagKey := getTOMLKey(field)

		if tagKey == "" {
			if isInlineEmbeddedStructField(field) {
				if fieldVal.Kind() == reflect.Pointer {
					if fieldVal.IsNil() {
						continue
					}
					fieldVal = fieldVal.Elem()
				}
				if fieldVal.Kind() == reflect.Struct {
					result = append(result, listAllFields(fieldVal, prefix)...)
				}
			}
			continue
		}

		fullKey := tagKey
		if prefix != "" {
			fullKey = prefix + "." + tagKey
		}

		if isSelfEncoded(fieldVal.Type()) {
			result = append(result, KeyValue{Key: fullKey, Value: formatValue(fieldVal)})
			continue
		}
		if fieldVal.Type() == reflect.TypeFor[BudgetAgentCosts]() {
			keys := fieldVal.MapKeys()
			sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
			for _, key := range keys {
				result = append(result, KeyValue{Key: fullKey + "." + key.String(), Value: formatValue(fieldVal.MapIndex(key))})
			}
			continue
		}

		// Recurse into nested structs
		if fieldVal.Kind() == reflect.Pointer && !fieldVal.IsNil() && fieldVal.Elem().Kind() == reflect.Struct {
			result = append(result, listAllFields(fieldVal.Elem(), fullKey)...)
			continue
		}
		if fieldVal.Kind() == reflect.Struct {
			result = append(result, listAllFields(fieldVal, fullKey)...)
			continue
		}
		if fieldVal.Type() == reflect.TypeFor[ACPAgentConfigs]() {
			keys := fieldVal.MapKeys()
			sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
			for _, key := range keys {
				result = append(result, listAllFields(
					fieldVal.MapIndex(key), fullKey+"."+key.String(),
				)...)
			}
			continue
		}

		result = append(result, KeyValue{Key: fullKey, Value: formatValue(fieldVal)})
	}

	return result
}
