<script lang="ts">
  import ChevronRightIcon from "@lucide/svelte/icons/chevron-right";
  import type { ReviewJob } from "../../api/generated/models";
  import {
    panelCostPartial,
    panelCostUsd,
    panelElapsedStart,
    panelStatusLabel,
    shortRef,
  } from "../../utils/roborev-panel";
  import {
    displayedJobType,
    reviewTypeColumnLabel,
    reviewTypeLabel,
  } from "../../utils/roborev-review-type";
  import { formatApproxCost } from "../../utils/roborev-usage";
  import { formatRelativeTime } from "@kenn-io/kit-ui";
  import StatusBadge from "@kenn-io/roborev-ui/status-badge";
  import VerdictBadge from "@kenn-io/roborev-ui/verdict-badge";

  interface Props {
    job: ReviewJob;
    selected: boolean;
    highlighted: boolean;
    onclick: () => void;
    onfocus?: (() => void) | undefined;
    members?: ReviewJob[] | undefined;
    member?: boolean;
    expandable?: boolean;
    expanded?: boolean;
    ontoggle?: (() => void) | undefined;
  }
  let {
    job,
    selected,
    highlighted,
    onclick,
    onfocus,
    members,
    member = false,
    expandable = false,
    expanded = false,
    ontoggle,
  }: Props = $props();

  const panelStatus = $derived(panelStatusLabel(job));
  const reviewType = $derived(reviewTypeLabel(job.review_type, job.panel_role));
  const jobType = $derived(displayedJobType(job.job_type));
  const typeLabel = $derived(reviewTypeColumnLabel(job));

  const startedAt = $derived(panelElapsedStart(job, members));
  let now = $state(Date.now());

  $effect(() => {
    if (!startedAt || job.finished_at) return;
    now = Date.now();
    const timer = setInterval(() => (now = Date.now()), 1000);
    return () => clearInterval(timer);
  });

  function formatElapsed(): string {
    if (!startedAt) return "--";
    const start = new Date(startedAt).getTime();
    const end = job.finished_at ? new Date(job.finished_at).getTime() : now;
    const secs = Math.floor((end - start) / 1000);
    if (secs < 60) return `${secs}s`;
    const mins = Math.floor(secs / 60);
    const remSecs = secs % 60;
    if (mins < 60) return `${mins}m ${remSecs}s`;
    const hrs = Math.floor(mins / 60);
    const remMins = mins % 60;
    return `${hrs}h ${remMins}m`;
  }

  function formatCost(j: ReviewJob): string {
    const cost = panelCostUsd(j, members);
    if (cost === null) return "--";
    return formatApproxCost(cost, panelCostPartial(j, members));
  }

  // Grouped like the TUI's findings column: critical and high together,
  // then medium, then low.
  const findings = $derived.by(() => {
    const counts = job.finding_counts;
    if (!counts) return undefined;
    return {
      high: counts.critical + counts.high,
      medium: counts.medium,
      low: counts.low,
    };
  });

  function closedLabel(j: ReviewJob): string {
    if (member || j.panel_role === "member" || j.closed === undefined) {
      return "--";
    }
    return j.closed ? "yes" : "no";
  }
</script>

<tr
  class="job-row"
  class:selected
  class:highlighted
  class:member
  aria-expanded={expandable ? expanded : undefined}
  role="button"
  tabindex="0"
  {onclick}
  {onfocus}
  onkeydown={(e) => {
    // Keys on the expand arrow are the arrow's own.
    if (e.target !== e.currentTarget) return;
    if (e.key === "Enter" || e.key === " ") onclick();
  }}
>
  <td class="col-id">
    <span class="job-id">{job.id}</span>
  </td>
  <td class="col-ref" class:tree-cell={expandable || member}>
    <span
      class="ref-line"
      class:ref-line--member={member}
      class:ref-line--range={job.git_ref.includes("..")}
    >
      {#if expandable}
        <button
          class="chevron"
          class:open={expanded}
          type="button"
          tabindex="-1"
          aria-label={expanded ? "Collapse panel" : "Expand panel"}
          onclick={(e) => {
            e.stopPropagation();
            ontoggle?.();
          }}
        >
          <ChevronRightIcon size={12} strokeWidth={2} aria-hidden="true" />
        </button>
      {:else if member}
        <span class="tree-spacer" aria-hidden="true"></span>
      {/if}
      {#if member && job.panel_member_name}
        <span class="member-name"
          >{job.panel_member_name}{job.non_voting ? " (non-voting)" : ""}</span
        >
      {/if}
      {#if job.repo_name}
        <span class="repo-name">{job.repo_name}</span>
      {/if}
      {#if job.branch}
        <span class="branch-name" title={job.branch}>{job.branch}</span>
      {/if}
      <span class="git-ref" title={job.git_ref}>{shortRef(job.git_ref)}</span>
      {#if job.commit_subject}
        <span class="commit-subject" title={job.commit_subject}>
          {job.commit_subject}
        </span>
      {/if}
      {#if panelStatus}
        <span class="panel-status">{panelStatus}</span>
      {/if}
    </span>
  </td>
  <td
    class="col-agent"
    title={job.model ? `${job.agent} · ${job.model}` : job.agent}
  >
    {job.agent}{#if job.model}<span class="model">{job.model}</span>{/if}
  </td>
  <td class="col-review-type" title={typeLabel}>
    {#if jobType}<span class="job-type">{jobType}</span>{/if}{reviewType}
  </td>
  <td class="col-status">
    <StatusBadge status={job.status} />
  </td>
  <td class="col-verdict">
    <VerdictBadge verdict={job.verdict} />
  </td>
  <td
    class="col-findings"
    title={findings
      ? `${findings.high} critical or high, ${findings.medium} medium, ${findings.low} low`
      : undefined}
  >
    {#if findings}
      <span class="finding-count" class:sev-high={findings.high > 0}
        >{findings.high}</span
      ><span class="finding-sep">/</span><span
        class="finding-count"
        class:sev-medium={findings.medium > 0}>{findings.medium}</span
      ><span class="finding-sep">/</span><span
        class="finding-count"
        class:sev-low={findings.low > 0}>{findings.low}</span
      >
    {:else}
      --
    {/if}
  </td>
  <td class="col-closed">{closedLabel(job)}</td>
  <td class="col-elapsed">
    {formatElapsed()}
  </td>
  <td class="col-cost">
    {formatCost(job)}
  </td>
  <td class="col-queued" title={job.enqueued_at}>
    {formatRelativeTime(job.enqueued_at)}
  </td>
</tr>

<style>
  .job-row {
    cursor: pointer;
    transition: background var(--transition-fast);
  }

  .job-row:hover {
    background: var(--bg-surface-hover);
  }

  .job-row:focus-visible {
    outline: var(--focus-ring);
    outline-offset: -2px;
  }

  /* Square the leading edge so the selection stripe stays a straight bar. */
  .job-row.highlighted,
  .job-row.selected {
    border-start-start-radius: 0;
    border-end-start-radius: 0;
  }

  .job-row.highlighted {
    background: color-mix(in srgb, var(--accent-blue) 5%, var(--bg-surface));
    box-shadow: inset 2px 0 0
      color-mix(in srgb, var(--accent-blue) 55%, transparent);
  }

  .job-row.selected {
    background: color-mix(in srgb, var(--accent-blue) 10%, var(--bg-surface));
    box-shadow: inset 2px 0 0 var(--accent-blue);
  }

  .job-row.member:not(.selected, .highlighted, :hover) {
    background: var(--bg-inset);
  }

  .job-row td {
    padding: 5px 10px;
    border-bottom: 1px solid var(--border-muted);
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    font-variant-numeric: tabular-nums;
    line-height: 1.4;
    vertical-align: middle;
    white-space: nowrap;
  }

  .job-row td.col-id {
    width: 1%;
    padding-left: 14px;
    color: var(--text-muted);
    text-align: right;
  }

  /* The commit cell takes the width the fixed-content columns leave, and
     its subject truncates instead of widening the table. */
  .job-row td.col-ref {
    width: 100%;
    min-width: 280px;
    max-width: 0;
  }

  .ref-line {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    min-width: 0;
    overflow: hidden;
  }

  .tree-cell .ref-line--member {
    padding-left: 20px;
  }

  .chevron {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    flex-shrink: 0;
    width: 16px;
    height: 16px;
    padding: 0;
    border: 0;
    border-radius: var(--radius-sm);
    background: transparent;
    color: var(--text-muted);
    cursor: pointer;
    transition:
      transform var(--transition-fast),
      background var(--transition-fast),
      color var(--transition-fast);
  }

  .chevron:hover {
    background: var(--bg-inset);
    color: var(--text-primary);
  }

  .chevron.open {
    transform: rotate(90deg);
    color: var(--text-primary);
  }

  .tree-spacer {
    flex: 0 0 16px;
    width: 16px;
    height: 16px;
  }

  .repo-name,
  .member-name {
    flex-shrink: 0;
    font-weight: 500;
  }

  .branch-name {
    overflow: hidden;
    min-width: 0;
    max-width: 16rem;
    flex-shrink: 1;
    color: var(--text-secondary);
    text-overflow: ellipsis;
  }

  .branch-name::before {
    margin-right: var(--space-3);
    color: var(--text-muted);
    content: "/";
  }

  .git-ref {
    flex-shrink: 0;
    color: var(--text-muted);
    font-family: var(--font-mono);
    font-size: var(--font-size-xs);
  }

  /* The subject gives up width before the branch does. */
  .commit-subject {
    overflow: hidden;
    min-width: 4rem;
    flex: 1 6 auto;
    color: var(--text-secondary);
    text-overflow: ellipsis;
  }

  /* A range is wide, so its subject takes only what the branch leaves,
     rather than the column growing past the others. */
  .ref-line--range .commit-subject {
    min-width: 0;
    flex-basis: 0;
  }

  /* It also runs into the cell's right padding, which keeps a short
     branch whole on a phone without widening the column. */
  .ref-line--range {
    margin-right: calc(-1 * var(--space-4));
  }

  .panel-status {
    flex-shrink: 0;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }

  .model,
  .job-type {
    color: var(--text-muted);
  }

  .model::before {
    margin: 0 var(--space-2);
    content: "·";
  }

  .job-type::after {
    margin: 0 var(--space-2);
    content: "·";
  }

  .col-verdict :global(.verdict) {
    vertical-align: middle;
  }

  .col-review-type,
  .col-closed {
    color: var(--text-secondary);
  }

  .col-findings {
    color: var(--text-muted);
    text-align: right;
  }

  .finding-sep {
    margin: 0 1px;
  }

  .finding-count.sev-high {
    color: var(--accent-red);
    font-weight: 600;
  }

  .finding-count.sev-medium {
    color: var(--accent-amber);
  }

  .finding-count.sev-low {
    color: var(--text-secondary);
  }

  .col-elapsed,
  .col-cost {
    color: var(--text-secondary);
    text-align: right;
  }

  .col-queued {
    color: var(--text-muted);
    text-align: right;
  }
</style>
