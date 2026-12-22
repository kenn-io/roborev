import { afterEach, describe, expect, it, vi } from "vitest";
import { createLogStore, type LogStore } from "./log.svelte";

const encoder = new TextEncoder();
const stores: LogStore[] = [];

function makeLogStore(options: {
  readonly baseUrl: string;
  readonly onError?: (msg: string) => void;
}): LogStore {
  const store = createLogStore(options);
  stores.push(store);
  return store;
}

function requestURL(input: RequestInfo | URL): string {
  return input instanceof Request ? input.url : String(input);
}

function requestSignal(
  input: RequestInfo | URL,
  init?: RequestInit,
): AbortSignal | undefined {
  return input instanceof Request
    ? (input.signal ?? undefined)
    : (init?.signal ?? undefined);
}

function ndjsonResponse(lines: unknown[], status = "done"): Response {
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const line of lines) {
        controller.enqueue(encoder.encode(`${JSON.stringify(line)}\n`));
      }
      controller.enqueue(
        encoder.encode(`${JSON.stringify({ type: "complete", status })}\n`),
      );
      controller.close();
    },
  });
  return new Response(body, {
    status: 200,
    headers: { "Content-Type": "application/x-ndjson" },
  });
}

describe("createLogStore", () => {
  afterEach(() => {
    for (const store of stores.splice(0)) store.dispose();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it("publishes a live replay together on the next frame", async () => {
    vi.useFakeTimers();
    const texts = Array.from({ length: 100 }, (_, i) => `line ${i}`);
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        for (const text of texts) {
          controller.enqueue(
            encoder.encode(`${JSON.stringify({ type: "line", text })}\n`),
          );
        }
      },
    });
    vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(body));
    const store = makeLogStore({ baseUrl: "http://roborev.test" });

    store.startStreaming(77);
    await vi.advanceTimersByTimeAsync(0);
    expect(store.getLines()).toHaveLength(0);
    vi.advanceTimersToNextFrame();
    expect(store.getLines().map((line) => line.text)).toEqual(texts);
  });

  it("keeps publishing when the tab hides before a frame", async () => {
    vi.useFakeTimers();
    const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(false);
    let stream!: ReadableStreamDefaultController<Uint8Array>;
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        stream = controller;
      },
    });
    vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(body));
    const store = makeLogStore({ baseUrl: "http://roborev.test" });

    store.startStreaming(77);
    stream.enqueue(encoder.encode('{"type":"line","text":"first"}\n'));
    await vi.advanceTimersByTimeAsync(0);
    hidden.mockReturnValue(true);
    document.dispatchEvent(new Event("visibilitychange"));
    stream.enqueue(encoder.encode('{"type":"line","text":"second"}\n'));
    await vi.advanceTimersByTimeAsync(1);
    expect(store.getLines().map((line) => line.text)).toEqual([
      "first",
      "second",
    ]);
  });

  it("loads completed job output snapshots from the JSON response", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response(
        JSON.stringify({
          lines: [
            {
              ts: "2026-04-11T11:00:00Z",
              text: "finished review",
              line_type: "text",
            },
          ],
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      ),
    );
    const store = makeLogStore({ baseUrl: "http://roborev.test" });

    store.loadSnapshot(42);

    await vi.waitFor(() => expect(store.getLines()).toHaveLength(1));
    expect(requestURL(fetchMock.mock.calls[0]![0])).toBe(
      "http://roborev.test/api/job/output?job_id=42",
    );
    expect(store.getLines()).toEqual([
      {
        ts: "2026-04-11T11:00:00Z",
        text: "finished review",
        lineType: "text",
      },
    ]);
  });

  it("streams live job output from the NDJSON job output endpoint", async () => {
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockResolvedValueOnce(
        ndjsonResponse([
          {
            type: "line",
            ts: "2026-04-11T11:00:01Z",
            text: "running review",
            line_type: "tool",
          },
        ]),
      )
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            lines: [
              {
                ts: "2026-04-11T11:00:01Z",
                text: "running review",
                line_type: "tool",
              },
            ],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      );
    const store = makeLogStore({ baseUrl: "http://roborev.test" });

    store.startStreaming(77);

    await vi.waitFor(() => expect(store.isStreaming()).toBe(false));
    expect(requestURL(fetchMock.mock.calls[0]![0])).toBe(
      "http://roborev.test/api/job/output?job_id=77&stream=1",
    );
    expect(
      requestSignal(fetchMock.mock.calls[0]![0], fetchMock.mock.calls[0]![1]),
    ).toBeInstanceOf(AbortSignal);
    expect(store.getLines()).toEqual([
      {
        ts: "2026-04-11T11:00:01Z",
        text: "running review",
        lineType: "tool",
      },
    ]);
  });

  it("reconciles the authoritative snapshot after a completed stream", async () => {
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockResolvedValueOnce(
        ndjsonResponse([{ type: "line", text: "first", line_type: "text" }]),
      )
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            lines: [
              { text: "first", line_type: "text" },
              { text: "record dropped by stream", line_type: "text" },
            ],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      );
    const store = makeLogStore({ baseUrl: "http://roborev.test" });

    store.startStreaming(81);

    await vi.waitFor(() => expect(store.isStreaming()).toBe(false));
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(requestURL(fetchMock.mock.calls[1]![0])).toBe(
      "http://roborev.test/api/job/output?job_id=81",
    );
    expect(store.getLines().map((line) => line.text)).toEqual([
      "first",
      "record dropped by stream",
    ]);
  });

  it("reconnects a live output stream after a transient transport failure", async () => {
    vi.useFakeTimers();
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockRejectedValueOnce(new TypeError("connection reset"))
      .mockResolvedValueOnce(
        ndjsonResponse([
          {
            type: "line",
            ts: "2026-04-11T11:00:03Z",
            text: "reconnected output",
            line_type: "text",
          },
        ]),
      )
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            lines: [
              {
                ts: "2026-04-11T11:00:03Z",
                text: "reconnected output",
                line_type: "text",
              },
            ],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      );
    const store = makeLogStore({ baseUrl: "http://roborev.test" });

    store.startStreaming(79);
    await vi.advanceTimersByTimeAsync(1_000);

    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(store.getLines().map((line) => line.text)).toEqual([
      "reconnected output",
    ]);
  });

  it("reconnects a live output stream after the session expires and renews", async () => {
    vi.useFakeTimers();
    const snapshot = () =>
      new Response(
        JSON.stringify({
          lines: [{ ts: "t1", text: "after login", line_type: "text" }],
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      );
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      .mockResolvedValueOnce(
        ndjsonResponse([
          { type: "line", ts: "t1", text: "after login", line_type: "text" },
        ]),
      )
      .mockResolvedValueOnce(snapshot());
    const store = makeLogStore({ baseUrl: "http://roborev.test" });

    store.startStreaming(80);
    await vi.advanceTimersByTimeAsync(60_000);

    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(store.getLines().map((line) => line.text)).toEqual(["after login"]);
  });

  it("reports a completed job snapshot that keeps failing", async () => {
    vi.useFakeTimers();
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockImplementation(async () => new Response(null, { status: 500 }));
    const onError = vi.fn();
    const store = makeLogStore({
      baseUrl: "http://roborev.test",
      onError,
    });

    store.loadSnapshot(82);
    await vi.advanceTimersByTimeAsync(60_000);

    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(onError).toHaveBeenCalledExactlyOnceWith(
      "Could not load the review log.",
    );
  });

  it("loads a completed job snapshot after a long sign-in", async () => {
    vi.useFakeTimers();
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            lines: [{ ts: "t1", text: "after login", line_type: "text" }],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      );
    const onError = vi.fn();
    const store = makeLogStore({
      baseUrl: "http://roborev.test",
      onError,
    });

    store.loadSnapshot(84);
    await vi.advanceTimersByTimeAsync(60_000);

    expect(fetchMock).toHaveBeenCalledTimes(5);
    expect(onError).not.toHaveBeenCalled();
    expect(store.getLines().map((line) => line.text)).toEqual(["after login"]);
  });

  it("keeps existing output and reconnects when an attempt is requeued", async () => {
    vi.useFakeTimers();
    let nextAttempt: ReadableStreamDefaultController<Uint8Array> | undefined;
    const nextAttemptResponse = new Response(
      new ReadableStream<Uint8Array>({
        start(controller) {
          nextAttempt = controller;
        },
      }),
      { status: 200 },
    );
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockResolvedValueOnce(
        ndjsonResponse(
          [{ type: "line", text: "first attempt", line_type: "text" }],
          "queued",
        ),
      )
      .mockResolvedValueOnce(nextAttemptResponse)
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            lines: [
              { text: "first attempt", line_type: "text" },
              { text: "second attempt", line_type: "text" },
            ],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      );
    const store = makeLogStore({ baseUrl: "http://roborev.test" });

    store.startStreaming(82);
    await vi.advanceTimersByTimeAsync(600);
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(store.getLines().map((line) => line.text)).toEqual([
      "first attempt",
    ]);

    nextAttempt?.enqueue(
      encoder.encode(
        `${JSON.stringify({ type: "line", text: "second attempt", line_type: "text" })}\n`,
      ),
    );
    nextAttempt?.enqueue(
      encoder.encode(
        `${JSON.stringify({ type: "complete", status: "done" })}\n`,
      ),
    );
    nextAttempt?.close();
    await vi.advanceTimersByTimeAsync(100);

    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(store.getLines().map((line) => line.text)).toEqual([
      "first attempt",
      "second attempt",
    ]);
  });

  it("reconciles partial output before reconnecting without duplicates", async () => {
    vi.useFakeTimers();
    const bothLines = [
      { text: "first", line_type: "text" },
      { text: "second", line_type: "text" },
    ];
    let online = false;
    let streamRequests = 0;
    let reopened: ReadableStreamDefaultController<Uint8Array> | undefined;
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockImplementation(async (input) => {
        const streamed = new URL(requestURL(input)).searchParams.has("stream");
        if (streamed) streamRequests += 1;
        if (streamed && streamRequests === 1) {
          // The live stream emits output, then drops before completing.
          return new Response(
            '{"type":"line","text":"first","line_type":"text"}\n',
            { status: 200 },
          );
        }
        if (!online) return new Response(null, { status: 503 });
        if (streamed) {
          // The reopened stream replays every line and stays open, so the
          // check below sees its lines before any final snapshot.
          return new Response(
            new ReadableStream<Uint8Array>({
              start(controller) {
                reopened = controller;
                for (const line of bothLines) {
                  controller.enqueue(
                    encoder.encode(
                      `${JSON.stringify({ type: "line", ...line })}\n`,
                    ),
                  );
                }
              },
            }),
            { status: 200 },
          );
        }
        return new Response(JSON.stringify({ lines: bothLines }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      });
    const onError = vi.fn();
    const store = makeLogStore({ baseUrl: "http://roborev.test", onError });

    store.startStreaming(80);
    // Long enough to exhaust several rounds of reconciliation snapshot retries.
    await vi.advanceTimersByTimeAsync(10_000);

    const snapshotRequests = fetchMock.mock.calls.filter(
      ([input]) => !new URL(requestURL(input)).searchParams.has("stream"),
    ).length;
    expect(snapshotRequests).toBeGreaterThan(3);
    expect(streamRequests).toBeGreaterThan(1);
    expect(store.isStreaming()).toBe(true);
    expect(onError).not.toHaveBeenCalled();
    expect(store.getLines().map((line) => line.text)).toEqual(["first"]);

    online = true;
    await vi.advanceTimersByTimeAsync(60_000);

    expect(reopened).toBeDefined();
    expect(store.isStreaming()).toBe(true);
    expect(store.getLines().map((line) => line.text)).toEqual([
      "first",
      "second",
    ]);

    reopened?.enqueue(
      encoder.encode(
        `${JSON.stringify({ type: "complete", status: "done" })}\n`,
      ),
    );
    reopened?.close();
    await vi.advanceTimersByTimeAsync(60_000);

    expect(onError).not.toHaveBeenCalled();
    expect(store.getLines().map((line) => line.text)).toEqual([
      "first",
      "second",
    ]);
  });

  it("skips malformed log records without failing later valid output", async () => {
    vi.spyOn(globalThis, "fetch")
      .mockResolvedValueOnce(
        new Response(
          new ReadableStream<Uint8Array>({
            start(controller) {
              controller.enqueue(encoder.encode("not-json\n"));
              controller.enqueue(
                encoder.encode(
                  `${JSON.stringify({ type: "line", ts: "2026-04-11T11:00:02Z", text: "valid output", line_type: "text" })}\n`,
                ),
              );
              controller.enqueue(
                encoder.encode(
                  `${JSON.stringify({ type: "complete", status: "done" })}\n`,
                ),
              );
              controller.close();
            },
          }),
          { status: 200 },
        ),
      )
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            lines: [
              {
                ts: "2026-04-11T11:00:02Z",
                text: "valid output",
                line_type: "text",
              },
            ],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      );
    const store = makeLogStore({ baseUrl: "http://roborev.test" });

    store.startStreaming(78);

    await vi.waitFor(() => expect(store.isStreaming()).toBe(false));
    expect(store.getLines().map((line) => line.text)).toEqual(["valid output"]);
  });

  it("aborts a stale output snapshot when another job becomes authoritative", async () => {
    let staleSignal: AbortSignal | undefined;
    let calls = 0;
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockImplementation((_input, init) => {
        calls += 1;
        if (calls === 1) {
          staleSignal = requestSignal(_input, init);
          return new Promise<Response>((_resolve, reject) => {
            staleSignal?.addEventListener(
              "abort",
              () => reject(new DOMException("request aborted", "AbortError")),
              { once: true },
            );
          });
        }
        return Promise.resolve(
          new Response(JSON.stringify({ lines: [] }), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          }),
        );
      });
    const store = makeLogStore({ baseUrl: "http://roborev.test" });

    store.loadSnapshot(41);
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    store.loadSnapshot(42);
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));

    expect(staleSignal).toBeDefined();
    expect(staleSignal?.aborted).toBe(true);
  });

  it("does not let stale log teardown stop a successor lease", async () => {
    const signals: AbortSignal[] = [];
    vi.spyOn(globalThis, "fetch").mockImplementation((input, init) => {
      const signal = requestSignal(input, init);
      if (signal !== undefined) signals.push(signal);
      return new Promise<Response>((_resolve, reject) => {
        signal?.addEventListener(
          "abort",
          () => reject(new DOMException("request aborted", "AbortError")),
          { once: true },
        );
      });
    });
    const store = makeLogStore({ baseUrl: "http://roborev.test" });

    const firstLease = store.startStreaming(41);
    await vi.waitFor(() => expect(signals).toHaveLength(1));
    const secondLease = store.startStreaming(42);
    await vi.waitFor(() => expect(signals).toHaveLength(2));
    store.stopStreaming(firstLease);

    expect(signals[0]?.aborted).toBe(true);
    expect(signals[1]?.aborted).toBe(false);
    expect(store.getConnectedJobId()).toBe(42);
    expect(store.isStreaming()).toBe(true);
    store.stopStreaming(secondLease);
    expect(signals[1]?.aborted).toBe(true);
  });

  it("claims the newest public log lease immediately on rapid switches", () => {
    vi.spyOn(globalThis, "fetch").mockImplementation(
      () => new Promise(() => {}),
    );
    const store = makeLogStore({ baseUrl: "http://roborev.test" });

    store.startStreaming(41);
    store.startStreaming(42);

    expect(store.getConnectedJobId()).toBe(42);
    expect(store.isStreaming()).toBe(true);
  });
});
