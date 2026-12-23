import {
  abortError,
  isAbortError,
  reconnectDelayMs,
  roborevEventStream,
  RoborevHTTPError,
  RoborevStreamError,
  sleepAbortable,
  type RoborevEvent,
} from "../../api/client";
import type { Fetch } from "../../api/session";

let nextRoborevOwner = 0;

export function makeRoborevOwner(prefix: string): string {
  nextRoborevOwner += 1;
  return `${prefix}:${nextRoborevOwner}`;
}

export class RoborevMutationError extends Error {
  readonly operation: string;

  constructor(operation: string, cause: unknown) {
    super(cause instanceof Error ? cause.message : `${operation} failed`, {
      cause,
    });
    this.name = "RoborevMutationError";
    this.operation = operation;
  }
}

export class RoborevMutationBlocked extends Error {
  readonly key: string;
  readonly operation: string;
  readonly resolution = "applied" as const;

  constructor(key: string, operation: string) {
    super(`RoborevMutationBlocked: ${operation}`);
    this.name = "RoborevMutationBlocked";
    this.key = key;
    this.operation = operation;
  }
}

export class RoborevMutationNotApplied extends Error {
  readonly key: string;
  readonly operation: string;

  constructor(key: string, operation: string) {
    super(`RoborevMutationNotApplied: ${operation}`);
    this.name = "RoborevMutationNotApplied";
    this.key = key;
    this.operation = operation;
  }
}

export class RoborevMutationBlockedUnknown extends Error {
  readonly key: string;
  readonly operation: string;
  readonly reconciliationCause: unknown;

  constructor(
    key: string,
    operation: string,
    cause: unknown,
    reconciliationCause: unknown,
  ) {
    super(`RoborevMutationBlockedUnknown: ${operation}`, { cause });
    this.name = "RoborevMutationBlockedUnknown";
    this.key = key;
    this.operation = operation;
    this.reconciliationCause = reconciliationCause;
  }
}

export class RoborevMutationOutcomeUnknown extends Error {
  readonly key: string;
  readonly operation: string;
  readonly reconciliationCause: unknown;

  constructor(
    key: string,
    operation: string,
    cause: unknown,
    reconciliationCause: unknown,
  ) {
    super(`RoborevMutationOutcomeUnknown: ${operation}`, { cause });
    this.name = "RoborevMutationOutcomeUnknown";
    this.key = key;
    this.operation = operation;
    this.reconciliationCause = reconciliationCause;
  }
}

export class RoborevResponseError extends Error {
  readonly operation: string;

  constructor(operation: string, message: string, cause: unknown) {
    super(message, { cause });
    this.name = "RoborevResponseError";
    this.operation = operation;
  }
}

export function roborevMutationFailureMessage(
  fallback: string,
  failure: unknown,
): string {
  if (failure instanceof RoborevMutationBlocked) {
    return `The previous ${failure.operation} was applied. This action was not sent.`;
  }
  if (failure instanceof RoborevMutationBlockedUnknown) {
    return `Could not confirm whether the previous ${failure.operation} was applied. This action was not sent.`;
  }
  if (failure instanceof RoborevMutationOutcomeUnknown) {
    return `Could not confirm whether the ${failure.operation} was applied. Matching actions remain blocked until Roborev authority is available.`;
  }
  if (
    failure instanceof RoborevMutationError &&
    failure.cause instanceof RoborevHTTPError
  ) {
    const detail = failure.cause.detail?.trim();
    if (detail) return `${fallback}: ${detail}`;
  }
  return fallback;
}

export type MutationReconcileResult<A> =
  | { readonly found: true; readonly value: A }
  | { readonly found: false };

export interface RoborevMutationCommand<A> {
  readonly key: string;
  readonly operation: string;
  readonly mutation: (signal: AbortSignal) => Promise<A>;
  readonly reconcile: (
    acknowledged:
      | { readonly acknowledged: true; readonly value: A }
      | { readonly acknowledged: false },
    signal: AbortSignal,
  ) => Promise<MutationReconcileResult<A>>;
  readonly onAcknowledgedRefreshFailure?: (failure: unknown) => void;
}

export interface ConnectEventsOptions {
  readonly owner: string;
  readonly baseUrl: string;
  readonly fetch?: Fetch;
  readonly onInitialOpen: (signal: AbortSignal) => Promise<void>;
  readonly onOpen: () => void;
  readonly onEvent: (event: RoborevEvent) => void;
  readonly onEventReconcile?: (signal: AbortSignal) => Promise<void>;
  readonly onReconnect: (
    checkpoint: string | undefined,
    signal: AbortSignal,
  ) => Promise<void>;
  readonly onError: (failure: RoborevStreamError) => void;
}

export interface PanelRefreshOptions<A> {
  readonly read: (signal: AbortSignal) => Promise<A>;
  readonly onStart: () => void;
  readonly onSuccess: (value: A) => void;
  readonly onFailure: (failure: unknown) => void;
  readonly onSettled: () => void;
}

class LatestAbortMap {
  private readonly controllers = new Map<string, AbortController>();

  async run<A>(
    key: string,
    fn: (signal: AbortSignal) => Promise<A>,
  ): Promise<A> {
    this.controllers.get(key)?.abort();
    const controller = new AbortController();
    this.controllers.set(key, controller);
    try {
      return await fn(controller.signal);
    } finally {
      if (this.controllers.get(key) === controller) {
        this.controllers.delete(key);
      }
    }
  }

  abort(key: string): void {
    const controller = this.controllers.get(key);
    if (!controller) return;
    this.controllers.delete(key);
    controller.abort();
  }

  abortAll(): void {
    const active = Array.from(this.controllers.values());
    this.controllers.clear();
    for (const controller of active) controller.abort();
  }
}

function raceWithAbort<A>(
  promise: Promise<A>,
  signal: AbortSignal,
): Promise<A> {
  if (signal.aborted) return Promise.reject(abortError());
  return new Promise<A>((resolve, reject) => {
    const onAbort = () => reject(abortError());
    signal.addEventListener("abort", onAbort, { once: true });
    promise.then(
      (value) => {
        signal.removeEventListener("abort", onAbort);
        resolve(value);
      },
      (error: unknown) => {
        signal.removeEventListener("abort", onAbort);
        reject(error);
      },
    );
  });
}

interface MutationFence {
  readonly key: string;
  readonly operation: string;
  readonly cause: unknown;
  readonly reconcile: (
    signal: AbortSignal,
  ) => Promise<MutationReconcileResult<unknown>>;
}

export function createRoborevWorkflow() {
  const jobRequests = new LatestAbortMap();
  const reviewRequests = new LatestAbortMap();
  const logRequests = new LatestAbortMap();
  const eventControllers = new Map<string, AbortController>();
  const panelKeysByOwner = new Map<string, Set<string>>();
  const panelGenerations = new Map<string, number>();
  const panelActive = new Map<string, AbortController>();
  const panelPending = new Map<
    string,
    (signal: AbortSignal) => Promise<void>
  >();
  const mutationFences = new Map<string, MutationFence>();
  const disposeController = new AbortController();
  let disposed = false;
  let mutationTail: Promise<void> = Promise.resolve();

  function mutate<A>(submitted: RoborevMutationCommand<A>): Promise<A> {
    if (disposed) return Promise.reject(abortError());

    const run = async (): Promise<A> => {
      const signal = disposeController.signal;
      if (signal.aborted) throw abortError();

      const existingFence = mutationFences.get(submitted.key);
      if (existingFence !== undefined) {
        let resolved: MutationReconcileResult<unknown>;
        try {
          resolved = await raceWithAbort(
            existingFence.reconcile(signal),
            signal,
          );
        } catch (reconciliationCause) {
          if (signal.aborted) throw abortError();
          throw new RoborevMutationBlockedUnknown(
            existingFence.key,
            existingFence.operation,
            existingFence.cause,
            reconciliationCause,
          );
        }
        mutationFences.delete(submitted.key);
        if (resolved.found) {
          throw new RoborevMutationBlocked(
            existingFence.key,
            existingFence.operation,
          );
        }
      }

      let value: A;
      try {
        value = await raceWithAbort(submitted.mutation(signal), signal);
      } catch (cause) {
        // A response error comes from a read that got an HTTP answer, so no
        // write outcome is in doubt and no fence is needed.
        if (
          signal.aborted ||
          isAbortError(cause) ||
          cause instanceof RoborevHTTPError ||
          cause instanceof RoborevMutationError ||
          cause instanceof RoborevResponseError
        ) {
          throw cause;
        }
        const reconcileUnknown = (reconcileSignal: AbortSignal) =>
          submitted.reconcile({ acknowledged: false }, reconcileSignal);
        mutationFences.set(submitted.key, {
          key: submitted.key,
          operation: submitted.operation,
          cause,
          reconcile: reconcileUnknown,
        });
        let resolved: MutationReconcileResult<A>;
        try {
          resolved = await raceWithAbort(reconcileUnknown(signal), signal);
        } catch (reconciliationCause) {
          if (signal.aborted) throw abortError();
          throw new RoborevMutationOutcomeUnknown(
            submitted.key,
            submitted.operation,
            cause,
            reconciliationCause,
          );
        }
        mutationFences.delete(submitted.key);
        if (resolved.found) return resolved.value;
        throw new RoborevMutationNotApplied(submitted.key, submitted.operation);
      }

      try {
        await raceWithAbort(
          submitted.reconcile({ acknowledged: true, value }, signal),
          signal,
        );
      } catch (refreshFailure) {
        if (!signal.aborted) {
          submitted.onAcknowledgedRefreshFailure?.(refreshFailure);
        }
      }
      return value;
    };

    const result = mutationTail.then(run);
    mutationTail = result.then(
      () => undefined,
      () => undefined,
    );
    return result;
  }

  function panel<A>(
    owner: string,
    panelRun: string,
    options: PanelRefreshOptions<A>,
  ): void {
    const key = JSON.stringify([owner, panelRun]);
    let owned = panelKeysByOwner.get(owner);
    if (!owned) {
      owned = new Set<string>();
      panelKeysByOwner.set(owner, owned);
    }
    owned.add(key);

    const generation = (panelGenerations.get(key) ?? 0) + 1;
    panelGenerations.set(key, generation);
    options.onStart();

    const task = async (signal: AbortSignal): Promise<void> => {
      try {
        const value = await options.read(signal);
        if (panelGenerations.get(key) === generation) options.onSuccess(value);
      } catch (failure) {
        if (panelGenerations.get(key) === generation && !signal.aborted) {
          options.onFailure(failure);
        }
      } finally {
        if (panelGenerations.get(key) === generation) options.onSettled();
      }
    };

    if (panelActive.has(key)) {
      panelPending.set(key, task);
      return;
    }

    const controller = new AbortController();
    panelActive.set(key, controller);
    void (async () => {
      let current: ((signal: AbortSignal) => Promise<void>) | undefined = task;
      try {
        while (current !== undefined && !controller.signal.aborted) {
          await current(controller.signal);
          current = panelPending.get(key);
          panelPending.delete(key);
        }
      } finally {
        if (panelActive.get(key) === controller) panelActive.delete(key);
      }
    })();
  }

  function connectEvents(options: ConnectEventsOptions): void {
    disconnectEvents(options.owner);
    const controller = new AbortController();
    const signal = controller.signal;
    eventControllers.set(options.owner, controller);

    let reconcileNeeded = false;
    let reconcileRunning = false;
    const triggerReconcile = () => {
      if (!options.onEventReconcile || signal.aborted) return;
      reconcileNeeded = true;
      if (reconcileRunning) return;
      reconcileRunning = true;
      void (async () => {
        try {
          while (reconcileNeeded && !signal.aborted) {
            reconcileNeeded = false;
            let retryAttempt = 0;
            for (;;) {
              try {
                await options.onEventReconcile!(signal);
                break;
              } catch (cause) {
                if (signal.aborted) return;
                if (!(cause instanceof RoborevStreamError && cause.retryable)) {
                  break;
                }
                try {
                  await sleepAbortable(
                    reconnectDelayMs(retryAttempt++),
                    signal,
                  );
                } catch {
                  return;
                }
              }
            }
          }
        } finally {
          reconcileRunning = false;
        }
      })();
    };

    void (async () => {
      let attempt = 0;
      let backoffAttempt = 0;
      let checkpoint: string | undefined;
      while (!signal.aborted) {
        const currentAttempt = attempt;
        attempt += 1;
        try {
          for await (const item of roborevEventStream(options.baseUrl, {
            signal,
            ...(options.fetch !== undefined && { fetch: options.fetch }),
          })) {
            if (signal.aborted) return;
            if (item.kind === "opened") {
              if (currentAttempt === 0) {
                await options.onInitialOpen(signal);
              } else {
                await options.onReconnect(checkpoint, signal);
              }
              if (signal.aborted) return;
              options.onOpen();
            } else {
              // An open that closes at once is not a recovery; only a
              // delivered event resets the reconnect backoff.
              backoffAttempt = 0;
              options.onEvent(item.event);
              checkpoint = item.event.ts;
              triggerReconcile();
            }
          }
        } catch (cause) {
          if (signal.aborted || isAbortError(cause)) return;
          const failure =
            cause instanceof RoborevStreamError
              ? cause
              : new RoborevStreamError("read Roborev event stream", {
                  retryable: true,
                  cause,
                });
          options.onError(failure);
          if (!failure.retryable) return;
          try {
            await sleepAbortable(reconnectDelayMs(backoffAttempt++), signal);
          } catch {
            return;
          }
        }
      }
    })();
  }

  function disconnectEvents(owner: string): void {
    const controller = eventControllers.get(owner);
    if (!controller) return;
    eventControllers.delete(owner);
    controller.abort();
  }

  function stopOwnerPanels(owner: string): void {
    const owned = panelKeysByOwner.get(owner);
    if (!owned) return;
    panelKeysByOwner.delete(owner);
    for (const key of owned) {
      panelGenerations.delete(key);
      panelPending.delete(key);
      const controller = panelActive.get(key);
      if (controller) {
        panelActive.delete(key);
        controller.abort();
      }
    }
  }

  function stop(owner: string): void {
    stopOwnerPanels(owner);
    jobRequests.abort(owner);
    reviewRequests.abort(owner);
    logRequests.abort(owner);
    disconnectEvents(owner);
  }

  function dispose(): void {
    if (disposed) return;
    disposed = true;
    disposeController.abort();
    for (const owner of Array.from(panelKeysByOwner.keys())) {
      stopOwnerPanels(owner);
    }
    jobRequests.abortAll();
    reviewRequests.abortAll();
    logRequests.abortAll();
    for (const owner of Array.from(eventControllers.keys())) {
      disconnectEvents(owner);
    }
  }

  return {
    jobs: <A>(owner: string, fn: (signal: AbortSignal) => Promise<A>) =>
      jobRequests.run(owner, fn),
    stopJobs: (owner: string) => jobRequests.abort(owner),
    review: <A>(owner: string, fn: (signal: AbortSignal) => Promise<A>) =>
      reviewRequests.run(owner, fn),
    stopReview: (owner: string) => reviewRequests.abort(owner),
    log: <A>(owner: string, fn: (signal: AbortSignal) => Promise<A>) =>
      logRequests.run(owner, fn),
    stopLog: (owner: string) => logRequests.abort(owner),
    panel,
    connectEvents,
    disconnectEvents,
    mutate,
    stop,
    dispose,
  };
}

export type RoborevWorkflow = ReturnType<typeof createRoborevWorkflow>;
