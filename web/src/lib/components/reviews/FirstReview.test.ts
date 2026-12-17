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
import { tick } from "svelte";
import { makeTestAppRuntime } from "../../testing/runtime";
import { createDaemonStore } from "../../stores/roborev/daemon.svelte";
import { createJobsStore } from "../../stores/roborev/jobs.svelte";
import { NetworkRequestError } from "../../api/effect-errors";
import FirstReview from "./FirstReview.svelte";

const state = vi.hoisted(() => ({
  manualAvailable: true,
  checking: false,
  automaticAvailable: true,
  statusKnown: true,
  automaticSignIn: "",
  automaticAgent: "",
  local: true,
  editSettings: false,
  daemon: null as unknown,
  recheck: vi.fn(),
  repos: [] as {
    name: string;
    root_path: string;
    paused: boolean;
    post_commit_hook: boolean;
    head_sha?: string;
    head_subject?: string;
    no_commits?: boolean;
  }[],
  load: vi.fn(),
  review: vi.fn(),
  add: vi.fn(),
  setPaused: vi.fn(),
  loadStatus: vi.fn(),
  getSettings: vi.fn(),
  putSettings: vi.fn(),
}));
vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    getCapabilities: () => ({
      rerunJob: state.local,
      editSettings: state.editSettings,
    }),
    roborevDaemon: state.daemon ?? {
      getReviewAgentsAvailable: () => state.manualAvailable,
      getAutomaticReviewAgentsAvailable: () => state.automaticAvailable,
      getReviewAgentsChecking: () => state.checking,
      getAutomaticReviewAgent: () => state.automaticAgent,
      getAutomaticReviewAgentSignIn: () => state.automaticSignIn,
      getWasEverAvailable: () => state.statusKnown,
      loadStatus: state.loadStatus,
      isRechecking: () => false,
      recheckAgents: state.recheck,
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
  getWebSettings: state.getSettings,
  putWebSettings: state.putSettings,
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

async function copiedCommand(name: string): Promise<string | undefined> {
  const writeText = vi
    .spyOn(navigator.clipboard, "writeText")
    .mockResolvedValue();
  try {
    await fireEvent.click(await screen.findByRole("button", { name }));
    return writeText.mock.lastCall?.[0];
  } finally {
    writeText.mockRestore();
  }
}

// Codex is signed out and the Reviews default, beside an installed Claude Code.
function settings(
  reviewAgent = "codex",
  offered: Partial<{ available: boolean; sign_in_needed: boolean }> = {},
) {
  return {
    revision: "test-revision",
    review: { agent: reviewAgent, model: "gpt-test", reasoning: "high" },
    default_agent: "codex",
    agents: [
      { name: "codex", available: true, sign_in_needed: true },
      { name: "claude-code", available: true, ...offered },
    ],
    overrides: [] as { key: string; label: string; value: string }[],
    pinned_max_workers: 0,
  };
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
  state.checking = false;
  state.statusKnown = true;
  state.automaticSignIn = "";
  state.automaticAgent = "";
  state.local = true;
  state.editSettings = false;
  state.daemon = null;
  state.recheck.mockReset().mockResolvedValue(true);
  state.repos = defaultRepos();
  state.load
    .mockReset()
    .mockImplementation(async () => ({ repositories: state.repos }));
  state.review.mockReset().mockResolvedValue({ queued: true, reason: "" });
  state.add.mockReset();
  state.setPaused.mockReset();
  state.loadStatus.mockReset();
  state.getSettings.mockReset().mockResolvedValue(settings());
  state.putSettings.mockReset().mockResolvedValue({});
});

function httpFailure(status: number, detail: string): Response {
  return new Response(JSON.stringify({ detail }), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

const failures = {
  "daemon failure": () => httpFailure(500, "database is locked"),
  "expired session": () => httpFailure(401, "database is locked"),
  "request timeout": () => httpFailure(408, "database is locked"),
  "hook to repair": () => httpFailure(409, "database is locked"),
  "rate limit": () => httpFailure(429, "database is locked"),
  "dropped connection": () =>
    new NetworkRequestError(new TypeError("Failed to fetch")),
};

// Each setup action, with the mock it calls and how to start it.
const actions = {
  add: {
    mock: () => state.add,
    message: "Could not add the repository.",
    async start() {
      state.repos = [];
      render(FirstReview);
      const input = await screen.findByRole("textbox", {
        name: "Repository path",
      });
      await fireEvent.input(input, { target: { value: "/project" } });
      await fireEvent.click(
        screen.getByRole("button", { name: "Add repository" }),
      );
    },
  },
  hook: {
    mock: () => state.add,
    message: "Could not install the post-commit hook.",
    async start() {
      state.repos = [{ ...defaultRepos()[0], post_commit_hook: false }];
      render(FirstReview);
      await fireEvent.click(
        await screen.findByRole("button", { name: "Install hook" }),
      );
    },
  },
  resume: {
    mock: () => state.setPaused,
    message: "Could not resume reviews.",
    async start() {
      state.repos = [{ ...defaultRepos()[0], paused: true }];
      render(FirstReview);
      await fireEvent.click(
        await screen.findByRole("button", { name: "Resume" }),
      );
    },
  },
  review: {
    mock: () => state.review,
    message: "Could not confirm the review started.",
    async start() {
      render(FirstReview);
      await fireEvent.click(
        await screen.findByRole("button", { name: "Review latest commit" }),
      );
    },
  },
};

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
  it("holds setup readiness while the first agent check runs", async () => {
    state.manualAvailable = false;
    state.automaticAvailable = false;
    state.checking = true;
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(screen.queryByText("No review agent")).toBeNull();
    expect(screen.queryByRole("button", { name: "Check again" })).toBeNull();
    const agent = step("Review agent");
    expect(agent.getByText("Checking...")).toBeTruthy();
    expect(agent.getByText("1")).toBeTruthy();
    expect(screen.queryByText("No reviews yet")).toBeNull();
    expect(
      screen.queryByRole("button", { name: "Review latest commit" }),
    ).toBeNull();
  });

  it("asks for an agent when none can run, even with a repository", async () => {
    state.manualAvailable = false;
    state.automaticAvailable = false;
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(step("Review agent").getByText("No review agent")).toBeTruthy();
    expect(
      step("Review agent").getByText(
        "Sign in to your agent where you installed it. No agent yet? Install one.",
      ),
    ).toBeTruthy();
    expect(
      step("Review agent").getByText("Then click Check again."),
    ).toBeTruthy();
    expect(
      within(
        step("Review agent")
          .getByText("Still not working?")
          .closest("details")!,
      ).getByText("roborev daemon restart"),
    ).toBeTruthy();
    expect(
      step("Review agent").getByText(
        "If Check again still shows no agent, restart RoboRev from a terminal where the agent runs:",
      ),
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

  it.each([false, true])(
    "asks to sign in, not install, when the agent is signed out (manual available: %s)",
    async (manualAvailable) => {
      state.manualAvailable = manualAvailable;
      state.automaticAvailable = false;
      state.automaticSignIn = "codex isn't signed in. Run `codex login`.";
      state.repos = [];
      render(FirstReview);
      await screen.findByText("Set up automatic reviews");
      const agentStep = step("Review agent");
      expect(agentStep.getByText("Sign-in needed")).toBeTruthy();
      expect(agentStep.getByText("codex login").tagName).toBe("CODE");
      expect(agentStep.getByText(/click Check again/)).toBeTruthy();
      expect(
        agentStep.getByRole("link", { name: "Agent settings" }),
      ).toBeTruthy();
      expect(agentStep.queryByRole("link", { name: /Install/ })).toBeNull();
      expect(agentStep.queryByText("roborev daemon restart")).toBeNull();
      expect(
        agentStep.getByRole("button", { name: "Check again" }),
      ).toBeTruthy();
      // These settings are read-only, so there is no agent to switch to.
      expect(screen.queryByRole("button", { name: /Review with/ })).toBeNull();
      expect(state.getSettings).not.toHaveBeenCalled();
    },
  );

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

  describe("Check again on a local browser", () => {
    let agents: boolean;
    let signIn: string;

    function realDaemon(recheck: (...args: never[]) => Promise<unknown>) {
      const store = createDaemonStore({
        getStatus: vi.fn(async () => ({
          review_agents_available: agents,
          automatic_review_agents_available: agents,
          automatic_review_agent_sign_in: signIn,
          active_workers: 0,
          canceled_jobs: 0,
          completed_jobs: 0,
          failed_jobs: 0,
          max_workers: 1,
          queued_jobs: 0,
          running_jobs: 0,
          version: "v1",
        })) as never,
        recheckAgents: recheck as never,
        runtime,
      });
      state.daemon = store;
      return store;
    }

    function deferred<T>() {
      let resolve!: (value: T) => void;
      const promise = new Promise<T>((r) => {
        resolve = r;
      });
      return { promise, resolve };
    }

    const checkButton = () =>
      step("Review agent").getByRole("button", { name: /Check|Checking/ });

    beforeEach(() => {
      agents = false;
      signIn = "";
      state.editSettings = true;
      state.manualAvailable = false;
      state.automaticAvailable = false;
    });

    it.each([
      "the recheck settles first",
      "the list load settles first",
      "a background load interrupts the click's list load",
    ] as const)(
      "posts the recheck and stays busy until it and the list load settle when %s",
      async (ordering) => {
        const recheck = deferred<boolean>();
        state.recheck.mockReturnValue(recheck.promise);
        render(FirstReview);
        await screen.findByText("Set up automatic reviews");
        const list = deferred<{ repositories: typeof state.repos }>();
        const grown = {
          repositories: [
            ...state.repos,
            { ...state.repos[0], root_path: "/second" },
          ],
        };
        if (ordering === "the list load settles first") {
          state.load.mockResolvedValueOnce(grown);
        } else if (ordering === "the recheck settles first") {
          state.load.mockReturnValueOnce(list.promise);
        } else {
          state.load
            .mockReturnValueOnce(list.promise)
            .mockResolvedValueOnce(grown);
        }
        await fireEvent.click(checkButton());

        expect(state.recheck).toHaveBeenCalledTimes(1);
        expect(state.loadStatus).not.toHaveBeenCalled();
        expect(checkButton()).toHaveTextContent("Checking...");
        expect(checkButton()).toBeDisabled();

        if (ordering === "the recheck settles first") {
          recheck.resolve(true);
          await tick();
          expect(checkButton()).toBeDisabled();
          list.resolve({ repositories: state.repos });
        } else {
          if (ordering !== "the list load settles first") {
            window.dispatchEvent(new Event("focus"));
          }
          await waitFor(() =>
            expect(step("Repository").getByText("2 added")).toBeTruthy(),
          );
          expect(checkButton()).toBeDisabled();
          recheck.resolve(true);
        }
        await waitFor(() => expect(checkButton()).not.toBeDisabled());
        expect(checkButton()).toHaveTextContent("Check again");
      },
    );

    it("shows the error after a failed recheck, clears it on the next click, and never claims an outcome", async () => {
      state.recheck.mockResolvedValueOnce(false);
      render(FirstReview);
      await screen.findByText("Set up automatic reviews");
      await fireEvent.click(checkButton());
      await screen.findByText("Couldn't check for agents. Try again.");

      const recheck = deferred<boolean>();
      state.recheck.mockReturnValueOnce(recheck.promise);
      await fireEvent.click(checkButton());
      expect(
        screen.queryByText("Couldn't check for agents. Try again."),
      ).toBeNull();
      recheck.resolve(false);
      await screen.findByText("Couldn't check for agents. Try again.");
    });

    it("shows no error and moves on when a 504 is followed by healthy status", async () => {
      const store = realDaemon(
        vi.fn().mockRejectedValue(new Response(null, { status: 504 })),
      );
      store.checkHealth();
      await waitFor(() => expect(store.getWasEverAvailable()).toBe(true));
      render(FirstReview);
      await screen.findByText("Set up automatic reviews");
      agents = true;
      await fireEvent.click(checkButton());
      await screen.findByText("No reviews yet");
      expect(
        screen.queryByText("Couldn't check for agents. Try again."),
      ).toBeNull();
    });

    it("keeps the disabled button when a poll finds an agent mid-click", async () => {
      const recheck = deferred<unknown>();
      const store = realDaemon(() => recheck.promise);
      store.checkHealth();
      await waitFor(() => expect(store.getWasEverAvailable()).toBe(true));
      render(FirstReview);
      await screen.findByText("Set up automatic reviews");
      await fireEvent.click(checkButton());
      agents = true;
      store.checkHealth();
      await waitFor(() => expect(store.getReviewAgentsAvailable()).toBe(true));
      expect(screen.queryByText("No reviews yet")).toBeNull();
      expect(checkButton()).toBeDisabled();

      recheck.resolve({});
      await screen.findByText("No reviews yet");
    });

    it("keeps the sign-in button in place while a recheck finishes", async () => {
      signIn = "Run codex login";
      const recheck = deferred<unknown>();
      const store = realDaemon(() => recheck.promise);
      store.checkHealth();
      await waitFor(() => expect(store.getWasEverAvailable()).toBe(true));
      render(FirstReview);
      await screen.findByText("Sign-in needed");
      await fireEvent.click(checkButton());
      const button = checkButton();
      signIn = "";
      store.checkHealth();
      await waitFor(() =>
        expect(store.getAutomaticReviewAgentSignIn()).toBe(""),
      );
      expect(checkButton()).toBe(button);
      expect(button).toBeDisabled();
      recheck.resolve({});
      await waitFor(() =>
        expect(step("Review agent").getByText("No review agent")).toBeTruthy(),
      );
    });

    it("does not post on polling or focus refresh", async () => {
      render(FirstReview);
      await screen.findByText("Set up automatic reviews");
      window.dispatchEvent(new Event("focus"));
      await waitFor(() => expect(state.loadStatus).toHaveBeenCalled());
      expect(state.recheck).not.toHaveBeenCalled();
    });

    it("keeps today's status-only click without edit rights", async () => {
      state.editSettings = false;
      render(FirstReview);
      await screen.findByText("Set up automatic reviews");
      await fireEvent.click(checkButton());
      expect(state.recheck).not.toHaveBeenCalled();
      expect(state.loadStatus).toHaveBeenCalledTimes(1);
    });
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
    expect(agentStep.queryByText("roborev daemon restart")).toBeNull();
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
    state.automaticAgent = "codex";
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(step("Review agent").queryByText("Ready")).toBeNull();
    expect(step("Review agent").getByText("codex")).toBeTruthy();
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
            head_sha: "abc123456789",
            head_subject: "latest change",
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
      step("Repository").getByText("cd '/work/my repo' && roborev init"),
    ).toBeTruthy();
    expect(step("Repository").getByText("Hook missing")).toBeTruthy();
  });

  it("shows each hook-missing repository's commands once, in its own row", async () => {
    const roots = ["C:/Work/App", "D:/Other"];
    state.repos = roots.map((root_path, i) => ({
      ...defaultRepos()[0],
      name: `repo${i}`,
      root_path,
      post_commit_hook: false,
    }));
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    const rows: Record<string, string[]> = {
      repo0: [
        "Set-Location -LiteralPath 'C:/Work/App'; if ($?) { roborev init }",
        "cd C:/Work/App && roborev init",
      ],
      repo1: [
        "Set-Location -LiteralPath 'D:/Other'; if ($?) { roborev init }",
        "cd D:/Other && roborev init",
      ],
    };
    for (const [name, commands] of Object.entries(rows)) {
      const found = step("Repository")
        .getAllByRole("listitem")
        .filter((li) => within(li).queryByText(name) !== null);
      expect(found).toHaveLength(1);
      for (const command of commands) {
        expect(within(found[0]).getAllByText(command)).toHaveLength(1);
      }
    }
    expect(
      step("Repository").queryByText("Or run in the repository:"),
    ).toBeNull();
    expect(
      step("Repository").queryByRole("textbox", {
        name: "Repository folder",
      }),
    ).toBeNull();
  });

  it("keeps a hook install error and its Retry after a partial write adds post-commit", async () => {
    state.automaticAvailable = false;
    state.repos = [{ ...defaultRepos()[0], post_commit_hook: false }];
    state.add.mockImplementation(async () => {
      state.repos = defaultRepos();
      throw httpFailure(500, "Could not write post-rewrite.");
    });
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Install hook" }),
    );
    expect(
      await screen.findByText(/Could not write post-rewrite/),
    ).toBeTruthy();

    const loads = state.load.mock.calls.length;
    window.dispatchEvent(new Event("focus"));
    await waitFor(() =>
      expect(state.load.mock.calls.length).toBeGreaterThan(loads),
    );
    expect(await step("Repository").findByText("Hook missing")).toBeTruthy();
    expect(step("Repository").queryByText("1 added")).toBeNull();
    expect(screen.getByText(/Could not write post-rewrite/)).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
  });

  it("keeps a partially written hook missing while its Retry runs", async () => {
    state.automaticAvailable = false;
    state.repos = [{ ...defaultRepos()[0], post_commit_hook: false }];
    state.add.mockImplementationOnce(async () => {
      state.repos = defaultRepos();
      throw httpFailure(500, "Could not write post-rewrite.");
    });
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Install hook" }),
    );
    expect(
      await screen.findByText(/Could not write post-rewrite/),
    ).toBeTruthy();
    const loads = state.load.mock.calls.length;
    window.dispatchEvent(new Event("focus"));
    await waitFor(() =>
      expect(state.load.mock.calls.length).toBeGreaterThan(loads),
    );
    expect(await step("Repository").findByText("Hook missing")).toBeTruthy();

    state.add.mockImplementationOnce(() => new Promise(() => {}));
    await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(state.add).toHaveBeenCalledTimes(2);
    expect(step("Repository").getByText("Hook missing")).toBeTruthy();
    expect(
      step("Repository").getByRole("button", { name: "Installing..." }),
    ).toBeTruthy();
    expect(step("Repository").queryByText("1 added")).toBeNull();
    expect(
      step("Repository").getAllByText("cd /project && roborev init"),
    ).toHaveLength(1);
  });

  it("lists remote hook-missing repositories with PowerShell and Git Bash commands only for Windows roots", async () => {
    state.local = false;
    const repos = (roots: string[][]) =>
      roots.map(([name, root_path]) => ({
        ...defaultRepos()[0],
        name,
        root_path,
        post_commit_hook: false,
      }));
    state.repos = repos([
      ["quoted", "C:/Users/O'Brien/my \u2018repo\u2019"],
      ["share", "//server/share/repo"],
      ["app", "/home/o'brien/app"],
    ]);
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(step("Repository").getByText("Hook missing")).toBeTruthy();
    expect(
      step("Repository").queryByRole("button", { name: "Install hook" }),
    ).toBeNull();
    expect(
      await copiedCommand("Copy init command for quoted (PowerShell)"),
    ).toBe(
      "Set-Location -LiteralPath 'C:/Users/O''Brien/my \u2018\u2018repo\u2019\u2019'; if ($?) { roborev init }",
    );
    expect(await copiedCommand("Copy init command for quoted (Git Bash)")).toBe(
      "cd 'C:/Users/O'\\''Brien/my \u2018repo\u2019' && roborev init",
    );
    expect(
      await copiedCommand("Copy init command for share (PowerShell)"),
    ).toBe(
      "Set-Location -LiteralPath '//server/share/repo'; if ($?) { roborev init }",
    );
    expect(await copiedCommand("Copy init command for app")).toBe(
      "cd '/home/o'\\''brien/app' && roborev init",
    );
  });

  it("builds generic commands from a typed folder", async () => {
    state.local = false;
    state.repos = [];
    render(FirstReview);
    const copied = (shell: string) => copiedCommand(`Copy command (${shell})`);
    const type = (value: string) =>
      fireEvent.input(
        screen.getByRole("textbox", { name: "Repository folder" }),
        { target: { value } },
      );
    expect(await copied("PowerShell")).toBe(
      "Set-Location -LiteralPath 'C:\\path\\to\\repo'; if ($?) { roborev init }",
    );
    await type("~/my repo");
    expect(await copied("macOS / Linux")).toBe(
      "cd ~/'my repo' && roborev init",
    );
    await type("~");
    expect(await copied("macOS / Linux")).toBe("cd ~ && roborev init");
    await type("  ");
    expect(await copied("macOS / Linux")).toBe("cd './  ' && roborev init");
    await type("repo");
    expect(await copied("macOS / Linux")).toBe("cd ./repo && roborev init");
    await type("/work/my repo");
    expect(await copied("PowerShell")).toBe(
      "Set-Location -LiteralPath '/work/my repo'; if ($?) { roborev init }",
    );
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

  it("polls while setup is incomplete and once ready", async () => {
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
    expect(state.load.mock.calls.length).toBeGreaterThan(callsOnceReady);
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
            head_sha: "abc123456789",
            head_subject: "latest change",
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

  it("keeps the added repository when a later refresh fails", async () => {
    state.repos = [];
    state.add.mockResolvedValue({
      repositories: [
        {
          name: "project",
          root_path: "/project",
          paused: false,
          post_commit_hook: true,
          head_sha: "abc123456789",
          head_subject: "latest change",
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
    expect(
      await screen.findByRole("button", { name: "Review latest commit" }),
    ).toBeEnabled();
    expect(state.load).toHaveBeenCalledTimes(1);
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

  it("gives remote sessions a folder field for init commands instead of adding a repository", async () => {
    state.local = false;
    state.repos = [];
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(
      screen.queryByRole("textbox", { name: "Repository path" }),
    ).toBeNull();
    expect(
      step("Repository").getByRole("textbox", { name: "Repository folder" }),
    ).toBeTruthy();
    await fireEvent.input(
      screen.getByRole("textbox", { name: "Repository folder" }),
      { target: { value: "/home/dev/demo" } },
    );
    expect(
      step("Repository").getByRole("button", {
        name: "Copy command (PowerShell)",
      }),
    ).toBeTruthy();
    expect(
      step("Repository").getByText("cd /home/dev/demo && roborev init"),
    ).toBeTruthy();
  });

  it("builds the local command from the Add repository box", async () => {
    state.repos = [];
    render(FirstReview);
    const input = await screen.findByRole("textbox", {
      name: "Repository path",
    });
    const type = (value: string) =>
      fireEvent.input(input, { target: { value } });
    const commands = () =>
      Array.from(
        screen
          .getByRole("listitem", { name: "Repository" })
          .querySelectorAll("code"),
        (code) => code.textContent,
      );
    const posix = (folder: string) => `cd ${folder} && roborev init`;
    const windows = (folder: string) =>
      `Set-Location -LiteralPath '${folder}'; if ($?) { roborev init }`;
    const placeholders = [
      windows("C:\\path\\to\\repo"),
      posix("/path/to/repo"),
    ];

    expect(
      screen.queryByRole("textbox", { name: "Repository folder" }),
    ).toBeNull();
    expect(commands()).toEqual(placeholders);
    expect(step("Repository").getByText("PowerShell")).toBeTruthy();
    expect(step("Repository").getByText("macOS / Linux")).toBeTruthy();

    await type("/home/dev/demo");
    expect(commands()).toEqual([posix("/home/dev/demo")]);
    // The command drops the same surrounding spaces as Add repository does.
    await type(" /home/dev/demo");
    expect(commands()).toEqual([posix("/home/dev/demo")]);
    await type("/home/dev/demo ");
    expect(commands()).toEqual([posix("/home/dev/demo")]);
    expect(await copiedCommand("Copy command")).toBe(posix("/home/dev/demo"));
    state.add.mockResolvedValue({ repositories: [] });
    await fireEvent.click(
      screen.getByRole("button", { name: "Add repository" }),
    );
    expect(state.add.mock.lastCall?.[0]).toEqual({ path: "/home/dev/demo" });
    await type("//server/share");
    expect(commands()).toEqual([
      windows("//server/share"),
      posix("//server/share"),
    ]);
    await type("~");
    expect(commands()).toEqual([windows("~"), posix("~")]);
    await type("~/repo");
    expect(commands()).toEqual([windows("~/repo"), posix("~/repo")]);
    await type("C:\\work\\app");
    expect(commands()).toEqual([
      windows("C:\\work\\app"),
      posix("'C:\\work\\app'"),
    ]);
    expect(step("Repository").getByText("Git Bash")).toBeTruthy();
    await type("  ");
    expect(commands()).toEqual(placeholders);
  });

  it("guides an empty repository until HEAD has a commit", async () => {
    state.repos = [
      {
        ...defaultRepos()[0],
        head_sha: "",
        head_subject: "",
        no_commits: true,
      },
    ];
    render(FirstReview);
    expect(
      await screen.findByText(
        "Commit something to the checked-out branch before starting a review.",
      ),
    ).toBeTruthy();
    expect(
      screen.queryByRole("button", { name: "Review latest commit" }),
    ).toBeNull();

    state.repos = defaultRepos();
    await fireEvent.focus(window);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Review latest commit" }),
    );
    expect(state.review).toHaveBeenCalledWith({
      root_path: "/project",
      request_id: expect.any(String),
    });
  });

  it.each([
    ["paused", { paused: true }],
    ["missing hook", { post_commit_hook: false }],
  ])("guides an empty repository with a %s", async (_name, change) => {
    state.repos = [
      { ...defaultRepos()[0], ...change, head_sha: "", no_commits: true },
    ];
    render(FirstReview);
    expect(
      await screen.findByText(
        "Commit something to the checked-out branch before starting a review.",
      ),
    ).toBeTruthy();
  });

  it("takes the guidance from the resume response, not a second list load", async () => {
    state.repos = [{ ...defaultRepos()[0], paused: true, head_sha: "" }];
    state.setPaused.mockResolvedValue({
      repositories: [{ ...defaultRepos()[0], head_sha: "", no_commits: true }],
    });
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Resume" }),
    );
    await screen.findByText(/Commit something to the checked-out branch/);
    expect(state.load).toHaveBeenCalledTimes(1);
    expect(
      screen.queryByRole("button", { name: "Review latest commit" }),
    ).toBeNull();
  });

  it("guides an empty hooked repository while no automatic agent runs", async () => {
    state.automaticAvailable = false;
    state.repos = [{ ...defaultRepos()[0], head_sha: "", no_commits: true }];
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(
      screen.getByText(/Commit something to the checked-out branch/),
    ).toBeTruthy();
  });

  it("guides a ready card whose branch becomes unborn", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      render(FirstReview);
      await screen.findByRole("button", { name: "Review latest commit" });
      state.repos = [{ ...defaultRepos()[0], head_sha: "", no_commits: true }];
      await vi.advanceTimersByTimeAsync(5000);
      await screen.findByText(/Commit something to the checked-out branch/);
      expect(
        screen.queryByRole("button", { name: "Review latest commit" }),
      ).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it("keeps the review button when Git fails for another reason", async () => {
    state.repos = [{ ...defaultRepos()[0], head_sha: "", head_subject: "" }];
    render(FirstReview);
    expect(
      await screen.findByRole("button", { name: "Review latest commit" }),
    ).toBeTruthy();
    expect(
      screen.queryByText(/Commit something to the checked-out branch/),
    ).toBeNull();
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
    expect(state.review).toHaveBeenCalledWith({
      root_path: "/project",
      request_id: expect.any(String),
    });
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
          expect(jobs.repositoryReviewFailures.get("/project")).toEqual({
            message: "Review unavailable",
            retry: undefined,
          }),
        );
      } else if (placement === "mounted") {
        expect(
          await screen.findByText("/project: Review unavailable"),
        ).toBeTruthy();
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
      expect(
        await screen.findByText("/project: Review unavailable"),
      ).toBeVisible();
      if (!overlap) await fireEvent.click(buttons[1]);
      expect(state.review).toHaveBeenCalledTimes(2);
      expect(screen.getByText("/project: Review unavailable")).toBeVisible();
      accepted.resolve({ queued: true, reason: "" });
      await waitFor(() =>
        expect(jobs.isRepositoryReviewPending("/other")).toBe(false),
      );
      view.unmount();
      expect(jobs.repositoryReviewFailures.get("/project")?.message).toBe(
        "Review unavailable",
      );
      expect(jobs.repositoryReviewFailures.has("/other")).toBe(false);
    },
  );

  // Retry classification lives in one place, so every failure kind runs
  // against one action and each other action runs one retryable failure.
  it.each([
    ...Object.keys(failures).map((kind) => ["add", kind]),
    ...["hook", "resume", "review"].map((name) => [name, "daemon failure"]),
  ] as [keyof typeof actions, keyof typeof failures][])(
    "%s offers Retry after a %s and resends the same request",
    async (name, kind) => {
      const action = actions[name];
      const mock = action.mock();
      mock.mockReset().mockRejectedValueOnce(failures[kind]());
      mock.mockReturnValueOnce(new Promise(() => {}));
      await action.start();
      const message =
        kind === "dropped connection" ? action.message : "database is locked";
      expect(await screen.findByText(message, { exact: false })).toBeTruthy();
      await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
      await waitFor(() => expect(mock).toHaveBeenCalledTimes(2));
      expect(mock.mock.calls[1]?.[0]).toEqual(mock.mock.calls[0]?.[0]);
      expect(screen.queryByText(message, { exact: false })).toBeNull();
    },
  );

  it.each([
    ["setup", { automaticAvailable: false }, {}],
    ["paused", {}, { paused: true }],
    ["hook-missing setup", {}, { post_commit_hook: false }],
  ] as const)(
    "keeps a failed review's error and Retry once the page shows %s",
    async (_, status, repo) => {
      state.review
        .mockReset()
        .mockRejectedValueOnce(httpFailure(503, "no agent"));
      const view = render(FirstReview);
      await fireEvent.click(
        await screen.findByRole("button", { name: "Review latest commit" }),
      );
      await screen.findByText("/project: no agent", { exact: false });
      view.unmount();
      Object.assign(state, status);
      state.repos = [{ ...defaultRepos()[0], ...repo }];
      render(FirstReview);
      expect(
        await screen.findByText("/project: no agent", { exact: false }),
      ).toBeVisible();
      expect(screen.getByRole("button", { name: "Retry" })).toBeVisible();
    },
  );

  it("drops a failed add's Retry once the path changes", async () => {
    actions.add
      .mock()
      .mockReset()
      .mockRejectedValueOnce(failures["dropped connection"]());
    await actions.add.start();
    expect(await screen.findByText(actions.add.message)).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry" })).toBeTruthy();
    await fireEvent.input(
      screen.getByRole("textbox", { name: "Repository path" }),
      { target: { value: "/second" } },
    );
    expect(screen.queryByText(actions.add.message)).toBeNull();
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
    expect(actions.add.mock()).toHaveBeenCalledTimes(1);
  });

  it("offers no Retry for an add error that needs a change", async () => {
    actions.add
      .mock()
      .mockReset()
      .mockRejectedValueOnce(httpFailure(400, "Fix the problem first."));
    await actions.add.start();
    expect(await screen.findByText("Fix the problem first.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  });

  it.each(["add", "hook"] as const)(
    "%s offers no Retry after a 422 and clears it once set up elsewhere",
    async (name) => {
      const action = actions[name];
      action
        .mock()
        .mockRejectedValueOnce(httpFailure(422, "Run roborev init."));
      await action.start();
      expect(await screen.findByText("Run roborev init.")).toBeTruthy();
      expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();

      state.repos = defaultRepos();
      window.dispatchEvent(new Event("focus"));
      expect(await screen.findByText("No reviews yet")).toBeTruthy();
      expect(screen.queryByText("Run roborev init.")).toBeNull();
      expect(screen.queryByText("Hook missing")).toBeNull();
    },
  );

  it.each(["~/project", "/work/linked"])(
    "clears the refusal to add %s once a repository is registered",
    async (typed) => {
      state.repos = [];
      state.add.mockRejectedValueOnce(httpFailure(422, "Run roborev init."));
      render(FirstReview);
      await fireEvent.input(
        await screen.findByRole("textbox", { name: "Repository path" }),
        { target: { value: typed } },
      );
      await fireEvent.click(
        screen.getByRole("button", { name: "Add repository" }),
      );
      expect(await screen.findByText("Run roborev init.")).toBeTruthy();

      state.repos = defaultRepos();
      window.dispatchEvent(new Event("focus"));
      expect(await screen.findByText("No reviews yet")).toBeTruthy();
      expect(screen.queryByText(/Run roborev init\./)).toBeNull();
    },
  );

  it("clears a refused hook install on the ready screen once set up elsewhere", async () => {
    const other = {
      name: "other",
      root_path: "/other",
      paused: false,
      post_commit_hook: false,
    };
    state.repos = [...defaultRepos(), other];
    state.add.mockRejectedValueOnce(httpFailure(422, "Run roborev init."));
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Install hook" }),
    );
    expect(await screen.findByText("Run roborev init.")).toBeTruthy();

    state.repos = [...defaultRepos(), { ...other, post_commit_hook: true }];
    window.dispatchEvent(new Event("focus"));
    await waitFor(() =>
      expect(screen.queryByText("Run roborev init.")).toBeNull(),
    );
    expect(screen.queryByText("Hook missing")).toBeNull();
  });

  it("reuses a lost review's request ID and starts a new one after a refusal or success", async () => {
    state.review
      .mockReset()
      .mockResolvedValueOnce({ queued: false, reason: "Busy" })
      .mockRejectedValueOnce(
        new NetworkRequestError(new TypeError("Failed to fetch")),
      )
      .mockResolvedValue({ queued: true, reason: "" });
    render(FirstReview);
    const press = async (calls: number) => {
      await fireEvent.click(
        await screen.findByRole("button", { name: "Review latest commit" }),
      );
      await waitFor(() => expect(state.review).toHaveBeenCalledTimes(calls));
    };
    await press(1);
    await screen.findByText("/project: Busy");
    await press(2);
    await screen.findByText("/project: Could not confirm the review started.");
    await press(3);
    await waitFor(() =>
      expect(jobs.repositoryReviewFailures.has("/project")).toBe(false),
    );
    await waitFor(() =>
      expect(jobs.isRepositoryReviewPending("/project")).toBe(false),
    );
    await press(4);
    const ids = state.review.mock.calls.map((call) => call[0].request_id);
    expect(ids[1]).not.toBe(ids[0]);
    expect(ids[2]).toBe(ids[1]);
    expect(ids[3]).not.toBe(ids[2]);
  });

  it("retries the failed add path and keeps its error after the list includes it", async () => {
    state.automaticAvailable = false;
    state.repos = [];
    state.add
      .mockReset()
      .mockRejectedValueOnce(
        new NetworkRequestError(new TypeError("Failed to fetch")),
      )
      .mockRejectedValueOnce(httpFailure(400, "Checkout moved."));
    render(FirstReview);
    const input = await screen.findByRole("textbox", {
      name: "Repository path",
    });
    await fireEvent.input(input, { target: { value: "/first" } });
    await fireEvent.click(
      screen.getByRole("button", { name: "Add repository" }),
    );
    await screen.findByText("Could not add the repository.");

    const other = {
      name: "other",
      root_path: "/other",
      paused: false,
      post_commit_hook: false,
    };
    state.repos = [other];
    window.dispatchEvent(new Event("focus"));
    expect(
      await screen.findByText("/first: Could not add the repository."),
    ).toBeVisible();
    expect(
      screen.queryByRole("textbox", { name: "Repository path" }),
    ).toBeNull();

    state.repos = [other, { ...other, name: "first", root_path: "/first" }];
    const loads = state.load.mock.calls.length;
    window.dispatchEvent(new Event("focus"));
    await waitFor(() =>
      expect(state.load.mock.calls.length).toBeGreaterThan(loads),
    );
    expect(await screen.findAllByText("first")).not.toHaveLength(0);
    expect(
      screen.getByText("/first: Could not add the repository."),
    ).toBeVisible();
    await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    await waitFor(() => expect(state.add).toHaveBeenCalledTimes(2));
    expect(state.add.mock.calls[1]?.[0]).toEqual({ path: "/first" });
    expect(await screen.findByText("/first: Checkout moved.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  });

  it.each([
    {
      action: "install",
      button: "Install hook",
      mock: () => state.add,
      repo: { paused: false, post_commit_hook: false },
    },
    {
      action: "resume",
      button: "Resume",
      mock: () => state.setPaused,
      repo: { paused: true, post_commit_hook: true },
    },
  ])(
    "keeps a failed $action visible after another repository succeeds",
    async ({ button, mock, repo }) => {
      state.automaticAvailable = false;
      const first = { name: "first", root_path: "/first", ...repo };
      const second = { name: "second", root_path: "/second", ...repo };
      state.repos = [first, second];
      mock()
        .mockReset()
        .mockRejectedValueOnce(httpFailure(500, "database is locked"))
        .mockImplementationOnce(async () => {
          state.repos = [
            first,
            { ...second, paused: false, post_commit_hook: true },
          ];
          return { repositories: state.repos };
        });
      render(FirstReview);
      const buttons = await screen.findAllByRole("button", { name: button });
      await fireEvent.click(buttons[0]);
      await screen.findByText("database is locked");
      await fireEvent.click(buttons[1]);
      await waitFor(() => expect(mock()).toHaveBeenCalledTimes(2));
      await waitFor(() =>
        expect(step("Repository").getByText("1 added")).toBeTruthy(),
      );
      expect(screen.getByText("database is locked")).toBeVisible();
      expect(screen.getByRole("button", { name: "Retry" })).toBeVisible();
      expect(screen.getAllByRole("button", { name: button })).toHaveLength(1);
    },
  );

  it("keeps a lost Resume's error and Retry after a refresh shows it applied", async () => {
    state.automaticAvailable = false;
    state.repos = [{ ...defaultRepos()[0], paused: true }];
    state.setPaused.mockReset().mockImplementationOnce(async () => {
      state.repos = defaultRepos();
      throw new NetworkRequestError(new TypeError("Failed to fetch"));
    });
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Resume" }),
    );
    await screen.findByText("Could not resume reviews.", { exact: false });
    window.dispatchEvent(new Event("focus"));
    await waitFor(() =>
      expect(step("Repository").getByText("1 added")).toBeTruthy(),
    );
    expect(
      screen.getByText("Could not resume reviews.", { exact: false }),
    ).toBeVisible();
    expect(screen.getByRole("button", { name: "Retry" })).toBeVisible();
    expect(screen.queryByRole("button", { name: "Resume" })).toBeNull();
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
    expect(
      screen.getByRole("button", { name: "Copy command: roborev review" }),
    ).toBeTruthy();
  });

  function renderSignedOut(signedOut = "codex") {
    state.automaticAvailable = false;
    state.automaticSignIn = `${signedOut} isn't signed in. Sign in to its CLI.`;
    state.repos = [];
    return render(FirstReview);
  }
  const offerButton = (agent = "claude-code") =>
    screen.findByRole("button", { name: `Review with ${agent}` });
  const override = (key: string, value: string) => ({ key, label: key, value });
  // Codex is signed out, and one reasoning level names a third agent.
  it.each([
    {
      from: "codex",
      offered: "claude-code",
      current: settings(),
      model: "",
      kept: [
        override("review_agent_low", "gemini"),
        override("review_backup_agent", "codex"),
        override("review_backup_model", "gpt-test"),
        override("fix_model_fast", "gpt-test"),
        override("fix_agent_high", "codex"),
      ],
      dropped: [
        override("review_model_low", "gemini-test"),
        override("review_model_medium", "gpt-test"),
        override("review_model_high", "gpt-test"),
      ],
    },
    {
      from: "claude-code",
      offered: "codex",
      current: {
        ...settings(""),
        default_agent: "claude",
        agents: [
          { name: "codex", available: true },
          { name: "claude-code", available: true, sign_in_needed: true },
        ],
      },
      model: "",
      kept: [
        override("review_agent_medium", "codex"),
        override("review_backup_agent", "claude"),
        override("fix_agent_high", "claude"),
      ],
      dropped: [
        override("review_model_fast", "opus-test"),
        override("review_model_max", "opus-test"),
      ],
    },
  ])(
    "switches from $from to $offered, keeping $kept.0.key and $kept.1.key",
    async ({ from, offered, current, model, kept, dropped }) => {
      state.editSettings = true;
      state.getSettings.mockResolvedValue({
        ...current,
        overrides: [...kept, ...dropped],
      });
      state.recheck.mockResolvedValue(false);
      state.automaticAgent = from;
      renderSignedOut(from);

      const button = await offerButton(offered);
      expect(button).toBeEnabled();
      expect(
        screen.getByText(
          `${offered} is also installed. Reviewing with it makes it your ` +
            "default review agent and clears your review model settings.",
        ),
      ).toBeTruthy();
      expect(screen.getByRole("link", { name: "Agent settings" })).toBeTruthy();
      expect(screen.getByRole("button", { name: "Check again" })).toBeTruthy();
      await fireEvent.click(button);

      expect(
        await screen.findByText("Couldn't check for agents. Try again."),
      ).toBeTruthy();
      expect(state.putSettings.mock.calls[0]?.[0]).toEqual({
        revision: "test-revision",
        review: { agent: offered, model, reasoning: "high" },
        overrides: kept,
      });
      expect(state.putSettings.mock.invocationCallOrder[0]).toBeLessThan(
        state.recheck.mock.invocationCallOrder[0]!,
      );
    },
  );

  it("says when the switch can't be saved and lets it be retried", async () => {
    state.editSettings = true;
    state.putSettings.mockRejectedValue(httpFailure(409, "stale revision"));
    renderSignedOut();

    await fireEvent.click(await offerButton());

    expect(
      await screen.findByText("Couldn't switch the review agent. Try again."),
    ).toBeTruthy();
    expect(await offerButton()).toBeEnabled();
    expect(state.recheck).not.toHaveBeenCalled();
  });

  // One reasoning level still names the signed-out agent.
  const levelNames = (agent: string, from = agent) => ({
    ...settings(""),
    default_agent: from,
    agents: ["codex", "claude-code"].map((name) => ({
      name,
      available: true,
      sign_in_needed: name === from,
    })),
    overrides: [override("review_agent_high", agent)],
  });

  it.each([
    ["the other agent is missing", settings("codex", { available: false })],
    [
      "the other agent is signed out",
      settings("codex", { sign_in_needed: true }),
    ],
    ["a third agent is the default", settings("gemini")],
    ["the other agent is already the default", settings("claude-code")],
    ["the signed-out agent is a third one", settings("gemini"), "gemini"],
    ["a reasoning level names codex", levelNames("codex")],
    [
      "a reasoning level names claude-code",
      levelNames("claude-code"),
      "claude-code",
    ],
    [
      "a reasoning level names claude",
      levelNames("claude", "claude-code"),
      "claude-code",
    ],
  ])("has no switch button when %s", async (_, current, from = "codex") => {
    state.editSettings = true;
    state.getSettings.mockResolvedValue(current);
    state.automaticAgent = from;
    renderSignedOut(from);
    await screen.findByText("Sign-in needed");
    await new Promise((resolve) => setTimeout(resolve));

    expect(screen.queryByRole("button", { name: /Review with/ })).toBeNull();
    expect(screen.queryByText(/is also installed/)).toBeNull();
  });
});
