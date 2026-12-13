import { Duration, Effect, Option, Schedule } from "effect";

import { TransientTransportError } from "../../api/effect-errors";
import { getStatus } from "../../api/generated/daemon/daemon";
import type { DaemonStatus } from "../../api/generated/models";
import type { AppRuntime } from "../../runtime/runtime";

const UNAVAILABLE_POLL_INTERVAL_MS = 1_000;
const AVAILABLE_POLL_INTERVAL_MS = 30_000;
const STATUS_TIMEOUT = "5 seconds";

export interface DaemonStoreOptions {
  getStatus?: typeof getStatus;
  runtime: AppRuntime;
  initiallyAvailable?: boolean;
}

export function createDaemonStore(opts: DaemonStoreOptions) {
  let available = $state(opts.initiallyAvailable ?? false);
  let reviewAgentsAvailable = $state(true);
  let automaticReviewAgentsAvailable = $state(true);
  let reviewAgentSignIn = $state("");
  let automaticReviewAgentSignIn = $state("");
  let wasEverAvailable = $state(false);
  let version = $state("");
  let endpoint = $state("");
  let loading = $state(false);
  let queuedJobs = $state(0);
  let runningJobs = $state(0);
  let completedJobs = $state(0);
  let failedJobs = $state(0);
  let canceledJobs = $state(0);
  let activeWorkers = $state(0);
  let maxWorkers = $state(0);
  let statusGeneration = 0;
  const readGeneratedStatus = opts.getStatus ?? getStatus;

  function clearStatus(): void {
    queuedJobs = 0;
    runningJobs = 0;
    completedJobs = 0;
    failedJobs = 0;
    canceledJobs = 0;
    activeWorkers = 0;
    maxWorkers = 0;
  }

  function applyStatus(status: DaemonStatus): void {
    reviewAgentsAvailable = status.review_agents_available;
    automaticReviewAgentsAvailable = status.automatic_review_agents_available;
    reviewAgentSignIn = status.review_agent_sign_in ?? "";
    automaticReviewAgentSignIn = status.automatic_review_agent_sign_in ?? "";
    queuedJobs = status.queued_jobs;
    runningJobs = status.running_jobs;
    completedJobs = status.completed_jobs;
    failedJobs = status.failed_jobs;
    canceledJobs = status.canceled_jobs;
    activeWorkers = status.active_workers;
    maxWorkers = status.max_workers;
    if (status.version) version = status.version;
  }

  const readStatus = Effect.tryPromise({
    try: (signal) => readGeneratedStatus({ signal }),
    catch: (cause) =>
      TransientTransportError.make({
        operation: "GET Roborev daemon status",
        cause,
      }),
  }).pipe(Effect.timeout(STATUS_TIMEOUT));

  const healthProgram = Effect.gen(function* () {
    const requestGeneration = yield* Effect.sync(() => ++statusGeneration);
    yield* Effect.sync(() => {
      loading = true;
    });
    const result = yield* readStatus.pipe(Effect.option);
    if (requestGeneration !== statusGeneration) return false;
    yield* Effect.sync(() => {
      loading = false;
    });
    if (Option.isNone(result)) {
      yield* Effect.sync(() => {
        available = false;
        clearStatus();
      });
      return false;
    }

    const recovered = !available;
    yield* Effect.sync(() => {
      available = true;
      wasEverAvailable = true;
      endpoint = globalThis.location.origin;
      applyStatus(result.value);
    });
    return recovered;
  });

  const pollingSchedule = Schedule.forever.pipe(
    Schedule.addDelay(() =>
      Effect.succeed(
        Duration.millis(
          available ? AVAILABLE_POLL_INTERVAL_MS : UNAVAILABLE_POLL_INTERVAL_MS,
        ),
      ),
    ),
  );
  // Wait for the tab to return before polling. Explicit checks still run.
  const visible = Effect.callback<void>((resume, signal) => {
    if (!document.hidden) return resume(Effect.void);
    const wake = () => {
      if (!document.hidden) {
        document.removeEventListener("visibilitychange", wake);
        resume(Effect.void);
      }
    };
    document.addEventListener("visibilitychange", wake, { signal });
  });
  const pollingEffect = visible.pipe(
    Effect.andThen(healthProgram),
    Effect.repeat(pollingSchedule),
  );

  function runStatus(operation: string): void {
    opts.runtime.runCommand(healthProgram, {
      operation,
      safeContext: {},
      onFailure: () => {},
    });
  }

  return {
    isAvailable: () => available,
    getReviewAgentsAvailable: () => reviewAgentsAvailable,
    getAutomaticReviewAgentsAvailable: () => automaticReviewAgentsAvailable,
    getReviewAgentSignIn: () => reviewAgentSignIn,
    getAutomaticReviewAgentSignIn: () => automaticReviewAgentSignIn,
    getVersion: () => version,
    getEndpoint: () => endpoint,
    isLoading: () => loading,
    getQueuedJobs: () => queuedJobs,
    getRunningJobs: () => runningJobs,
    getCompletedJobs: () => completedJobs,
    getFailedJobs: () => failedJobs,
    getCanceledJobs: () => canceledJobs,
    getActiveWorkers: () => activeWorkers,
    getMaxWorkers: () => maxWorkers,
    getWasEverAvailable: () => wasEverAvailable,
    checkHealth: () => runStatus("check Roborev daemon health"),
    loadStatus: () => runStatus("load Roborev daemon status"),
    pollingEffect,
  };
}

export type DaemonStore = ReturnType<typeof createDaemonStore>;
