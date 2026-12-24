import { NetworkRequestError, resolveBaseUrl } from "./generated-fetch";
import { authenticatedFetch, type Fetch } from "./session";

export { NetworkRequestError };

export interface RoborevEvent {
  readonly type: string;
  readonly ts: string;
  readonly job_id: number;
  readonly repo: string;
  readonly repo_name: string;
  readonly sha: string;
  readonly job_uuid?: string;
  readonly branch?: string;
  readonly agent?: string;
  readonly verdict?: string;
  readonly findings?: string;
  readonly error?: string;
  readonly worktree_path?: string;
}

export interface RoborevLogLinePayload {
  readonly ts?: string;
  readonly text?: string;
  readonly line_type?: string;
}

export type RoborevJobOutputRecord =
  | ({ readonly type: "line" } & RoborevLogLinePayload)
  | { readonly type: "complete"; readonly status: string };

export interface RoborevJobOutputSnapshot {
  readonly lines?: ReadonlyArray<RoborevLogLinePayload> | null;
}

export class RoborevHTTPError extends Error {
  readonly operation: string;
  readonly status: number;
  readonly detail: string | undefined;

  constructor(
    operation: string,
    status: number,
    detail: string | undefined,
    cause: unknown,
  ) {
    super(detail ?? `${operation} failed (${status})`, { cause });
    this.name = "RoborevHTTPError";
    this.operation = operation;
    this.status = status;
    this.detail = detail;
  }
}

export class RoborevStreamError extends Error {
  readonly operation: string;
  readonly retryable: boolean;
  readonly status: string | undefined;
  readonly httpStatus: number | undefined;

  constructor(
    operation: string,
    options: {
      readonly retryable: boolean;
      readonly status?: string;
      readonly httpStatus?: number;
      readonly cause?: unknown;
    },
  ) {
    const message =
      options.cause instanceof Error
        ? options.cause.message
        : `${operation} failed`;
    super(message, { cause: options.cause });
    this.name = "RoborevStreamError";
    this.operation = operation;
    this.retryable = options.retryable;
    this.status = options.status;
    this.httpStatus = options.httpStatus;
  }
}

export function isAbortError(cause: unknown): boolean {
  return (
    (cause instanceof DOMException || cause instanceof Error) &&
    cause.name === "AbortError"
  );
}

export function abortError(): DOMException {
  return new DOMException("The operation was aborted.", "AbortError");
}

export function reconnectDelayMs(attempt: number): number {
  return Math.min(500 * 2 ** attempt, 30_000);
}

export function sleepAbortable(
  ms: number,
  signal?: AbortSignal,
): Promise<void> {
  if (signal?.aborted) return Promise.reject(abortError());
  return new Promise((resolve, reject) => {
    const onAbort = () => {
      clearTimeout(timer);
      reject(abortError());
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

async function responseDetail(
  response: globalThis.Response,
): Promise<string | undefined> {
  let body: unknown;
  try {
    body = await response.clone().json();
  } catch {
    return undefined;
  }
  if (
    typeof body === "object" &&
    body !== null &&
    "detail" in body &&
    typeof body.detail === "string"
  ) {
    return body.detail;
  }
  return undefined;
}

export async function normalizeRoborevHTTPError(
  operation: string,
  cause: unknown,
): Promise<never> {
  if (!(cause instanceof globalThis.Response)) throw cause;
  const detail = await responseDetail(cause);
  throw new RoborevHTTPError(operation, cause.status, detail, cause);
}

function raceWithSignal<A>(
  promise: Promise<A>,
  signal?: AbortSignal,
): Promise<A> {
  if (!signal) return promise;
  if (signal.aborted) {
    promise.catch(() => {});
    return Promise.reject(abortError());
  }
  return new Promise<A>((resolve, reject) => {
    const onAbort = () => {
      promise.catch(() => {});
      reject(abortError());
    };
    signal.addEventListener("abort", onAbort, { once: true });
    promise.then(
      (value) => {
        signal.removeEventListener("abort", onAbort);
        resolve(value);
      },
      (cause) => {
        signal.removeEventListener("abort", onAbort);
        reject(cause);
      },
    );
  });
}

export async function executeRoborevRequest<A>(
  operation: string,
  request: (signal: AbortSignal) => Promise<A>,
  signal?: AbortSignal,
): Promise<A> {
  const effectiveSignal = signal ?? new AbortController().signal;
  if (effectiveSignal.aborted) throw abortError();
  try {
    return await raceWithSignal(request(effectiveSignal), signal);
  } catch (cause) {
    return await normalizeRoborevHTTPError(operation, cause);
  }
}

export async function retryIdempotentRead<A>(
  request: (signal: AbortSignal) => Promise<A>,
  signal?: AbortSignal,
  isRetryable: (cause: unknown) => boolean = (cause) =>
    cause instanceof NetworkRequestError,
  maxRetries = 2,
): Promise<A> {
  const effectiveSignal = signal ?? new AbortController().signal;
  for (let attempt = 0; ; attempt += 1) {
    if (effectiveSignal.aborted) throw abortError();
    try {
      return await request(effectiveSignal);
    } catch (cause) {
      if (
        attempt >= maxRetries ||
        effectiveSignal.aborted ||
        !isRetryable(cause)
      ) {
        throw cause;
      }
      const jitter = 0.8 + Math.random() * 0.4;
      await sleepAbortable(
        Math.round(500 * 2 ** attempt * jitter),
        effectiveSignal,
      );
    }
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null;
}

function optionalString(
  record: Record<string, unknown>,
  key: string,
): { ok: true; value: string | undefined } | { ok: false } {
  if (!(key in record) || record[key] === undefined) {
    return { ok: true, value: undefined };
  }
  return typeof record[key] === "string"
    ? { ok: true, value: record[key] }
    : { ok: false };
}

export function parseRoborevEvent(input: unknown): RoborevEvent | undefined {
  if (!isRecord(input)) return undefined;
  if (
    typeof input.type !== "string" ||
    typeof input.ts !== "string" ||
    typeof input.job_id !== "number" ||
    typeof input.repo !== "string" ||
    typeof input.repo_name !== "string" ||
    typeof input.sha !== "string"
  ) {
    return undefined;
  }
  const optionalKeys = [
    "job_uuid",
    "branch",
    "agent",
    "verdict",
    "findings",
    "error",
    "worktree_path",
  ] as const;
  for (const key of optionalKeys) {
    if (!optionalString(input, key).ok) return undefined;
  }
  return input as unknown as RoborevEvent;
}

export function parseLogLinePayload(
  input: unknown,
): RoborevLogLinePayload | undefined {
  if (!isRecord(input)) return undefined;
  const ts = optionalString(input, "ts");
  const text = optionalString(input, "text");
  const lineType = optionalString(input, "line_type");
  if (!ts.ok || !text.ok || !lineType.ok) return undefined;
  return {
    ...(ts.value !== undefined && { ts: ts.value }),
    ...(text.value !== undefined && { text: text.value }),
    ...(lineType.value !== undefined && { line_type: lineType.value }),
  };
}

function parseJobOutputRecord(
  input: unknown,
): RoborevJobOutputRecord | undefined {
  if (!isRecord(input)) return undefined;
  if (input.type === "complete" && typeof input.status === "string") {
    return { type: "complete", status: input.status };
  }
  if (input.type === "line") {
    const line = parseLogLinePayload(input);
    if (line !== undefined) return { type: "line", ...line };
  }
  return undefined;
}

function parseJobOutputSnapshot(
  input: unknown,
): RoborevJobOutputSnapshot | undefined {
  if (!isRecord(input)) return undefined;
  if (
    !("lines" in input) ||
    input.lines === undefined ||
    input.lines === null
  ) {
    return { lines: input.lines as null | undefined };
  }
  if (!Array.isArray(input.lines)) return undefined;
  const lines: RoborevLogLinePayload[] = [];
  for (const item of input.lines) {
    const parsed = parseLogLinePayload(item);
    if (parsed === undefined) return undefined;
    lines.push(parsed);
  }
  return { lines };
}

// A 401 clears once the session is renewed.
const isRetryableHttpStatus = (status: number) =>
  [401, 408, 429].includes(status) || status >= 500;

function apiURL(baseUrl: string, path: string): string {
  const resolvedBaseUrl = resolveBaseUrl(baseUrl);
  return new URL(
    `${resolvedBaseUrl.replace(/\/$/, "")}${path}`,
    globalThis.location.origin,
  ).toString();
}

function jobOutputUrl(
  baseUrl: string,
  jobID: number,
  streaming: boolean,
): string {
  const url = new URL(apiURL(baseUrl, "/api/job/output"));
  url.searchParams.set("job_id", String(jobID));
  if (streaming) url.searchParams.set("stream", "1");
  return url.toString();
}

function streamingFetch(fetchImpl?: Fetch): Fetch {
  const send = authenticatedFetch(fetchImpl);
  return (input, init) => send(new Request(input, init));
}

export function linkAbortController(signal?: AbortSignal): {
  controller: AbortController;
  unlink: () => void;
} {
  const controller = new AbortController();
  if (!signal) return { controller, unlink: () => {} };
  if (signal.aborted) {
    controller.abort(signal.reason);
    return { controller, unlink: () => {} };
  }
  const onAbort = () => controller.abort(signal.reason);
  signal.addEventListener("abort", onAbort, { once: true });
  return {
    controller,
    unlink: () => signal.removeEventListener("abort", onAbort),
  };
}

export async function* decodeRoborevNdjson<T>(
  response: Response,
  parse: (input: unknown) => T | undefined,
  operation: string,
  invalidRecordPolicy: "fail" | "skip",
  signal?: AbortSignal,
): AsyncGenerator<T> {
  if (response.body === null) {
    throw new RoborevStreamError(operation, {
      retryable: false,
      cause: new Error("response body is not readable"),
    });
  }
  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  const onAbort = () => {
    void reader.cancel().catch(() => {});
  };
  if (signal?.aborted) {
    onAbort();
    reader.releaseLock();
    throw abortError();
  }
  signal?.addEventListener("abort", onAbort, { once: true });

  const decodeLine = (line: string): T | undefined => {
    let input: unknown;
    try {
      input = JSON.parse(line);
    } catch (cause) {
      if (invalidRecordPolicy === "skip") return undefined;
      throw new RoborevStreamError(operation, { retryable: true, cause });
    }
    const parsed = parse(input);
    if (parsed !== undefined) return parsed;
    if (invalidRecordPolicy === "skip") return undefined;
    throw new RoborevStreamError(operation, {
      retryable: true,
      cause: new Error("Roborev NDJSON stream returned an invalid record"),
    });
  };

  try {
    for (;;) {
      let readResult: ReadableStreamReadResult<Uint8Array>;
      try {
        readResult = await reader.read();
      } catch (cause) {
        if (signal?.aborted) throw abortError();
        throw new RoborevStreamError(operation, { retryable: true, cause });
      }
      if (signal?.aborted) throw abortError();
      if (readResult.done) break;
      buffer += decoder.decode(readResult.value, { stream: true });
      for (;;) {
        const newline = buffer.indexOf("\n");
        if (newline === -1) break;
        const line = buffer.slice(0, newline).trim();
        buffer = buffer.slice(newline + 1);
        if (line === "") continue;
        const decoded = decodeLine(line);
        if (decoded !== undefined) yield decoded;
      }
    }
    buffer += decoder.decode();
    const trailing = buffer.trim();
    if (trailing !== "") {
      const decoded = decodeLine(trailing);
      if (decoded !== undefined) yield decoded;
    }
  } finally {
    signal?.removeEventListener("abort", onAbort);
    await reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

export type RoborevEventStreamItem =
  | { readonly kind: "opened" }
  | { readonly kind: "event"; readonly event: RoborevEvent };

export async function* roborevEventStream(
  baseUrl: string,
  options?: { readonly signal?: AbortSignal; readonly fetch?: Fetch },
): AsyncGenerator<RoborevEventStreamItem> {
  const url = apiURL(baseUrl, "/api/stream/events");
  const { controller, unlink } = linkAbortController(options?.signal);
  let response: Response | undefined;
  let bodyClaimed = false;
  try {
    try {
      response = await streamingFetch(options?.fetch)(url, {
        headers: { Accept: "application/x-ndjson" },
        signal: controller.signal,
      });
    } catch (cause) {
      if (controller.signal.aborted) throw abortError();
      throw new RoborevStreamError("open Roborev event stream", {
        retryable: true,
        cause,
      });
    }
    if (!response.ok) {
      throw new RoborevStreamError("open Roborev event stream", {
        retryable: isRetryableHttpStatus(response.status),
        httpStatus: response.status,
        cause: new Error(`Roborev event stream returned ${response.status}`),
      });
    }
    if (response.body === null) {
      throw new RoborevStreamError("open Roborev event stream", {
        retryable: false,
        cause: new Error("Roborev event stream returned no response body"),
      });
    }
    yield { kind: "opened" };
    bodyClaimed = true;
    for await (const event of decodeRoborevNdjson(
      response,
      parseRoborevEvent,
      "read Roborev event stream",
      "fail",
      controller.signal,
    )) {
      yield { kind: "event", event };
    }
    throw new RoborevStreamError("read Roborev event stream", {
      retryable: true,
      cause: new Error("Roborev event stream disconnected"),
    });
  } finally {
    if (!bodyClaimed && response?.body) {
      await response.body.cancel().catch(() => {});
    }
    controller.abort();
    unlink();
  }
}

export async function loadRoborevJobOutput(
  baseUrl: string,
  jobID: number,
  options?: { readonly signal?: AbortSignal; readonly fetch?: Fetch },
): Promise<RoborevJobOutputSnapshot> {
  const { controller, unlink } = linkAbortController(options?.signal);
  let response: Response | undefined;
  let bodyRead = false;
  try {
    try {
      response = await streamingFetch(options?.fetch)(
        jobOutputUrl(baseUrl, jobID, false),
        { signal: controller.signal },
      );
    } catch (cause) {
      if (controller.signal.aborted) throw abortError();
      throw new RoborevStreamError("load Roborev job output", {
        retryable: true,
        cause,
      });
    }
    if (!response.ok) {
      throw new RoborevStreamError("load Roborev job output", {
        retryable: isRetryableHttpStatus(response.status),
        httpStatus: response.status,
        cause: new Error(`Roborev job output returned ${response.status}`),
      });
    }
    let input: unknown;
    try {
      bodyRead = true;
      input = await response.json();
    } catch (cause) {
      if (controller.signal.aborted) throw abortError();
      throw new RoborevStreamError("decode Roborev job output", {
        retryable: false,
        cause,
      });
    }
    const snapshot = parseJobOutputSnapshot(input);
    if (snapshot === undefined) {
      throw new RoborevStreamError("decode Roborev job output", {
        retryable: false,
        cause: new Error("Invalid Roborev job output snapshot"),
      });
    }
    return snapshot;
  } finally {
    if (!bodyRead && response?.body) {
      await response.body.cancel().catch(() => {});
    }
    controller.abort();
    unlink();
  }
}

export async function* roborevJobOutputStream(
  baseUrl: string,
  jobID: number,
  options?: { readonly signal?: AbortSignal; readonly fetch?: Fetch },
): AsyncGenerator<RoborevLogLinePayload> {
  const { controller, unlink } = linkAbortController(options?.signal);
  let response: Response | undefined;
  let bodyClaimed = false;
  try {
    try {
      response = await streamingFetch(options?.fetch)(
        jobOutputUrl(baseUrl, jobID, true),
        { signal: controller.signal },
      );
    } catch (cause) {
      if (controller.signal.aborted) throw abortError();
      throw new RoborevStreamError("stream Roborev job output", {
        retryable: true,
        cause,
      });
    }
    if (!response.ok || response.body === null) {
      throw new RoborevStreamError("stream Roborev job output", {
        retryable: isRetryableHttpStatus(response.status),
        httpStatus: response.status,
        cause: new Error(
          response.body === null
            ? "Roborev job output returned no response body"
            : `Roborev job output returned ${response.status}`,
        ),
      });
    }
    bodyClaimed = true;
    let completed = false;
    for await (const record of decodeRoborevNdjson(
      response,
      parseJobOutputRecord,
      "read Roborev job output",
      "skip",
      controller.signal,
    )) {
      if (record.type === "complete") {
        if (record.status === "queued") {
          throw new RoborevStreamError("stream Roborev job output", {
            retryable: true,
            status: record.status,
            cause: new Error("Roborev job was requeued"),
          });
        }
        completed = true;
        continue;
      }
      yield {
        ...(record.ts !== undefined && { ts: record.ts }),
        ...(record.text !== undefined && { text: record.text }),
        ...(record.line_type !== undefined && { line_type: record.line_type }),
      };
    }
    if (!completed) {
      throw new RoborevStreamError("read Roborev job output", {
        retryable: true,
        cause: new Error("Roborev job output disconnected before completion"),
      });
    }
  } finally {
    if (!bodyClaimed && response?.body) {
      await response.body.cancel().catch(() => {});
    }
    controller.abort();
    unlink();
  }
}
