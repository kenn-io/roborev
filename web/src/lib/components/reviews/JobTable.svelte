<script lang="ts">
  import {
    Button,
    EmptyState,
    LoadError,
    Spinner,
    TableHeaderCell,
    overlayScrollbars,
  } from "@kenn-io/kit-ui";
  import { getReviewStores } from "../../stores/context";
  import type { SortColumn } from "../../stores/roborev/jobs.svelte";
  import { isPanelParent } from "../../utils/roborev-panel";
  import { withPath } from "../../utils/with-path";
  import JobGrid from "./JobGrid.svelte";
  import JobRow from "./JobRow.svelte";
  import FirstReview from "./FirstReview.svelte";

  const stores = getReviewStores();
  const jobsStore = stores.roborevJobs;

  let { onGridOpen }: { onGridOpen?: (id: number) => void } = $props();

  interface ColumnDef {
    key: SortColumn;
    label: string;
    numeric?: boolean;
  }

  const columns: ColumnDef[] = [
    { key: "id", label: "ID", numeric: true },
    { key: "repo", label: "Commit" },
    { key: "agent", label: "Agent" },
    { key: "review_type", label: "Type" },
    { key: "status", label: "Status" },
    { key: "verdict", label: "Verdict" },
    { key: "findings", label: "Findings", numeric: true },
    { key: "closed", label: "Closed" },
    { key: "elapsed", label: "Elapsed", numeric: true },
    { key: "cost", label: "Cost", numeric: true },
    { key: "enqueued_at", label: "Queued", numeric: true },
  ];

  let frame = $state<HTMLDivElement>();
  let scroller = $state<HTMLDivElement>();
  let tableHead = $state<HTMLTableSectionElement>();
  let sentinel = $state<HTMLDivElement>();
  let manualPage = $state(false);
  let grid = $state<ReturnType<typeof JobGrid>>();
  const held = $derived(grid?.isHeld());

  const failure = $derived(jobsStore?.getError());
  const canLoadMore = $derived(
    jobsStore !== undefined &&
      jobsStore.getHasMore() &&
      jobsStore.getJobs().length > 0 &&
      !jobsStore.isLoading() &&
      failure === null &&
      jobsStore.getSortError() === null &&
      jobsStore.getLoadMoreError() === null,
  );

  const hitJobLimit = $derived(
    jobsStore !== undefined &&
      !jobsStore.getHasMore() &&
      !jobsStore.areAllJobsLoaded(),
  );

  // The filters Clear filters resets. Hide closed is a saved preference, so it
  // stays as the user set it.
  const filtered = $derived(
    jobsStore !== undefined &&
      Boolean(
        jobsStore.getFilterRepo() ||
        jobsStore.getFilterBranch() ||
        jobsStore.getFilterStatus() ||
        jobsStore.getFilterSearch() ||
        jobsStore.getFilterJobType(),
      ),
  );

  // A list emptied by a filter keeps the filter message; only a scope with no
  // reviews at all offers the first one. Once shown, keep it mounted across background job
  // reloads so a stream reconnect does not wipe a typed repository path.
  const eligibleForFirstReview = $derived(
    jobsStore?.isFirstReviewEligible() ?? false,
  );
  let wasShowingFirstReview = false;
  const showFirstReview = $derived.by(() => {
    const next =
      eligibleForFirstReview &&
      (!jobsStore!.isLoading() || wasShowingFirstReview);
    wasShowingFirstReview = next;
    return next;
  });

  // A new observer reports the sentinel's position once on observe(). The
  // effect builds one each time a load finishes, so a page that leaves the
  // sentinel in view loads the next page until the table fills the scroll
  // container or the daemon has no more jobs. Disconnecting before
  // loadMore() keeps a second intersection from replacing the in-flight
  // request.
  $effect(() => {
    if (!canLoadMore || !scroller || !sentinel) return;
    // Held rows can leave the sentinel in view even at scroll top.
    let waitForExit = held || (!!onGridOpen && scroller.scrollTop > 0);
    const observer = new IntersectionObserver(
      (entries) => {
        if (!entries.some((entry) => entry.isIntersecting)) {
          waitForExit = false;
          manualPage = false;
          return;
        }
        if (waitForExit) {
          manualPage = true;
          return;
        }
        observer.disconnect();
        jobsStore.loadMore();
      },
      { root: scroller, rootMargin: "0px 0px 200px 0px" },
    );
    observer.observe(sentinel);
    return () => {
      observer.disconnect();
      manualPage = false;
    };
  });

  // A sort replaces the rows with the first page of the new order. Without
  // the reset, a view scrolled past that page clamps to its end, hiding the
  // top of the new order and pulling in further pages at once.
  function sortBy(col: SortColumn) {
    if (scroller) scroller.scrollTop = 0;
    jobsStore?.setSortColumn(col);
  }

  // With no rows, a failed load fills the space under the headings.
  const failedEmpty = $derived(
    failure != null && jobsStore.getJobs().length === 0,
  );
  const staleGrid = $derived(onGridOpen && failure && !failedEmpty);

  function retryJobs() {
    if (staleGrid) {
      // Try again took focus from the tile used for refresh retention.
      const id = jobsStore.getHighlightedJobId();
      scroller
        ?.querySelector<HTMLElement>(`[data-job-id="${id}"]`)
        ?.focus({ preventScroll: true });
    }
    jobsStore.loadJobs();
  }

  function panelState(run: string) {
    if (jobsStore.isLoadingMembers(run))
      return jobsStore.getPanelMembers(run) ? "Refreshing" : "Loading";
    return jobsStore.getPanelMemberError(run) ? "error" : undefined;
  }

  function sortDirection(col: ColumnDef) {
    return jobsStore?.getSortColumn() === col.key
      ? jobsStore.getSortDirection()
      : null;
  }
</script>

{#snippet panelFeedback(run: string, label = "", state = panelState(run))}
  {#if state && state !== "error"}
    <span role="status" class:grid-feedback={!!label}
      >{label}{state} reviewers…</span
    >
  {:else if state}
    <span role="alert" class="members-error" class:grid-feedback={!!label}>
      {label}Could not refresh reviewers.
      <button
        type="button"
        class="members-retry"
        onclick={() => jobsStore.refreshPanelMembers(run)}>Retry</button
      >
    </span>
  {/if}
{/snippet}

{#snippet sortError()}
  <div class="sort-error" role="alert">
    Could not sort jobs.
    <button
      type="button"
      class="sort-retry"
      onclick={() => jobsStore.retrySort()}
    >
      Retry
    </button>
  </div>
{/snippet}

{#snippet loadError()}
  {#if failure}
    <LoadError
      align={failedEmpty ? "center" : "top"}
      title={staleGrid
        ? "Last known status — could not refresh reviews"
        : "Can't load reviews"}
      code={failure.code}
      unreachable={failure.unreachable}
      message={failure.message}
      onretry={retryJobs}
    />
  {/if}
{/snippet}

<div class="table-frame" bind:this={frame}>
  <!-- Scrollable regions need keyboard access. -->
  <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
  <div
    class="table-wrapper"
    class:table-wrapper--failed={failedEmpty}
    role="region"
    aria-label="Review jobs"
    tabindex="0"
    bind:this={scroller}
    {@attach overlayScrollbars({
      axis: "both",
      host: frame,
      insetTop: () => tableHead ?? null,
    })}
  >
    {#if !showFirstReview}
      {#each jobsStore?.repositoryReviewFailures ?? [] as [rootPath, failure] (rootPath)}
        <div class="error-bar" role="alert">
          {withPath(rootPath, failure.message)}
          <span class="list-actions">
            {#if failure.retry}
              <button type="button" class="list-retry" onclick={failure.retry}>
                Retry
              </button>
            {/if}
            <button
              type="button"
              class="list-retry"
              onclick={() =>
                jobsStore?.repositoryReviewFailures.delete(rootPath)}
            >
              Dismiss
            </button>
          </span>
        </div>
      {/each}
    {/if}
    {#if !showFirstReview && onGridOpen}
      {#if jobsStore.getSortError() !== null}
        {@render sortError()}
      {/if}
      <JobGrid
        bind:this={grid}
        {scroller}
        stale={!!staleGrid}
        onopen={onGridOpen}
        {panelFeedback}
      />
    {:else if !showFirstReview}
      <table
        class="job-table"
        class:sorting={jobsStore?.isSortPending()}
        aria-busy={jobsStore?.isSortPending() ?? false}
      >
        <thead bind:this={tableHead}>
          <tr>
            {#each columns as col (col.key)}
              <TableHeaderCell
                label={col.label}
                numeric={col.numeric ?? false}
                sortable
                sortDirection={sortDirection(col)}
                onsort={() => sortBy(col.key)}
                class={`th-${col.key}`}
              />
            {/each}
          </tr>
          {#if jobsStore && jobsStore.getSortError() !== null}
            <tr class="sort-error-row">
              <td colspan={columns.length}>
                {@render sortError()}
              </td>
            </tr>
          {/if}
        </thead>
        <tbody>
          {#if jobsStore}
            {#each jobsStore.getJobs() as job (job.id)}
              {@const runUuid = job.panel_run_uuid ?? undefined}
              {@const expandable = isPanelParent(job) && runUuid !== undefined}
              {@const expanded =
                expandable &&
                runUuid !== undefined &&
                jobsStore.isPanelExpanded(runUuid)}
              {@const members =
                runUuid !== undefined
                  ? jobsStore.getPanelMembers(runUuid)
                  : undefined}
              <JobRow
                {job}
                {members}
                {expandable}
                {expanded}
                selected={jobsStore.getSelectedJobId() === job.id}
                highlighted={jobsStore.getHighlightedJobId() === job.id}
                onfocus={() => jobsStore.highlightJob(job.id)}
                onclick={() => jobsStore.selectJob(job.id)}
                ontoggle={() => jobsStore.togglePanel(job)}
              />
              {#if expanded && runUuid !== undefined}
                {#each members ?? [] as panelMember (panelMember.id)}
                  <JobRow
                    job={panelMember}
                    member
                    selected={jobsStore.getSelectedJobId() === panelMember.id}
                    highlighted={jobsStore.getHighlightedJobId() ===
                      panelMember.id}
                    onfocus={() => jobsStore.highlightJob(panelMember.id)}
                    onclick={() => jobsStore.selectJob(panelMember.id)}
                  />
                {/each}
                {@const state = panelState(runUuid)}
                {#if state}
                  <tr class="members-status-row">
                    <td colspan={columns.length}
                      >{@render panelFeedback(runUuid, "", state)}</td
                    >
                  </tr>
                {/if}
              {/if}
            {/each}
          {/if}
        </tbody>
      </table>
    {/if}

    {#if jobsStore?.getHasMore()}
      <div
        class="scroll-sentinel"
        aria-hidden="true"
        bind:this={sentinel}
      ></div>
      {#if onGridOpen && manualPage && canLoadMore}
        <div class="loading-bar">
          <Button label="Load more jobs" onclick={() => jobsStore.loadMore()} />
        </div>
      {/if}
    {/if}

    <!-- Over an empty table the spinner sits in its middle; while more rows
       load it follows them, clear of the rows already shown. -->
    {#if jobsStore?.isLoading() && !showFirstReview}
      <div
        class="loading-spinner"
        class:loading-spinner--empty={jobsStore.getJobs().length === 0}
      >
        <Spinner label="Loading reviews" />
      </div>
    {/if}

    {#if !staleGrid}
      {@render loadError()}
    {/if}

    {#if showFirstReview}
      <FirstReview />
    {:else if jobsStore && !jobsStore.isLoading() && failure === null && jobsStore.getJobs().length === 0}
      {#if filtered}
        <EmptyState
          align="top"
          role="status"
          title="No reviews match"
          description="Adjust the search or clear filters."
        >
          <Button
            label="Clear filters"
            onclick={() => jobsStore.clearFilters()}
          />
        </EmptyState>
      {:else}
        <EmptyState align="top" role="status" title="No jobs found" />
      {/if}
    {/if}

    {#if jobsStore && jobsStore.getLoadMoreError() !== null}
      <div class="error-bar" role="alert">
        Could not load more jobs.
        <button
          type="button"
          class="load-more-retry"
          onclick={() => jobsStore.loadMore()}
        >
          Retry
        </button>
      </div>
    {/if}

    {#if hitJobLimit && jobsStore}
      <div class="loading-bar">
        Showing the first {jobsStore.getJobs().length.toLocaleString()} jobs in this
        order, the most the list loads.
        {#if onGridOpen}The grid can also keep up to three jobs in place during
          refresh.{/if}
        Filter the list to reach the rest.
      </div>
    {/if}
  </div>
  {#if staleGrid}
    <div class="grid-warning">
      {@render loadError()}
    </div>
  {/if}
</div>

<style>
  /* A preview can stay open when the warning shrinks the scroll region. */
  .grid-warning {
    z-index: var(--z-tooltip);
    background: var(--bg-surface);
  }

  .grid-warning :global(.kit-empty-state) {
    padding: 8px 14px;
    flex-direction: row;
    justify-content: center;
    flex-wrap: wrap;
  }

  .grid-warning :global(.kit-empty-state__icon),
  .grid-warning :global(.kit-empty-state__actions) {
    margin: 0;
  }

  .table-frame {
    position: relative;
    display: flex;
    flex-direction: column;
    flex: 1;
    min-width: 0;
    min-height: 0;
    overflow: clip;
    background: var(--bg-surface);
  }

  .table-wrapper {
    flex: 1;
    min-width: 0;
    min-height: 0;
    overflow: auto;
  }

  .table-wrapper--failed {
    display: flex;
    flex-direction: column;
  }

  .job-table {
    width: 100%;
    border-collapse: collapse;
    table-layout: auto;
  }

  thead {
    position: sticky;
    top: 0;
    z-index: 1;
  }

  .job-table :global(.kit-th) {
    padding: 6px 10px;
    background: var(--bg-surface);
    color: var(--text-muted);
    font-weight: 500;
    box-shadow: inset 0 -1px 0 var(--border-default);
    border-bottom: 0;
    vertical-align: middle;
  }

  .job-table :global(.kit-th.th-id) {
    padding-left: 14px;
  }

  /* The delay keeps a fast reload from flashing the rows. */
  .job-table tbody {
    transition: opacity 0.15s ease-out;
  }

  .job-table.sorting tbody {
    opacity: 0.45;
    transition-delay: 0.1s;
  }

  .sort-error-row td {
    padding: 0;
    background: var(--bg-inset);
    box-shadow: inset 0 -1px 0 var(--border-default);
  }

  /* Sticky so the message stays in view while a wide table is scrolled
     right. */
  .sort-error {
    position: sticky;
    left: 0;
    display: inline-block;
    padding: 6px 14px;
    font-size: var(--font-size-sm);
    color: var(--accent-red);
  }

  .loading-bar {
    padding: 12px;
    text-align: center;
    font-size: var(--font-size-sm);
    color: var(--text-muted);
  }

  .loading-spinner {
    display: flex;
    justify-content: center;
    padding: 12px;
  }

  .loading-spinner--empty {
    position: absolute;
    inset: 0;
    align-items: center;
    pointer-events: none;
  }

  .error-bar {
    padding: 12px;
    text-align: center;
    font-size: var(--font-size-sm);
    color: var(--accent-red);
  }

  .members-status-row td {
    padding: 6px 10px 6px 34px;
    font-size: var(--font-size-xs);
    color: var(--text-muted);
    background: var(--bg-inset);
  }

  .members-error {
    color: var(--accent-red);
  }

  .grid-feedback {
    display: block;
    padding: 6px 14px;
    font-size: var(--font-size-sm);
  }

  /* Sticky so the sentinel stays inside the observed area when a wide table
     is scrolled right by more than the wrapper's width. */
  .scroll-sentinel {
    position: sticky;
    left: 0;
    height: 1px;
  }

  .list-actions {
    white-space: nowrap;
  }

  .members-retry,
  .list-retry,
  .load-more-retry,
  .sort-retry {
    margin-left: 8px;
    border: 0;
    padding: 0;
    background: transparent;
    color: var(--text-primary);
    font: inherit;
    text-decoration: underline;
    cursor: pointer;
  }
</style>
