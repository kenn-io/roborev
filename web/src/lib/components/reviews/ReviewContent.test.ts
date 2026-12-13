import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";

import ReviewContent from "./ReviewContent.svelte";

const state = vi.hoisted(() => ({
  output: "## Review output",
  loading: false,
  notFound: false,
  status: "done",
  error: "",
}));
const errorReports = vi.hoisted(() => vi.fn());
const rendererRetries = vi.hoisted(() => vi.fn());

vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    roborevReview: {
      getOutput: () => state.output,
      isLoading: () => state.loading,
      isReviewNotFound: () => state.notFound,
      reportRendererFailure: errorReports,
      retryRenderer: rendererRetries,
      getSelectedJob: () => ({ status: state.status, error: state.error }),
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
});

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
    expect(command.closest("p")).not.toHaveTextContent("`");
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
});
