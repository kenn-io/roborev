<script lang="ts">
  import { Button, CopyButton, Notice } from "@kenn-io/kit-ui";
  import FolderIcon from "@lucide/svelte/icons/folder";
  import TriangleAlertIcon from "@lucide/svelte/icons/triangle-alert";
  import PlusIcon from "@lucide/svelte/icons/plus";
  import { Effect } from "effect";
  import { onDestroy } from "svelte";
  import { SvelteMap } from "svelte/reactivity";
  import { appPath } from "../../base-path";
  import { executeRoborevRequest, RoborevHTTPError } from "../../api/client";
  import type { WebRepository } from "../../api/generated/models";
  import {
    getWebRepositories,
    reviewWebRepository,
  } from "../../api/generated/web-ui/web-ui";
  import { getAppRuntime } from "../../runtime/context";
  import { getReviewStores } from "../../stores/context";

  const stores = getReviewStores();
  const runtime = getAppRuntime();
  let repositories = $state<WebRepository[] | null>(null);
  let loadError = $state(false);
  let request: ReturnType<typeof runtime.runCommand> | undefined;
  const local = $derived(stores.getCapabilities().rerunJob);
  const noAgent = $derived(
    stores.roborevDaemon?.getReviewAgentsAvailable() === false,
  );
  // Each repository's own refusal, so retrying one leaves another's visible.
  const reviewErrors = new SvelteMap<string, string>();
  let destroyed = false;

  // This view unmounts once a queued review fills the list, so a refusal shown
  // here, or one that arrives after, goes to the list's error notice.
  function refuse(rootPath: string, message: string): void {
    if (destroyed) stores.roborevJobs?.reportError(message);
    else reviewErrors.set(rootPath, message);
  }

  function review(rootPath: string): void {
    if (!stores.roborevJobs.beginRepositoryReview(rootPath)) return;
    reviewErrors.delete(rootPath);
    runtime.runCommand(
      executeRoborevRequest("review latest commit", () =>
        reviewWebRepository({ root_path: rootPath }),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            if (result.queued) stores.roborevJobs?.loadJobs();
            else refuse(rootPath, result.reason);
          }),
        ),
        Effect.ensuring(
          Effect.sync(() => {
            stores.roborevJobs.endRepositoryReview(rootPath);
          }),
        ),
      ),
      {
        operation: "review latest commit",
        safeContext: {},
        onFailure: (failure) => {
          refuse(
            rootPath,
            failure instanceof RoborevHTTPError && failure.detail
              ? failure.detail
              : "Could not start the review.",
          );
        },
      },
    );
  }

  function load(): void {
    loadError = false;
    request?.interrupt();
    request = runtime.runCommand(
      executeRoborevRequest("load repositories", (signal) =>
        getWebRepositories({ signal }),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            repositories = result.repositories;
          }),
        ),
      ),
      {
        operation: "load repositories",
        safeContext: {},
        onFailure: () => {
          loadError = true;
        },
      },
    );
  }

  load();
  onDestroy(() => {
    destroyed = true;
    if (reviewErrors.size > 0) {
      stores.roborevJobs?.reportError([...reviewErrors.values()].join(" "));
    }
    request?.interrupt();
  });
</script>

<div class="first-review">
  {#if noAgent}
    <Notice tone="warning" variant="inline" live={false} class="warning">
      {#snippet icon()}
        <TriangleAlertIcon size={18} />
      {/snippet}
      <div class="warning-content">
        <div class="warning-copy">
          <strong>Reviews can't run yet</strong>
          <p>
            Roborev asks an AI coding agent to read each change. Install one,
            then sign in to it once in a terminal.
          </p>
        </div>
        <div class="links">
          <a
            href="https://learn.chatgpt.com/docs/codex/cli"
            target="_blank"
            rel="noopener">Install Codex <span aria-hidden="true">↗</span></a
          >
          <a
            href="https://code.claude.com/docs/en/quickstart"
            target="_blank"
            rel="noopener"
            >Install Claude Code <span aria-hidden="true">↗</span></a
          >
        </div>
      </div>
    </Notice>
    <details>
      <summary>Still not working?</summary>
      <p>
        If Roborev was already running when you installed the agent, run <code
          >roborev daemon restart</code
        >. To make Claude Code the global default, run
        <code>roborev config set review_agent claude-code --global</code>. For
        other agent settings, run <code>roborev doctor</code> on the computer hosting
        this page.
      </p>
    </details>
  {:else}
    <h2>No reviews yet</h2>
    <p class="description">
      New commits in these repositories are reviewed as you make them. Start
      with the latest one.
    </p>
  {/if}
  {#each [...reviewErrors] as [rootPath, message] (rootPath)}
    <Notice tone="error" variant="inline" {message} />
  {/each}
  {#if loadError}
    <Notice
      tone="error"
      variant="inline"
      message="Could not load repositories."
      actionLabel="Retry"
      onaction={load}
    />
  {:else if repositories !== null}
    {#if repositories.length === 0 && local}
      <p class="description">
        Add a repository and Roborev reviews each commit you make there. Open <a
          href={appPath("/settings")}>Settings</a
        > and choose Repositories.
      </p>
    {/if}
    {#if repositories.length > 0 || local}
      <ul class="repositories">
        {#each repositories as repo, index (repo.root_path)}
          {@const busy = stores.roborevJobs.isRepositoryReviewPending(
            repo.root_path,
          )}
          <li class="row">
            <FolderIcon size={18} aria-hidden="true" />
            <div class="details">
              <span class="name">{repo.name}</span>
              <span class="path"
                >{#if !noAgent && repo.head_sha}{repo.head_sha.slice(0, 7)}
                  {repo.head_subject}{:else}{repo.root_path}{/if}</span
              >
            </div>
            {#if local}
              <Button
                size="sm"
                tone={index === 0 && !noAgent ? "info" : "neutral"}
                surface={index === 0 && !noAgent ? "solid" : "outline"}
                label={busy ? "Starting..." : "Review latest commit"}
                disabled={busy || noAgent}
                onclick={() => review(repo.root_path)}
              />
            {/if}
          </li>
        {/each}
        {#if local && !noAgent}
          <li class="row add-row">
            <PlusIcon size={18} aria-hidden="true" />
            <a href={appPath("/settings")}>Add a repository</a>
            <a class="add-action" href={appPath("/settings")}>Add</a>
          </li>
        {/if}
      </ul>
    {/if}
  {/if}
  {#if !local}
    <p class="description">
      To review the latest commit, run this in the repository on the computer
      hosting this page:
    </p>
    <span class="command"
      ><code>roborev review</code><CopyButton
        text="roborev review"
        ariaLabel="Copy command"
        title="Copy command"
      /></span
    >
  {/if}
</div>

<style>
  .first-review {
    width: min(760px, calc(100% - 2rem));
    margin: 28px auto;
    display: flex;
    flex-direction: column;
    gap: 14px;
  }
  h2,
  p {
    margin: 0;
  }
  h2 {
    color: var(--text-primary);
    font-size: var(--font-size-lg);
  }
  h2 + .description {
    margin-top: -10px;
  }
  .description,
  details {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
    line-height: 1.45;
  }
  /* Match the repository rows' padding and icon column so the warning's icon
     and text share their left edges. */
  .first-review :global(.warning.kit-notice) {
    grid-template-columns: auto minmax(0, 1fr);
    align-items: center;
    gap: 14px;
    padding: 12px 14px;
    border: var(--border-width) solid
      color-mix(in srgb, var(--accent-amber) 32%, var(--border-default));
    background: color-mix(in srgb, var(--accent-amber) 8%, var(--bg-surface));
  }
  .first-review :global(.warning[data-variant="inline"] .kit-notice__icon) {
    margin-top: 0;
  }
  .first-review :global(.warning[data-variant="inline"] .kit-notice__icon svg) {
    width: 18px;
    height: 18px;
  }
  /* The explanation asks for one line; when the links no longer fit beside
     it, they wrap below and grow wide enough to sit in a row. */
  .warning-content {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 10px;
  }
  .warning-copy {
    flex: 1 1 max-content;
    min-width: 0;
    font-size: var(--font-size-sm);
  }
  .warning-copy strong {
    color: var(--text-primary);
  }
  .warning-copy p {
    color: var(--text-muted);
  }
  /* Beside the explanation, the links take their narrowest width, which
     stacks them. */
  .links {
    display: flex;
    flex: 1 1 min-content;
    flex-wrap: wrap;
    gap: 4px 12px;
    font-size: var(--font-size-sm);
    white-space: nowrap;
  }
  .first-review :global(.warning .kit-notice__body a) {
    color: var(--accent-blue);
  }
  a {
    color: var(--accent-blue);
    text-decoration: none;
  }
  a:hover {
    text-decoration: underline;
  }
  details summary {
    cursor: pointer;
  }
  details p {
    margin-top: var(--space-2);
  }
  code,
  .path {
    font-family: var(--font-mono);
  }
  .repositories {
    list-style: none;
    margin: 0;
    padding: 0;
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
    overflow: hidden;
  }
  .row {
    display: flex;
    align-items: center;
    gap: 14px;
    padding: 12px 14px;
    color: var(--text-muted);
  }
  .row + .row {
    border-top: 1px solid var(--border-muted);
  }
  .details {
    display: flex;
    flex: 1;
    flex-direction: column;
    min-width: 0;
    gap: 2px;
  }
  .name {
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    font-weight: 600;
  }
  .path {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    overflow-wrap: anywhere;
  }
  .add-row > a:first-of-type {
    flex: 1;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
  }
  .add-action {
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-sm);
    padding: 4px 10px;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
  }
  .command {
    display: inline-flex;
    align-items: center;
    align-self: flex-start;
    gap: var(--space-2);
    padding: var(--space-1) var(--space-1) var(--space-1) var(--space-4);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-sm);
    background: var(--bg-inset);
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
  }
  @media (max-width: 640px) {
    .row {
      flex-wrap: wrap;
    }
    .details {
      flex-basis: calc(100% - 40px);
    }
  }
</style>
