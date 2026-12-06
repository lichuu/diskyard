<script lang="ts">
  import type { Snippet } from 'svelte';

  // A modal dialog that exists only while it is open: the parent shows it by
  // rendering it and hides it, in onclose, by no longer rendering it.
  let { kind, label, onclose, children }: { kind: 'editor' | 'confirm'; label: string; onclose: () => void; children: Snippet } = $props();
  let el: HTMLDialogElement;

  $effect(() => {
    el.showModal();
  });
</script>

<dialog bind:this={el} class={kind} aria-label={label} {onclose}>
  {@render children()}
</dialog>
