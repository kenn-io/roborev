// Package mcpconfig installs the roborev MCP entry in coding-agent configuration.
package mcpconfig

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/agentmcp"
	"gopkg.in/yaml.v3"

	"go.kenn.io/roborev/internal/agentconfig"
	"go.kenn.io/roborev/internal/skills"
)

type Options struct {
	ConfigDir  string
	Agent      skills.Agent
	ConfigPath string
	Executable string
	Server     string
	URL        string
	Transport  string
	DryRun     bool
}

type Result struct {
	Path    string
	Data    []byte
	Changed bool
}

// UsesKit reports whether agent delegates MCP installation and ownership
// tracking to Kit's agentmcp package.
func UsesKit(agent skills.Agent) bool {
	return agent == skills.AgentClaude || agent == skills.AgentCodex || agent == skills.AgentHermes
}

// Install merges one server entry. An explicit URL selects the existing daemon's
// HTTP endpoint; stdio runs the installed binary and uses its daemon discovery.
func Install(opts Options) (Result, error) {
	if err := errors.Join(Validate(opts), CheckDataDir(opts.Agent)); err != nil {
		return Result{}, err
	}
	name, err := ConfigPath(opts)
	if err != nil {
		return Result{}, err
	}
	if UsesKit(opts.Agent) {
		// Kit's Install records the entry it writes, so a later install can
		// update it. Writing planned bytes ourselves would leave it unrecorded.
		install := agentmcp.Install
		if opts.DryRun {
			install = agentmcp.PlanInstall
		}
		result, err := install(agentmcp.Agent(opts.Agent), agentmcp.InstallOptions{ConfigPath: name, Name: "roborev", Server: Server(opts)})
		if errors.Is(err, agentmcp.ErrForeignServer) {
			if result.Foreign != nil && result.Foreign.ManagedBy != "" {
				return Result{}, fmt.Errorf("%s: %w", name, managedServerError(result.Foreign.ManagedBy))
			}
			return Result{}, fmt.Errorf("%s: %w; save any custom settings in the \"roborev\" entry, remove it, and install again", name, err)
		}
		if err != nil {
			return Result{}, err
		}
		return Result{Path: result.ConfigPath, Data: result.Data, Changed: result.Changed}, nil
	}
	original, err := os.ReadFile(name)
	if err != nil && !os.IsNotExist(err) {
		return Result{}, err
	}
	data, err := Merge(original, opts)
	if err != nil {
		return Result{}, fmt.Errorf("%s: %w", name, err)
	}
	result := Result{Path: name, Data: data, Changed: !bytes.Equal(original, data)}
	if !opts.DryRun && result.Changed {
		if err := agentconfig.Write(name, data); err != nil {
			return Result{}, err
		}
	}
	return result, nil
}

// PlanOnBytes plans a Kit MCP registration against in-memory config bytes
// without writing to the caller's config path, honoring any existing .agentmcp
// ownership sidecar beside the real config path.
func PlanOnBytes(data []byte, opts Options) ([]byte, bool, error) {
	if err := errors.Join(Validate(opts), CheckDataDir(opts.Agent)); err != nil {
		return nil, false, err
	}
	if !UsesKit(opts.Agent) {
		return nil, false, fmt.Errorf("agent %q does not use Kit MCP installation", opts.Agent)
	}
	name, err := ConfigPath(opts)
	if err != nil {
		return nil, false, err
	}
	dir, err := os.MkdirTemp("", "roborev-mcp-plan-*")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(dir)
	base := filepath.Base(name)
	tmpConfig := filepath.Join(dir, base)
	if err := os.WriteFile(tmpConfig, data, 0o600); err != nil {
		return nil, false, err
	}
	sidecarName := "." + base + ".agentmcp"
	sidecarData, err := os.ReadFile(filepath.Join(filepath.Dir(name), sidecarName))
	if err != nil && !os.IsNotExist(err) {
		return nil, false, err
	}
	if err == nil {
		if err := os.WriteFile(filepath.Join(dir, sidecarName), sidecarData, 0o600); err != nil {
			return nil, false, err
		}
	}
	result, err := agentmcp.PlanInstall(agentmcp.Agent(opts.Agent), agentmcp.InstallOptions{
		ConfigPath: tmpConfig,
		Name:       "roborev",
		Server:     Server(opts),
	})
	if errors.Is(err, agentmcp.ErrForeignServer) {
		if result.Foreign != nil && result.Foreign.ManagedBy != "" {
			return nil, false, fmt.Errorf("%s: %w", name, managedServerError(result.Foreign.ManagedBy))
		}
		return nil, false, fmt.Errorf("%s: %w; save any custom settings in the \"roborev\" entry, remove it, and install again", name, err)
	}
	if err != nil {
		return nil, false, err
	}
	return result.Data, result.Changed, nil
}

// A manager may suffix its name with a private entry ID. Report only the name.
func managedServerError(marker string) error {
	manager, _, _ := strings.Cut(marker, ":")
	if strings.TrimSpace(manager) == "" {
		return agentmcp.ErrForeignServer
	}
	return fmt.Errorf("%w: roborev is managed by %q; update or remove it through that manager before installing", agentmcp.ErrForeignServer, strings.TrimSpace(manager))
}

// Server translates RoboRev's MCP options to Kit's server descriptor.
func Server(opts Options) agentmcp.Server {
	if opts.Transport == "http" {
		return agentmcp.Server{Transport: agentmcp.TransportHTTP, URL: opts.URL}
	}
	binary := opts.Executable
	if binary == "" {
		binary = "roborev"
	}
	args := []string{"mcp", "serve"}
	if opts.Server != "" {
		args = append([]string{"--server", opts.Server}, args...)
	}
	server := agentmcp.Server{Command: binary, Args: args}
	if opts.Agent == skills.AgentCodex {
		server.EnvVars = []string{"ROBOREV_AUTH_KEY", "ROBOREV_AUTH_KEY_FILE"}
		if dir := os.Getenv("ROBOREV_DATA_DIR"); dir != "" {
			abs, _ := filepath.Abs(dir)
			server.Env = map[string]string{"ROBOREV_DATA_DIR": abs}
		}
	}
	return server
}

// CheckDataDir rejects a ROBOREV_DATA_DIR that Codex setup cannot make
// absolute. Server would save it as empty, which selects the default folder.
func CheckDataDir(agent skills.Agent) error {
	dir := os.Getenv("ROBOREV_DATA_DIR")
	if agent != skills.AgentCodex || dir == "" {
		return nil
	}
	if _, err := filepath.Abs(dir); err != nil {
		return fmt.Errorf("resolve ROBOREV_DATA_DIR: %w", err)
	}
	return nil
}

// ConfigPath resolves the destination without reading or parsing configuration.
func ConfigPath(opts Options) (string, error) {
	if !slices.Contains(skills.Agents(), opts.Agent) {
		return "", fmt.Errorf("unsupported agent %q", opts.Agent)
	}
	if opts.ConfigPath != "" {
		return opts.ConfigPath, nil
	}
	dir := opts.ConfigDir
	if dir == "" {
		var err error
		if dir, err = skills.ConfigDir(opts.Agent); err != nil {
			return "", err
		}
	}
	switch opts.Agent {
	case skills.AgentClaude:
		if opts.ConfigDir != "" || os.Getenv("CLAUDE_CONFIG_DIR") != "" {
			return filepath.Join(dir, ".claude.json"), nil
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, ".claude.json"), nil
	case skills.AgentCodex, skills.AgentGrok:
		return filepath.Join(dir, "config.toml"), nil
	case skills.AgentDroid, skills.AgentCursor, skills.AgentOmp, skills.AgentPi:
		return filepath.Join(dir, "mcp.json"), nil
	case skills.AgentCopilot:
		return filepath.Join(dir, "mcp-config.json"), nil
	case skills.AgentGemini, skills.AgentQwen:
		return filepath.Join(dir, "settings.json"), nil
	case skills.AgentHermes:
		return filepath.Join(dir, "config.yaml"), nil
	default: // skills.AgentZcode, the only agent left
		return filepath.Join(dir, "cli", "config.json"), nil
	}
}

// Merge adds the MCP entry to configuration bytes without accessing the filesystem.
func Merge(data []byte, opts Options) ([]byte, error) {
	if opts.Transport == "" {
		opts.Transport = "stdio"
	}
	if err := Validate(opts); err != nil {
		return nil, err
	}
	key, format := "mcpServers", "json"
	switch opts.Agent {
	case skills.AgentCodex, skills.AgentGrok:
		key, format = "mcp_servers", "toml"
	case skills.AgentHermes:
		key, format = "mcp_servers", "yaml"
	case skills.AgentZcode:
		// ZCode nests server entries under mcp.servers in its shared
		// configuration file; a dotted key addresses the nested object.
		key, format = "mcp.servers", "json"
	}
	var err error
	doc := map[string]any{}
	if len(bytes.TrimSpace(data)) > 0 {
		switch format {
		case "toml":
			err = toml.Unmarshal(data, &doc)
		case "yaml":
			err = yaml.Unmarshal(data, &doc)
		default:
			err = json.Unmarshal(data, &doc)
		}
		if err != nil {
			return nil, fmt.Errorf("parse MCP config: %w", err)
		}
	}
	if doc == nil {
		return nil, fmt.Errorf("MCP config must contain a configuration object")
	}
	servers, err := serversObject(doc, key)
	if err != nil {
		return nil, err
	}
	// Shared hook/MCP files and profiles outside Kit's install path merge
	// in memory. Honor the same explicit ownership marker there.
	existing, _ := servers["roborev"].(map[string]any)
	if marker, _ := existing["_managedBy"].(string); strings.TrimSpace(marker) != "" {
		return nil, managedServerError(marker)
	}
	entry := map[string]any{}
	if opts.Transport == "stdio" {
		server := Server(opts)
		entry["command"], entry["args"] = server.Command, server.Args
	} else {
		urlKey := "url"
		if opts.Agent == skills.AgentGemini || opts.Agent == skills.AgentQwen {
			urlKey = "httpUrl"
		}
		entry[urlKey] = opts.URL
	}
	switch opts.Agent {
	case skills.AgentClaude, skills.AgentDroid, skills.AgentZcode, skills.AgentOmp, skills.AgentPi:
		entry["type"] = opts.Transport
	case skills.AgentCopilot:
		entry["type"] = opts.Transport
		if opts.Transport == "stdio" {
			entry["type"] = "local"
		}
		entry["tools"] = []string{"*"}
	}
	servers["roborev"] = entry
	var buf bytes.Buffer
	switch format {
	case "toml":
		err = toml.NewEncoder(&buf).Encode(doc)
	case "yaml":
		err = yaml.NewEncoder(&buf).Encode(doc)
	default:
		err = json.MarshalWrite(&buf, doc, jsontext.WithIndent("  "), json.Deterministic(true))
		buf.WriteByte('\n')
	}
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// serversObject resolves the server map at key, creating missing parent
// objects. A dotted key addresses a nested object such as ZCode's mcp.servers.
func serversObject(doc map[string]any, key string) (map[string]any, error) {
	parts := strings.Split(key, ".")
	parent := doc
	for _, part := range parts[:len(parts)-1] {
		raw, ok := parent[part]
		if !ok || raw == nil {
			child := map[string]any{}
			parent[part] = child
			parent = child
			continue
		}
		object, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s must be an object", strings.Join(parts, "."))
		}
		parent = object
	}
	leaf := parts[len(parts)-1]
	raw, ok := parent[leaf]
	if !ok || raw == nil {
		servers := map[string]any{}
		parent[leaf] = servers
		return servers, nil
	}
	servers, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an object", key)
	}
	return servers, nil
}

// DaemonAddress resolves the API base URL belonging to an existing MCP endpoint.
func DaemonAddress(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Path != "/mcp" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("HTTP transport requires an absolute daemon URL ending in /mcp")
	}
	u.Path = ""
	return u.String(), nil
}

// Validate checks transport arguments before configuration discovery.
func Validate(opts Options) error {
	if opts.Transport == "" {
		opts.Transport = "stdio"
	}
	if opts.Transport != "stdio" && opts.Transport != "http" {
		return fmt.Errorf("transport must be stdio or http")
	}
	if opts.Transport == "http" {
		if _, err := DaemonAddress(opts.URL); err != nil {
			return err
		}
	}
	if opts.Transport == "stdio" && opts.URL != "" {
		return fmt.Errorf("--url requires --transport http")
	}
	return nil
}
