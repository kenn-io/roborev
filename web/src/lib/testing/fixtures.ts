import { vi } from "vitest";
import type {
  JobStats,
  PanelSummary,
  ReviewJob,
  WebRepository,
  WebSettings,
} from "../api/generated/models";

export function makeJob(id = 1, overrides: Partial<ReviewJob> = {}): ReviewJob {
  return {
    id,
    agent: "codex",
    agentic: false,
    enqueued_at: "2026-08-04T12:00:00Z",
    git_ref: `deadbeef${id}`,
    job_type: "review",
    prompt_prebuilt: false,
    repo_id: 1,
    retry_count: 0,
    status: "done",
    ...overrides,
  };
}

export function makePanelParent(
  id: number,
  runUuid: string,
  overrides: Partial<ReviewJob> = {},
  summary: Partial<PanelSummary> = {},
): ReviewJob {
  return makeJob(id, {
    panel_role: "synthesis",
    panel_run_uuid: runUuid,
    panel_summary: {
      panel_run_uuid: runUuid,
      members_total: 2,
      members_terminal: 2,
      members_succeeded: 2,
      members_failed: 0,
      members_canceled: 0,
      members_skipped: 0,
      ...summary,
    },
    ...overrides,
  });
}

export function makePanelMember(
  id: number,
  runUuid: string,
  memberName: string,
  overrides: Partial<ReviewJob> = {},
): ReviewJob {
  return makeJob(id, {
    agent: memberName,
    panel_role: "member",
    panel_run_uuid: runUuid,
    panel_member_name: memberName,
    ...overrides,
  });
}

export function jobsPage(
  jobs: ReviewJob[],
  overrides: {
    has_more?: boolean;
    next_cursor?: string | null;
    stats?: Partial<JobStats>;
  } = {},
) {
  return {
    jobs,
    has_more: overrides.has_more ?? false,
    ...(overrides.next_cursor !== undefined && {
      next_cursor: overrides.next_cursor,
    }),
    stats: {
      done: jobs.length,
      closed: 0,
      open: jobs.length,
      ...overrides.stats,
    },
  };
}

export function makeRepo(
  overrides: Partial<WebRepository> = {},
): WebRepository {
  return {
    name: "project",
    root_path: "/project",
    paused: false,
    post_commit_hook: true,
    head_sha: "abc123456789",
    head_subject: "latest change",
    ...overrides,
  };
}

export function makeSettings(
  overrides: Partial<WebSettings> = {},
): WebSettings {
  return {
    revision: "test-revision",
    review: { agent: "codex", model: "", reasoning: "" },
    fix: { agent: "", model: "", reasoning: "" },
    analysis: { agent: "", model: "", reasoning: "" },
    backup: { agent: "", model: "" },
    review_guidelines: "Prefer small functions.",
    exclude_patterns: ["*.lock"],
    review_min_severity: "",
    auto_close_passing_reviews: false,
    overrides: [],
    max_workers: 4,
    job_timeout_minutes: 30,
    prompt_retention_days: 0,
    job_log_retention_days: 14,
    budget: {
      enabled: true,
      daily_limit_cents: 500,
      reserve_floor_cents: 100,
      agent_costs: { codex: 12, "acp.reviewer": 5 },
    },
    default_agent: "codex",
    pinned_max_workers: 0,
    agents: [
      { name: "codex", available: true },
      { name: "claude-code", available: true },
      { name: "gemini", available: false },
    ],
    ...overrides,
  };
}

export function jsonResponse(status: number, body?: unknown): Response {
  return new Response(body === undefined ? null : JSON.stringify(body), {
    status,
    headers:
      body === undefined ? undefined : { "Content-Type": "application/json" },
  });
}

export function httpFailure(status: number, detail: string): Response {
  return jsonResponse(status, { detail });
}

export function stubEventStream() {
  let controller: ReadableStreamDefaultController<Uint8Array> | undefined;
  const encoder = new TextEncoder();
  const fetchMock = vi.fn(
    async () =>
      new Response(
        new ReadableStream<Uint8Array>({
          start(next) {
            controller = next;
          },
        }),
        { status: 200 },
      ),
  );
  globalThis.fetch = fetchMock as typeof globalThis.fetch;
  return {
    fetchMock,
    emit(line: string) {
      controller?.enqueue(encoder.encode(line));
    },
    close() {
      controller?.close();
    },
  };
}
