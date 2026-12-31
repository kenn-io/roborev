import {
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/svelte";
import { tick } from "svelte";
import { beforeEach, describe, expect, test, vi } from "vitest";

import App from "./App.svelte";
import { sessionLostEvent } from "./lib/api/session";
import * as reviewModule from "./lib/stores/roborev/review.svelte";

const appOpened = vi.hoisted(() => ({
  setupAppOpenedReporting: vi.fn(() => () => undefined),
  reportScreenViewed: vi.fn(),
  reportCoreAction: vi.fn(),
}));
// Shell effects are checked here; authenticated requests are checked beside the helper.
vi.mock("./lib/utils/app-opened", () => appOpened);

const credentials = {
  session: "tab-session",
  csrf: "csrf-value",
  expires_at: "2026-08-13T20:00:00Z",
  capabilities: {
    cancel_any_job: true,
    cancel_review_job: true,
    rerun_job: true,
    edit_settings: true,
  },
};

function response(status: number, body?: unknown): Response {
  return new Response(body === undefined ? null : JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

const status = {
  active_workers: 1,
  canceled_jobs: 0,
  completed_jobs: 1,
  failed_jobs: 0,
  max_workers: 2,
  queued_jobs: 0,
  running_jobs: 0,
  version: "test",
};

const job = {
  id: 17,
  commit_subject: "Fix login race",
  agent: "test",
  agentic: false,
  enqueued_at: "2026-08-13T20:00:00Z",
  git_ref: "abc123",
  job_type: "review",
  prompt_prebuilt: false,
  repo_id: 1,
  repo_name: "example/repo",
  retry_count: 0,
  status: "queued",
};

function applicationResponse(input: RequestInfo | URL): Response {
  const url = new URL(
    input instanceof Request ? input.url : input,
    location.origin,
  );
  if (url.pathname === "/api/status") return response(200, status);
  if (url.pathname === "/api/jobs") {
    return response(200, {
      jobs: [],
      has_more: false,
      stats: { done: 0, closed: 0, open: 0 },
    });
  }
  if (url.pathname === "/api/stream/events") {
    return new Response(new ReadableStream({ start() {} }), { status: 200 });
  }
  return response(404);
}

function renderAuthenticatedApp(
  path: string,
  respond: (
    url: URL,
    input: RequestInfo | URL,
    init?: RequestInit,
  ) => Response | Promise<Response> | undefined,
): void {
  history.replaceState(null, "", path);
  vi.stubGlobal(
    "fetch",
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(
        input instanceof Request ? input.url : input,
        location.origin,
      );
      return Promise.resolve(
        respond(url, input, init) ??
          (url.pathname === "/api/ui/session/bootstrap"
            ? response(200, credentials)
            : applicationResponse(input)),
      );
    }),
  );
  render(App);
}

describe("App", () => {
  beforeEach(() => {
    sessionStorage.clear();
    document.documentElement.classList.remove("dark");
    document.head.querySelector('meta[name="roborev-base-path"]')?.remove();
    history.replaceState(null, "", "/reviews");
    vi.restoreAllMocks();
    appOpened.setupAppOpenedReporting.mockClear();
    appOpened.reportScreenViewed.mockClear();
    appOpened.reportCoreAction.mockClear();
  });

  test("swaps the brand for the repository picker inside a host tab", async () => {
    vi.stubGlobal("__KIT_UI_HOST_THEME_CHOICE__", {
      subscribe: () => () => undefined,
    });
    try {
      renderAuthenticatedApp("/reviews", () => undefined);

      const header = await screen.findByRole("banner");
      expect(
        await within(header).findByTitle("Filter by repository"),
      ).toBeInTheDocument();
      expect(screen.queryByRole("link", { name: "Roborev" })).toBeNull();
      expect(screen.getAllByTitle("Filter by repository")).toHaveLength(1);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  test("opens settings from the gear, not a tab", async () => {
    renderAuthenticatedApp("/reviews", () => undefined);

    const tabs = await screen.findByRole("navigation", { name: "Application" });
    expect(within(tabs).queryByRole("button", { name: "Settings" })).toBeNull();
    await fireEvent.click(screen.getByRole("button", { name: "Settings" }));

    expect(location.pathname).toBe("/settings");
  });

  function renderWithSettings() {
    let settingsLoads = 0;
    renderAuthenticatedApp("/reviews", (url) => {
      if (url.pathname === "/api/ui/repositories") {
        return response(200, {
          repositories: [
            {
              name: "app",
              root_path: "/work/app",
              review_origin: "example.com/team/app",
              post_commit_hook: true,
              paused: false,
            },
          ],
        });
      }
      if (url.pathname !== "/api/ui/settings") return;
      settingsLoads++;
      return response(200, {
        revision: "initial",
        review: { agent: "", model: "", reasoning: "" },
        fix: { agent: "", model: "", reasoning: "" },
        analysis: { agent: "", model: "", reasoning: "" },
        backup: { agent: "", model: "" },
        review_guidelines: "Original instructions",
        exclude_patterns: [],
        review_min_severity: "",
        auto_close_passing_reviews: false,
        overrides: [],
        max_workers: 4,
        job_timeout_minutes: 30,
        prompt_retention_days: 0,
        job_log_retention_days: 14,
        budget: {
          enabled: false,
          daily_limit_cents: 0,
          reserve_floor_cents: 0,
          agent_costs: {},
        },
        pinned_max_workers: 0,
        agents: [],
      });
    });

    return () => settingsLoads;
  }

  test("allows review shortcuts after going back from a removal dialog", async () => {
    renderWithSettings();
    await fireEvent.click(
      await screen.findByRole("button", { name: "Settings" }),
    );
    await fireEvent.click(
      await screen.findByRole("button", { name: "Repositories" }),
    );
    await fireEvent.click(
      await screen.findByRole("button", { name: "Remove app" }),
    );
    expect(await screen.findByText(/Past reviews stay/)).toBeVisible();

    history.back();
    await screen.findByRole("region", { name: "Review jobs" });
    await fireEvent.keyDown(document.body, { key: "?" });
    expect(screen.getByText("Keyboard shortcuts")).toBeVisible();
  });

  test("keeps a settings draft when navigating away and back", async () => {
    const settingsLoads = renderWithSettings();
    await fireEvent.click(
      await screen.findByRole("button", { name: "Settings" }),
    );
    const settingsNav = await screen.findByRole("navigation", {
      name: "Settings",
    });
    await fireEvent.click(
      within(settingsNav).getByRole("button", { name: "Reviews" }),
    );
    const guidelines = screen.getByLabelText("Review instructions");
    await fireEvent.input(guidelines, {
      target: { value: "Draft instructions" },
    });
    await fireEvent.click(
      within(screen.getByRole("navigation", { name: "Application" })).getByRole(
        "button",
        { name: "Reviews" },
      ),
    );
    await screen.findByRole("region", { name: "Review jobs" });
    await fireEvent.click(screen.getByRole("button", { name: "Settings" }));
    expect(screen.getByLabelText("Review instructions")).toHaveValue(
      "Draft instructions",
    );
    expect(screen.getByRole("button", { name: "Save" })).toBeEnabled();
    expect(settingsLoads()).toBe(1);
  });

  test.each([
    ["off-page job", "Fix login race", "Fix login race (#17) · Roborev"],
    ["subjectless review URL", undefined, "Review (#17) · Roborev"],
  ])("names the tab for %s", async (_label, subject, title) => {
    renderAuthenticatedApp("/reviews/17", (url) => {
      if (subject === undefined) return;
      if (url.pathname === "/api/ui/review-projection")
        return response(200, { responses: [] });
      if (url.pathname === "/api/jobs" && url.searchParams.get("id") === "17")
        return response(200, {
          jobs: [{ ...job, commit_subject: subject }],
          has_more: false,
          stats: { done: 0, closed: 0, open: 1 },
        });
    });
    await vi.waitFor(() => expect(document.title).toBe(title));
    if (subject !== undefined) await screen.findByText(/review in progress/i);
    expect(document.title).toBe(title);
  });

  test("checks the ambient browser session on mount", () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(() => new Promise<Response>(() => {})),
    );
    render(App);

    expect(screen.getByText("Checking browser session…")).toBeInTheDocument();
  });

  test("renders token login when remote authentication is required", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => response(401)),
    );
    render(App);

    expect(
      await screen.findByRole("heading", { name: "Connect to Roborev" }),
    ).toBeInTheDocument();
    expect(screen.getByLabelText("Daemon token")).toHaveAttribute(
      "autocomplete",
      "current-password",
    );
  });

  test("connects and names the review list, analytics, and selected reviews", async () => {
    let resolveJob17: ((value: Response) => void) | undefined;
    let resolveJob18: ((value: Response) => void) | undefined;
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(response(401))
      .mockResolvedValueOnce(response(200, credentials))
      .mockImplementation((input: RequestInfo | URL) => {
        const url = new URL(
          input instanceof Request ? input.url : input,
          location.origin,
        );
        if (url.pathname === "/api/jobs" && url.searchParams.get("id") === "17")
          return new Promise<Response>((resolve) => {
            resolveJob17 = resolve;
          });
        if (url.pathname === "/api/jobs" && url.searchParams.get("id") === "18")
          return new Promise<Response>((resolve) => {
            resolveJob18 = resolve;
          });
        if (url.pathname === "/api/ui/review-projection")
          return response(200, { responses: [] });
        if (url.pathname === "/api/jobs")
          return response(200, {
            jobs: [job],
            has_more: false,
            stats: { done: 0, closed: 0, open: 1 },
          });
        return applicationResponse(input);
      });
    vi.stubGlobal("fetch", fetchMock);
    render(App);

    const token = await screen.findByLabelText("Daemon token");
    await fireEvent.input(token, { target: { value: "one-time-secret" } });
    await fireEvent.click(screen.getByRole("button", { name: "Connect" }));

    expect(
      await screen.findByRole("region", { name: "Review jobs" }),
    ).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Roborev" })).toHaveAttribute(
      "href",
      "/reviews",
    );
    expect(screen.getByRole("button", { name: "Reviews" })).toHaveAttribute(
      "aria-current",
      "page",
    );
    expect(appOpened.reportScreenViewed.mock.calls).toEqual([["reviews"]]);
    expect(document.title).toBe("Reviews · Roborev");
    await fireEvent.click(screen.getByRole("button", { name: "Analytics" }));
    expect(appOpened.reportScreenViewed.mock.calls).toEqual([
      ["reviews"],
      ["analytics"],
    ]);
    expect(
      screen.getByRole("heading", { name: "Review analytics" }),
    ).toBeInTheDocument();
    expect(location.pathname).toBe("/analytics");
    expect(document.title).toBe("Analytics · Roborev");
    await fireEvent.click(screen.getByRole("button", { name: "Reviews" }));
    await fireEvent.click(
      await screen.findByRole("button", { name: /17.*abc123/i }),
    );
    expect(document.title).toBe("Fix login race (#17) · Roborev");
    await vi.waitFor(() => expect(resolveJob17).toBeDefined());
    resolveJob17?.(response(200, { jobs: [job] }));
    await screen.findByText(/review in progress/i);
    history.pushState(null, "", "/reviews/18");
    window.dispatchEvent(new PopStateEvent("popstate"));
    await vi.waitFor(() => expect(resolveJob18).toBeDefined());
    expect(document.title).toBe("Review (#18) · Roborev");
    resolveJob18?.(
      response(200, {
        jobs: [{ ...job, id: 18, commit_subject: "Add tests" }],
      }),
    );
    await vi.waitFor(() =>
      expect(document.title).toBe("Add tests (#18) · Roborev"),
    );
    expect(token).toHaveValue("");
    expect(JSON.stringify(fetchMock.mock.calls)).toContain("one-time-secret");
  });

  test("reports a submitted empty search once without replacing its request", async () => {
    const searches: {
      signal: AbortSignal | undefined;
      respond: (value: Response) => void;
    }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = new URL(
          input instanceof Request ? input.url : input,
          location.origin,
        );
        if (url.pathname === "/api/ui/session/bootstrap") {
          return Promise.resolve(response(200, credentials));
        }
        if (url.pathname === "/api/jobs" && url.searchParams.has("search")) {
          return new Promise<Response>((respond) => {
            searches.push({
              signal:
                input instanceof Request
                  ? input.signal
                  : (init?.signal ?? undefined),
              respond,
            });
          });
        }
        return Promise.resolve(applicationResponse(input));
      }),
    );
    try {
      history.replaceState(null, "", "/reviews");
      render(App);
      await screen.findByRole("region", { name: "Review jobs" });

      const search = screen.getByRole("searchbox", {
        name: "Search by ref, branch, or pull request",
      });
      await fireEvent.input(search, { target: { value: "feature/missing" } });
      await fireEvent.keyDown(search, { key: "Enter" });
      await vi.waitFor(() => expect(searches).toHaveLength(1));
      await tick();
      expect(searches.map(({ signal }) => signal?.aborted)).toEqual([false]);
      for (const pending of searches) {
        pending.respond(
          response(200, {
            jobs: [],
            has_more: false,
            stats: { done: 0, closed: 0, open: 0 },
          }),
        );
      }

      await vi.waitFor(() =>
        expect(appOpened.reportCoreAction).toHaveBeenCalledExactlyOnceWith(
          "search_empty",
        ),
      );
      expect(searches).toHaveLength(1);
    } finally {
      vi.unstubAllGlobals();
    }
  });

  test("starts app_opened reporting only after login renders the review workspace", async () => {
    appOpened.setupAppOpenedReporting.mockClear();
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(response(401))
      .mockResolvedValueOnce(response(200, credentials))
      .mockImplementation(applicationResponse);
    vi.stubGlobal("fetch", fetchMock);
    render(App);

    const token = await screen.findByLabelText("Daemon token");
    expect(appOpened.setupAppOpenedReporting).not.toHaveBeenCalled();
    expect(appOpened.reportScreenViewed).not.toHaveBeenCalled();
    await fireEvent.input(token, { target: { value: "one-time-secret" } });
    await fireEvent.click(screen.getByRole("button", { name: "Connect" }));

    expect(
      await screen.findByRole("region", { name: "Review jobs" }),
    ).toBeInTheDocument();
    expect(appOpened.setupAppOpenedReporting).toHaveBeenCalledTimes(1);
    expect(appOpened.reportScreenViewed.mock.calls).toEqual([["reviews"]]);
  });

  test("starts loading review jobs before the first daemon status response", async () => {
    let resolveStatus: ((value: Response) => void) | undefined;
    const paths: string[] = [];
    const fetchMock = vi.fn((input: RequestInfo | URL) => {
      const url = new URL(
        input instanceof Request ? input.url : input,
        location.origin,
      );
      paths.push(url.pathname);
      if (url.pathname === "/api/ui/session/bootstrap") {
        return Promise.resolve(response(200, credentials));
      }
      if (url.pathname === "/api/status") {
        return new Promise<Response>((resolve) => {
          resolveStatus = resolve;
        });
      }
      return Promise.resolve(applicationResponse(input));
    });
    vi.stubGlobal("fetch", fetchMock);

    render(App);

    await vi.waitFor(() => expect(paths).toContain("/api/status"));
    await vi.waitFor(() => expect(paths).toContain("/api/jobs"), {
      timeout: 250,
    });
    resolveStatus?.(response(200, status));
  });

  test("uses the configured prefix for the application shell and navigation", async () => {
    const meta = document.createElement("meta");
    meta.name = "roborev-base-path";
    meta.content = "/roborev-ci";
    document.head.append(meta);
    history.replaceState(null, "", "/roborev-ci/reviews");

    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(
        input instanceof Request ? input.url : input,
        location.origin,
      );
      if (url.pathname === "/roborev-ci/api/ui/session/bootstrap") {
        return response(200, credentials);
      }
      if (url.pathname.startsWith("/roborev-ci/")) {
        const internal = new URL(url);
        internal.pathname = url.pathname.slice("/roborev-ci".length) || "/";
        return applicationResponse(internal);
      }
      return response(404);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(App);

    expect(
      await screen.findByRole("region", { name: "Review jobs" }),
    ).toBeInTheDocument();
    expect(
      screen.queryByRole("heading", { name: "Connect to Roborev" }),
    ).toBeNull();
    expect(screen.queryByLabelText("Daemon token")).toBeNull();
    expect(screen.getByRole("link", { name: "Roborev" })).toHaveAttribute(
      "href",
      "/roborev-ci/reviews",
    );
    await fireEvent.click(screen.getByRole("button", { name: "Analytics" }));
    expect(location.pathname).toBe("/roborev-ci/analytics");
  });

  test("keeps login available and shows the server cooldown after throttling", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(response(401))
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ code: "login_rate_limited" }), {
          status: 429,
          headers: { "Content-Type": "application/json", "Retry-After": "60" },
        }),
      );
    vi.stubGlobal("fetch", fetchMock);
    render(App);

    const input = await screen.findByLabelText("Daemon token");
    await fireEvent.input(input, { target: { value: "wrong-token" } });
    await fireEvent.submit(input.closest("form")!);

    expect(
      await screen.findByText(/Too many attempts\. Try again in \d+ seconds\./),
    ).toBeInTheDocument();
    expect(screen.getByLabelText("Daemon token")).toBeDisabled();
    expect(
      screen.getByRole("button", { name: /Try again in \d+s/ }),
    ).toBeDisabled();
    expect(
      screen.queryByRole("heading", { name: "Roborev is unavailable" }),
    ).toBeNull();
  });

  test("preserves modified clicks on the product link", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = new URL(
          input instanceof Request ? input.url : input,
          location.origin,
        );
        if (url.pathname === "/api/ui/session/bootstrap") {
          return response(200, credentials);
        }
        return applicationResponse(input);
      }),
    );
    render(App);

    await fireEvent.click(
      await screen.findByRole("button", { name: "Analytics" }),
    );
    const brand = screen.getByRole("link", { name: "Roborev" });
    const click = new MouseEvent("click", {
      bubbles: true,
      cancelable: true,
      ctrlKey: true,
    });
    brand.dispatchEvent(click);

    expect(click.defaultPrevented).toBe(false);
    expect(location.pathname).toBe("/analytics");
  });

  test("offers a retry after a bootstrap error", async () => {
    const fetchMock = vi
      .fn()
      .mockRejectedValueOnce(new Error("offline"))
      .mockResolvedValueOnce(response(200, credentials))
      .mockImplementation(applicationResponse);
    vi.stubGlobal("fetch", fetchMock);
    render(App);

    expect(await screen.findByText("offline")).toBeInTheDocument();
    await fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(
      await screen.findByRole("region", { name: "Review jobs" }),
    ).toBeInTheDocument();
  });

  test("shows action failures in the application shell", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = new URL(
          input instanceof Request ? input.url : input,
          location.origin,
        );
        if (url.pathname === "/api/ui/session/bootstrap") {
          return response(200, credentials);
        }
        if (url.pathname === "/api/status") return response(200, status);
        if (url.pathname === "/api/jobs") {
          return response(200, {
            jobs: [job],
            has_more: false,
            stats: { queued: 1, done: 0, closed: 0, open: 1 },
          });
        }
        if (url.pathname === "/api/review") return response(404);
        if (url.pathname === "/api/ui/review-projection") {
          return response(200, { responses: [] });
        }
        if (url.pathname === "/api/job/cancel") {
          return response(500, { detail: "cancel unavailable" });
        }
        if (url.pathname === "/api/stream/events") {
          return new Response(new ReadableStream({ start() {} }), {
            status: 200,
          });
        }
        return response(404);
      }),
    );
    render(App);

    const row = await screen.findByRole("button", { name: /17.*abc123/i });
    await fireEvent.click(row);
    expect(location.pathname).toBe("/reviews/17");
    expect(appOpened.reportScreenViewed.mock.calls).toEqual([["reviews"]]);
    await fireEvent.click(screen.getByRole("button", { name: "Cancel" }));

    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Failed to cancel job",
    );
    await fireEvent.click(screen.getByRole("link", { name: "Roborev" }));
    expect(location.pathname).toBe("/reviews");
    expect(appOpened.reportScreenViewed.mock.calls).toEqual([["reviews"]]);
  });

  test("releases the hidden tab's stream and catches up the queue and open review", async () => {
    const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    const streams: AbortSignal[] = [];
    const completedJob = { ...job, status: "done" };
    let completed = false;
    renderAuthenticatedApp("/reviews/17", (url, input, init) => {
      if (url.pathname === "/api/stream/events") {
        streams.push(input instanceof Request ? input.signal : init!.signal!);
      }
      if (url.pathname === "/api/jobs") {
        const jobs = url.searchParams.has("id")
          ? [completed ? completedJob : job]
          : completed
            ? [{ ...job, id: 18, commit_subject: "New queued job" }]
            : [];
        return response(200, { jobs, has_more: false });
      }
      if (url.pathname === "/api/ui/review-projection")
        return response(200, { responses: [] });
      if (url.pathname === "/api/review" && completed)
        return response(200, {
          id: 7,
          job_id: 17,
          output: "Finished while hidden",
          job: completedJob,
        });
    });

    await screen.findByText(/review in progress/i);
    expect(streams).toHaveLength(1);
    hidden.mockReturnValue(true);
    document.dispatchEvent(new Event("visibilitychange"));
    expect(streams[0]?.aborted).toBe(true);

    completed = true;
    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event("visibilitychange"));
    await screen.findByText("New queued job");
    await screen.findByText("Finished while hidden");
    expect(streams).toHaveLength(2);
  });

  test("releases a hidden log stream and shows output missed while away", async () => {
    const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    const streams: AbortSignal[] = [];
    let status = "running";
    let output = "Final output";
    let startedAt = "2026-08-13T20:01:00Z";
    const activeStreams = () => streams.filter((signal) => !signal.aborted);
    const lines = ["Started", "Recent"];
    renderAuthenticatedApp("/reviews/17", (url, input, init) => {
      if (url.pathname === "/api/jobs")
        return response(200, {
          jobs: [{ ...job, status, started_at: startedAt }],
          has_more: false,
        });
      if (url.pathname === "/api/ui/review-projection")
        return response(200, { responses: [] });
      if (url.pathname === "/api/job/output") {
        if (!url.searchParams.has("stream"))
          return response(200, { lines: [{ text: output }] });
        streams.push(input instanceof Request ? input.signal : init!.signal!);
        return new Response(
          new ReadableStream({
            start(controller) {
              for (const text of lines) {
                const line = JSON.stringify({ type: "line", text });
                controller.enqueue(new TextEncoder().encode(line + "\n"));
              }
            },
          }),
        );
      }
    });

    await fireEvent.click(await screen.findByRole("button", { name: "Log" }));
    await screen.findByText("Started");
    hidden.mockReturnValue(true);
    document.dispatchEvent(new Event("visibilitychange"));
    expect(activeStreams()).toHaveLength(0);

    // Only the tail is still in the daemon's buffer.
    lines.shift();
    lines.push("Reviewing");
    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event("visibilitychange"));
    await screen.findByText("Reviewing");
    expect(screen.queryByText("Started")).not.toBeInTheDocument();
    expect(screen.getAllByText("Recent")).toHaveLength(1);
    expect(streams).toHaveLength(2);
    expect(activeStreams()).toHaveLength(1);

    hidden.mockReturnValue(true);
    document.dispatchEvent(new Event("visibilitychange"));
    startedAt = "2026-08-13T20:03:00Z";
    lines.length = 0;
    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event("visibilitychange"));
    await waitFor(() =>
      expect(screen.queryByText("Reviewing")).not.toBeInTheDocument(),
    );
    expect(activeStreams()).toHaveLength(1);

    hidden.mockReturnValue(true);
    document.dispatchEvent(new Event("visibilitychange"));
    status = "done";
    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event("visibilitychange"));
    await screen.findByText("Final output");
    expect(activeStreams()).toHaveLength(0);

    // A rerun finishes while hidden, so the job still looks done.
    hidden.mockReturnValue(true);
    document.dispatchEvent(new Event("visibilitychange"));
    output = "Rerun output";
    startedAt = "2026-08-13T20:05:00Z";
    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event("visibilitychange"));
    await screen.findByText("Rerun output");
    expect(screen.queryByText("Final output")).not.toBeInTheDocument();
  });

  test("refreshes an off-page deep-linked review from matching events", async () => {
    const createReviewStore = reviewModule.createReviewStore;
    let refresh: ReturnType<typeof vi.spyOn> | undefined;
    vi.spyOn(reviewModule, "createReviewStore").mockImplementation(
      (options) => {
        const store = createReviewStore(options);
        refresh = vi.spyOn(store, "loadReview");
        return store;
      },
    );
    let reads = 0;
    let holdNext = false;
    let refreshed = false;
    let release: ((value: Response) => void) | undefined;
    const reviewExecutions = () =>
      (
        (refresh?.mock.results ?? []) as Array<{
          type: string;
          value: unknown;
        }>
      ).flatMap((result) =>
        result.type === "return" ? [result.value as Promise<void>] : [],
      );
    history.replaceState(null, "", "/reviews/42");
    const encoder = new TextEncoder();
    let eventStream: ReadableStreamDefaultController<Uint8Array> | undefined;
    let completed = false;
    let closed = false;
    const selectedJob = () => ({
      id: 42,
      agent: "test",
      agentic: false,
      enqueued_at: "2026-08-13T20:00:00Z",
      git_ref: "abc123",
      job_type: "review",
      prompt_prebuilt: false,
      repo_id: 1,
      repo_name: "example/repo",
      retry_count: 0,
      status: completed ? "done" : "running",
      ...(completed ? { finished_at: "2026-08-13T20:01:00Z" } : {}),
    });
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = new URL(
          input instanceof Request ? input.url : input,
          location.origin,
        );
        if (url.pathname === "/api/ui/session/bootstrap") {
          return response(200, credentials);
        }
        if (url.pathname === "/api/status") return response(200, status);
        if (url.pathname === "/api/jobs") {
          if (url.searchParams.get("id") === "42") {
            return response(200, {
              jobs: [selectedJob()],
              has_more: false,
              stats: { done: completed ? 1 : 0, closed: 0, open: 1 },
            });
          }
          return response(200, {
            jobs: [],
            has_more: false,
            stats: { done: 0, closed: 0, open: 0 },
          });
        }
        if (url.pathname === "/api/review") {
          reads++;
          if (holdNext) {
            holdNext = false;
            return new Promise<Response>((resolve) => {
              release = resolve;
            });
          }
          if (!completed) return response(404);
          return response(200, {
            id: 7,
            job_id: 42,
            output: refreshed
              ? "Refreshed review output"
              : "Fresh review output",
            prompt: "Review this change",
            closed,
            job: selectedJob(),
          });
        }
        if (url.pathname === "/api/ui/review-projection") {
          return response(200, { responses: [] });
        }
        if (url.pathname === "/api/stream/events") {
          return new Response(
            new ReadableStream<Uint8Array>({
              start(controller) {
                eventStream = controller;
              },
            }),
            { status: 200 },
          );
        }
        return response(404);
      }),
    );
    render(App);

    expect(await screen.findByText("Review in progress…")).toBeInTheDocument();
    await vi.waitFor(() => expect(eventStream).toBeDefined());

    completed = true;
    eventStream?.enqueue(
      encoder.encode(
        `${JSON.stringify({
          type: "review.completed",
          ts: "2026-08-13T20:01:00Z",
          job_id: 42,
          repo: "/workspace/repo",
          repo_name: "repo",
          sha: "abc123",
        })}\n`,
      ),
    );
    expect(await screen.findByText("Fresh review output")).toBeInTheDocument();

    closed = true;
    eventStream?.enqueue(
      encoder.encode(
        `${JSON.stringify({
          type: "review.closed",
          ts: "2026-08-13T20:02:00Z",
          job_id: 42,
          repo: "/workspace/repo",
          repo_name: "repo",
          sha: "abc123",
        })}\n`,
      ),
    );
    expect(
      await screen.findByRole("button", { name: "Reopen" }),
    ).toBeInTheDocument();
    await Promise.all(reviewExecutions());
    const readsBeforeBurst = reads;
    holdNext = true;
    const update = encoder.encode(
      `${JSON.stringify({ type: "review.updated", ts: "2026-08-13T20:03:00Z", job_id: 99, repo: "example", repo_name: "example", sha: "abc" })}\n`,
    );
    eventStream!.enqueue(update);
    await vi.waitFor(() => expect(release).toBeDefined());
    const refreshCount = refresh!.mock.calls.length;
    eventStream!.enqueue(update);
    await vi.waitFor(() =>
      expect(refresh).toHaveBeenCalledTimes(refreshCount + 1),
    );
    eventStream!.enqueue(update);
    await vi.waitFor(() =>
      expect(refresh).toHaveBeenCalledTimes(refreshCount + 2),
    );
    expect(reads).toBe(readsBeforeBurst + 1);
    expect(screen.getByText("Fresh review output")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Reopen" })).toBeInTheDocument();
    expect(screen.queryByText("Loading review…")).not.toBeInTheDocument();
    refreshed = true;
    release!(
      response(200, {
        id: 7,
        job_id: 42,
        output: "Fresh review output",
        prompt: "Review this change",
        closed,
        job: selectedJob(),
      }),
    );
    expect(
      await screen.findByText("Refreshed review output"),
    ).toBeInTheDocument();
    await Promise.all(reviewExecutions());
    expect(reads).toBe(readsBeforeBurst + 2);
  });

  test("keeps the application mounted while a lost session is renewed", async () => {
    let bootstraps = 0;
    let statusCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(
        input instanceof Request ? input.url : input,
        location.origin,
      );
      if (url.pathname === "/api/ui/session/bootstrap") {
        bootstraps += 1;
        return response(200, credentials);
      }
      if (url.pathname === "/api/status") {
        statusCalls += 1;
        return statusCalls === 1 ? response(401) : response(200, status);
      }
      return applicationResponse(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(App);

    await vi.waitFor(() => expect(bootstraps).toBe(2));
    expect(
      await screen.findByRole("region", { name: "Review jobs" }),
    ).toBeInTheDocument();
    expect(appOpened.reportScreenViewed.mock.calls).toEqual([["reviews"]]);
  });

  test("keeps a lost review's Retry and request ID through a failed session renewal", async () => {
    let bootstraps = 0;
    const reviewIDs: string[] = [];
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const request =
        input instanceof Request
          ? input
          : new Request(new URL(input, location.origin));
      const url = new URL(request.url);
      if (url.pathname === "/api/ui/session/bootstrap") {
        bootstraps += 1;
        return bootstraps === 2
          ? response(500, { detail: "daemon restarting" })
          : response(200, credentials);
      }
      if (url.pathname === "/api/status") {
        return response(200, {
          ...status,
          review_agents_available: true,
          automatic_review_agents_available: true,
        });
      }
      if (url.pathname === "/api/ui/repositories") {
        return response(200, {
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
      }
      if (url.pathname === "/api/ui/repositories/review") {
        reviewIDs.push((await request.json()).request_id);
        if (reviewIDs.length === 1) throw new TypeError("Failed to fetch");
        return response(200, { queued: true, reason: "" });
      }
      return applicationResponse(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(App);

    await fireEvent.click(
      await screen.findByRole("button", { name: "Review latest commit" }),
    );
    expect(
      await screen.findByText(
        "/project: Could not confirm the review started.",
      ),
    ).toBeInTheDocument();

    sessionStorage.clear();
    globalThis.dispatchEvent(new Event(sessionLostEvent));
    expect(
      await screen.findByRole("heading", { name: "Roborev is unavailable" }),
    ).toBeInTheDocument();
    await fireEvent.click(screen.getByRole("button", { name: "Retry" }));

    const retry = await screen.findByRole("button", { name: "Retry" });
    expect(
      screen.getByText("/project: Could not confirm the review started."),
    ).toBeVisible();
    await fireEvent.click(retry);
    await vi.waitFor(() => expect(reviewIDs).toHaveLength(2));
    expect(reviewIDs[1]).toBe(reviewIDs[0]);
  });

  test("returns to session bootstrap when the current session is rejected", async () => {
    let statusCalls = 0;
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(
        input instanceof Request ? input.url : input,
        location.origin,
      );
      if (url.pathname === "/api/ui/session/bootstrap") {
        return statusCalls === 0 ? response(200, credentials) : response(401);
      }
      if (url.pathname === "/api/status") {
        statusCalls += 1;
        return statusCalls === 1 ? response(401) : response(200, status);
      }
      if (url.pathname === "/api/ui/session/login")
        return response(200, credentials);
      return applicationResponse(input);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(App);

    expect(
      await screen.findByRole("heading", { name: "Connect to Roborev" }),
    ).toBeInTheDocument();
    expect(appOpened.reportScreenViewed.mock.calls).toEqual([["reviews"]]);
    expect(
      screen.queryByRole("region", { name: "Review jobs" }),
    ).not.toBeInTheDocument();
    await fireEvent.input(screen.getByLabelText("Daemon token"), {
      target: { value: "replacement-token" },
    });
    await fireEvent.click(screen.getByRole("button", { name: "Connect" }));
    expect(
      await screen.findByRole("region", { name: "Review jobs" }),
    ).toBeInTheDocument();
    expect(appOpened.reportScreenViewed.mock.calls).toEqual([["reviews"]]);
  });

  async function showErrorBehindReviews(path: string): Promise<string[]> {
    let bootstraps = 0;
    const actions: string[] = [];
    history.replaceState(null, "", path);
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = new URL(
          input instanceof Request ? input.url : input,
          location.origin,
        );
        if (url.pathname === "/api/ui/session/bootstrap") {
          bootstraps += 1;
          return bootstraps === 1
            ? response(200, credentials)
            : response(500, { detail: "daemon restarting" });
        }
        if (url.pathname === "/api/jobs") {
          return response(200, {
            jobs: [job],
            has_more: false,
            stats: { queued: 1, done: 0, closed: 0, open: 1 },
          });
        }
        if (url.pathname === "/api/ui/review-projection") {
          return response(200, { responses: [] });
        }
        if (
          url.pathname === "/api/job/cancel" ||
          url.pathname === "/api/job/rerun" ||
          url.pathname === "/api/review/close"
        ) {
          actions.push(url.pathname);
          return response(200, {});
        }
        return applicationResponse(input);
      }),
    );
    render(App);
    await screen.findByRole("button", { name: /17.*abc123/i });
    return actions;
  }

  test("ignores review shortcuts behind the error screen", async () => {
    const actions = await showErrorBehindReviews("/reviews/17");
    globalThis.dispatchEvent(new Event(sessionLostEvent));
    await screen.findByRole("heading", { name: "Roborev is unavailable" });

    for (const key of ["x", "r", "a"]) {
      await fireEvent.keyDown(document.body, { key });
    }
    await tick();
    expect(actions).toEqual([]);
  });

  test("lets Enter reach a focused review list button with a job highlighted", async () => {
    await showErrorBehindReviews("/reviews");
    await fireEvent.keyDown(document.body, { key: "j" });
    const button = within(screen.getAllByRole("columnheader")[0]).getByRole(
      "button",
    );

    const enter = new KeyboardEvent("keydown", {
      key: "Enter",
      bubbles: true,
      cancelable: true,
    });
    button.dispatchEvent(enter);
    expect(enter.defaultPrevented).toBe(false);
    expect(location.pathname).toBe("/reviews");
  });

  async function showQueue(
    jobs: Array<typeof job>,
    members: Array<typeof job> = [],
  ): Promise<{ actions: string[]; row: (id: number) => HTMLElement }> {
    const actions: string[] = [];
    renderAuthenticatedApp("/reviews", (url, input, init) => {
      if (url.pathname === "/api/jobs") {
        const id = url.searchParams.get("id");
        const rows = url.searchParams.has("panel_run") ? members : jobs;
        return response(200, {
          jobs: rows.filter((each) => id === null || each.id === Number(id)),
          has_more: false,
          stats: { queued: jobs.length, done: 0, closed: 0, open: 1 },
        });
      }
      if (url.pathname === "/api/ui/review-projection") {
        return response(200, { responses: [] });
      }
      if (
        url.pathname !== "/api/job/cancel" &&
        url.pathname !== "/api/job/rerun"
      )
        return;
      const body =
        input instanceof Request
          ? input.clone().json()
          : Promise.resolve(JSON.parse(String(init?.body)));
      return body.then(
        ({ job_id, request_id }: { job_id: number; request_id?: string }) => {
          const action = url.pathname.split("/").at(-1);
          actions.push(`${action} ${job_id}`);
          return response(
            200,
            action === "rerun"
              ? { success: true, job_id, request_id }
              : { success: true },
          );
        },
      );
    });
    const row = (id: number) =>
      screen.getByRole("button", { name: new RegExp(`^${id} `) });
    await screen.findByRole("button", { name: new RegExp(`^${jobs[0]!.id} `) });
    return { actions, row };
  }

  test("opens the row j moved to, not the row last clicked, on Enter", async () => {
    const { row } = await showQueue([job, { ...job, id: 18 }]);

    row(17).focus();
    await fireEvent.click(row(17));
    expect(location.pathname).toBe("/reviews/17");
    await fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    await fireEvent.keyDown(document.activeElement!, { key: "j" });
    await tick();
    await fireEvent.keyDown(document.activeElement!, { key: "Enter" });

    expect(location.pathname).toBe("/reviews/18");
  });

  const queue = [
    job,
    { ...job, id: 18, status: "done" },
    { ...job, id: 19 },
    { ...job, id: 20 },
    { ...job, id: 21 },
  ];

  async function press(key: string): Promise<void> {
    await fireEvent.keyDown(document.activeElement!, { key });
    await tick();
  }

  test("cancels and reruns the highlighted row with no review open", async () => {
    const { actions, row } = await showQueue(queue);

    await press("j");
    expect(row(17)).toHaveFocus();
    await press("x");
    await vi.waitFor(() => expect(actions).toEqual(["cancel 17"]));
    await press("j");
    await press("r");

    await vi.waitFor(() => expect(actions).toEqual(["cancel 17", "rerun 18"]));

    // Tab focus moves the target, not only j.
    row(19).focus();
    await tick();
    await press("x");
    await vi.waitFor(() => expect(actions.at(-1)).toBe("cancel 19"));

    // An open review wins over the highlighted row.
    await fireEvent.click(row(20));
    row(20).focus();
    await press("j");
    expect(row(21)).toHaveFocus();
    await press("x");
    await vi.waitFor(() =>
      expect(actions).toEqual([
        "cancel 17",
        "rerun 18",
        "cancel 19",
        "cancel 20",
      ]),
    );
  });

  test("keeps focus on a row the reload moves, and takes it from nothing else", async () => {
    const jobs = queue.map((each) =>
      each.id === 21 ? { ...each, status: "done" } : each,
    );
    const { row } = await showQueue(jobs);
    const expectFirst = (id: number) =>
      vi.waitFor(() =>
        expect(document.querySelector(".job-row")).toBe(row(id)),
      );

    for (let i = 0; i < jobs.length; i++) await press("j");
    // The daemon lists a rerun job first.
    jobs.unshift(jobs.pop()!);
    await press("r");
    await expectFirst(21);
    await vi.waitFor(() => expect(row(21)).toHaveFocus());

    const sort = within(screen.getAllByRole("columnheader")[0]).getByRole(
      "button",
    );
    sort.focus();
    jobs.reverse();
    await fireEvent.click(sort);
    await expectFirst(20);
    await tick();
    expect(sort).toHaveFocus();
  });

  test("moves focus to the panel row when Left Arrow removes a focused member", async () => {
    const run = { panel_run_uuid: "run-1" };
    const panel = {
      ...job,
      ...run,
      panel_role: "synthesis",
      panel_summary: { members_total: 1 },
    };
    const member = { ...job, ...run, id: 18, panel_role: "member" };
    const { row } = await showQueue([panel], [member]);

    await press("j");
    await press("ArrowRight");
    await screen.findByRole("button", { name: /^18 / });
    await press("j");
    expect(row(18)).toHaveFocus();
    await press("ArrowLeft");

    await vi.waitFor(() => expect(row(17)).toHaveFocus());
    expect(row(17)).toHaveClass("highlighted");
  });

  test.each([
    ["status", "Filter reviews by status", ".kit-filter-dropdown__panel"],
    ["repository", "Filter by repository", ".repo-picker .dropdown"],
  ])(
    "ignores queue keys while the %s filter dropdown is open",
    async (_name, title, panel) => {
      const running = { ...job, status: "running" };
      const { actions, row } = await showQueue([
        running,
        { ...running, id: 18 },
        { ...job, id: 19, status: "done" },
      ]);
      await press("j");
      await press("j");
      const trigger = screen.getByTitle(title);
      trigger.focus();
      await fireEvent.click(trigger);
      const option = document.querySelector<HTMLElement>(`${panel} button`)!;
      option.focus();

      async function expectIgnored(target: HTMLElement): Promise<void> {
        for (const key of ["j", "k", "x"]) {
          const event = new KeyboardEvent("keydown", {
            key,
            bubbles: true,
            cancelable: true,
          });
          target.dispatchEvent(event);
          await tick();
          expect(event.defaultPrevented, key).toBe(false);
          expect(target, key).toHaveFocus();
          expect(row(18), key).toHaveClass("highlighted");
        }
      }

      await expectIgnored(option);
      trigger.focus();
      await expectIgnored(trigger);
      // A click on a heading or blank space in the menu leaves focus on the page.
      trigger.blur();
      await expectIgnored(document.body);

      // Tabbing onto a row leaves the dropdown open, and the keys work there.
      // Nothing was sent before that.
      row(18).focus();
      expect(document.querySelector(panel)).not.toBeNull();
      await press("j");
      expect(row(19)).toHaveFocus();
      await press("k");
      expect(row(18)).toHaveFocus();
      await press("x");
      await vi.waitFor(() => expect(actions).toEqual(["cancel 18"]));
      await press("j");
      await press("r");
      await vi.waitFor(() =>
        expect(actions).toEqual(["cancel 18", "rerun 19"]),
      );
    },
  );
});
