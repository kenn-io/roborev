import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ReviewJob } from "../../api/generated/models";

vi.mock("./ReviewContent.svelte", async () => ({
  default: (await import("./ReviewDrawerTestContent.svelte")).default,
}));
vi.mock("./ResponseList.svelte", async () => ({
  default: (await import("./ReviewDrawerTestContent.svelte")).default,
}));
vi.mock("./LogViewer.svelte", async () => ({
  default: (await import("./ReviewDrawerTestContent.svelte")).default,
}));

const state = vi.hoisted(() => ({
  selectedJobId: 42 as number | undefined,
  deselectJob: vi.fn(),
  rerunJob: vi.fn(),
  cancelJob: vi.fn(),
  closeReview: vi.fn(),
  copyOutput: vi.fn(),
  loadReview: vi.fn(),
  loadError: null as string | null,
  reviewNotFound: false,
  storeJob: null as { id: number; status: string } | null,
  visibleJobId: 42,
  jobStatus: "done",
  jobType: "review",
  reviewType: undefined as string | undefined,
  agentic: false,
  promptPrebuilt: false,
  panelRole: undefined as string | undefined,
  reasoning: undefined as string | undefined,
  commandLine: undefined as string | undefined,
  rerunning: false,
  capabilities: {
    cancelAnyJob: true,
    cancelReviewJob: true,
    rerunJob: true,
    editSettings: true,
  },
}));

const job: ReviewJob = {
  id: 42,
  agent: "claude",
  agentic: false,
  enqueued_at: "2026-07-15T00:00:00Z",
  finished_at: "2026-07-15T00:01:00Z",
  git_ref: "abcdef123456",
  job_type: "review",
  prompt_prebuilt: false,
  repo_id: 1,
  repo_name: "example/repo",
  retry_count: 0,
  started_at: "2026-07-15T00:00:10Z",
  status: "done",
  token_usage: JSON.stringify({
    input_tokens: 231582,
    cached_input_tokens: 189952,
    total_output_tokens: 2542,
    peak_context_tokens: 47248,
    cost_usd: 0.347212,
    has_cost: true,
  }),
};

vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    roborevJobs: {
      getVisibleJobs: () => [
        {
          ...job,
          id: state.visibleJobId,
          status: state.jobStatus,
          job_type: state.jobType,
          review_type: state.reviewType,
          agentic: state.agentic,
          prompt_prebuilt: state.promptPrebuilt,
          panel_role: state.panelRole,
          reasoning: state.reasoning,
          command_line: state.commandLine,
        },
      ],
      getSelectedJobId: () => state.selectedJobId,
      deselectJob: state.deselectJob,
      rerunJob: state.rerunJob,
      isRerunning: () => state.rerunning,
      cancelJob: state.cancelJob,
      getPanelMemberError: () => undefined,
      isLoadingMembers: () => false,
      getPanelMembers: () => undefined,
      setPanelMemberInterest: vi.fn(),
      refreshPanelMembers: vi.fn(),
    },
    roborevReview: {
      getSelectedJob: () => state.storeJob,
      isReviewNotFound: () => state.reviewNotFound,
      getOutput: () => "review output",
      getReview: () => ({
        id: 1,
        job_id: 42,
        output: "review output",
        closed: false,
      }),
      isClosed: () => false,
      closeReview: state.closeReview,
      copyOutput: state.copyOutput,
      getError: () => state.loadError,
      getPrompt: () => "",
      getSelectedJobId: () => 42,
      loadReview: state.loadReview,
    },
    getCapabilities: () => state.capabilities,
  }),
}));

import ReviewDrawer from "./ReviewDrawer.svelte";

describe("ReviewDrawer", () => {
  beforeEach(() => {
    state.selectedJobId = 42;
    state.deselectJob.mockReset();
    state.rerunJob.mockReset();
    state.cancelJob.mockReset();
    state.closeReview.mockReset();
    state.copyOutput.mockReset();
    state.loadReview.mockReset();
    state.loadError = null;
    state.reviewNotFound = false;
    state.storeJob = null;
    state.visibleJobId = 42;
    state.jobStatus = "done";
    state.jobType = "review";
    state.reviewType = undefined;
    state.agentic = false;
    state.promptPrebuilt = false;
    state.panelRole = undefined;
    state.reasoning = undefined;
    state.commandLine = undefined;
    state.rerunning = false;
    state.capabilities = {
      cancelAnyJob: true,
      cancelReviewJob: true,
      rerunJob: true,
      editSettings: true,
    };
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe(): void {}
        unobserve(): void {}
        disconnect(): void {}
      },
    );
    vi.stubGlobal(
      "MutationObserver",
      class {
        observe(): void {}
        disconnect(): void {}
      },
    );
    vi.stubGlobal("requestAnimationFrame", () => 1);
    vi.stubGlobal("cancelAnimationFrame", () => undefined);
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockReturnValue({
      width: 900,
      height: 400,
      x: 0,
      y: 0,
      top: 0,
      right: 900,
      bottom: 400,
      left: 0,
      toJSON: () => ({}),
    });
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it("renders the shared bottom dock with stable header, footer, and close control", async () => {
    render(ReviewDrawer);

    const dock = screen.getByRole("region", { name: "Review details" });
    expect(dock.classList.contains("kit-bottom-dock")).toBe(true);
    expect(dock.querySelector(".review-dock-header")).toBeTruthy();
    expect(dock.querySelector(".review-dock-footer")).toBeTruthy();

    await fireEvent.click(
      screen.getByRole("button", { name: "Close review details" }),
    );
    expect(state.deselectJob).toHaveBeenCalledTimes(1);
  });

  it("shows the recorded command only in the Prompt tab, and invents none when missing", async () => {
    state.reasoning = "thorough";
    state.commandLine =
      "codex exec --model fixture-large -c model_reasoning_effort=high";
    render(ReviewDrawer);

    expect(screen.getByText("Reasoning: thorough")).toBeInTheDocument();
    const copyCommand = { name: `Copy command: ${state.commandLine}` };
    expect(screen.queryByRole("button", copyCommand)).not.toBeInTheDocument();
    await fireEvent.click(screen.getByRole("button", { name: "Prompt" }));
    expect(screen.getByRole("button", copyCommand)).toBeInTheDocument();
    cleanup();

    state.reasoning = undefined;
    state.commandLine = undefined;
    render(ReviewDrawer);
    expect(screen.queryByText(/Reasoning:/)).not.toBeInTheDocument();
    await fireEvent.click(screen.getByRole("button", { name: "Prompt" }));
    expect(
      screen.queryByRole("button", { name: /Copy command/ }),
    ).not.toBeInTheDocument();
  });

  it("keeps the recorded command and Retry in the Prompt tab when the review load fails", async () => {
    state.loadError = "Failed to load review";
    state.commandLine = "codex exec --model fixture-large";
    render(ReviewDrawer);

    await fireEvent.click(screen.getByRole("button", { name: "Prompt" }));
    expect(
      screen.getByRole("button", {
        name: `Copy command: ${state.commandLine}`,
      }),
    ).toBeInTheDocument();
    expect(screen.queryByText("No prompt available.")).not.toBeInTheDocument();
  });

  it("summarizes token usage instead of rendering the raw JSON blob", () => {
    render(ReviewDrawer);

    const usage = document.querySelector(".token-usage");
    expect(usage).toBeTruthy();
    expect(usage?.textContent).not.toContain("input_tokens");
    expect(
      [...(usage?.querySelectorAll(".usage-stat") ?? [])].map((el) =>
        el.textContent?.replace(/\s+/g, " ").trim(),
      ),
    ).toEqual(["cost ~$0.35", "in 232k", "out 2.5k", "peak 47k"]);
    expect(usage?.getAttribute("title")).toBe(
      "input 231,582 · cached input 189,952 · output 2,542 · peak context 47,248 · cost $0.347212",
    );
  });

  it("always labels the selected job's review type", () => {
    const standard = render(ReviewDrawer);
    expect(screen.getByText("Review type: default")).toBeInTheDocument();
    standard.unmount();

    state.reviewType = "project-conventions";
    const custom = render(ReviewDrawer);
    expect(
      screen.getByText("Review type: project-conventions"),
    ).toBeInTheDocument();
    custom.unmount();

    state.reviewType = undefined;
    state.panelRole = "synthesis";
    render(ReviewDrawer);
    expect(screen.getByText("Review type: panel")).toBeInTheDocument();
  });

  it("groups the footer actions as sibling shared buttons", () => {
    render(ReviewDrawer);

    const group = screen.getByRole("group", { name: "Review actions" });
    const buttons = [...group.children] as HTMLElement[];
    expect(buttons.map((el) => el.tagName)).toEqual(["BUTTON", "BUTTON"]);
    expect(buttons.every((el) => el.classList.contains("kit-button"))).toBe(
      true,
    );
    expect(buttons.map((el) => el.textContent?.trim())).toEqual([
      "Close Review",
      "Rerun",
    ]);
  });

  it("keeps review tabs and actions application-owned", async () => {
    render(ReviewDrawer);

    await fireEvent.click(screen.getByRole("button", { name: "Log" }));
    expect(screen.getByTestId("review-drawer-content")).toBeTruthy();

    await fireEvent.click(screen.getByRole("button", { name: "Rerun" }));
    expect(state.rerunJob).toHaveBeenCalledWith(42);

    await fireEvent.click(screen.getByRole("button", { name: "Close Review" }));
    expect(state.closeReview).toHaveBeenCalledWith(42);
  });

  it.each(["Log", "Prompt"])(
    "offers a retry on the %s tab when an off-page job fails to load",
    async (tab) => {
      state.visibleJobId = 7;
      state.loadError = "Failed to load review";
      render(ReviewDrawer);

      await fireEvent.click(screen.getByRole("button", { name: tab }));
      expect(screen.getByRole("alert")).toHaveTextContent(
        "Failed to load review",
      );
      if (tab === "Prompt") {
        expect(document.querySelector(".prompt-frame")).toBeNull();
      }
      await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
      expect(state.loadReview).toHaveBeenCalledExactlyOnceWith(42);
    },
  );

  it("says a missing job was not found, on every tab", async () => {
    state.visibleJobId = 7;
    state.reviewNotFound = true;
    render(ReviewDrawer);

    for (const tab of ["Review", "Log", "Prompt"]) {
      await fireEvent.click(screen.getByRole("button", { name: tab }));
      expect(screen.getByRole("alert")).toHaveTextContent(
        "Job 42 was not found on this daemon.",
      );
      expect(screen.queryByTestId("review-drawer-content")).toBeNull();
    }
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
  });

  it("takes no comments until the job is known to exist", () => {
    state.visibleJobId = 7;
    render(ReviewDrawer);

    expect(document.querySelector(".responses-section")).toBeNull();
  });

  it("keeps the review tab for a running job with no review yet", () => {
    state.jobStatus = "running";
    state.reviewNotFound = true;
    state.storeJob = { id: 42, status: "running" };
    render(ReviewDrawer);

    expect(screen.queryByText(/was not found/)).toBeNull();
    expect(screen.getAllByTestId("review-drawer-content")).not.toHaveLength(0);
  });

  it("offers a retry, not the missing message, when a reload fails", async () => {
    state.visibleJobId = 7;
    state.reviewNotFound = true;
    state.loadError = "Failed to load review";
    render(ReviewDrawer);

    expect(screen.queryByText(/was not found/)).toBeNull();
    await fireEvent.click(screen.getByRole("button", { name: "Log" }));
    expect(screen.getByRole("button", { name: "Retry" })).toBeInTheDocument();
  });

  it("shows rerun only for rerunnable jobs", () => {
    state.jobStatus = "running";
    const running = render(ReviewDrawer);
    expect(screen.queryByRole("button", { name: "Rerun" })).toBeNull();
    running.unmount();

    state.jobStatus = "done";
    state.panelRole = "member";
    render(ReviewDrawer);
    expect(screen.queryByRole("button", { name: "Rerun" })).toBeNull();
  });

  it("disables rerun while the selected job is pending", () => {
    state.rerunning = true;
    render(ReviewDrawer);

    expect(screen.getByRole("button", { name: /Rerun/ })).toBeDisabled();
  });

  it("hides controls forbidden to token-authenticated sessions", () => {
    state.capabilities = {
      cancelAnyJob: false,
      cancelReviewJob: true,
      rerunJob: false,
      editSettings: false,
    };
    const completedReview = render(ReviewDrawer);
    expect(screen.queryByRole("button", { name: "Rerun" })).toBeNull();
    completedReview.unmount();

    state.jobStatus = "queued";
    state.jobType = "compact";
    render(ReviewDrawer);
    expect(screen.queryByRole("button", { name: "Cancel" })).toBeNull();
  });
});
