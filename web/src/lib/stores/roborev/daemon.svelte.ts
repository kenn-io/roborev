import { type Cause, Duration, Effect, Exit, Result, Schedule } from "effect";

import { executeRoborevRequest, type RoborevHTTPError } from "../../api/client";
import {
  NetworkRequestError,
  TransientTransportError,
} from "../../api/effect-errors";
import { getStatus } from "../../api/generated/daemon/daemon";
import type { DaemonStatus } from "../../api/generated/models";
import { recheckWebAgents } from "../../api/generated/web-ui/web-ui";
import type { AppRuntime } from "../../runtime/runtime";

const UNAVAILABLE_POLL_INTERVAL_MS = 1_000;
const AVAILABLE_POLL_INTERVAL_MS = 30_000;
// A pending first agent check settles within seconds, so keep asking.
const CHECKING_POLL_INTERVAL_MS = UNAVAILABLE_POLL_INTERVAL_MS;
const STATUS_TIMEOUT = "5 seconds";

export interface DaemonStoreOptions {
  getStatus?: typeof getStatus;
  recheckAgents?: typeof recheckWebAgents;
  runtime: AppRuntime;
  initiallyAvailable?: boolean;
}

// Why a status or job list request failed, for the message shown in place of
// the reviews.
export interface DaemonLoadFailure {
  code?: number;
  unreachable: boolean;
  message?: string;
}

export function describeFailure(
  failure: RoborevHTTPError | TransientTransportError | Cause.TimeoutError,
): DaemonLoadFailure {
  if (failure._tag === "RoborevHTTPError") {
    return {
      code: failure.status,
      unreachable: false,
      ...(failure.detail !== undefined && { message: failure.detail }),
    };
  }
  if (failure._tag === "TimeoutError") {
    return { unreachable: true, message: failure.message };
  }
  return {
    unreachable: failure.cause instanceof NetworkRequestError,
    ...(failure.cause instanceof Error && { message: failure.cause.message }),
  };
}

export function createDaemonStore(opts: DaemonStoreOptions) {
  let available = $state(opts.initiallyAvailable ?? false);
  let reviewAgentsAvailable = $state(true);
  let automaticReviewAgentsAvailable = $state(true);
  let reviewAgentsChecking = $state(false);
  let reviewAgentSignIn = $state("");
  let reviewAgentSignInUnchecked = $state(false);
  let automaticReviewAgent = $state("");
  let automaticReviewAgentSignIn = $state("");
  let automaticReviewAgentSignInUnchecked = $state(false);
  let wasEverAvailable = $state(false);
  let version = $state("");
  let loading = $state(false);
  let loadFailure = $state.raw<DaemonLoadFailure | undefined>(undefined);
  let queuedJobs = $state(0);
  let runningJobs = $state(0);
  let completedJobs = $state(0);
  let failedJobs = $state(0);
  let canceledJobs = $state(0);
  let activeWorkers = $state(0);
  let maxWorkers = $state(0);
  let statusGeneration = 0;
  let rechecking = $state(false);
  let recheckInFlight: Promise<boolean> | undefined;
  const readGeneratedStatus = opts.getStatus ?? getStatus;
  const postRecheck = opts.recheckAgents ?? recheckWebAgents;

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
    reviewAgentsChecking = status.review_agents_checking ?? false;
    reviewAgentSignIn = status.review_agent_sign_in ?? "";
    reviewAgentSignInUnchecked = status.review_agent_sign_in_unchecked ?? false;
    automaticReviewAgent = status.automatic_review_agent ?? "";
    automaticReviewAgentSignIn = status.automatic_review_agent_sign_in ?? "";
    automaticReviewAgentSignInUnchecked =
      status.automatic_review_agent_sign_in_unchecked ?? false;
    queuedJobs = status.queued_jobs;
    runningJobs = status.running_jobs;
    completedJobs = status.completed_jobs;
    failedJobs = status.failed_jobs;
    canceledJobs = status.canceled_jobs;
    activeWorkers = status.active_workers;
    maxWorkers = status.max_workers;
    if (status.version) version = status.version;
  }

  const readStatus = executeRoborevRequest(
    "GET Roborev daemon status",
    (signal) => readGeneratedStatus({ signal }),
  ).pipe(Effect.timeout(STATUS_TIMEOUT));

  const healthProgram = Effect.gen(function* () {
    const requestGeneration = yield* Effect.sync(() => ++statusGeneration);
    yield* Effect.sync(() => {
      loading = true;
    });
    const result = yield* readStatus.pipe(Effect.result);
    if (requestGeneration !== statusGeneration) return false;
    yield* Effect.sync(() => {
      loading = false;
    });
    if (Result.isFailure(result)) {
      yield* Effect.sync(() => {
        available = false;
        loadFailure = describeFailure(result.failure);
        clearStatus();
      });
      return false;
    }

    const recovered = !available;
    yield* Effect.sync(() => {
      available = true;
      wasEverAvailable = true;
      applyStatus(result.success);
    });
    return recovered;
  });

  const pollingSchedule = Schedule.forever.pipe(
    Schedule.addDelay(() =>
      Effect.succeed(
        Duration.millis(
          !available
            ? UNAVAILABLE_POLL_INTERVAL_MS
            : reviewAgentsChecking
              ? CHECKING_POLL_INTERVAL_MS
              : AVAILABLE_POLL_INTERVAL_MS,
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

  // Settles when the status is applied, superseded by a newer read, failed,
  // or timed out.
  function readStatusSettled(): Promise<void> {
    return opts.runtime
      .runCommand(healthProgram, {
        operation: "read Roborev daemon status",
        safeContext: {},
        onFailure: () => {},
      })
      .exit.then(() => undefined);
  }

  // Asks the local daemon to look for agents again, then reads status whatever
  // the POST returned. Resolves true only when the POST succeeded.
  function recheckAgents(): Promise<boolean> {
    if (recheckInFlight !== undefined) return recheckInFlight;
    rechecking = true;
    const post = opts.runtime.runCommand(
      executeRoborevRequest("recheck review agents", (signal) =>
        postRecheck({ signal }),
      ),
      {
        operation: "recheck review agents",
        safeContext: {},
        onFailure: () => {},
      },
    );
    recheckInFlight = post.exit
      .then(async (exit) => {
        await readStatusSettled();
        return Exit.isSuccess(exit);
      })
      .finally(() => {
        rechecking = false;
        recheckInFlight = undefined;
      });
    return recheckInFlight;
  }

  return {
    isAvailable: () => available,
    getReviewAgentsAvailable: () => reviewAgentsAvailable,
    getAutomaticReviewAgentsAvailable: () => automaticReviewAgentsAvailable,
    getReviewAgentsChecking: () => reviewAgentsChecking,
    getReviewAgentSignIn: () => reviewAgentSignIn,
    getReviewAgentSignInUnchecked: () => reviewAgentSignInUnchecked,
    getAutomaticReviewAgent: () => automaticReviewAgent,
    getAutomaticReviewAgentSignIn: () => automaticReviewAgentSignIn,
    getAutomaticReviewAgentSignInUnchecked: () =>
      automaticReviewAgentSignInUnchecked,
    getVersion: () => version,
    getLoadFailure: () => loadFailure,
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
    readStatus: readStatusSettled,
    recheckAgents,
    isRechecking: () => rechecking,
    pollingEffect,
  };
}

export type DaemonStore = ReturnType<typeof createDaemonStore>;
