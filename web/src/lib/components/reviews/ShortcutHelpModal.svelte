<script lang="ts">
  import { untrack } from "svelte";

  import { ShortcutSheet, type ShortcutGroup } from "@kenn-io/kit-ui";

  import { pushModalFrame } from "../../keyboard/modal-stack.svelte";

  interface Props {
    open: boolean;
    onclose: () => void;
  }
  let { open, onclose }: Props = $props();

  const groups: ShortcutGroup[] = [
    {
      title: "Reviews list",
      items: [
        { label: "Move down", keys: ["j"] },
        { label: "Move up", keys: ["k"] },
        { label: "Open review", keys: ["Enter"] },
        { label: "Expand panel", keys: ["→"] },
        { label: "Collapse panel", keys: ["←"] },
        { label: "Cancel job", keys: ["x"] },
        { label: "Rerun job", keys: ["r"] },
        { label: "Hide closed", keys: ["h"] },
        { label: "Search", keys: ["/"] },
        { label: "Show shortcuts", keys: ["?"] },
      ],
    },
    {
      title: "Open review",
      items: [
        { label: "Close review", keys: ["Esc"] },
        { label: "Close or reopen review", keys: ["a"] },
        { label: "Write a comment", keys: ["c"] },
        { label: "Log tab", keys: ["l"] },
        { label: "Prompt tab", keys: ["p"] },
        { label: "Copy review output", keys: ["y"] },
      ],
    },
  ];

  $effect(() => {
    if (!open) return;
    return untrack(() => pushModalFrame("roborev-shortcut-help", []));
  });
</script>

{#if open}
  <ShortcutSheet {groups} {onclose} />
{/if}
