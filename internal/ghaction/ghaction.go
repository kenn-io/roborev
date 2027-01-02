// Package ghaction generates GitHub Actions workflow files
// for roborev CI reviews.
package ghaction

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
)

// Allowed values for validation (prevent injection).
// Pi remains local-only: its review mode does not yet disable builtin tools,
// so it must not receive generated-workflow credentials on untrusted PRs.
// Muse remains local-only: the workflow generator has no Muse install or auth step.
// omp remains local-only: it cannot review an untrusted checkout.
var (
	allowedAgents = []string{
		"codex", "claude-code", "gemini",
		"copilot", "opencode", "cursor",
		"kilo", "droid", "grok",
	}
	safeVersionRE = regexp.MustCompile(
		`^[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.]+)?$`)
)

// AllowedAgentNames lists valid workflow agents for help and error messages.
func AllowedAgentNames() string {
	return strings.Join(allowedAgents, ", ")
}

// WorkflowConfig holds the parameters for generating a GitHub
// Actions workflow.
type WorkflowConfig struct {
	// Agents is the list of AI agents to use (e.g.,
	// ["codex", "claude-code"]). Review types, reasoning,
	// and other review parameters come from .roborev.toml
	// at runtime.
	Agents []string

	// RoborevVersion is the roborev release version to
	// install. Empty means "latest".
	RoborevVersion string

	// IncludeDrafts allows reviews to run on draft pull requests.
	IncludeDrafts bool
}

// DefaultConfig returns a WorkflowConfig with sensible defaults.
func DefaultConfig() WorkflowConfig {
	return WorkflowConfig{
		Agents: []string{"codex"},
	}
}

// AgentInfo holds per-agent data for the workflow template.
type AgentInfo struct {
	Name       string // e.g., "codex"
	EnvVar     string // e.g., "OPENAI_API_KEY"
	SecretName string // e.g., "OPENAI_API_KEY"
	InstallCmd string // e.g., "npm install -g @openai/codex@latest"
}

// Validate checks all config fields against allowlists and safe
// patterns. Returns an error describing the first invalid field.
func (c *WorkflowConfig) Validate() error {
	if len(c.Agents) == 0 {
		return fmt.Errorf("at least one agent is required")
	}
	for _, ag := range c.Agents {
		if ag == "kiro" {
			return fmt.Errorf(
				"agent %q requires GitHub credentials and cannot run in generated CI reviews", ag)
		}
		if !contains(allowedAgents, ag) {
			return fmt.Errorf(
				"invalid agent %q (valid: %s)",
				ag, AllowedAgentNames())
		}
	}
	if c.RoborevVersion != "" &&
		!safeVersionRE.MatchString(c.RoborevVersion) {
		return fmt.Errorf(
			"invalid roborev version %q "+
				"(expected semver like 0.33.1)",
			c.RoborevVersion)
	}
	return nil
}

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}

// AgentEnvVar returns the environment variable name that the
// agent expects for API authentication.
func AgentEnvVar(agentName string) string {
	switch agentName {
	case "claude-code":
		return "ANTHROPIC_API_KEY"
	case "opencode":
		return "ANTHROPIC_API_KEY"
	case "gemini":
		return "GOOGLE_API_KEY"
	case "copilot":
		return "COPILOT_GITHUB_TOKEN"
	case "kiro":
		// kiro-cli requires separate login setup; it has no API-key
		// secret to include in the generated workflow.
		return "GITHUB_TOKEN"
	case "kilo":
		return "ANTHROPIC_API_KEY"
	case "grok":
		return "XAI_API_KEY"
	default:
		return "OPENAI_API_KEY"
	}
}

// AgentInstallCmd returns the shell command(s) to install the
// given agent CLI.
func AgentInstallCmd(agentName string) string {
	switch agentName {
	case "claude-code":
		return "npm install -g @anthropic-ai/claude-code@latest"
	case "gemini":
		return "npm install -g @google/gemini-cli@latest"
	case "copilot":
		return "npm install -g @github/copilot@latest"
	case "codex":
		return "npm install -g @openai/codex@latest"
	case "opencode":
		return "npm install -g opencode-ai@latest"
	case "cursor":
		return "echo 'Cursor agent is not available in CI" +
			" environments; choose a different agent'"
	case "kiro":
		return "echo 'Install kiro-cli: see https://kiro.dev/'"
	case "kilo":
		return "npm install -g @kilocode/cli@latest"
	case "droid":
		return "pip install droid-cli || echo 'Note: droid" +
			" agent may require additional setup; see" +
			" Factory documentation'"
	case "pi":
		return "npm install -g @mariozechner/pi-coding-agent@latest"
	case "grok":
		return "curl -fsSL https://x.ai/cli/install.sh | bash"
	default:
		return "echo 'Install your agent CLI manually'"
	}
}

// AgentSecrets returns the deduped list of agent secret
// requirements (by env var) for display in next-steps output.
func AgentSecrets(agents []string) []AgentInfo {
	return envEntries(buildAgentInfos(agents))
}

// buildAgentInfos deduplicates agents and builds AgentInfo
// entries. Agents sharing the same env var are deduped so only
// one secret entry appears in the workflow.
func buildAgentInfos(agents []string) []AgentInfo {
	seen := make(map[string]bool)
	var infos []AgentInfo

	for _, ag := range agents {
		if seen[ag] {
			continue
		}
		seen[ag] = true
		envVar := AgentEnvVar(ag)
		infos = append(infos, AgentInfo{
			Name:       ag,
			EnvVar:     envVar,
			SecretName: envVar,
			InstallCmd: AgentInstallCmd(ag),
		})
	}
	return infos
}

// envEntries deduplicates agent infos by env var so the env
// block doesn't repeat the same variable. GITHUB_TOKEN is
// skipped for Kiro, which requires separate login setup.
func envEntries(infos []AgentInfo) []AgentInfo {
	seen := make(map[string]bool)
	var entries []AgentInfo
	for _, info := range infos {
		if info.EnvVar == "GITHUB_TOKEN" {
			continue
		}
		if seen[info.EnvVar] {
			continue
		}
		seen[info.EnvVar] = true
		entries = append(entries, info)
	}
	return entries
}

// Generate produces a GitHub Actions workflow YAML string from
// the given config.
func Generate(cfg WorkflowConfig) (string, error) {
	if len(cfg.Agents) == 0 {
		cfg.Agents = []string{"codex"}
	}

	if err := cfg.Validate(); err != nil {
		return "", fmt.Errorf("invalid config: %w", err)
	}

	agentInfos := buildAgentInfos(cfg.Agents)
	agentNames := make([]string, 0, len(agentInfos))
	for _, info := range agentInfos {
		agentNames = append(agentNames, info.Name)
	}
	// First configured agent is a deterministic synthesis choice; avoids the
	// ambiguous local fallback chain (e.g. Grok's "agent" alias vs Cursor).
	synthesis := agentNames[0]

	data := templateData{
		Agents:         agentInfos,
		EnvEntries:     envEntries(agentInfos),
		RoborevVersion: cfg.RoborevVersion,
		AgentCSV:       strings.Join(agentNames, ","),
		SynthesisAgent: synthesis,
		IncludeDrafts:  cfg.IncludeDrafts,
	}

	tmpl, err := template.New("workflow").Parse(
		workflowTemplate)
	if err != nil {
		return "", fmt.Errorf("parse template: %w", err)
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("execute template: %w", err)
	}

	return buf.String(), nil
}

// WriteWorkflow generates the workflow and writes it to the
// given path. Creates parent directories as needed. Returns an
// error if the file already exists and force is false.
func WriteWorkflow(
	cfg WorkflowConfig,
	outputPath string,
	force bool,
) error {
	if !force {
		if _, err := os.Stat(outputPath); err == nil {
			return fmt.Errorf(
				"workflow file already exists: %s "+
					"(use --force to overwrite)",
				outputPath)
		}
	}

	content, err := Generate(cfg)
	if err != nil {
		return err
	}

	dir := filepath.Dir(outputPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf(
			"create directory %s: %w", dir, err)
	}

	if err := os.WriteFile(
		outputPath, []byte(content), 0o644); err != nil {
		return fmt.Errorf("write workflow: %w", err)
	}

	return nil
}

type templateData struct {
	IncludeDrafts  bool
	Agents         []AgentInfo
	EnvEntries     []AgentInfo
	RoborevVersion string
	// AgentCSV is the comma-separated agent list for `roborev ci review --agent`.
	AgentCSV string
	// SynthesisAgent is a deterministic synthesis agent (first configured agent).
	SynthesisAgent string
}

// Pinned SHA for actions/checkout v6.0.2 — matches the pattern
// used in the project's own .github/workflows/ci.yml for
// supply-chain hardening.
var workflowTemplate = `# roborev CI Review
# Generated by: roborev init gh-action
# Runs AI-powered code reviews on pull requests.
#
# Required setup:
{{- range .EnvEntries }}
{{- if eq .Name "copilot" }}
#   - Add "COPILOT_GITHUB_TOKEN" with only the Copilot Requests permission.
#     Do not grant it repository write permissions or reuse the publishing token.
{{- else if or (eq .Name "opencode") (eq .Name "kilo") }}
#   - Add a repository secret named "{{ .SecretName }}" (default for {{ .Name }}).
#     If you use a different model provider, replace with the appropriate key
#     (e.g., OPENAI_API_KEY, GOOGLE_API_KEY) and update the env block below.
{{- else }}
#   - Add a repository secret named "{{ .SecretName }}" with your {{ .Name }} API key
{{- end }}
{{- end }}
#
# Review behavior (types, reasoning, severity) is configured in
# .roborev.toml under the [ci] section.

name: roborev

on:
  pull_request:
    types: [opened, synchronize, reopened, ready_for_review]

concurrency:
  group: roborev-${{"{{"}} github.workflow {{"}}"}}-${{"{{"}} github.event.pull_request.number {{"}}"}}
  cancel-in-progress: true

permissions:
  contents: read
  pull-requests: write

jobs:
  review:
    {{- if not .IncludeDrafts }}
    if: ${{"{{"}} !github.event.pull_request.draft {{"}}"}}
    {{- end }}
    runs-on: ubuntu-latest
    steps:
      - name: Checkout
        uses: actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd  # v6.0.2
        with:
          fetch-depth: 0
          persist-credentials: false

      - name: Install roborev
        run: |
          set -euo pipefail
          {{- if .RoborevVersion }}
          ROBOREV_VERSION="{{ .RoborevVersion }}"
          {{- else }}
          LATEST_URL=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/kenn-io/roborev/releases/latest)
          case "$LATEST_URL" in
            */releases/tag/v?*) ;;
            *) echo "Error: could not resolve latest release tag from $LATEST_URL" >&2; exit 1 ;;
          esac
          ROBOREV_VERSION="${LATEST_URL##*/releases/tag/v}"
          {{- end }}
          ARCHIVE="roborev_${ROBOREV_VERSION}_linux_amd64.tar.gz"
          curl -sfLO "https://github.com/kenn-io/roborev/releases/download/v${ROBOREV_VERSION}/${ARCHIVE}"
          curl -sfLO "https://github.com/kenn-io/roborev/releases/download/v${ROBOREV_VERSION}/SHA256SUMS"
          awk -v f="${ARCHIVE}" '
            { sub(/\r$/, ""); name = $2; sub(/^\*/, "", name); sub(/^\.\//, "", name) }
            NF == 2 && name == f { print; n++ }
            END {
              if (n != 1) {
                printf "Error: expected 1 checksum entry for %s, found %d\n", f, n > "/dev/stderr"
                exit 1
              }
            }
          ' SHA256SUMS > verify.txt
          sha256sum --check verify.txt
          mkdir -p "$HOME/.local/bin"
          tar xzf "${ARCHIVE}" -C "$HOME/.local/bin" roborev
          echo "$HOME/.local/bin" >> "$GITHUB_PATH"
          rm -f "${ARCHIVE}" SHA256SUMS verify.txt
          "$HOME/.local/bin/roborev" version

      # TODO: Pin agent CLI versions for supply-chain safety.
      # Replace @latest with a specific version (e.g., @1.2.3).
      - name: Install agents
        run: |
          set -euo pipefail
          {{- range .Agents }}
          {{ .InstallCmd }}
          {{- end }}

      - name: Run review
        env:
          GH_TOKEN: ${{"{{"}} secrets.GITHUB_TOKEN {{"}}"}}
          {{- range .EnvEntries }}
          {{ .EnvVar }}: ${{"{{"}} secrets.{{ .SecretName }} {{"}}"}}
          {{- end }}
        run: |
          set -euo pipefail
          roborev ci review \
            --agent "{{ .AgentCSV }}" \
            --synthesis-agent "{{ .SynthesisAgent }}" \
            --comment \
            --gh-repo "${{"{{"}} github.repository {{"}}"}}" \
            --pr "${{"{{"}} github.event.pull_request.number {{"}}"}}"
`
