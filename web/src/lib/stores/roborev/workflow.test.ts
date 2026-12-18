import { afterEach, describe, expect, it, vi } from "vitest";
import {
  createRoborevWorkflow,
  RoborevMutationBlocked,
  RoborevMutationBlockedUnknown,
  RoborevMutationError,
  RoborevMutationOutcomeUnknown,
  roborevMutationFailureMessage,
} from "./workflow";

afterEach(() => {
  vi.useRealTimers();
});

describe("Roborev workflow", () => {
  it("describes whether a fenced Roborev action was sent", () => {
    expect(
      roborevMutationFailureMessage(
        "Failed to add comment",
        new RoborevMutationBlocked("review:42", "add Roborev comment"),
      ),
    ).toBe(
      "The previous add Roborev comment was applied. This action was not sent.",
    );
    expect(
      roborevMutationFailureMessage(
        "Failed to add comment",
        new RoborevMutationOutcomeUnknown(
          "review:42",
          "add Roborev comment",
          new Error("response lost"),
          new Error("authority unavailable"),
        ),
      ),
    ).toBe(
      "Could not confirm whether the add Roborev comment was applied. Matching actions remain blocked until Roborev authority is available.",
    );
  });

  it("runs accepted Roborev mutations once in submission order", async () => {
    const workflow = createRoborevWorkflow();
    const firstStarted = Promise.withResolvers<void>();
    const releaseFirst = Promise.withResolvers<void>();
    const observed: string[] = [];

    const first = workflow.mutate({
      key: "job:1",
      operation: "cancel Roborev job",
      mutation: async () => {
        firstStarted.resolve();
        observed.push("cancel");
        await releaseFirst.promise;
      },
      reconcile: async () => ({ found: true, value: undefined }),
    });
    await firstStarted.promise;

    const second = workflow.mutate({
      key: "job:2",
      operation: "rerun Roborev job",
      mutation: async () => {
        observed.push("rerun");
      },
      reconcile: async () => ({ found: true, value: undefined }),
    });
    await Promise.resolve();

    expect(observed).toEqual(["cancel"]);
    releaseFirst.resolve();
    await Promise.all([first, second]);
    expect(observed).toEqual(["cancel", "rerun"]);
    workflow.dispose();
  });

  it("does not replay a failed Roborev mutation", async () => {
    const workflow = createRoborevWorkflow();
    let attempts = 0;

    await expect(
      workflow.mutate({
        key: "job:1",
        operation: "cancel Roborev job",
        mutation: async () => {
          attempts += 1;
          throw new RoborevMutationError("cancel Roborev job", "rejected");
        },
        reconcile: async () => ({ found: true, value: undefined }),
      }),
    ).rejects.toBeInstanceOf(RoborevMutationError);
    expect(attempts).toBe(1);
    workflow.dispose();
  });

  it("keeps an acknowledged mutation successful when its authority refresh fails", async () => {
    const workflow = createRoborevWorkflow();
    let refreshFailures = 0;

    const result = await workflow.mutate({
      key: "review:42",
      operation: "add Roborev comment",
      mutation: async () => "accepted",
      reconcile: async () => {
        throw new Error("refresh unavailable");
      },
      onAcknowledgedRefreshFailure: () => {
        refreshFailures += 1;
      },
    });

    expect(result).toBe("accepted");
    expect(refreshFailures).toBe(1);
    workflow.dispose();
  });

  it("reconciles a retained uncertain mutation before accepting another write for its target", async () => {
    const workflow = createRoborevWorkflow();
    let originalAttempts = 0;
    let replacementAttempts = 0;
    let authorityAvailable = false;

    await expect(
      workflow.mutate({
        key: "review:42",
        operation: "add Roborev comment",
        mutation: async () => {
          originalAttempts += 1;
          throw new TypeError("response lost");
        },
        reconcile: async () => {
          if (!authorityAvailable) throw new Error("authority unavailable");
          return { found: false };
        },
      }),
    ).rejects.toBeInstanceOf(RoborevMutationOutcomeUnknown);
    expect(originalAttempts).toBe(1);

    authorityAvailable = true;
    const replacement = await workflow.mutate({
      key: "review:42",
      operation: "add Roborev comment",
      mutation: async () => {
        replacementAttempts += 1;
        return "replacement";
      },
      reconcile: async () => ({ found: true, value: "replacement" }),
    });

    expect(replacement).toBe("replacement");
    expect(originalAttempts).toBe(1);
    expect(replacementAttempts).toBe(1);
    workflow.dispose();
  });

  it("distinguishes an original uncertain mutation from a later blocked action", async () => {
    const workflow = createRoborevWorkflow();

    await expect(
      workflow.mutate({
        key: "review:42",
        operation: "add Roborev comment",
        mutation: async () => {
          throw new TypeError("response lost");
        },
        reconcile: async () => {
          throw new Error("authority unavailable");
        },
      }),
    ).rejects.toBeInstanceOf(RoborevMutationOutcomeUnknown);

    await expect(
      workflow.mutate({
        key: "review:42",
        operation: "add Roborev comment",
        mutation: async () => "replacement",
        reconcile: async () => ({ found: true, value: "replacement" }),
      }),
    ).rejects.toBeInstanceOf(RoborevMutationBlockedUnknown);
    workflow.dispose();
  });

  it("opens the replacement event stream before reconciling a reconnect", async () => {
    vi.useFakeTimers();
    let fetchCount = 0;
    let fetchCountAtReconnect = 0;
    const firstFetch = Promise.withResolvers<void>();
    const firstError = Promise.withResolvers<void>();
    const reconnected = Promise.withResolvers<void>();
    const workflow = createRoborevWorkflow();

    workflow.connectEvents({
      owner: "reconnect-owner",
      baseUrl: "http://roborev.test",
      fetch: async () => {
        fetchCount += 1;
        if (fetchCount === 1) {
          firstFetch.resolve();
          return new Response("");
        }
        return new Response(new ReadableStream<Uint8Array>());
      },
      onInitialOpen: async () => {},
      onOpen: () => {},
      onEvent: () => {},
      onReconnect: async () => {
        fetchCountAtReconnect = fetchCount;
        reconnected.resolve();
      },
      onError: () => firstError.resolve(),
    });

    await firstFetch.promise;
    await firstError.promise;
    await vi.advanceTimersByTimeAsync(500);
    await reconnected.promise;

    expect(fetchCountAtReconnect).toBe(2);
    workflow.disconnectEvents("reconnect-owner");
  });

  it("aborts an older latest-wins request for the same owner without affecting others", async () => {
    const workflow = createRoborevWorkflow();
    const signals: AbortSignal[] = [];

    const first = workflow.jobs("owner-a", (signal) => {
      signals.push(signal);
      return new Promise<string>(() => {});
    });
    const other = workflow.jobs("owner-b", (signal) => {
      signals.push(signal);
      return Promise.resolve("b");
    });
    const second = workflow.jobs("owner-a", (signal) => {
      signals.push(signal);
      return Promise.resolve("a2");
    });

    void first;
    expect(await second).toBe("a2");
    expect(await other).toBe("b");
    expect(signals[0]?.aborted).toBe(true);
    expect(signals[1]?.aborted).toBe(false);
    expect(signals[2]?.aborted).toBe(false);
    workflow.dispose();
  });

  it("stops active and pending panel refreshes for only the released owner", async () => {
    const workflow = createRoborevWorkflow();
    const firstStarted = Promise.withResolvers<void>();
    const releaseFirst = Promise.withResolvers<void>();
    const otherStarted = Promise.withResolvers<void>();
    const releaseOther = Promise.withResolvers<void>();
    const published: string[] = [];
    const panelOptions = (read: (signal: AbortSignal) => Promise<string>) => ({
      read,
      onStart: () => {},
      onSuccess: (value: string) => published.push(value),
      onFailure: () => {},
      onSettled: () => {},
    });

    workflow.panel(
      "released-owner",
      "panel-1",
      panelOptions(async () => {
        firstStarted.resolve();
        await releaseFirst.promise;
        return "released-active";
      }),
    );
    await firstStarted.promise;
    workflow.panel(
      "released-owner",
      "panel-1",
      panelOptions(async () => "released-pending"),
    );
    workflow.panel(
      "other-owner",
      "panel-2",
      panelOptions(async () => {
        otherStarted.resolve();
        await releaseOther.promise;
        return "other";
      }),
    );
    await otherStarted.promise;

    workflow.stop("released-owner");
    releaseFirst.resolve();
    releaseOther.resolve();
    await vi.waitFor(() => expect(published).toEqual(["other"]));
    workflow.dispose();
  });
});
