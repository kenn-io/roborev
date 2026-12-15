import { Effect, Fiber } from "effect";
import { TestClock } from "effect/testing";
import { afterEach, describe, expect, it, vi } from "@effect/vitest";

import { NetworkRequestError } from "../../api/effect-errors";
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

  it.each([
    [
      "an HTTP error",
      new Response(JSON.stringify({ detail: "database locked" }), {
        status: 500,
        headers: { "Content-Type": "application/json" },
      }),
      { code: 500, unreachable: false, message: "database locked" },
    ],
    [
      "no answer",
      new NetworkRequestError(new TypeError("fetch failed")),
      { unreachable: true, message: "fetch failed" },
    ],
  ])("records why the status request failed: %s", async (_, error, want) => {
    runtime = makeTestAppRuntime();
    const store = createDaemonStore({
      getStatus: vi.fn().mockRejectedValue(error),
      runtime,
    });

    store.checkHealth();

    await vi.waitFor(() => expect(store.getLoadFailure()).toEqual(want));
  });

  it("publishes direct daemon status as one authority", async () => {
    runtime = makeTestAppRuntime();
    const get = vi.fn().mockResolvedValue({
      review_agents_available: false,
      automatic_review_agents_available: true,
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
    expect(store.getReviewAgentsAvailable()).toBe(false);
    expect(store.getAutomaticReviewAgentsAvailable()).toBe(true);
    expect(store.getVersion()).toBe("test-version");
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

  it.effect("defers a hidden tab's poll until it becomes visible", () =>
    Effect.gen(function* () {
      const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(false);
      const get = vi.fn().mockRejectedValue(new TypeError("offline"));
      const testRuntime = makeTestAppRuntime();
      const store = createDaemonStore({ getStatus: get, runtime: testRuntime });
      const polling = yield* Effect.forkChild(store.pollingEffect);
      try {
        yield* Effect.yieldNow;
        expect(get).toHaveBeenCalledTimes(1);
        hidden.mockReturnValue(true);
        yield* TestClock.adjust("1 minute");
        expect(get).toHaveBeenCalledTimes(1);
        hidden.mockReturnValue(false);
        document.dispatchEvent(new Event("visibilitychange"));
        yield* Effect.yieldNow;
        expect(get).toHaveBeenCalledTimes(2);
      } finally {
        hidden.mockRestore();
        yield* Fiber.interrupt(polling);
        yield* testRuntime.disposeEffect;
      }
    }),
  );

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

  it("keeps an unknown sign-in apart from a signed-out agent", async () => {
    runtime = makeTestAppRuntime();
    const store = createDaemonStore({
      getStatus: vi.fn().mockResolvedValue({
        review_agents_available: false,
        automatic_review_agents_available: false,
        review_agent_sign_in: "claude-code's sign-in couldn't be checked.",
        review_agent_sign_in_unknown: true,
        automatic_review_agent_sign_in:
          "claude-code isn't signed in. Run `claude auth login`.",
        queued_jobs: 0,
        running_jobs: 0,
        completed_jobs: 0,
        failed_jobs: 0,
        canceled_jobs: 0,
        active_workers: 0,
        max_workers: 1,
      }),
      runtime,
    });

    store.checkHealth();

    await vi.waitFor(() => expect(store.isAvailable()).toBe(true));
    expect(store.getReviewAgentSignInUnknown()).toBe(true);
    expect(store.getAutomaticReviewAgentSignInUnknown()).toBe(false);
  });

  it.effect("refreshes after one second while the first agent check runs", () =>
    Effect.gen(function* () {
      const status = (checking: boolean) => ({
        review_agents_available: !checking,
        automatic_review_agents_available: !checking,
        review_agents_checking: checking,
        queued_jobs: 0,
        running_jobs: 0,
        completed_jobs: 0,
        failed_jobs: 0,
        canceled_jobs: 0,
        active_workers: 0,
        max_workers: 1,
      });
      const get = vi
        .fn()
        .mockResolvedValueOnce(status(true))
        .mockResolvedValue(status(false));
      const testRuntime = makeTestAppRuntime();
      const store = createDaemonStore({
        getStatus: get,
        runtime: testRuntime,
      });
      const polling = yield* Effect.forkChild(store.pollingEffect);

      yield* Effect.promise(() =>
        vi.waitFor(() => expect(store.getReviewAgentsChecking()).toBe(true)),
      );
      expect(get).toHaveBeenCalledTimes(1);
      yield* TestClock.adjust("1 second");
      yield* Effect.promise(() =>
        vi.waitFor(() => expect(store.getReviewAgentsChecking()).toBe(false)),
      );
      expect(get).toHaveBeenCalledTimes(2);

      yield* Fiber.interrupt(polling);
      yield* testRuntime.disposeEffect;
    }),
  );

  describe("recheckAgents", () => {
    const status = (agents: boolean) => ({
      review_agents_available: agents,
      automatic_review_agents_available: agents,
      active_workers: 0,
      canceled_jobs: 0,
      completed_jobs: 0,
      failed_jobs: 0,
      max_workers: 1,
      queued_jobs: 0,
      running_jobs: 0,
      version: "v",
    });

    it("posts once, reads and applies status after it, and returns true on success", async () => {
      runtime = makeTestAppRuntime();
      const order: string[] = [];
      const post = vi.fn(async () => {
        order.push("post");
        return {
          review_agents_available: true,
          automatic_review_agents_available: true,
        };
      });
      const get = vi.fn(async () => {
        order.push("get");
        return status(true);
      });
      const store = createDaemonStore({
        getStatus: get as never,
        recheckAgents: post as never,
        runtime,
      });

      const first = store.recheckAgents();
      const second = store.recheckAgents();
      expect(store.isRechecking()).toBe(true);
      expect(await first).toBe(true);
      await second;

      expect(post).toHaveBeenCalledTimes(1);
      expect(order).toEqual(["post", "get"]);
      expect(store.isRechecking()).toBe(false);
      expect(store.getReviewAgentsAvailable()).toBe(true);
      expect(store.getVersion()).toBe("v");
    });

    it.each([false, true])(
      "returns false on failure and applies availability %s from status",
      async (available) => {
        runtime = makeTestAppRuntime();
        const post = vi.fn().mockRejectedValue(new TypeError("offline"));
        const get = vi.fn(async () => status(available));
        const store = createDaemonStore({
          getStatus: get as never,
          recheckAgents: post as never,
          runtime,
        });

        expect(await store.recheckAgents()).toBe(false);
        expect(get).toHaveBeenCalledTimes(1);
        expect(store.isRechecking()).toBe(false);
        expect(store.getReviewAgentsAvailable()).toBe(available);
      },
    );
  });

  describe("readStatus", () => {
    it("settles when a newer read supersedes it", async () => {
      runtime = makeTestAppRuntime();
      let resolveOld: ((value: unknown) => void) | undefined;
      const fresh = {
        review_agents_available: true,
        automatic_review_agents_available: true,
        active_workers: 0,
        canceled_jobs: 0,
        completed_jobs: 0,
        failed_jobs: 0,
        max_workers: 1,
        queued_jobs: 0,
        running_jobs: 0,
        version: "new",
      };
      const get = vi
        .fn()
        .mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              resolveOld = resolve;
            }),
        )
        .mockResolvedValueOnce(fresh);
      const store = createDaemonStore({ getStatus: get, runtime });

      const old = store.readStatus();
      store.loadStatus();
      await vi.waitFor(() => expect(store.getVersion()).toBe("new"));
      resolveOld?.({ ...fresh, version: "old" });
      await old;

      expect(store.getVersion()).toBe("new");
    });

    it("settles when the status request fails", async () => {
      runtime = makeTestAppRuntime();
      const store = createDaemonStore({
        getStatus: vi.fn().mockRejectedValue(new TypeError("offline")),
        runtime,
        initiallyAvailable: true,
      });

      await store.readStatus();

      expect(store.isAvailable()).toBe(false);
    });

    it("settles at the five second timeout", async () => {
      vi.useFakeTimers();
      try {
        runtime = makeTestAppRuntime();
        const store = createDaemonStore({
          getStatus: vi.fn(() => new Promise(() => {})) as never,
          runtime,
          initiallyAvailable: true,
        });
        let settled = false;
        void store.readStatus().then(() => {
          settled = true;
        });

        await vi.advanceTimersByTimeAsync(4_999);
        expect(settled).toBe(false);
        await vi.advanceTimersByTimeAsync(2);
        expect(settled).toBe(true);
        expect(store.isAvailable()).toBe(false);
      } finally {
        vi.useRealTimers();
      }
    });
  });
});
