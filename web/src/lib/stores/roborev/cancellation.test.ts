import { offlineRead } from "../../testing/network";
import { Effect } from "effect";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { OwnedAppRuntime } from "../../runtime/runtime";
import { makeTestAppRuntime } from "../../testing/runtime";
import { createJobsStore } from "./jobs.svelte";
import { createReviewStore } from "./review.svelte";

const actionReports = vi.hoisted(() => vi.fn());
const errorReports = vi.hoisted(() => vi.fn());
vi.mock("../../utils/app-opened", () => ({
  reportCoreAction: actionReports,
  reportErrorShown: errorReports,
}));
let runtime: OwnedAppRuntime | undefined;

function reviewStore(
  api: Parameters<typeof createReviewStore>[0]["api"],
  onError?: (message: string) => void,
) {
  if (runtime === undefined)
    throw new Error("test runtime was not initialized");
  return createReviewStore({
    api,
    runtime,
    owner: "review-cancellation-test",
    ...(onError !== undefined && { onError }),
  });
}

beforeEach(() => {
  actionReports.mockReset();
  errorReports.mockReset();
  runtime = makeTestAppRuntime();
});

afterEach(async () => {
  if (runtime !== undefined) await Effect.runPromise(runtime.disposeEffect);
  runtime = undefined;
});

function abortingRequest() {
  return vi.fn(
    (_query: unknown, options?: { signal?: AbortSignal }) =>
      new Promise<never>((_resolve, reject) => {
        options?.signal?.addEventListener(
          "abort",
          () => reject(new DOMException("request aborted", "AbortError")),
          {
            once: true,
          },
        );
      }),
  );
}

describe("Roborev request cancellation", () => {
  it("retries review and comment reads before displaying them", async () => {
    const getReview = vi
      .fn()
      .mockImplementationOnce(offlineRead)
      .mockResolvedValue({
        id: 7,
        job_id: 42,
        output: "review output",
        closed: false,
      });
    const getReviewProjection = vi
      .fn()
      .mockImplementationOnce(offlineRead)
      .mockResolvedValue({
        responses: [{ id: 1, responder: "web", response: "comment" }],
      });
    const listJobs = vi.fn().mockResolvedValue({ jobs: [] });
    const store = reviewStore({
      getReview,
      getReviewProjection,
      listJobs,
    } as never);
    vi.useFakeTimers();
    try {
      store.setSelectedJobId(42);
      store.loadReview(42);
      await vi.runAllTimersAsync();
      expect(store.getReview()?.output).toBe("review output");
      expect(store.getResponses()[0]?.response).toBe("comment");
      expect(store.getError()).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it("aborts stale review transport when another job becomes authoritative", async () => {
    const staleSignals: AbortSignal[] = [];
    const request = <A>(value: A) =>
      vi.fn(
        (query?: { job_id?: number }, options?: { signal?: AbortSignal }) => {
          const jobID = query?.job_id;
          if (jobID === 42) {
            if (options?.signal !== undefined)
              staleSignals.push(options.signal);
            return new Promise<never>((_resolve, reject) => {
              options?.signal?.addEventListener(
                "abort",
                () => reject(new DOMException("request aborted", "AbortError")),
                {
                  once: true,
                },
              );
            });
          }
          return Promise.resolve(value);
        },
      );
    const getReview = request({
      id: 7,
      job_id: 43,
      output: "current review",
      closed: false,
    });
    const getReviewProjection = request({ responses: [] });
    const listJobs = request({
      jobs: [],
      has_more: false,
      stats: { done: 0, closed: 0, open: 0 },
    });
    const store = reviewStore({
      getReview,
      getReviewProjection,
      listJobs,
    } as never);

    store.setSelectedJobId(42);
    void store.loadReview(42);
    await vi.waitFor(() => expect(staleSignals).toHaveLength(2));

    store.setSelectedJobId(43);
    store.loadReview(43);
    await vi.waitFor(() => expect(store.getReview()?.job_id).toBe(43));

    expect(staleSignals).toHaveLength(2);
    expect(staleSignals.every((signal) => signal.aborted)).toBe(true);
    expect(store.getReview()?.job_id).toBe(43);
  });

  it("does not publish a review error after its owner clears the selection", async () => {
    const onError = vi.fn();
    const getReview = abortingRequest();
    const getReviewProjection = abortingRequest();
    const listJobs = abortingRequest();
    const store = reviewStore(
      { getReview, getReviewProjection, listJobs } as never,
      onError,
    );

    store.setSelectedJobId(42);
    store.loadReview(42);
    await vi.waitFor(() => expect(getReview).toHaveBeenCalledOnce());
    store.setSelectedJobId(undefined);
    await vi.waitFor(() => expect(store.isLoading()).toBe(false));

    expect(store.getError()).toBeNull();
    expect(store.isLoading()).toBe(false);
    expect(onError).not.toHaveBeenCalled();
  });

  it("loads merged historical comments from the review projection", async () => {
    const getReview = vi.fn().mockResolvedValue({
      id: 7,
      job_id: 42,
      output: "review output",
      prompt: "review prompt",
      closed: false,
    });
    const getReviewProjection = vi.fn().mockResolvedValue({
      responses: [
        {
          id: 1,
          created_at: "2026-08-14T12:01:00Z",
          responder: "reviewer-a",
          response: "Historical commit response",
        },
        {
          id: 2,
          created_at: "2026-08-14T12:02:00Z",
          responder: "reviewer-b",
          response: "Job-linked response",
        },
      ],
    });
    const listJobs = vi.fn().mockResolvedValue({
      jobs: [],
      has_more: false,
      stats: { done: 0, closed: 0, open: 0 },
    });
    const store = reviewStore({
      getReview,
      getReviewProjection,
      listJobs,
    } as never);

    store.setSelectedJobId(42);
    store.loadReview(42);

    await vi.waitFor(() => expect(store.getReview()?.job_id).toBe(42));
    expect(store.getResponses().map((response) => response.id)).toEqual([1, 2]);
    expect(getReviewProjection).toHaveBeenCalledOnce();
  });

  it("uses the selected job prompt and projection when no review exists", async () => {
    const notFound = () => Promise.reject(new Response(null, { status: 404 }));
    const response = {
      id: 7,
      created_at: "2026-08-14T12:01:00Z",
      responder: "web",
      response: "Queued job comment",
    };
    const getReviewProjection = vi.fn().mockResolvedValue({
      responses: [response],
    });
    const listJobs = vi.fn().mockResolvedValue({
      jobs: [
        {
          id: 42,
          repo_id: 1,
          git_ref: "abc123",
          agent: "test",
          job_type: "review",
          status: "failed",
          enqueued_at: "2026-08-14T12:00:00Z",
          prompt: "persisted review prompt",
          retry_count: 0,
          agentic: false,
          prompt_prebuilt: false,
        },
      ],
      has_more: false,
    });
    const store = reviewStore({
      getReview: notFound,
      getReviewProjection,
      listJobs,
    } as never);

    store.setSelectedJobId(42);
    store.loadReview(42);

    await vi.waitFor(() => expect(store.isLoading()).toBe(false));
    expect(store.getPrompt()).toBe("persisted review prompt");
    expect(store.getResponses()).toEqual([response]);
  });

  it("offers recovery when the review is missing and the job read fails", async () => {
    const listJobs = vi
      .fn()
      .mockImplementationOnce(offlineRead)
      .mockImplementationOnce(offlineRead)
      .mockImplementationOnce(offlineRead)
      .mockResolvedValue({
        jobs: [{ id: 42, status: "queued", prompt: "queued prompt" }],
      });
    const store = reviewStore({
      getReview: vi.fn().mockRejectedValue(new Response(null, { status: 404 })),
      getReviewProjection: vi.fn().mockResolvedValue({ responses: [] }),
      listJobs,
    } as never);
    vi.useFakeTimers();
    try {
      store.setSelectedJobId(42);
      store.loadReview(42);
      await vi.runAllTimersAsync();
      expect(store.getError()).toBe("Failed to load review");
      expect(listJobs).toHaveBeenCalledTimes(3);
      store.loadReview(42);
      await vi.runAllTimersAsync();
      expect(store.getError()).toBeNull();
      expect(store.getPrompt()).toBe("queued prompt");
      expect(store.getSelectedJob()?.status).toBe("queued");
    } finally {
      vi.useRealTimers();
    }
  });

  it("shows an existing review without retrying its optional job lookup", async () => {
    const listJobs = vi.fn().mockImplementation(offlineRead);
    const store = reviewStore({
      getReview: vi.fn().mockResolvedValue({
        id: 1,
        job_id: 42,
        output: "review output",
        closed: false,
        job: { id: 42, status: "done" },
      }),
      getReviewProjection: vi
        .fn()
        .mockResolvedValue({ responses: [{ id: 1, response: "comment" }] }),
      listJobs,
    } as never);
    vi.useFakeTimers();
    try {
      store.setSelectedJobId(42);
      store.loadReview(42);
      await vi.advanceTimersByTimeAsync(0);
      expect(store.getReview()?.output).toBe("review output");
      expect(store.getResponses()[0]?.response).toBe("comment");
      expect(store.getSelectedJob()?.status).toBe("done");
      expect(store.isLoading()).toBe(false);
      expect(store.getError()).toBeNull();
      expect(listJobs).toHaveBeenCalledOnce();
    } finally {
      vi.useRealTimers();
    }
  });

  it("aborts stale job-list transport when a newer list becomes authoritative", async () => {
    const staleSignals: AbortSignal[] = [];
    let calls = 0;
    const listJobs = vi.fn(
      (_query: unknown, options?: { signal?: AbortSignal }) => {
        calls += 1;
        if (calls === 1) {
          if (options?.signal !== undefined) staleSignals.push(options.signal);
          return new Promise<never>((_resolve, reject) => {
            options?.signal?.addEventListener(
              "abort",
              () => reject(new DOMException("request aborted", "AbortError")),
              {
                once: true,
              },
            );
          });
        }
        return Promise.resolve({
          jobs: [],
          has_more: false,
          stats: { done: 0, closed: 0, open: 0 },
        });
      },
    );
    const store = createJobsStore({
      api: { listJobs } as never,
      runtime: runtime!,
      owner: "jobs-latest-test",
      navigate: vi.fn(),
    });

    store.loadJobs();
    await vi.waitFor(() => expect(listJobs).toHaveBeenCalledOnce());
    store.loadJobs();
    await vi.waitFor(() => expect(store.isLoading()).toBe(false));

    expect(staleSignals).toHaveLength(1);
    expect(staleSignals.every((signal) => signal.aborted)).toBe(true);
    expect(listJobs).toHaveBeenCalledTimes(2);
    expect(store.getError()).toBeNull();
  });

  it("keeps an accepted close bound to its submitted job when a queued comment settles after navigation", async () => {
    const commentResponse = Promise.withResolvers<{
      id: number;
      created_at: string;
      responder: string;
      response: string;
      job_id: number;
    }>();
    let job42Closed = false;
    const closeBodies: Array<{ job_id: number; closed: boolean }> = [];
    const getReview = vi.fn((query: { job_id?: number }) => {
      const jobID = query.job_id ?? 42;
      return Promise.resolve({
        id: jobID,
        job_id: jobID,
        agent: "codex",
        created_at: "2026-08-04T12:00:00Z",
        output: `review ${jobID}`,
        prompt: "review",
        closed: jobID === 42 ? job42Closed : true,
      });
    });
    const getReviewProjection = vi.fn().mockResolvedValue({ responses: [] });
    const listJobs = vi.fn().mockResolvedValue({
      jobs: [],
      has_more: false,
      stats: { done: 0, closed: 0, open: 0 },
    });
    const addComment = vi.fn(() => commentResponse.promise);
    const closeReview = vi.fn(
      (request: { job_id: number; closed?: boolean }) => {
        const body = {
          job_id: request.job_id,
          closed: request.closed ?? false,
        };
        closeBodies.push(body);
        job42Closed = body.closed;
        return Promise.resolve({ success: true });
      },
    );
    const store = reviewStore({
      addComment,
      closeReview,
      getReview,
      getReviewProjection,
      listJobs,
    } as never);

    store.setSelectedJobId(42);
    store.loadReview(42);
    await vi.waitFor(() => expect(store.getReview()?.job_id).toBe(42));
    store.addComment(42, "hold the mutation queue");
    await vi.waitFor(() => expect(addComment).toHaveBeenCalledTimes(1));
    store.closeReview(42);

    store.setSelectedJobId(43);
    store.loadReview(43);
    await vi.waitFor(() => expect(store.getReview()?.job_id).toBe(43));
    commentResponse.resolve({
      id: 1,
      created_at: "2026-08-04T12:01:00Z",
      responder: "web",
      response: "hold the mutation queue",
      job_id: 42,
    });

    await vi.waitFor(() => expect(closeBodies).toHaveLength(1));
    expect(closeBodies[0]).toEqual({ job_id: 42, closed: true });
    expect(store.getReview()?.job_id).toBe(43);
    expect(store.isClosed()).toBe(true);
    expect(store.getResponses()).toEqual([]);
  });

  it("keeps an accepted comment cleared when the refresh is interrupted", async () => {
    const getReview = vi.fn().mockResolvedValue({
      id: 42,
      job_id: 42,
      output: "review",
      closed: false,
    });
    const getReviewProjection = vi
      .fn()
      .mockResolvedValueOnce({ responses: [] })
      .mockResolvedValueOnce({ responses: [] })
      .mockImplementation(abortingRequest());
    const store = reviewStore({
      getReview,
      getReviewProjection,
      listJobs: vi.fn().mockResolvedValue({ jobs: [] }),
      addComment: vi
        .fn()
        .mockResolvedValue({ id: 9, response: "already posted" }),
    } as never);
    store.setSelectedJobId(42);
    store.loadReview(42);
    await vi.waitFor(() => expect(store.getReview()?.job_id).toBe(42));
    const result = new Promise<string>((resolve, reject) => {
      store.addComment(42, "already posted", {
        onSuccess: () => resolve("cleared"),
        onFailure: () => reject(new Error("restore draft")),
      });
    });
    await vi.waitFor(() =>
      expect(getReviewProjection).toHaveBeenCalledTimes(3),
    );
    await Effect.runPromise(runtime!.disposeEffect);
    runtime = undefined;
    await expect(result).resolves.toBe("cleared");
  });

  it("does not lose a second identical comment when its post fails during the first refresh", async () => {
    const firstRefresh = Promise.withResolvers<{
      responses: Array<{
        id: number;
        responder: string;
        response: string;
        job_id: number;
      }>;
    }>();
    const comment = {
      id: 9,
      responder: "web",
      response: "same text",
      job_id: 42,
    };
    const getReviewProjection = vi
      .fn()
      .mockResolvedValueOnce({ responses: [] })
      .mockResolvedValueOnce({ responses: [] })
      .mockImplementationOnce(() => firstRefresh.promise)
      .mockResolvedValue({ responses: [comment] });
    const addComment = vi
      .fn()
      .mockResolvedValueOnce(comment)
      .mockRejectedValueOnce(new TypeError("connection lost"));
    const store = reviewStore({
      getReview: vi.fn().mockResolvedValue({
        id: 42,
        job_id: 42,
        output: "review",
        closed: false,
      }),
      getReviewProjection,
      listJobs: vi.fn().mockResolvedValue({ jobs: [] }),
      addComment,
    } as never);
    const firstSuccess = vi.fn();
    const secondSuccess = vi.fn();
    const secondFailure = vi.fn();

    store.setSelectedJobId(42);
    store.loadReview(42);
    await vi.waitFor(() => expect(store.getReview()?.job_id).toBe(42));
    store.addComment(42, "same text", { onSuccess: firstSuccess });
    await vi.waitFor(() =>
      expect(getReviewProjection).toHaveBeenCalledTimes(3),
    );
    expect(firstSuccess).toHaveBeenCalledTimes(1);
    store.addComment(42, "same text", {
      onSuccess: secondSuccess,
      onFailure: secondFailure,
    });
    expect(addComment).toHaveBeenCalledTimes(1);
    firstRefresh.resolve({ responses: [comment] });

    await vi.waitFor(() => expect(secondFailure).toHaveBeenCalledTimes(1));
    expect(secondSuccess).not.toHaveBeenCalled();
    expect(addComment).toHaveBeenCalledTimes(2);
  });

  it("reconciles a lost comment response without replaying the comment", async () => {
    let commentCommitted = false;
    const acceptedComment = {
      id: 9,
      created_at: "2026-08-04T12:01:00Z",
      responder: "web",
      response: "retain this comment",
      job_id: 42,
    };
    const getReview = vi.fn().mockResolvedValue({
      id: 42,
      job_id: 42,
      agent: "codex",
      created_at: "2026-08-04T12:00:00Z",
      output: "review",
      prompt: "review",
      closed: false,
    });
    const getReviewProjection = vi.fn(() =>
      Promise.resolve({ responses: commentCommitted ? [acceptedComment] : [] }),
    );
    const listJobs = vi.fn().mockResolvedValue({
      jobs: [],
      has_more: false,
      stats: { done: 0, closed: 0, open: 0 },
    });
    const addComment = vi.fn().mockImplementation(() => {
      commentCommitted = true;
      return Promise.reject(new TypeError("response lost"));
    });
    const store = reviewStore({
      addComment,
      getReview,
      getReviewProjection,
      listJobs,
    } as never);
    const onSuccess = vi.fn();
    const onFailure = vi.fn();

    store.setSelectedJobId(42);
    store.loadReview(42);
    await vi.waitFor(() => expect(store.getReview()?.job_id).toBe(42));
    store.addComment(42, "retain this comment", { onSuccess, onFailure });

    await vi.waitFor(() => expect(onSuccess).toHaveBeenCalledTimes(1));
    expect(onFailure).not.toHaveBeenCalled();
    expect(addComment).toHaveBeenCalledTimes(1);
    expect(store.getResponses().map((response) => response.id)).toEqual([9]);
  });
});

describe("review close reporting", () => {
  it.each(["another job", "close mismatch"])(
    "keeps an unattempted close silent: %s",
    async (reviewState) => {
      const loadedJobId = reviewState === "another job" ? 43 : 42;
      const closeReview = vi.fn();
      const onError = vi.fn();
      const store = reviewStore(
        {
          closeReview,
          getReview: vi.fn(async () => ({
            id: 1,
            job_id: loadedJobId,
            output: "review",
            closed: false,
          })),
          getReviewProjection: vi.fn(async () => ({ responses: [] })),
          listJobs: vi.fn(async () => ({ jobs: [] })),
        } as never,
        onError,
      );
      store.setSelectedJobId(loadedJobId);
      store.loadReview(loadedJobId);
      await vi.waitFor(() =>
        expect(store.getReview()?.job_id).toBe(loadedJobId),
      );
      store.setSelectedJobId(reviewState === "another job" ? 42 : 43);
      store.closeReview(42);
      expect(onError).toHaveBeenCalledExactlyOnceWith("Failed to close review");
      expect(closeReview).not.toHaveBeenCalled();
      expect(errorReports).not.toHaveBeenCalled();
      expect(actionReports).not.toHaveBeenCalled();
    },
  );

  it.each(["close", "reopen", "failure", "close refresh failure"])(
    "reports explicit close outcomes: %s",
    async (action) => {
      let closed = action.startsWith("reopen");
      let submitted = false;
      const onError = vi.fn();
      const getReview = vi.fn(async () => {
        if (submitted && action.includes("refresh failure"))
          throw new Error("refresh failed");
        return { id: 1, job_id: 42, output: "review", closed };
      });
      const store = reviewStore(
        {
          getReview,
          getReviewProjection: vi.fn(async () => ({ responses: [] })),
          listJobs: vi.fn(async () => ({ jobs: [] })),
          closeReview: vi.fn(async (request: { closed: boolean }) => {
            if (action === "failure") throw new Error("close failed");
            submitted = true;
            closed = request.closed;
            return { success: true };
          }),
        } as never,
        onError,
      );
      store.setSelectedJobId(42);
      store.loadReview(42);
      await vi.waitFor(() => expect(store.getReview()?.job_id).toBe(42));
      store.closeReview(42);
      if (action.includes("failure"))
        await vi.waitFor(() => expect(onError).toHaveBeenCalledTimes(1));
      else if (action === "close")
        await vi.waitFor(() =>
          expect(actionReports).toHaveBeenCalledExactlyOnceWith(
            "review_closed",
          ),
        );
      else await vi.waitFor(() => expect(getReview).toHaveBeenCalledTimes(2));
      if (action === "close" || action === "close refresh failure")
        await vi.waitFor(() =>
          expect(actionReports).toHaveBeenCalledExactlyOnceWith(
            "review_closed",
          ),
        );
      else expect(actionReports).not.toHaveBeenCalled();
      if (action.includes("failure"))
        expect(errorReports).toHaveBeenCalledExactlyOnceWith("review_closed");
      else expect(errorReports).not.toHaveBeenCalled();
    },
  );
});

it("reports a review load failure once per selection without a toast", async () => {
  const onError = vi.fn();
  const getReview = vi.fn(async () => {
    throw new Error("load failed");
  });
  const store = reviewStore(
    {
      getReview,
      getReviewProjection: vi.fn(async () => ({ responses: [] })),
      listJobs: vi.fn(async () => ({ jobs: [] })),
    } as never,
    onError,
  );
  store.setSelectedJobId(42);
  store.loadReview(42);
  await vi.waitFor(() =>
    expect(store.getError()).toBe("Failed to load review"),
  );
  expect(errorReports).toHaveBeenCalledExactlyOnceWith("review_viewed");
  expect(onError).not.toHaveBeenCalled();
  // Event-driven reloads show the same failure again.
  store.loadReview(42);
  await vi.waitFor(() => expect(getReview).toHaveBeenCalledTimes(2));
  await vi.waitFor(() =>
    expect(store.getError()).toBe("Failed to load review"),
  );
  expect(errorReports).toHaveBeenCalledOnce();
  store.setSelectedJobId(43);
  store.setSelectedJobId(42);
  store.loadReview(42);
  await vi.waitFor(() => expect(errorReports).toHaveBeenCalledTimes(2));
});

it("reports a renderer failure once per selection and once per retry", () => {
  const store = reviewStore({} as never);
  store.setSelectedJobId(42);
  store.reportRendererFailure();
  store.reportRendererFailure(); // A reload or tab switch remounts the alert.
  expect(errorReports).toHaveBeenCalledOnce();
  store.retryRenderer();
  store.reportRendererFailure();
  expect(errorReports).toHaveBeenCalledTimes(2);
  store.setSelectedJobId(43);
  store.setSelectedJobId(42);
  store.reportRendererFailure();
  expect(errorReports).toHaveBeenCalledTimes(3);
  store.setSelectedJobId(undefined);
  store.setSelectedJobId(42);
  store.reportRendererFailure();
  expect(errorReports).toHaveBeenCalledTimes(4);
  expect(errorReports).toHaveBeenLastCalledWith("review_viewed");
});
