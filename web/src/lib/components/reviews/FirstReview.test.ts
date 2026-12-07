import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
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
  manualAvailable: true,
  automaticAvailable: true,
  statusKnown: true,
  local: true,
  repos: [] as {
    name: string;
    root_path: string;
    paused: boolean;
    post_commit_hook: boolean;
    head_sha?: string;
    head_subject?: string;
  }[],
  load: vi.fn(),
  review: vi.fn(),
  add: vi.fn(),
  setPaused: vi.fn(),
  loadStatus: vi.fn(),
}));
vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    getCapabilities: () => ({ rerunJob: state.local }),
    roborevDaemon: {
      getReviewAgentsAvailable: () => state.manualAvailable,
      getAutomaticReviewAgentsAvailable: () => state.automaticAvailable,
      getWasEverAvailable: () => state.statusKnown,
      loadStatus: state.loadStatus,
    },
    roborevJobs: jobs,
  }),
}));
vi.mock("../../runtime/context", () => ({ getAppRuntime: () => runtime }));
vi.mock("../../api/generated/web-ui/web-ui", () => ({
  getWebRepositories: state.load,
  reviewWebRepository: state.review,
  addWebRepository: state.add,
  setWebRepositoryPaused: state.setPaused,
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
      post_commit_hook: true,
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
  state.manualAvailable = true;
  state.automaticAvailable = true;
  state.statusKnown = true;
  state.local = true;
  state.repos = defaultRepos();
  state.load
    .mockReset()
    .mockImplementation(async () => ({ repositories: state.repos }));
  state.review.mockReset().mockResolvedValue({ queued: true, reason: "" });
  state.add.mockReset();
  state.setPaused.mockReset();
  state.loadStatus.mockReset();
});

function step(name: string) {
  return within(screen.getByRole("listitem", { name }));
}
afterEach(async () => {
  vi.useRealTimers();
  cleanup();
  jobs.dispose();
  await Effect.runPromise(runtime.disposeEffect);
});

describe("first review", () => {
  it("asks for an agent when none can run, even with a repository", async () => {
    state.manualAvailable = false;
    state.automaticAvailable = false;
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(step("Review agent").getByText("No review agent")).toBeTruthy();
    expect(
      step("Review agent").getByText("roborev daemon restart"),
    ).toBeTruthy();
    expect(
      step("Review agent").getByRole("link", { name: /Supported agents/ }),
    ).toBeTruthy();
    expect(step("Repository").getByText("1 added")).toBeTruthy();
    expect(screen.queryByText("No reviews yet")).toBeNull();
    expect(
      screen.queryByRole("button", { name: "Review latest commit" }),
    ).toBeNull();
  });

  it("re-checks agent availability from the agent step", async () => {
    state.manualAvailable = false;
    state.automaticAvailable = false;
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    await fireEvent.click(
      step("Review agent").getByRole("button", { name: "Check again" }),
    );
    expect(state.loadStatus).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(state.load).toHaveBeenCalledTimes(2));
  });

  it("asks for an agent and a repository on a fresh install", async () => {
    state.manualAvailable = false;
    state.automaticAvailable = false;
    state.repos = [];
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(step("Review agent").getByText("No review agent")).toBeTruthy();
    expect(step("Repository").getByText("None added")).toBeTruthy();
    expect(
      step("Repository").getByText("cd /path/to/repo && roborev init"),
    ).toBeTruthy();
  });

  it("keeps setup open without install links when only manual review agents work", async () => {
    state.manualAvailable = true;
    state.automaticAvailable = false;
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    const agentStep = step("Review agent");
    expect(agentStep.getByText("Unavailable")).toBeTruthy();
    expect(
      agentStep.getByText(
        "Automatic reviews can't run with the current agent settings.",
      ),
    ).toBeTruthy();
    expect(agentStep.queryByRole("link", { name: /Install Codex/ })).toBeNull();
    expect(
      agentStep.queryByRole("link", { name: /Install Claude Code/ }),
    ).toBeNull();
    expect(
      agentStep.getByRole("link", { name: "Agent settings" }),
    ).toHaveAttribute("href", "/settings#agents");
    expect(step("Repository").getByText("1 added")).toBeTruthy();
    expect(screen.getByText("Or have your coding agent do it:")).toBeTruthy();
    expect(screen.queryByText("No reviews yet")).toBeNull();
  });

  it("omits manual review buttons when only automatic review agents can run", async () => {
    state.manualAvailable = false;
    state.automaticAvailable = true;
    render(FirstReview);
    await screen.findByText("No reviews yet");
    expect(
      screen.getByText(
        "New commits are reviewed as you make them. Manual reviews can't run with the current agent settings.",
      ),
    ).toBeTruthy();
    expect(screen.queryByText("Or have your coding agent do it:")).toBeNull();
    expect(
      screen.queryByRole("button", { name: "Review latest commit" }),
    ).toBeNull();
  });

  it("asks for a repository without redundant Ready label when agent is ready", async () => {
    state.repos = [];
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(step("Review agent").queryByText("Ready")).toBeNull();
    expect(step("Repository").getByText("None added")).toBeTruthy();
    expect(screen.queryByText("No reviews yet")).toBeNull();
  });

  it("offers the agent setup prompt only until setup is done", async () => {
    const writeText = vi
      .spyOn(navigator.clipboard, "writeText")
      .mockResolvedValue();
    state.repos = [];
    state.add.mockImplementation(async () => {
      state.repos = defaultRepos();
      return { repositories: state.repos };
    });
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Copy prompt" }),
    );
    expect(writeText).toHaveBeenCalledWith(
      "Read https://roborev.io/docs/agent-setup.md and follow it to set up roborev in this repository.",
    );
    await fireEvent.input(
      screen.getByRole("textbox", { name: "Repository path" }),
      { target: { value: "/project" } },
    );
    await fireEvent.click(
      screen.getByRole("button", { name: "Add repository" }),
    );
    await screen.findByText("No reviews yet");
    expect(screen.queryByText("Or have your coding agent do it:")).toBeNull();
    writeText.mockRestore();
  });

  it("frames all-paused repositories as Reviews paused with inline Resume", async () => {
    state.repos = [{ ...defaultRepos()[0], paused: true }];
    state.setPaused.mockImplementation(async () => {
      state.repos = defaultRepos();
      return { repositories: state.repos };
    });
    render(FirstReview);
    await screen.findByText("Reviews paused");
    expect(screen.queryByText("Set up automatic reviews")).toBeNull();
    expect(screen.queryByText("Or have your coding agent do it:")).toBeNull();
    await fireEvent.click(screen.getByRole("button", { name: "Resume" }));
    expect(state.setPaused.mock.calls[0]?.[0]).toEqual({
      root_path: "/project",
      paused: false,
    });
    expect(state.loadStatus).toHaveBeenCalledTimes(1);
    expect(await screen.findByText("No reviews yet")).toBeTruthy();
  });

  it("tells remote sessions where to resume paused reviews", async () => {
    state.local = false;
    state.repos = [{ ...defaultRepos()[0], paused: true }];
    render(FirstReview);
    await screen.findByText("Reviews paused");
    expect(screen.getByText(/on the computer hosting this page/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Resume" })).toBeNull();
  });

  it("tags paused and hook-missing repositories on the ready screen", async () => {
    state.repos = [
      ...defaultRepos(),
      {
        name: "paused-app",
        root_path: "/paused-app",
        paused: true,
        post_commit_hook: true,
      },
      {
        name: "no-hook-app",
        root_path: "/no-hook-app",
        paused: false,
        post_commit_hook: false,
      },
    ];
    render(FirstReview);
    await screen.findByText("No reviews yet");
    expect(
      screen.getByText("New commits are reviewed as you make them."),
    ).toBeTruthy();
    expect(screen.getByText("Paused")).toBeTruthy();
    expect(screen.getByText("Hook missing")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Resume" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Install hook" })).toBeEnabled();
  });

  it("requires an active post-commit hook before promising automatic reviews", async () => {
    state.repos = [{ ...defaultRepos()[0], post_commit_hook: false }];
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(step("Repository").getByText("Hook missing")).toBeTruthy();
    expect(
      step("Repository").getByRole("button", { name: "Install hook" }),
    ).toBeEnabled();
    expect(
      step("Repository").getByText("cd /project && roborev init"),
    ).toBeTruthy();
    expect(screen.getByText("Or have your coding agent do it:")).toBeTruthy();
    expect(screen.queryByText("No reviews yet")).toBeNull();
  });

  it("installs a missing post-commit hook and offers the first review", async () => {
    state.repos = [{ ...defaultRepos()[0], post_commit_hook: false }];
    state.add.mockImplementation(async () => {
      state.repos = defaultRepos();
      return {
        repositories: [
          {
            name: "project",
            root_path: "/project",
            paused: false,
            post_commit_hook: true,
          },
        ],
      };
    });
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Install hook" }),
    );
    expect(state.add.mock.calls[0]?.[0]).toEqual({
      path: "/project",
      exact_root: true,
    });
    expect(state.loadStatus).toHaveBeenCalledTimes(1);
    expect(await screen.findByText("No reviews yet")).toBeTruthy();
    expect(await screen.findByText("abc1234 latest change")).toBeTruthy();
    expect(screen.queryByText("Or have your coding agent do it:")).toBeNull();
  });

  it("shows the server's reason and real repo command when hook install fails", async () => {
    state.repos = [
      {
        ...defaultRepos()[0],
        root_path: "/work/my repo",
        post_commit_hook: false,
      },
    ];
    state.add.mockRejectedValue(
      new Response(
        JSON.stringify({
          detail:
            "This checkout has a post-commit, post-rewrite or pre-push hook that isn't a shell script.",
        }),
        {
          status: 409,
          headers: { "Content-Type": "application/json" },
        },
      ),
    );
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Install hook" }),
    );
    expect(await screen.findByText(/isn't a shell script/)).toBeTruthy();
    expect(
      step("Repository").getAllByText("cd '/work/my repo' && roborev init")
        .length,
    ).toBeGreaterThanOrEqual(1);
    expect(step("Repository").getByText("Hook missing")).toBeTruthy();
  });

  it("lists affected repositories with real init commands for remote hook-missing sessions", async () => {
    state.local = false;
    state.repos = [{ ...defaultRepos()[0], post_commit_hook: false }];
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(step("Repository").getByText("Hook missing")).toBeTruthy();
    expect(step("Repository").getByText("project")).toBeTruthy();
    expect(
      step("Repository").queryByRole("button", { name: "Install hook" }),
    ).toBeNull();
    expect(
      step("Repository").getByText("cd /project && roborev init"),
    ).toBeTruthy();
  });

  it("refreshes repositories and status on window focus while setup is incomplete", async () => {
    state.repos = [];
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(state.load).toHaveBeenCalledTimes(1);

    state.repos = defaultRepos();
    window.dispatchEvent(new Event("focus"));
    expect(await screen.findByText("No reviews yet")).toBeTruthy();
    expect(state.loadStatus).toHaveBeenCalledTimes(1);
  });

  it("polls while setup is incomplete and stops once ready", async () => {
    vi.useFakeTimers();
    state.repos = [];
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(state.load).toHaveBeenCalledTimes(1);

    state.repos = defaultRepos();
    await vi.advanceTimersByTimeAsync(5_000);
    expect(await screen.findByText("No reviews yet")).toBeTruthy();
    const callsOnceReady = state.load.mock.calls.length;

    await vi.advanceTimersByTimeAsync(15_000);
    expect(state.load).toHaveBeenCalledTimes(callsOnceReady);
  });

  it("adds a repository and offers its first review", async () => {
    state.repos = [];
    state.add.mockImplementation(async () => {
      state.repos = defaultRepos();
      return {
        repositories: [
          {
            name: "project",
            root_path: "/project",
            paused: false,
            post_commit_hook: true,
          },
        ],
      };
    });
    render(FirstReview);
    const input = await screen.findByRole("textbox", {
      name: "Repository path",
    });
    await fireEvent.input(input, { target: { value: " /project " } });
    await fireEvent.click(
      screen.getByRole("button", { name: "Add repository" }),
    );
    expect(state.add.mock.calls[0]?.[0]).toEqual({ path: "/project" });
    expect(state.loadStatus).toHaveBeenCalledTimes(1);
    expect(await screen.findByText("No reviews yet")).toBeTruthy();
    expect(await screen.findByText("abc1234 latest change")).toBeTruthy();
    expect(
      screen.getByRole("button", { name: "Review latest commit" }),
    ).toBeEnabled();
  });

  it("keeps the added repository when the follow-up refresh fails", async () => {
    state.repos = [];
    state.add.mockResolvedValue({
      repositories: [
        {
          name: "project",
          root_path: "/project",
          paused: false,
          post_commit_hook: true,
        },
      ],
    });
    render(FirstReview);
    const input = await screen.findByRole("textbox", {
      name: "Repository path",
    });
    state.load.mockRejectedValue(new Error("network down"));
    await fireEvent.input(input, { target: { value: "/project" } });
    await fireEvent.click(
      screen.getByRole("button", { name: "Add repository" }),
    );
    expect(await screen.findByText("No reviews yet")).toBeTruthy();
    await waitFor(() => expect(state.load).toHaveBeenCalledTimes(2));
    expect(screen.getByText("/project")).toBeTruthy();
    expect(screen.queryByText("Could not load repositories.")).toBeNull();
  });

  it("shows loading state while waiting for the daemon's first status", async () => {
    state.statusKnown = false;
    state.repos = [];
    render(FirstReview);
    await waitFor(() => expect(state.load).toHaveBeenCalled());
    expect(screen.getByRole("status")).toHaveTextContent("Loading...");
    expect(screen.queryByText("Set up automatic reviews")).toBeNull();
  });

  it("shows the server's reason when adding fails", async () => {
    state.repos = [];
    state.add.mockRejectedValue(
      new Response(JSON.stringify({ detail: "/tmp is not a Git checkout." }), {
        status: 400,
        headers: { "Content-Type": "application/json" },
      }),
    );
    render(FirstReview);
    const input = await screen.findByRole("textbox", {
      name: "Repository path",
    });
    await fireEvent.input(input, { target: { value: "/tmp" } });
    await fireEvent.click(
      screen.getByRole("button", { name: "Add repository" }),
    );
    expect(await screen.findByText("/tmp is not a Git checkout.")).toBeTruthy();
    expect(step("Repository").getByText("None added")).toBeTruthy();
  });

  it("gives remote sessions only the init command", async () => {
    state.local = false;
    state.repos = [];
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(
      screen.queryByRole("textbox", { name: "Repository path" }),
    ).toBeNull();
    expect(
      step("Repository").getByText("cd /path/to/repo && roborev init"),
    ).toBeTruthy();
  });

  it("starts a review of the latest commit", async () => {
    render(FirstReview);
    await screen.findByText("project");
    expect(screen.getByText("abc1234 latest change")).toBeTruthy();
    expect(
      screen.getByRole("link", { name: "Add a repository" }),
    ).toHaveAttribute("href", "/settings#repositories");
    await fireEvent.click(
      screen.getByRole("button", { name: "Review latest commit" }),
    );
    expect(state.review).toHaveBeenCalledWith({ root_path: "/project" });
  });

  it.each(["mounted", "remounted", "unmounted"])(
    "shows a pending review and a refusal (%s)",
    async (placement) => {
      const pending = Promise.withResolvers<{
        queued: boolean;
        reason: string;
      }>();
      state.review.mockReturnValueOnce(pending.promise);
      const view = render(FirstReview);
      await fireEvent.click(
        await screen.findByRole("button", { name: "Review latest commit" }),
      );
      expect(
        screen.getByRole("button", { name: "Starting..." }),
      ).toBeDisabled();
      if (placement !== "mounted") view.unmount();
      if (placement === "remounted") {
        render(FirstReview);
        expect(
          await screen.findByRole("button", { name: "Starting..." }),
        ).toBeDisabled();
        expect(state.review).toHaveBeenCalledTimes(1);
      }
      pending.resolve({ queued: false, reason: "Review unavailable" });
      if (placement === "unmounted") {
        await waitFor(() =>
          expect(onError).toHaveBeenCalledWith("Review unavailable"),
        );
      } else if (placement === "mounted") {
        expect(await screen.findByText("Review unavailable")).toBeTruthy();
      } else {
        await screen.findByRole("button", { name: "Review latest commit" });
      }
    },
  );

  it.each([true, false])(
    "preserves a refusal when another repository queues (overlap: %s)",
    async (overlap) => {
      state.repos = [
        ...defaultRepos(),
        {
          name: "other",
          root_path: "/other",
          paused: false,
          post_commit_hook: true,
        },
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
      expect(screen.getByText("Review unavailable")).toBeVisible();
      accepted.resolve({ queued: true, reason: "" });
      await waitFor(() =>
        expect(jobs.isRepositoryReviewPending("/other")).toBe(false),
      );
      view.unmount();
      expect(onError).toHaveBeenCalledWith("Review unavailable");
    },
  );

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
    const writeText = vi
      .spyOn(navigator.clipboard, "writeText")
      .mockResolvedValue();
    render(FirstReview);
    expect(await screen.findByText("project")).toBeTruthy();
    expect(
      screen.queryByRole("button", { name: "Review latest commit" }),
    ).toBeNull();
    expect(screen.queryByRole("link", { name: "Add a repository" })).toBeNull();
    await fireEvent.click(
      screen.getByRole("button", { name: "Copy command: roborev review" }),
    );
    expect(writeText).toHaveBeenCalledWith("roborev review");
    writeText.mockRestore();
  });
});
