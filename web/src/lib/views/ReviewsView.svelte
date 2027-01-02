<script lang="ts">
  import { tick, untrack } from "svelte";
  import {
    EmptyState,
    IconButton,
    LoadError,
    StatusBar,
    whileVisible,
  } from "@kenn-io/kit-ui";
  import KeyboardIcon from "@lucide/svelte/icons/keyboard";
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

  // Keeps Enter on the highlighted row, not the row last clicked, and scrolls
  // it into view.
  async function focusHighlightedRow(): Promise<void> {
    await tick();
    document.querySelector<HTMLElement>(".job-row.highlighted")?.focus();
  }

  // A reload that moves the focused row, as after `r`, drops its focus, and so
  // does collapsing the panel around a focused member. Focus follows the
  // highlight only from a row that already has it, so neither takes focus. This
  // watches the rows because the daemon's event can reload them after the rerun
  // call returns.
  $effect.pre(() => {
    stores.roborevJobs?.getVisibleJobs();
    if (document.activeElement?.matches(".job-row.highlighted"))
      void focusHighlightedRow();
  });

  // Keys that move through or act on the queue. While a filter or repository
  // dropdown is open they work only on a queue row: a click in the menu can
  // leave focus anywhere else.
  const queueKeys = [
    "j",
    "k",
    "ArrowLeft",
    "ArrowRight",
    "Enter",
    "h",
    "x",
    "r",
  ];
  const openMenu = ".kit-filter-dropdown__panel, .repo-picker .dropdown";

  // The job `x` and `r` act on: the open review, else the highlighted row.
  function actionTarget() {
    const jobsStore = stores.roborevJobs;
    const id =
      jobsStore?.getSelectedJobId() ?? jobsStore?.getHighlightedJobId();
    const job = getSelectedJob(stores, id);
    return jobsStore && id !== undefined && job
      ? { jobsStore, id, job }
      : undefined;
  }

  function handleKeydown(e: KeyboardEvent): void {
    // An open menu or dialog already used this key.
    if (e.defaultPrevented) return;
    if (!(e.target instanceof HTMLElement)) return;
    const tag = e.target.tagName;
    if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return;

    if (e.metaKey || e.ctrlKey || e.altKey) return;

    const daemonDown = !stores.roborevDaemon?.isAvailable();

    if (helpOpen) {
      if (e.key === "Escape" || e.key === "?") {
        e.preventDefault();
        helpOpen = false;
      }
      return;
    }

    // Settings stays mounted under a hidden container after browser Back.
    if (document.querySelector('[aria-modal="true"]:not([hidden] *)')) return;

    if (
      queueKeys.includes(e.key) &&
      !e.target.matches(".job-row") &&
      document.querySelector(openMenu)
    )
      return;

    const drawerOpen = stores.roborevJobs?.getSelectedJobId() !== undefined;

    switch (e.key) {
      case "j":
        e.preventDefault();
        stores.roborevJobs?.highlightNextJob();
        void focusHighlightedRow();
        break;
      case "k":
        e.preventDefault();
        stores.roborevJobs?.highlightPrevJob();
        void focusHighlightedRow();
        break;
      case "ArrowRight":
      case "ArrowLeft": {
        const jobsStore = stores.roborevJobs;
        if (!jobsStore) break;
        const highlightedId = jobsStore.getHighlightedJobId();
        const highlighted = jobsStore
          .getVisibleJobs()
          .find((candidate) => candidate.id === highlightedId);
        const panelParent =
          highlighted && isPanelParent(highlighted)
            ? highlighted
            : jobsStore
                .getJobs()
                .find(
                  (candidate) =>
                    isPanelParent(candidate) &&
                    candidate.panel_run_uuid === highlighted?.panel_run_uuid,
                );
        if (panelParent && panelParent.panel_run_uuid) {
          const open = jobsStore.isPanelExpanded(panelParent.panel_run_uuid);
          if (
            (e.key === "ArrowRight" && !open) ||
            (e.key === "ArrowLeft" && open)
          ) {
            e.preventDefault();
            jobsStore.togglePanel(panelParent);
          }
        }
        break;
      }
      case "Enter": {
        const id = stores.roborevJobs?.getHighlightedJobId();
        if (id !== undefined && !drawerOpen && !e.target.closest("button, a")) {
          e.preventDefault();
          stores.roborevJobs?.selectJob(id);
        }
        break;
      }
      case "Escape":
        if (drawerOpen) {
          e.preventDefault();
          stores.roborevJobs?.deselectJob();
        }
        break;
      case "x": {
        const target = actionTarget();
        if (target && canCancelJob(target.job, stores.getCapabilities())) {
          e.preventDefault();
          target.jobsStore.cancelJob(target.id);
        }
        break;
      }
      case "r": {
        const target = actionTarget();
        if (
          target &&
          stores.getCapabilities().rerunJob &&
          canRerunJob(target.job) &&
          !target.jobsStore.isRerunning(target.id)
        ) {
          e.preventDefault();
          target.jobsStore.rerunJob(target.id);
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
    // Loading reads the filters; untracked, a submitted search does not rerun
    // this effect, which would abort that search and replace it silently.
    untrack(() => void jobs.loadJobs());
    return () => jobs.stopJobs();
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
    void review.loadReview(selectedId);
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
    let resuming = document.hidden;
    return whileVisible(() => {
      const eventOwner = jobsStore.connectEventStream("/", resuming);
      resuming = true;
      return () => jobsStore.disconnectEventStream(eventOwner);
    });
  });
</script>

<div class="reviews-view">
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
        <JobTable />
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

  /* Once the filters wrap, the shortcuts button stays beside their first
     line instead of taking a line of its own. */
  @media (max-width: 640px) {
    .reviews-header {
      align-items: flex-start;
    }

    .reviews-header > :global(.filter-bar) {
      flex: 1;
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
