import { Effect } from "effect";
import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { makeAppRuntime } from "../../runtime/runtime";
import { createReviewStore } from "./review.svelte";

it("keeps a failed queued comment when another job is selected", async () => {
  const runtime = makeAppRuntime();
  const close = Promise.withResolvers<{ success: boolean }>();
  const oldComment = { id: 1, responder: "web", response: "LGTM" };
  const api = {
    getReview: vi.fn(({ job_id }) => Promise.resolve({ job_id, closed: true })),
    getReviewProjection: vi.fn(({ job_id }) =>
      Promise.resolve({ responses: job_id === 1 ? [oldComment] : [] }),
    ),
    listJobs: vi.fn(() => Promise.resolve({ jobs: [] })),
    closeReview: vi.fn(() => close.promise),
    addComment: vi.fn(() => Promise.reject(new TypeError("connection lost"))),
  };
  const success = vi.fn();
  const failure = vi.fn();
  const store = createReviewStore({
    api: api as never,
    runtime,
    owner: "queued-comment-switch",
  });
  try {
    store.setSelectedJobId(1);
    store.loadReview(1);
    await vi.waitFor(() => expect(store.getResponses()).toEqual([oldComment]));
    store.closeReview(1);
    await vi.waitFor(() => expect(api.closeReview).toHaveBeenCalledOnce());
    store.addComment(1, "LGTM", { onSuccess: success, onFailure: failure });
    store.setSelectedJobId(2);
    store.loadReview(2);
    await vi.waitFor(() => expect(store.isLoading()).toBe(false));
    close.resolve({ success: true });
    await vi.waitFor(() => expect(api.addComment).toHaveBeenCalledOnce());
    await vi.waitFor(() =>
      expect(
        success.mock.calls.length + failure.mock.calls.length,
      ).toBeGreaterThan(0),
    );
    expect(success).not.toHaveBeenCalled();
    expect(failure).toHaveBeenCalledOnce();
  } finally {
    close.resolve({ success: true });
    await Effect.runPromise(runtime.disposeEffect);
  }
});

describe("copyOutput with the Clipboard API blocked", () => {
  const output = "## Findings\n\n- one synthetic finding";
  const originalExecCommand = Object.getOwnPropertyDescriptor(
    document,
    "execCommand",
  );
  let copied: string | undefined;
  const execCommand = vi.fn<(command: string) => boolean>();

  beforeEach(() => {
    copied = undefined;
    execCommand.mockReset().mockImplementation(() => {
      copied = document.querySelector("textarea")?.value;
      return true;
    });
    Object.defineProperty(document, "execCommand", {
      configurable: true,
      value: execCommand,
    });
    vi.spyOn(navigator.clipboard, "writeText").mockRejectedValue(
      new DOMException("denied", "NotAllowedError"),
    );
  });

  afterEach(() => {
    vi.restoreAllMocks();
    if (originalExecCommand)
      Object.defineProperty(document, "execCommand", originalExecCommand);
    else Reflect.deleteProperty(document, "execCommand");
  });

  async function withStore(
    run: (
      store: ReturnType<typeof createReviewStore>,
      onError: ReturnType<typeof vi.fn<(msg: string) => void>>,
    ) => Promise<void>,
  ): Promise<void> {
    const runtime = makeAppRuntime();
    const api = {
      getReview: vi.fn(({ job_id }) => Promise.resolve({ job_id, output })),
      getReviewProjection: vi.fn(() => Promise.resolve({ responses: [] })),
      listJobs: vi.fn(() => Promise.resolve({ jobs: [] })),
    };
    const onError = vi.fn<(msg: string) => void>();
    const store = createReviewStore({
      api: api as never,
      runtime,
      owner: "copy-output",
      onError,
    });
    try {
      await run(store, onError);
    } finally {
      await Effect.runPromise(runtime.disposeEffect);
    }
  }

  async function load(store: ReturnType<typeof createReviewStore>) {
    store.setSelectedJobId(1);
    store.loadReview(1);
    await vi.waitFor(() => expect(store.getOutput()).toBe(output));
  }

  it("copies the review output through the fallback", () =>
    withStore(async (store, onError) => {
      await load(store);
      store.copyOutput();
      await vi.waitFor(() => expect(execCommand).toHaveBeenCalledWith("copy"));
      expect(copied).toBe(output);
      expect(onError).not.toHaveBeenCalled();
    }));

  it("reports a copy that neither method can make", () =>
    withStore(async (store, onError) => {
      execCommand.mockImplementation(() => false);
      await load(store);
      store.copyOutput();
      await vi.waitFor(() =>
        expect(onError).toHaveBeenCalledWith("Failed to copy review output"),
      );
    }));

  it("leaves the clipboard alone when there is no output", () =>
    withStore(async (store, onError) => {
      store.copyOutput();
      expect(onError).toHaveBeenCalledWith("Failed to copy review output");
      expect(navigator.clipboard.writeText).not.toHaveBeenCalled();
      expect(execCommand).not.toHaveBeenCalled();
    }));
});
