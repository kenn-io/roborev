import {
  abortError,
  executeRoborevRequest,
  isAbortError,
  NetworkRequestError,
  RoborevHTTPError,
  sleepAbortable,
} from "../../api/client";
import { getStatus } from "../../api/generated/daemon/daemon";
import type { DaemonStatus } from "../../api/generated/models";
import { recheckWebAgents } from "../../api/generated/web-ui/web-ui";

const UNAVAILABLE_POLL_INTERVAL_MS = 1_000;
const AVAILABLE_POLL_INTERVAL_MS = 30_000;
// A pending first agent check settles within seconds, so keep asking.
const CHECKING_POLL_INTERVAL_MS = UNAVAILABLE_POLL_INTERVAL_MS;
const STATUS_TIMEOUT_MS = 5_000;

class StatusTimeoutError extends Error {
  constructor() {
    super("Request timed out");
    this.name = "TimeoutError";
  }
}

export interface DaemonStoreOptions {
  getStatus?: typeof getStatus;
  recheckAgents?: typeof recheckWebAgents;
  initiallyAvailable?: boolean;
}

// Why a status or job list request failed, for the message shown in place of
// the reviews.
export interface DaemonLoadFailure {
  code?: number;
  unreachable: boolean;
  message?: string;
}

export function describeFailure(failure: unknown): DaemonLoadFailure {
  if (failure instanceof RoborevHTTPError) {
    return {
      code: failure.status,
      unreachable: false,
      ...(failure.detail !== undefined && { message: failure.detail }),
    };
  }
  if (failure instanceof StatusTimeoutError) {
    return { unreachable: true, message: failure.message };
  }
  return {
    unreachable: failure instanceof NetworkRequestError,
    ...(failure instanceof Error && { message: failure.message }),
  };
}

function waitUntilVisible(signal: AbortSignal): Promise<void> {
  if (signal.aborted) return Promise.reject(abortError());
  if (!document.hidden) return Promise.resolve();
  return new Promise((resolve, reject) => {
    const cleanup = () => {
      document.removeEventListener("visibilitychange", wake);
      signal.removeEventListener("abort", onAbort);
    };
    const wake = () => {
      if (!document.hidden) {
        cleanup();
        resolve();
      }
    };
    const onAbort = () => {
      cleanup();
      reject(abortError());
    };
    document.addEventListener("visibilitychange", wake);
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

export function createDaemonStore(opts: DaemonStoreOptions = {}) {
  let available = $state(opts.initiallyAvailable ?? false);
  let reviewAgentsAvailable = $state(true);
  let automaticReviewAgentsAvailable = $state(true);
  let reviewAgentsChecking = $state(false);
  let reviewAgentSignIn = $state("");
  let automaticReviewAgent = $state("");
  let automaticReviewAgentSignIn = $state("");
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
    automaticReviewAgent = status.automatic_review_agent ?? "";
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

  async function readStatusWithTimeout(
    signal?: AbortSignal,
  ): Promise<DaemonStatus> {
    const controller = new AbortController();
    const onAbort = () => controller.abort();
    signal?.addEventListener("abort", onAbort, { once: true });
    let timer: ReturnType<typeof setTimeout> | undefined;
    try {
      const timeout = new Promise<never>((_resolve, reject) => {
        timer = setTimeout(() => {
          controller.abort();
          reject(new StatusTimeoutError());
        }, STATUS_TIMEOUT_MS);
      });
      return await Promise.race([
        executeRoborevRequest(
          "GET Roborev daemon status",
          (requestSignal) => readGeneratedStatus({ signal: requestSignal }),
          controller.signal,
        ),
        timeout,
      ]);
    } finally {
      clearTimeout(timer);
      signal?.removeEventListener("abort", onAbort);
    }
  }

  async function checkStatus(signal?: AbortSignal): Promise<boolean> {
    const requestGeneration = ++statusGeneration;
    loading = true;
    try {
      const status = await readStatusWithTimeout(signal);
      if (requestGeneration !== statusGeneration || signal?.aborted) {
        return false;
      }
      loading = false;
      const recovered = !available;
      available = true;
      wasEverAvailable = true;
      applyStatus(status);
      return recovered;
    } catch (failure) {
      if (
        requestGeneration !== statusGeneration ||
        signal?.aborted ||
        isAbortError(failure)
      ) {
        return false;
      }
      loading = false;
      available = false;
      loadFailure = describeFailure(failure);
      clearStatus();
      return false;
    }
  }

  function startPolling(): () => void {
    const controller = new AbortController();
    const { signal } = controller;
    void (async () => {
      while (!signal.aborted) {
        try {
          await waitUntilVisible(signal);
          if (signal.aborted) return;
          await checkStatus(signal);
          if (signal.aborted) return;
          const delay = !available
            ? UNAVAILABLE_POLL_INTERVAL_MS
            : reviewAgentsChecking
              ? CHECKING_POLL_INTERVAL_MS
              : AVAILABLE_POLL_INTERVAL_MS;
          await sleepAbortable(delay, signal);
        } catch {
          return;
        }
      }
    })();
    return () => controller.abort();
  }

  // Settles when the status is applied, superseded by a newer read, failed,
  // or timed out.
  function readStatusSettled(): Promise<void> {
    return checkStatus().then(() => undefined);
  }

  // Asks the local daemon to look for agents again, then reads status whatever
  // the POST returned. Resolves true only when the POST succeeded.
  function recheckAgents(): Promise<boolean> {
    if (recheckInFlight !== undefined) return recheckInFlight;
    rechecking = true;
    recheckInFlight = executeRoborevRequest("recheck review agents", (signal) =>
      postRecheck({ signal }),
    )
      .then(
        async () => {
          await readStatusSettled();
          return true;
        },
        async () => {
          await readStatusSettled();
          return false;
        },
      )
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
    getAutomaticReviewAgent: () => automaticReviewAgent,
    getAutomaticReviewAgentSignIn: () => automaticReviewAgentSignIn,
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
    checkHealth: () => {
      void checkStatus();
    },
    loadStatus: () => {
      void checkStatus();
    },
    readStatus: readStatusSettled,
    recheckAgents,
    isRechecking: () => rechecking,
    startPolling,
  };
}

export type DaemonStore = ReturnType<typeof createDaemonStore>;
