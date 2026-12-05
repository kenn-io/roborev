<script lang="ts">
  import { Button, CopyButton, EmptyState, Notice } from "@kenn-io/kit-ui";
  import { Effect } from "effect";
  import { onDestroy } from "svelte";
  import { SvelteSet } from "svelte/reactivity";
  import { appPath } from "../../base-path";
  import { executeRoborevRequest, RoborevHTTPError } from "../../api/client";
  import type { WebRepository } from "../../api/generated/models";
  import {
    getWebRepositories,
    reviewWebRepository,
  } from "../../api/generated/web-ui/web-ui";
  import { getAppRuntime } from "../../runtime/context";
  import { getReviewStores } from "../../stores/context";

  let { empty = true }: { empty?: boolean } = $props();

  const stores = getReviewStores();
  const runtime = getAppRuntime();
  const requests = new SvelteSet<ReturnType<typeof runtime.runCommand>>();
  let repositories = $state<WebRepository[] | null>(null);
  let loadError = $state(false);
  let pending = $state<Record<string, boolean>>({});
  let errors = $state<Record<string, string>>({});
  const local = $derived(stores.getCapabilities().rerunJob);
  const agentReady = $derived(
    !stores.roborevDaemon?.getReviewAgentsChecked() ||
      stores.roborevDaemon.getReviewAgentsAvailable(),
  );

  function load(): void {
    loadError = false;
    const request = runtime.runCommand(
      executeRoborevRequest("load repositories", (signal) =>
        getWebRepositories({ signal }),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            repositories = result.repositories;
          }),
        ),
        Effect.ensuring(
          Effect.sync(() => {
            requests.delete(request);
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
    requests.add(request);
  }

  function review(repo: WebRepository): void {
    const path = repo.root_path;
    if (pending[path]) return;
    pending[path] = true;
    delete errors[path];
    const request = runtime.runCommand(
      executeRoborevRequest("review latest commit", (signal) =>
        reviewWebRepository({ root_path: path }, { signal }),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            if (result.queued) stores.roborevJobs?.loadJobs();
            else errors[path] = result.reason;
          }),
        ),
        Effect.ensuring(
          Effect.sync(() => {
            delete pending[path];
            requests.delete(request);
          }),
        ),
      ),
      {
        operation: "review latest commit",
        safeContext: {},
        onFailure: (error) => {
          errors[path] =
            error instanceof RoborevHTTPError && error.detail
              ? error.detail
              : "Could not start the review.";
        },
      },
    );
    requests.add(request);
  }

  load();
  onDestroy(() => {
    for (const request of requests) request.interrupt();
  });
</script>

{#snippet reviewContent()}
  <div class="content">
    {#if empty && !agentReady}
      <Notice tone="warning" variant="inline" live={false}>
        <p>
          Some configured reviews cannot run. A repository may use a different
          agent. Check your configured review agents and sign in to the ones you
          use. To select Claude Code for reviews, run <code
            >roborev config set review_agent claude-code --global</code
          >.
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
      </Notice>
    {/if}
    {#if loadError}
      <Notice
        tone="error"
        variant="inline"
        message="Could not load repositories."
        actionLabel="Retry"
        onaction={load}
      />
    {:else if repositories !== null}
      {@const rows = repositories}
      {@const canAdd = local && empty}
      {#if agentReady && repositories.length === 0 && local}
        <p class="description">
          Add a repository and Roborev reviews each commit you make there.
        </p>
      {/if}
      {#if rows.length > 0 || canAdd}
        <ul class="repositories">
          {#each rows as repo (repo.root_path)}
            <li>
              <div class="row">
                <div class="details">
                  <span class="name">{repo.name}</span>
                  <span class="path">{repo.root_path}</span>
                  {#if repo.paused}<span class="path"
                      >Automatic reviews paused</span
                    >{/if}
                </div>
                {#if local}
                  <Button
                    label={pending[repo.root_path]
                      ? "Starting..."
                      : "Review latest commit"}
                    disabled={pending[repo.root_path]}
                    onclick={() => review(repo)}
                  />
                {/if}
              </div>
              {#if errors[repo.root_path]}
                <Notice
                  tone="error"
                  variant="inline"
                  message={errors[repo.root_path]}
                />
              {/if}
            </li>
          {/each}
          {#if canAdd}
            <li>
              <a href={appPath("/settings") + "?section=repositories"}
                >Add a repository</a
              >
            </li>
          {/if}
        </ul>
      {/if}
    {/if}
    {#if !local && empty}
      <p class="description">
        To review the latest commit, run this in the repository:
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
{/snippet}

{#if empty}
  <div class="first-review">
    <EmptyState
      title={agentReady ? "No reviews yet" : "Review setup needs attention"}
    >
      {@render reviewContent()}
    </EmptyState>
  </div>
{:else if local && (repositories === null || repositories.length > 0 || loadError)}
  <div class="review-menu">
    {@render reviewContent()}
  </div>
{/if}

<style>
  .review-menu {
    padding: var(--space-3) var(--space-4);
    border-bottom: 1px solid var(--border-muted);
  }
  .review-menu .content {
    align-items: stretch;
    padding-top: var(--space-4);
  }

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
