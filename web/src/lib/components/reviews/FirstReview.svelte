<script lang="ts">
  import {
    Button,
    CopyButton,
    CopyCommand,
    Notice,
    TextInput,
  } from "@kenn-io/kit-ui";
  import CheckIcon from "@lucide/svelte/icons/check";
  import FolderIcon from "@lucide/svelte/icons/folder";
  import PlusIcon from "@lucide/svelte/icons/plus";
  import { Effect } from "effect";
  import { onDestroy } from "svelte";
  import { SvelteMap, SvelteSet } from "svelte/reactivity";
  import { appPath } from "../../base-path";
  import { executeRoborevRequest, RoborevHTTPError } from "../../api/client";
  import { isTransientFailure } from "../../api/retry-policy";
  import type { WebRepository } from "../../api/generated/models";
  import {
    addWebRepository,
    getWebRepositories,
    reviewWebRepository,
    setWebRepositoryPaused,
  } from "../../api/generated/web-ui/web-ui";
  import { getAppRuntime } from "../../runtime/context";
  import { getReviewStores } from "../../stores/context";
  import { withPath } from "../../utils/with-path";
  import type { RepositoryReviewFailure } from "../../stores/roborev/jobs.svelte";
  import CodeText from "./CodeText.svelte";

  const SETUP_POLL_INTERVAL_MS = 5_000;
  const restartCommand = "roborev daemon restart";
  const setupPrompt =
    "Read https://roborev.io/docs/agent-setup.md and follow it to set up roborev in this repository.";

  function shellQuote(value: string, anchor = true): string {
    if (value === "~") return value;
    if (value.startsWith("~/")) return `~/${shellQuote(value.slice(2), false)}`;
    // Anchor a relative folder so cd neither reads it as an option, such as
    // `cd -`, nor looks it up through CDPATH.
    if (anchor && !/^(?:[/\\]|[A-Za-z]:|\.\/)/.test(value)) {
      return shellQuote(`./${value}`);
    }
    if (/^[A-Za-z0-9_./:-]+$/.test(value)) return value;
    return `'${value.replace(/'/g, "'\\''")}'`;
  }

  // PowerShell treats typographic single quotes like ASCII ones, so double
  // all of them inside the single-quoted literal.
  function windowsInitCommand(rootPath: string): string {
    const quoted = rootPath.replace(/['‘’‚‛]/g, "$&$&");
    return `Set-Location -LiteralPath '${quoted}'; if ($?) { roborev init }`;
  }

  type InitCommand = { label?: string; command: string };

  // Windows folders get both shells, since Git Bash users run the POSIX form.
  // A typed folder could be on either system, so it gets both too, even when
  // it starts with `/`, which PowerShell reads as the current drive's root.
  function repoInitCommands(rootPath: string, typed = false): InitCommand[] {
    const posix = `cd ${shellQuote(rootPath)} && roborev init`;
    const windows = /^(?:[A-Za-z]:[\\/]|[\\/]{2}[^\\/])/.test(rootPath);
    if (!typed && !windows && rootPath.startsWith("/")) {
      return [{ command: posix }];
    }
    return [
      { label: "PowerShell", command: windowsInitCommand(rootPath) },
      { label: windows ? "Git Bash" : "macOS / Linux", command: posix },
    ];
  }

  const placeholderInitCommands: InitCommand[] = [
    { label: "PowerShell", command: windowsInitCommand("C:\\path\\to\\repo") },
    { label: "macOS / Linux", command: "cd /path/to/repo && roborev init" },
  ];

  // A daemon-side failure, an expired session, a timeout, a rate limit, a
  // dropped connection, or a hook the user repairs can clear, so those get
  // Retry; anything else needs a change first.
  const retryStatuses = new Set([401, 408, 409, 429]);
  function failure(
    cause: unknown,
    fallback: string,
    retry: () => void,
  ): RepositoryReviewFailure {
    const http = cause instanceof RoborevHTTPError ? cause : undefined;
    const retryable =
      (http && (retryStatuses.has(http.status) || http.status >= 500)) ||
      isTransientFailure(cause);
    return {
      message: http?.detail || fallback,
      retry: retryable ? retry : undefined,
    };
  }

  function repoSubtitle(repo: WebRepository): string {
    if (repo.head_sha) {
      return repo.head_subject
        ? `${repo.head_sha.slice(0, 7)} ${repo.head_subject}`
        : repo.head_sha.slice(0, 7);
    }
    return repo.root_path;
  }

  const stores = getReviewStores();
  const runtime = getAppRuntime();
  let repositories = $state<WebRepository[] | null>(null);
  let loadError = $state(false);
  let path = $state("");
  let genericFolder = $state("");
  let adding = $state(false);
  let addError = $state<RepositoryReviewFailure | null>(null);
  let addErrorPath = "";
  let checkingAgent = $state(false);
  let request: ReturnType<typeof runtime.runCommand> | undefined;
  let addRequest: ReturnType<typeof runtime.runCommand> | undefined;
  const rowRequests = new SvelteSet<ReturnType<typeof runtime.runCommand>>();
  const installingHooks = new SvelteSet<string>();
  const resumingRepos = new SvelteSet<string>();
  const hookErrors = new SvelteMap<string, RepositoryReviewFailure>();
  const resumeErrors = new SvelteMap<string, RepositoryReviewFailure>();
  // A folder field naming a failed repository, however its slashes, trailing
  // separator, or Windows drive case are typed, would repeat that row's command.
  const samePath = (path: string) => {
    const slashed = path.replace(/\\/g, "/").replace(/(?<=.)\/+$/, "");
    return /^[A-Za-z]:\/|^\/\//.test(slashed) ? slashed.toLowerCase() : slashed;
  };
  const genericInitCommands = $derived(
    genericFolder.length === 0
      ? placeholderInitCommands
      : repoInitCommands(genericFolder, true),
  );
  const local = $derived(stores.getCapabilities().rerunJob);
  const manualNoAgent = $derived(
    stores.roborevDaemon?.getReviewAgentsAvailable() === false,
  );
  const automaticNoAgent = $derived(
    stores.roborevDaemon?.getAutomaticReviewAgentsAvailable() === false,
  );
  // Set when a signed-out agent is what keeps automatic reviews from running.
  const signIn = $derived(
    stores.roborevDaemon?.getAutomaticReviewAgentSignIn() ?? "",
  );
  // Agent availability defaults to true until the daemon first reports
  // status, so wait for that report before showing a step as done.
  const statusKnown = $derived(
    stores.roborevDaemon?.getWasEverAvailable() ?? true,
  );
  // A failed hook install can still write post-commit, so a repository whose
  // install failed counts as missing its hook, keeping its error and Retry in
  // view and setup unfinished. The error stays through Retry, hidden while it
  // runs, so the repository keeps counting as missing.
  const reviewing = $derived(
    repositories?.filter(
      (repo) =>
        !repo.paused &&
        repo.post_commit_hook &&
        !hookErrors.has(repo.root_path),
    ) ?? [],
  );
  const missingHook = $derived(
    repositories?.filter(
      (repo) =>
        !repo.paused &&
        (!repo.post_commit_hook || hookErrors.has(repo.root_path)),
    ) ?? [],
  );
  // The failed repository the folder field names, whose row shows its command.
  const folderFailedRepo = $derived(
    genericFolder.length === 0
      ? undefined
      : missingHook.find(
          (repo) =>
            hookErrors.has(repo.root_path) &&
            samePath(repo.root_path) === samePath(genericFolder),
        ),
  );
  // Rows with a failed install already show their own command.
  const uncommandedHook = $derived(
    missingHook.filter((repo) => !hookErrors.has(repo.root_path)),
  );
  // A Resume whose answer was lost keeps its row, error, and Retry even after
  // a refresh shows the repository resumed.
  const paused = $derived(
    repositories?.filter(
      (repo) => repo.paused || resumeErrors.has(repo.root_path),
    ) ?? [],
  );
  // A commit starts a review only when an automatic review agent can run and
  // some unpaused repository has an active post-commit hook.
  const ready = $derived(!automaticNoAgent && reviewing.length > 0);
  // Every registered repository is paused, while an automatic review agent is
  // already ready; show a paused state rather than first-run setup.
  const allPaused = $derived(
    !automaticNoAgent &&
      repositories !== null &&
      repositories.length > 0 &&
      reviewing.length === 0 &&
      missingHook.length === 0,
  );
  // Setup's lists show while nothing reviews yet, and stay while one of their
  // rows has an error, so another repository's success doesn't hide it.
  const showMissingHook = $derived(
    missingHook.length > 0 &&
      (reviewing.length === 0 ||
        missingHook.some((repo) => hookErrors.has(repo.root_path))),
  );
  const showPaused = $derived(
    paused.length > 0 &&
      ((reviewing.length === 0 && missingHook.length === 0) ||
        paused.some((repo) => resumeErrors.has(repo.root_path))),
  );
  const addFormShown = $derived(
    local && !ready && !allPaused && repositories?.length === 0,
  );
  // A listed repository removes the add form, so an add error moves above the
  // heading and stays until Retry succeeds.
  const strandedAddError = $derived(
    addError && !addFormShown
      ? { ...addError, message: withPath(addErrorPath, addError.message) }
      : null,
  );
  // Each repository's own failure, kept in the jobs store because this view
  // unmounts once a queued review fills the list.
  const reviewErrors = stores.roborevJobs.repositoryReviewFailures;
  let destroyed = false;

  // Retry and Review latest commit resend the request ID of an unanswered
  // request, so a review the daemon queued before its answer was lost isn't
  // queued twice. Success, a refusal, or Dismiss drops the ID.
  function review(rootPath: string): void {
    if (!stores.roborevJobs.beginRepositoryReview(rootPath)) return;
    const id =
      reviewErrors.get(rootPath)?.requestID ?? globalThis.crypto.randomUUID();
    reviewErrors.delete(rootPath);
    runtime.runCommand(
      executeRoborevRequest("review latest commit", () =>
        reviewWebRepository({ root_path: rootPath, request_id: id }),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            if (result.queued) stores.roborevJobs?.loadJobs();
            else reviewErrors.set(rootPath, { message: result.reason });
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
        onFailure: (cause) => {
          const error = failure(cause, "Could not start the review.", () =>
            review(rootPath),
          );
          if (!error.retry) {
            reviewErrors.set(rootPath, error);
            return;
          }
          // Without the daemon's answer, the review may have been queued.
          const detail =
            cause instanceof RoborevHTTPError ? cause.detail : undefined;
          reviewErrors.set(rootPath, {
            ...error,
            message: detail || "Could not confirm the review started.",
            requestID: id,
          });
        },
      },
    );
  }

  function load(opts: { silent?: boolean } = {}): void {
    if (!opts.silent) loadError = false;
    request?.interrupt();
    request = runtime.runCommand(
      executeRoborevRequest("load repositories", (signal) =>
        getWebRepositories({ signal }),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            repositories = result.repositories;
            loadError = false;
          }),
        ),
        Effect.ensuring(
          Effect.sync(() => {
            checkingAgent = false;
          }),
        ),
      ),
      {
        operation: "load repositories",
        safeContext: {},
        onFailure: () => {
          // A failed refresh keeps any already-loaded list; only a page with
          // nothing to show reports the error.
          if (repositories === null) loadError = true;
        },
      },
    );
  }

  function refreshExternalState(): void {
    if (
      destroyed ||
      adding ||
      installingHooks.size > 0 ||
      resumingRepos.size > 0
    ) {
      return;
    }
    load({ silent: repositories !== null });
    stores.roborevDaemon?.loadStatus();
  }

  function checkAgain(): void {
    checkingAgent = true;
    stores.roborevDaemon?.loadStatus();
    load({ silent: repositories !== null });
  }

  function add(value = path.trim()): void {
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
        onFailure: (cause) => {
          addErrorPath = value;
          addError = failure(cause, "Could not add the repository.", () =>
            add(value),
          );
        },
      },
    );
  }

  function installHook(rootPath: string): void {
    if (installingHooks.has(rootPath) || adding) return;
    installingHooks.add(rootPath);
    const req = runtime.runCommand(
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
            rowRequests.delete(req);
          }),
        ),
      ),
      {
        operation: "install post-commit hook",
        safeContext: {},
        onFailure: (cause) => {
          hookErrors.set(
            rootPath,
            failure(cause, "Could not install the post-commit hook.", () =>
              installHook(rootPath),
            ),
          );
        },
      },
    );
    rowRequests.add(req);
  }

  function resumeRepository(rootPath: string): void {
    if (resumingRepos.has(rootPath) || adding) return;
    resumingRepos.add(rootPath);
    resumeErrors.delete(rootPath);
    const req = runtime.runCommand(
      executeRoborevRequest("resume repository", (signal) =>
        setWebRepositoryPaused(
          { root_path: rootPath, paused: false },
          { signal },
        ),
      ).pipe(
        Effect.tap((result) =>
          Effect.sync(() => {
            repositories = result.repositories;
            resumeErrors.delete(rootPath);
            load();
            stores.roborevDaemon?.loadStatus();
          }),
        ),
        Effect.ensuring(
          Effect.sync(() => {
            resumingRepos.delete(rootPath);
            rowRequests.delete(req);
          }),
        ),
      ),
      {
        operation: "resume repository",
        safeContext: {},
        onFailure: (cause) => {
          resumeErrors.set(
            rootPath,
            failure(cause, "Could not resume reviews.", () =>
              resumeRepository(rootPath),
            ),
          );
        },
      },
    );
    rowRequests.add(req);
  }

  // While setup is incomplete or paused, setup often happens outside the
  // browser (terminal or coding agent). Poll periodically and refetch on focus
  // so the page updates without a manual reload.
  $effect(() => {
    if (ready || repositories === null || !statusKnown) return;
    const onFocus = () => refreshExternalState();
    const onVisibilityChange = () => {
      if (document.visibilityState === "visible") refreshExternalState();
    };
    const timer = setInterval(() => {
      if (document.visibilityState !== "hidden") refreshExternalState();
    }, SETUP_POLL_INTERVAL_MS);
    window.addEventListener("focus", onFocus);
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => {
      clearInterval(timer);
      window.removeEventListener("focus", onFocus);
      document.removeEventListener("visibilitychange", onVisibilityChange);
    };
  });

  load();
  onDestroy(() => {
    destroyed = true;
    request?.interrupt();
    addRequest?.interrupt();
    for (const req of rowRequests) req.interrupt();
  });
</script>

{#snippet actionNotice(error: RepositoryReviewFailure)}
  <Notice
    tone="error"
    variant="inline"
    message={error.message}
    actionLabel="Retry"
    onaction={error.retry}
  />
{/snippet}

{#snippet strandedAdd()}
  {#if strandedAddError}
    {@render actionNotice(strandedAddError)}
  {/if}
{/snippet}

{#snippet genericInit()}
  <TextInput
    ariaLabel="Repository folder"
    placeholder="Repository folder"
    value={genericFolder}
    oninput={(value) => (genericFolder = value)}
  />
  {#if folderFailedRepo}
    <p class="hint">{folderFailedRepo.name}'s command is above.</p>
  {:else}
    {@render initCommands(genericInitCommands, "Copy command")}
  {/if}
{/snippet}

{#snippet initCommands(options: InitCommand[], ariaLabel: string)}
  {#each options as option (option.command)}
    <div class="shell-command">
      {#if option.label}<span class="hint">{option.label}</span>{/if}
      <span class="command"
        ><code>{option.command}</code><CopyButton
          text={option.command}
          ariaLabel={option.label
            ? `${ariaLabel} (${option.label})`
            : ariaLabel}
          title="Copy command"
        /></span
      >
    </div>
  {/each}
{/snippet}

<div class="first-review">
  <!-- A failed review start keeps its error and Retry whichever state the
       page moves to, until Retry clears it. -->
  {#each [...reviewErrors] as [rootPath, error] (rootPath)}
    {@render actionNotice({
      ...error,
      message: withPath(rootPath, error.message),
    })}
  {/each}
  {#if loadError}
    <Notice
      tone="error"
      variant="inline"
      message="Could not load repositories."
      actionLabel="Retry"
      onaction={() => load()}
    />
  {:else if repositories === null || !statusKnown}
    <div class="loading" role="status">Loading...</div>
  {:else if ready}
    {@render strandedAdd()}
    <h2>No reviews yet</h2>
    <p class="description">
      {#if manualNoAgent}New commits are reviewed as you make them. Manual
        reviews can't run with the current agent settings.{:else}New commits are
        reviewed as you make them.{/if}
    </p>
    <ul class="repositories">
      {#each repositories as repo (repo.root_path)}
        {@const busy = stores.roborevJobs.isRepositoryReviewPending(
          repo.root_path,
        )}
        {@const installing = installingHooks.has(repo.root_path)}
        {@const resuming = resumingRepos.has(repo.root_path)}
        {@const rowError =
          (installing ? undefined : hookErrors.get(repo.root_path)) ??
          resumeErrors.get(repo.root_path)}
        {@const subtitle = repoSubtitle(repo)}
        <li class="repo-item">
          <div class="row">
            <FolderIcon size={18} aria-hidden="true" />
            <div class="details">
              <div class="name-line">
                <span class="name">{repo.name}</span>
                {#if repo.paused}
                  <span class="badge warning">Paused</span>
                {:else if !repo.post_commit_hook}
                  <span class="badge warning">Hook missing</span>
                {/if}
              </div>
              <span class="path" title={subtitle}>{subtitle}</span>
            </div>
            {#if local}
              <div class="row-actions">
                {#if repo.paused}
                  <Button
                    size="sm"
                    tone="neutral"
                    surface="outline"
                    label={resuming ? "Resuming..." : "Resume"}
                    busy={resuming}
                    disabled={resuming || adding}
                    onclick={() => resumeRepository(repo.root_path)}
                  />
                {:else if !repo.post_commit_hook}
                  <Button
                    size="sm"
                    tone="neutral"
                    surface="outline"
                    label={installing ? "Installing..." : "Install hook"}
                    busy={installing}
                    disabled={installing || adding}
                    onclick={() => installHook(repo.root_path)}
                  />
                {/if}
                {#if !manualNoAgent}
                  <Button
                    size="sm"
                    tone={repositories.length === 1 ? "info" : "neutral"}
                    surface={repositories.length === 1 ? "solid" : "outline"}
                    label={busy ? "Starting..." : "Review latest commit"}
                    disabled={busy}
                    onclick={() => review(repo.root_path)}
                  />
                {/if}
              </div>
            {/if}
          </div>
          {#if rowError}
            <div class="row-feedback">
              {@render actionNotice(rowError)}
              {#if hookErrors.has(repo.root_path)}
                {@render initCommands(
                  repoInitCommands(repo.root_path),
                  `Copy init command for ${repo.name}`,
                )}
              {/if}
            </div>
          {/if}
        </li>
      {/each}
      {#if local}
        <li class="repo-item">
          <a class="add-row" href={appPath("/settings#repositories")}>
            <PlusIcon size={16} aria-hidden="true" />
            <span>Add a repository</span>
          </a>
        </li>
      {/if}
    </ul>
    {#if !local && !manualNoAgent}
      <p class="description">
        To review the latest commit, run this in the repository on the computer
        hosting this page:
      </p>
      <CopyCommand class="review-command" command="roborev review" />
    {/if}
    <nav class="docs" aria-label="Documentation">
      <a
        href="https://roborev.io/docs/quickstart/"
        target="_blank"
        rel="noopener">Quick start <span aria-hidden="true">↗</span></a
      >
    </nav>
  {:else if allPaused}
    {@render strandedAdd()}
    <h2>Reviews paused</h2>
    <p class="description">
      {#if local}Automatic reviews are paused in every repository.{:else}Automatic
        reviews are paused in every repository. Resume one on the computer
        hosting this page.{/if}
    </p>
    <ul class="repositories">
      {#each repositories as repo (repo.root_path)}
        {@const resuming = resumingRepos.has(repo.root_path)}
        {@const resumeError = resumeErrors.get(repo.root_path)}
        {@const subtitle = repoSubtitle(repo)}
        <li class="repo-item">
          <div class="row">
            <FolderIcon size={18} aria-hidden="true" />
            <div class="details">
              <span class="name">{repo.name}</span>
              <span class="path" title={subtitle}>{subtitle}</span>
            </div>
            {#if local && repo.paused}
              <Button
                size="sm"
                tone={repositories.length === 1 ? "info" : "neutral"}
                surface={repositories.length === 1 ? "solid" : "outline"}
                label={resuming ? "Resuming..." : "Resume"}
                busy={resuming}
                disabled={resuming || adding}
                onclick={() => resumeRepository(repo.root_path)}
              />
            {/if}
          </div>
          {#if resumeError}
            <div class="row-feedback">
              {@render actionNotice(resumeError)}
            </div>
          {/if}
        </li>
      {/each}
    </ul>
    <nav class="docs" aria-label="Documentation">
      <a
        href="https://roborev.io/docs/quickstart/"
        target="_blank"
        rel="noopener">Quick start <span aria-hidden="true">↗</span></a
      >
    </nav>
  {:else}
    {@render strandedAdd()}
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
            {#if automaticNoAgent}
              <span class="state warning"
                >{signIn
                  ? "Sign-in needed"
                  : manualNoAgent
                    ? "No review agent"
                    : "Unavailable"}</span
              >
            {/if}
          </div>
          {#if automaticNoAgent}
            {#if signIn}
              <p class="hint"><CodeText text={signIn} /></p>
              <p class="subhint">
                This warning clears the next time the agent runs successfully,
                such as on the next commit's review.
              </p>
              <div class="links">
                <a href={appPath("/settings#agents")}>Agent settings</a>
              </div>
            {:else if manualNoAgent}
              <p class="hint">
                Install one, then sign in to it once in a terminal.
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
                <a
                  href="https://roborev.io/docs/agents/"
                  target="_blank"
                  rel="noopener"
                  >Supported agents <span aria-hidden="true">↗</span></a
                >
                <a href={appPath("/settings#agents")}>Agent settings</a>
              </div>
              <div class="agent-refresh">
                <span class="subhint">After installing, click Check again.</span
                >
                <div class="command-row">
                  <Button
                    size="sm"
                    tone="neutral"
                    surface="outline"
                    label={checkingAgent ? "Checking..." : "Check again"}
                    busy={checkingAgent}
                    disabled={checkingAgent}
                    onclick={checkAgain}
                  />
                </div>
              </div>
            {:else}
              <p class="hint">
                Automatic reviews can't run with the current agent settings.
              </p>
              <div class="command-row">
                <a href={appPath("/settings#agents")}>Agent settings</a>
                <Button
                  size="sm"
                  tone="neutral"
                  surface="outline"
                  label={checkingAgent ? "Checking..." : "Check again"}
                  busy={checkingAgent}
                  disabled={checkingAgent}
                  onclick={checkAgain}
                />
              </div>
            {/if}
            <details>
              <summary>Still not working?</summary>
              {#if manualNoAgent && !signIn}
                <p>
                  If Check again still shows no agent, restart RoboRev from a
                  terminal where the agent runs:
                </p>
                <div class="command-row">
                  <span class="command"
                    ><code>{restartCommand}</code><CopyButton
                      text={restartCommand}
                      ariaLabel="Copy restart command"
                      title="Copy command"
                    /></span
                  >
                </div>
              {/if}
              <p>
                To make Claude Code the global default, run
                <code>roborev config set review_agent claude-code --global</code
                >. For other agent settings, run <code>roborev doctor</code> on the
                computer hosting this page.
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
                missing{:else if repositories.length > 0}Paused{:else}None added{/if}</span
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
                  oninput={(value) => ((path = value), (addError = null))}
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
                {@render actionNotice(addError)}
              {/if}
            {/if}
            <p class="hint">
              {local
                ? "Or run:"
                : "Run this on the computer hosting this page:"}
            </p>
            {@render genericInit()}
          {:else}
            {#if showMissingHook}
              <ul class="inline-repos">
                {#each missingHook as repo (repo.root_path)}
                  {@const installing = installingHooks.has(repo.root_path)}
                  {@const hookError = installing
                    ? undefined
                    : hookErrors.get(repo.root_path)}
                  {@const cmds = repoInitCommands(repo.root_path)}
                  <li class="inline-repo">
                    <div class="inline-repo-row">
                      <div class="details">
                        <span class="name">{repo.name}</span>
                        <span class="path" title={repo.root_path}
                          >{repo.root_path}</span
                        >
                      </div>
                      {#if local}
                        <Button
                          size="sm"
                          tone="neutral"
                          surface="outline"
                          label={installing ? "Installing..." : "Install hook"}
                          busy={installing}
                          disabled={installing || adding}
                          onclick={() => installHook(repo.root_path)}
                        />
                      {/if}
                    </div>
                    {#if hookError}
                      {@render actionNotice(hookError)}
                    {/if}
                    {#if hookErrors.has(repo.root_path) || !local}
                      {@render initCommands(
                        cmds,
                        `Copy init command for ${repo.name}`,
                      )}
                    {/if}
                  </li>
                {/each}
              </ul>
              {#if local}
                {#if uncommandedHook.length > 0}
                  <p class="hint">Or run in the repository:</p>
                {/if}
                {#if uncommandedHook.length === 1}
                  {@render initCommands(
                    repoInitCommands(uncommandedHook[0].root_path),
                    "Copy command",
                  )}
                {:else if uncommandedHook.length > 1}
                  {@render genericInit()}
                {/if}
              {:else}
                <p class="hint">
                  Run the command above on the computer hosting this page.
                </p>
              {/if}
            {/if}
            {#if showPaused}
              {#if local}
                <ul class="inline-repos">
                  {#each paused as repo (repo.root_path)}
                    {@const resuming = resumingRepos.has(repo.root_path)}
                    {@const resumeError = resumeErrors.get(repo.root_path)}
                    <li class="inline-repo">
                      <div class="inline-repo-row">
                        <div class="details">
                          <span class="name">{repo.name}</span>
                          <span class="path" title={repo.root_path}
                            >{repo.root_path}</span
                          >
                        </div>
                        {#if repo.paused}
                          <Button
                            size="sm"
                            tone="neutral"
                            surface="outline"
                            label={resuming ? "Resuming..." : "Resume"}
                            busy={resuming}
                            disabled={resuming || adding}
                            onclick={() => resumeRepository(repo.root_path)}
                          />
                        {/if}
                      </div>
                      {#if resumeError}
                        {@render actionNotice(resumeError)}
                      {/if}
                    </li>
                  {/each}
                </ul>
              {:else}
                <p class="hint">
                  Reviews are paused in every repository. Resume one in
                  Roborev's settings on the computer hosting this page.
                </p>
              {/if}
            {/if}
          {/if}
        </div>
      </li>
    </ol>
    <div class="agent-prompt">
      <span class="hint">Or have your coding agent do it:</span>
      <span class="command prompt-command"
        ><code>{setupPrompt}</code><CopyButton
          text={setupPrompt}
          ariaLabel="Copy prompt"
          title="Copy prompt"
        /></span
      >
    </div>
    <nav class="docs" aria-label="Documentation">
      <a
        href="https://roborev.io/docs/quickstart/"
        target="_blank"
        rel="noopener">Quick start <span aria-hidden="true">↗</span></a
      >
    </nav>
  {/if}
</div>

<style>
  .first-review {
    width: min(760px, calc(100% - 2rem));
    margin: var(--space-8) auto;
    display: flex;
    flex-direction: column;
    gap: var(--space-5);
  }
  .loading {
    padding: var(--space-4);
    text-align: center;
    font-size: var(--font-size-sm);
    color: var(--text-muted);
  }
  h2,
  p {
    margin: 0;
  }
  h2 {
    color: var(--text-primary);
    font-size: var(--font-size-lg);
    font-weight: 500;
  }
  h2 + .description {
    margin-top: calc(var(--space-3) * -1);
  }
  .description,
  .hint,
  .subhint,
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
  .repo-item + .repo-item,
  .step + .step {
    border-top: 1px solid var(--border-muted);
  }
  .row,
  .step {
    display: flex;
    gap: var(--space-5);
    padding: var(--space-4) var(--space-5);
    color: var(--text-muted);
  }
  .row {
    align-items: center;
  }
  .row-actions {
    display: flex;
    flex-shrink: 0;
    align-items: center;
    gap: var(--space-3);
  }
  .row-feedback {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
    padding: 0 var(--space-5) var(--space-4);
  }
  .details {
    display: flex;
    flex: 1;
    flex-direction: column;
    min-width: 0;
    gap: var(--space-1);
  }
  .name-line {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    min-width: 0;
  }
  .name,
  .step-title {
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    font-weight: 500;
  }
  .path {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .badge {
    flex-shrink: 0;
    font-size: var(--font-size-xs);
    font-weight: 500;
    color: var(--text-muted);
  }
  .badge.warning {
    color: var(--accent-amber);
  }
  .add-row {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    padding: var(--space-4) var(--space-5);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }
  .add-row:hover {
    background: var(--bg-surface-hover);
    color: var(--text-primary);
    text-decoration: none;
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
    font-weight: 500;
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
    gap: var(--space-3);
  }
  .step-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-4);
    min-height: 22px;
  }
  .state {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    font-weight: 500;
    white-space: nowrap;
  }
  .state.warning {
    color: var(--accent-amber);
  }
  .links,
  .docs {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-2) var(--space-5);
    font-size: var(--font-size-sm);
  }
  .links a,
  .docs a {
    white-space: nowrap;
  }
  .agent-refresh {
    display: flex;
    flex-direction: column;
    gap: var(--space-2);
  }
  .command-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-3);
    font-size: var(--font-size-sm);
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
  .inline-repos {
    list-style: none;
    margin: 0;
    padding: 0;
  }
  .inline-repo {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
    padding: var(--space-3) 0;
    border-top: 1px solid var(--border-muted);
  }
  .inline-repo:first-child {
    padding-top: var(--space-1);
    border-top: 0;
  }
  .inline-repo-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-4);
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
  .first-review :global(.review-command) {
    font-size: var(--font-size-sm);
  }
  .agent-prompt,
  .shell-command {
    display: flex;
    flex-direction: column;
    gap: var(--space-2);
  }
  .prompt-command code {
    font-family: var(--font-sans);
    font-size: var(--font-size-sm);
    color: var(--text-secondary);
  }
  @media (max-width: 640px) {
    .row {
      flex-wrap: wrap;
    }
    .details {
      flex-basis: calc(100% - 40px);
    }
    .row-actions {
      width: 100%;
      flex-wrap: wrap;
    }
    .inline-repo-row {
      flex-direction: column;
      align-items: stretch;
    }
    .inline-repo-row .details {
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
