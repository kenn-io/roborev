<script lang="ts">
  import { CopyCommand, overlayScrollbars } from "@kenn-io/kit-ui";
  import { getReviewStores } from "../../stores/context";
  let { command }: { command?: string } = $props();
  const stores = getReviewStores();
  let frame = $state<HTMLDivElement>();
  let commandFrame = $state<HTMLDivElement>();
</script>

{#if command}
  <div class="prompt-command-frame" bind:this={commandFrame}>
    <div
      class="prompt-command-row"
      {@attach overlayScrollbars({ axis: "y", host: commandFrame })}
    >
      <CopyCommand class="prompt-command" {command} />
    </div>
  </div>
{/if}
<div class="prompt-frame" bind:this={frame}>
  <div
    class="prompt-viewer"
    {@attach overlayScrollbars({ axis: "y", host: frame })}
  >
    {#if stores.roborevReview?.getPrompt()}
      <pre class="prompt-text">{stores.roborevReview.getPrompt()}</pre>
    {:else if !stores.roborevReview?.getError()}
      <div class="prompt-empty">No prompt available.</div>
    {/if}
  </div>
</div>

<style>
  /* A long command scrolls inside its row past 40% of the viewport, or once the prompt frame reaches its minimum height. */
  .prompt-command-frame {
    position: relative;
    flex: 0 1 auto;
    display: flex;
    flex-direction: column;
    min-height: 0;
    max-height: 40dvh;
    overflow: clip;
  }

  .prompt-command-row {
    min-height: 0;
    overflow-y: auto;
    padding: 12px 16px;
  }

  .prompt-command-row :global(.prompt-command) {
    font-size: var(--font-size-sm);
  }

  .prompt-frame {
    position: relative;
    flex: 1;
    min-height: 48px;
    height: 100%;
    overflow: clip;
    background: var(--bg-inset);
  }

  .prompt-viewer {
    height: 100%;
    overflow-y: auto;
    padding: 12px 16px;
  }

  .prompt-text {
    font-family: var(--font-mono);
    font-size: var(--font-size-sm);
    line-height: 1.5;
    color: var(--text-primary);
    white-space: pre-wrap;
    word-break: break-word;
    margin: 0;
  }

  .prompt-empty {
    padding: 24px;
    text-align: center;
    font-size: var(--font-size-md);
    color: var(--text-muted);
  }
</style>
