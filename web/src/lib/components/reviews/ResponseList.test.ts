import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/svelte";
import { afterEach, expect, it, vi } from "vitest";
import { Effect } from "effect";
import { createReviewStore } from "../../stores/roborev/review.svelte";
import { makeTestAppRuntime } from "../../testing/runtime";
import ResponseList from "./ResponseList.svelte";

const state = vi.hoisted(() => ({
  jobId: 42,
  addComment: vi.fn(),
  review: undefined as ReturnType<typeof createReviewStore> | undefined,
}));
vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    roborevReview: state.review ?? {
      getSelectedJobId: () => state.jobId,
      getResponses: () => [],
      isClosed: () => false,
      addComment: state.addComment,
    },
  }),
}));

afterEach(() => {
  cleanup();
  localStorage.clear();
  state.jobId = 42;
  state.addComment.mockReset();
  state.review = undefined;
});

it("restores the draft after session recovery interrupts posting", async () => {
  const runtime = makeTestAppRuntime();
  const addComment = vi.fn(() => new Promise<never>(() => {}));
  const review = createReviewStore({
    api: {
      addComment,
      getReview: vi.fn(() => Promise.resolve({ job_id: 42, closed: false })),
      getReviewProjection: vi.fn(() => Promise.resolve({ responses: [] })),
    } as never,
    runtime,
    owner: "comment-test",
  });
  review.setSelectedJobId(42);
  state.review = review;
  const view = render(ResponseList);
  const input = screen.getByPlaceholderText("Add a comment...");
  await fireEvent.input(input, { target: { value: "Interrupted draft" } });
  await fireEvent.click(screen.getByRole("button", { name: "Comment" }));
  await waitFor(() => expect(addComment).toHaveBeenCalledOnce());
  expect(input).toBeDisabled();
  view.unmount();
  await Effect.runPromise(runtime.disposeEffect);
  render(ResponseList);
  await waitFor(() =>
    expect(screen.getByPlaceholderText("Add a comment...")).toBeEnabled(),
  );
  expect(screen.getByPlaceholderText("Add a comment...")).toHaveValue(
    "Interrupted draft",
  );
});

it("keeps a restored draft when posting fails before the review loads", async () => {
  const runtime = makeTestAppRuntime();
  const load = Promise.withResolvers<{
    responses: { id: number; responder: string; response: string }[];
  }>();
  const oldComment = { id: 1, responder: "web", response: "Same comment" };
  const api = {
    getReview: vi.fn(({ job_id }) =>
      Promise.resolve({ job_id, closed: false }),
    ),
    getReviewProjection: vi
      .fn()
      .mockImplementationOnce(() => load.promise)
      .mockResolvedValue({ responses: [oldComment] }),
    addComment: vi.fn(() => Promise.reject(new TypeError("connection lost"))),
  };
  const review = createReviewStore({
    api: api as never,
    runtime,
    owner: "delayed-draft",
  });
  try {
    review.setSelectedJobId(42);
    state.review = review;
    const view = render(ResponseList);
    await fireEvent.input(screen.getByPlaceholderText("Add a comment..."), {
      target: { value: "Same comment" },
    });
    view.unmount();
    review.loadReview(42);
    await waitFor(() => expect(api.getReviewProjection).toHaveBeenCalledOnce());
    render(ResponseList);
    const input = screen.getByPlaceholderText("Add a comment...");
    expect(input).toHaveValue("Same comment");
    await fireEvent.click(screen.getByRole("button", { name: "Comment" }));
    await waitFor(() => expect(api.addComment).toHaveBeenCalledOnce());
    await waitFor(() => expect(input).toBeEnabled());
    expect(input).toHaveValue("Same comment");
  } finally {
    load.resolve({ responses: [oldComment] });
    await Effect.runPromise(runtime.disposeEffect);
  }
});

it("keeps each review's draft when switching jobs while mounted", async () => {
  const runtime = makeTestAppRuntime();
  const review = createReviewStore({
    api: {} as never,
    runtime,
    owner: "comment-test",
  });
  review.setSelectedJobId(42);
  state.review = review;
  render(ResponseList);
  await fireEvent.input(screen.getByPlaceholderText("Add a comment..."), {
    target: { value: "A draft" },
  });
  review.setSelectedJobId(43);
  await waitFor(() =>
    expect(screen.getByPlaceholderText("Add a comment...")).toHaveValue(""),
  );
  await fireEvent.input(screen.getByPlaceholderText("Add a comment..."), {
    target: { value: "Another draft" },
  });
  review.setSelectedJobId(42);
  await waitFor(() =>
    expect(screen.getByPlaceholderText("Add a comment...")).toHaveValue(
      "A draft",
    ),
  );
  await Effect.runPromise(runtime.disposeEffect);
});

it("keeps drafts separate for daemons on the same origin", async () => {
  const meta = document.createElement("meta");
  meta.name = "roborev-base-path";
  document.head.append(meta);
  try {
    meta.content = "/a";
    const view = render(ResponseList);
    await fireEvent.input(screen.getByPlaceholderText("Add a comment..."), {
      target: { value: "First daemon draft" },
    });
    view.unmount();
    meta.content = "/b";
    const second = render(ResponseList);
    expect(screen.getByPlaceholderText("Add a comment...")).toHaveValue("");
    await fireEvent.input(screen.getByPlaceholderText("Add a comment..."), {
      target: { value: "Second daemon draft" },
    });
    second.unmount();
    meta.content = "/a";
    render(ResponseList);
    expect(screen.getByPlaceholderText("Add a comment...")).toHaveValue(
      "First daemon draft",
    );
  } finally {
    meta.remove();
  }
});

it("clears a posted comment and restores it when posting fails", async () => {
  let fail: () => void = () => {};
  state.addComment.mockImplementationOnce((_id, _text, callbacks) => {
    fail = callbacks.onFailure;
  });
  state.addComment.mockImplementationOnce((_id, _text, callbacks) =>
    callbacks.onSuccess(),
  );
  render(ResponseList);
  const input = screen.getByPlaceholderText("Add a comment...");
  await fireEvent.input(input, { target: { value: "A draft" } });
  await fireEvent.click(screen.getByRole("button", { name: "Comment" }));
  const sending = screen.getByRole("button", { name: "Sending..." });
  expect(input).toBeDisabled();
  expect(sending).toBeDisabled();
  fail();
  await waitFor(() => expect(input).toHaveValue("A draft"));
  expect(input).toBeEnabled();
  await fireEvent.click(screen.getByRole("button", { name: "Comment" }));
  await waitFor(() => expect(input).toHaveValue(""));
  expect(state.addComment).toHaveBeenCalledWith(
    42,
    "A draft",
    expect.any(Object),
  );
});
