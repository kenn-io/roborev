import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import { SvelteMap } from "svelte/reactivity";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { ReviewJob } from "../../api/generated/models";
import { makeTestAppRuntime } from "../../testing/runtime";
import ReviewContent from "./ReviewContent.svelte";

const state = vi.hoisted(() => ({
  output: "## Review output",
  loading: false,
  notFound: false,
  status: "done",
  error: "",
  job: {} as Partial<ReviewJob>,
  daemonSignIn: "",
  automaticAgent: "codex",
  rerun: vi.fn(),
  getSettings: vi.fn(),
  putSettings: vi.fn(),
  recheck: vi.fn(),
}));
vi.mock("../../api/generated/web-ui/web-ui", () => ({
  getWebSettings: state.getSettings,
  putWebSettings: state.putSettings,
}));
const runtime = makeTestAppRuntime();
vi.mock("../../runtime/context", () => ({ getAppRuntime: () => runtime }));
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
      getSelectedJob: () => ({
        ...state.job,
        id: selected.get("id") ?? state.job.id,
        status: state.status,
        error: state.error,
      }),
      getError: () => null,
    },
  }),
}));

vi.mock("@kenn-io/roborev-ui/review-content", () => {
  throw new Error("chunk unavailable");
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  errorReports.mockReset();
  rendererRetries.mockReset();
  state.output = "## Review output";
  state.loading = false;
  state.notFound = false;
  state.status = "done";
  state.error = "";
  state.job = {};
  state.daemonSignIn = "";
  state.automaticAgent = "codex";
  selected.clear();
  state.rerun.mockReset();
  state.getSettings.mockReset();
  state.putSettings.mockReset();
  state.recheck.mockReset();
});

const codexSignIn = "codex isn't signed in. Run `codex login`.";
const switchError = "Couldn't switch the review agent. Try again.";

function settings(reviewAgent = "codex", defaultAgent = "codex") {
  return {
    review: { agent: reviewAgent, model: "", reasoning: "" },
    default_agent: defaultAgent,
    agents: [
      { name: "codex", available: true, sign_in_needed: true },
      { name: "claude-code", available: true },
    ],
    overrides: [],
  };
}

function failOnSignIn(job: Partial<ReviewJob> = {}) {
  state.output = "";
  state.notFound = true;
  state.status = "failed";
  state.error = `${codexSignIn}\n\nDetails: exit status 1`;
  state.job = { id: 7, job_type: "review", ...job };
  state.getSettings.mockResolvedValue(settings());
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

  it("offers to switch a failed Codex review when the daemon reports another agent", async () => {
    failOnSignIn();
    state.daemonSignIn = "gemini isn't signed in.";
    render(ReviewContent);

    expect(await offerButton()).toBeEnabled();
  });

  it("switches agents, then reruns the failed review with the new one", async () => {
    failOnSignIn();
    state.getSettings.mockResolvedValue({
      ...settings(),
      model_suggestions: { codex: ["previous-model"] },
      inherited_analysis_model_agent: "codex",
      analysis_model_override_agents: ["codex"],
    });
    render(ReviewContent);

    const button = await offerButton();
    expect(
      screen.getByText(
        "claude-code is also installed. Reviewing with it makes it your " +
          "default review agent and clears your review model settings.",
      ),
    ).toBeInTheDocument();
    await fireEvent.click(button);

    await vi.waitFor(() =>
      expect(state.rerun).toHaveBeenCalledWith(7, "claude-code"),
    );
    const update = state.putSettings.mock.calls[0]?.[0];
    expect(update.review).toEqual({
      agent: "claude-code",
      model: "",
      reasoning: "",
    });
    expect(update).not.toHaveProperty("model_suggestions");
    expect(update).not.toHaveProperty("inherited_analysis_model_agent");
    expect(update).not.toHaveProperty("analysis_model_override_agents");
    expect(state.recheck).toHaveBeenCalledOnce();
  });

  it("only reruns when the offered agent became the default", async () => {
    failOnSignIn();
    render(ReviewContent);
    const button = await offerButton();
    state.getSettings.mockResolvedValue(settings("claude"));

    await fireEvent.click(button);

    await vi.waitFor(() =>
      expect(state.rerun).toHaveBeenCalledWith(7, "claude-code"),
    );
    expect(state.putSettings).not.toHaveBeenCalled();
  });

  it("keeps a default changed after the button appeared", async () => {
    failOnSignIn();
    render(ReviewContent);
    const button = await offerButton();
    state.getSettings.mockResolvedValue(settings("gemini"));

    await fireEvent.click(button);

    await vi.waitFor(() => expect(button).not.toBeInTheDocument());
    expect(state.putSettings).not.toHaveBeenCalled();
    expect(state.rerun).not.toHaveBeenCalled();
  });

  it("has no switch button once the failed agent is signed in again", async () => {
    failOnSignIn();
    state.getSettings.mockResolvedValue({
      ...settings(),
      agents: [
        { name: "codex", available: true },
        { name: "claude-code", available: true },
      ],
    });
    render(ReviewContent);
    await new Promise((resolve) => setTimeout(resolve));

    expect(screen.queryByRole("button", { name: /Review with/ })).toBeNull();
  });

  // The daemon names no automatic agent when watched repositories differ.
  it.each(["codex", ""])(
    "offers to switch when reviews inherit the default agent %j",
    async (defaultAgent) => {
      failOnSignIn();
      state.getSettings.mockResolvedValue(settings("", defaultAgent));
      state.automaticAgent = "";
      render(ReviewContent);

      expect(await offerButton()).toBeEnabled();
    },
  );

  it("has no switch button when the inherited default is a third agent", async () => {
    failOnSignIn();
    state.getSettings.mockResolvedValue(settings("", "gemini"));
    render(ReviewContent);
    await new Promise((resolve) => setTimeout(resolve));

    expect(screen.queryByRole("button", { name: /Review with/ })).toBeNull();
  });

  it("keeps an inherited default changed after the button appeared", async () => {
    failOnSignIn();
    state.getSettings.mockResolvedValue(settings(""));
    render(ReviewContent);
    const button = await offerButton();
    state.getSettings.mockResolvedValue(settings("", "gemini"));

    await fireEvent.click(button);

    await vi.waitFor(() => expect(button).not.toBeInTheDocument());
    expect(state.putSettings).not.toHaveBeenCalled();
    expect(state.rerun).not.toHaveBeenCalled();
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
