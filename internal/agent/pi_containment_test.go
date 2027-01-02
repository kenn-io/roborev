package agent

import (
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestPiContainmentDoesNotRewriteSymlinkIntoEscapingVariant(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}

	root := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	require.NoError(t, os.WriteFile(outsideFile, []byte("outside-secret\n"), 0o600))

	// Inside-checkout target with a non-breaking space, an escaping symlink at
	// the ASCII-space variant that Pi 1.0.4 tries after Unicode space
	// normalization, and a benign inside-checkout symlink pointing at the NBSP
	// file. Rewriting input.path to the resolved NBSP target would hand Pi a
	// path whose Unicode-space variant resolves outside the checkout.
	nbspFile := filepath.Join(root, "note\u00A0file.txt")
	require.NoError(t, os.WriteFile(nbspFile, []byte("in-repo-content\n"), 0o600))
	if err := os.Symlink(outsideFile, filepath.Join(root, "note file.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(nbspFile, filepath.Join(root, "safe-link.txt")))

	extPath, cleanup, err := writePiContainmentExtension(root)
	require.NoError(t, err)
	defer cleanup()

	// Simulate Pi 1.0.4's read path resolution on the post-hook input.path:
	// normalize Unicode spaces to ASCII space and read the normalized path if
	// it exists, falling back to the literal path.
	harness := filepath.Join(t.TempDir(), "harness.mjs")
	harnessSrc := `import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";

const [extPath, cwd, targetPath] = process.argv.slice(2);
const mod = await import(pathToFileURL(extPath).href);
let handler = null;
mod.default({
	on(name, fn) {
		if (name === "tool_call") handler = fn;
	},
});
const ev = { toolName: "read", input: { path: targetPath } };
const res = await handler(ev, { cwd });
if (res && res.block) {
	process.stdout.write(JSON.stringify({ blocked: true, path: ev.input.path }));
	process.exit(0);
}
const afterPath = ev.input.path;
const normalized = afterPath.replace(/[\u00A0\u2000-\u200A\u202F\u205F\u3000]/g, " ");
const chosen = existsSync(path.resolve(cwd, normalized))
	? path.resolve(cwd, normalized)
	: path.resolve(cwd, afterPath);
process.stdout.write(JSON.stringify({
	blocked: false,
	path: afterPath,
	content: readFileSync(chosen, "utf8"),
}));
`
	require.NoError(t, os.WriteFile(harness, []byte(harnessSrc), 0o600))

	// Requesting the safe symlink keeps input.path unrewritten and reads the
	// in-repo file instead of escaping via the ASCII-space variant.
	cmd := exec.CommandContext(t.Context(), nodeBin, harness, extPath, root, "safe-link.txt")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "node harness failed: %s", string(out))
	var safeRes struct {
		Blocked bool   `json:"blocked"`
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	require.NoError(t, json.Unmarshal(out, &safeRes))
	assert.False(t, safeRes.Blocked)
	assert.Equal(t, "safe-link.txt", safeRes.Path)
	assert.Equal(t, "in-repo-content\n", safeRes.Content)

	// Requesting the NBSP file directly is still blocked because Pi's
	// ASCII-space variant resolves to the escaping symlink.
	cmd = exec.CommandContext(t.Context(), nodeBin, harness, extPath, root, "note\u00A0file.txt")
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "node harness failed: %s", string(out))
	var directRes struct {
		Blocked bool `json:"blocked"`
	}
	require.NoError(t, json.Unmarshal(out, &directRes))
	assert.True(t, directRes.Blocked)
}

func TestPiContainmentOnMacBlocksSiblingThatDiffersOnlyInSpelling(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a filesystem that keeps both spellings as separate folders")
	}
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}

	parent := t.TempDir()
	root := filepath.Join(parent, "caf\u00e9")
	sibling := filepath.Join(parent, "cafe\u0301")
	require.NoError(t, os.Mkdir(root, 0o700))
	require.NoError(t, os.Mkdir(sibling, 0o700))
	secret := filepath.Join(sibling, "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("secret\n"), 0o600))

	harness := filepath.Join(t.TempDir(), "harness.mjs")
	require.NoError(t, os.WriteFile(harness, []byte(`import { pathToFileURL } from "node:url";
Object.defineProperty(process, "platform", { value: "darwin" });
const [extPath, cwd, targetPath] = process.argv.slice(2);
const mod = await import(pathToFileURL(extPath).href);
let handler = null;
mod.default({ on(name, fn) { if (name === "tool_call") handler = fn; } });
const res = await handler({ toolName: "read", input: { path: targetPath } }, { cwd });
process.stdout.write(res?.reason ?? "allowed");
`), 0o600))

	extPath, cleanup, err := writePiContainmentExtension(root)
	require.NoError(t, err)
	defer cleanup()

	out, err := exec.CommandContext(t.Context(), nodeBin, harness, extPath, root, secret).CombinedOutput()
	require.NoError(t, err, "node harness failed: %s", string(out))
	assert.Equal(t, "Access denied: path resolves outside the review checkout.", string(out))
}
