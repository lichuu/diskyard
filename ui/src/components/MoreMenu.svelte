<script lang="ts">
  // The actions that are not the one main thing a card is for. Each entry
  // has a short hint under it, so nobody has to guess what a word means.
  export interface MenuAction {
    id: string;
    label: string;
    hint?: string;
    danger?: boolean;
  }
  interface Props {
    actions: MenuAction[];
    disabled?: boolean;
    label?: string;
    onPick: (id: string) => void;
  }
  let { actions, disabled = false, label = 'More', onPick }: Props = $props();
  let box = $state<HTMLDetailsElement | null>(null);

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
  <details class="more" bind:this={box}>
    <summary class="btn">{label}</summary>
    <div class="menu">
      {#each actions as a (a.id)}
        <button class="menu-item" class:danger={a.danger} type="button" aria-label={a.label} {disabled} onclick={() => pick(a.id)}>
          <span>{a.label}</span>
          {#if a.hint}<span class="muted small">{a.hint}</span>{/if}
        </button>
      {/each}
    </div>
  </details>
{/if}
