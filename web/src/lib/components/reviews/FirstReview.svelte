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

  const stores = getReviewStores();
  const runtime = getAppRuntime();
  const requests = new SvelteSet<ReturnType<typeof runtime.runCommand>>();
  let repositories = $state<WebRepository[] | null>(null);
  let loadError = $state(false);
  let pending = $state<Record<string, boolean>>({});
  let errors = $state<Record<string, string>>({});
  const local = $derived(stores.getCapabilities().rerunJob);
  const agentReady = $derived(
    stores.roborevDaemon?.getReviewAgentsAvailable() ?? true,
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

<div class="first-review">
  <EmptyState title={agentReady ? "No reviews yet" : "Reviews can't run yet"}>
    <div class="content">
      {#if !agentReady}
        <Notice
          tone="warning"
          variant="inline"
          message="Install an AI coding agent and sign in. Then run roborev daemon restart and reload this page."
        />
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
        {#if agentReady && repositories.length > 0}
          <p>Start with the latest commit.</p>
          <ul class="repositories">
            {#each repositories as repo (repo.root_path)}
              <li>
                <div class="row">
                  <div class="details">
                    <strong>{repo.name}</strong><span>{repo.root_path}</span>
                  </div>
                  {#if local}<Button
                      label={pending[repo.root_path]
                        ? "Starting..."
                        : "Review latest commit"}
                      disabled={pending[repo.root_path]}
                      onclick={() => review(repo)}
                    />{/if}
                </div>
                {#if errors[repo.root_path]}<Notice
                    tone="error"
                    variant="inline"
                    message={errors[repo.root_path]}
                  />{/if}
              </li>
            {/each}
          </ul>
        {:else if agentReady && repositories.length === 0 && local}
          <p>
            Add a repository and Roborev reviews each commit you make there.
          </p>
        {/if}
        {#if local}<a href={appPath("/settings") + "?section=repositories"}
            >Add a repository</a
          >{/if}
      {/if}
      {#if !local && agentReady}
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
  .first-review {
    display: contents;
  }
  .content {
    display: flex;
    flex-direction: column;
    align-items: center;
    width: min(100%, 36rem);
    gap: var(--space-3);
  }
  .content p {
    margin: 0;
  }
  .repositories {
    list-style: none;
    padding: 0;
    width: min(100%, 36rem);
    text-align: left;
  }
  .repositories li {
    padding: var(--space-4);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-sm);
  }
  .row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-4);
  }
  .details {
    display: flex;
    flex-direction: column;
    min-width: 0;
  }
  .details span {
    color: var(--text-secondary);
    overflow-wrap: anywhere;
  }
  .links {
    display: flex;
    gap: var(--space-4);
    flex-wrap: wrap;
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
  .command code {
    font-family: var(--font-mono);
  }
  @media (max-width: 600px) {
    .row {
      align-items: flex-start;
      flex-direction: column;
    }
  }
</style>
