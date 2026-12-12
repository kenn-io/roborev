import { Effect, Stream } from "effect";
import type { AppRuntime } from "../../runtime/runtime";
import {
  loadRoborevJobOutput,
  roborevJobOutputStream,
  RoborevStreamError,
} from "../../api/client";
import {
  reconnectSchedule,
  transientRetrySchedule,
} from "../../api/retry-policy";
import type { RoborevLogLinePayload } from "../../api/schemas";
import { makeRoborevOwner, RoborevWorkflow } from "./workflow";

interface LogLine {
  ts: string;
  text: string;
  lineType: string;
}

export interface LogStoreOptions {
  runtime: AppRuntime;
  baseUrl: string;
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

const loadSnapshotWithRetry = (
  baseUrl: string,
  jobId: number,
  setLines: (next: LogLine[]) => void,
) =>
  loadRoborevJobOutput(baseUrl, jobId).pipe(
    Effect.tap((snapshot) =>
      Effect.sync(() =>
        setLines((snapshot.lines ?? []).map(logLineFromPayload)),
      ),
    ),
    Effect.retry({ schedule: transientRetrySchedule, while: isRetryableLoad }),
    Effect.retry({ schedule: reconnectSchedule, while: awaitsSignIn }),
  );

const LOG_LOAD_FAILED = "Could not load the review log.";

export function createLogStore(opts: LogStoreOptions) {
  let lines = $state.raw<LogLine[]>([]);
  let streaming = $state(false);
  let followMode = $state(true);
  let connectedJobId = $state<number | undefined>(undefined);
  let activeLogOwner: string | undefined;

  const setOwnedLines = (logOwner: string) => (next: LogLine[]) => {
    if (activeLogOwner === logOwner) lines = next;
  };

  const reportOwnedFailure = (logOwner: string) => () =>
    Effect.sync(() => {
      if (activeLogOwner === logOwner) opts.onError?.(LOG_LOAD_FAILED);
    });

  const startStreamingEffect = (
    jobId: number,
    logOwner: string,
    claimedPreviousOwner?: string,
    requirePublicClaim = false,
  ) =>
    Effect.gen(function* () {
      const workflow = yield* RoborevWorkflow;
      if (requirePublicClaim && activeLogOwner !== logOwner) return;
      const previousOwner = claimedPreviousOwner ?? activeLogOwner;
      yield* Effect.sync(() => {
        activeLogOwner = logOwner;
        connectedJobId = jobId;
        streaming = true;
        lines = [];
      });
      if (previousOwner !== undefined && previousOwner !== logOwner)
        yield* workflow.stopLog(previousOwner);
      let appendAfterRequeue = false;
      const streamAttempt = Effect.suspend(() => {
        let replayIndex = appendAfterRequeue ? lines.length : 0;
        appendAfterRequeue = false;
        return Stream.runForEach(
          roborevJobOutputStream(opts.baseUrl, jobId),
          (payload) =>
            Effect.sync(() => {
              if (activeLogOwner !== logOwner) return;
              const nextLine = logLineFromPayload(payload);
              const replayed = lines[replayIndex];
              if (
                replayed !== undefined &&
                replayed.ts === nextLine.ts &&
                replayed.text === nextLine.text &&
                replayed.lineType === nextLine.lineType
              ) {
                replayIndex += 1;
                return;
              }
              if (replayIndex < lines.length) {
                lines = lines.slice(0, replayIndex);
              }
              lines = [...lines, nextLine];
              replayIndex += 1;
            }),
        );
      }).pipe(
        Effect.catchIf(
          (failure) =>
            failure instanceof RoborevStreamError &&
            failure.retryable &&
            failure.status !== "queued" &&
            lines.length > 0,
          (failure) =>
            loadSnapshotWithRetry(
              opts.baseUrl,
              jobId,
              setOwnedLines(logOwner),
            ).pipe(Effect.andThen(Effect.fail(failure))),
        ),
      );
      yield* workflow.log(
        logOwner,
        jobId,
        streamAttempt.pipe(
          Effect.tapError((failure) =>
            Effect.sync(() => {
              if (
                failure instanceof RoborevStreamError &&
                failure.status === "queued"
              ) {
                appendAfterRequeue = true;
              }
            }),
          ),
          Effect.retry({
            schedule: reconnectSchedule,
            while: (failure) =>
              failure instanceof RoborevStreamError && failure.retryable,
          }),
          Effect.andThen(
            loadSnapshotWithRetry(opts.baseUrl, jobId, setOwnedLines(logOwner)),
          ),
          Effect.catch(reportOwnedFailure(logOwner)),
          Effect.ensuring(
            Effect.sync(() => {
              if (activeLogOwner !== logOwner) return;
              streaming = false;
            }),
          ),
        ),
      );
    });

  function startStreaming(jobId: number): string {
    const logOwner = makeRoborevOwner("roborev-log");
    const previousOwner = activeLogOwner;
    activeLogOwner = logOwner;
    connectedJobId = jobId;
    streaming = true;
    lines = [];
    opts.runtime.runCommand(
      startStreamingEffect(jobId, logOwner, previousOwner, true),
      {
        operation: "stream Roborev job output",
        safeContext: { job_id: jobId, owner: logOwner },
        onFailure: () => {},
      },
    );
    return logOwner;
  }

  const stopStreamingEffect = (logOwner: string) =>
    Effect.gen(function* () {
      const workflow = yield* RoborevWorkflow;
      yield* workflow.stopLog(logOwner);
      yield* Effect.sync(() => {
        if (activeLogOwner !== logOwner) return;
        activeLogOwner = undefined;
        connectedJobId = undefined;
        streaming = false;
      });
    });

  function stopStreaming(logOwner: string): void {
    opts.runtime.runCommand(stopStreamingEffect(logOwner), {
      operation: "stop Roborev job output",
      safeContext: { owner: logOwner },
      onFailure: () => {},
    });
  }

  const loadSnapshotEffect = (
    jobId: number,
    logOwner: string,
    claimedPreviousOwner?: string,
    requirePublicClaim = false,
  ) =>
    Effect.gen(function* () {
      const workflow = yield* RoborevWorkflow;
      if (requirePublicClaim && activeLogOwner !== logOwner) return;
      const previousOwner = claimedPreviousOwner ?? activeLogOwner;
      yield* Effect.sync(() => {
        activeLogOwner = logOwner;
        connectedJobId = undefined;
        streaming = false;
        lines = [];
      });
      if (previousOwner !== undefined && previousOwner !== logOwner)
        yield* workflow.stopLog(previousOwner);
      yield* workflow.log(
        logOwner,
        jobId,
        loadSnapshotWithRetry(
          opts.baseUrl,
          jobId,
          setOwnedLines(logOwner),
        ).pipe(Effect.catch(reportOwnedFailure(logOwner))),
      );
    });

  function loadSnapshot(jobId: number): string {
    const logOwner = makeRoborevOwner("roborev-log");
    const previousOwner = activeLogOwner;
    activeLogOwner = logOwner;
    connectedJobId = undefined;
    streaming = false;
    lines = [];
    opts.runtime.runCommand(
      loadSnapshotEffect(jobId, logOwner, previousOwner, true),
      {
        operation: "load Roborev job output",
        safeContext: { job_id: jobId, owner: logOwner },
        onFailure: () => {},
      },
    );
    return logOwner;
  }

  function toggleFollow(): void {
    followMode = !followMode;
  }

  function clear(): void {
    lines = [];
  }

  function getLines(): LogLine[] {
    return lines;
  }
  function isStreaming(): boolean {
    return streaming;
  }
  function getFollowMode(): boolean {
    return followMode;
  }
  function getConnectedJobId(): number | undefined {
    return connectedJobId;
  }

  return {
    getLines,
    isStreaming,
    getFollowMode,
    getConnectedJobId,
    startStreaming,
    startStreamingEffect,
    stopStreaming,
    stopStreamingEffect,
    loadSnapshot,
    loadSnapshotEffect,
    toggleFollow,
    clear,
  };
}

export type LogStore = ReturnType<typeof createLogStore>;
