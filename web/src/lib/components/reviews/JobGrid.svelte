<script lang="ts">
  import { Tooltip, formatRelativeTime } from "@kenn-io/kit-ui";
  import ChevronRightIcon from "@lucide/svelte/icons/chevron-right";
  import { untrack, type Snippet } from "svelte";
  import { SvelteMap } from "svelte/reactivity";
  import type { ReviewJob } from "../../api/generated/models";
  import {
    duplicateRepoNames,
    repoDisplayName,
  } from "../../utils/repo-display";
  import { getReviewStores } from "../../stores/context";
  import { isPanelParent, panelStatusLabel } from "../../utils/roborev-panel";
  import StatusBadge from "@kenn-io/roborev-ui/status-badge";
  import VerdictBadge from "@kenn-io/roborev-ui/verdict-badge";

  let {
    scroller,
    stale,
    panelFeedback,
    onopen,
  }: {
    scroller: HTMLDivElement | undefined;
    stale: boolean;
    panelFeedback: Snippet<[string, string]>;
    onopen: (id: number) => void;
  } = $props();

  const jobs = getReviewStores().roborevJobs;
  const latest = $derived(jobs.getGridGroups());
  let hover: { repo: number; id: number } | undefined;
  let layout = $state.raw<ReturnType<typeof measureLayout>>();

  export function isHeld() {
    return !!layout;
  }

  const tileId = (tile: Element) => Number(tile.getAttribute("data-grid-id"));

  function measureRow(
    section: Element,
    sizes: Map<number, DOMRect>,
    target: number,
  ) {
    const ids: number[] = [];
    for (const tile of section.getElementsByClassName("job")) {
      const id = tileId(tile);
      ids.push(id);
      sizes.set(id, tile.getBoundingClientRect());
      if (id === target) break;
    }
    return {
      ids,
      height: section.getBoundingClientRect().height,
      heading: section.querySelector("h3")!.getBoundingClientRect().height,
    };
  }

  // Measure only on the first refresh under a stationary mouse. Keep the
  // slots through the pointer, never the old job data.
  function measureLayout(grid: HTMLElement, target: number) {
    const rows = new SvelteMap<number, ReturnType<typeof measureRow>>();
    const sizes = new SvelteMap<number, DOMRect>();
    const height = grid.getBoundingClientRect().height;
    for (const section of grid.children) {
      const row = measureRow(section, sizes, target);
      rows.set(Number(section.getAttribute("data-repo-id")), row);
      if (sizes.has(target)) return { rows, sizes, height, section, row };
    }
  }

  function releaseHover() {
    hover = undefined;
    layout = undefined;
  }

  $effect.pre(() => {
    const current = latest;
    if (!hover) return;
    const { repo, id } = hover;
    const row = current.get(repo);
    if (scope !== jobs.getPageScope() || !row?.some((job) => job.id === id))
      return releaseHover();
    const grid = scroller?.querySelector<HTMLElement>(".job-grid");
    if (grid) layout = untrack(() => layout) ?? measureLayout(grid, id);
  });

  const groups = $derived.by(() => {
    if (!layout || !hover) return latest;
    const result = new SvelteMap<number, (ReviewJob | { id: number })[]>();
    for (const [repo, { ids }] of layout.rows) {
      const row = latest.get(repo);
      if (!row) {
        result.set(repo, []);
        continue;
      }
      const fresh = new Map(row.map((job) => [job.id, job]));
      const slots = ids.map((id) => fresh.get(id) ?? { id });
      appendVisible(slots, row, hover.id, layout);
      result.set(repo, slots);
    }
    for (const [repo, row] of latest)
      if (!result.has(repo)) result.set(repo, row);
    return result;
  });

  // A held parent can gain reviewers while the pointer is stationary.
  // Show them after the measured slots, without admitting unrelated prepends.
  function crossings(
    prefix: ReviewJob[],
    held: NonNullable<typeof layout>,
    section?: Element,
  ) {
    const incoming = prefix.filter((job) => !held.sizes.has(job.id));
    if (!incoming.length) return [];
    const panels = new Set(
      prefix
        .filter((job) => isPanelParent(job) && held.sizes.has(job.id))
        .map((job) => job.panel_run_uuid),
    );
    // A previously visible (possibly focused) tile can sort across the pointer.
    const tiles = section?.getElementsByClassName("job") ?? [];
    const shown = new Set(Array.from(tiles, tileId));
    return incoming.filter(
      (job) =>
        shown.has(job.id) ||
        (job.panel_role === "member" && panels.has(job.panel_run_uuid)),
    );
  }

  function appendVisible(
    slots: (ReviewJob | { id: number })[],
    row: ReviewJob[],
    target: number,
    held: NonNullable<typeof layout>,
  ) {
    const end = row.findIndex((job) => job.id === target);
    const prefix = end < 0 ? row : row.slice(0, end);
    const section = end < 0 ? undefined : held.section;
    for (const job of crossings(prefix, held, section)) slots.push(job);
    if (end < 0) return;
    for (const job of row.slice(end + 1))
      if (!held.sizes.has(job.id)) slots.push(job);
  }

  // A keyed trigger can move without resizing or scrolling. Notify Kit's
  // scroll listener after the new positions have been laid out.
  $effect(() => {
    void groups;
    if (scroller?.querySelector(".job-preview"))
      scroller.dispatchEvent(new Event("scroll"));
  });
  const names = $derived(
    duplicateRepoNames(Array.from(latest.values(), ([job]) => job.repo_name)),
  );
  const expandedPanels = $derived.by(() => {
    const panels: { id: number; run: string }[] = [];
    if (!Object.values(jobs.getExpandedPanels()).some(Boolean)) return panels;
    for (const row of groups.values()) {
      for (const job of row) {
        if (!("repo_id" in job) || !isPanelParent(job)) continue;
        const run = job.panel_run_uuid;
        if (run && jobs.isPanelExpanded(run)) panels.push({ id: job.id, run });
      }
    }
    return panels;
  });

  // Reveal deferred rows on activation. A stationary mouse may still be here.
  function openTile(id: number) {
    layout = undefined;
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
    if (!anchor || (hover && !warning)) {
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
      return [focus, opener?.parent ?? opener?.id, hover?.id ?? anchor];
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

<div
  class="job-grid"
  style:min-height={layout && layout.height + "px"}
  aria-busy={jobs.isSortPending()}
>
  {#each groups as [repoId, row] (repoId)}
    {@const head = latest.get(repoId)?.[0]}
    {@const held = layout?.rows.get(repoId)}
    {@const above = held && held !== layout?.row}
    {@const label =
      head &&
      repoDisplayName(
        head.repo_name,
        head.repo_path || `Repo ${repoId}`,
        names,
      )}
    <section
      data-repo-id={repoId}
      aria-label={label}
      aria-hidden={!head}
      class:above={!!above}
      style:height={above ? held.height + "px" : undefined}
    >
      <h3
        title={label}
        style:height={held && held.heading + "px"}
        class:held={!!held}
      >
        {label}
      </h3>
      <div class="tiles">
        {#each row as job (job.id)}
          {@const size = layout?.sizes.get(job.id)}
          {#if !("repo_id" in job)}
            <span
              aria-hidden="true"
              style:width={size!.width + "px"}
              style:height={size!.height + "px"}
            ></span>
          {:else}
            {@const run = isPanelParent(job) && job.panel_run_uuid}
            {@const expanded = !!run && jobs.isPanelExpanded(run)}
            <div
              class="job"
              data-grid-id={job.id}
              style:width={size && size.width + "px"}
              class:held={!!size}
              class:member={job.panel_role === "member"}
            >
              {#if run}
                <button
                  type="button"
                  class="toggle"
                  title={expanded && jobs.getPanelMemberError(run)
                    ? "Could not refresh reviewers. Retry below the grid."
                    : undefined}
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
                      hover = { repo: repoId, id: job.id };
                  }}
                  onpointerleave={releaseHover}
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
          {/if}
        {/each}
      </div>
    </section>
  {/each}
</div>

<!-- Feedback can change while the pointer is held over any later repository. -->
{#each expandedPanels as { id, run } (id)}
  {@render panelFeedback(run, `Job ${id} · `)}
{/each}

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
  /* Wrapped reviewers must not push a later target away from the mouse. */
  section.above .tiles {
    /* Leave room for the focus ring inside the scroll area. */
    margin: -4px;
    padding: 4px;
    overflow: auto;
  }
  h3 {
    margin: 0;
    font: inherit;
    font-weight: 600;
    line-height: 28px;
    overflow-wrap: anywhere;
  }
  h3.held {
    overflow: hidden;
    white-space: nowrap;
    text-overflow: ellipsis;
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
  .toggle[title] {
    color: var(--accent-red);
    border-color: var(--accent-red);
  }
  .job:has(.toggle) .tile {
    border-radius: 0 var(--radius-sm) var(--radius-sm) 0;
  }
  /* Fill the original hit area and leave room for a longer live status. */
  .held :global(.kit-tooltip-trigger),
  .held .tile {
    flex-grow: 1;
    min-width: 0;
  }
  .held .tile {
    padding-inline: 2px;
    gap: 2px;
  }
  .held .tile :global(.kit-chip) {
    min-width: 0;
    padding-inline: 2px;
    gap: 2px;
    letter-spacing: normal;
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
