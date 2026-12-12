import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/svelte";
import { afterEach, expect, it, vi } from "vitest";
import ResponseList from "./ResponseList.svelte";

const state = vi.hoisted(() => ({
  jobId: 42,
  addComment: vi.fn(),
}));
vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    roborevReview: {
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
});

it("keeps each review's draft when reopening and switching jobs", async () => {
  let view = render(ResponseList);
  await fireEvent.input(screen.getByPlaceholderText("Add a comment..."), {
    target: { value: "A draft" },
  });
  view.unmount();
  state.jobId = 43;
  view = render(ResponseList);
  expect(screen.getByPlaceholderText("Add a comment...")).toHaveValue("");
  await fireEvent.input(screen.getByPlaceholderText("Add a comment..."), {
    target: { value: "Another draft" },
  });
  view.unmount();
  state.jobId = 42;
  render(ResponseList);
  expect(screen.getByPlaceholderText("Add a comment...")).toHaveValue(
    "A draft",
  );
});

it("clears a posted comment and restores it when posting fails", async () => {
  state.addComment.mockImplementationOnce((_id, _text, callbacks) =>
    callbacks.onFailure(),
  );
  state.addComment.mockImplementationOnce((_id, _text, callbacks) =>
    callbacks.onSuccess(),
  );
  render(ResponseList);
  const input = screen.getByPlaceholderText("Add a comment...");
  await fireEvent.input(input, { target: { value: "A draft" } });
  await fireEvent.click(screen.getByRole("button", { name: "Comment" }));
  await waitFor(() => expect(input).toHaveValue("A draft"));
  await fireEvent.click(screen.getByRole("button", { name: "Comment" }));
  await waitFor(() => expect(input).toHaveValue(""));
  expect(state.addComment).toHaveBeenCalledWith(
    42,
    "A draft",
    expect.any(Object),
  );
});
