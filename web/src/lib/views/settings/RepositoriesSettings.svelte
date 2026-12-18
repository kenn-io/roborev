<script lang="ts">
  import {
    Button,
    Modal,
    Notice,
    SearchInput,
    SelectDropdown,
    SettingsSection,
    TextInput,
    Toggle,
  } from "@kenn-io/kit-ui";
  import { Effect } from "effect";
  import { onDestroy } from "svelte";
  import { SvelteSet } from "svelte/reactivity";

  import { executeRoborevRequest, RoborevHTTPError } from "../../api/client";
  import type {
    WebRepositories,
    WebRepository,
  } from "../../api/generated/models";
  import {
    addWebRepository,
    getWebRepositories,
    removeWebRepository,
    setWebRepositoryPaused,
  } from "../../api/generated/web-ui/web-ui";
  import { getAppRuntime } from "../../runtime/context";

  let { editable }: { editable: boolean } = $props();

  const runtime = getAppRuntime();
  let repositories = $state<WebRepository[] | null>(null);
  let filter = $state("");
  let query = $derived(filter.trim().toLowerCase());
  let selected = $state<Record<string, string>>({});
  let tracked = $derived(
    (repositories ?? []).filter((repo) => repo.review_origin),
  );
  let origins = $derived(
    Map.groupBy(
      tracked.filter((repo) =>
        [repo.name, repo.review_origin, repo.root_path].some((value) =>
          value?.toLowerCase().includes(query),
        ),
      ),
      (repo) => repo.review_origin!,
    ),
  );
  let loadError = $state(false);
  let path = $state("");
  let adding = $state(false);
  let addError = $state<string | null>(null);
  // The daemon's Git-missing message names the download URL for the CLI; the
  // page shows it as a link on "install Git" instead.
  const gitDownload = /install Git from (https:\/\/git-scm\.com\/downloads)/;
  let addParts = $derived(addError === null ? [] : addError.split(gitDownload));
  // In-flight requests and inline errors, keyed by root_path.
  let pending = $state<Record<string, boolean>>({});
  let rowPending = $derived(Object.keys(pending).length > 0);
  let rowErrors = $state<Record<string, string>>({});
  let removing = $state<WebRepository | null>(null);
  // Remounts the switches after a failed change so they show the saved state.
  let resets = $state(0);
  let revision = 0;
  const requests = new SvelteSet<ReturnType<typeof runtime.runCommand>>();

  function run(
    operation: string,
    action: (signal: AbortSignal) => Promise<WebRepositories>,
    fallback: string,
    onError: (message: string) => void,
    onDone: () => void,
    onSuccess: () => void = () => {},
    applyResult: (result: WebRepositories) => void = (result) => {
      repositories = result.repositories;
    },
  ): void {
    const request = runtime.runCommand(
      executeRoborevRequest(operation, action).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            applyResult(result);
            onSuccess();
          }),
        ),
        Effect.ensuring(
          Effect.sync(() => {
            requests.delete(request);
            onDone();
          }),
        ),
      ),
      {
        operation,
        safeContext: {},
        onFailure: (error) => {
          onError(
            error instanceof RoborevHTTPError && error.detail
              ? error.detail
              : fallback,
          );
        },
      },
    );
    requests.add(request);
  }

  function load(): void {
    loadError = false;
    const loadedRevision = revision;
    run(
      "load repositories",
      (signal) => getWebRepositories({ signal }),
      "",
      () => {
        if (revision === loadedRevision) loadError = true;
      },
      () => {},
      () => {},
      (result) => {
        if (revision === loadedRevision) repositories = result.repositories;
      },
    );
  }

  function add(): void {
    const value = path.trim();
    if (!editable || adding || rowPending || value === "") return;
    adding = true;
    addError = null;
    run(
      "add repository",
      (signal) => addWebRepository({ path: value }, { signal }),
      "Could not add the repository.",
      (message) => (addError = message),
      () => (adding = false),
      () => {
        revision++;
        path = "";
        filter = "";
      },
    );
  }

  function rowRequest(
    repo: WebRepository,
    operation: string,
    action: (signal: AbortSignal) => Promise<WebRepositories>,
    fallback: string,
  ): void {
    const key = repo.root_path;
    pending[key] = true;
    delete rowErrors[key];
    run(
      operation,
      action,
      fallback,
      (message) => {
        rowErrors[key] = message;
        resets++;
      },
      () => delete pending[key],
      () => {},
      (result) => {
        revision++;
        const updated = result.repositories.find(
          (item) => item.root_path === key,
        );
        repositories = (repositories ?? []).flatMap((item) =>
          item.root_path === key ? (updated ? [updated] : []) : [item],
        );
      },
    );
  }

  function setPaused(repo: WebRepository, paused: boolean): void {
    rowRequest(
      repo,
      "update repository",
      (signal) =>
        setWebRepositoryPaused(
          { root_path: repo.root_path, paused },
          { signal },
        ),
      paused ? "Could not pause reviews." : "Could not resume reviews.",
    );
  }

  function remove(repo: WebRepository): void {
    removing = null;
    rowRequest(
      repo,
      "remove repository",
      (signal) =>
        removeWebRepository({ root_path: repo.root_path }, { signal }),
      "Could not remove the repository.",
    );
  }

  load();

  onDestroy(() => {
    for (const request of requests) request.interrupt();
  });
</script>

<SettingsSection
  title="Repositories"
  description="Manage automatic commit reviews by origin. Pause and Remove apply to the selected checkout."
>
  <SearchInput
    bind:value={filter}
    ariaLabel="Filter repositories"
    placeholder="Filter by name, origin, or checkout path"
    block
  />
  <form
    class="add"
    onsubmit={(event) => {
      event.preventDefault();
      add();
    }}
  >
    <TextInput
      class="add__input"
      ariaLabel="Checkout path"
      placeholder="/path/to/checkout"
      value={path}
      disabled={!editable || adding}
      block
      oninput={(value) => (path = value)}
    />
    <Button
      label="Add repository"
      surface="solid"
      tone="info"
      type="submit"
      busy={adding}
      disabled={!editable || adding || rowPending || path.trim() === ""}
    />
  </form>
  {#if addError}
    <Notice tone="error" variant="inline">
      <p class="notice-line">
        {#each addParts as part, i (i)}
          {#if i % 2 === 1}
            <a href={part} target="_blank" rel="noopener">install Git</a>
          {:else}
            {part}
          {/if}
        {/each}
      </p>
    </Notice>
  {/if}

  {#if repositories === null}
    {#if loadError}
      <Notice
        tone="error"
        variant="inline"
        message="Could not load repositories."
        actionLabel="Retry"
        onaction={load}
      />
    {:else}
      <span class="hint" role="status">Loading repositories…</span>
    {/if}
  {:else if tracked.length === 0}
    <span class="hint">No repositories yet.</span>
  {:else if origins.size === 0}
    <span class="hint" role="status">No matching repositories.</span>
  {:else}
    <p class="hint" id="pause-reviews-hint">
      Pausing skips automatic reviews of new commits. Commits waiting in a batch
      when you resume are reviewed with that batch. Scheduled analysis, goal
      reviews, and manual reviews continue.
    </p>
    <ul class="list">
      {#each origins as [origin, checkouts] (origin)}
        {@const repo =
          checkouts.find((item) => item.root_path === selected[origin]) ??
          checkouts.find((item) => item.post_commit_hook) ??
          checkouts[0]}
        {@const busy = pending[repo.root_path] === true}
        {@const rowError = rowErrors[repo.root_path]}
        {@const missingHook = !repo.paused && !repo.post_commit_hook}
        <li class="repository">
          <div class="row">
            <div class="details">
              <span class="name">{repo.name}</span>
              {#if origin !== repo.root_path}
                <span class="path">{origin}</span>
              {/if}
              {#if checkouts.length > 1}
                <SelectDropdown
                  title={`Checkout for ${origin}`}
                  value={repo.root_path}
                  options={checkouts.map(({ root_path }) => ({
                    label: root_path,
                    value: root_path,
                  }))}
                  onchange={(value) => (selected[origin] = value)}
                />
              {:else}
                <span class="path">{repo.root_path}</span>
              {/if}
            </div>
            <div class="actions">
              {#key `${repo.root_path}:${resets}`}
                <Toggle
                  label="Pause reviews"
                  ariaLabel={`Pause reviews in ${repo.name}`}
                  ariaDescribedby="pause-reviews-hint"
                  checked={repo.paused}
                  disabled={!editable || busy || adding}
                  onchange={(paused) => setPaused(repo, paused)}
                />
              {/key}
              <Button
                label="Remove"
                ariaLabel={`Remove ${repo.name}`}
                disabled={!editable || busy || adding}
                onclick={() => (removing = repo)}
              />
            </div>
          </div>
          {#if rowError || missingHook}
            <Notice
              tone={rowError ? "error" : "warning"}
              variant="inline"
              live={Boolean(rowError)}
            >
              {#if rowError}
                <p class="notice-line">{rowError}</p>
              {/if}
              {#if missingHook}
                <p class="notice-line">
                  Reviews are off: the hook is missing. Run roborev init in this
                  folder. A hook manager such as Husky can remove it during npm
                  install.
                </p>
              {/if}
            </Notice>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
</SettingsSection>

{#if removing}
  {@const repo = removing}
  <Modal title={`Remove ${repo.name}?`} onclose={() => (removing = null)}>
    <p class="path">{repo.root_path}</p>
    <p class="confirm">
      This stops future automatic reviews of new commits, scheduled analysis,
      and goal reviews. Queued work may still finish. Manual reviews and CI
      polling remain available. Past reviews stay in Reviews. Your files and
      commits don't change.
    </p>
    {#snippet footer()}
      <Button label="Cancel" onclick={() => (removing = null)} />
      <Button
        label="Remove"
        tone="danger"
        surface="solid"
        onclick={() => remove(repo)}
      />
    {/snippet}
  </Modal>
{/if}

<style>
  .add {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    margin: 0;
  }

  .add :global(.add__input input) {
    font-family: var(--font-mono);
  }

  .list {
    display: flex;
    flex-direction: column;
    gap: var(--space-4);
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .repository {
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

  .actions {
    display: flex;
    flex-shrink: 0;
    align-items: center;
    gap: var(--space-6);
  }

  .notice-line {
    margin: 0;
  }

  .hint {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    line-height: 1.45;
  }

  .confirm {
    margin: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    line-height: 1.5;
  }

  @media (max-width: 640px) {
    .add,
    .row {
      flex-direction: column;
      align-items: stretch;
      gap: var(--space-3);
    }

    .actions {
      justify-content: space-between;
    }
  }
</style>
