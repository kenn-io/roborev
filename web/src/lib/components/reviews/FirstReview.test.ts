import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Effect } from "effect";
import { makeTestAppRuntime } from "../../testing/runtime";
import FirstReview from "./FirstReview.svelte";

const state = vi.hoisted(() => ({
  ready: true,
  local: true,
  repos: [{ name: "project", root_path: "/project", paused: false }],
  load: vi.fn(),
  review: vi.fn(),
  reload: vi.fn(),
}));
vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    getCapabilities: () => ({ rerunJob: state.local }),
    roborevDaemon: {
      getReviewAgentsAvailable: () => state.ready,
      getReviewAgentsChecked: () => true,
    },
    roborevJobs: { loadJobs: state.reload },
  }),
}));
vi.mock("../../runtime/context", () => ({ getAppRuntime: () => runtime }));
vi.mock("../../api/generated/web-ui/web-ui", () => ({
  getWebRepositories: state.load,
  reviewWebRepository: state.review,
}));
let runtime: ReturnType<typeof makeTestAppRuntime>;

beforeEach(() => {
  runtime = makeTestAppRuntime();
  state.ready = true;
  state.local = true;
  state.repos = [{ name: "project", root_path: "/project", paused: false }];
  state.load
    .mockReset()
    .mockImplementation(async () => ({ repositories: state.repos }));
  state.review.mockReset().mockResolvedValue({ queued: true, reason: "" });
  state.reload.mockReset();
});
afterEach(async () => {
  cleanup();
  await Effect.runPromise(runtime.disposeEffect);
});

describe("first review", () => {
  it("explains how to install an agent", async () => {
    state.ready = false;
    state.repos = [];
    render(FirstReview);
    expect(screen.getByText("Review setup needs attention")).toBeTruthy();
    expect(
      screen.getByText(/Check your configured review agents/),
    ).toBeTruthy();
    expect(
      screen.getByText("roborev config set review_agent claude-code --global"),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Install Codex" })).toBeTruthy();
    expect(
      screen.getByRole("link", { name: "Install Claude Code" }),
    ).toBeTruthy();
    expect(
      await screen.findByRole("link", { name: "Add a repository" }),
    ).toBeTruthy();
  });
  it("offers each repository when the default agent is unavailable", async () => {
    state.ready = false;
    state.repos = [
      { name: "project", root_path: "/project", paused: true },
      { name: "other", root_path: "/other", paused: false },
    ];
    render(FirstReview);
    expect(screen.getByText("Review setup needs attention")).toBeTruthy();
    expect(await screen.findByText("Automatic reviews paused")).toBeTruthy();
    expect(screen.getByText("other")).toBeTruthy();
    await fireEvent.click(
      (
        await screen.findAllByRole("button", { name: "Review latest commit" })
      )[0],
    );
    await waitFor(() => expect(state.reload).toHaveBeenCalled());
    expect(state.review).toHaveBeenCalledWith(
      { root_path: "/project" },
      expect.anything(),
    );
  });
  it("shows an unavailable agent reason for a repository", async () => {
    state.ready = false;
    state.review.mockResolvedValue({
      queued: false,
      reason: "No configured agent available",
    });
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Review latest commit" }),
    );
    expect(
      await screen.findByText("No configured agent available"),
    ).toBeTruthy();
  });
  it("starts a review of the latest commit", async () => {
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Review latest commit" }),
    );
    await waitFor(() => expect(state.reload).toHaveBeenCalled());
    expect(state.review).toHaveBeenCalledWith(
      { root_path: "/project" },
      expect.anything(),
    );
  });
  it("shows why a review was skipped", async () => {
    state.review.mockResolvedValue({
      queued: false,
      reason: "Nothing to review",
    });
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Review latest commit" }),
    );
    expect(await screen.findByText("Nothing to review")).toBeTruthy();
  });
  it("keeps remote sessions read-only", async () => {
    state.local = false;
    render(FirstReview);
    expect(await screen.findByText("project")).toBeTruthy();
    expect(
      screen.queryByRole("button", { name: "Review latest commit" }),
    ).toBeNull();
    expect(screen.queryByRole("link", { name: "Add a repository" })).toBeNull();
    expect(screen.getByText("roborev review")).toBeTruthy();
  });
});
