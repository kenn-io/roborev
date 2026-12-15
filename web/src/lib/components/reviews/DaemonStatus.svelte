<script lang="ts">
  import { getReviewStores } from "../../stores/context";
  import CodeText from "./CodeText.svelte";

  const stores = getReviewStores();
  const daemon = stores.roborevDaemon;

  const counts = $derived(stores.roborevJobs?.getFilteredStatusCounts());
  const filteredCounts = $derived(
    stores.roborevJobs?.usesFilteredStatusCounts() ?? false,
  );

  function displayCount(
    filtered: number | undefined,
    daemonTotal: number,
  ): number | string {
    return filteredCounts ? (filtered ?? "--") : daemonTotal;
  }

  const signIn = $derived(daemon?.getReviewAgentSignIn() ?? "");
  const signInUnknown = $derived(
    daemon?.getReviewAgentSignInUnknown() ?? false,
  );
  const canRecheck = $derived(stores.getCapabilities().editSettings);
  let recheckFailed = $state(false);
  // The button holds while a click runs, so a poll that finds an agent can't
  // unmount it mid-click.
  // The first-review page carries its own Check again while no automatic
  // agent can run, so the header's would be a second one on screen. With only
  // the manual agent missing, that page has no button and the header's stays.
  const firstReviewHasRecheck = $derived(
    (stores.roborevJobs?.isFirstReviewEligible() ?? false) &&
      daemon?.getAutomaticReviewAgentsAvailable() === false,
  );
  // The first-review page already spells out the same instruction, so the bar
  // keeps to the short label rather than repeat it on a narrow screen.
  const pageShowsSignIn = $derived(
    firstReviewHasRecheck && daemon?.getAutomaticReviewAgentSignIn() === signIn,
  );
  // Either review mode lacking an agent calls for a recheck.
  const checking = $derived(daemon?.getReviewAgentsChecking() ?? false);
  const needsAgent = $derived(
    !checking &&
      (daemon?.getReviewAgentsAvailable() === false ||
        daemon?.getAutomaticReviewAgentsAvailable() === false),
  );
  const showRecheck = $derived(
    canRecheck &&
      !firstReviewHasRecheck &&
      daemon?.isAvailable() &&
      (needsAgent || daemon.isRechecking()),
  );
  const showRecheckError = $derived(recheckFailed && showRecheck && needsAgent);

  async function recheck(): Promise<void> {
    recheckFailed = false;
    recheckFailed = !(await daemon?.recheckAgents());
  }

  const connection = $derived(
    !daemon?.isAvailable()
      ? "Disconnected"
      : checking
        ? "Checking agent"
        : daemon.getReviewAgentsAvailable()
          ? "Connected"
          : signIn
            ? signInUnknown
              ? "Sign-in unknown"
              : "Sign-in needed"
            : "No review agent",
  );

  function formatVersion(version: string): string {
    if (version.startsWith("v")) return version;
    return `v${version}`;
  }
</script>

{#if daemon}
  <div class="daemon-status">
    <div class="conn-group">
      <span
        class="conn-indicator"
        class:connected={connection === "Connected"}
        class:checking={connection === "Checking agent"}
        class:no-agent={connection === "No review agent" ||
          connection === "Sign-in needed" ||
          connection === "Sign-in unknown"}
        title={connection}
      >
        <span class="conn-dot"></span>
        {#if (connection === "Sign-in needed" || connection === "Sign-in unknown") && !pageShowsSignIn}
          <span><CodeText text={signIn} /></span>
        {:else}
          {connection}
        {/if}
      </span>

      {#if showRecheck}
        <button
          class="retry-btn"
          disabled={daemon.isRechecking()}
          onclick={recheck}
        >
          {daemon.isRechecking() ? "Checking..." : "Check again"}
        </button>
      {/if}
    </div>

    {#if daemon.isAvailable()}
      <span class="separator"></span>

      <span class="status-item" title="Daemon version">
        {formatVersion(daemon.getVersion())}
      </span>

      <span class="separator"></span>

      <span class="status-item" title="Active / max workers">
        Workers {daemon.getActiveWorkers()}/{daemon.getMaxWorkers()}
      </span>

      <span class="separator"></span>

      <span class="status-counts">
        <span class="count count-queued" title="Queued">
          {displayCount(counts?.queued, daemon.getQueuedJobs())} queued
        </span>
        <span class="count count-running" title="Running">
          {displayCount(counts?.running, daemon.getRunningJobs())} running
        </span>
        <span class="count count-done" title="Done">
          {displayCount(counts?.done, daemon.getCompletedJobs())} done
        </span>
        <span class="count count-failed" title="Failed">
          {displayCount(counts?.failed, daemon.getFailedJobs())} failed
        </span>
      </span>
    {:else}
      <button class="retry-btn" onclick={() => daemon.checkHealth()}>
        Retry
      </button>
    {/if}

    {#if showRecheckError}
      <span class="recheck-error" role="alert"
        >Couldn't check for agents. Try again.</span
      >
    {/if}
  </div>
{/if}

<style>
  .daemon-status {
    display: flex;
    align-items: center;
    gap: var(--space-2) var(--space-5);
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-variant-numeric: tabular-nums;
    min-width: 0;
    flex-wrap: wrap;
    max-width: 100%;
  }

  .conn-group {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2) var(--space-4);
    min-width: 0;
  }

  .conn-indicator {
    display: inline-flex;
    align-items: center;
    gap: var(--space-3);
    color: var(--text-secondary);
    font-weight: 500;
  }

  .conn-dot,
  .count::before {
    width: 6px;
    height: 6px;
    flex-shrink: 0;
    border-radius: var(--radius-dot, 50%);
    background: var(--review-failed);
  }

  .connected .conn-dot {
    background: var(--review-done);
  }

  .checking .conn-dot {
    background: var(--review-canceled);
  }

  .no-agent .conn-dot {
    background: var(--review-queued);
  }

  .separator {
    width: 1px;
    height: 12px;
    flex-shrink: 0;
    background: var(--border-default);
  }

  /* Wrapped onto several lines, the rules would dangle at the line ends. */
  @media (max-width: 640px) {
    .separator {
      display: none;
    }
  }

  .status-item {
    white-space: nowrap;
  }

  .status-counts {
    display: flex;
    gap: var(--space-6);
  }

  .count {
    display: inline-flex;
    align-items: center;
    gap: var(--space-3);
    white-space: nowrap;
  }

  .count::before {
    content: "";
  }

  .count-queued::before {
    background: var(--review-queued);
  }
  .count-running::before {
    background: var(--review-running);
  }
  .count-done::before {
    background: var(--review-done);
  }
  .count-failed::before {
    background: var(--review-failed);
  }

  .retry-btn {
    padding: 2px 8px;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-sm);
    background: var(--bg-surface);
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    cursor: pointer;
  }

  .retry-btn:disabled {
    cursor: default;
    opacity: 0.6;
  }

  /* Takes its own row under the whole strip, so the label, button, and stats
     stay on one line. */
  .recheck-error {
    /* Zero width with a full-width minimum: it fills the strip's row without
       widening the strip, so the right-aligned status doesn't shift left. */
    flex-basis: 100%;
    width: 0;
    min-width: 100%;
    overflow-wrap: anywhere;
    color: var(--review-failed);
  }

  .retry-btn:hover:not(:disabled) {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
  }
</style>
