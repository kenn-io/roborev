import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";

import {
  decodeRoborevNdjson,
  executeRoborevRequest,
  loadRoborevJobOutput,
  parseLogLinePayload,
  retryIdempotentRead,
  roborevEventStream,
  roborevJobOutputStream,
  RoborevStreamError,
} from "./client";
import { roborevFetch } from "./generated-fetch";
import type { Fetch } from "./session";
import { getListJobsUrl } from "./generated/jobs/jobs";
import { getGetWebAnalyticsUrl } from "./generated/web-ui/web-ui";

async function collectAsync<T>(iterable: AsyncIterable<T>): Promise<T[]> {
  const items: T[] = [];
  for await (const item of iterable) items.push(item);
  return items;
}

afterEach(() => {
  document.head.querySelector('meta[name="roborev-base-path"]')?.remove();
});

describe("native Roborev client", () => {
  const readJobs = (fetch: Fetch) =>
    retryIdempotentRead((signal) =>
      executeRoborevRequest(
        "jobs",
        (requestSignal) =>
          roborevFetch("/api/jobs", {
            signal: requestSignal,
            roborevTransport: { baseUrl: "/", fetch },
          }),
        signal,
      ),
    );

  test.each(["body", "loader", "malformed"])(
    "handles %s read failures",
    async (kind) => {
      vi.useFakeTimers();
      try {
        const request = vi.fn();
        let promise: Promise<unknown>;
        if (kind === "loader") {
          request.mockRejectedValue(new TypeError("bad access"));
          promise = retryIdempotentRead((signal) =>
            executeRoborevRequest("jobs", request, signal),
          );
        } else {
          if (kind === "body") {
            const broken = new Response(
              new ReadableStream({
                start(controller) {
                  controller.error(new TypeError("connection lost"));
                },
              }),
              { headers: { "Content-Type": "application/json" } },
            );
            request
              .mockResolvedValueOnce(broken)
              .mockResolvedValue(Response.json({ jobs: [] }));
          } else {
            request.mockResolvedValue(
              new Response("{", {
                headers: { "Content-Type": "application/json" },
              }),
            );
          }
          promise = readJobs(request);
        }
        const settled = promise.then(
          (value) => ({ ok: true as const, value }),
          (error: unknown) => ({ ok: false as const, error }),
        );
        await vi.runAllTimersAsync();
        const result = await settled;
        if (kind === "body") {
          expect(result).toEqual({ ok: true, value: { jobs: [] } });
        } else {
          expect(result.ok).toBe(false);
        }
        expect(request).toHaveBeenCalledTimes(kind === "body" ? 2 : 1);
      } finally {
        vi.useRealTimers();
      }
    },
  );

  beforeEach(() => {
    sessionStorage.clear();
  });

  test("uses direct daemon paths through the authenticated transport", async () => {
    sessionStorage.setItem("roborev.web.session", "tab");
    sessionStorage.setItem("roborev.web.csrf", "csrf");
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      void input;
      return new Response(JSON.stringify({ version: "dev" }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    });
    await roborevFetch("/api/status", {
      roborevTransport: { baseUrl: "/", fetch: fetchMock },
    });

    const calls = fetchMock.mock.calls as unknown as Array<[RequestInfo | URL]>;
    const request = calls[0]![0] as unknown as Request;
    expect(new URL(request.url).pathname).toBe("/api/status");
    expect(request.headers.get("X-Roborev-Web-Session")).toBe("tab");
  });

  test("prefixes API requests exactly once", async () => {
    const meta = document.createElement("meta");
    meta.name = "roborev-base-path";
    meta.content = "/roborev-ci";
    document.head.append(meta);
    const fetchMock = vi.fn(
      async () =>
        new Response(JSON.stringify({ version: "dev" }), { status: 200 }),
    );
    await roborevFetch("/api/status", {
      roborevTransport: { baseUrl: "/roborev-ci/", fetch: fetchMock },
    });

    const calls = fetchMock.mock.calls as unknown as Array<[RequestInfo | URL]>;
    const request = calls[0]![0] as unknown as Request;
    expect(new URL(request.url).pathname).toBe("/roborev-ci/api/status");
  });

  test("prefixes events, log snapshots, and live logs exactly once", async () => {
    const meta = document.createElement("meta");
    meta.name = "roborev-base-path";
    meta.content = "/reviews";
    document.head.append(meta);
    const paths: string[] = [];
    const fetch: Fetch = async (input) => {
      const url = new URL((input as Request).url);
      paths.push(url.pathname + url.search);
      return new Response(
        url.searchParams.has("stream")
          ? '{"type":"complete","status":"done"}\n'
          : "{}",
      );
    };

    const events = roborevEventStream("/", { fetch });
    await events.next();
    await events.return(undefined);
    await loadRoborevJobOutput("/reviews/", 7, { fetch });
    await collectAsync(roborevJobOutputStream("/reviews/", 7, { fetch }));

    expect(paths).toEqual([
      "/reviews/api/stream/events",
      "/reviews/api/job/output?job_id=7",
      "/reviews/api/job/output?job_id=7&stream=1",
    ]);
  });

  test("encodes repeatable query filters as repeated keys", () => {
    const analytics = new URL(
      getGetWebAnalyticsUrl({
        project: ["project-a", "project-b"],
        source: ["codex", "claude"],
      }),
      "https://example.com",
    );
    expect(analytics.searchParams.getAll("project")).toEqual([
      "project-a",
      "project-b",
    ]);
    expect(analytics.searchParams.getAll("source")).toEqual([
      "codex",
      "claude",
    ]);

    const emptyAnalytics = new URL(
      getGetWebAnalyticsUrl({ project: [], source: [] }),
      "https://example.com",
    );
    expect(Array.from(emptyAnalytics.searchParams)).toEqual([]);

    const jobs = new URL(
      getListJobsUrl({ repo: ["/repo/a", "/repo/b"] }),
      "https://example.com",
    );
    expect(jobs.searchParams.getAll("repo")).toEqual(["/repo/a", "/repo/b"]);
  });

  test("decodes complete and trailing NDJSON records", async () => {
    const response = new Response(
      '{"ts":"one","text":"first"}\n{"ts":"two","text":"second"}',
    );

    const records = await collectAsync(
      decodeRoborevNdjson(response, parseLogLinePayload, "test stream", "fail"),
    );

    expect(records.map((record) => record.text)).toEqual(["first", "second"]);
  });

  test("skips malformed output records when the stream policy allows it", async () => {
    const response = new Response(
      '{"text":"first"}\nnot-json\n{"text":"second"}\n',
    );

    const records = await collectAsync(
      decodeRoborevNdjson(response, parseLogLinePayload, "test stream", "skip"),
    );

    expect(records.map((record) => record.text)).toEqual(["first", "second"]);
  });
});

describe("job output stream", () => {
  test("emits line records and requires a completion marker", async () => {
    const records = await collectAsync(
      roborevJobOutputStream("http://roborev.test", 7, {
        fetch: async () =>
          new Response(
            '{"type":"line","text":"one"}\n{"type":"complete","status":"done"}\n',
            { status: 200 },
          ),
      }),
    );

    expect(records.map((record) => record.text)).toEqual(["one"]);
  });

  test("fails retryably when output ends before its completion marker", async () => {
    await expect(
      collectAsync(
        roborevJobOutputStream("http://roborev.test", 7, {
          fetch: async () =>
            new Response('{"type":"line","text":"partial"}\n', {
              status: 200,
            }),
        }),
      ),
    ).rejects.toSatisfy(
      (failure: unknown) =>
        failure instanceof RoborevStreamError && failure.retryable,
    );
  });

  test("classifies transient HTTP failures as retryable", async () => {
    await expect(
      collectAsync(
        roborevJobOutputStream("http://roborev.test", 7, {
          fetch: async () => new Response(null, { status: 503 }),
        }),
      ),
    ).rejects.toSatisfy(
      (failure: unknown) =>
        failure instanceof RoborevStreamError && failure.retryable,
    );
  });

  test("retries an unauthorized open so it reconnects after session renewal", async () => {
    await expect(
      collectAsync(
        roborevJobOutputStream("http://roborev.test", 7, {
          fetch: async () => new Response(null, { status: 401 }),
        }),
      ),
    ).rejects.toSatisfy(
      (failure: unknown) =>
        failure instanceof RoborevStreamError && failure.retryable,
    );
  });
});

describe("event stream", () => {
  test("retries an unauthorized open so it reconnects after session renewal", async () => {
    await expect(
      collectAsync(
        roborevEventStream("http://roborev.test", {
          fetch: async () => new Response(null, { status: 401 }),
        }),
      ),
    ).rejects.toSatisfy(
      (failure: unknown) =>
        failure instanceof RoborevStreamError && failure.retryable,
    );
  });
});
