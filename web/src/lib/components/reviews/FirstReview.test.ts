import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/svelte";
import {
  afterEach,
  beforeEach,
  describe,
  expect,
  it,
  vi,
  type Mock,
} from "vitest";
import { Effect } from "effect";
import { makeTestAppRuntime } from "../../testing/runtime";
import { createJobsStore } from "../../stores/roborev/jobs.svelte";
import FirstReview from "./FirstReview.svelte";

const state = vi.hoisted(() => ({
  available: true,
  local: true,
  repos: [] as {
    name: string;
    root_path: string;
    paused: boolean;
    head_sha?: string;
    head_subject?: string;
  }[],
  load: vi.fn(),
  review: vi.fn(),
}));
vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    getCapabilities: () => ({ rerunJob: state.local }),
    roborevDaemon: {
      getReviewAgentsAvailable: () => state.available,
    },
    roborevJobs: jobs,
  }),
}));
vi.mock("../../runtime/context", () => ({ getAppRuntime: () => runtime }));
vi.mock("../../api/generated/web-ui/web-ui", () => ({
  getWebRepositories: state.load,
  reviewWebRepository: state.review,
}));
let runtime: ReturnType<typeof makeTestAppRuntime>;
let jobs: ReturnType<typeof createJobsStore>;
let onError: Mock<(msg: string) => void>;

function defaultRepos() {
  return [
    {
      name: "project",
      root_path: "/project",
      paused: false,
      head_sha: "abc123456789",
      head_subject: "latest change",
    },
  ];
}

beforeEach(() => {
  runtime = makeTestAppRuntime();
  onError = vi.fn<(msg: string) => void>();
  jobs = createJobsStore({
    runtime,
    owner: "first-review-test",
    navigate: vi.fn(),
    onError,
    api: {
      listJobs: vi
        .fn()
        .mockResolvedValue({ jobs: [], has_more: false, stats: {} }),
    } as never,
  });
  state.available = true;
  state.local = true;
  state.repos = defaultRepos();
  state.load
    .mockReset()
    .mockImplementation(async () => ({ repositories: state.repos }));
  state.review.mockReset().mockResolvedValue({ queued: true, reason: "" });
});
afterEach(async () => {
  cleanup();
  jobs.dispose();
  await Effect.runPromise(runtime.disposeEffect);
});

describe("first review", () => {
  it("says reviews can't run and keeps repository rows", async () => {
    state.available = false;
    render(FirstReview);
    expect(screen.getByText("Reviews can't run yet")).toBeTruthy();
    expect(await screen.findByText("project")).toBeTruthy();
    expect(
      screen.getByRole("button", { name: "Review latest commit" }),
    ).toBeDisabled();
  });
  it("starts a review of the latest commit", async () => {
    render(FirstReview);
    await screen.findByText("project");
    expect(screen.getByText("abc1234 latest change")).toBeTruthy();
    await fireEvent.click(
      screen.getByRole("button", { name: "Review latest commit" }),
    );
    expect(state.review).toHaveBeenCalledWith({ root_path: "/project" });
  });
  it("shows a pending review and a refusal", async () => {
    const pending = Promise.withResolvers<{
      queued: boolean;
      reason: string;
    }>();
    state.review.mockReturnValueOnce(pending.promise);
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Review latest commit" }),
    );
    expect(screen.getByRole("button", { name: "Starting..." })).toBeDisabled();
    pending.resolve({ queued: false, reason: "Review unavailable" });
    expect(await screen.findByText("Review unavailable")).toBeTruthy();
  });
  it("keeps a review pending after leaving and returning", async () => {
    const pending = Promise.withResolvers<{
      queued: boolean;
      reason: string;
    }>();
    state.review.mockReturnValueOnce(pending.promise);
    const view = render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Review latest commit" }),
    );
    view.unmount();
    render(FirstReview);
    expect(
      await screen.findByRole("button", { name: "Starting..." }),
    ).toBeDisabled();
    expect(state.review).toHaveBeenCalledTimes(1);
    pending.resolve({ queued: false, reason: "Review unavailable" });
    await screen.findByRole("button", { name: "Review latest commit" });
  });
  it("reports a pending refusal after unmount", async () => {
    const pending = Promise.withResolvers<{
      queued: boolean;
      reason: string;
    }>();
    state.review.mockReturnValueOnce(pending.promise);
    const view = render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Review latest commit" }),
    );
    view.unmount();
    pending.resolve({ queued: false, reason: "Review unavailable" });
    await waitFor(() =>
      expect(onError).toHaveBeenCalledWith("Review unavailable"),
    );
  });
  it.each([true, false])(
    "preserves a refusal when another repository queues (overlap: %s)",
    async (overlap) => {
      state.repos = [
        ...defaultRepos(),
        { name: "other", root_path: "/other", paused: false },
      ];
      const accepted = Promise.withResolvers<{
        queued: boolean;
        reason: string;
      }>();
      const refused = Promise.withResolvers<{
        queued: boolean;
        reason: string;
      }>();
      state.review
        .mockReturnValueOnce(refused.promise)
        .mockReturnValueOnce(accepted.promise);
      const view = render(FirstReview);
      const buttons = await screen.findAllByRole("button", {
        name: "Review latest commit",
      });
      await fireEvent.click(buttons[0]);
      if (overlap) await fireEvent.click(buttons[1]);
      refused.resolve({ queued: false, reason: "Review unavailable" });
      expect(await screen.findByText("Review unavailable")).toBeVisible();
      if (!overlap) await fireEvent.click(buttons[1]);
      expect(state.review).toHaveBeenCalledTimes(2);
      accepted.resolve({ queued: true, reason: "" });
      await waitFor(() =>
        expect(jobs.isRepositoryReviewPending("/other")).toBe(false),
      );
      view.unmount();
      expect(onError).toHaveBeenCalledWith("Review unavailable");
    },
  );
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
