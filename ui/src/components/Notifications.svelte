<script lang="ts">
  import { Popover } from 'bits-ui';
  import Bell from '@lucide/svelte/icons/bell';
  import X from '@lucide/svelte/icons/x';
  import Undo2 from '@lucide/svelte/icons/undo-2';
  import { bellSplit, dismissNotices, notices, refreshNotices, restoreNotices } from '../lib/notices.svelte';
  import { backAt, type BellItem } from '../lib/attention';

  const split = $derived(bellSplit());
  const count = $derived(split.shown.length);
  const worst = $derived(split.shown.some((i) => i.tone === 'broken') ? 'broken' : count > 0 ? 'hold' : 'on');
  const label = $derived(
    count > 0
      ? `Notifications, ${count} need a look`
      : split.hidden.length > 0
        ? 'Notifications, nothing new'
        : 'Notifications, nothing needs a look',
  );

  function placeName(href: string): string {
    const name = href.replace(/^#\//, '').split('/')[0];
    return name.charAt(0).toUpperCase() + name.slice(1);
  }

  function hideLabel(item: BellItem): string {
    return item.tone === 'broken' ? 'Hide for a day' : 'Dismiss';
  }

  function until(item: BellItem): string {
    return backAt(notices.dismissed.find((d) => d.key === item.key)?.until);
  }
</script>

{#snippet open(item: BellItem)}
  {#if item.fix === 'shares'}
    <a class="btn sm" href="#/overview" onclick={() => (notices.open = false)}>Open Overview</a>
  {:else if item.href}
    <a class="btn sm" href={item.href} onclick={() => (notices.open = false)}>Open {placeName(item.href)}</a>
  {/if}
{/snippet}

<Popover.Root
  bind:open={notices.open}
  onOpenChange={(open) => {
    if (open) void refreshNotices(true);
    else notices.showDismissed = false;
  }}
>
  <Popover.Trigger class="bell {worst}" aria-label={label}>
    <Bell size={17} strokeWidth={1.75} aria-hidden="true" />
    {#if count > 0}<span class="bell-count">{count}</span>{/if}
  </Popover.Trigger>
  <Popover.Portal>
    <Popover.Content class="notices" side="bottom" align="end" sideOffset={8} collisionPadding={10} aria-label="Notifications">
      <div class="notices-head">
        <span>Notifications</span>
        <span class="notices-head-actions">
          {#if count > 0}
            <button class="btn sm" type="button" onclick={() => void dismissNotices(split.shown)}>Clear all</button>
          {/if}
          <Popover.Close class="btn sm">Close</Popover.Close>
        </span>
      </div>
      {#if count > 0}
        <ul aria-label="Needs a look">
          {#each split.shown as item (item.key)}
            <li class={item.tone}>
              <span>{item.text}</span>
              <span class="notice-actions">
                {@render open(item)}
                <button
                  class="icon-btn notice-x"
                  type="button"
                  aria-label={hideLabel(item)}
                  title={hideLabel(item)}
                  onclick={() => void dismissNotices([item])}
                >
                  <X size={15} strokeWidth={1.75} aria-hidden="true" />
                </button>
              </span>
            </li>
          {/each}
        </ul>
      {:else if split.hidden.length === 0}
        <p class="notices-empty">Nothing needs a look.</p>
      {/if}
      {#if split.hidden.length > 0}
        {#if !notices.showDismissed}
          <p class="notices-quiet">
            {count === 0 ? 'Nothing new.' : ''}
            {split.hidden.length === 1 ? '1 dismissed.' : `${split.hidden.length} dismissed.`}
            <button class="text-btn" type="button" onclick={() => (notices.showDismissed = true)}>Show dismissed</button>
          </p>
        {:else}
          <div class="notices-sub">
            <span>Dismissed</span>
            <button class="text-btn" type="button" onclick={() => (notices.showDismissed = false)}>Hide</button>
          </div>
          <ul class="dismissed" aria-label="Dismissed">
            {#each split.hidden as item (item.key)}
              <li class={item.tone}>
                <span>
                  <span>
                    {item.text}
                    {#if item.tone === 'broken'}<span class="notice-until">Hidden {until(item)}</span>{/if}
                  </span>
                </span>
                <span class="notice-actions">
                  {@render open(item)}
                  <button
                    class="icon-btn notice-x"
                    type="button"
                    aria-label="Show again"
                    title="Show again"
                    onclick={() => void restoreNotices([item])}
                  >
                    <Undo2 size={15} strokeWidth={1.75} aria-hidden="true" />
                  </button>
                </span>
              </li>
            {/each}
          </ul>
        {/if}
      {/if}
    </Popover.Content>
  </Popover.Portal>
</Popover.Root>
