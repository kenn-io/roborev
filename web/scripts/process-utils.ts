import { spawn, type ChildProcess } from "node:child_process";

export function delay(milliseconds: number): Promise<void> {
  return new Promise((resolveDelay) => setTimeout(resolveDelay, milliseconds));
}

export function childExit(child: ChildProcess): Promise<number> {
  return new Promise((resolveExit) => {
    if (child.exitCode !== null) {
      resolveExit(child.exitCode);
      return;
    }
    child.once("error", () => resolveExit(1));
    child.once("exit", (code) => resolveExit(code ?? 1));
  });
}

export function exitsWithin(
  exited: Promise<unknown>,
  milliseconds: number,
): Promise<boolean> {
  return Promise.race([
    exited.then(() => true),
    delay(milliseconds).then(() => false),
  ]);
}

export function signalProcessTree(
  child: ChildProcess,
  signal: NodeJS.Signals,
): void {
  if (child.exitCode !== null || child.signalCode !== null || !child.pid) {
    return;
  }
  if (process.platform === "win32") {
    const killer = spawn("taskkill", ["/PID", String(child.pid), "/T", "/F"], {
      stdio: "ignore",
    });
    killer.unref();
    return;
  }
  try {
    process.kill(-child.pid, signal);
  } catch {
    // The process group may have exited between the state check and signal.
  }
}

export async function stopProcessTree(
  child: ChildProcess,
  signal: NodeJS.Signals = "SIGTERM",
  graceMs = 3_000,
): Promise<void> {
  if (child.exitCode !== null || child.signalCode !== null) return;
  signalProcessTree(child, signal);
  if (await exitsWithin(childExit(child), graceMs)) return;
  signalProcessTree(child, "SIGKILL");
  await exitsWithin(childExit(child), 1_000);
}

export async function stopChildHandle(
  child: { exited: Promise<unknown>; kill(signal: NodeJS.Signals): void },
  signal: NodeJS.Signals = "SIGTERM",
  graceMs = 2_000,
): Promise<void> {
  child.kill(signal);
  if (await exitsWithin(child.exited, graceMs)) return;
  child.kill("SIGKILL");
  await exitsWithin(child.exited, 1_000);
}

export async function pollDaemonRuntime<T>(options: {
  timeoutMs: number;
  intervalMs?: number;
  isExited?: () => boolean;
  exitedMessage?: string;
  timeoutMessage: string;
  read: () => Promise<T | undefined>;
}): Promise<T> {
  const deadline = Date.now() + options.timeoutMs;
  const intervalMs = options.intervalMs ?? 25;
  while (Date.now() < deadline) {
    if (options.isExited?.()) {
      throw new Error(
        options.exitedMessage ?? "daemon exited before becoming ready",
      );
    }
    try {
      const result = await options.read();
      if (result !== undefined) return result;
    } catch {
      // Runtime publication and listener startup are asynchronous.
    }
    await delay(intervalMs);
  }
  throw new Error(options.timeoutMessage);
}
