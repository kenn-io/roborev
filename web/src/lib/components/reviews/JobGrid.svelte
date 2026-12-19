<script lang="ts">
  import { Tooltip, formatRelativeTime } from "@kenn-io/kit-ui";
  import ChevronRightIcon from "@lucide/svelte/icons/chevron-right";
  import { getReviewStores } from "../../stores/context";
  import { isPanelParent } from "../../utils/roborev-panel";
  import StatusBadge from "./StatusBadge.svelte";
  import VerdictBadge from "./VerdictBadge.svelte";

  let {
    scroller,
    onopen,
  }: {
    scroller: HTMLDivElement | undefined;
    onopen: (id: number) => void;
  } = $props();

  const jobs = getReviewStores().roborevJobs;
  const groups = $derived(jobs.getGridGroups());
  const names = $derived(
    Map.groupBy(Array.from(groups.values()), ([job]) => job.repo_name),
  );

  function visibleTile() {
    if (!scroller) return;
    const { top, bottom } = scroller.getBoundingClientRect();
    function visible(tile: HTMLElement) {
      const rect = tile.getBoundingClientRect();
      return rect.bottom > top && rect.top < bottom;
    }
    const focused = scroller.querySelector<HTMLElement>("[data-job-id]:focus");
    if (focused && visible(focused)) return focused;
    if (!scroller.scrollTop) return;
    for (const tile of scroller.querySelectorAll<HTMLElement>(
      "[data-job-id]",
    )) {
      if (visible(tile)) return tile;
    }
  }

  $effect(() =>
    jobs.trackGridAnchor(() => {
      const tile = visibleTile();
      return tile && Number(tile.dataset.jobId);
    }),
  );

  // Appending an older page can wrap an earlier repository onto more lines.
  // Keep the same tile in place after native scroll anchoring has run.
  let scope: string | undefined;
  let anchor: { id: string; top: number; focused: boolean } | undefined;
  $effect.pre(() => {
    void groups;
    const next = jobs.getPageScope();
    const tile = scope === next && visibleTile();
    scope = next;
    anchor = tile
      ? {
          id: tile.dataset.jobId!,
          top: tile.getBoundingClientRect().top,
          focused: tile === document.activeElement,
        }
      : undefined;
  });
  $effect(() => {
    void groups;
    if (!anchor || !scroller) return;
    const tile = scroller.querySelector<HTMLElement>(
      `[data-job-id="${anchor.id}"]`,
    );
    if (!tile) return;
    if (anchor.focused) tile.focus({ preventScroll: true });
    scroller.scrollTop += tile.getBoundingClientRect().top - anchor.top;
  });
</script>

<div class="job-grid" aria-busy={jobs.isSortPending()}>
  {#each groups as [repoId, row] (repoId)}
    {@const { repo_name: name, repo_path: path } = row[0]}
    {@const fallback = path || `Repo ${repoId}`}
    {@const label =
      name && (names.get(name)?.length ?? 0) > 1
        ? `${name} (${fallback})`
        : name || fallback}
    <section aria-label={label}>
      <h3>{label}</h3>
      <div class="tiles">
        {#each row as job (job.id)}
          {@const run = isPanelParent(job) && job.panel_run_uuid}
          {@const expanded = !!run && jobs.isPanelExpanded(run)}
          <div class="job" class:member={job.panel_role === "member"}>
            {#if run}
              <button
                type="button"
                class="toggle"
                aria-expanded={expanded}
                aria-label={expanded ? "Collapse panel" : "Expand panel"}
                onclick={() => jobs.togglePanel(job)}
              >
                <ChevronRightIcon size={14} aria-hidden="true" />
              </button>
            {/if}
            <Tooltip class="job-preview">
              <button
                type="button"
                class="tile"
                data-job-id={job.id}
                aria-current={jobs.getSelectedJobId() === job.id
                  ? "true"
                  : undefined}
                class:highlighted={jobs.getHighlightedJobId() === job.id}
                onfocus={() => jobs.highlightJob(job.id)}
                onclick={() => onopen(job.id)}
              >
                <span>{job.id}</span>
                <StatusBadge status={job.status} />
              </button>
              {#snippet content()}
                <div class="preview">
                  {#if job.panel_member_name}<strong
                      >{job.panel_member_name}</strong
                    >{/if}
                  {#if job.commit_subject}<strong>{job.commit_subject}</strong
                    >{/if}
                  <code>{job.git_ref}</code>
                  <div>
                    {formatRelativeTime(job.enqueued_at)} · Verdict <VerdictBadge
                      verdict={job.verdict}
                    />
                  </div>
                </div>
              {/snippet}
            </Tooltip>
          </div>
          {#if run && expanded}
            {#if jobs.isLoadingMembers(run)}
              <span role="status"
                >{jobs.getPanelMembers(run) ? "Refreshing" : "Loading"} reviewers…</span
              >
            {:else if jobs.getPanelMemberError(run)}
              <span role="alert"
                >Could not refresh reviewers.
                <button
                  type="button"
                  onclick={() => jobs.refreshPanelMembers(run)}>Retry</button
                >
              </span>
            {/if}
          {/if}
        {/each}
      </div>
    </section>
  {/each}
</div>

<style>
  .job-grid[aria-busy="true"] {
    opacity: 0.45;
  }
  section {
    display: grid;
    grid-template-columns: minmax(120px, 18%) minmax(0, 1fr);
    gap: 12px;
    padding: 12px 14px;
    border-bottom: 1px solid var(--border-default);
    font-size: var(--font-size-sm);
  }
  h3 {
    margin: 0;
    font: inherit;
    font-weight: 600;
    line-height: 28px;
    overflow-wrap: anywhere;
  }
  .tiles,
  .job,
  button {
    display: flex;
    align-items: center;
  }
  .tiles {
    flex-wrap: wrap;
    gap: 6px;
  }
  button {
    background: var(--bg-surface);
    color: var(--text-primary);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    cursor: pointer;
    font: inherit;
    font-variant-numeric: tabular-nums;
    gap: 6px;
    min-height: 28px;
    padding: 2px 6px;
  }
  .toggle {
    border-inline-end: 0;
    border-radius: var(--radius-sm) 0 0 var(--radius-sm);
  }
  .toggle[aria-expanded="true"] :global(svg) {
    transform: rotate(90deg);
  }
  .job:has(.toggle) .tile {
    border-radius: 0 var(--radius-sm) var(--radius-sm) 0;
  }
  .member .tile {
    background: var(--bg-inset);
  }
  button:hover,
  .tile.highlighted {
    background: var(--bg-surface-hover);
  }
  .tile[aria-current] {
    background: color-mix(in srgb, var(--accent-blue) 10%, var(--bg-surface));
    border-color: var(--accent-blue);
  }
  button:focus-visible {
    outline: var(--focus-ring);
    outline-offset: 1px;
  }
  :global(.kit-tooltip.job-preview) {
    max-width: min(360px, calc(100vw - 32px));
  }
  .preview {
    display: grid;
    gap: 4px;
    overflow-wrap: anywhere;
  }
  .preview code {
    color: var(--text-secondary);
  }
  .preview div {
    display: flex;
    align-items: center;
    gap: 6px;
  }
  [role="alert"] {
    color: var(--accent-red);
  }
  [role="alert"] button {
    display: inline-flex;
  }
  @media (max-width: 640px) {
    section {
      grid-template-columns: minmax(0, 1fr);
      gap: 6px;
    }
    button {
      min-height: 34px;
    }
  }
</style>
