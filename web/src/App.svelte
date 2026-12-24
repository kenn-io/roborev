<script lang="ts">
  import { overlayScrollbars } from "@kenn-io/kit-ui";
  import { onMount, tick } from "svelte";

  import {
    bootstrapSession,
    login,
    sessionLostEvent,
    type SessionCapabilities,
  } from "./lib/api/session";
  import AppShell from "./lib/components/AppShell.svelte";
  import BrandMark from "./lib/components/BrandMark.svelte";

  type ViewState = "checking" | "login" | "authenticated" | "error";

  let view = $state<ViewState>("checking");
  let frame = $state<HTMLDivElement>();
  let token = $state("");
  let errorMessage = $state("");
  let connecting = $state(false);
  let retryAfterSeconds = $state(0);
  let cooldownDeadline = 0;
  let cooldownTimer: ReturnType<typeof setInterval> | undefined;
  // Once shown, the shell stays mounted behind the login and error views, so
  // its stores, such as a failed review's Retry and request ID, survive a
  // session renewal that fails before one succeeds.
  let shellShown = false;
  const keepShell = $derived.by(
    () => (shellShown ||= view === "authenticated"),
  );
  let capabilities = $state<SessionCapabilities>({
    cancelAnyJob: false,
    cancelReviewJob: false,
    rerunJob: false,
    editSettings: false,
  });

  onMount(() => {
    const handleSessionLost = () => void checkSession();
    globalThis.addEventListener(sessionLostEvent, handleSessionLost);
    void checkSession();
    return () => {
      globalThis.removeEventListener(sessionLostEvent, handleSessionLost);
      stopCooldown();
    };
  });

  function stopCooldown(): void {
    if (cooldownTimer !== undefined) {
      clearInterval(cooldownTimer);
      cooldownTimer = undefined;
    }
  }

  function startCooldown(seconds: number): void {
    stopCooldown();
    cooldownDeadline = Date.now() + Math.max(1, seconds) * 1000;
    updateCooldown();
    cooldownTimer = setInterval(() => {
      updateCooldown();
    }, 1000);
  }

  function updateCooldown(): void {
    retryAfterSeconds = Math.max(
      0,
      Math.ceil((cooldownDeadline - Date.now()) / 1000),
    );
    if (retryAfterSeconds === 0) stopCooldown();
  }

  function clearCooldown(): void {
    stopCooldown();
    cooldownDeadline = 0;
    retryAfterSeconds = 0;
  }

  async function checkSession(): Promise<void> {
    // A daemon restart drops the session; keep the shell visible while a new
    // one is fetched.
    if (view !== "authenticated") view = "checking";
    const result = await bootstrapSession();
    applySessionResult(result);
  }

  async function connect(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    connecting = true;
    let result: Awaited<ReturnType<typeof login>>;
    try {
      result = await login(token);
    } finally {
      token = "";
      connecting = false;
      await tick();
    }
    applySessionResult(result);
  }

  function applySessionResult(
    result: Awaited<ReturnType<typeof bootstrapSession>>,
  ): void {
    switch (result.state) {
      case "authenticated":
        clearCooldown();
        capabilities = result.capabilities;
        view = "authenticated";
        break;
      case "login-required":
        clearCooldown();
        view = "login";
        break;
      case "rate-limited":
        startCooldown(result.retryAfterSeconds);
        view = "login";
        break;
      case "error":
        clearCooldown();
        errorMessage = result.message;
        view = "error";
        break;
    }
  }

  // The hidden shell's window keydown listeners must not act behind the login
  // and error views. Stopping propagation in capture keeps them from seeing
  // the key; the default action stays so the form and Retry still work.
  function hideKeysFromShell(event: KeyboardEvent): void {
    if (view !== "authenticated") event.stopPropagation();
  }
</script>

<svelte:window onkeydowncapture={hideKeysFromShell} />

<div class="app-frame" bind:this={frame}>
  <main
    class:application={view === "authenticated"}
    {@attach view !== "authenticated"
      ? overlayScrollbars({ axis: "y", host: frame })
      : undefined}
  >
    {#if view === "checking"}
      <section class="card status" aria-live="polite">
        <p class="brand-lockup"><BrandMark />Roborev</p>
        <p class="muted">Checking browser session…</p>
      </section>
    {:else if view === "login"}
      <section class="card login-card">
        <p class="brand-lockup"><BrandMark />Roborev</p>
        <h1>Connect to Roborev</h1>
        <p class="muted">
          Enter the browser access token configured for this daemon. It is
          exchanged once and is not retained by the application.
        </p>
        <form onsubmit={connect}>
          <label for="daemon-token">Daemon token</label>
          <input
            id="daemon-token"
            type="password"
            autocomplete="current-password"
            bind:value={token}
            disabled={connecting || retryAfterSeconds > 0}
            required
          />
          {#if retryAfterSeconds > 0}
            <p class="login-warning" role="status">
              Too many attempts. Try again in {retryAfterSeconds}
              {retryAfterSeconds === 1 ? "second" : "seconds"}.
            </p>
          {/if}
          <button type="submit" disabled={connecting || retryAfterSeconds > 0}>
            {connecting
              ? "Connecting…"
              : retryAfterSeconds > 0
                ? `Try again in ${retryAfterSeconds}s`
                : "Connect"}
          </button>
        </form>
      </section>
    {:else if view !== "authenticated"}
      <section class="card status" role="alert">
        <p class="brand-lockup"><BrandMark />Roborev</p>
        <h1>Roborev is unavailable</h1>
        <p class="muted">{errorMessage}</p>
        <button type="button" onclick={checkSession}>Retry</button>
      </section>
    {/if}
    {#if keepShell}
      <div class="shell-slot" hidden={view !== "authenticated"}>
        <AppShell {capabilities} />
      </div>
    {/if}
  </main>
</div>
