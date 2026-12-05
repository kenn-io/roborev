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
  checked: true,
  available: true,
  local: true,
  busy: new Set<string>(),
  repos: [{ name: "project", root_path: "/project", paused: false }],
  load: vi.fn(),
  review: vi.fn(),
}));
vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    getCapabilities: () => ({ rerunJob: state.local }),
    roborevDaemon: {
      getReviewAgentsAvailable: () => state.available,
      getReviewAgentsChecked: () => state.checked,
    },
    roborevJobs: {
      reviewLatestCommit: state.review,
      isReviewingRepo: (path: string) => state.busy.has(path),
    },
  }),
}));
vi.mock("../../runtime/context", () => ({ getAppRuntime: () => runtime }));
vi.mock("../../api/generated/web-ui/web-ui", () => ({
  getWebRepositories: state.load,
}));
let runtime: ReturnType<typeof makeTestAppRuntime>;

beforeEach(() => {
  runtime = makeTestAppRuntime();
  state.checked = true;
  state.available = true;
  state.local = true;
  state.busy = new Set();
  state.repos = [{ name: "project", root_path: "/project", paused: false }];
  state.load
    .mockReset()
    .mockImplementation(async () => ({ repositories: state.repos }));
  state.review.mockReset();
});
afterEach(async () => {
  cleanup();
  await Effect.runPromise(runtime.disposeEffect);
});

describe("first review", () => {
  it("says reviews can't run and keeps repository rows", async () => {
    state.available = false;
    state.repos = [
      { name: "project", root_path: "/project", paused: true },
      { name: "other", root_path: "/other", paused: false },
    ];
    render(FirstReview);
    expect(screen.getByText("Reviews can't run yet")).toBeTruthy();
    expect(
      screen.getByText(/can't run a manual review with the current agent/),
    ).toBeTruthy();
    expect(screen.getByText("roborev daemon restart")).toBeTruthy();
    expect(screen.getByText("roborev doctor")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Install Codex" })).toBeTruthy();
    expect(
      screen.getByRole("link", { name: "Install Claude Code" }),
    ).toBeTruthy();
    expect(await screen.findByText("Automatic reviews paused")).toBeTruthy();
    expect(screen.getByText("other")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Review latest commit" })).toBeNull();
  });
  it("shows rows without a warning while the agent check runs", async () => {
    state.checked = false;
    state.available = true;
    render(FirstReview);
    expect(await screen.findByText("project")).toBeTruthy();
    expect(screen.getByText("No reviews yet")).toBeTruthy();
    expect(screen.queryByRole("link", { name: "Install Codex" })).toBeNull();
  });
  it("hides a pending repository action when no review agent is available", async () => {
    state.available = false;
    state.busy = new Set(["/project"]);
    render(FirstReview);
    expect(await screen.findByText("project")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Starting..." })).toBeNull();
    expect(screen.queryByRole("button", { name: "Review latest commit" })).toBeNull();
  });
  it("starts a review of the latest commit", async () => {
    render(FirstReview);
    expect(
      await screen.findByText("Start with the latest commit."),
    ).toBeTruthy();
    await fireEvent.click(
      screen.getByRole("button", { name: "Review latest commit" }),
    );
    expect(state.review).toHaveBeenCalledWith("/project");
    expect(screen.getByRole("link", { name: "Add a repository" })).toBeTruthy();
  });
  it("shows a pending review from the jobs store", async () => {
    state.busy = new Set(["/project"]);
    render(FirstReview);
    expect(
      await screen.findByRole("button", { name: "Starting..." }),
    ).toBeDisabled();
  });
  it("points to Settings when nothing is watched", async () => {
    state.repos = [];
    render(FirstReview);
    expect(
      await screen.findByText(
        /Add a repository and Roborev reviews each commit/,
      ),
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Settings" })).toBeTruthy();
  });
  it("interrupts the repository request on unmount", async () => {
    const pending = Promise.withResolvers<never>();
    state.load.mockReset().mockReturnValue(pending.promise);
    const view = render(FirstReview);
    await waitFor(() => expect(state.load).toHaveBeenCalled());
    const options = state.load.mock.calls[0][0] as RequestInit;
    view.unmount();
    await waitFor(() => expect(options.signal?.aborted).toBe(true));
  });
  it("offers a retry when repositories fail to load", async () => {
    state.load.mockRejectedValueOnce(new Error("offline"));
    render(FirstReview);
    expect(
      await screen.findByText("Could not load repositories."),
    ).toBeTruthy();
    await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByText("project")).toBeTruthy();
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
