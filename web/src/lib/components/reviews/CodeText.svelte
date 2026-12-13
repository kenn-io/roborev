<script lang="ts">
  // Shows each backtick-quoted part of a sentence, such as a command, as code.
  let { text }: { text: string } = $props();
</script>

{#each text.split("`") as part, index (index)}{#if index % 2 === 1}<code
      >{part}</code
    >{:else}{part}{/if}{/each}

<style>
  code {
    font-family: var(--font-mono);
    font-size: 0.95em;
  }
</style>
