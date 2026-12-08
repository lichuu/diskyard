<script lang="ts">
  // Type a few letters to go to a section, open a share, or do one of the
  // things in the sidebar. Opened with Ctrl K (Cmd K on a Mac).
  import Modal from './Modal.svelte';

  export interface Entry {
    label: string;
    kind: string; // what it is, shown at the end of the row: "Section", "Share"
    words?: string; // other words that should find it
    run: () => void;
  }

  let { entries, onclose }: { entries: Entry[]; onclose: () => void } = $props();
  let query = $state('');
  let at = $state(0);
  let listEl = $state<HTMLElement>();

  // Every word typed must be in the entry; an entry that starts with what was
  // typed comes first.
  const found = $derived.by(() => {
    const words = query.toLowerCase().split(/\s+/).filter(Boolean);
    if (!words.length) return entries;
    const hay = (e: Entry) => `${e.label} ${e.kind} ${e.words ?? ''}`.toLowerCase();
    const hits = entries.filter((e) => words.every((w) => hay(e).includes(w)));
    const first = (e: Entry) => (e.label.toLowerCase().startsWith(words[0]) ? 0 : 1);
    return hits.sort((a, b) => first(a) - first(b));
  });

  function choose(e: Entry | undefined) {
    if (!e) return;
    onclose();
    // Once this dialog has left the history, so what runs can add to it.
    setTimeout(e.run, 60);
  }

  function key(ev: KeyboardEvent) {
    if (ev.key === 'ArrowDown' || ev.key === 'ArrowUp') {
      ev.preventDefault();
      const n = found.length;
      if (n) at = (at + (ev.key === 'ArrowDown' ? 1 : n - 1)) % n;
      listEl?.children[at]?.scrollIntoView({ block: 'nearest' });
    } else if (ev.key === 'Enter') {
      ev.preventDefault();
      choose(found[at]);
    }
  }
</script>

<Modal kind="palette" label="Go to" {onclose}>
  <input
    class="ask" type="text" role="combobox" autocomplete="off" spellcheck="false"
    aria-label="Go to a section or a share, or do something" aria-expanded="true" aria-controls="palette-list"
    aria-activedescendant={found.length ? `palette-${at}` : undefined}
    placeholder="Go to a section or a share"
    bind:value={query} oninput={() => (at = 0)} onkeydown={key}
  />
  <ul id="palette-list" role="listbox" aria-label="Matches" bind:this={listEl}>
    {#each found as e, i (e.kind + e.label)}
      <!-- svelte-ignore a11y_click_events_have_key_events -->
      <li id="palette-{i}" role="option" aria-selected={i === at} onclick={() => choose(e)} onpointermove={() => (at = i)}>
        <span>{e.label}</span><small>{e.kind}</small>
      </li>
    {/each}
  </ul>
  {#if !found.length}<p class="none">Nothing matches “{query}”.</p>{/if}
</Modal>
