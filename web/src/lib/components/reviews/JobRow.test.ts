import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import { afterEach, describe, expect, it, vi } from "vitest";

import JobRow from "./JobRow.svelte";
import type { ReviewJob } from "../../api/generated/models";

function makeJob(tokenUsage?: string): ReviewJob {
  return {
    id: 42,
    agent: "codex",
    agentic: false,
    enqueued_at: "2026-04-10T12:00:00Z",
    finished_at: "2026-04-10T12:08:00Z",
    git_ref: "abcdef123456",
    job_type: "review",
    prompt_prebuilt: false,
    repo_id: 1,
    retry_count: 0,
    started_at: "2026-04-10T12:03:00Z",
    status: "done",
    token_usage: tokenUsage,
  };
}

describe("JobRow", () => {
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  it("updates elapsed time until the job finishes", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-04-10T12:03:01Z"));
    const view = render(JobRow, {
      props: {
        job: { ...makeJob(), status: "running", finished_at: undefined },
        selected: false,
        highlighted: false,
        onclick: () => {},
      },
    });
    expect(screen.getByText("1s")).toBeTruthy();
    await vi.advanceTimersByTimeAsync(12000);
    expect(screen.getByText("13s")).toBeTruthy();
    await view.rerender({ job: makeJob() });
    expect(screen.getByText("5m 0s")).toBeTruthy();
  });

  it("renders priced roborev token usage as an estimated cost", () => {
    render(JobRow, {
      props: {
        job: makeJob(
          '{"total_output_tokens":28800,"peak_context_tokens":118000,"cost_usd":0.42,"has_cost":true}',
        ),
        selected: false,
        highlighted: false,
        onclick: () => {},
      },
    });

    expect(screen.getByText("~$0.42")).toBeTruthy();
  });

  it.each([
    ["fully priced", {}, "<$0.01"],
    ["partly priced", { cost_partial: true }, ">$0.00"],
  ])("does not show a %s sub-cent cost as free", (_name, fields, expected) => {
    render(JobRow, {
      props: {
        job: makeJob(
          JSON.stringify({ cost_usd: 0.003, has_cost: true, ...fields }),
        ),
        selected: false,
        highlighted: false,
        onclick: () => {},
      },
    });

    expect(screen.getByText(expected)).toBeTruthy();
  });

  it.each(["queued", "running"])(
    "marks a %s combining step's sub-cent total as partial",
    (status) => {
      render(JobRow, {
        props: {
          job: {
            ...makeJob(),
            job_type: "synthesis",
            panel_role: "synthesis",
            panel_run_uuid: "run",
            status,
            finished_at: undefined,
            panel_summary: {
              panel_run_uuid: "run",
              members_total: 1,
              members_terminal: 1,
              members_succeeded: 1,
              members_failed: 0,
              members_canceled: 0,
              members_skipped: 0,
              members_cost_usd: 0.002,
              members_cost_known: true,
              members_cost_complete: true,
            },
          },
          selected: false,
          highlighted: false,
          onclick: () => {},
        },
      });

      expect(screen.getByText(">$0.00")).toBeTruthy();
    },
  );

  it.each([
    [
      "groups critical with high, then medium and low",
      { critical: 1, high: 2, medium: 0, low: 4 },
      "3/0/4",
    ],
    ["shows a review without counts as unknown", undefined, "--"],
  ])("%s", (_name, counts, expected) => {
    const view = render(JobRow, {
      props: {
        job: { ...makeJob(), finding_counts: counts },
        selected: false,
        highlighted: false,
        onclick: () => {},
      },
    });

    const cell = view.container.querySelector(".col-findings");
    expect(cell).toHaveTextContent(new RegExp(`^${expected}$`));
    if (counts) {
      expect(cell).toHaveAttribute(
        "title",
        "3 critical or high, 0 medium, 4 low",
      );
    }
  });

  it("shows only the review type for standard review jobs", () => {
    const view = render(JobRow, {
      props: {
        job: { ...makeJob(), review_type: "project-conventions" },
        selected: false,
        highlighted: false,
        onclick: () => {},
      },
    });

    expect(view.container.querySelector(".col-review-type")).toHaveTextContent(
      /^project-conventions$/,
    );
  });

  it("names other job types beside the review type", () => {
    const view = render(JobRow, {
      props: {
        job: { ...makeJob(), job_type: "range", review_type: "security" },
        selected: false,
        highlighted: false,
        onclick: () => {},
      },
    });

    const cell = view.container.querySelector(".col-review-type");
    expect(cell).toHaveTextContent(/^rangesecurity$/);
    expect(cell).toHaveAttribute("title", "range · security");
  });

  it("shows the model beside the agent", () => {
    const view = render(JobRow, {
      props: {
        job: { ...makeJob(), agent: "codex", model: "gpt-5.5" },
        selected: false,
        highlighted: false,
        onclick: () => {},
      },
    });

    expect(view.container.querySelector(".col-agent")).toHaveAttribute(
      "title",
      "codex · gpt-5.5",
    );
    expect(view.container.querySelector(".col-agent .model")).toHaveTextContent(
      "gpt-5.5",
    );
  });

  it("labels an omitted review type as default", () => {
    const view = render(JobRow, {
      props: {
        job: makeJob(),
        selected: false,
        highlighted: false,
        onclick: () => {},
      },
    });

    expect(view.container.querySelector(".col-review-type")).toHaveTextContent(
      "default",
    );
  });

  it.each<[string, Partial<ReviewJob>, string, boolean]>([
    ["an empty panel role", { closed: true, panel_role: "" }, "yes", false],
    ["an omitted panel role", { closed: false }, "no", false],
    ["an omitted closed value", {}, "--", false],
    [
      "a member row with a closed value",
      { closed: false, panel_role: "member" },
      "--",
      true,
    ],
    [
      "a top-level row marked as a member",
      { closed: false, panel_role: "member" },
      "--",
      false,
    ],
    [
      "a synthesis row with a closed value",
      { closed: true, panel_role: "synthesis" },
      "yes",
      false,
    ],
    [
      "an open synthesis row",
      { closed: false, panel_role: "synthesis" },
      "no",
      false,
    ],
    [
      "a synthesis row without a closed value",
      { panel_role: "synthesis" },
      "--",
      false,
    ],
  ])("maps closed state for %s", (_caseName, fields, expected, member) => {
    const view = render(JobRow, {
      props: {
        job: { ...makeJob(), ...fields },
        selected: false,
        highlighted: false,
        onclick: () => {},
        member,
      },
    });

    expect(view.container.querySelector(".col-closed")).toHaveTextContent(
      expected,
    );
    view.unmount();
  });

  describe("panel rows", () => {
    it.each(["Enter", " "])(
      "opens the review for %j on the row, not on its expand arrow",
      async (key) => {
        const onclick = vi.fn();
        render(JobRow, {
          props: {
            job: makeJob(),
            selected: false,
            highlighted: false,
            onclick,
            expandable: true,
            ontoggle: () => {},
          },
        });
        const arrow = screen.getByRole("button", { name: /expand panel/i });

        await fireEvent.keyDown(arrow, { key });
        expect(onclick).not.toHaveBeenCalled();

        await fireEvent.keyDown(arrow.closest("tr")!, { key });
        expect(onclick).toHaveBeenCalledOnce();
      },
    );

    it("renders a chevron, outcome split, and aggregate cost on a panel parent", () => {
      const parent: ReviewJob = {
        ...makeJob(JSON.stringify({ has_cost: true, cost_usd: 0.05 })),
        id: 10,
        job_type: "synthesis",
        panel_role: "synthesis",
        panel_run_uuid: "run-10",
        status: "done",
        panel_summary: {
          panel_run_uuid: "run-10",
          members_total: 3,
          members_terminal: 3,
          members_succeeded: 2,
          members_failed: 1,
          members_canceled: 0,
          members_skipped: 0,
          members_with_cost: 3,
          members_cost_known: true,
          members_cost_usd: 0.3,
          members_cost_complete: true,
        },
      };

      render(JobRow, {
        props: {
          job: parent,
          selected: false,
          highlighted: false,
          onclick: () => {},
          expandable: true,
          expanded: false,
          ontoggle: () => {},
        },
      });

      expect(screen.getByText("2 ok · 1 failed")).toBeTruthy();
      expect(screen.getByText("~$0.35")).toBeTruthy();
      expect(document.querySelector(".col-review-type")).toHaveTextContent(
        "panel",
      );
      expect(
        screen.getByRole("button", { name: /expand panel/i }),
      ).toBeTruthy();
    });

    it("labels a non-voting member row", () => {
      const member: ReviewJob = {
        ...makeJob(),
        id: 12,
        panel_role: "member",
        panel_run_uuid: "run-10",
        panel_member_index: 1,
        panel_member_name: "trial",
        non_voting: true,
        verdict: "F",
      };

      render(JobRow, {
        props: {
          job: member,
          selected: false,
          highlighted: false,
          onclick: () => {},
          member: true,
        },
      });

      expect(screen.getByText("trial (non-voting)")).toBeTruthy();
    });

    it("renders a member row with indented ref content and member name", () => {
      const member: ReviewJob = {
        ...makeJob(),
        id: 11,
        panel_role: "member",
        panel_run_uuid: "run-10",
        panel_member_index: 0,
        panel_member_name: "security",
        verdict: "F",
      };

      render(JobRow, {
        props: {
          job: member,
          selected: false,
          highlighted: false,
          onclick: () => {},
          member: true,
        },
      });

      expect(screen.getByText("security")).toBeTruthy();
      const refCell = screen.getByText("security").closest(".col-ref");
      expect(refCell?.classList.contains("tree-cell")).toBe(true);
      expect(refCell?.querySelector(".tree-spacer")).toBeTruthy();
      expect(screen.queryByText("└")).toBeNull();
      expect(screen.queryByText("├")).toBeNull();
    });
  });
});
