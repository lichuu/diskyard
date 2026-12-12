<script lang="ts">
  import { tick } from 'svelte';
  import { filterPaletteItems } from '../lib/helpers';

  export interface PaletteAction {
    id: string;
    label: string;
    description: string;
    shortcut?: string;
    keywords?: string[];
    run: () => void;
  }

  let {
    open = $bindable(false),
    items,
  }: {
    open: boolean;
    items: PaletteAction[];
  } = $props();

  let query = $state('');
  let activeIndex = $state(0);
  let inputEl = $state<HTMLInputElement | null>(null);
  let previousFocus: HTMLElement | null = null;

  let filtered = $derived(filterPaletteItems(items, query));

  $effect(() => {
    // Keep activeIndex in range whenever filtered results change.
    if (activeIndex >= filtered.length) {
      activeIndex = Math.max(0, filtered.length - 1);
    }
  });

  $effect(() => {
    if (open) {
      previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      query = '';
      activeIndex = 0;
      tick().then(() => inputEl?.focus());
    } else if (previousFocus) {
      const target = previousFocus;
      previousFocus = null;
      target.focus();
    }
  });

  function close() {
    open = false;
  }

  function execute(item: PaletteAction) {
    open = false;
    item.run();
  }

  function onInputKeydown(e: KeyboardEvent) {
    if (e.key === 'Escape') {
      e.preventDefault();
      close();
    } else if (e.key === 'ArrowDown') {
      e.preventDefault();
      if (filtered.length > 0) activeIndex = (activeIndex + 1) % filtered.length;
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      if (filtered.length > 0) activeIndex = (activeIndex - 1 + filtered.length) % filtered.length;
    } else if (e.key === 'Enter') {
      e.preventDefault();
      const target = filtered[activeIndex];
      if (target) execute(target);
    }
  }
</script>

{#if open}
  <div
    class="modal-backdrop palette-backdrop"
    role="presentation"
    onclick={(e) => { if (e.target === e.currentTarget) close(); }}
  >
    <div
      class="palette-card"
      role="dialog"
      aria-modal="true"
      aria-label="Command palette"
    >
      <div class="palette-input-wrap">
        <input
          bind:this={inputEl}
          type="text"
          class="palette-input"
          bind:value={query}
          placeholder="Jump to view or run action…"
          aria-label="Search commands"
          aria-controls="palette-results"
          oninput={() => (activeIndex = 0)}
          onkeydown={onInputKeydown}
        />
        <kbd class="kbd">Esc</kbd>
      </div>
      <div id="palette-results" class="palette-list" role="listbox">
        {#if filtered.length === 0}
          <div class="palette-empty muted">No matching commands for “{query}”.</div>
        {:else}
          {#each filtered as item, idx (item.id)}
            <button
              type="button"
              role="option"
              aria-selected={idx === activeIndex}
              class="palette-item {idx === activeIndex ? 'active' : ''}"
              onmouseenter={() => (activeIndex = idx)}
              onclick={() => execute(item)}
            >
              <span class="palette-item-main">
                <strong>{item.label}</strong>
                <span class="muted" style="font-size: 12px;">{item.description}</span>
              </span>
              {#if item.shortcut}
                <kbd class="kbd">{item.shortcut}</kbd>
              {/if}
            </button>
          {/each}
        {/if}
      </div>
      <div class="palette-foot muted">
        <span><kbd class="kbd">↑</kbd> <kbd class="kbd">↓</kbd> navigate</span>
        <span><kbd class="kbd">↵</kbd> select</span>
        <span><kbd class="kbd">Esc</kbd> close</span>
      </div>
    </div>
  </div>
{/if}
