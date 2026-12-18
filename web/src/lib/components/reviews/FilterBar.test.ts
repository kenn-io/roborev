import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import {
  afterEach,
  beforeEach,
  describe,
  expect,
  it,
  vi,
  type Mock,
} from "vitest";

import { createJobsStore } from "../../stores/roborev/jobs.svelte";
import FilterBar from "./FilterBar.svelte";

type JobsStoreStub = {
  getFilterSearch: () => string | undefined;
  getFilterStatus: () => string | undefined;
  getFilterHideClosed: () => boolean;
  getFilterShowAutoDesign: () => boolean;
  getFilterRepo: () => string | undefined;
  getFilterBranch: () => string | undefined;
  setFilter: Mock<(key: string, value: string | boolean | undefined) => void>;
  submitSearch: Mock<
    (value: string) => { abort: () => void; promise: Promise<void> } | undefined
  >;
};

const state = {
  showAutoDesign: false,
  jobs: null as JobsStoreStub | null,
};

const repoApi = vi.hoisted(() => ({
  listBranches: vi.fn(),
  listRepos: vi.fn(),
}));

vi.mock("../../api/generated/repos/repos", () => repoApi);

vi.mock("../../stores/context", () => ({
  getReviewStores: () => ({
    roborevJobs: state.jobs,
  }),
}));

describe("FilterBar", () => {
  beforeEach(() => {
    state.showAutoDesign = false;
    state.jobs = {
      getFilterSearch: () => undefined,
      getFilterStatus: () => undefined,
      getFilterHideClosed: () => false,
      getFilterShowAutoDesign: () => state.showAutoDesign,
      getFilterRepo: () => undefined,
      getFilterBranch: () => undefined,
      submitSearch: vi.fn(),
      setFilter: vi.fn((key: string, value: string | boolean | undefined) => {
        if (key === "showAutoDesign") state.showAutoDesign = value === true;
      }),
    };
    repoApi.listRepos.mockResolvedValue({ repos: [] });
  });

  afterEach(() => {
    cleanup();
    state.jobs = null;
    repoApi.listBranches.mockReset();
    repoApi.listRepos.mockReset();
    vi.useRealTimers();
  });

  it("shows an unchecked auto-design toggle that enables the filter", async () => {
    render(FilterBar);

    const checkbox = screen.getByLabelText(
      "Show auto-design",
    ) as HTMLInputElement;
    expect(checkbox.checked).toBe(false);

    await fireEvent.click(checkbox);

    expect(state.jobs?.setFilter).toHaveBeenCalledWith("showAutoDesign", true);
  });

  it("does not apply a pending search after the filter bar unmounts", async () => {
    vi.useFakeTimers();
    const rendered = render(FilterBar);

    await fireEvent.input(
      screen.getByRole("searchbox", {
        name: "Search by ref, branch, or pull request",
      }),
      {
        target: { value: "feature/refactor" },
      },
    );
    rendered.unmount();
    await vi.advanceTimersByTimeAsync(300);

    expect(state.jobs?.setFilter).not.toHaveBeenCalledWith(
      "search",
      "feature/refactor",
    );
  });

  it("submits Enter with the current value and cancels the preview", async () => {
    vi.useFakeTimers();
    render(FilterBar);
    const input = screen.getByRole("searchbox", {
      name: "Search by ref, branch, or pull request",
    });
    await fireEvent.input(input, { target: { value: "feature/search" } });
    await fireEvent.keyDown(input, { key: "Enter", isComposing: true });
    expect(state.jobs?.submitSearch).not.toHaveBeenCalled();
    await fireEvent.keyDown(input, { key: "Enter", repeat: true });
    expect(state.jobs?.submitSearch).not.toHaveBeenCalled();
    await fireEvent.keyDown(input, { key: "Enter" });
    expect(state.jobs?.submitSearch).toHaveBeenCalledExactlyOnceWith(
      "feature/search",
    );
    await vi.advanceTimersByTimeAsync(300);
    expect(state.jobs?.setFilter).not.toHaveBeenCalled();
  });

  it("interrupts a submitted search as soon as typing resumes", async () => {
    vi.useFakeTimers();
    const reportEmpty = vi.fn();
    state.jobs!.submitSearch.mockImplementation(() => {
      let timer: ReturnType<typeof setTimeout> | undefined;
      let finish!: () => void;
      const promise = new Promise<void>((resolve) => {
        finish = resolve;
        timer = setTimeout(() => {
          reportEmpty();
          resolve();
        }, 100);
      });
      return {
        abort: () => {
          if (timer !== undefined) clearTimeout(timer);
          finish();
        },
        promise,
      };
    });
    render(FilterBar);
    const input = screen.getByRole("searchbox", {
      name: "Search by ref, branch, or pull request",
    });
    await fireEvent.input(input, { target: { value: "search-a" } });
    await fireEvent.keyDown(input, { key: "Enter" });
    await fireEvent.input(input, { target: { value: "search-b" } });
    await vi.advanceTimersByTimeAsync(100);

    expect(reportEmpty).not.toHaveBeenCalled();
    expect(state.jobs?.setFilter).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(200);
    expect(state.jobs?.setFilter).toHaveBeenCalledExactlyOnceWith(
      "search",
      "search-b",
    );
  });

  it.each([
    ["a search", "search", "first"],
    ["only a status", "status", "done"],
  ] as const)(
    "does not apply a pending search after clearing %s",
    async (_, key, value) => {
      vi.useFakeTimers();
      const jobs = createJobsStore({
        api: {
          listJobs: vi.fn(() => new Promise(() => {})),
          cancelJob: vi.fn(),
          rerunJob: vi.fn(),
        } as never,
        owner: "filter-bar-test",
        navigate: vi.fn(),
      });
      jobs.setFilter(key, value);
      state.jobs = jobs as unknown as JobsStoreStub;
      render(FilterBar);
      const input = screen.getByRole("searchbox", {
        name: "Search by ref, branch, or pull request",
      });

      await fireEvent.input(input, { target: { value: "second" } });
      jobs.clearFilters();
      await vi.advanceTimersByTimeAsync(300);

      expect(jobs.getFilterSearch()).toBeUndefined();
      expect(input).toHaveValue("");
      jobs.dispose();
    },
  );
});
