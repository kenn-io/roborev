// Package skills provides embedded skill files for AI agents (Claude Code, Codex,
// Factory Droid, Grok Build) and installation utilities.
package skills

import (
	"bufio"
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	kitagenthook "go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/pathenv"
)

//go:generate go run ./generate

//go:embed claude/*/SKILL.md
var claudeSkills embed.FS

//go:embed codex/*/SKILL.md codex/*/agents/openai.yaml
var codexSkills embed.FS

// Agent represents a supported AI agent
type Agent string

const (
	AgentClaude  Agent = "claude"
	AgentCodex   Agent = "codex"
	AgentDroid   Agent = "droid"
	AgentGrok    Agent = "grok"
	AgentCopilot Agent = "copilot"
	AgentCursor  Agent = "cursor"
	AgentGemini  Agent = "gemini"
	AgentHermes  Agent = "hermes"
	AgentOmp     Agent = "omp"
	AgentPi      Agent = "pi"
	AgentQwen    Agent = "qwen"
	AgentZcode   Agent = "zcode"
)

type agentSpec struct {
	agent         Agent
	configDirName string
	configDirEnv  string
	embedFS       fs.FS
	embedDir      string
}

type embeddedSkill struct {
	DirName     string
	Name        string
	Description string
	Content     []byte
	OpenAIYAML  []byte
}

var supportedAgents = []agentSpec{
	{agent: AgentClaude, configDirName: ".claude", configDirEnv: "CLAUDE_CONFIG_DIR", embedFS: claudeSkills, embedDir: "claude"},
	{agent: AgentCodex, configDirName: ".codex", configDirEnv: "CODEX_HOME", embedFS: codexSkills, embedDir: "codex"},
	{agent: AgentDroid, configDirName: ".factory", embedFS: codexSkills, embedDir: "codex"},
	{agent: AgentGrok, configDirName: ".grok", configDirEnv: "GROK_HOME", embedFS: codexSkills, embedDir: "codex"},
	{agent: AgentCopilot, configDirName: ".copilot", configDirEnv: "COPILOT_HOME", embedFS: codexSkills, embedDir: "codex"},
	{agent: AgentCursor, configDirName: ".cursor", embedFS: codexSkills, embedDir: "codex"},
	{agent: AgentGemini, configDirName: ".gemini", configDirEnv: "GEMINI_CLI_HOME", embedFS: codexSkills, embedDir: "codex"},
	{agent: AgentHermes, configDirName: ".hermes", configDirEnv: "HERMES_HOME", embedFS: codexSkills, embedDir: "codex"},
	{agent: AgentOmp, configDirName: filepath.Join(".omp", "agent"), embedFS: codexSkills, embedDir: "codex"},
	{agent: AgentPi, configDirName: filepath.Join(".pi", "agent"), embedFS: codexSkills, embedDir: "codex"},
	{agent: AgentQwen, configDirName: ".qwen", configDirEnv: "QWEN_HOME", embedFS: codexSkills, embedDir: "codex"},
	{agent: AgentZcode, configDirName: ".zcode", embedFS: codexSkills, embedDir: "codex"},
}

var userHomeDir = os.UserHomeDir

// InstallResult contains the result of a skill installation
type InstallResult struct {
	Agent     Agent
	ConfigDir string // Resolved agent config directory
	Installed []string
	Updated   []string
	Skipped   bool // True if the agent was not installed into
	// SkipReason explains a skip when the directory exists but is not evidence
	// of the agent; empty means the directory is missing.
	SkipReason string
	Kept       []string
}

type installConfig struct{ replace bool }

// Option changes how bundled skills are installed.
type Option func(*installConfig)

// Replace overwrites bundled skills even when someone edited them.
func Replace(c *installConfig) { c.replace = true }

// Install installs skills for all supported agents whose config directories exist.
// It keeps skills that someone edited unless Replace is supplied.
func Install(mcp *bool, opts ...Option) ([]InstallResult, error) {
	results := make([]InstallResult, 0, len(supportedAgents))
	var errs []error
	for _, spec := range supportedAgents {
		home, err := homeDirForAgent(spec)
		if err != nil {
			return nil, fmt.Errorf("get home dir: %w", err)
		}
		if detected, dir, reason := agentDetection(home, spec); !detected {
			results = append(results, InstallResult{
				Agent: spec.agent, ConfigDir: dir, Skipped: true, SkipReason: reason,
			})
			continue
		}
		result, err := installAgent(spec, mcp, opts...)
		if err == nil || len(result.Kept) > 0 {
			results = append(results, result)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s skills: %w", spec.agent, err))
		}
	}
	return results, errors.Join(errs...)
}

// IsInstalled checks if any roborev skills are installed for the given agent
func IsInstalled(agent Agent) bool {
	spec, ok := lookupAgent(agent)
	if !ok {
		return false
	}

	home, err := homeDirForAgent(spec)
	if err != nil {
		return false
	}

	checkFiles, err := installedSkillFilePaths(home, spec)
	if err != nil {
		return false
	}

	// Return true if any skill file exists
	for _, f := range checkFiles {
		if _, err := os.Stat(f); err == nil {
			return true
		}
	}
	return false
}

// legacySkills lists skill directories that have been removed and
// should be deleted from user machines during Update.
var legacySkills = []string{
	"roborev-address",
}

func lookupAgent(agent Agent) (agentSpec, bool) {
	for _, spec := range supportedAgents {
		if spec.agent == agent {
			return spec, true
		}
	}
	return agentSpec{}, false
}

// agentConfigDir returns the agent's configuration directory. omp and Pi can
// fail: an invalid OMP_PROFILE has no directory, and guessing ~/.omp/agent
// would install into a directory omp never reads.
func agentConfigDir(home string, spec agentSpec) (string, error) {
	if spec.agent == AgentOmp || spec.agent == AgentPi {
		// omp resolves its agent directory from PI_CONFIG_DIR, OMP_PROFILE,
		// PI_PROFILE and PI_CODING_AGENT_DIR, and Pi from the last of those;
		// kit owns that logic so hooks, skills and MCP agree.
		path, err := kitagenthook.ConfigPath(kitagenthook.Agent(spec.agent))
		if err != nil {
			return "", err
		}
		return filepath.Dir(filepath.Dir(path)), nil
	}
	if spec.configDirEnv != "" {
		if dir := os.Getenv(spec.configDirEnv); dir != "" {
			if spec.agent == AgentGemini {
				return filepath.Join(dir, ".gemini"), nil
			}
			return dir, nil
		}
	}
	return filepath.Join(home, spec.configDirName), nil
}

// ompDetection reports whether auto-detection should treat omp as in use.
// Explicitly selecting omp skips it. When omp is not detected, dir and reason
// describe the skip; an empty reason means dir does not exist.
//
// PI_CODING_AGENT_DIR is also Pi's directory variable, so a directory that
// only it selects is not evidence of omp. omp itself exports that variable
// together with OMP_PROFILE and PI_PROFILE inside a profile session, so a
// selected profile still counts. An omp directory that cannot be resolved,
// such as from an invalid profile name, is reported only when omp is on PATH
// or its config root exists; otherwise a stray profile variable would fail
// skills and MCP commands for people who do not use omp.
func ompDetection(home string, spec agentSpec) (detected bool, dir, reason string) {
	if _, err := pathenv.LookPath("omp"); err == nil {
		return true, "", ""
	}
	dir, err := agentConfigDir(home, spec)
	if err != nil {
		root := ompConfigRoot(home)
		if _, statErr := os.Stat(root); statErr == nil {
			return true, "", ""
		}
		return false, root, ""
	}
	if os.Getenv("PI_CODING_AGENT_DIR") == "" || ompProfileSelected() {
		return true, "", ""
	}
	if hookModuleExists(kitagenthook.AgentOmp) {
		return true, "", ""
	}
	// Pi installs the same skills here, so they point to omp only when Pi is
	// not in use. Otherwise omp hooks would be added to a Pi directory.
	installed, err := installedSkillFilePaths(home, spec)
	if err == nil && anyFileExists(installed) && !Detected(AgentPi) {
		return true, "", ""
	}
	return false, dir, "the directory is set only by PI_CODING_AGENT_DIR and omp is not on PATH"
}

// piDetection reports whether auto-detection should treat Pi as in use, with
// the same results as ompDetection. omp reads PI_CODING_AGENT_DIR too, and
// exports it with a profile variable inside a profile session, so the
// directory alone is not evidence of Pi.
func piDetection(home string, spec agentSpec) (detected bool, dir, reason string) {
	if os.Getenv("PI_CODING_AGENT_DIR") == "" {
		return true, "", ""
	}
	dir, err := agentConfigDir(home, spec)
	if err != nil {
		return false, "", err.Error()
	}
	if ompProfileSelected() {
		return false, dir, "OMP_PROFILE or PI_PROFILE selects an omp profile"
	}
	if _, err := pathenv.LookPath("pi"); err == nil || hookModuleExists(kitagenthook.AgentPi) {
		return true, "", ""
	}
	return false, dir, "the directory is set only by PI_CODING_AGENT_DIR and pi is not on PATH"
}

// hookModuleExists reports whether the agent's kit hook module is installed.
// omp and Pi use different file names, so it tells them apart in a shared
// directory.
func hookModuleExists(agent kitagenthook.Agent) bool {
	path, err := kitagenthook.ConfigPath(agent)
	return err == nil && fileExists(path)
}

// ompConfigRoot is omp's config root, ~/.omp unless PI_CONFIG_DIR renames it.
func ompConfigRoot(home string) string {
	name := os.Getenv("PI_CONFIG_DIR")
	if name == "" {
		name = ".omp"
	}
	return filepath.Join(home, name)
}

// ompProfileSelected reports whether OMP_PROFILE, or PI_PROFILE when
// OMP_PROFILE is unset, names a profile other than the default.
func ompProfileSelected() bool {
	raw, ok := os.LookupEnv("OMP_PROFILE")
	if !ok {
		raw = os.Getenv("PI_PROFILE")
	}
	name := strings.TrimSpace(raw)
	return name != "" && name != "default"
}

// agentDetection reports whether auto-detection should treat the agent as in
// use. Only omp and Pi can be undetected; dir and reason then describe why.
func agentDetection(home string, spec agentSpec) (detected bool, dir, reason string) {
	switch spec.agent {
	case AgentOmp:
		return ompDetection(home, spec)
	case AgentPi:
		return piDetection(home, spec)
	}
	return true, "", ""
}

// Detected reports whether auto-detection should treat the agent as in use.
// Skills, MCP and hook auto-detection share it.
func Detected(agent Agent) bool {
	spec, ok := lookupAgent(agent)
	if !ok {
		return false
	}
	home, err := homeDirForAgent(spec)
	if err != nil {
		return false
	}
	detected, _, _ := agentDetection(home, spec)
	return detected
}

func agentSkillsDir(home string, spec agentSpec) (string, error) {
	dir, err := agentConfigDir(home, spec)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "skills"), nil
}

func homeDirForAgent(spec agentSpec) (string, error) {
	if spec.agent == AgentDroid {
		if home := os.Getenv("HOME"); home != "" {
			return home, nil
		}
	}
	return userHomeDir()
}

func skillInstallPath(skillsDir, skillName string) string {
	return filepath.Join(skillsDir, skillName, "SKILL.md")
}

func embeddedSkillsForAgent(spec agentSpec) ([]embeddedSkill, error) {
	entries, err := fs.ReadDir(spec.embedFS, spec.embedDir)
	if err != nil {
		return nil, fmt.Errorf("read embedded skills: %w", err)
	}

	skills := make([]embeddedSkill, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		dirName := entry.Name()
		content, err := fs.ReadFile(spec.embedFS, path.Join(spec.embedDir, dirName, "SKILL.md"))
		if err != nil {
			return nil, fmt.Errorf("read %s/SKILL.md: %w", dirName, err)
		}

		content = renderAgentSkill(spec, dirName, content)
		name, desc := parseFrontmatter(content)
		if name == "" {
			name = dirName
		}
		openAIYAML, err := fs.ReadFile(spec.embedFS, path.Join(spec.embedDir, dirName, "agents", "openai.yaml"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("read %s/agents/openai.yaml: %w", dirName, err)
		}
		if spec.agent != AgentCodex {
			openAIYAML = nil
		}
		skills = append(skills, embeddedSkill{
			DirName:     dirName,
			Name:        name,
			Description: desc,
			Content:     content,
			OpenAIYAML:  openAIYAML,
		})
	}
	return skills, nil
}

// embeddedSkillDirNames returns just the directory names of embedded skills
// without reading file contents. Use this for path-only operations like
// IsInstalled and Update where content is not needed.
func embeddedSkillDirNames(spec agentSpec) ([]string, error) {
	entries, err := fs.ReadDir(spec.embedFS, spec.embedDir)
	if err != nil {
		return nil, fmt.Errorf("read embedded skills: %w", err)
	}

	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

func currentInstalledSkillFilePaths(home string, spec agentSpec) ([]string, error) {
	dirNames, err := embeddedSkillDirNames(spec)
	if err != nil {
		return nil, err
	}

	skillsDir, err := agentSkillsDir(home, spec)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(dirNames))
	for _, name := range dirNames {
		paths = append(paths, skillInstallPath(skillsDir, name))
	}
	return paths, nil
}

func legacyInstalledSkillFilePaths(skillsDir string) []string {
	out := make([]string, len(legacySkills))
	for i, n := range legacySkills {
		out[i] = skillInstallPath(skillsDir, n)
	}
	return out
}

func installedSkillFilePaths(home string, spec agentSpec) ([]string, error) {
	skillsDir, err := agentSkillsDir(home, spec)
	if err != nil {
		return nil, err
	}
	current, err := currentInstalledSkillFilePaths(home, spec)
	if err != nil {
		return nil, err
	}
	return append(current, legacyInstalledSkillFilePaths(skillsDir)...), nil
}

// Update updates skills for agents that already have them installed
// and removes legacy skills that are no longer shipped.
func Update(mcp *bool, opts ...Option) ([]InstallResult, error) {
	var results []InstallResult
	var errs []error
	for _, spec := range supportedAgents {
		home, err := homeDirForAgent(spec)
		if err != nil {
			return nil, fmt.Errorf("get home dir: %w", err)
		}
		if detected, _, _ := agentDetection(home, spec); !detected {
			continue
		}
		installed, err := installedSkillFilePaths(home, spec)
		if err != nil {
			errs = append(errs, fmt.Errorf("update %s skills: %w", spec.agent, err))
			continue
		}
		if !anyFileExists(installed) {
			continue
		}

		result, err := installAgent(spec, mcp, opts...)
		if err == nil || len(result.Kept) > 0 {
			results = append(results, result)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("update %s skills: %w", spec.agent, err))
		}
	}

	return results, errors.Join(errs...)
}

// InstallToPath installs one agent's skill variant directly into skillsDir.
// skillsDir is the final directory containing the individual skill directories.
func InstallToPath(agent Agent, skillsDir string, mcp *bool, opts ...Option) (InstallResult, error) {
	spec, ok := lookupAgent(agent)
	if !ok {
		return InstallResult{}, fmt.Errorf("unsupported agent %q (expected a supported hook agent)", agent)
	}
	return installSkills(spec, skillsDir, mcp, opts...)
}

// removeLegacySkills deletes skill directories that are no longer
// embedded in the binary.
func removeLegacySkills(skillsDir string) error {
	for _, name := range legacySkills {
		dir := filepath.Join(skillsDir, name)
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("remove legacy skill %s: %w", name, err)
		}
	}
	return nil
}

func installAgent(spec agentSpec, mcp *bool, opts ...Option) (InstallResult, error) {
	result := InstallResult{Agent: spec.agent}

	home, err := homeDirForAgent(spec)
	if err != nil {
		return result, fmt.Errorf("get home dir: %w", err)
	}

	configDir, err := agentConfigDir(home, spec)
	if err != nil {
		return result, err
	}
	result.ConfigDir = configDir
	if _, err := os.Stat(configDir); os.IsNotExist(err) {
		result.Skipped = true
		return result, nil
	}

	result, err = installSkills(spec, filepath.Join(configDir, "skills"), mcp, opts...)
	result.ConfigDir = configDir
	return result, err
}

// skillsForDir uses one rendering when agents with different instructions
// share a directory.
func skillsForDir(spec agentSpec, dir string) ([]embeddedSkill, error) {
	skills, err := embeddedSkillsForAgent(spec)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return skills, nil
	}
	first := make(map[string][]byte)
	policies := make(map[string][]byte)
	disable := make(map[string]bool)
	different := false
	add := func(set []embeddedSkill) {
		for _, skill := range set {
			name := skill.DirName
			if text, ok := first[name]; ok && !bytes.Equal(text, skill.Content) {
				different = true
			}
			first[name] = skill.Content
			if skill.OpenAIYAML != nil {
				policies[name] = skill.OpenAIYAML
			}
			disable[name] = disable[name] || modelInvocationDisabled(skill.Content)
		}
	}
	add(skills)
	for _, other := range supportedAgents {
		if other.agent == spec.agent {
			continue
		}
		config, err := ConfigDir(other.agent)
		if err != nil {
			continue
		}
		if peer, err := os.Stat(filepath.Join(config, "skills")); err != nil || !os.SameFile(info, peer) {
			continue
		}
		set, err := embeddedSkillsForAgent(other)
		if err != nil {
			return nil, err
		}
		add(set)
	}
	if !different {
		return skills, nil
	}
	codex, _ := lookupAgent(AgentCodex)
	shared, err := embeddedSkillsForAgent(codex)
	if err != nil {
		return nil, err
	}
	for i := range shared {
		skill := &shared[i]
		skill.OpenAIYAML = policies[skill.DirName]
		skill.Content = sharedSkill(skill.DirName, skill.Content, disable[skill.DirName])
	}
	return shared, nil
}

func installSkills(spec agentSpec, skillsDir string, mcp *bool, opts ...Option) (InstallResult, error) {
	result := InstallResult{Agent: spec.agent, ConfigDir: skillsDir}
	if err := os.MkdirAll(skillsDir, 0o755); err != nil {
		return result, fmt.Errorf("create skills dir: %w", err)
	}

	skills, err := skillsForDir(spec, skillsDir)
	if err != nil {
		return result, err
	}

	useMCP := installedMCPMode(skillsDir)
	if mcp != nil {
		useMCP = *mcp
	}
	var config installConfig
	for _, opt := range opts {
		opt(&config)
	}
	for _, skill := range skills {
		if !config.replace && customized(filepath.Join(skillsDir, skill.DirName), skill) {
			result.Kept = append(result.Kept, skill.DirName)
		}
	}
	for _, skill := range skills {
		if slices.Contains(result.Kept, skill.DirName) {
			continue
		}
		if useMCP {
			skill.Content = renderMCPSkill(skill.Content)
		}
		skillName := skill.DirName
		skillDir := filepath.Join(skillsDir, skillName)

		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			return result, fmt.Errorf("create %s dir: %w", skillName, err)
		}

		destPath := filepath.Join(skillDir, "SKILL.md")
		existed := fileExists(destPath)

		if err := os.WriteFile(destPath, skill.Content, 0o644); err != nil {
			return result, fmt.Errorf("write %s/SKILL.md: %w", skillName, err)
		}
		if skill.OpenAIYAML != nil {
			agentsDir := filepath.Join(skillDir, "agents")
			if err := os.MkdirAll(agentsDir, 0o755); err != nil {
				return result, fmt.Errorf("create %s/agents dir: %w", skillName, err)
			}
			if err := os.WriteFile(filepath.Join(agentsDir, "openai.yaml"), skill.OpenAIYAML, 0o644); err != nil {
				return result, fmt.Errorf("write %s/agents/openai.yaml: %w", skillName, err)
			}
		}

		if existed {
			result.Updated = append(result.Updated, skillName)
		} else {
			result.Installed = append(result.Installed, skillName)
		}
	}

	if err := removeLegacySkills(skillsDir); err != nil {
		return result, err
	}
	return result, nil
}

// customized reports whether someone edited a skill's files; an unreadable
// file counts as edited. Codex's policy file only says whether agents may run
// the skill on their own, so any policy but this release's counts as a choice.
func customized(skillDir string, skill embeddedSkill) bool {
	edited := func(path string, ours func(got []byte) bool) bool {
		got, err := os.ReadFile(path)
		if err != nil {
			return !errors.Is(err, fs.ErrNotExist)
		}
		return !ours(got)
	}
	return edited(filepath.Join(skillDir, "SKILL.md"), func(got []byte) bool { return shipped(got, skill) }) ||
		skill.OpenAIYAML != nil && edited(filepath.Join(skillDir, "agents", "openai.yaml"),
			func(got []byte) bool { return bytes.Equal(got, skill.OpenAIYAML) })
}

// SkillInfo describes an available skill.
type SkillInfo struct {
	DirName         string // e.g. "roborev-fix"
	Name            string // e.g. "roborev-fix"
	Description     string
	SupportedAgents []Agent
}

// SkillState describes whether a skill is installed and up to date for an agent.
type SkillState int

const (
	SkillMissing  SkillState = iota // Not installed
	SkillCurrent                    // Installed and matches embedded version
	SkillOutdated                   // Installed but content differs from embedded
)

// AgentStatus describes the installation state for a single agent.
type AgentStatus struct {
	MCP       bool // Whether the installed fix skill uses MCP.
	Agent     Agent
	Available bool                  // Whether the agent config dir exists
	Err       error                 // Why the config dir could not be resolved
	Skills    map[string]SkillState // keyed by dir name (e.g. "roborev-fix")
	Kept      []string              // skills that someone edited
}

// ListSkills returns metadata for all embedded skills, deduplicated by
// directory name. When the same skill exists across multiple agents, the
// first agent's metadata is used.
func ListSkills() ([]SkillInfo, error) {
	seen := make(map[string]int)
	var out []SkillInfo
	for _, spec := range supportedAgents {
		skills, err := embeddedSkillsForAgent(spec)
		if err != nil {
			return nil, err
		}
		for _, skill := range skills {
			if idx, ok := seen[skill.DirName]; ok {
				if !slices.Contains(out[idx].SupportedAgents, spec.agent) {
					out[idx].SupportedAgents = append(out[idx].SupportedAgents, spec.agent)
				}
				continue
			}
			seen[skill.DirName] = len(out)
			out = append(out, SkillInfo{
				DirName:         skill.DirName,
				Name:            skill.Name,
				Description:     skill.Description,
				SupportedAgents: []Agent{spec.agent},
			})
		}
	}
	return out, nil
}

// AgentsWithFixAndRefine lists display names of available agents with both skills installed.
func AgentsWithFixAndRefine(statuses []AgentStatus) []string {
	required := []string{"roborev-fix", "roborev-refine"}
	labels := map[Agent]string{
		AgentClaude: "Claude Code",
		AgentCodex:  "Codex",
		AgentDroid:  "Factory Droid",
		AgentGrok:   "Grok Build",
		AgentPi:     "Pi",
		AgentZcode:  "ZCode",
	}
	var installedFor []string
	for _, status := range statuses {
		if !status.Available {
			continue
		}
		complete := true
		for _, name := range required {
			if status.Skills[name] == SkillMissing {
				complete = false
				break
			}
		}
		if !complete {
			continue
		}
		label := labels[status.Agent]
		if label == "" {
			label = string(status.Agent)
		}
		if label != "" {
			installedFor = append(installedFor, label)
		}
	}
	return installedFor
}

// Status returns per-agent, per-skill installation state.
func Status() []AgentStatus {
	out := make([]AgentStatus, 0, len(supportedAgents))
	for _, spec := range supportedAgents {
		home, err := homeDirForAgent(spec)
		if err != nil {
			return nil
		}
		out = append(out, statusForAgent(spec, home, nil))
	}
	return out
}

// StatusForAgent returns one agent's embedded skill installation state.
func StatusForAgent(agent Agent) (AgentStatus, bool) {
	return StatusForAgentMode(agent, nil)
}

// StatusForAgentMode checks each skill against the selected transport; nil
// checks each skill against its own installed mode.
func StatusForAgentMode(agent Agent, mcp *bool) (AgentStatus, bool) {
	spec, ok := lookupAgent(agent)
	if !ok {
		return AgentStatus{}, false
	}
	home, err := homeDirForAgent(spec)
	if err != nil {
		return AgentStatus{}, false
	}
	return statusForAgent(spec, home, mcp), true
}

func statusForAgent(spec agentSpec, home string, selected *bool) AgentStatus {
	status := AgentStatus{
		Agent:  spec.agent,
		Skills: make(map[string]SkillState),
	}

	if detected, _, _ := agentDetection(home, spec); !detected {
		return status
	}
	configDir, err := agentConfigDir(home, spec)
	if err != nil {
		status.Err = err
		return status
	}
	if _, err := os.Stat(configDir); err != nil {
		return status
	}
	status.Available = true

	skillsDir := filepath.Join(configDir, "skills")
	embedded, err := skillsForDir(spec, skillsDir)
	if err != nil {
		status.Err = err
		return status
	}
	status.MCP = installedMCPMode(skillsDir)
	for _, skill := range embedded {
		installedPath := skillInstallPath(skillsDir, skill.DirName)

		if customized(filepath.Join(skillsDir, skill.DirName), skill) {
			status.Kept = append(status.Kept, skill.DirName)
		}
		installedContent, err := os.ReadFile(installedPath)
		if err != nil {
			status.Skills[skill.DirName] = SkillMissing
			continue
		}

		if selected != nil && *selected || selected == nil && bytes.Contains(installedContent, []byte(mcpModeMarker)) {
			skill.Content = renderMCPSkill(skill.Content)
		}
		if !bytes.Equal(installedContent, skill.Content) {
			status.Skills[skill.DirName] = SkillOutdated
			continue
		}

		if skill.OpenAIYAML != nil {
			installedPolicy, err := os.ReadFile(filepath.Join(skillsDir, skill.DirName, "agents", "openai.yaml"))
			if err != nil || !bytes.Equal(installedPolicy, skill.OpenAIYAML) {
				status.Skills[skill.DirName] = SkillOutdated
				continue
			}
		}
		status.Skills[skill.DirName] = SkillCurrent
	}

	return status
}

// parseFrontmatter extracts name and description from YAML frontmatter.
func parseFrontmatter(data []byte) (name, description string) {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 256*1024), 256*1024)
	if !scanner.Scan() || strings.TrimSpace(scanner.Text()) != "---" {
		return "", ""
	}
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "---" {
			break
		}
		if after, ok := strings.CutPrefix(line, "name:"); ok {
			name = strings.TrimSpace(after)
		} else if after, ok := strings.CutPrefix(line, "description:"); ok {
			description = strings.TrimSpace(after)
		}
	}
	return name, description
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func anyFileExists(paths []string) bool {
	return slices.ContainsFunc(paths, fileExists)
}

// Agents returns the agents supported by bundled skills and MCP installation.
func Agents() []Agent {
	out := make([]Agent, 0, len(supportedAgents))
	for _, spec := range supportedAgents {
		out = append(out, spec.agent)
	}
	return out
}

// ConfigDir returns the agent's user configuration directory.
func ConfigDir(agent Agent) (string, error) {
	spec, ok := lookupAgent(agent)
	if !ok {
		return "", fmt.Errorf("unsupported agent %q", agent)
	}
	home, err := homeDirForAgent(spec)
	if err != nil {
		return "", err
	}
	return agentConfigDir(home, spec)
}

func renderAgentSkill(spec agentSpec, dirName string, content []byte) []byte {
	if spec.embedDir != "codex" || spec.agent == AgentCodex {
		return content
	}
	if derivation, ok := lookupDerivationSpec(spec.agent); ok {
		return applySkillDerivation(derivation, dirName, content)
	}
	text := string(content)
	name, _ := parseFrontmatter(content)
	text = strings.ReplaceAll(text, ", plugin\n`$roborev:"+name+"`, or structured Codex skill selection", ", or explicit skill selection")
	invocation := "/roborev"
	if spec.agent == AgentOmp || spec.agent == AgentPi {
		// omp and Pi invoke skills as /skill:<name>.
		invocation = "/skill:roborev"
	}
	text = strings.ReplaceAll(text, "$roborev", invocation)
	text = strings.ReplaceAll(text, "`sandbox_permissions: \"require_escalated\"`", "the agent's supported sandbox escalation mechanism")
	return []byte(text)
}
