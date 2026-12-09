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
    // A dialog with a title bar opens with nothing ringed: the ring belongs to
    // someone using the keyboard, who gets it on the first Tab.
    if (el.querySelector(':scope > .more-head, .bar')) el.focus();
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

  function outside(e: MouseEvent) {
    if (kind === 'editor' || e.target !== el) return;
    const r = el.getBoundingClientRect();
    if (e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom) el.close();
  }
</script>

<!-- A tap outside the box closes it, as people expect of a sheet. Not the
     editor: a stray tap there would throw away what was typed. -->
<!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_noninteractive_element_interactions -->
<dialog bind:this={el} tabindex="-1" class={kind} aria-label={label} {onclose} onclick={outside}>
  {@render children()}
</dialog>
