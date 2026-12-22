import {
  isAbortError,
  loadRoborevJobOutput,
  reconnectDelayMs,
  retryIdempotentRead,
  roborevJobOutputStream,
  RoborevStreamError,
  sleepAbortable,
  type RoborevLogLinePayload,
} from "../../api/client";
import {
  createRoborevWorkflow,
  makeRoborevOwner,
  type RoborevWorkflow,
} from "./workflow";

interface LogLine {
  ts: string;
  text: string;
  lineType: string;
}

export interface LogStoreOptions {
  baseUrl: string;
  workflow?: RoborevWorkflow;
  onError?: (message: string) => void;
}

function logLineFromPayload(payload: RoborevLogLinePayload): LogLine {
  return {
    ts: payload.ts ?? "",
    text: payload.text ?? "",
    lineType: payload.line_type ?? "",
  };
}

// Signing in can take longer than a few retries; keep waiting for it.
const awaitsSignIn = (failure: unknown) =>
  failure instanceof RoborevStreamError && failure.httpStatus === 401;

const isRetryableLoad = (failure: unknown) =>
  failure instanceof RoborevStreamError &&
  failure.retryable &&
  !awaitsSignIn(failure);

async function loadSnapshotWithRetry(
  baseUrl: string,
  jobId: number,
  setLines: (next: LogLine[]) => void,
  signal: AbortSignal,
): Promise<void> {
  let signInAttempt = 0;
  for (;;) {
    try {
      const snapshot = await retryIdempotentRead(
        (attemptSignal) =>
          loadRoborevJobOutput(baseUrl, jobId, { signal: attemptSignal }),
        signal,
        isRetryableLoad,
      );
      setLines((snapshot.lines ?? []).map(logLineFromPayload));
      return;
    } catch (failure) {
      if (signal.aborted || !awaitsSignIn(failure)) throw failure;
      await sleepAbortable(reconnectDelayMs(signInAttempt++), signal);
    }
  }
}

const LOG_LOAD_FAILED = "Could not load the review log.";

export function createLogStore(opts: LogStoreOptions) {
  const workflow = opts.workflow ?? createRoborevWorkflow();
  let lines = $state.raw<LogLine[]>([]);
  let streaming = $state(false);
  let followMode = $state(true);
  let connectedJobId = $state<number | undefined>(undefined);
  let activeLogOwner: string | undefined;

  const setOwnedLines = (logOwner: string) => (next: LogLine[]) => {
    if (activeLogOwner === logOwner) lines = next;
  };

  function reportOwnedFailure(logOwner: string): void {
    if (activeLogOwner === logOwner) opts.onError?.(LOG_LOAD_FAILED);
  }

  async function readStream(
    jobId: number,
    logOwner: string,
    signal: AbortSignal,
    replayIndex: number,
  ): Promise<void> {
    // Copy the published array only on the first change in a frame.
    let draft: LogLine[] | undefined;
    let frame: number | undefined;
    let timer: number | undefined;
    function flush() {
      if (!draft) return;
      if (frame !== undefined) cancelAnimationFrame(frame);
      if (timer !== undefined) window.clearTimeout(timer);
      document.removeEventListener("visibilitychange", flush);
      if (!signal.aborted && activeLogOwner === logOwner) lines = draft;
      draft = undefined;
    }
    function schedule() {
      // Background tabs can suspend animation frames indefinitely.
      if (document.hidden) {
        timer = window.setTimeout(flush, 0);
      } else {
        frame = requestAnimationFrame(flush);
        document.addEventListener("visibilitychange", flush);
      }
    }
    try {
      for await (const payload of roborevJobOutputStream(opts.baseUrl, jobId, {
        signal,
      })) {
        if (activeLogOwner !== logOwner || signal.aborted) return;
        const nextLine = logLineFromPayload(payload);
        const replayed = (draft ?? lines)[replayIndex];
        if (
          replayed !== undefined &&
          replayed.ts === nextLine.ts &&
          replayed.text === nextLine.text &&
          replayed.lineType === nextLine.lineType
        ) {
          replayIndex += 1;
          continue;
        }
        if (!draft) {
          draft = lines.slice(0, replayIndex);
          schedule();
        }
        draft.push(nextLine);
        replayIndex += 1;
      }
    } finally {
      // Reconnect and snapshot reconciliation need the full replay.
      flush();
    }
  }

  async function runStream(jobId: number, logOwner: string): Promise<void> {
    let appendAfterRequeue = false;
    try {
      await workflow.log(logOwner, async (signal) => {
        let reconnectAttempt = 0;
        for (;;) {
          const replayIndex = appendAfterRequeue ? lines.length : 0;
          appendAfterRequeue = false;
          try {
            await readStream(jobId, logOwner, signal, replayIndex);
            break;
          } catch (failure) {
            if (signal.aborted || isAbortError(failure)) return;
            const retryable =
              failure instanceof RoborevStreamError && failure.retryable;
            if (!retryable) throw failure;
            if (failure.status === "queued") {
              appendAfterRequeue = true;
            } else if (lines.length > 0) {
              try {
                await loadSnapshotWithRetry(
                  opts.baseUrl,
                  jobId,
                  setOwnedLines(logOwner),
                  signal,
                );
              } catch (snapshotFailure) {
                // A live job keeps reconnecting while the daemon is
                // unreachable; the replayed stream reconciles the kept lines.
                if (signal.aborted || !isRetryableLoad(snapshotFailure)) {
                  throw snapshotFailure;
                }
              }
            }
            await sleepAbortable(reconnectDelayMs(reconnectAttempt++), signal);
          }
        }
        if (!signal.aborted) {
          await loadSnapshotWithRetry(
            opts.baseUrl,
            jobId,
            setOwnedLines(logOwner),
            signal,
          );
        }
      });
    } catch (failure) {
      if (!isAbortError(failure)) reportOwnedFailure(logOwner);
    } finally {
      if (activeLogOwner === logOwner) streaming = false;
    }
  }

  function startStreaming(jobId: number): string {
    const logOwner = makeRoborevOwner("roborev-log");
    const previousOwner = activeLogOwner;
    activeLogOwner = logOwner;
    connectedJobId = jobId;
    streaming = true;
    lines = [];
    if (previousOwner !== undefined) workflow.stopLog(previousOwner);
    void runStream(jobId, logOwner);
    return logOwner;
  }

  function stopStreaming(logOwner: string): void {
    workflow.stopLog(logOwner);
    if (activeLogOwner !== logOwner) return;
    activeLogOwner = undefined;
    connectedJobId = undefined;
    streaming = false;
  }

  async function runSnapshot(jobId: number, logOwner: string): Promise<void> {
    try {
      await workflow.log(logOwner, (signal) =>
        loadSnapshotWithRetry(
          opts.baseUrl,
          jobId,
          setOwnedLines(logOwner),
          signal,
        ),
      );
    } catch (failure) {
      if (!isAbortError(failure)) reportOwnedFailure(logOwner);
    }
  }

  function loadSnapshot(jobId: number): string {
    const logOwner = makeRoborevOwner("roborev-log");
    const previousOwner = activeLogOwner;
    activeLogOwner = logOwner;
    connectedJobId = undefined;
    streaming = false;
    lines = [];
    if (previousOwner !== undefined) workflow.stopLog(previousOwner);
    void runSnapshot(jobId, logOwner);
    return logOwner;
  }

  function dispose(): void {
    if (activeLogOwner !== undefined) stopStreaming(activeLogOwner);
  }

  return {
    getLines: () => lines,
    isStreaming: () => streaming,
    getFollowMode: () => followMode,
    getConnectedJobId: () => connectedJobId,
    startStreaming,
    stopStreaming,
    loadSnapshot,
    toggleFollow: () => {
      followMode = !followMode;
    },
    clear: () => {
      lines = [];
    },
    dispose,
  };
}

export type LogStore = ReturnType<typeof createLogStore>;
