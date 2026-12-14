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
  const instruction = $derived(signIn);
  const signedOut = $derived(
    /^(codex|claude-code) isn't signed in\./.exec(instruction)?.[1] ?? "",
  );
  // The other agent of the pair, or "" when neither of them is signed out.
  const offered = $derived(
    signedOut === "" ? "" : signedOut === "codex" ? "claude-code" : "codex",
  );
  const rechecking = $derived(stores.roborevDaemon?.isRechecking() ?? false);
  // The instruction that the latest settings allow an offer for, so an older
  // instruction's answer shows nothing.
  let offeredFor = $state("");
  const show = $derived(offered !== "" && offeredFor === instruction);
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

  function usable(settings: WebSettings, agent: string): boolean {
    return settings.agents.some(
      (entry) =>
        entry.name === agent && entry.available && !entry.sign_in_needed,
    );
  }

  $effect(() => {
    const at = instruction;
    const from = signedOut;
    const agent = offered;
    if (!agent || rechecking || !stores.getCapabilities().editSettings) return;
    const request = runtime.runCommand(
      readSettings.pipe(
        Effect.tap((settings) =>
          Effect.sync(() => {
            const current = agentName(settings.review.agent);
            offeredFor =
              usable(settings, agent) && (current === "" || current === from)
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

  // Current and old names of the same reasoning level.
  const levelNames = [
    ["low", "fast"],
    ["high", "thorough"],
    ["xhigh", "maximum"],
    ["max", "maximum"],
  ];

  // Whether an agent other than `from` runs the level this model is set for.
  function usedByOtherAgent(
    model: string,
    overrides: WebSettings["overrides"],
    from: string,
  ): boolean {
    const level = model.slice("review_model_".length);
    const names = [
      level,
      ...levelNames.filter((n) => n.includes(level)).flat(),
    ];
    return overrides.some(
      (override) =>
        names.some((name) => override.key === `review_agent_${name}`) &&
        agentName(override.value) !== from,
    );
  }

  // Makes the offered agent the Reviews default, if the settings as they are
  // now still allow it.
  function switchAgent(): void {
    if (switching) return;
    switching = true;
    failed = false;
    const from = signedOut;
    const agent = offered;
    const then = onswitched;
    const switched = Effect.sync(() => then?.(agent));
    runtime.runCommand(
      readSettings.pipe(
        Effect.flatMap((settings) => {
          const current = agentName(settings.review.agent);
          if (usable(settings, agent) && current === agent) return switched;
          if (
            !usable(settings, agent) ||
            (current !== "" && current !== from)
          ) {
            return Effect.sync(() => {
              offeredFor = "";
            });
          }
          const update: WebSettingsUpdate & Partial<WebSettings> = {
            ...settings,
            // The old agent's models don't carry over, and a reasoning level
            // that names it would still pick it.
            review: { ...settings.review, agent, model: "" },
            overrides: settings.overrides.filter(({ key, value }) =>
              key.startsWith("review_model_")
                ? usedByOtherAgent(key, settings.overrides, from)
                : !key.startsWith("review_agent_") || agentName(value) !== from,
            ),
          };
          // The update takes no read-only fields.
          delete update.agents;
          delete update.pinned_max_workers;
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
  <p>{offered} is also installed.</p>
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
