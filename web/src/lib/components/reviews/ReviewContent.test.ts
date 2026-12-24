import { fireEvent, render, screen } from "@testing-library/svelte";
import { tick } from "svelte";
import { SvelteMap } from "svelte/reactivity";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { ReviewJob } from "../../api/generated/models";
import { makeSettings } from "../../testing/fixtures";
import ReviewContent from "./ReviewContent.svelte";

const state = vi.hoisted(() => ({
  output: "## Review output",
  loading: false,
  notFound: false,
  status: "done",
  error: "",
  loadError: null as string | null,
  job: {} as Partial<ReviewJob>,
  daemonSignIn: "",
  automaticAgent: "codex",
  rerun: vi.fn(),
  getSettings: vi.fn(),
  putSettings: vi.fn(),
  recheck: vi.fn(),
  loadReview: vi.fn(),
  loadComponent: vi.fn(),
}));

vi.mock("../../api/generated/web-ui/web-ui", () => ({
  getWebSettings: state.getSettings,
  putWebSettings: state.putSettings,
}));

vi.mock("../../utils/review-content", () => ({
  loadReviewContentComponent: state.loadComponent,
}));

// Reactive, so a test can select another review while one is shown.
const selected = new SvelteMap<"id", number>();
const errorReports = vi.hoisted(() => vi.fn());
const rendererRetries = vi.hoisted(() => vi.fn());

vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    getCapabilities: () => ({ editSettings: true, rerunJob: true }),
    roborevDaemon: {
      getAutomaticReviewAgentSignIn: () => state.daemonSignIn,
      getAutomaticReviewAgent: () => state.automaticAgent,
      isRechecking: () => false,
      recheckAgents: state.recheck,
    },
    roborevJobs: { rerunJob: state.rerun },
    roborevReview: {
      getOutput: () => state.output,
      isLoading: () => state.loading,
      isReviewNotFound: () => state.notFound,
      reportRendererFailure: errorReports,
      retryRenderer: rendererRetries,
      getSelectedJobId: () => selected.get("id") ?? state.job.id ?? 42,
      loadReview: state.loadReview,
      getSelectedJob: () => ({
        ...state.job,
        id: selected.get("id") ?? state.job.id,
        status: state.status,
        error: state.error,
      }),
      getError: () => state.loadError,
    },
  }),
}));

beforeEach(() => {
  state.loadComponent
    .mockReset()
    .mockRejectedValue(new Error("chunk unavailable"));
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  errorReports.mockReset();
  rendererRetries.mockReset();
  state.output = "## Review output";
  state.loading = false;
  state.notFound = false;
  state.status = "done";
  state.error = "";
  state.loadError = null;
  state.job = {};
  state.daemonSignIn = "";
  state.automaticAgent = "codex";
  selected.clear();
  state.rerun.mockReset();
  state.getSettings.mockReset();
  state.putSettings.mockReset();
  state.recheck.mockReset();
  state.loadReview.mockReset();
});

const codexSignIn = "codex isn't signed in. Run `codex login`.";
const switchError = "Couldn't switch the review agent. Try again.";

function failOnSignIn(job: Partial<ReviewJob> = {}) {
  state.output = "";
  state.notFound = true;
  state.status = "failed";
  state.error = `${codexSignIn}\n\nDetails: exit status 1`;
  state.job = { id: 7, job_type: "review", ...job };
  state.getSettings.mockResolvedValue(
    makeSettings({
      agents: [
        { name: "codex", available: true, sign_in_needed: true },
        { name: "claude-code", available: true },
      ],
    }),
  );
  state.putSettings.mockResolvedValue({});
}

const offerButton = () =>
  screen.findByRole("button", { name: "Review with claude-code" });

describe("ReviewContent", () => {
  it("offers a retry when the rich renderer cannot load", async () => {
    render(ReviewContent);

    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Could not display the review.",
    );
    expect(errorReports).toHaveBeenCalledOnce();
    await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("alert")).toBeInTheDocument();
    expect(rendererRetries).toHaveBeenCalledOnce();
    await vi.waitFor(() => expect(errorReports).toHaveBeenCalledTimes(2));
  });

  it("keeps a renderer failure without output silent", async () => {
    vi.useFakeTimers();
    state.output = "";
    render(ReviewContent);
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(errorReports).not.toHaveBeenCalled();
  });

  it("keeps the failure reason and load error visible after the rich renderer loads", async () => {
    const loaded = Promise.withResolvers<void>();
    state.loadComponent.mockImplementation(async () => {
      loaded.resolve();
      return () => {};
    });
    vi.stubGlobal(
      "requestIdleCallback",
      (callback: IdleRequestCallback): number => {
        callback({ didTimeout: false, timeRemaining: () => 50 });
        return 1;
      },
    );
    vi.stubGlobal("cancelIdleCallback", vi.fn());

    state.output = "";
    state.notFound = true;
    state.status = "failed";
    state.error = "provider rejected the request";
    const first = render(ReviewContent);
    await loaded.promise;
    await tick();
    expect(screen.getByRole("alert")).toHaveTextContent("Review failed");
    expect(screen.getByRole("alert")).toHaveTextContent(state.error);
    first.unmount();

    state.loadError = "Failed to load review";
    state.output = "Existing review output";
    state.status = "done";
    state.notFound = false;
    const second = render(ReviewContent);
    await tick();
    expect(screen.getByRole("alert")).toHaveTextContent(
      "Failed to load review",
    );
    await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(state.loadReview).toHaveBeenCalledExactlyOnceWith(42);
    second.unmount();
  });

  it("shows why a failed review produced no output without counting the agent failure", async () => {
    vi.useFakeTimers();
    state.output = "";
    state.notFound = true;
    state.status = "failed";
    state.error = "agent process exited with status 1";

    render(ReviewContent);

    expect(screen.getByRole("alert")).toHaveTextContent("Review failed");
    expect(screen.getByRole("alert")).toHaveTextContent(
      "agent process exited with status 1",
    );
    expect(screen.queryByText("Review in progress…")).toBeNull();
    await vi.advanceTimersByTimeAsync(0);
    expect(errorReports).not.toHaveBeenCalled();
  });

  it("explains a failed review even when no reason was recorded", () => {
    state.output = "";
    state.notFound = true;
    state.status = "failed";

    render(ReviewContent);

    expect(screen.getByRole("alert")).toHaveTextContent("Review failed");
    expect(screen.getByRole("alert")).toHaveTextContent(
      "The review agent failed before producing output.",
    );
  });

  it("shows the sign-in instruction and keeps stderr under a collapsed Details", () => {
    state.output = "";
    state.notFound = true;
    state.status = "failed";
    state.error =
      "codex isn't signed in. Run `codex login`.\n\nDetails: exit status 1 (parse error: no valid codex --json events) stderr: Error: Not logged in";

    render(ReviewContent);

    const alert = screen.getByRole("alert");
    const details = alert.querySelector("details");
    expect(details).not.toBeNull();
    expect(details).not.toHaveAttribute("open");
    expect(details).toHaveTextContent("Not logged in");
    expect(details?.querySelector("summary")).toHaveTextContent("Details");
    const command = screen.getByText("codex login");
    expect(command.tagName).toBe("CODE");
    expect(command.closest("p")).toHaveTextContent(
      "codex isn't signed in. Run codex login.",
    );
    expect(alert.querySelector("p")).not.toHaveTextContent("Not logged in");
  });

  it("keeps an unrelated error that contains the Details delimiter whole", () => {
    state.output = "";
    state.notFound = true;
    state.status = "failed";
    state.error = "agent: build failed\n\nDetails: exit status 2";

    render(ReviewContent);

    const alert = screen.getByRole("alert");
    expect(alert.querySelector("details")).toBeNull();
    expect(alert.querySelector("p")).toHaveTextContent(
      "agent: build failed Details: exit status 2",
    );
  });

  it("wires AgentOffer to switch agents, rerun the failed job, and recheck daemon agents", async () => {
    failOnSignIn();
    state.daemonSignIn = "gemini isn't signed in.";
    render(ReviewContent);

    await fireEvent.click(await offerButton());

    await vi.waitFor(() =>
      expect(state.rerun).toHaveBeenCalledWith(7, "claude-code"),
    );
    expect(state.recheck).toHaveBeenCalledOnce();
  });

  it.each(["default", "exhaustive"])(
    "offers to switch a failed %s review",
    async (review_type) => {
      failOnSignIn({ review_type });
      render(ReviewContent);

      expect(await offerButton()).toBeEnabled();
    },
  );

  it("clears a switch error when another failed review is selected", async () => {
    failOnSignIn();
    state.putSettings.mockRejectedValue(new Response(null, { status: 409 }));
    render(ReviewContent);
    await fireEvent.click(await offerButton());
    await screen.findByText(switchError);
    expect(state.rerun).not.toHaveBeenCalled();

    selected.set("id", 8);

    await vi.waitFor(() => expect(screen.queryByText(switchError)).toBeNull());
    expect(await offerButton()).toBeEnabled();
  });

  it.each<[string, Partial<ReviewJob>]>([
    ["is a fix job's", { job_type: "fix" }],
    ["is a prompt review's", { source: "review_prompt" }],
    [
      "belongs to an experiment",
      { experiments: [{} as NonNullable<ReviewJob["experiments"]>[number]] },
    ],
    ["is a panel member's", { panel_role: "member" }],
    ["is a security review's", { review_type: "security" }],
    ["is a design review's", { review_type: "design" }],
  ])("has no switch button when the failure %s", async (_, job) => {
    failOnSignIn(job);
    render(ReviewContent);
    await new Promise((resolve) => setTimeout(resolve));

    expect(screen.getByRole("alert")).toHaveTextContent("Review failed");
    expect(screen.queryByRole("button", { name: /Review with/ })).toBeNull();
  });
});
