<script lang="ts" module>
  // How many dialogs are open, so each knows whether it is the one on top.
  let open = 0;
</script>

<script lang="ts">
  import type { Snippet } from 'svelte';

  // A modal dialog that exists only while it is open: the parent shows it by
  // rendering it and hides it, in onclose, by no longer rendering it.
  let { kind, label, onclose, children }: { kind: 'editor' | 'confirm' | 'joblog' | 'palette'; label: string; onclose: () => void; children: Snippet } = $props();
  let el: HTMLDialogElement;

  // Each dialog adds a step to the history, so the back button or a back
  // swipe closes it, as it would in any app, and does not leave the page.
  $effect(() => {
    el.showModal();
    const depth = ++open;
    history.pushState({ dialog: depth }, '');
    const back = (e: PopStateEvent) => {
      if ((e.state?.dialog ?? 0) < depth) el.close();
    };
    addEventListener('popstate', back);
    return () => {
      removeEventListener('popstate', back);
      open--;
      if (history.state?.dialog === depth) history.back();
    };
  });
</script>

<dialog bind:this={el} class={kind} aria-label={label} {onclose}>
  {@render children()}
</dialog>
