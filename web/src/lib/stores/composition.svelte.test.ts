import { describe, expect, test, vi } from "vitest";

import { createReviewStores } from "./composition.svelte";

describe("review store composition", () => {
  test("passes provisional daemon availability through composition", () => {
    const stores = createReviewStores({
      navigate: vi.fn(),
      getCapabilities: () => ({
        cancelAnyJob: true,
        cancelReviewJob: true,
        rerunJob: true,
        editSettings: true,
      }),
      daemonInitiallyAvailable: true,
    });

    expect(stores.roborevDaemon.isAvailable()).toBe(true);
    expect(stores.roborevDaemon.getWasEverAvailable()).toBe(false);
    stores.dispose();
  });

  test("routes job selection through the native navigation adapter", () => {
    const navigate = vi.fn();
    const stores = createReviewStores({
      navigate,
      getCapabilities: () => ({
        cancelAnyJob: true,
        cancelReviewJob: true,
        rerunJob: true,
        editSettings: true,
      }),
    });

    stores.roborevJobs.selectJob(42);
    stores.roborevJobs.deselectJob();

    expect(navigate.mock.calls).toEqual([[42], []]);
    stores.dispose();
  });

  test("refreshes jobs after closing a review without an event stream", async () => {
    let closed = false;
    let listRequests = 0;
    const getReview = vi.fn(() =>
      Promise.resolve({
        id: 7,
        job_id: 42,
        agent: "codex",
        created_at: "2026-08-14T12:00:00Z",
        output: "review",
        closed,
      }),
    );
    const getReviewProjection = vi.fn(() => Promise.resolve({ responses: [] }));
    const listJobs = vi.fn((query?: { id?: number }) => {
      if (query?.id === 42) {
        return Promise.resolve({ jobs: [], has_more: false });
      }
      listRequests += 1;
      return Promise.resolve({
        jobs: [
          {
            id: 42,
            agent: "codex",
            agentic: false,
            enqueued_at: "2026-08-14T12:00:00Z",
            git_ref: "deadbeef",
            job_type: "review",
            prompt_prebuilt: false,
            repo_id: 1,
            retry_count: 0,
            status: "done",
            closed,
          },
        ],
        has_more: false,
        stats: {
          queued: 0,
          running: 0,
          done: 1,
          failed: 0,
          canceled: 0,
          skipped: 0,
          closed: closed ? 1 : 0,
          open: closed ? 0 : 1,
        },
      });
    });
    const closeReview = vi.fn((request: { closed: boolean }) => {
      closed = request.closed;
      return Promise.resolve({ success: true });
    });
    const stores = createReviewStores({
      jobsApi: { listJobs } as never,
      reviewApi: {
        closeReview,
        getReview,
        getReviewProjection,
        listJobs,
      } as never,
      navigate: vi.fn(),
      getCapabilities: () => ({
        cancelAnyJob: true,
        cancelReviewJob: true,
        rerunJob: true,
        editSettings: true,
      }),
    });

    expect(stores.roborevJobs.isEventStreamConnected()).toBe(false);
    stores.roborevReview.setSelectedJobId(42);
    stores.roborevReview.loadReview(42);
    await vi.waitFor(() =>
      expect(stores.roborevReview.getReview()?.job_id).toBe(42),
    );

    stores.roborevReview.closeReview(42);

    await vi.waitFor(() => expect(listRequests).toBe(1));
    expect(stores.roborevJobs.getJobs()[0]?.closed).toBe(true);
    expect(stores.roborevJobs.getStats().closed).toBe(1);
    stores.dispose();
  });
});
