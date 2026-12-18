<script lang="ts">
  import { Button, Notice } from "@kenn-io/kit-ui";
  import { Effect } from "effect";
  import type { Snippet } from "svelte";
  import { executeRoborevRequest } from "../../api/client";
  import type {
    WebSettings,
    WebSettingsUpdate,
  } from "../../api/generated/models";
  import {
    getWebSettings,
    putWebSettings,
  } from "../../api/generated/web-ui/web-ui";
  import { getAppRuntime } from "../../runtime/context";
  import { getReviewStores } from "../../stores/context";

  interface Props {
    // The daemon's "<agent> isn't signed in. ..." instruction.
    signIn: string;
    // Read at click time, so it acts on what the page showed then.
    onswitched?: (agent: string) => void;
    actions?: Snippet;
  }
  let { signIn, onswitched, actions }: Props = $props();

  const runtime = getAppRuntime();
  const stores = getReviewStores();
  const signedOut = $derived(
    /^(codex|claude-code) isn't signed in\./.exec(signIn)?.[1] ?? "",
  );
  // The other agent of the pair, or "" when neither of them is signed out.
  const offered = $derived(
    signedOut === "" ? "" : signedOut === "codex" ? "claude-code" : "codex",
  );
  const rechecking = $derived(stores.roborevDaemon?.isRechecking() ?? false);
  // The instruction that the latest settings allow an offer for, so an older
  // instruction's answer shows nothing.
  let offeredFor = $state("");
  const show = $derived(offered !== "" && offeredFor === signIn);
  let switching = $state(false);
  let failed = $state(false);

  const readSettings = executeRoborevRequest(
    "load Roborev settings",
    (signal) => getWebSettings({ signal }),
  );

  // Settings also take claude-code's alias.
  function agentName(name: string): string {
    return name === "claude" ? "claude-code" : name;
  }

  // The agent the global settings give reviews. Per-repository settings don't
  // count, since a switch doesn't change them.
  function currentAgent(settings: WebSettings): string {
    return agentName(
      settings.review.agent || settings.default_agent || "codex",
    );
  }

  // Whether the settings let `agent` stand in for `from`, which is still signed
  // out. A reasoning level that names `from` would keep using it after a switch.
  function canOffer(
    settings: WebSettings,
    agent: string,
    from: string,
  ): boolean {
    return (
      settings.agents.some(
        (entry) =>
          entry.name === agent && entry.available && !entry.sign_in_needed,
      ) &&
      settings.agents.some(
        (entry) => entry.name === from && entry.sign_in_needed,
      ) &&
      !settings.overrides.some(
        ({ key, value }) =>
          key.startsWith("review_agent_") && agentName(value) === from,
      )
    );
  }

  $effect(() => {
    const at = signIn;
    const from = signedOut;
    const agent = offered;
    if (!agent || rechecking || !stores.getCapabilities().editSettings) return;
    const request = runtime.runCommand(
      readSettings.pipe(
        Effect.tap((settings) =>
          Effect.sync(() => {
            offeredFor =
              canOffer(settings, agent, from) && currentAgent(settings) === from
                ? at
                : "";
          }),
        ),
      ),
      {
        operation: "load Roborev settings",
        safeContext: {},
        onFailure: () => {},
      },
    );
    return () => request.interrupt();
  });

  // Makes the offered agent the Reviews default, if the settings as they are
  // now still allow it.
  function switchAgent(): void {
    switching = true;
    failed = false;
    const from = signedOut;
    const agent = offered;
    const then = onswitched;
    const switched = Effect.sync(() => then?.(agent));
    runtime.runCommand(
      readSettings.pipe(
        Effect.flatMap((settings) => {
          const current = currentAgent(settings);
          const allowed = canOffer(settings, agent, from);
          if (allowed && current === agent) return switched;
          if (!allowed || current !== from) {
            return Effect.sync(() => {
              offeredFor = "";
            });
          }
          const update: WebSettingsUpdate = {
            revision: settings.revision,
            fix: settings.fix,
            analysis: settings.analysis,
            backup: settings.backup,
            budget: settings.budget,
            max_workers: settings.max_workers,
            job_timeout_minutes: settings.job_timeout_minutes,
            prompt_retention_days: settings.prompt_retention_days,
            job_log_retention_days: settings.job_log_retention_days,
            review_guidelines: settings.review_guidelines,
            exclude_patterns: settings.exclude_patterns,
            review_min_severity: settings.review_min_severity,
            auto_close_passing_reviews: settings.auto_close_passing_reviews,
            // Review models don't carry over.
            review: { ...settings.review, agent, model: "" },
            overrides: settings.overrides.filter(
              ({ key }) => !key.startsWith("review_model_"),
            ),
          };
          return executeRoborevRequest("switch review agent", (signal) =>
            putWebSettings(update, { signal }),
          ).pipe(Effect.andThen(switched));
        }),
        Effect.ensuring(
          Effect.sync(() => {
            switching = false;
          }),
        ),
      ),
      {
        operation: "switch review agent",
        safeContext: {},
        onFailure: () => {
          failed = true;
        },
      },
    );
  }
</script>

{#if show}
  <p>
    {offered} is also installed. Reviewing with it makes it your default review agent
    and clears your review model settings.
  </p>
{/if}
{#if show || actions}
  <div class="offer-actions">
    {#if show}
      <Button
        size="sm"
        tone="neutral"
        surface="outline"
        label={switching ? "Switching…" : `Review with ${offered}`}
        disabled={switching}
        onclick={switchAgent}
      />
    {/if}
    {@render actions?.()}
  </div>
{/if}
{#if show && failed}
  <Notice
    tone="error"
    variant="inline"
    message="Couldn't switch the review agent. Try again."
  />
{/if}

<style>
  p {
    margin: 0;
    color: var(--text-muted);
    font-size: var(--font-size-sm);
    line-height: 1.45;
  }
  .offer-actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-3);
    font-size: var(--font-size-sm);
  }
</style>
