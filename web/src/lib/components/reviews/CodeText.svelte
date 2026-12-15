<script lang="ts">
  // Shows the command of a closing "Run `command`." as code. The rest, such as
  // an agent name, stays plain text even when it holds a backtick.
  let { text }: { text: string } = $props();
  const run = $derived(/^([\s\S]*Run )`([^`]+)`\.$/.exec(text));
</script>

{#if run}{run[1]}<code>{run[2]}</code>.{:else}{text}{/if}

<style>
  code {
    font-family: var(--font-mono);
    font-size: 0.95em;
    /* A command stays whole; it moves to the next line instead of splitting. */
    white-space: nowrap;
  }
</style>
