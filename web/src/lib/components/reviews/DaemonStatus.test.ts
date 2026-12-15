import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/svelte";
import { Effect } from "effect";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { makeTestAppRuntime } from "../../testing/runtime";
import { createDaemonStore as createRealDaemonStore } from "../../stores/roborev/daemon.svelte";
import DaemonStatus from "./DaemonStatus.svelte";

type DaemonStoreStub = {
  isAvailable: () => boolean;
  getReviewAgentsAvailable: () => boolean;
  getReviewAgentSignIn: () => string;
  getReviewAgentSignInUnknown: () => boolean;
  getAutomaticReviewAgentsAvailable: () => boolean;
  getReviewAgentsChecking: () => boolean;
  getAutomaticReviewAgentSignIn?: () => string;
  getVersion: () => string;
  getActiveWorkers: () => number;
  getMaxWorkers: () => number;
  getQueuedJobs: () => number;
  getRunningJobs: () => number;
  getCompletedJobs: () => number;
  getFailedJobs: () => number;
  checkHealth: () => Promise<void>;
  isRechecking: () => boolean;
  recheckAgents: () => Promise<boolean>;
};

const state = {
  daemon: null as DaemonStoreStub | null,
  filteredCounts: undefined as
    | { queued: number; running: number; done: number; failed: number }
    | undefined,
  filteredScope: false,
  editSettings: true,
  firstReview: false,
};

vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    getCapabilities: () => ({ editSettings: state.editSettings }),
    roborevDaemon: state.daemon,
    roborevJobs: {
      getFilteredStatusCounts: () => state.filteredCounts,
      usesFilteredStatusCounts: () => state.filteredScope,
      isFirstReviewEligible: () => state.firstReview,
    },
  }),
}));

function createDaemonStore(version: string): DaemonStoreStub {
  return {
    isAvailable: () => true,
    getReviewAgentsAvailable: () => true,
    getReviewAgentSignIn: () => "",
    getReviewAgentSignInUnknown: () => false,
    getAutomaticReviewAgentsAvailable: () => true,
    getReviewAgentsChecking: () => false,
    getVersion: () => version,
    getActiveWorkers: () => 1,
    getMaxWorkers: () => 4,
    getQueuedJobs: () => 2,
    getRunningJobs: () => 1,
    getCompletedJobs: () => 5,
    getFailedJobs: () => 0,
    checkHealth: vi.fn(async () => undefined),
    isRechecking: () => false,
    recheckAgents: vi.fn(async () => true),
  };
}

describe("DaemonStatus", () => {
  beforeEach(() => {
    state.daemon = createDaemonStore("v0.52.0");
  });

  afterEach(() => {
    cleanup();
    state.daemon = null;
    state.filteredCounts = undefined;
    state.filteredScope = false;
    state.editSettings = true;
    state.firstReview = false;
  });

  it.each([
    {
      signIn: "",
      title: "No review agent",
      text: "No review agent",
    },
    {
      signIn: "acp.my`bot isn't signed in. Run `codex login`.",
      title: "Sign-in needed",
      text: "acp.my`bot isn't signed in. Run codex login.",
    },
  ])("shows that no review agent can run: $text", ({ signIn, title, text }) => {
    state.daemon = {
      ...createDaemonStore("v1"),
      getReviewAgentsAvailable: () => false,
      getReviewAgentSignIn: () => signIn,
    };
    render(DaemonStatus);
    const indicator = screen.getByTitle(title);
    expect(indicator).toHaveTextContent(text);
    expect(indicator).toHaveClass("no-agent");
  });

  it("says the sign-in couldn't be checked, not that it's needed", () => {
    state.daemon = {
      ...createDaemonStore("v1"),
      getReviewAgentsAvailable: () => false,
      getReviewAgentSignIn: () => "claude-code's sign-in couldn't be checked.",
      getReviewAgentSignInUnknown: () => true,
    };
    render(DaemonStatus);
    const indicator = screen.getByTitle("Sign-in unknown");
    expect(indicator).toHaveTextContent(
      "claude-code's sign-in couldn't be checked.",
    );
    expect(screen.queryByTitle("Sign-in needed")).toBeNull();
    expect(screen.getByText("Check again")).toBeTruthy();
  });

  it("says the first agent check is running instead of that no agent can run", () => {
    state.daemon = {
      ...createDaemonStore("v1"),
      getReviewAgentsAvailable: () => false,
      getAutomaticReviewAgentsAvailable: () => false,
      getReviewAgentsChecking: () => true,
    };
    render(DaemonStatus);
    const indicator = screen.getByTitle("Checking agent");
    expect(indicator).not.toHaveClass("no-agent");
    expect(indicator).toHaveClass("checking");
    expect(screen.queryByText("Check again")).toBeNull();
  });

  it.each([
    { firstReview: true, shown: "Sign-in needed" },
    { firstReview: false, shown: "isn't signed in. Run claude auth login." },
  ])(
    "shortens the sign-in label only when the first-review page repeats it: $firstReview",
    ({ firstReview, shown }) => {
      const signIn = "claude-code isn't signed in. Run `claude auth login`.";
      state.firstReview = firstReview;
      state.daemon = {
        ...createDaemonStore("v1"),
        getReviewAgentsAvailable: () => false,
        getAutomaticReviewAgentsAvailable: () => false,
        getReviewAgentSignIn: () => signIn,
        getAutomaticReviewAgentSignIn: () => signIn,
      };
      render(DaemonStatus);
      expect(screen.getByTitle("Sign-in needed")).toHaveTextContent(shown);
    },
  );

  it("does not prepend another v when the daemon version already has one", () => {
    render(DaemonStatus);

    expect(screen.getByTitle("Daemon version").textContent).toBe("v0.52.0");
  });

  it("prepends v when the daemon version is returned without one", () => {
    state.daemon = createDaemonStore("0.52.0");

    render(DaemonStatus);

    expect(screen.getByTitle("Daemon version").textContent).toBe("v0.52.0");
  });

  it("shows counts from the filtered jobs view when available", () => {
    state.filteredScope = true;
    state.filteredCounts = { queued: 1, running: 0, done: 3, failed: 2 };

    render(DaemonStatus);

    expect(screen.getByTitle("Queued").textContent?.trim()).toBe("1 queued");
    expect(screen.getByTitle("Running").textContent?.trim()).toBe("0 running");
    expect(screen.getByTitle("Done").textContent?.trim()).toBe("3 done");
    expect(screen.getByTitle("Failed").textContent?.trim()).toBe("2 failed");
  });

  it("does not fall back to daemon totals before scoped counts are available", () => {
    state.filteredScope = true;
    state.daemon = {
      ...createDaemonStore("v0.52.0"),
      getFailedJobs: () => 9,
    };

    render(DaemonStatus);

    expect(screen.getByTitle("Failed").textContent?.trim()).toBe("-- failed");
  });

  describe("Check again", () => {
    let runtime: ReturnType<typeof makeTestAppRuntime>;
    let agents: boolean;
    let automaticAgents: boolean | undefined;
    let recheck: ReturnType<typeof vi.fn>;

    function status() {
      return {
        review_agents_available: agents,
        automatic_review_agents_available: automaticAgents ?? agents,
        active_workers: 0,
        canceled_jobs: 0,
        completed_jobs: 0,
        failed_jobs: 0,
        max_workers: 4,
        queued_jobs: 0,
        running_jobs: 0,
        version: "v1",
      };
    }

    async function realStore() {
      const store = createRealDaemonStore({
        getStatus: vi.fn(async () => status()) as never,
        recheckAgents: recheck as never,
        runtime,
      });
      state.daemon = store as never;
      store.checkHealth();
      await waitFor(() => expect(store.isAvailable()).toBe(true));
      return store;
    }

    const button = () => screen.queryByRole("button", { name: /Check/ });

    beforeEach(() => {
      runtime = makeTestAppRuntime();
      agents = false;
      automaticAgents = undefined;
      recheck = vi.fn().mockResolvedValue({});
    });

    afterEach(async () => {
      await Effect.runPromise(runtime.disposeEffect);
    });

    it("shows the button only without an agent for a local browser", async () => {
      await realStore();
      render(DaemonStatus);
      expect(button()).toBeTruthy();
      cleanup();
      state.editSettings = false;
      render(DaemonStatus);
      expect(button()).toBeNull();
      cleanup();
      state.editSettings = true;
      agents = true;
      await realStore();
      render(DaemonStatus);
      expect(button()).toBeNull();
    });

    it("leaves the button to the first-review page while it shows", async () => {
      await realStore();
      state.firstReview = true;
      render(DaemonStatus);
      expect(button()).toBeNull();
    });

    it("keeps the button when the first-review page has none because only the manual agent is missing", async () => {
      automaticAgents = true;
      await realStore();
      state.firstReview = true;
      render(DaemonStatus);
      expect(button()).toBeTruthy();
    });

    it("offers a recheck after earlier reviews when only the automatic agent is missing", async () => {
      agents = true;
      automaticAgents = false;
      recheck.mockRejectedValueOnce(new Response(null, { status: 504 }));
      await realStore();
      render(DaemonStatus);
      expect(screen.getByTitle("Connected")).toBeTruthy();

      await fireEvent.click(button()!);
      await screen.findByText("Couldn't check for agents. Try again.");
      expect(button()).toHaveTextContent("Check again");
    });

    it("rechecks once, reads Checking..., and turns Connected", async () => {
      let release: (() => void) | undefined;
      recheck.mockImplementation(
        () =>
          new Promise((resolve) => {
            release = () => resolve({});
          }),
      );
      await realStore();
      render(DaemonStatus);
      await fireEvent.click(button()!);
      await fireEvent.click(button()!);
      expect(recheck).toHaveBeenCalledTimes(1);
      expect(button()).toHaveTextContent("Checking...");
      expect(button()).toBeDisabled();

      agents = true;
      release?.();
      await waitFor(() => expect(button()).toBeNull());
      expect(screen.getByTitle("Connected")).toBeTruthy();
    });

    it("keeps the disabled button when a poll finds an agent mid-click", async () => {
      let release: (() => void) | undefined;
      recheck.mockImplementation(
        () =>
          new Promise((resolve) => {
            release = () => resolve({});
          }),
      );
      const store = await realStore();
      render(DaemonStatus);
      await fireEvent.click(button()!);
      agents = true;
      store.checkHealth();
      await waitFor(() => expect(screen.getByTitle("Connected")).toBeTruthy());
      expect(button()).toHaveTextContent("Checking...");
      expect(button()).toBeDisabled();

      release?.();
      await waitFor(() => expect(button()).toBeNull());
    });

    it("shows an error on failure and clears it on the next click", async () => {
      recheck.mockRejectedValueOnce(new Response(null, { status: 504 }));
      await realStore();
      render(DaemonStatus);
      await fireEvent.click(button()!);
      await screen.findByText("Couldn't check for agents. Try again.");
      expect(button()).toHaveTextContent("Check again");

      let release: (() => void) | undefined;
      recheck.mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            release = () => resolve({});
          }),
      );
      await fireEvent.click(button()!);
      expect(
        screen.queryByText("Couldn't check for agents. Try again."),
      ).toBeNull();
      release?.();
      await waitFor(() => expect(button()).toHaveTextContent("Check again"));
    });

    it("shows no error when a 504 is followed by a healthy status", async () => {
      recheck.mockRejectedValueOnce(new Response(null, { status: 504 }));
      await realStore();
      render(DaemonStatus);
      agents = true;
      await fireEvent.click(button()!);
      await waitFor(() => expect(button()).toBeNull());
      expect(
        screen.queryByText("Couldn't check for agents. Try again."),
      ).toBeNull();
    });
  });
});
