<script lang="ts">
  import { notices, refreshNotices } from '../lib/notices.svelte';

  let bell = $state<HTMLButtonElement | null>(null);
  let panel = $state<HTMLDivElement | null>(null);
  const count = $derived(notices.items.length);
  const worst = $derived(notices.items.some((i) => i.tone === 'broken') ? 'broken' : count > 0 ? 'hold' : 'on');

  function placeName(href: string): string {
    const name = href.replace(/^#\//, '').split('/')[0];
    return name.charAt(0).toUpperCase() + name.slice(1);
  }

  function toggle() {
    notices.open = !notices.open;
    if (notices.open) void refreshNotices(true);
  }

  function onWindowClick(e: MouseEvent) {
    if (!notices.open) return;
    const t = e.target as Element | null;
    if (!t || panel?.contains(t) || bell?.contains(t) || t.closest('[data-opens-notices]')) return;
    notices.open = false;
  }

  function onKey(e: KeyboardEvent) {
    if (e.key === 'Escape' && notices.open) {
      notices.open = false;
      bell?.focus();
    }
  }
</script>

<svelte:window onclick={onWindowClick} onkeydown={onKey} />

<button
  type="button"
  class="bell {worst}"
  bind:this={bell}
  aria-label={count === 0 ? 'Notifications, nothing needs a look' : `Notifications, ${count} need a look`}
  aria-haspopup="dialog"
  aria-expanded={notices.open}
  onclick={toggle}
>
  <svg viewBox="0 0 20 20" width="18" height="18" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
    <path d="M5 8.5a5 5 0 0 1 10 0c0 3.6 1.5 4.7 1.5 5.5h-13c0-.8 1.5-1.9 1.5-5.5Z" />
    <path d="M8.3 16.5a1.8 1.8 0 0 0 3.4 0" />
  </svg>
  {#if count > 0}<span class="bell-count">{count}</span>{/if}
</button>

{#if notices.open}
  <div class="notices" role="dialog" aria-label="Notifications" bind:this={panel}>
    <div class="notices-head">
      <strong>Notifications</strong>
      <button type="button" class="btn sm" onclick={() => (notices.open = false)}>Close</button>
    </div>
    {#if count === 0}
      <p class="muted notices-empty">Nothing needs a look.</p>
    {:else}
      <ul>
        {#each notices.items as item}
          <li class={item.tone}>
            <span>{item.text}</span>
            {#if item.fix === 'shares'}
              <a class="btn sm" href="#/overview" onclick={() => (notices.open = false)}>Open Overview</a>
            {:else if item.href}
              <a class="btn sm" href={item.href} onclick={() => (notices.open = false)}>Open {placeName(item.href)}</a>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}
  </div>
{/if}

<style>
  .bell { all: unset; box-sizing: border-box; cursor: pointer; position: relative; display: inline-flex; align-items: center; justify-content: center; width: 34px; height: 34px; border-radius: 8px; color: var(--muted); }
  .bell:hover { background: var(--surface-2); color: var(--text); }
  .bell:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
  .bell-count { position: absolute; top: 1px; right: 0; min-width: 16px; height: 16px; padding: 0 4px; box-sizing: border-box; border-radius: 999px; font-size: 10.5px; font-weight: 700; line-height: 16px; text-align: center; color: #14171d; background: var(--warn); }
  .bell.broken .bell-count { background: var(--bad); }

  .notices { position: fixed; top: 12px; left: 228px; z-index: 900; width: min(420px, calc(100vw - 240px)); max-height: calc(100dvh - 24px); overflow-y: auto; padding: 12px; background: var(--surface); border: 1px solid var(--border); border-radius: var(--radius); box-shadow: 0 14px 36px rgba(0, 0, 0, 0.35); font-size: 13.5px; font-weight: 400; }
  .notices-head { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 10px; font-size: 14px; }
  .notices-empty { margin: 4px 0; }
  ul { list-style: none; margin: 0; padding: 0; display: grid; gap: 8px; }
  li { display: flex; align-items: center; justify-content: space-between; gap: 8px 12px; flex-wrap: wrap; padding: 9px 11px; border-radius: 9px; border: 1px solid var(--border); border-left: 3px solid var(--warn); background: var(--surface-2); }
  li.broken { border-left-color: var(--bad); }
  li > span { flex: 1 1 200px; min-width: 0; overflow-wrap: anywhere; }
  @media (max-width: 780px) {
    .notices { top: 58px; left: 10px; right: 10px; width: auto; max-height: calc(100dvh - 70px); }
  }
</style>
