import { spawn } from "node:child_process";

// Pi / Pi-Bolt extension glue. `roborev agent hook install` prepends the
// generated `const config = ...;` registration block above this runtime.
const defaultTimeoutSeconds = 10;
const stderrTailLength = 2000;
const stderrGraceMs = 250;
const stdoutLimit = 16 * 1024 * 1024;
const customType = "roborev-agent-hook";

const exitFailure = (code, exitSignal) => {
	if (exitSignal) return `killed by ${exitSignal}`;
	if (code === 0) return null;
	return `exited with status ${code}`;
};

function runCommand(payload, timeout, collect, signal) {
	return new Promise((resolve) => {
		if (signal?.aborted) {
			resolve({ failure: signal.reason?.message ?? "cancelled" });
			return;
		}
		let child;
		try {
			child = spawn(config.argv[0], config.argv.slice(1), {
				cwd: payload.cwd || process.cwd(),
				stdio: ["pipe", collect ? "pipe" : "ignore", "pipe"],
				windowsHide: true,
			});
		} catch (error) {
			resolve({ failure: `could not start: ${error.message}` });
			return;
		}
		let stderr = "";
		let stdout = [];
		let stdoutBytes = 0;
		let overflow = false;
		let done = false;
		let grace;
		const seconds = timeout > 0 ? timeout : defaultTimeoutSeconds;
		const finish = (failure) => {
			if (done) return;
			done = true;
			clearTimeout(timer);
			clearTimeout(grace);
			signal?.removeEventListener("abort", abort);
			child.stderr?.unref?.();
			child.stdout?.unref?.();
			const detail = stderr.trim();
			if (!failure && overflow) failure = `stdout exceeds ${stdoutLimit} bytes`;
			let response;
			if (!failure && collect) {
				try {
					const text = new TextDecoder("utf-8", { fatal: true }).decode(Buffer.concat(stdout)).trim();
					if (text) {
						response = JSON.parse(text);
						if (!response || typeof response !== "object" || Array.isArray(response)) {
							throw new Error("expected an object");
						}
					}
				} catch (error) {
					response = undefined;
					failure = `invalid stdout JSON object: ${error.message}`;
				}
			}
			stdout = [];
			resolve({ failure: failure && detail ? `${failure}: ${detail}` : failure, response, stderr: detail });
		};
		const kill = () => {
			try {
				child.kill("SIGKILL");
			} catch {}
		};
		const abort = () => {
			kill();
			finish(signal.reason?.message ?? "cancelled");
		};
		const timer = setTimeout(() => {
			kill();
			finish(`timed out after ${seconds}s`);
		}, seconds * 1000);
		if (child.stdout) {
			child.stdout.on("data", (chunk) => {
				if (done || overflow) return;
				stdoutBytes += chunk.length;
				if (stdoutBytes > stdoutLimit) {
					overflow = true;
					stdout = [];
				} else {
					stdout.push(chunk);
				}
			});
		}
		signal?.addEventListener("abort", abort, { once: true });
		child.stderr.setEncoding("utf8");
		child.stderr.on("data", (chunk) => {
			if (!done) stderr = (stderr + chunk).slice(-stderrTailLength);
		});
		child.once("error", (error) => finish(`could not start: ${error.message}`));
		child.once("exit", (code, exitSignal) => {
			clearTimeout(timer);
			grace = setTimeout(() => finish(exitFailure(code, exitSignal)), stderrGraceMs);
		});
		child.once("close", (code, exitSignal) => {
			finish(exitFailure(code, exitSignal));
		});
		child.stdin.on("error", () => {});
		child.stdin.end(JSON.stringify(payload));
	});
}

const sessionFields = (ctx) => {
	const file = ctx.sessionManager.getSessionFile();
	return {
		session_id: ctx.sessionManager.getSessionId(),
		cwd: ctx.cwd,
		...(file ? { transcript_path: file } : {}),
	};
};

const textOf = (content) => {
	if (typeof content === "string") return content;
	if (!Array.isArray(content)) return "";
	return content
		.filter((part) => part && part.type === "text" && typeof part.text === "string")
		.map((part) => part.text)
		.join("\n");
};

const additionalContextOf = (response) => {
	if (typeof response?.additionalContext === "string") return response.additionalContext.trim();
	const specific = response?.hookSpecificOutput?.additionalContext;
	if (typeof specific === "string") return specific.trim();
	return "";
};

const stopReminderOf = (response) => {
	if (response?.decision === "block" && typeof response?.reason === "string" && response.reason.trim()) {
		return response.reason.trim();
	}
	return additionalContextOf(response);
};

const lastAssistantText = (event) => {
	const messages = event?.context?.contextMessages;
	if (!Array.isArray(messages)) return "";
	for (let i = messages.length - 1; i >= 0; i--) {
		const message = messages[i];
		if (message?.role !== "assistant") continue;
		const text = textOf(message.content).trim();
		if (text) return text;
	}
	return "";
};

export default function (pi) {
	// Claude's stop_hook_active semantics: true while the current continuation
	// was caused by a Stop reminder, cleared by the next interactive prompt.
	let stopHookActive = false;
	let lastNotifiedFailure = "";
	const timeoutFor = (event) => config.timeouts?.[event] ?? defaultTimeoutSeconds;

	const notify = (ctx, error) => {
		try {
			ctx.ui?.notify?.(`roborev: ${error}`, "error");
		} catch {}
	};

	// Keep successful hook diagnostics visible in the status bar for
	// inspection, but only notify on actionable daemon errors. Routine
	// reminder-check diagnoses would otherwise pop up on every event.
	const handleDiagnostics = (ctx, stderr) => {
		const text = (stderr || "").trim();
		if (!text) {
			lastNotifiedFailure = "";
			return;
		}
		const firstLine = text.split(/\r?\n/)[0].slice(0, 200);
		try {
			ctx.ui?.setStatus?.("roborev", firstLine);
		} catch {}
		if (!/(?:^|\n)roborev [^:\n]+ hook error: /.test(text)) {
			lastNotifiedFailure = "";
			return;
		}
		if (text === lastNotifiedFailure) return;
		lastNotifiedFailure = text;
		if (!ctx.signal?.aborted) notify(ctx, text.replace(/^roborev [^:\n]+ hook error:\s*/, ""));
	};
	// Subagents run Pi in json or print mode with global extensions loaded;
	// only the interactive session is one the user can resume.
	const active = (ctx) => ctx.mode === "tui" && !ctx.agent?.kind;

	const guarded = (fn) => async (event, ctx) => {
		if (!active(ctx)) return undefined;
		try {
			return await fn(event, ctx);
		} catch (error) {
			notify(ctx, error?.message ?? String(error));
			return undefined;
		}
	};

	pi.on(
		"session_start",
		guarded(async () => {
			stopHookActive = false;
		}),
	);

	pi.on(
		"input",
		guarded(async (event) => {
			if (event.source === "interactive") stopHookActive = false;
		}),
	);

	// UserPromptSubmit: emits open-failed-review reminders at the start of a
	// user turn, before the first provider request.
	pi.on(
		"before_agent_start",
		guarded(async (event, ctx) => {
			// Older Pi releases omit messageType on BeforeAgentStartEvent.
			if (event.messageType && event.messageType !== "user") return undefined;
			if (typeof event.prompt !== "string" || !event.prompt) return undefined;
			stopHookActive = false;
			const payload = {
				hook_event_name: "UserPromptSubmit",
				...sessionFields(ctx),
				prompt: event.prompt,
			};
			const { failure, response, stderr } = await runCommand(
				payload,
				timeoutFor("UserPromptSubmit"),
				true,
				ctx.signal,
			);
			if (failure) {
				if (!ctx.signal?.aborted) notify(ctx, failure);
				return undefined;
			}
			handleDiagnostics(ctx, stderr);
			const context = additionalContextOf(response);
			if (!context) return undefined;
			return {
				message: {
					customType,
					content: context,
					display: false,
				},
			};
		}),
	);

	// PreToolUse: records the HEAD baseline before commit-producing commands.
	pi.on(
		"tool_call",
		guarded(async (event, ctx) => {
			if (event.toolName !== "bash") return undefined;
			const payload = {
				hook_event_name: "PreToolUse",
				...sessionFields(ctx),
				tool_name: event.toolName,
				tool_use_id: event.toolCallId,
				tool_input: event.input ?? {},
			};
			const { failure, stderr } = await runCommand(
				payload,
				timeoutFor("PreToolUse"),
				false,
				ctx.signal,
			);
			if (failure) {
				if (!ctx.signal?.aborted) notify(ctx, failure);
				return undefined;
			}
			handleDiagnostics(ctx, stderr);
			return undefined;
		}),
	);

	// PostToolUse / PostToolUseFailure: delivers additionalContext before the
	// next LLM call.
	pi.on(
		"tool_result",
		guarded(async (event, ctx) => {
			if (event.toolName !== "bash") return undefined;
			const failed = Boolean(event.isError);
			const name = failed ? "PostToolUseFailure" : "PostToolUse";
			const payload = {
				hook_event_name: name,
				...sessionFields(ctx),
				tool_name: event.toolName,
				tool_use_id: event.toolCallId,
				tool_input: event.input ?? {},
			};
			if (failed) {
				let errorText = textOf(event.content).trim();
				if (!errorText) {
					const exitCode = event.details?.exitCode;
					errorText = exitCode !== null && exitCode !== undefined ? `exit code ${exitCode}` : "tool failed";
				}
				payload.error = errorText;
			} else {
				payload.tool_response = { content: event.content, details: event.details };
			}
			const { failure, response, stderr } = await runCommand(payload, timeoutFor(name), true, ctx.signal);
			if (failure) {
				if (!ctx.signal?.aborted) notify(ctx, failure);
				return undefined;
			}
			handleDiagnostics(ctx, stderr);
			const context = additionalContextOf(response);
			if (context) {
				pi.sendMessage({ customType, content: context, display: false }, { deliverAs: "steer" });
			}
			return undefined;
		}),
	);

	// Stop equivalent: on the final actionable boundary, ask roborev whether to
	// remind the agent about open findings; if so, append a hidden custom
	// message and request one more model turn.
	pi.on(
		"agent_before_settle",
		guarded(async (event, ctx) => {
			if (event.outcome !== "completed") return undefined;
			const lastAssistant = lastAssistantText(event);
			const payload = {
				hook_event_name: "Stop",
				...sessionFields(ctx),
				stop_hook_active: stopHookActive,
				...(lastAssistant ? { last_assistant_message: lastAssistant } : {}),
			};
			const { failure, response, stderr } = await runCommand(payload, timeoutFor("Stop"), true, ctx.signal);
			if (failure) {
				if (!ctx.signal?.aborted) notify(ctx, failure);
				return undefined;
			}
			handleDiagnostics(ctx, stderr);
			const reminder = stopReminderOf(response);
			if (!reminder) return undefined;
			stopHookActive = true;
			return {
				entries: [
					...event.entries,
					{
						type: "custom_message",
						customType,
						content: reminder,
						display: false,
					},
				],
				continue: true,
			};
		}),
	);
}
