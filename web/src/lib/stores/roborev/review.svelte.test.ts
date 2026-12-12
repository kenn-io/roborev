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
