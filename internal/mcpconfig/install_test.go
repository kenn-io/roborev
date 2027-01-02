package mcpconfig

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agentmcp"
	"gopkg.in/yaml.v3"

	"go.kenn.io/roborev/internal/skills"
)

func TestInstallCodexRejectsUnresolvableDataDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce Unix directory permissions")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	config := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("ROBOREV_DATA_DIR", "reviews")
	dir := t.TempDir()
	t.Chdir(dir)
	// macOS can still resolve a deleted working directory. Deny search
	// permission instead, so resolving the relative data path must fail.
	t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
	require.NoError(t, os.Chmod(dir, 0))
	_, err := os.Getwd()
	require.Error(t, err, "working directory must be unresolvable")

	_, err = Install(Options{Agent: skills.AgentCodex, ConfigPath: config})
	require.ErrorContains(t, err, "resolve ROBOREV_DATA_DIR")
	assert.NoFileExists(t, config)
}

func TestCodexServerWithoutDataDir(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", "")
	assert.Nil(t, Server(Options{Agent: skills.AgentCodex}).Env)
}

func TestInstallMergesAndSwitchesTransports(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", "reviews")
	dirPath, err := filepath.Abs("reviews")
	require.NoError(t, err)
	for _, agent := range skills.Agents() {
		t.Run(string(agent), func(t *testing.T) {
			assert := assert.New(t)
			dir := t.TempDir()
			opts := Options{Agent: agent, ConfigDir: dir, Executable: "/opt/bin/roborev", Transport: "stdio", DryRun: true}
			plan, err := Install(opts)
			require.NoError(t, err)
			initial := `{"theme":"dark","mcpServers":{"other":{"command":"other"}}}`
			key := "mcpServers"
			switch agent {
			case skills.AgentCodex, skills.AgentGrok:
				initial = "theme = 'dark'\n[mcp_servers.other]\ncommand = 'other'\n"
				key = "mcp_servers"
			case skills.AgentHermes:
				initial = "theme: dark\nmcp_servers:\n  other:\n    command: other\n"
				key = "mcp_servers"
			case skills.AgentZcode:
				initial = `{"theme":"dark","mcp":{"servers":{"other":{"command":"other"}}}}`
				key = "mcp.servers"
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(plan.Path), 0o700))
			require.NoError(t, os.WriteFile(plan.Path, []byte(initial), 0o600))
			opts.DryRun = false
			for _, transport := range []string{"stdio", "http", "stdio"} {
				opts.Transport = transport
				opts.URL = ""
				if transport == "http" {
					opts.URL = "http://127.0.0.1:7373/mcp"
				}
				result, err := Install(opts)
				require.NoError(t, err)
				data, err := os.ReadFile(result.Path)
				require.NoError(t, err)
				var doc map[string]any
				switch agent {
				case skills.AgentCodex, skills.AgentGrok:
					err = toml.Unmarshal(data, &doc)
				case skills.AgentHermes:
					err = yaml.Unmarshal(data, &doc)
				default:
					err = json.Unmarshal(data, &doc)
				}
				require.NoError(t, err)
				assert.Equal("dark", doc["theme"])
				servers := serversAt(doc, key)
				assert.Equal("other", servers["other"].(map[string]any)["command"])
				entry := servers["roborev"].(map[string]any)
				if agent == skills.AgentCodex && transport == "stdio" {
					assert.Equal(map[string]any{"ROBOREV_DATA_DIR": dirPath}, entry["env"])
					assert.ElementsMatch([]string{"ROBOREV_AUTH_KEY", "ROBOREV_AUTH_KEY_FILE"}, entry["env_vars"])
				} else {
					assert.NotContains(entry, "env")
					assert.NotContains(entry, "env_vars")
				}
				if transport == "stdio" {
					assert.Equal(opts.Executable, entry["command"])
					assert.Equal([]any{"mcp", "serve"}, entry["args"])
					assert.NotContains(entry, "url")
					assert.NotContains(entry, "httpUrl")
				} else {
					urlKey := "url"
					if agent == skills.AgentGemini || agent == skills.AgentQwen {
						urlKey = "httpUrl"
					}
					assert.Equal(opts.URL, entry[urlKey])
					assert.NotContains(entry, "command")
				}
				repeat, err := Install(opts)
				require.NoError(t, err)
				assert.False(repeat.Changed)
			}
		})
	}
}

// serversAt resolves the server map at key, following dotted nesting such as
// ZCode's mcp.servers.
func serversAt(doc map[string]any, key string) map[string]any {
	servers, err := serversObject(doc, key)
	if err != nil {
		return nil
	}
	return servers
}

func TestInstallDryRunAndInvalidInputPreserveConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	initial := []byte(`{"mcpServers":{"other":{"command":"other"}}}`)
	require.NoError(t, os.WriteFile(path, initial, 0o600))
	opts := Options{Agent: skills.AgentDroid, ConfigPath: path, Transport: "stdio", DryRun: true}
	result, err := Install(opts)
	require.NoError(t, err)
	assert.True(t, result.Changed)
	actual, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, initial, actual)
	opts.DryRun = false
	opts.Transport = "http"
	_, err = Install(opts)
	require.ErrorContains(t, err, "requires")
	actual, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, initial, actual)
}

func TestInstallKeepsServerItDidNotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".claude.json")
	initial := []byte(`{"mcpServers":{"roborev":{"command":"wrapper"}}}`)
	require.NoError(t, os.WriteFile(path, initial, 0o600))
	_, err := Install(Options{Agent: skills.AgentClaude, ConfigPath: path})
	require.ErrorIs(t, err, agentmcp.ErrForeignServer)
	require.ErrorContains(t, err, path)
	require.ErrorContains(t, err, `save any custom settings in the "roborev" entry, remove it, and install again`)
	actual, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, initial, actual)
}

func TestInstallLeavesManagedMCPServerAlone(t *testing.T) {
	for _, agent := range skills.Agents() {
		t.Run(string(agent), func(t *testing.T) {
			initial := `{"mcpServers":{"roborev":{"command":"wrapper","_managedBy":"manager:private-id"}}}`
			switch agent {
			case skills.AgentCodex, skills.AgentGrok:
				initial = "[mcp_servers.roborev]\ncommand = 'wrapper'\n_managedBy = 'manager:private-id'\n"
			case skills.AgentHermes:
				initial = "mcp_servers:\n  roborev:\n    command: wrapper\n    _managedBy: 'manager:private-id'\n"
			case skills.AgentZcode:
				initial = `{"mcp":{"servers":{"roborev":{"command":"wrapper","_managedBy":"manager:private-id"}}}}`
			}
			dir := t.TempDir()
			opts := Options{Agent: agent, ConfigDir: dir}
			path, err := ConfigPath(opts)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
			for _, dryRun := range []bool{true, false} {
				opts.DryRun = dryRun
				_, err := Install(opts)
				require.ErrorIs(t, err, agentmcp.ErrForeignServer)
				require.ErrorContains(t, err, `managed by "manager"`)
				assert.NotContains(t, err.Error(), "private-id")
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, initial, string(got))
			}
		})
	}
}

func TestInstallWhitespaceOnlyConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	require.NoError(t, os.WriteFile(path, []byte(" \n\t"), 0o600))
	_, err := Install(Options{Agent: skills.AgentDroid, ConfigPath: path})
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	assert.Contains(t, doc["mcpServers"], "roborev")
}

func TestInstallPreservesConfigSymlinkAndMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "shared.json")
	path := filepath.Join(dir, "mcp.json")
	require.NoError(t, os.WriteFile(target, []byte(`{"theme":"dark"}`), 0o640))
	// File creation applies umask; this fixture exercises preservation of 0640.
	require.NoError(t, os.Chmod(target, 0o640))
	require.NoError(t, os.Symlink(target, path))
	_, err := Install(Options{Agent: skills.AgentDroid, ConfigPath: path})
	require.NoError(t, err)
	link, err := os.Readlink(path)
	require.NoError(t, err)
	assert.Equal(t, target, link)
	info, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	assert.Equal(t, "dark", doc["theme"])
	assert.Contains(t, doc["mcpServers"], "roborev")
}

func TestInstallWritesOmpMCPJSONWithTransportType(t *testing.T) {
	for _, transport := range []string{"stdio", "http"} {
		t.Run(transport, func(t *testing.T) {
			dir := t.TempDir()
			opts := Options{Agent: skills.AgentOmp, ConfigDir: dir, Executable: "/opt/bin/roborev", Transport: transport}
			if transport == "http" {
				opts.URL = "http://127.0.0.1:7373/mcp"
			}
			result, err := Install(opts)
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(dir, "mcp.json"), result.Path)

			data, err := os.ReadFile(filepath.Join(dir, "mcp.json"))
			require.NoError(t, err)
			var doc map[string]any
			require.NoError(t, json.Unmarshal(data, &doc))
			entry := serversAt(doc, "mcpServers")["roborev"].(map[string]any)
			assert.Equal(t, transport, entry["type"])
		})
	}
}

func TestConfigPathExplicitOverridesIgnoreInvalidOmpProfile(t *testing.T) {
	t.Setenv("OMP_PROFILE", "Work")
	dir := t.TempDir()

	path, err := ConfigPath(Options{Agent: skills.AgentOmp, ConfigDir: dir})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "mcp.json"), path)

	explicit := filepath.Join(dir, "custom.json")
	path, err = ConfigPath(Options{Agent: skills.AgentOmp, ConfigPath: explicit})
	require.NoError(t, err)
	assert.Equal(t, explicit, path)

	_, err = ConfigPath(Options{Agent: skills.AgentOmp})
	require.ErrorContains(t, err, "Work")
}

func TestConfigPathRejectsUnknownAgentWithExplicitOverrides(t *testing.T) {
	_, err := ConfigPath(Options{Agent: "bogus", ConfigPath: filepath.Join(t.TempDir(), "x.json")})
	require.ErrorContains(t, err, `unsupported agent "bogus"`)
	_, err = ConfigPath(Options{Agent: "bogus", ConfigDir: t.TempDir()})
	require.ErrorContains(t, err, `unsupported agent "bogus"`)
}

func TestConfigPathClaudeExplicitPathNeedsNoHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	explicit := filepath.Join(t.TempDir(), "claude.json")

	path, err := ConfigPath(Options{Agent: skills.AgentClaude, ConfigPath: explicit})

	require.NoError(t, err)
	assert.Equal(t, explicit, path)
}

func TestInstallHermesPreservesCommentsAndKeyOrder(t *testing.T) {
	assert := assert.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	original := `# top-level preferences
zeta: first # keep zeta before alpha
alpha: second
# configured servers
mcp_servers:
  # another service
  other:
    command: other # other command note
# trailing note
`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

	opts := Options{Agent: skills.AgentHermes, ConfigPath: path, Executable: "/opt/bin/roborev", Transport: "stdio"}
	for _, transport := range []string{"stdio", "http", "stdio"} {
		opts.Transport = transport
		opts.URL = ""
		if transport == "http" {
			opts.URL = "http://127.0.0.1:7373/mcp"
		}
		result, err := Install(opts)
		require.NoError(t, err)
		assert.True(result.Changed)

		got, err := os.ReadFile(path)
		require.NoError(t, err)
		text := string(got)
		for _, comment := range []string{
			"# top-level preferences",
			"# keep zeta before alpha",
			"# configured servers",
			"# another service",
			"# other command note",
			"# trailing note",
		} {
			assert.Contains(text, comment)
		}
		assert.Less(strings.Index(text, "zeta: first"), strings.Index(text, "alpha: second"))

		var doc map[string]any
		require.NoError(t, yaml.Unmarshal(got, &doc))
		servers := serversAt(doc, "mcp_servers")
		assert.Equal("other", servers["other"].(map[string]any)["command"])
		entry := servers["roborev"].(map[string]any)
		if transport == "stdio" {
			assert.Equal("/opt/bin/roborev", entry["command"])
			assert.Equal([]any{"mcp", "serve"}, entry["args"])
			assert.NotContains(entry, "url")
		} else {
			assert.Equal("http://127.0.0.1:7373/mcp", entry["url"])
			assert.NotContains(entry, "command")
		}

		repeat, err := Install(opts)
		require.NoError(t, err)
		assert.False(repeat.Changed)
	}
	assert.FileExists(filepath.Join(dir, ".config.yaml.agentmcp"))
}

func TestInstallKeepsForeignHermesServer(t *testing.T) {
	for _, tt := range []struct {
		name    string
		initial string
		record  bool
	}{
		{
			name:    "different wrapper command",
			initial: "# user note\nmcp_servers:\n  roborev:\n    command: wrapper\n",
		},
		{
			name:    "unrecorded older executable path",
			initial: "# user note\nmcp_servers:\n  roborev:\n    command: /old/bin/roborev\n    args:\n      - mcp\n      - serve\n",
		},
		{
			name:   "user-edited recorded entry",
			record: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			opts := Options{Agent: skills.AgentHermes, ConfigPath: path, Executable: "/opt/bin/roborev"}
			var expected []byte
			if tt.record {
				require.NoError(t, os.WriteFile(path, []byte("# user note\nmcp_servers:\n  other:\n    command: other\n"), 0o600))
				_, err := Install(opts)
				require.NoError(t, err)
				recorded, err := os.ReadFile(path)
				require.NoError(t, err)
				var doc map[string]any
				require.NoError(t, yaml.Unmarshal(recorded, &doc))
				serversAt(doc, "mcp_servers")["roborev"].(map[string]any)["timeout"] = 120
				expected, err = yaml.Marshal(doc)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, expected, 0o600))
			} else {
				expected = []byte(tt.initial)
				require.NoError(t, os.WriteFile(path, expected, 0o600))
			}
			_, err := Install(opts)
			require.ErrorIs(t, err, agentmcp.ErrForeignServer)
			require.ErrorContains(t, err, path)
			require.ErrorContains(t, err, `save any custom settings in the "roborev" entry, remove it, and install again`)
			actual, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, expected, actual)
		})
	}
}

func TestInstallHermesPreservesSymlinkAndComments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "shared.yaml")
	path := filepath.Join(dir, "config.yaml")
	original := "# shared hermes note\nmodel: test\n"
	require.NoError(t, os.WriteFile(target, []byte(original), 0o640))
	require.NoError(t, os.Chmod(target, 0o640))
	require.NoError(t, os.Symlink(target, path))

	_, err := Install(Options{Agent: skills.AgentHermes, ConfigPath: path, Executable: "/opt/bin/roborev"})
	require.NoError(t, err)
	link, err := os.Readlink(path)
	require.NoError(t, err)
	assert.Equal(t, target, link)
	info, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Contains(t, string(got), "# shared hermes note")
	assert.Contains(t, string(got), "/opt/bin/roborev")

	// A later update through the symlink recognizes the sidecar and keeps comments.
	_, err = Install(Options{Agent: skills.AgentHermes, ConfigPath: path, Transport: "http", URL: "http://127.0.0.1:7373/mcp"})
	require.NoError(t, err)
	got, err = os.ReadFile(target)
	require.NoError(t, err)
	assert.Contains(t, string(got), "# shared hermes note")
	assert.Contains(t, string(got), "http://127.0.0.1:7373/mcp")
}
