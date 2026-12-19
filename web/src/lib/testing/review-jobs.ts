import type { ListJobsParams, ReviewJob } from "../api/generated/models";

export function makeJob(
  id: number,
  startedAt?: string,
  finishedAt?: string,
): ReviewJob {
  return {
    id,
    agent: "codex",
    agentic: false,
    enqueued_at: "2026-04-11T11:00:00Z",
    git_ref: `deadbeef${id}`,
    job_type: "review",
    prompt_prebuilt: false,
    repo_id: 1,
    retry_count: 0,
    status: "done",
    ...(startedAt ? { started_at: startedAt } : {}),
    ...(finishedAt ? { finished_at: finishedAt } : {}),
  };
}

// Page an already filtered, sorted listing. Retained rows do not advance the cursor.
export function jobsPage(
  rows: ReviewJob[],
  { cursor, limit = 50, retain_id = [] }: ListJobsParams,
) {
  const start = Number(cursor ?? 0);
  const end = start + limit;
  return {
    jobs: rows.slice(start, end),
    retained_jobs: retain_id.length
      ? rows.slice(end).filter((job) => retain_id.includes(job.id))
      : [],
    has_more: end < rows.length,
    next_cursor: end < rows.length ? String(end) : undefined,
  };
}

export function makePanelParent(id: number): ReviewJob {
  return {
    ...makeJob(id),
    job_type: "synthesis",
    panel_role: "synthesis",
    panel_run_uuid: `run-${id}`,
    panel_summary: {
      panel_run_uuid: `run-${id}`,
      members_total: 2,
      members_terminal: 2,
      members_succeeded: 2,
      members_failed: 0,
      members_canceled: 0,
      members_skipped: 0,
    },
  };
}

export function makeMember(
  id: number,
  runUuid: string,
  index: number,
): ReviewJob {
  return {
    ...makeJob(id),
    panel_role: "member",
    panel_run_uuid: runUuid,
    panel_member_index: index,
    panel_member_name: index === 0 ? "default" : "security",
  };
}
