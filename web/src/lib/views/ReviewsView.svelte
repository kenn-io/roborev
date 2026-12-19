<script lang="ts">
  import {
    EmptyState,
    IconButton,
    LoadError,
    SegmentedControl,
    StatusBar,
  } from "@kenn-io/kit-ui";
  import { tick } from "svelte";
  import KeyboardIcon from "@lucide/svelte/icons/keyboard";
  import { getStackDepth } from "../keyboard/modal-stack.svelte";
  import { getAppRuntime } from "../runtime/context";
  import { getReviewStores } from "../stores/context";
  import { getSelectedJob } from "../stores/composition.svelte";
  import FilterBar from "../components/reviews/FilterBar.svelte";
  import DaemonStatus from "../components/reviews/DaemonStatus.svelte";
  import JobTable from "../components/reviews/JobTable.svelte";
  import ReviewDrawer from "../components/reviews/ReviewDrawer.svelte";
  import ShortcutHelpModal from "../components/reviews/ShortcutHelpModal.svelte";
  import {
    canCancelJob,
    canRerunJob,
    isPanelParent,
  } from "../utils/roborev-panel";

  interface Props {
    jobId?: number;
  }
  let { jobId }: Props = $props();

  const stores = getReviewStores();
  const runtime = getAppRuntime();

  let layout = $state("table");
  const grid = $derived(layout === "grid");
  let reviews: HTMLDivElement;

  function jobControl(id: number | undefined) {
    return reviews.querySelector<HTMLElement>(`[data-job-id="${id}"]`);
  }

  // A hovered row can defer prepends until the pointer leaves.
  function gridOrder() {
    return Array.from(
      reviews.querySelectorAll<HTMLElement>(".job-grid [data-job-id]"),
      (tile) => ({ id: Number(tile.dataset.jobId) }),
    );
  }

  async function openJob(id: number) {
    stores.roborevJobs.selectJob(id);
    if (!grid) return;
    await tick();
    reviews
      .querySelector<HTMLButtonElement>(".review-drawer .tab")
      ?.focus({ preventScroll: true });
  }

  let helpOpen = $state(false);
  let activeTab = $state<"review" | "log" | "prompt">("review");

  // Sync route jobId to store without navigating.
  // Using selectJob() here would call navigate(), which
  // updates the route, which passes a new jobId prop,
  // causing an infinite effect cycle.
  $effect(() => {
    if (stores.roborevJobs) {
      stores.roborevJobs.setSelectedJobId(jobId);
    }
  });

  // Sync selected job to review store
  $effect(() => {
    const id = stores.roborevJobs?.getSelectedJobId();
    stores.roborevReview?.setSelectedJobId(id);
  });

  // Reset to review tab when drawer opens
  $effect(() => {
    const id = stores.roborevJobs?.getSelectedJobId();
    if (id !== undefined) {
      activeTab = "review";
    }
  });

  function handleKeydown(e: KeyboardEvent): void {
    if (e.defaultPrevented || !(e.target instanceof HTMLElement)) return;
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    const dismissComment =
      grid && e.key === "Escape" && e.target.matches(".comment-textarea");
    if (!dismissComment && e.target.matches("input, textarea, select")) return;

    const daemonDown = !stores.roborevDaemon?.isAvailable();

    if (helpOpen) {
      if (e.key === "Escape" || e.key === "?") {
        e.preventDefault();
        helpOpen = false;
      }
      return;
    }

    if (getStackDepth() > 0) return;

    const jobs = stores.roborevJobs;
    const selectedId = jobs?.getSelectedJobId();
    const drawerOpen = selectedId !== undefined;

    switch (e.key) {
      case "j":
      case "k": {
        e.preventDefault();
        const outsideList = drawerOpen && !e.target.closest(".reviews-table");
        if (grid && outsideList) break;
        const order = grid ? gridOrder() : undefined;
        if (e.key === "j") jobs.highlightNextJob(order);
        else jobs.highlightPrevJob(order);
        const id = jobs.getHighlightedJobId();
        if (outsideList || id === undefined) break;
        jobControl(id)?.focus();
        if (grid && drawerOpen && selectedId !== id) jobs.selectJob(id);
        break;
      }
      case "ArrowRight":
      case "ArrowLeft": {
        if (!jobs) break;
        const highlightedId = jobs.getHighlightedJobId();
        const visible = jobs.getVisibleJobs();
        const highlighted = visible.find(
          (candidate) => candidate.id === highlightedId,
        );
        const panelParent =
          highlighted && isPanelParent(highlighted)
            ? highlighted
            : visible.find(
                (candidate) =>
                  isPanelParent(candidate) &&
                  candidate.panel_run_uuid === highlighted?.panel_run_uuid,
              );
        if (panelParent && panelParent.panel_run_uuid) {
          const open = jobs.isPanelExpanded(panelParent.panel_run_uuid);
          if (
            (e.key === "ArrowRight" && !open) ||
            (e.key === "ArrowLeft" && open)
          ) {
            e.preventDefault();
            if (
              open &&
              highlighted?.panel_role === "member" &&
              e.target === jobControl(highlightedId)
            ) {
              jobControl(panelParent.id)?.focus();
            }
            jobs.togglePanel(panelParent);
          }
        }
        break;
      }
      case "Enter": {
        const id = stores.roborevJobs?.getHighlightedJobId();
        if (id !== undefined && !drawerOpen && !e.target.closest("button, a")) {
          e.preventDefault();
          void openJob(id);
        }
        break;
      }
      case "Escape":
        if (drawerOpen) {
          e.preventDefault();
          const opener = jobs.getGridOpener();
          jobs.deselectJob();
          if (grid)
            void tick().then(() => {
              const target =
                jobControl(selectedId) ??
                jobControl(opener?.parent) ??
                reviews.querySelector<HTMLElement>(".table-wrapper");
              target?.focus();
            });
        }
        break;
      case "x": {
        const jobsStore = stores.roborevJobs;
        const xId = jobsStore?.getSelectedJobId();
        const selected = getSelectedJob(stores, xId);
        if (
          jobsStore &&
          xId !== undefined &&
          selected &&
          canCancelJob(selected, stores.getCapabilities())
        ) {
          e.preventDefault();
          jobsStore.cancelJob(xId);
        }
        break;
      }
      case "r": {
        const jobsStore = stores.roborevJobs;
        const rId = jobsStore?.getSelectedJobId();
        const selected = getSelectedJob(stores, rId);
        if (
          jobsStore &&
          rId !== undefined &&
          selected &&
          stores.getCapabilities().rerunJob &&
          canRerunJob(selected) &&
          !jobsStore.isRerunning(rId)
        ) {
          e.preventDefault();
          jobsStore.rerunJob(rId);
        }
        break;
      }
      case "a":
        if (drawerOpen) {
          const aId = stores.roborevJobs?.getSelectedJobId();
          if (aId !== undefined) {
            e.preventDefault();
            stores.roborevReview?.closeReview(aId);
          }
        }
        break;
      case "c":
        if (drawerOpen) {
          e.preventDefault();
          const textarea = document.querySelector<HTMLElement>(
            ".comment-input textarea",
          );
          textarea?.focus();
        }
        break;
      case "l":
        if (drawerOpen) {
          e.preventDefault();
          activeTab = "log";
        }
        break;
      case "p":
        if (drawerOpen) {
          e.preventDefault();
          activeTab = "prompt";
        }
        break;
      case "y":
        if (drawerOpen) {
          e.preventDefault();
          stores.roborevReview?.copyOutput();
        }
        break;
      case "h":
        if (!drawerOpen && !daemonDown) {
          e.preventDefault();
          const cur = stores.roborevJobs?.getFilterHideClosed() ?? false;
          stores.roborevJobs?.setFilter("hideClosed", !cur);
        }
        break;
      case "/":
        if (e.shiftKey) {
          e.preventDefault();
          helpOpen = !helpOpen;
          break;
        }
        if (!drawerOpen && !daemonDown) {
          e.preventDefault();
          const searchInput = document.querySelector<HTMLElement>(
            ".filter-bar .kit-search-input input",
          );
          searchInput?.focus();
        }
        break;
      case "?":
        e.preventDefault();
        helpOpen = !helpOpen;
        break;
    }
  }

  $effect(() => {
    window.addEventListener("keydown", handleKeydown);
    return () => window.removeEventListener("keydown", handleKeydown);
  });

  $effect(() => {
    const jobs = stores.roborevJobs;
    if (!jobs || !stores.roborevDaemon?.isAvailable()) return;
    const execution = runtime.runCommand(jobs.loadJobsEffect(), {
      operation: "hydrate mounted Roborev jobs",
      safeContext: {},
      onFailure: () => {},
    });
    return execution.interrupt;
  });

  $effect(() => {
    const review = stores.roborevReview;
    const jobs = stores.roborevJobs;
    const selectedId = jobs?.getSelectedJobId();
    const revision = jobs?.getSelectedReviewRevision();
    if (
      !review ||
      selectedId === undefined ||
      !stores.roborevDaemon?.isAvailable()
    )
      return;
    void revision;
    runtime.runCommand(review.loadReviewEffect(selectedId), {
      operation: "hydrate mounted Roborev review",
      safeContext: { jobId: selectedId },
      onFailure: () => {},
    });
  });

  $effect(() => {
    const review = stores.roborevReview;
    return () => review?.setSelectedJobId(undefined);
  });

  $effect(() => {
    const jobsStore = stores.roborevJobs;
    if (!jobsStore || !stores.roborevDaemon?.isAvailable()) {
      return;
    }
    const eventOwner = jobsStore.connectEventStream("/");

    return () => {
      jobsStore.disconnectEventStream(eventOwner);
    };
  });
</script>

<div class="reviews-view" bind:this={reviews}>
  {#if !stores.roborevDaemon}
    <EmptyState title="Roborev integration is not configured." />
  {:else if !stores.roborevDaemon.isAvailable() && !stores.roborevDaemon.getWasEverAvailable()}
    {@const failure = stores.roborevDaemon.getLoadFailure()}
    <LoadError
      title="Can't reach Roborev"
      code={failure?.code}
      unreachable={failure?.unreachable ?? false}
      message={failure?.message}
      onretry={() => stores.roborevDaemon?.checkHealth()}
    />
  {:else}
    <div class="reviews-header">
      <FilterBar disabled={!stores.roborevDaemon.isAvailable()} />
      <SegmentedControl
        ariaLabel="Reviews layout"
        options={[
          { label: "Table", value: "table" },
          { label: "Grid", value: "grid" },
        ]}
        value={layout}
        onchange={(value) => (layout = value)}
      />
      <IconButton
        class="shortcuts-button"
        ariaLabel="Keyboard shortcuts"
        title="Keyboard shortcuts (?)"
        onclick={() => (helpOpen = true)}
      >
        <KeyboardIcon size="16" strokeWidth="2" aria-hidden="true" />
      </IconButton>
    </div>
    <div class="reviews-body">
      <div class="reviews-table">
        <JobTable onGridOpen={grid ? openJob : undefined} />
      </div>
      <ReviewDrawer bind:activeTab />
    </div>
    <StatusBar overflow="visible">
      {#snippet left()}<DaemonStatus />{/snippet}
    </StatusBar>
  {/if}
</div>

<ShortcutHelpModal open={helpOpen} onclose={() => (helpOpen = false)} />

<style>
  .reviews-view {
    flex: 1;
    display: flex;
    flex-direction: column;
    min-width: 0;
    overflow: hidden;
  }

  .reviews-header {
    display: flex;
    align-items: center;
    gap: var(--space-4) var(--space-7);
    padding: 8px 14px;
    border-bottom: 1px solid var(--border-default);
    background: var(--bg-surface);
    flex-shrink: 0;
    flex-wrap: wrap;
  }

  .reviews-header > :global(.shortcuts-button) {
    margin-left: auto;
  }

  @media (max-width: 640px) {
    .reviews-header {
      align-items: flex-start;
    }

    .reviews-header > :global(.filter-bar) {
      flex: 1 0 100%;
      min-width: 0;
    }
  }

  /* The bar grows when the daemon status wraps on a narrow screen. */
  .reviews-view > :global(.kit-status-bar) {
    height: auto;
    min-height: var(--status-bar-height, 24px);
    padding-block: var(--space-2);
  }

  .reviews-view :global(.kit-status-bar__section--left) {
    flex: 1 1 auto;
  }

  .reviews-body {
    flex: 1;
    display: flex;
    flex-direction: column;
    min-width: 0;
    overflow: hidden;
  }

  .reviews-table {
    flex: 1;
    min-height: 0;
    min-width: 0;
    display: flex;
    flex-direction: column;
  }
</style>
