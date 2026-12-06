<script lang="ts">
  import {
    Button,
    CopyButton,
    Notice,
    TextInput,
    copyToClipboard,
  } from "@kenn-io/kit-ui";
  import CheckIcon from "@lucide/svelte/icons/check";
  import CopyIcon from "@lucide/svelte/icons/copy";
  import FolderIcon from "@lucide/svelte/icons/folder";
  import PlusIcon from "@lucide/svelte/icons/plus";
  import { Effect } from "effect";
  import { onDestroy } from "svelte";
  import { SvelteMap, SvelteSet } from "svelte/reactivity";
  import { appPath } from "../../base-path";
  import { executeRoborevRequest, RoborevHTTPError } from "../../api/client";
  import type { WebRepository } from "../../api/generated/models";
  import {
    addWebRepository,
    getWebRepositories,
    reviewWebRepository,
  } from "../../api/generated/web-ui/web-ui";
  import { getAppRuntime } from "../../runtime/context";
  import { getReviewStores } from "../../stores/context";

  const initCommand = "cd /path/to/repo && roborev init";
  const setupPrompt =
    "Read https://roborev.io/docs/agent-setup.md and follow it to set up roborev in this repository.";
  const docs = [
    { label: "Quick start", href: "https://roborev.io/docs/quickstart/" },
    {
      label: "Post-commit reviews",
      href: "https://roborev.io/docs/automation/post-commit-reviews/",
    },
    { label: "Supported agents", href: "https://roborev.io/docs/agents/" },
    { label: "Configuration", href: "https://roborev.io/docs/configuration/" },
    {
      label: "Agent skills",
      href: "https://roborev.io/docs/guides/agent-skills/",
    },
  ];

  const stores = getReviewStores();
  const runtime = getAppRuntime();
  let repositories = $state<WebRepository[] | null>(null);
  let loadError = $state(false);
  let path = $state("");
  let adding = $state(false);
  let addError = $state<string | null>(null);
  let promptCopied = $state(false);
  let promptCopiedTimer: ReturnType<typeof setTimeout> | undefined;
  let request: ReturnType<typeof runtime.runCommand> | undefined;
  let addRequest: ReturnType<typeof runtime.runCommand> | undefined;
  const hookRequests = new SvelteSet<ReturnType<typeof runtime.runCommand>>();
  const installingHooks = new SvelteSet<string>();
  const hookErrors = new SvelteMap<string, string>();
  const local = $derived(stores.getCapabilities().rerunJob);
  const manualNoAgent = $derived(
    stores.roborevDaemon?.getReviewAgentsAvailable() === false,
  );
  const automaticNoAgent = $derived(
    stores.roborevDaemon?.getAutomaticReviewAgentsAvailable() === false,
  );
  // Agent availability defaults to true until the daemon first reports
  // status, so wait for that report before showing a step as done.
  const statusKnown = $derived(
    stores.roborevDaemon?.getWasEverAvailable() ?? true,
  );
  const reviewing = $derived(
    repositories?.filter((repo) => !repo.paused && repo.post_commit_hook) ?? [],
  );
  const missingHook = $derived(
    repositories?.filter((repo) => !repo.paused && !repo.post_commit_hook) ??
      [],
  );
  // A commit starts a review only when an automatic review agent can run and
  // some unpaused repository has an active post-commit hook; until then the
  // page walks through setup.
  const ready = $derived(!automaticNoAgent && reviewing.length > 0);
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
          // A failed refresh after adding a repository keeps the list the
          // add returned; only a page with nothing to show reports the error.
          if (repositories === null) loadError = true;
        },
      },
    );
  }

  function add(): void {
    const value = path.trim();
    if (adding || value === "") return;
    adding = true;
    addError = null;
    addRequest = runtime.runCommand(
      executeRoborevRequest("add repository", (signal) =>
        addWebRepository({ path: value }, { signal }),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            repositories = result.repositories;
            path = "";
            // Only the repository list reports each one's latest commit.
            load();
            stores.roborevDaemon?.loadStatus();
          }),
        ),
        Effect.ensuring(
          Effect.sync(() => {
            adding = false;
          }),
        ),
      ),
      {
        operation: "add repository",
        safeContext: {},
        onFailure: (failure) => {
          addError =
            failure instanceof RoborevHTTPError && failure.detail
              ? failure.detail
              : "Could not add the repository.";
        },
      },
    );
  }

  function installHook(rootPath: string): void {
    if (installingHooks.has(rootPath) || adding) return;
    installingHooks.add(rootPath);
    hookErrors.delete(rootPath);
    const hookRequest = runtime.runCommand(
      executeRoborevRequest("install post-commit hook", (signal) =>
        addWebRepository({ path: rootPath, exact_root: true }, { signal }),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            repositories = result.repositories;
            hookErrors.delete(rootPath);
            // Only the repository list reports each one's latest commit.
            load();
            stores.roborevDaemon?.loadStatus();
          }),
        ),
        Effect.ensuring(
          Effect.sync(() => {
            installingHooks.delete(rootPath);
            hookRequests.delete(hookRequest);
          }),
        ),
      ),
      {
        operation: "install post-commit hook",
        safeContext: {},
        onFailure: (failure) => {
          hookErrors.set(
            rootPath,
            failure instanceof RoborevHTTPError && failure.detail
              ? failure.detail
              : "Could not install the post-commit hook.",
          );
        },
      },
    );
    hookRequests.add(hookRequest);
  }

  async function copyPrompt(): Promise<void> {
    if (!(await copyToClipboard(setupPrompt)) || destroyed) return;
    promptCopied = true;
    clearTimeout(promptCopiedTimer);
    promptCopiedTimer = setTimeout(() => (promptCopied = false), 1500);
  }

  load();
  onDestroy(() => {
    clearTimeout(promptCopiedTimer);
    destroyed = true;
    if (reviewErrors.size > 0) {
      stores.roborevJobs?.reportError([...reviewErrors.values()].join(" "));
    }
    request?.interrupt();
    addRequest?.interrupt();
    for (const hookRequest of hookRequests) hookRequest.interrupt();
  });
</script>

<div class="first-review">
  {#if loadError}
    <Notice
      tone="error"
      variant="inline"
      message="Could not load repositories."
      actionLabel="Retry"
      onaction={load}
    />
  {:else if repositories !== null && statusKnown}
    {#if ready}
      <h2>No reviews yet</h2>
      <p class="description">
        New commits in these repositories are reviewed as you make them.{#if !manualNoAgent}
          Start with the latest one.{:else}
          Manual reviews can't run with the current agent settings.{/if}
      </p>
      {#each [...reviewErrors] as [rootPath, message] (rootPath)}
        <Notice tone="error" variant="inline" {message} />
      {/each}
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
                >{#if repo.head_sha}{repo.head_sha.slice(0, 7)}
                  {repo.head_subject}{:else}{repo.root_path}{/if}</span
              >
            </div>
            {#if local}
              <Button
                size="sm"
                tone={index === 0 && !manualNoAgent ? "info" : "neutral"}
                surface={index === 0 && !manualNoAgent ? "solid" : "outline"}
                label={busy ? "Starting..." : "Review latest commit"}
                disabled={busy || manualNoAgent}
                onclick={() => review(repo.root_path)}
              />
            {/if}
          </li>
        {/each}
        {#if local}
          <li class="row add-row">
            <PlusIcon size={18} aria-hidden="true" />
            <a href={appPath("/settings")}>Add a repository</a>
            <a class="add-action" href={appPath("/settings")}>Add</a>
          </li>
        {/if}
      </ul>
      {#if !local && !manualNoAgent}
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
    {:else}
      <h2>Set up automatic reviews</h2>
      <p class="description">
        Roborev has an AI coding agent review each commit in the background.
      </p>
      <ol class="steps">
        <li class="step" aria-label="Review agent">
          <span class="marker" class:done={!automaticNoAgent} aria-hidden="true"
            >{#if automaticNoAgent}1{:else}<CheckIcon
                size={14}
                aria-hidden="true"
              />{/if}</span
          >
          <div class="step-body">
            <div class="step-head">
              <span class="step-title">Review agent</span>
              <span class="state" class:warning={automaticNoAgent}
                >{#if !automaticNoAgent}Ready{:else if manualNoAgent}None
                  detected{:else}Unavailable{/if}</span
              >
            </div>
            {#if automaticNoAgent}
              <p class="hint">
                {manualNoAgent
                  ? "Install one, then sign in to it once in a terminal."
                  : "Automatic reviews can't run with the current agent settings."}
              </p>
              <div class="links">
                <a
                  href="https://learn.chatgpt.com/docs/codex/cli"
                  target="_blank"
                  rel="noopener"
                  >Install Codex <span aria-hidden="true">↗</span></a
                >
                <a
                  href="https://code.claude.com/docs/en/quickstart"
                  target="_blank"
                  rel="noopener"
                  >Install Claude Code <span aria-hidden="true">↗</span></a
                >
                <a href={appPath("/settings")}>Agent settings</a>
              </div>
              <details>
                <summary>Still not working?</summary>
                <p>
                  If Roborev was already running when you installed the agent,
                  run <code>roborev daemon restart</code>. To make Claude Code
                  the global default, run
                  <code
                    >roborev config set review_agent claude-code --global</code
                  >. For other agent settings, run <code>roborev doctor</code> on
                  the computer hosting this page.
                </p>
              </details>
            {/if}
          </div>
        </li>
        <li class="step" aria-label="Repository">
          <span
            class="marker"
            class:done={reviewing.length > 0}
            aria-hidden="true"
            >{#if reviewing.length > 0}<CheckIcon
                size={14}
                aria-hidden="true"
              />{:else}2{/if}</span
          >
          <div class="step-body">
            <div class="step-head">
              <span class="step-title">Repository</span>
              <span class="state" class:warning={reviewing.length === 0}
                >{#if reviewing.length > 0}{reviewing.length} added{:else if missingHook.length > 0}Hook
                  missing{:else if repositories.length > 0}Paused{:else}None
                  added{/if}</span
              >
            </div>
            {#if repositories.length === 0}
              {#if local}
                <form
                  class="add"
                  onsubmit={(event) => {
                    event.preventDefault();
                    add();
                  }}
                >
                  <TextInput
                    ariaLabel="Repository path"
                    placeholder="/path/to/repo"
                    value={path}
                    disabled={adding}
                    invalid={addError !== null}
                    block
                    oninput={(value) => (path = value)}
                  />
                  <Button
                    label="Add repository"
                    surface="solid"
                    tone="info"
                    type="submit"
                    busy={adding}
                    disabled={adding || path.trim() === ""}
                  />
                </form>
                {#if addError}
                  <Notice tone="error" variant="inline" message={addError} />
                {/if}
              {/if}
              <p class="hint">
                {local
                  ? "Or run:"
                  : "Run this on the computer hosting this page:"}
              </p>
              <span class="command"
                ><code>{initCommand}</code><CopyButton
                  text={initCommand}
                  ariaLabel="Copy command"
                  title="Copy command"
                /></span
              >
            {:else if reviewing.length === 0 && missingHook.length > 0}
              {#if local}
                <ul class="hook-repos">
                  {#each missingHook as repo (repo.root_path)}
                    {@const installing = installingHooks.has(repo.root_path)}
                    {@const hookError = hookErrors.get(repo.root_path)}
                    <li class="hook-repo">
                      <div class="hook-repo-row">
                        <div class="details">
                          <span class="name">{repo.name}</span>
                          <span class="path">{repo.root_path}</span>
                        </div>
                        <Button
                          size="sm"
                          tone="info"
                          surface="solid"
                          label={installing ? "Installing..." : "Install hook"}
                          busy={installing}
                          disabled={installing || adding}
                          onclick={() => installHook(repo.root_path)}
                        />
                      </div>
                      {#if hookError}
                        <Notice
                          tone="error"
                          variant="inline"
                          message={hookError}
                        />
                      {/if}
                    </li>
                  {/each}
                </ul>
                <p class="hint">
                  Or run in a repository, or manage repositories in <a
                    href={appPath("/settings")}>Settings</a
                  >:
                </p>
              {:else}
                <p class="hint">
                  No repository has an active post-commit hook. Run this on the
                  computer hosting this page:
                </p>
              {/if}
              <span class="command"
                ><code>{initCommand}</code><CopyButton
                  text={initCommand}
                  ariaLabel="Copy command"
                  title="Copy command"
                /></span
              >
            {:else if reviewing.length === 0}
              {#if local}
                <p class="hint">
                  Reviews are paused in every repository. Resume one in <a
                    href={appPath("/settings")}>Settings</a
                  >, under Repositories.
                </p>
              {:else}
                <p class="hint">
                  Reviews are paused in every repository. Resume one in
                  Roborev's settings on the computer hosting this page.
                </p>
              {/if}
            {/if}
          </div>
        </li>
      </ol>
    {/if}
    {#if !ready}
      <section class="prompt" aria-labelledby="first-review-prompt">
        <div class="prompt-head">
          <h3 id="first-review-prompt">Set up with your coding agent</h3>
          <Button
            size="sm"
            label={promptCopied ? "Copied" : "Copy prompt"}
            onclick={copyPrompt}
          >
            {#if promptCopied}
              <CheckIcon size={14} aria-hidden="true" />
            {:else}
              <CopyIcon size={14} aria-hidden="true" />
            {/if}
          </Button>
        </div>
        <p class="prompt-text">{setupPrompt}</p>
      </section>
    {/if}
    <nav class="docs" aria-label="Documentation">
      {#each docs as doc (doc.href)}
        <a href={doc.href} target="_blank" rel="noopener"
          >{doc.label} <span aria-hidden="true">↗</span></a
        >
      {/each}
    </nav>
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
  h3,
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
  .hint,
  details {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
    line-height: 1.45;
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
  .repositories,
  .steps {
    list-style: none;
    margin: 0;
    padding: 0;
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
    overflow: hidden;
  }
  .row,
  .step {
    display: flex;
    gap: 14px;
    padding: 12px 14px;
    color: var(--text-muted);
  }
  .row {
    align-items: center;
  }
  .row + .row,
  .step + .step {
    border-top: 1px solid var(--border-muted);
  }
  .details {
    display: flex;
    flex: 1;
    flex-direction: column;
    min-width: 0;
    gap: 2px;
  }
  .name,
  .step-title {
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
  .marker {
    display: inline-flex;
    flex: none;
    align-items: center;
    justify-content: center;
    width: 22px;
    height: 22px;
    border: 1px solid var(--border-default);
    border-radius: 50%;
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    font-weight: 600;
  }
  .marker.done {
    border-color: color-mix(in srgb, var(--accent-green) 45%, transparent);
    background: color-mix(in srgb, var(--accent-green) 14%, transparent);
    color: var(--accent-green);
  }
  .step-body {
    display: flex;
    flex: 1;
    flex-direction: column;
    min-width: 0;
    gap: 8px;
  }
  .step-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    min-height: 22px;
  }
  .state {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-weight: 600;
    white-space: nowrap;
  }
  .state.warning {
    color: var(--accent-amber);
  }
  .links,
  .docs {
    display: flex;
    flex-wrap: wrap;
    gap: 4px 14px;
    font-size: var(--font-size-sm);
  }
  .links a,
  .docs a {
    white-space: nowrap;
  }
  /* The app's global form rule adds a top margin meant for page forms. */
  .add {
    display: flex;
    gap: var(--space-3);
    margin: 0;
  }
  .add :global(.kit-text-input) {
    flex: 1 1 auto;
    min-width: 0;
  }
  .hook-repos {
    list-style: none;
    margin: 0;
    padding: 0;
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-sm);
    overflow: hidden;
  }
  .hook-repo {
    display: flex;
    flex-direction: column;
    gap: 8px;
    padding: 8px 10px;
  }
  .hook-repo + .hook-repo {
    border-top: 1px solid var(--border-muted);
  }
  .hook-repo-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }
  .command {
    display: inline-flex;
    align-items: center;
    align-self: flex-start;
    max-width: 100%;
    gap: var(--space-2);
    padding: var(--space-1) var(--space-1) var(--space-1) var(--space-4);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-sm);
    background: var(--bg-inset);
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
  }
  .command code {
    overflow-wrap: anywhere;
  }
  .prompt {
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
    overflow: hidden;
  }
  .prompt-head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 8px 12px;
    padding: 6px 6px 6px 14px;
    border-bottom: 1px solid var(--border-muted);
  }
  .prompt-head h3 {
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    font-weight: 600;
  }
  .prompt-text {
    padding: 10px 14px;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    line-height: 1.5;
    overflow-wrap: anywhere;
  }
  @media (max-width: 640px) {
    .row {
      flex-wrap: wrap;
    }
    .details {
      flex-basis: calc(100% - 40px);
    }
    .hook-repo-row {
      flex-direction: column;
      align-items: stretch;
    }
    .hook-repo-row .details {
      flex-basis: auto;
    }
    .add {
      flex-direction: column;
    }
    .add :global(.kit-text-input) {
      flex: none;
    }
  }
</style>
