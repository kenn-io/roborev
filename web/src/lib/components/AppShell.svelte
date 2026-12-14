<script lang="ts">
  import {
    IconButton,
    ThemeToggle,
    TopBar,
    type TopBarTab,
  } from "@kenn-io/kit-ui";
  import BookOpenIcon from "@lucide/svelte/icons/book-open";
  import SettingsIcon from "@lucide/svelte/icons/settings";
  import { Effect } from "effect";
  import { onDestroy, onMount } from "svelte";

  import { appPath } from "../base-path";
  import { executeRoborevRequest } from "../api/client";
  import { listReleases } from "../api/generated/daemon/daemon";
  import type { ReleaseNote } from "../api/generated/models";
  import type { SessionCapabilities } from "../api/session";
  import { createRouter } from "../router/router.svelte";
  import { setAppRuntime } from "../runtime/context";
  import { makeAppRuntime } from "../runtime/runtime";
  import {
    createReviewStores,
    getSelectedJob,
  } from "../stores/composition.svelte";
  import { provideReviewStores } from "../stores/context";
  import {
    reportScreenViewed,
    setupAppOpenedReporting,
  } from "../utils/app-opened";
  import { inHostTab } from "../utils/hosted";
  import { tabTitle } from "../utils/tab-title";
  import AnalyticsView from "../views/AnalyticsView.svelte";
  import ReviewsView from "../views/ReviewsView.svelte";
  import SettingsView from "../views/SettingsView.svelte";
  import BrandMark from "./BrandMark.svelte";
  import ReleaseNotesModal from "./ReleaseNotesModal.svelte";
  import RepoTreePicker from "./reviews/RepoTreePicker.svelte";

  interface Props {
    capabilities: SessionCapabilities;
  }
  let { capabilities }: Props = $props();

  const runtime = makeAppRuntime();
  const router = createRouter();
  const route = $derived(router.getRoute());
  const page = $derived(route.page);
  const navigationTabs: TopBarTab[] = [
    { id: "reviews", label: "Reviews" },
    { id: "analytics", label: "Analytics" },
  ];
  const hosted = inHostTab();
  let actionError = $state<string | null>(null);
  let releaseNotesOpen = $state(false);
  let settingsVisited = $state(false);
  $effect(() => {
    if (page === "settings") settingsVisited = true;
  });
  let releaseNotes = $state<ReadonlyArray<ReleaseNote>>([]);
  let releaseNotesLoading = $state(false);
  let releaseNotesStale = $state(false);
  let releaseNotesError = $state<string | null>(null);
  let releaseNotesRequest: ReturnType<typeof runtime.runCommand> | undefined;
  const stores = createReviewStores({
    runtime,
    navigate: router.navigateToReview,
    getCapabilities: () => capabilities,
    daemonInitiallyAvailable: true,
    onError: (message) => {
      actionError = message;
    },
  });
  setAppRuntime(runtime);
  provideReviewStores(stores);
  onMount(setupAppOpenedReporting);
  $effect(() => reportScreenViewed(page));
  $effect(() => {
    const jobId = route.page === "reviews" ? route.jobId : undefined;
    const job = getSelectedJob(stores, jobId);
    document.title = tabTitle(
      route,
      job?.id === jobId ? job?.commit_subject : undefined,
    );
  });

  const polling = runtime.runCommand(stores.roborevDaemon.pollingEffect, {
    operation: "poll Roborev daemon status",
    safeContext: {},
    onFailure: () => {},
  });

  onDestroy(() => {
    polling.interrupt();
    releaseNotesRequest?.interrupt();
    stores.roborevJobs.dispose();
    router.dispose();
    void Effect.runPromise(runtime.disposeEffect);
  });

  function navigateReviews(event: MouseEvent): void {
    if (!shouldHandleNavigation(event)) return;
    event.preventDefault();
    router.navigateToReview();
  }

  function navigatePage(page: string): void {
    if (page === "analytics") {
      router.navigateToAnalytics();
      return;
    }
    router.navigateToReview();
  }

  function shouldHandleNavigation(event: MouseEvent): boolean {
    return (
      event.button === 0 &&
      !event.metaKey &&
      !event.ctrlKey &&
      !event.shiftKey &&
      !event.altKey
    );
  }

  function openReleaseNotes(): void {
    releaseNotesOpen = true;
    if (!releaseNotesLoading) loadReleaseNotes();
  }

  function loadReleaseNotes(): void {
    releaseNotesRequest?.interrupt();
    releaseNotesLoading = true;
    releaseNotesError = null;
    releaseNotesRequest = runtime.runCommand(
      executeRoborevRequest("list Roborev releases", (signal) =>
        listReleases({ signal }),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            releaseNotes = result.releases ?? [];
            releaseNotesStale = result.stale;
          }),
        ),
        Effect.ensuring(
          Effect.sync(() => {
            releaseNotesLoading = false;
          }),
        ),
      ),
      {
        operation: "list Roborev releases",
        safeContext: {},
        onFailure: () => {
          releaseNotesError = "The daemon could not retrieve release notes.";
        },
      },
    );
  }
</script>

<div class="app-shell">
  <TopBar
    tabs={navigationTabs}
    active={route.page}
    onchange={navigatePage}
    ariaLabel="Application"
    noCurrentLabel="Settings"
  >
    {#snippet left()}
      {#if !hosted}
        <a class="brand" href={appPath("/reviews")} onclick={navigateReviews}>
          <BrandMark />
          Roborev
        </a>
      {:else if page === "reviews" && (stores.roborevDaemon.isAvailable() || stores.roborevDaemon.getWasEverAvailable())}
        <div
          class="header-picker"
          class:header-picker--disabled={!stores.roborevDaemon.isAvailable()}
        >
          <RepoTreePicker />
        </div>
      {/if}
    {/snippet}
    {#snippet right()}
      <ThemeToggle />
      <IconButton ariaLabel="Release notes" onclick={openReleaseNotes}>
        <BookOpenIcon size="16" strokeWidth="2" aria-hidden="true" />
      </IconButton>
      <IconButton
        ariaLabel="Settings"
        onclick={() => router.navigateToSettings()}
      >
        <SettingsIcon size="16" strokeWidth="2" aria-hidden="true" />
      </IconButton>
    {/snippet}
  </TopBar>

  <div class="app-content">
    {#if route.page === "analytics"}
      <AnalyticsView />
    {:else if route.page === "reviews"}
      <ReviewsView jobId={route.jobId} />
    {/if}
    {#if settingsVisited}
      <div class="settings-container" hidden={route.page !== "settings"}>
        <SettingsView editable={capabilities.editSettings} />
      </div>
    {/if}
  </div>
  {#if actionError}
    <div class="action-error" role="alert">
      <span>{actionError}</span>
      <button
        type="button"
        aria-label="Dismiss error"
        onclick={() => (actionError = null)}>Dismiss</button
      >
    </div>
  {/if}
  <ReleaseNotesModal
    open={releaseNotesOpen}
    releases={releaseNotes}
    loading={releaseNotesLoading}
    stale={releaseNotesStale}
    error={releaseNotesError}
    onclose={() => (releaseNotesOpen = false)}
    onretry={loadReleaseNotes}
  />
</div>

<style>
  .app-shell {
    --header-height: 48px;

    display: flex;
    width: 100%;
    min-height: 0;
    min-width: 0;
    flex: 1;
    flex-direction: column;
    background: var(--bg-primary);
    color: var(--text-primary);
  }

  .brand {
    display: inline-flex;
    align-items: center;
    gap: var(--space-4);
    margin-right: var(--space-4);
    color: var(--text-primary);
    font-size: var(--font-size-lg);
    font-weight: 600;
    text-decoration: none;
    white-space: nowrap;
  }

  /* The top bar never shrinks this side, so a long repository name has to
     be cut here or it pushes the tabs and buttons off a narrow window. */
  .header-picker :global(.picker-button) {
    max-width: min(20rem, max(8rem, 30vw));
  }

  .header-picker--disabled {
    pointer-events: none;
    opacity: 0.5;
  }

  .app-content {
    display: flex;
    min-height: 0;
    min-width: 0;
    flex: 1;
  }

  .settings-container {
    min-width: 0;
    min-height: 0;
    flex: 1;
  }

  .settings-container:not([hidden]) {
    display: flex;
  }

  :global(:root.dark) .settings-container :global(.kit-settings__sidebar) {
    background: var(--bg-sidebar, var(--bg-surface));
  }

  .action-error {
    position: fixed;
    right: 16px;
    bottom: 16px;
    z-index: 100;
    display: flex;
    max-width: min(420px, calc(100vw - 32px));
    align-items: center;
    gap: 12px;
    padding: 10px 12px;
    border: 1px solid var(--accent-red);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
    box-shadow: var(--shadow-md);
    color: var(--text-primary);
  }

  .action-error button {
    border: 0;
    background: transparent;
    color: var(--text-secondary);
    cursor: pointer;
  }
</style>
