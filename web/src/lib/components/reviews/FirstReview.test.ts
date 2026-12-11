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
import { NetworkRequestError } from "../../api/effect-errors";
import FirstReview from "./FirstReview.svelte";

const state = vi.hoisted(() => ({
  manualAvailable: true,
  automaticAvailable: true,
  statusKnown: true,
  automaticSignIn: "",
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
      getAutomaticReviewAgentSignIn: () => state.automaticSignIn,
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
  state.automaticSignIn = "";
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
  it("asks for an agent when none can run, even with a repository", async () => {
    state.manualAvailable = false;
    state.automaticAvailable = false;
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    expect(step("Review agent").getByText("No review agent")).toBeTruthy();
    expect(
      step("Review agent").getByText("After installing, click Check again."),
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
      expect(agentStep.getByText(/This warning clears/)).toBeTruthy();
      expect(
        agentStep.getByRole("link", { name: "Agent settings" }),
      ).toBeTruthy();
      expect(agentStep.queryByRole("link", { name: /Install/ })).toBeNull();
      expect(
        agentStep.queryByRole("button", { name: "Check again" }),
      ).toBeNull();
      expect(agentStep.queryByText("roborev daemon restart")).toBeNull();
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
      step("Repository").getByText("cd '/work/my repo' && roborev init"),
    ).toBeTruthy();
    expect(
      step("Repository").queryByText("Or run in the repository:"),
    ).toBeNull();
    expect(step("Repository").getByText("Hook missing")).toBeTruthy();
  });

  it("shows a failed Windows repository's PowerShell and Git Bash commands once each", async () => {
    state.repos = [
      {
        ...defaultRepos()[0],
        root_path: "C:/work/app",
        post_commit_hook: false,
      },
    ];
    state.add.mockRejectedValue(
      httpFailure(409, "Hook is not a shell script."),
    );
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Install hook" }),
    );
    expect(await screen.findByText(/not a shell script/)).toBeTruthy();
    expect(
      step("Repository").getByText(
        "Set-Location -LiteralPath 'C:/work/app'; if ($?) { roborev init }",
      ),
    ).toBeTruthy();
    expect(
      step("Repository").getByText("cd C:/work/app && roborev init"),
    ).toBeTruthy();
  });

  it("keeps a command below only for repositories whose install hasn't failed", async () => {
    state.repos = [
      {
        ...defaultRepos()[0],
        name: "app",
        root_path: "/work/app",
        post_commit_hook: false,
      },
      {
        ...defaultRepos()[0],
        name: "lib",
        root_path: "/work/lib",
        post_commit_hook: false,
      },
    ];
    state.add.mockRejectedValue(
      httpFailure(409, "Hook is not a shell script."),
    );
    render(FirstReview);
    const install = async (index: number) =>
      fireEvent.click(
        (await screen.findAllByRole("button", { name: "Install hook" }))[index],
      );
    await install(0);
    expect(await screen.findByText(/not a shell script/)).toBeTruthy();
    expect(
      step("Repository").getByText("cd /work/app && roborev init"),
    ).toBeTruthy();
    expect(
      step("Repository").getByText("Or run in the repository:"),
    ).toBeTruthy();
    expect(
      step("Repository").getByText("cd /work/lib && roborev init"),
    ).toBeTruthy();
    expect(
      step("Repository").queryByRole("textbox", { name: "Repository folder" }),
    ).toBeNull();

    await install(1);
    await waitFor(() =>
      expect(screen.getAllByText(/not a shell script/)).toHaveLength(2),
    );
    expect(
      step("Repository").getByText("cd /work/lib && roborev init"),
    ).toBeTruthy();
    expect(
      step("Repository").queryByText("Or run in the repository:"),
    ).toBeNull();
  });

  it("keeps the folder field from repeating a failed repository's command", async () => {
    const roots = ["/work/app", "C:/Work/App", "/work/lib", "/work/docs"];
    state.repos = roots.map((root_path, i) => ({
      ...defaultRepos()[0],
      name: `repo${i}`,
      root_path,
      post_commit_hook: false,
    }));
    state.add.mockRejectedValue(
      httpFailure(409, "Hook is not a shell script."),
    );
    render(FirstReview);
    await screen.findByText("Set up automatic reviews");
    const folder = step("Repository").getByRole("textbox", {
      name: "Repository folder",
    });
    const type = (value: string) =>
      fireEvent.input(folder, { target: { value } });
    const copied = () => copiedCommand("Copy command (macOS / Linux)");
    const placeholder = "cd /path/to/repo && roborev init";

    await type("/work/app");
    expect(await copied()).toBe("cd /work/app && roborev init");
    const buttons = await screen.findAllByRole("button", {
      name: "Install hook",
    });
    await fireEvent.click(buttons[0]);
    await fireEvent.click(buttons[1]);
    await waitFor(() =>
      expect(screen.getAllByText(/not a shell script/)).toHaveLength(2),
    );
    const above = (name: string) => {
      expect(
        step("Repository").getByText(`${name}'s command is above.`),
      ).toBeTruthy();
      expect(
        step("Repository").queryByRole("button", {
          name: "Copy command (macOS / Linux)",
        }),
      ).toBeNull();
      expect(step("Repository").queryByText(placeholder)).toBeNull();
    };
    above("repo0");
    expect(
      step("Repository").getByText("cd /work/app && roborev init"),
    ).toBeTruthy();
    expect((folder as HTMLInputElement).value).toBe("/work/app");

    for (const value of ["/work/app/", "C:/WORK/APP"]) {
      await type(value);
      above(value === "/work/app/" ? "repo0" : "repo1");
    }
    await type("c:\\work\\app\\");
    above("repo1");
    await type("/work/app2");
    expect(await copied()).toBe("cd /work/app2 && roborev init");
    await type("/Work/App");
    expect(await copied()).toBe("cd /Work/App && roborev init");
  });

  it("keeps a failed repository's command in place while its Retry runs", async () => {
    state.repos = [
      { ...defaultRepos()[0], root_path: "/work/app", post_commit_hook: false },
    ];
    state.add.mockRejectedValueOnce(
      httpFailure(409, "Hook is not a shell script."),
    );
    render(FirstReview);
    await fireEvent.click(
      await screen.findByRole("button", { name: "Install hook" }),
    );
    expect(await screen.findByText(/not a shell script/)).toBeTruthy();
    state.add.mockImplementationOnce(() => new Promise(() => {}));
    await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(
      step("Repository").getByRole("button", { name: "Installing..." }),
    ).toBeTruthy();
    expect(
      step("Repository").getByText("cd /work/app && roborev init"),
    ).toBeTruthy();
    expect(
      step("Repository").queryByText("Or run in the repository:"),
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
    state.add.mockImplementationOnce(() => new Promise(() => {}));
    await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(state.add).toHaveBeenCalledTimes(2);
    expect(step("Repository").getByText("Hook missing")).toBeTruthy();
    expect(
      step("Repository").getByRole("button", { name: "Installing..." }),
    ).toBeTruthy();
    expect(step("Repository").queryByText("1 added")).toBeNull();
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
});
