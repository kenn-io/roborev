<script lang="ts">
  import { Button, CopyButton, EmptyState, Notice } from "@kenn-io/kit-ui";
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
  <EmptyState title={noAgent ? "Reviews can't run yet" : "No reviews yet"}>
    <div class="content">
      {#if noAgent}
        <Notice tone="warning" variant="inline" live={false}>
          <p>
            Roborev can't run a manual review with the current agent settings.
            Install and sign in to Codex or Claude Code, then reload this page.
            If Roborev was already running when you installed it, run <code
              >roborev daemon restart</code
            > first.
          </p>
          <p class="links">
            <a
              href="https://learn.chatgpt.com/docs/codex/cli"
              target="_blank"
              rel="noopener">Install Codex</a
            >
            <a
              href="https://code.claude.com/docs/en/quickstart"
              target="_blank"
              rel="noopener">Install Claude Code</a
            >
          </p>
          <p>
            <code>roborev config set review_agent claude-code --global</code>
            makes Claude Code the global default. If a panel, a repository, or another
            setting still fails, run <code>roborev doctor</code> on the computer hosting
            this page.
          </p>
        </Notice>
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
        {#if repositories.length === 0}
          {#if local}
            <p class="description">
              Add a repository and Roborev reviews each commit you make there.
              Open <a href={appPath("/settings")}>Settings</a> and choose Repositories.
            </p>
          {/if}
        {:else}
          <ul class="repositories">
            {#each repositories as repo (repo.root_path)}
              {@const busy = stores.roborevJobs.isRepositoryReviewPending(
                repo.root_path,
              )}
              <li>
                <div class="row">
                  <div class="details">
                    <span class="name">{repo.name}</span>
                    <span class="path">{repo.root_path}</span>
                  </div>
                  {#if local && !noAgent}
                    <Button
                      label={busy ? "Starting..." : "Review latest commit"}
                      disabled={busy}
                      onclick={() => review(repo.root_path)}
                    />
                  {/if}
                </div>
              </li>
            {/each}
            {#if local}
              <li>
                <a href={appPath("/settings")}>Add a repository</a>
              </li>
            {/if}
          </ul>
        {/if}
      {/if}
      {#if !local}
        <p class="description">
          To review the latest commit, run this in the repository on the
          computer hosting this page:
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
  </EmptyState>
</div>

<style>
  /* Contributes no box, so EmptyState still centers in the table host. */
  .first-review {
    display: contents;
  }
  .content {
    display: flex;
    flex-direction: column;
    align-items: center;
    width: min(100%, 36rem);
    gap: var(--space-4);
  }
  .content p {
    margin: 0;
  }
  .content :global(.kit-notice) {
    align-self: stretch;
    text-align: left;
  }
  .content code {
    font-family: var(--font-mono);
  }
  .description {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
    line-height: 1.45;
    text-wrap: balance;
  }
  .content .links {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-4);
    margin-top: var(--space-2);
  }
  .repositories {
    display: flex;
    flex-direction: column;
    align-self: stretch;
    gap: var(--space-4);
    margin: 0;
    padding: 0;
    list-style: none;
    text-align: left;
    max-height: 40vh;
    overflow-y: auto;
  }
  .repositories li {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
    padding-top: var(--space-4);
    border-top: 1px solid var(--border-muted);
  }
  .row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-6);
  }
  .details {
    display: flex;
    flex-direction: column;
    gap: var(--space-1);
    min-width: 0;
  }
  .name {
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    font-weight: 500;
  }
  .path {
    color: var(--text-muted);
    font-family: var(--font-mono);
    font-size: var(--font-size-xs);
    overflow-wrap: anywhere;
  }
  .command {
    display: inline-flex;
    align-items: center;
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
      flex-direction: column;
      align-items: stretch;
      gap: var(--space-3);
    }
  }
</style>
