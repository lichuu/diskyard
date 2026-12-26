<script lang="ts">
  import { onOutsideTap } from '../lib/outsideTap';

  // The actions that are not the one main thing a card is for: one label each.
  export interface MenuAction {
    id: string;
    label: string;
    danger?: boolean;
  }
  interface Props {
    actions: MenuAction[];
    disabled?: boolean;
    label?: string;
    /** The small button, for a row. */
    sm?: boolean;
    onPick: (id: string) => void;
  }
  let { actions, disabled = false, label = 'More', sm = false, onPick }: Props = $props();
  let box = $state<HTMLDetailsElement | null>(null);
  let open = $state(false);

  $effect(() => {
    if (open) return onOutsideTap(() => (open = false));
  });

  function pick(id: string) {
    box?.removeAttribute('open');
    onPick(id);
  }
  function onWindowClick(e: MouseEvent) {
    if (box?.open && !box.contains(e.target as Node)) box.removeAttribute('open');
  }
  function onKey(e: KeyboardEvent) {
    if (e.key === 'Escape' && box?.open) {
      box.removeAttribute('open');
      (box.querySelector('summary') as HTMLElement | null)?.focus();
    }
  }
</script>

<svelte:window onclick={onWindowClick} onkeydown={onKey} />

{#if actions.length > 0}
  <details class="more" bind:this={box} bind:open>
    <summary class={['btn', { sm }]}>{label}</summary>
    <div class="menu">
      {#each actions as a (a.id)}
        <button class={['menu-item', { danger: a.danger }]} type="button" aria-label={a.label} {disabled} onclick={() => pick(a.id)}>
          <span>{a.label}</span>
        </button>
      {/each}
    </div>
  </details>
{/if}
