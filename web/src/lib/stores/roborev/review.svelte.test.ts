import { Effect } from "effect";
import { it, expect, vi } from "vitest";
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

it("copies the review output through the fallback when the Clipboard API is blocked", async () => {
  const output = "## Findings\n\n- one synthetic finding";
  let copied: string | undefined;
  const execCommand = vi.fn<(command: string) => boolean>(() => {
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
    // Before the review loads there is nothing to copy.
    store.copyOutput();
    expect(onError).toHaveBeenCalledWith("Failed to copy review output");
    expect(navigator.clipboard.writeText).not.toHaveBeenCalled();
    expect(execCommand).not.toHaveBeenCalled();
    onError.mockClear();

    store.setSelectedJobId(1);
    store.loadReview(1);
    await vi.waitFor(() => expect(store.getOutput()).toBe(output));
    store.copyOutput();
    await vi.waitFor(() => expect(execCommand).toHaveBeenCalledWith("copy"));
    expect(copied).toBe(output);
    expect(onError).not.toHaveBeenCalled();

    // Neither method can copy.
    execCommand.mockImplementation(() => false);
    store.copyOutput();
    await vi.waitFor(() =>
      expect(onError).toHaveBeenCalledWith("Failed to copy review output"),
    );
  } finally {
    vi.restoreAllMocks();
    Reflect.deleteProperty(document, "execCommand");
    await Effect.runPromise(runtime.disposeEffect);
  }
});
