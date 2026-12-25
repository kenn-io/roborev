import type { ReviewJob } from "../api/generated/models";
import type { SessionCapabilities } from "../api/session";
import { parseCostUsd, parseTokenUsage } from "./roborev-usage";

const TERMINAL_STATUSES = new Set([
  "done",
  "applied",
  "rebased",
  "failed",
  "canceled",
  "skipped",
]);

const RERUNNABLE_STATUSES = new Set(["done", "failed", "canceled", "skipped"]);

export function shortRef(ref: string): string {
  return ref
    .split("..")
    .map((part) => (part.length > 10 ? part.slice(0, 8) : part))
    .join("..");
}

export function isTerminalStatus(status: string): boolean {
  return TERMINAL_STATUSES.has(status);
}

export function canRerunJob(job: ReviewJob): boolean {
  return (
    job.panel_role !== "member" &&
    !(job.status === "skipped" && job.source === "auto_design") &&
    RERUNNABLE_STATUSES.has(job.status)
  );
}

export function canCancelJob(
  job: ReviewJob,
  capabilities: SessionCapabilities,
): boolean {
  if (job.status !== "queued" && job.status !== "running") return false;
  if (capabilities.cancelAnyJob) return true;
  if (!capabilities.cancelReviewJob) return false;
  return isRemoteCancelableReview(job);
}

function isRemoteCancelableReview(job: ReviewJob): boolean {
  return (
    (job.job_type === "review" ||
      job.job_type === "range" ||
      job.job_type === "dirty") &&
    job.source !== "ci" &&
    !job.panel_role &&
    !job.panel_run_uuid &&
    !job.agentic &&
    !job.prompt_prebuilt
  );
}

export function isPanelParent(job: ReviewJob): boolean {
  return (
    job.panel_role === "synthesis" &&
    (job.panel_summary?.members_total ?? 0) > 0
  );
}

export function panelStatusLabel(job: ReviewJob): string | null {
  const summary = job.panel_summary;
  if (!isPanelParent(job) || !summary) return null;

  if (!isTerminalStatus(job.status)) {
    return `synthesizing… ${summary.members_terminal}/${summary.members_total} reviewers done`;
  }

  const parts: string[] = [];
  if (summary.members_succeeded > 0)
    parts.push(`${summary.members_succeeded} ok`);
  if (summary.members_failed > 0)
    parts.push(`${summary.members_failed} failed`);
  if (summary.members_canceled > 0)
    parts.push(`${summary.members_canceled} canceled`);
  if (summary.members_skipped > 0)
    parts.push(`${summary.members_skipped} skipped`);
  if (parts.length === 0)
    return `${summary.members_terminal}/${summary.members_total} done`;
  return parts.join(" · ");
}

export function panelCostUsd(
  job: ReviewJob,
  members: ReviewJob[] | undefined,
): number | null {
  const ownCost = parseCostUsd(job.token_usage);
  if (!isPanelParent(job)) return ownCost;

  let total = ownCost ?? 0;
  let hasAnyCost = ownCost !== null;

  const summary = job.panel_summary;
  if (summary?.members_cost_known) {
    return total + (summary.members_cost_usd ?? 0);
  }
  for (const member of members ?? []) {
    const memberCost = parseCostUsd(member.token_usage);
    if (memberCost !== null) {
      total += memberCost;
      hasAnyCost = true;
    }
  }
  return hasAnyCost ? total : null;
}

// A finished combining step that recorded no usage and invoked no agent spent
// nothing.
function spentNothing(job: ReviewJob): boolean {
  const finished = isPanelParent(job) && isTerminalStatus(job.status);
  return (
    finished && !job.agent_invoked && parseTokenUsage(job.token_usage) === null
  );
}

// Whether panelCostUsd leaves out work whose cost is unknown.
export function panelCostPartial(
  job: ReviewJob,
  members: ReviewJob[] | undefined,
): boolean {
  const unpriced = (usage: string | undefined): boolean => {
    const parsed = parseTokenUsage(usage);
    return parsed?.costUsd == null || parsed.costPartial === true;
  };
  if (!spentNothing(job) && unpriced(job.token_usage)) return true;
  if (!isPanelParent(job)) return false;

  const summary = job.panel_summary;
  if (summary?.members_cost_complete) return false;
  if (summary?.members_cost_known || !members?.length) return true;
  return members.some((member) => unpriced(member.token_usage));
}

export function panelElapsedStart(
  job: ReviewJob,
  members: ReviewJob[] | undefined,
): string | undefined {
  let earliest = job.started_at;

  function consider(candidate: string | undefined): void {
    if (!candidate) return;
    if (
      !earliest ||
      new Date(candidate).getTime() < new Date(earliest).getTime()
    ) {
      earliest = candidate;
    }
  }

  if (isPanelParent(job)) {
    consider(job.panel_summary?.first_started_at);
    for (const member of members ?? []) consider(member.started_at);
  }

  return earliest;
}

export function panelReviewHeader(
  job: ReviewJob,
  members: ReviewJob[] | undefined,
): string | null {
  const summary = job.panel_summary;
  if (!isPanelParent(job) || !summary) return null;

  if (members !== undefined && members.length > 0) {
    const parts = members.map((member) => {
      const name = member.panel_member_name || member.agent;
      const label = member.non_voting ? `${name} (non-voting)` : name;
      return `${label} ${member.verdict ?? "·"}`;
    });
    return `${members.length} reviewers: ${parts.join(", ")}`;
  }

  const split = panelStatusLabel(job);
  return split ? `${summary.members_total} reviewers: ${split}` : null;
}
