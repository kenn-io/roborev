import { Effect, Fiber } from "effect";
import { TestClock } from "effect/testing";
import { afterEach, describe, expect, it, vi } from "@effect/vitest";

import type { OwnedAppRuntime } from "../../runtime/runtime";
import { makeTestAppRuntime } from "../../testing/runtime";
import { createDaemonStore } from "./daemon.svelte";

let runtime: OwnedAppRuntime | undefined;

afterEach(async () => {
  if (runtime !== undefined) {
    await Effect.runPromise(runtime.disposeEffect);
  }
  runtime = undefined;
});

describe("native daemon store", () => {
  it("can begin provisionally available without recording a successful status", () => {
    runtime = makeTestAppRuntime();
    const store = createDaemonStore({
      getStatus: vi.fn(),
      runtime,
      initiallyAvailable: true,
    });

    expect(store.isAvailable()).toBe(true);
    expect(store.getWasEverAvailable()).toBe(false);
  });

  it("revokes provisional availability when the first status request fails", async () => {
    runtime = makeTestAppRuntime();
    const store = createDaemonStore({
      getStatus: vi.fn().mockRejectedValue(new TypeError("offline")),
      runtime,
      initiallyAvailable: true,
    });

    store.checkHealth();

    await vi.waitFor(() => expect(store.isAvailable()).toBe(false));
    expect(store.getWasEverAvailable()).toBe(false);
  });

  it("publishes direct daemon status as one authority", async () => {
    runtime = makeTestAppRuntime();
    const get = vi.fn().mockResolvedValue({
      active_workers: 1,
      canceled_jobs: 2,
      completed_jobs: 3,
      failed_jobs: 4,
      max_workers: 5,
      queued_jobs: 6,
      running_jobs: 7,
      version: "test-version",
    });
    const store = createDaemonStore({ getStatus: get, runtime });

    store.checkHealth();

    await vi.waitFor(() => expect(store.isAvailable()).toBe(true));
    expect(store.getVersion()).toBe("test-version");
    expect(store.getEndpoint()).toBe(window.location.origin);
    expect(store.getQueuedJobs()).toBe(6);
    expect(store.getRunningJobs()).toBe(7);
    expect(store.getCompletedJobs()).toBe(3);
    expect(store.getFailedJobs()).toBe(4);
    expect(store.getCanceledJobs()).toBe(2);
    expect(store.getActiveWorkers()).toBe(1);
    expect(store.getMaxWorkers()).toBe(5);
    expect(store.getWasEverAvailable()).toBe(true);
  });

  it("clears stale counts when the daemon becomes unavailable", async () => {
    runtime = makeTestAppRuntime();
    const get = vi
      .fn()
      .mockResolvedValueOnce({
        active_workers: 1,
        canceled_jobs: 2,
        completed_jobs: 3,
        failed_jobs: 4,
        max_workers: 5,
        queued_jobs: 6,
        running_jobs: 7,
        version: "test-version",
      })
      .mockRejectedValueOnce(new TypeError("offline"));
    const store = createDaemonStore({ getStatus: get, runtime });

    store.checkHealth();
    await vi.waitFor(() => expect(store.isAvailable()).toBe(true));
    store.checkHealth();
    await vi.waitFor(() => expect(store.isAvailable()).toBe(false));

    expect(store.getQueuedJobs()).toBe(0);
    expect(store.getRunningJobs()).toBe(0);
    expect(store.getActiveWorkers()).toBe(0);
    expect(store.getWasEverAvailable()).toBe(true);
  });

  it("does not publish an older failure over a newer successful status", async () => {
    runtime = makeTestAppRuntime();
    let rejectOld: ((error: Error) => void) | undefined;
    const get = vi
      .fn()
      .mockImplementationOnce(
        () =>
          new Promise((_resolve, reject) => {
            rejectOld = reject;
          }),
      )
      .mockResolvedValueOnce({
        active_workers: 1,
        canceled_jobs: 0,
        completed_jobs: 8,
        failed_jobs: 0,
        max_workers: 2,
        queued_jobs: 3,
        running_jobs: 1,
        version: "newer",
      });
    const store = createDaemonStore({ getStatus: get, runtime });

    store.checkHealth();
    store.loadStatus();
    await vi.waitFor(() => expect(store.getVersion()).toBe("newer"));
    rejectOld?.(new TypeError("late offline result"));
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(store.isAvailable()).toBe(true);
    expect(store.getQueuedJobs()).toBe(3);
  });

  it.effect("retries after one second while unavailable", () =>
    Effect.gen(function* () {
      const get = vi.fn().mockRejectedValue(new TypeError("offline"));
      const testRuntime = makeTestAppRuntime();
      const store = createDaemonStore({
        getStatus: get,
        runtime: testRuntime,
      });
      const polling = yield* Effect.forkChild(store.pollingEffect);

      yield* Effect.yieldNow;
      expect(get).toHaveBeenCalledTimes(1);
      yield* TestClock.adjust("999 millis");
      expect(get).toHaveBeenCalledTimes(1);
      yield* TestClock.adjust("1 millis");
      expect(get).toHaveBeenCalledTimes(2);

      yield* Fiber.interrupt(polling);
      yield* testRuntime.disposeEffect;
    }),
  );
});

describe("database upgrade", () => {
  it("remembers availability after an upgrade response and a later failure", async () => {
    runtime = makeTestAppRuntime();
    const get = vi
      .fn()
      .mockRejectedValueOnce(
        new Response(null, { status: 503, headers: { "Retry-After": "5" } }),
      )
      .mockRejectedValueOnce(new TypeError("offline"));
    const store = createDaemonStore({ getStatus: get, runtime });

    store.checkHealth();
    await vi.waitFor(() => expect(store.isUpgrading()).toBe(true));
    store.checkHealth();
    await vi.waitFor(() => expect(store.isAvailable()).toBe(false));
    expect(store.getWasEverAvailable()).toBe(true);
  });

  it("keeps reads available during upgrade and clears the notice after promotion", async () => {
    runtime = makeTestAppRuntime();
    const get = vi
      .fn()
      .mockResolvedValueOnce({
        database_upgrading: true,
        queued_jobs: 0,
        running_jobs: 0,
        completed_jobs: 1,
        failed_jobs: 0,
        canceled_jobs: 0,
        active_workers: 0,
        max_workers: 0,
      })
      .mockRejectedValueOnce(
        new Response(null, { status: 503, headers: { "Retry-After": "5" } }),
      )
      .mockResolvedValueOnce({
        active_workers: 0,
        canceled_jobs: 0,
        completed_jobs: 1,
        failed_jobs: 0,
        max_workers: 1,
        queued_jobs: 0,
        running_jobs: 0,
        version: "test",
      });
    const store = createDaemonStore({ getStatus: get, runtime });
    store.checkHealth();
    await vi.waitFor(() => expect(store.isUpgrading()).toBe(true));
    expect(store.isAvailable()).toBe(true);
    store.checkHealth();
    await vi.waitFor(() => expect(get).toHaveBeenCalledTimes(2));
    await vi.waitFor(() => expect(store.isLoading()).toBe(false));
    expect(store.isUpgrading()).toBe(true);
    expect(store.isAvailable()).toBe(true);
    store.checkHealth();
    await vi.waitFor(() => expect(store.isUpgrading()).toBe(false));
  });
});
