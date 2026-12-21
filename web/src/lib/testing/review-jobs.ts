import type { ListJobsParams, ReviewJob } from "../api/generated/models";
import {
  makeJob as makeFixtureJob,
  makePanelMember,
  makePanelParent as makeFixturePanelParent,
} from "./fixtures";

export function makeJob(
  id: number,
  startedAt?: string,
  finishedAt?: string,
): ReviewJob {
  return makeFixtureJob(id, {
    enqueued_at: "2026-04-11T11:00:00Z",
    ...(startedAt ? { started_at: startedAt } : {}),
    ...(finishedAt ? { finished_at: finishedAt } : {}),
  });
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
  return makeFixturePanelParent(id, `run-${id}`, { job_type: "synthesis" });
}

export function makeMember(
  id: number,
  runUuid: string,
  index: number,
): ReviewJob {
  return makePanelMember(id, runUuid, index === 0 ? "default" : "security", {
    agent: "codex",
    panel_member_index: index,
  });
}
