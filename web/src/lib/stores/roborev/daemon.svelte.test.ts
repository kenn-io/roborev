import { afterEach, describe, expect, it, vi } from "vitest";

import { NetworkRequestError } from "../../api/client";
import { createDaemonStore } from "./daemon.svelte";

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("native daemon store", () => {
  it("can begin provisionally available without recording a successful status", () => {
    const store = createDaemonStore({
      getStatus: vi.fn(),
      initiallyAvailable: true,
    });

    expect(store.isAvailable()).toBe(true);
    expect(store.getWasEverAvailable()).toBe(false);
  });

  it("revokes provisional availability when the first status request fails", async () => {
    const store = createDaemonStore({
      getStatus: vi.fn().mockRejectedValue(new TypeError("offline")),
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
    const store = createDaemonStore({
      getStatus: vi.fn().mockRejectedValue(error),
    });

    store.checkHealth();

    await vi.waitFor(() => expect(store.getLoadFailure()).toEqual(want));
  });

  it("publishes direct daemon status as one authority", async () => {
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
    const store = createDaemonStore({ getStatus: get });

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
    const store = createDaemonStore({ getStatus: get });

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
    const store = createDaemonStore({ getStatus: get });

    store.checkHealth();
    store.loadStatus();
    await vi.waitFor(() => expect(store.getVersion()).toBe("newer"));
    rejectOld?.(new TypeError("late offline result"));
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(store.isAvailable()).toBe(true);
    expect(store.getQueuedJobs()).toBe(3);
  });

  it("defers a hidden tab's poll until it becomes visible", async () => {
    vi.useFakeTimers();
    const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    const get = vi.fn().mockRejectedValue(new TypeError("offline"));
    const store = createDaemonStore({ getStatus: get });
    const stop = store.startPolling();
    try {
      await vi.advanceTimersByTimeAsync(0);
      expect(get).toHaveBeenCalledTimes(1);
      hidden.mockReturnValue(true);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(get).toHaveBeenCalledTimes(1);
      hidden.mockReturnValue(false);
      document.dispatchEvent(new Event("visibilitychange"));
      await vi.advanceTimersByTimeAsync(0);
      expect(get).toHaveBeenCalledTimes(2);
    } finally {
      stop();
    }
  });

  it("retries after one second while unavailable", async () => {
    vi.useFakeTimers();
    const get = vi.fn().mockRejectedValue(new TypeError("offline"));
    const store = createDaemonStore({ getStatus: get });
    const stop = store.startPolling();
    try {
      await vi.advanceTimersByTimeAsync(0);
      expect(get).toHaveBeenCalledTimes(1);
      await vi.advanceTimersByTimeAsync(999);
      expect(get).toHaveBeenCalledTimes(1);
      await vi.advanceTimersByTimeAsync(1);
      expect(get).toHaveBeenCalledTimes(2);
    } finally {
      stop();
    }
  });

  it("refreshes after one second while the first agent check runs", async () => {
    vi.useFakeTimers();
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
    const store = createDaemonStore({ getStatus: get });
    const stop = store.startPolling();
    try {
      await vi.advanceTimersByTimeAsync(0);
      expect(store.getReviewAgentsChecking()).toBe(true);
      expect(get).toHaveBeenCalledTimes(1);
      await vi.advanceTimersByTimeAsync(1_000);
      expect(store.getReviewAgentsChecking()).toBe(false);
      expect(get).toHaveBeenCalledTimes(2);
    } finally {
      stop();
    }
  });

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
        const post = vi.fn().mockRejectedValue(new TypeError("offline"));
        const get = vi.fn(async () => status(available));
        const store = createDaemonStore({
          getStatus: get as never,
          recheckAgents: post as never,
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
      const store = createDaemonStore({ getStatus: get });

      const old = store.readStatus();
      store.loadStatus();
      await vi.waitFor(() => expect(store.getVersion()).toBe("new"));
      resolveOld?.({ ...fresh, version: "old" });
      await old;

      expect(store.getVersion()).toBe("new");
    });

    it("settles when the status request fails", async () => {
      const store = createDaemonStore({
        getStatus: vi.fn().mockRejectedValue(new TypeError("offline")),
        initiallyAvailable: true,
      });

      await store.readStatus();

      expect(store.isAvailable()).toBe(false);
    });

    it("settles at the five second timeout", async () => {
      vi.useFakeTimers();
      const store = createDaemonStore({
        getStatus: vi.fn(() => new Promise(() => {})) as never,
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
    });
  });
});
