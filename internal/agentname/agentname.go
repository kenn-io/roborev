// Package agentname owns canonical built-in agent names and aliases without
// depending on either config parsing or agent implementations.
package agentname

import (
	"fmt"
	"strings"
)

const ACPPrefix = "acp."

var canonicalByName = map[string]string{
	"codex":       "codex",
	"claude-code": "claude-code",
	"claude":      "claude-code",
	"gemini":      "gemini",
	"copilot":     "copilot",
	"opencode":    "opencode",
	"cursor":      "cursor",
	"agent":       "cursor",
	"kiro":        "kiro",
	"kilo":        "kilo",
	"droid":       "droid",
	"pi":          "pi",
	"omp":         "omp",
	"muse":        "muse",
	"grok":        "grok",
	"grok-build":  "grok",
	"acp":         "acp",
	"test":        "test",
}

// Canonical resolves a built-in alias and otherwise returns the trimmed name.
func Canonical(name string) string {
	name = strings.TrimSpace(name)
	if canonical, ok := canonicalByName[name]; ok {
		return canonical
	}
	return name
}

// BuiltIn reports whether name is a built-in agent or alias and returns its
// canonical name.
func BuiltIn(name string) (string, bool) {
	canonical, ok := canonicalByName[strings.TrimSpace(name)]
	return canonical, ok
}

// Format names the event stream an agent writes to its job log.
type Format string

const (
	// FormatLiteral is plain text; it is the zero value and the format of
	// every agent without a table entry.
	FormatLiteral  Format = ""
	FormatClaude   Format = "claude"
	FormatGemini   Format = "gemini"
	FormatCodex    Format = "codex"
	FormatOpenCode Format = "opencode"
	FormatPi       Format = "pi"
	FormatGrok     Format = "grok"
)

// UsageSchema names the provider event schema from which token usage is read
// out of an agent's stream.
type UsageSchema string

const (
	// UsageSchemaNone is the zero value: the stream carries no usage that
	// roborev reads.
	UsageSchemaNone   UsageSchema = ""
	UsageSchemaCodex  UsageSchema = "codex"
	UsageSchemaClaude UsageSchema = "claude"
	UsageSchemaPi     UsageSchema = "pi"
)

type streamProfile struct {
	format Format
	usage  UsageSchema
}

// streamProfiles is keyed by canonical agent name. The decode format and the
// usage schema are separate: cursor and kilo decode like claude and opencode
// but have no usage parser.
var streamProfiles = map[string]streamProfile{
	"claude-code": {FormatClaude, UsageSchemaClaude},
	"cursor":      {FormatClaude, UsageSchemaNone},
	"gemini":      {FormatGemini, UsageSchemaNone},
	"codex":       {FormatCodex, UsageSchemaCodex},
	"opencode":    {FormatOpenCode, UsageSchemaNone},
	"kilo":        {FormatOpenCode, UsageSchemaNone},
	"pi":          {FormatPi, UsageSchemaPi},
	"omp":         {FormatPi, UsageSchemaPi},
	"grok":        {FormatGrok, UsageSchemaNone},
}

func profileOf(name string) streamProfile {
	return streamProfiles[Canonical(strings.ToLower(strings.TrimSpace(name)))]
}

// FormatOf returns the stream format of an agent name or alias, ignoring case
// and surrounding space. Unknown and ACP names are FormatLiteral.
func FormatOf(name string) Format { return profileOf(name).format }

// UsageSchemaOf returns the usage schema of an agent name or alias, ignoring
// case and surrounding space.
func UsageSchemaOf(name string) UsageSchema { return profileOf(name).usage }

// ACPConfigName returns the [acp.<name>] table key represented by a canonical
// named ACP agent identity. Bare names are not agent identities.
func ACPConfigName(name string) (string, bool) {
	name = strings.TrimSpace(name)
	configName, ok := strings.CutPrefix(name, ACPPrefix)
	if !ok || configName == "" || strings.Contains(configName, ".") {
		return "", false
	}
	return configName, true
}

// NamedACP returns the canonical agent identity for an [acp.<name>] table key.
func NamedACP(configName string) string {
	return ACPPrefix + strings.TrimSpace(configName)
}

// ValidateReference validates an agent-valued configuration field. Custom ACP
// entries must always be referenced by their canonical acp.<name> identity.
func ValidateReference(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	if _, builtIn := BuiltIn(name); builtIn {
		return nil
	}
	if _, canonicalACP := ACPConfigName(name); canonicalACP {
		return nil
	}
	if strings.HasPrefix(name, ACPPrefix) {
		return fmt.Errorf("invalid ACP agent identity %q; expected acp.<name>", name)
	}
	return fmt.Errorf(
		"unknown agent %q; named ACP agents must use %q",
		name, NamedACP(name),
	)
}
