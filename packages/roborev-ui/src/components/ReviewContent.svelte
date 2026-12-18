<script lang="ts">
  import { CopyButton, Markdown, overlayScrollbars } from "@kenn-io/kit-ui";
  import { initMarkdownMermaidRendering } from "@kenn-io/kit-ui/utils/markdown-mermaid";
  import { reviewMarkdownRenderer } from "../markdown/render";

  interface Props {
    output: string;
    loading?: boolean;
    pending?: boolean;
    emptyMessage?: string;
    copyLabel?: string;
  }

  let {
    output,
    loading = false,
    pending = false,
    emptyMessage = "No review output available.",
    copyLabel = "Copy review as Markdown",
  }: Props = $props();

  let markdownContainer = $state<HTMLElement>();

  $effect(() => {
    const container = markdownContainer;
    if (!container) return;
    const controller = initMarkdownMermaidRendering(container);
    const cleanups = new Map<HTMLElement, () => void>();

    function syncScrollbars(): void {
      for (const [element, cleanup] of cleanups) {
        if (!element.isConnected) {
          cleanup();
          cleanups.delete(element);
        }
      }
      for (const element of container!.querySelectorAll<HTMLElement>(
        "pre:not(.mermaid), table",
      )) {
        if (cleanups.has(element) || element.closest(".kit-mermaid-viewer")) {
          continue;
        }
        const cleanup = overlayScrollbars({ axis: "both" })(element);
        if (cleanup) cleanups.set(element, cleanup);
      }
    }

    syncScrollbars();
    const observer =
      typeof MutationObserver === "undefined"
        ? null
        : new MutationObserver(syncScrollbars);
    observer?.observe(container, { childList: true, subtree: true });

    return () => {
      observer?.disconnect();
      for (const cleanup of cleanups.values()) cleanup();
      cleanups.clear();
      controller.disconnect();
    };
  });
</script>

{#if loading}
  <div class="review-loading">Loading review...</div>
{:else if pending}
  <div class="review-pending">Review in progress...</div>
{:else if output}
  <div
    class="review-content"
    bind:this={markdownContainer}
    {@attach overlayScrollbars({ axis: "x" })}
  >
    <div class="review-actions">
      <CopyButton
        text={output}
        ariaLabel={copyLabel}
        title={copyLabel}
        revealOnHover
      />
    </div>
    <Markdown source={output} renderer={reviewMarkdownRenderer} />
  </div>
{:else}
  <div class="review-empty">{emptyMessage}</div>
{/if}

<style>
  .review-actions {
    position: absolute;
    top: 16px;
    right: 10px;
  }

  .review-content:hover .review-actions :global(.kit-copy-btn) {
    opacity: 1;
  }

  .review-loading,
  .review-pending,
  .review-empty {
    padding: 24px;
    text-align: center;
    font-size: var(--font-size-md);
    color: var(--text-muted);
  }

  .review-content {
    position: relative;
    flex-shrink: 0;
    padding: 16px 20px;
  }
</style>
