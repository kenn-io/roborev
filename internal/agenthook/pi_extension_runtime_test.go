package agenthook

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPiExtensionRuntimeEvents(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}
	dir := t.TempDir()
	fakePath := filepath.Join(dir, "fake-roborev.mjs")
	extPath := filepath.Join(dir, "agenthook.mjs")
	logPath := filepath.Join(dir, "calls.log")
	harnessPath := filepath.Join(dir, "harness.mjs")

	require.NoError(t, os.WriteFile(fakePath, []byte(piFakeResponder), 0o600))
	data, err := renderPiExtension(PiExtensionConfig{
		Argv: []string{node, fakePath, logPath},
		Timeouts: map[string]int{
			"UserPromptSubmit":   5,
			"PreToolUse":         5,
			"PostToolUse":        5,
			"PostToolUseFailure": 5,
			"Stop":               5,
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(extPath, data, 0o600))
	require.NoError(t, os.WriteFile(harnessPath, []byte(piExtensionHarness), 0o600))

	cmd := exec.CommandContext(t.Context(), node, harnessPath, extPath, logPath)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
}

const piFakeResponder = `
import { appendFileSync } from "node:fs";
const logPath = process.argv[2];
const chunks = [];
for await (const chunk of process.stdin) chunks.push(chunk);
const payload = JSON.parse(Buffer.concat(chunks).toString("utf8"));
appendFileSync(logPath, JSON.stringify(payload) + "\n");
let out = {};
switch (payload.hook_event_name) {
	case "UserPromptSubmit":
		out = { hookSpecificOutput: { hookEventName: "UserPromptSubmit", additionalContext: "PROMPT_CTX" } };
		break;
	case "PostToolUse":
		out = { hookSpecificOutput: { hookEventName: "PostToolUse", additionalContext: "TOOL_CTX" } };
		break;
	case "PostToolUseFailure":
		out = { hookSpecificOutput: { hookEventName: "PostToolUseFailure", additionalContext: "FAIL_CTX" } };
		break;
	case "Stop":
		if (!payload.stop_hook_active) out = { decision: "block", reason: "STOP_MSG" };
		break;
}
process.stdout.write(JSON.stringify(out));
`

const piExtensionHarness = `
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
const [extPath, logPath] = process.argv.slice(2);
const mod = await import(pathToFileURL(extPath).href);
const handlers = new Map();
const sent = [];
const notified = [];
const pi = {
	on(name, handler) {
		if (!handlers.has(name)) handlers.set(name, []);
		handlers.get(name).push(handler);
	},
	sendMessage(message, options) { sent.push({ message, options }); },
};
mod.default(pi);
const ctx = {
	mode: "tui",
	cwd: process.cwd(),
	sessionManager: { getSessionId: () => "pi-session", getSessionFile: () => "C:/x.jsonl" },
	ui: { notify: (message, level) => notified.push({ message, level }) },
};
const fire = async (name, event, context = ctx) => {
	let result;
	for (const handler of handlers.get(name) ?? []) {
		const value = await handler(event, context);
		if (value !== undefined) result = value;
	}
	return result;
};
const calls = () => readFileSync(logPath, "utf8").trim().split(/\r?\n/).filter(Boolean).map(JSON.parse);

await fire("session_start", { type: "session_start", reason: "startup" });
let result = await fire("before_agent_start", { messageType: "user", prompt: "hello" });
assert.deepEqual(result, { message: { customType: "roborev-agent-hook", content: "PROMPT_CTX", display: false } });
assert.equal(await fire("before_agent_start", { messageType: "custom", message: {} }), undefined);
result = await fire("before_agent_start", { messageType: "user", prompt: "ignored" }, { ...ctx, mode: "rpc" });
assert.equal(result, undefined);
assert.equal(calls().length, 1);
result = await fire("before_agent_start", { prompt: "legacy" });
assert.deepEqual(result, { message: { customType: "roborev-agent-hook", content: "PROMPT_CTX", display: false } });
assert.equal(calls().length, 2);

await fire("tool_call", { toolName: "bash", toolCallId: "call-1", input: { command: "git commit -m x" } });
await fire("tool_result", { toolName: "bash", toolCallId: "call-1", input: { command: "echo hi" }, content: [{ type: "text", text: "hi" }], details: { exitCode: 0 }, isError: false });
await fire("tool_result", { toolName: "bash", toolCallId: "call-2", input: { command: "false" }, content: [{ type: "text", text: "boom" }], details: { exitCode: 1 }, isError: true });
await fire("tool_result", { toolName: "read", toolCallId: "call-3", input: {}, content: [], isError: false });
assert.equal(sent.length, 2);
assert.deepEqual(sent[0], {
	message: { customType: "roborev-agent-hook", content: "TOOL_CTX", display: false },
	options: { deliverAs: "steer" },
});
assert.deepEqual(sent[1], {
	message: { customType: "roborev-agent-hook", content: "FAIL_CTX", display: false },
	options: { deliverAs: "steer" },
});

assert.equal(await fire("agent_before_settle", { outcome: "aborted", entries: [], continue: false, context: {} }), undefined);
result = await fire("agent_before_settle", {
	outcome: "completed",
	entries: [],
	continue: false,
	context: { contextMessages: [{ role: "assistant", content: [{ type: "text", text: "done" }] }] },
});
assert.equal(result.continue, true);
assert.equal(result.entries.length, 1);
assert.deepEqual(result.entries[0], {
	type: "custom_message",
	customType: "roborev-agent-hook",
	content: "STOP_MSG",
	display: false,
});
// A legacy continuation event without messageType or prompt must not clear stopHookActive.
assert.equal(await fire("before_agent_start", {}), undefined);
assert.equal(await fire("agent_before_settle", { outcome: "completed", entries: [], continue: false, context: {} }), undefined);
await fire("input", { type: "input", source: "interactive", text: "again" });
result = await fire("agent_before_settle", { outcome: "completed", entries: [], continue: false, context: {} });
assert.equal(result.continue, true);

const logged = calls();
assert.deepEqual(logged.map((c) => c.hook_event_name), [
	"UserPromptSubmit", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure", "Stop", "Stop", "Stop",
]);
assert.equal(logged[0].prompt, "hello");
assert.equal(logged[1].prompt, "legacy");
assert.equal(logged[2].tool_name, "bash");
assert.equal(logged[2].tool_input.command, "git commit -m x");
assert.equal(logged[3].tool_name, "bash");
assert.equal(logged[3].tool_response.details.exitCode, 0);
assert.equal(logged[4].tool_name, "bash");
assert.equal(logged[4].error, "boom");
assert.equal(logged[5].stop_hook_active, false);
assert.equal(logged[5].last_assistant_message, "done");
assert.equal(logged[6].stop_hook_active, true);
assert.equal(logged[7].stop_hook_active, false);
// A deliberately aborted hook call fails open without a red error notification.
const beforeAbortCalls = calls().length;
assert.equal(await fire("tool_result", { toolName: "bash", toolCallId: "cancel", input: {}, content: [], isError: false }, { ...ctx, signal: AbortSignal.abort() }), undefined);
assert.equal(calls().length, beforeAbortCalls);
assert.deepEqual(notified, []);
console.log("PI_EXTENSION_RUNTIME_OK");
`

func TestPiExtensionRuntimeDiagnostics(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}
	dir := t.TempDir()
	fakePath := filepath.Join(dir, "fake-roborev.mjs")
	extPath := filepath.Join(dir, "agenthook.mjs")
	harnessPath := filepath.Join(dir, "harness.mjs")
	require.NoError(t, os.WriteFile(fakePath, []byte(piDiagnosticsResponder), 0o600))
	data, err := renderPiExtension(PiExtensionConfig{Argv: []string{node, fakePath}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(extPath, data, 0o600))
	require.NoError(t, os.WriteFile(harnessPath, []byte(piDiagnosticsHarness), 0o600))

	cmd := exec.CommandContext(t.Context(), node, harnessPath, extPath)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
}

const piDiagnosticsResponder = `
const chunks = [];
for await (const chunk of process.stdin) chunks.push(chunk);
const payload = JSON.parse(Buffer.concat(chunks).toString("utf8"));
if (payload.hook_event_name === "UserPromptSubmit") {
	process.stderr.write('roborev Pi: repo "demo": 0 open failed review job(s), 0 unacknowledged, threshold 1\n');
	process.stdout.write("{}");
} else if (payload.hook_event_name === "PostToolUseFailure") {
	process.stderr.write('roborev Pi hook error: Post "http://127.0.0.1:7373/api/agent-hook/event": daemon not running (no responsive daemon found)\n');
	process.stdout.write("{}");
} else if (payload.hook_event_name === "PostToolUse") {
	process.stdout.write(JSON.stringify({ additionalContext: "OK" }));
} else {
	process.stdout.write("{}");
}
`

const piDiagnosticsHarness = `
import assert from "node:assert/strict";
import { pathToFileURL } from "node:url";
const [extPath] = process.argv.slice(2);
const mod = await import(pathToFileURL(extPath).href);
const handlers = new Map();
const notified = [];
const statuses = [];
const pi = {
	on(name, handler) {
		if (!handlers.has(name)) handlers.set(name, []);
		handlers.get(name).push(handler);
	},
	sendMessage() {},
};
mod.default(pi);
const ui = {
	notify: (message, level) => notified.push({ message, level }),
	setStatus: (key, text) => statuses.push({ key, text }),
};
const ctx = {
	mode: "tui",
	cwd: process.cwd(),
	sessionManager: { getSessionId: () => "pi-session", getSessionFile: () => "C:/x.jsonl" },
	ui,
};
const fire = async (name, event) => {
	let result;
	for (const handler of handlers.get(name) ?? []) {
		const value = await handler(event, ctx);
		if (value !== undefined) result = value;
	}
	return result;
};
const toolResult = (isError) => ({
	toolName: "bash",
	toolCallId: "call",
	input: { command: "echo hi" },
	content: [{ type: "text", text: "boom" }],
	details: { exitCode: isError ? 1 : 0 },
	isError,
});

await fire("before_agent_start", { messageType: "user", prompt: "check" });
assert.equal(notified.length, 0);
assert.equal(statuses.at(-1).key, "roborev");
assert.match(statuses.at(-1).text, /0 open failed review job/);

await fire("tool_result", toolResult(true));
assert.equal(notified.length, 1);
assert.match(notified[0].message, /daemon not running/);

await fire("tool_result", toolResult(true));
assert.equal(notified.length, 1);

await fire("tool_result", toolResult(false));
assert.equal(notified.length, 1);
await fire("tool_result", toolResult(true));
assert.equal(notified.length, 2);

console.log("PI_EXTENSION_DIAGNOSTICS_OK");
`
