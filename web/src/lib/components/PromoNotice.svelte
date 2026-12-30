<script lang="ts">
  import { Notice } from "@kenn-io/kit-ui";
  import InfoIcon from "@lucide/svelte/icons/info";
  import { onMount } from "svelte";

  import { authenticatedFetch } from "../api/session";
  import { reportPromoNotice } from "../utils/app-opened";

  let notice = $state<{ text: string; url: string }>();

  onMount(async () => {
    try {
      // The daemon answers with the notice once per install, then with nothing.
      const response = await authenticatedFetch()("/api/ui/promo/claim", {
        method: "POST",
      });
      if (response.status !== 200) return;
      notice = await response.json();
      reportPromoNotice("beta_notice_shown");
    } catch {
      // The notice is optional.
    }
  });
</script>

{#if notice}
  <Notice
    class="promo-notice"
    variant="inline"
    live={false}
    actionLabel="Dismiss"
    onaction={() => (notice = undefined)}
  >
    {#snippet icon()}<InfoIcon />{/snippet}
    {notice.text}
    <a
      href={notice.url}
      target="_blank"
      rel="noreferrer"
      onclick={() => reportPromoNotice("beta_notice_clicked")}
      onauxclick={(event) => {
        // A middle click opens the link without a click event.
        if (event.button === 1) reportPromoNotice("beta_notice_clicked");
      }}
    >
      {notice.url}
    </a>
  </Notice>
{/if}

<style>
  /* The strip spans the window, so its corners are square. */
  :global(.kit-notice.promo-notice) {
    flex-shrink: 0;
    border-radius: 0;
  }
</style>
