<script lang="ts">
  import { Tooltip, formatRelativeTime } from "@kenn-io/kit-ui";
  import ChevronRightIcon from "@lucide/svelte/icons/chevron-right";
  import type { Snippet } from "svelte";
  import { SvelteMap } from "svelte/reactivity";
  import {
    duplicateRepoNames,
    repoDisplayName,
  } from "../../utils/repo-display";
  import { getReviewStores } from "../../stores/context";
  import { isPanelParent, panelStatusLabel } from "../../utils/roborev-panel";
  import StatusBadge from "./StatusBadge.svelte";
  import VerdictBadge from "./VerdictBadge.svelte";

  let {
    scroller,
    stale,
    panelFeedback,
    onopen,
  }: {
    scroller: HTMLDivElement | undefined;
    stale: boolean;
    panelFeedback: Snippet<[string]>;
    onopen: (id: number) => void;
  } = $props();

  const jobs = getReviewStores().roborevJobs;
  let hover = $state.raw<{
    repo: number;
    first: number;
    id: number;
    scope: string | undefined;
  }>();

  // Defer only prepends in the hovered row. Use fresh job records so
  // status changes and removals still take effect immediately.
  const groups = $derived.by(() => {
    const latest = jobs.getGridGroups();
    if (!hover || hover.scope !== jobs.getPageScope()) return latest;
    const { repo, first, id } = hover;
    const row = latest.get(repo);
    if (!row || row[0].id === first) return latest;
    const start = row.findIndex((job) => job.id === first);
    if (start <= 0 || !row.some((job) => job.id === id)) return latest;
    return new SvelteMap(latest).set(repo, row.slice(start));
  });

  // A keyed trigger can move without resizing or scrolling. Notify Kit's
  // scroll listener after the new positions have been laid out.
  $effect(() => {
    void groups;
    if (scroller?.querySelector(".job-preview"))
      scroller.dispatchEvent(new Event("scroll"));
  });
  const names = $derived(
    duplicateRepoNames(Array.from(groups.values(), ([job]) => job.repo_name)),
  );

  function openTile(id: number) {
    hover = undefined;
    onopen(id);
  }

  function gridPosition(warning = false) {
    if (!scroller) return {};
    const focused =
      document.activeElement?.closest<HTMLElement>("[data-grid-id]");
    const focus = focused && scroller.contains(focused) ? focused : undefined;
    const { top, bottom } = scroller.getBoundingClientRect();
    function visible(job: HTMLElement) {
      const rect = job.getBoundingClientRect();
      return rect.bottom > top && rect.top < bottom;
    }
    let anchor = focus && visible(focus) ? focus : undefined;
    if (!anchor && warning) {
      const opener = jobs.getGridOpener();
      const tile =
        opener &&
        scroller.querySelector<HTMLElement>(`[data-grid-id="${opener.id}"]`);
      if (tile && visible(tile)) anchor = tile;
    }
    const keepVisible = warning && !!anchor;
    if (!anchor) {
      const hovered = scroller.querySelector<HTMLElement>(
        "[data-grid-id]:hover",
      );
      if (hovered && visible(hovered)) anchor = hovered;
    }
    if (!anchor && scroller.scrollTop) {
      for (const job of scroller.querySelectorAll<HTMLElement>(
        "[data-grid-id]",
      )) {
        if (visible(job)) {
          anchor = job;
          break;
        }
      }
    }
    return {
      focus: focus && Number(focus.dataset.gridId),
      toggle: document.activeElement?.matches(".toggle"),
      anchor: anchor && Number(anchor.dataset.gridId),
      keepVisible,
      offset: anchor && anchor.getBoundingClientRect().top - top,
    };
  }

  $effect(() =>
    jobs.trackGridAnchor(() => {
      const { focus, anchor } = gridPosition();
      const opener = jobs.getGridOpener();
      return [focus, opener?.parent ?? opener?.id, anchor];
    }),
  );

  // Focus may be off screen, or in the drawer while the user is scrolling.
  // Restore the control independently of the visible row's residual drift.
  let scope: string | undefined;
  let position: ReturnType<typeof gridPosition> | undefined;
  let clampedOffset: number | undefined;
  $effect.pre(() => {
    void groups;
    const warning = stale || clampedOffset !== undefined;
    const next = jobs.getPageScope();
    const current = scope === next ? gridPosition(warning) : undefined;
    // Undo only our own adjustment when the warning clears. A different
    // control or a manual scroll establishes a new position.
    if (
      current &&
      position &&
      clampedOffset !== undefined &&
      current.anchor === position.anchor &&
      current.offset === clampedOffset
    )
      current.offset = position.offset;
    position = current;
    clampedOffset = undefined;
    scope = next;
  });
  $effect(() => {
    void groups;
    const warning = stale;
    if (!position || !scroller) return;
    const { focus, toggle, anchor, offset } = position;
    if (focus !== undefined) {
      const target = scroller.querySelector<HTMLElement>(
        `[data-grid-id="${focus}"] ${toggle ? ".toggle" : ".tile"}`,
      );
      (target ?? scroller).focus({ preventScroll: true });
    }
    if (offset === undefined) return;
    const tile = scroller.querySelector<HTMLElement>(
      `[data-grid-id="${anchor}"]`,
    );
    if (!tile) return;
    const rect = tile.getBoundingClientRect();
    const viewport = scroller.getBoundingClientRect();
    // The warning takes space from the bottom of the scroll region.
    const target =
      warning && position.keepVisible
        ? Math.max(
            0,
            Math.min(offset, Math.floor(viewport.height - rect.height)),
          )
        : offset;
    scroller.scrollTop += rect.top - viewport.top - target;
    if (target !== offset)
      clampedOffset = tile.getBoundingClientRect().top - viewport.top;
  });
</script>

<div class="job-grid" aria-busy={jobs.isSortPending()}>
  {#each groups as [repoId, row] (repoId)}
    {@const { repo_name: name, repo_path: path } = row[0]}
    {@const label = repoDisplayName(name, path || `Repo ${repoId}`, names)}
    <section aria-label={label}>
      <h3>{label}</h3>
      <div class="tiles">
        {#each row as job (job.id)}
          {@const run = isPanelParent(job) && job.panel_run_uuid}
          {@const expanded = !!run && jobs.isPanelExpanded(run)}
          <div
            class="job"
            data-grid-id={job.id}
            class:member={job.panel_role === "member"}
          >
            {#if run}
              <button
                type="button"
                class="toggle"
                aria-expanded={expanded}
                aria-label={expanded ? "Collapse panel" : "Expand panel"}
                onfocus={() => jobs.highlightJob(job.id)}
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
                onpointerenter={(event) => {
                  if (event.pointerType === "mouse")
                    hover = {
                      repo: repoId,
                      first: row[0].id,
                      id: job.id,
                      scope: jobs.getPageScope(),
                    };
                }}
                onpointerleave={() => (hover = undefined)}
                onclick={() => openTile(job.id)}
              >
                <span>{job.id}</span>
                <StatusBadge status={job.status} />
              </button>
              {#snippet content()}
                {@const panelStatus = panelStatusLabel(job)}
                <div class="preview">
                  {#if job.panel_member_name}<strong
                      >{job.panel_member_name}{job.non_voting
                        ? " (non-voting)"
                        : ""}</strong
                    >{/if}
                  {#if job.commit_subject}<strong>{job.commit_subject}</strong
                    >{/if}
                  <code>{job.git_ref}</code>
                  {#if panelStatus}<div>{panelStatus}</div>{/if}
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
            {@render panelFeedback(run)}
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
  .tile :global(.kit-chip--tone-muted),
  .tile :global(.kit-chip--tone-canceled) {
    color: var(--text-secondary);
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
