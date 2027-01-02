package agent

import (
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	acp "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent/agenttest"
	"go.kenn.io/roborev/internal/agent/launch"
	"go.kenn.io/roborev/internal/config"
)

func TestPiContainmentExtensionBlocksOutsidePaths(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}

	root := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	require.NoError(t, os.WriteFile(outsideFile, []byte("top-secret-token\n"), 0o600))

	inRepoFile := filepath.Join(root, "src", "main.go")
	require.NoError(t, os.MkdirAll(filepath.Dir(inRepoFile), 0o700))
	require.NoError(t, os.WriteFile(inRepoFile, []byte("package main\n"), 0o600))
	atScopedFile := filepath.Join(root, "@types", "index.d.ts")
	require.NoError(t, os.MkdirAll(filepath.Dir(atScopedFile), 0o700))
	require.NoError(t, os.WriteFile(atScopedFile, []byte("export {};\n"), 0o600))

	// Symlinks pointing outside the checkout.
	canSymlink := true
	outsideLink := filepath.Join(root, "evil-link.txt")
	if err := os.Symlink(outsideFile, outsideLink); err != nil {
		canSymlink = false
	}
	outsideDirLink := filepath.Join(root, "evil-dir")
	if canSymlink {
		require.NoError(t, os.Symlink(outsideDir, outsideDirLink))
	}
	danglingLink := filepath.Join(root, "dangling-link")
	if canSymlink {
		require.NoError(t, os.Symlink(filepath.Join(outsideDir, "does-not-exist"), danglingLink))
	}
	// Variant spelling symlink: Pi's readCandidates tries narrow no-break space
	// before AM/PM when given an ASCII space.
	variantLink := filepath.Join(root, "shot 10\u202FAM.png")
	if canSymlink {
		require.NoError(t, os.Symlink(outsideFile, variantLink))
	}

	extPath, cleanup, err := writePiContainmentExtension(root)
	require.NoError(t, err)
	defer cleanup()

	// Harness imports the generated ESM extension, registers its tool_call
	// handler, and runs every test case against it.
	harness := filepath.Join(t.TempDir(), "harness.mjs")
	harnessSrc := `import { pathToFileURL } from "node:url";
const [extPath, casesJSON] = process.argv.slice(2);
const mod = await import(pathToFileURL(extPath).href);
let handler = null;
mod.default({
	on(name, fn) {
		if (name === "tool_call") handler = fn;
	},
});
if (!handler) throw new Error("extension did not register tool_call");
const cases = JSON.parse(casesJSON);
const results = [];
for (const tc of cases) {
	const ev = { toolName: tc.tool, input: tc.input ? { ...tc.input } : {} };
	const res = await handler(ev, { cwd: tc.cwd });
	results.push({ name: tc.name, blocked: Boolean(res && res.block), path: typeof ev.input.path === "string" ? ev.input.path : "" });
}
process.stdout.write(JSON.stringify(results));
`
	require.NoError(t, os.WriteFile(harness, []byte(harnessSrc), 0o600))

	type testCase struct {
		Name        string         `json:"name"`
		Tool        string         `json:"tool"`
		Cwd         string         `json:"cwd"`
		Input       map[string]any `json:"input"`
		WantBlocked bool           `json:"-"`
	}
	cases := []testCase{
		{Name: "relative inside repo", Tool: "read", Cwd: root, Input: map[string]any{"path": "src/main.go"}, WantBlocked: false},
		{Name: "at-scoped path inside repo", Tool: "read", Cwd: root, Input: map[string]any{"path": "@types/index.d.ts"}, WantBlocked: false},
		{Name: "at-prefixed relative inside repo", Tool: "read", Cwd: root, Input: map[string]any{"path": "@src/main.go"}, WantBlocked: false},
		{Name: "absolute inside repo", Tool: "read", Cwd: root, Input: map[string]any{"path": inRepoFile}, WantBlocked: false},
		{Name: "grep default cwd inside repo", Tool: "grep", Cwd: root, Input: map[string]any{"pattern": "main"}, WantBlocked: false},
		{Name: "find inside subdir", Tool: "find", Cwd: filepath.Join(root, "src"), Input: map[string]any{"pattern": "*.go"}, WantBlocked: false},
		{Name: "ls inside repo", Tool: "ls", Cwd: root, Input: map[string]any{"path": "src"}, WantBlocked: false},
		{Name: "json_output not blocked", Tool: "json_output", Cwd: root, Input: map[string]any{"data": map[string]any{}}, WantBlocked: false},
		{Name: "read without path blocked", Tool: "read", Cwd: root, Input: map[string]any{}, WantBlocked: true},
		{Name: "parent traversal", Tool: "read", Cwd: root, Input: map[string]any{"path": "../secret.txt"}, WantBlocked: true},
		{Name: "at-prefixed parent traversal", Tool: "read", Cwd: root, Input: map[string]any{"path": "@../secret.txt"}, WantBlocked: true},
		{Name: "nested parent traversal", Tool: "grep", Cwd: filepath.Join(root, "src"), Input: map[string]any{"pattern": "x", "path": "../../outside"}, WantBlocked: true},
		{Name: "tilde home path", Tool: "grep", Cwd: root, Input: map[string]any{"pattern": "token", "path": "~/.config"}, WantBlocked: true},
		{Name: "at-prefixed tilde home path", Tool: "grep", Cwd: root, Input: map[string]any{"pattern": "token", "path": "@~/.config"}, WantBlocked: true},
		{Name: "absolute outside path", Tool: "read", Cwd: root, Input: map[string]any{"path": outsideFile}, WantBlocked: true},
		{Name: "at-prefixed absolute outside path", Tool: "read", Cwd: root, Input: map[string]any{"path": "@" + outsideFile}, WantBlocked: true},
		{Name: "double-at absolute outside path", Tool: "read", Cwd: root, Input: map[string]any{"path": "@@" + outsideFile}, WantBlocked: true},
		{Name: "file URL outside path", Tool: "read", Cwd: root, Input: map[string]any{"path": "file://" + filepath.ToSlash(outsideFile)}, WantBlocked: true},
		{Name: "at-prefixed file URL outside path", Tool: "read", Cwd: root, Input: map[string]any{"path": "@file://" + filepath.ToSlash(outsideFile)}, WantBlocked: true},
		{Name: "cwd outside root", Tool: "ls", Cwd: outsideDir, Input: map[string]any{}, WantBlocked: true},
		{Name: "non-string path blocked", Tool: "read", Cwd: root, Input: map[string]any{"path": 123}, WantBlocked: true},
	}
	if canSymlink {
		cases = append(cases,
			testCase{Name: "symlink file escaping repo", Tool: "read", Cwd: root, Input: map[string]any{"path": "evil-link.txt"}, WantBlocked: true},
			testCase{Name: "at-prefixed symlink file escaping repo", Tool: "read", Cwd: root, Input: map[string]any{"path": "@evil-link.txt"}, WantBlocked: true},
			testCase{Name: "symlink dir escaping repo", Tool: "ls", Cwd: root, Input: map[string]any{"path": "evil-dir"}, WantBlocked: true},
			testCase{Name: "file through escaping symlink dir", Tool: "read", Cwd: root, Input: map[string]any{"path": "evil-dir/secret.txt"}, WantBlocked: true},
			testCase{Name: "non-existent file through escaping symlink dir", Tool: "read", Cwd: root, Input: map[string]any{"path": "evil-dir/new.txt"}, WantBlocked: true},
			testCase{Name: "dangling symlink escaping repo", Tool: "read", Cwd: root, Input: map[string]any{"path": "dangling-link"}, WantBlocked: true},
			testCase{Name: "unicode variant escaping symlink", Tool: "read", Cwd: root, Input: map[string]any{"path": "shot 10 AM.png"}, WantBlocked: true},
		)
	}

	casesJSON, err := json.Marshal(cases)
	require.NoError(t, err)

	cmd := exec.CommandContext(t.Context(), nodeBin, harness, extPath, string(casesJSON))
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "node harness failed: %s", string(out))

	var got []struct {
		Name    string `json:"name"`
		Blocked bool   `json:"blocked"`
		Path    string `json:"path"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got, len(cases))
	for i, tc := range cases {
		assert.Equal(t, tc.WantBlocked, got[i].Blocked, "case %q", tc.Name)
	}
}

func TestPiReviewPassesContainmentExtensionOnlyInReadOnlyMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}

	argsFile := filepath.Join(t.TempDir(), "args.txt")
	extCopy := filepath.Join(t.TempDir(), "captured-ext.mjs")
	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	body := `#!/bin/sh
printf '%s\n' "$@" > ` + argsFile + `
prev=""
for a in "$@"; do
  if [ "$prev" = "--extension" ] && [ -f "$a" ]; then
    cp "$a" ` + extCopy + `
  fi
  prev="$a"
done
printf '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"No issues found."}]}}\n'
`
	require.NoError(t, os.WriteFile(script, []byte(body), 0o700))

	repo := t.TempDir()
	out, err := NewPiAgent(script).Review(t.Context(), repo, "HEAD", "review prompt", nil)
	require.NoError(t, err)
	assert.Equal(t, "No issues found.", out)

	rawArgs, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	args := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	extIdx := -1
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--extension" {
			extIdx = i + 1
			break
		}
	}
	require.NotEqual(t, -1, extIdx, "read-only pi review must pass --extension")
	assert.NoFileExists(t, args[extIdx], "temporary containment extension must be cleaned up after review")

	captured, err := os.ReadFile(extCopy)
	require.NoError(t, err)
	assert.Contains(t, string(captured), "roborevCheckoutContainment")

	// Agentic runs omit the read-only containment extension.
	_, err = NewPiAgent(script).WithAgentic(true).Review(t.Context(), repo, "HEAD", "fix prompt", nil)
	require.NoError(t, err)
	rawArgs, err = os.ReadFile(argsFile)
	require.NoError(t, err)
	assert.NotContains(t, string(rawArgs), "--extension")
}

func TestPiContainmentAllowsAbsolutePathsInUnicodeAndApostropheCheckouts(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}

	harness := filepath.Join(t.TempDir(), "harness.mjs")
	harnessSrc := `import { pathToFileURL } from "node:url";
const [extPath, cwd, targetPath] = process.argv.slice(2);
const mod = await import(pathToFileURL(extPath).href);
let handler = null;
mod.default({
	on(name, fn) {
		if (name === "tool_call") handler = fn;
	},
});
const res = await handler({ toolName: "read", input: { path: targetPath } }, { cwd });
process.stdout.write(JSON.stringify({ blocked: Boolean(res && res.block), reason: res?.reason ?? "" }));
`
	require.NoError(t, os.WriteFile(harness, []byte(harnessSrc), 0o600))

	for _, dirName := range []string{"café", "Anne's work"} {
		t.Run(dirName, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), dirName)
			require.NoError(t, os.MkdirAll(root, 0o700))
			readme := filepath.Join(root, "README.md")
			require.NoError(t, os.WriteFile(readme, []byte("# hello\n"), 0o600))

			extPath, cleanup, err := writePiContainmentExtension(root)
			require.NoError(t, err)
			defer cleanup()

			for _, target := range []string{"README.md", readme} {
				cmd := exec.CommandContext(t.Context(), nodeBin, harness, extPath, root, target)
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, "node harness failed: %s", string(out))
				var got struct {
					Blocked bool   `json:"blocked"`
					Reason  string `json:"reason"`
				}
				require.NoError(t, json.Unmarshal(out, &got))
				assert.False(t, got.Blocked, "path %q in checkout %q should be allowed (reason: %s)", target, dirName, got.Reason)
			}
		})
	}
}

func TestAllowlistAffectsPiDataDirAndSignInProbe(t *testing.T) {
	customDir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(customDir, "settings.json"),
		[]byte(`{"packages":["`+config.DefaultPiJSONSchemaExtension+`"]}`),
		0o600,
	))
	t.Setenv("PI_CODING_AGENT_DIR", customDir)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-secret")

	homeKey := "HOME"
	if runtime.GOOS == "windows" {
		homeKey = "USERPROFILE"
	}

	// With PI_CODING_AGENT_DIR allowlisted, piSettingsInstallPackage sees customDir.
	ctxAllowed := launch.WithEnvAllowlist(t.Context(), []string{"PATH", homeKey, "PI_CODING_AGENT_DIR"})
	assert.True(t, piSettingsInstallPackage(ctxAllowed, "", config.DefaultPiJSONSchemaExtension))

	// With PI_CODING_AGENT_DIR excluded from the allowlist (and home pointing to an empty dir),
	// piSettingsInstallPackage does not read the unallowlisted directory.
	emptyHome := t.TempDir()
	t.Setenv(homeKey, emptyHome)
	ctxFiltered := launch.WithEnvAllowlist(t.Context(), []string{"PATH", homeKey})
	assert.False(t, piSettingsInstallPackage(ctxFiltered, "", config.DefaultPiJSONSchemaExtension))

	// Claude sign-in probe uses the same allowlisted environment as reviews.
	_, envFiltered, ok := NewClaudeAgent("claude").signInProbe(ctxFiltered)
	require.True(t, ok)
	for _, entry := range envFiltered {
		assert.False(t, strings.HasPrefix(entry, "ANTHROPIC_API_KEY="), "unallowlisted key must not reach signInProbe")
	}

	// When the home variable is excluded by the allowlist, piDataDirForEnv must
	// not read an excluded custom home directory from the parent environment.
	excludedHome := t.TempDir()
	t.Setenv(homeKey, excludedHome)
	ctxNoHome := launch.WithEnvAllowlist(t.Context(), []string{"PATH"})
	assert.NotEqual(t, filepath.Join(excludedHome, ".pi", "agent"), piDataDirForEnv(ctxNoHome))

	// ompDataDirForEnv and ompSessionFileForEnv must ignore excluded
	// PI_CODING_AGENT_DIR and XDG_DATA_HOME values and locate sessions under the
	// effective home directory.
	excludedXDG := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(excludedXDG, "omp"), 0o700))
	t.Setenv("XDG_DATA_HOME", excludedXDG)
	ompHome := t.TempDir()
	t.Setenv(homeKey, ompHome)
	ctxOmpFiltered := launch.WithEnvAllowlist(t.Context(), []string{"PATH", homeKey})
	assert.Equal(t, filepath.Join(ompHome, ".omp", "agent"), ompDataDirForEnv(ctxOmpFiltered))
}

func TestACPCreateTerminalEnforcesAgentEnvAllowlist(t *testing.T) {
	agenttest.SkipIfWindows(t)
	t.Setenv("DAEMON_SECRET_VAR", "secret-val")
	t.Setenv("ALLOWED_VAR", "allowed-val")

	cmdPath := agenttest.WriteTempCommand(t, `#!/bin/sh
printf 'secret=[%s] allowed=[%s]\n' "${DAEMON_SECRET_VAR:-}" "${ALLOWED_VAR:-}"
`)
	client := newTerminalTestClient(t, t.TempDir())
	client.envAllowlist = []string{"PATH", "ALLOWED_VAR"}

	created, err := client.CreateTerminal(t.Context(), acp.CreateTerminalRequest{
		SessionId: acp.SessionId("session-1"),
		Command:   cmdPath,
	})
	require.NoError(t, err)
	_, err = client.WaitForTerminalExit(t.Context(), acp.WaitForTerminalExitRequest{
		SessionId:  acp.SessionId("session-1"),
		TerminalId: created.TerminalId,
	})
	require.NoError(t, err)
	out, err := client.TerminalOutput(t.Context(), acp.TerminalOutputRequest{
		SessionId:  acp.SessionId("session-1"),
		TerminalId: created.TerminalId,
	})
	require.NoError(t, err)
	assert.Contains(t, out.Output, "secret=[]")
	assert.Contains(t, out.Output, "allowed=[allowed-val]")
}
