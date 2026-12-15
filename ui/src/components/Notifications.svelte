<script lang="ts">
  import { Popover } from 'bits-ui';
  import Bell from '@lucide/svelte/icons/bell';
  import X from '@lucide/svelte/icons/x';
  import Undo2 from '@lucide/svelte/icons/undo-2';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import { bellSplit, dismissNotices, notices, refreshNotices, restoreNotices } from '../lib/notices.svelte';
  import { backAt, type BellItem } from '../lib/attention';
  import { uiState } from '../lib/ui.svelte';
  import { onOutsideTap } from '../lib/outsideTap';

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

  function hideLabel(item: BellItem): string {
    return item.tone === 'broken' ? 'Hide for a day' : 'Dismiss';
  }

  function until(item: BellItem): string {
    return backAt(notices.dismissed.find((d) => d.key === item.key)?.until);
  }

  /** Where the item takes you: drift is fixed on the Overview. */
  function dest(item: BellItem): string {
    return item.fix === 'shares' ? '#/overview' : (item.href ?? '');
  }

  function go(item: BellItem) {
    uiState.reveal = item.reveal ?? null;
    notices.open = false;
  }

  $effect(() => {
    if (!notices.open) return;
    return onOutsideTap(() => {
      notices.open = false;
      notices.showDismissed = false;
    });
  });
</script>

{#snippet line(item: BellItem, after: string)}
  {#if dest(item)}
    <a class="link-row notice-text" href={dest(item)} onclick={() => go(item)}>
      <span>{item.text}{#if after}<span class="notice-until">{after}</span>{/if}</span>
      <ChevronRight class="chev" size={15} strokeWidth={1.75} aria-hidden="true" />
    </a>
  {:else}
    <span class="notice-text"><span>{item.text}{#if after}<span class="notice-until">{after}</span>{/if}</span></span>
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
        {#if count > 0}
          <button class="btn sm" type="button" onclick={() => void dismissNotices(split.shown)}>Clear all</button>
        {/if}
      </div>
      {#if count > 0}
        <ul aria-label="Needs a look">
          {#each split.shown as item (item.key)}
            <li class={item.tone}>
              {@render line(item, '')}
              <button
                class="icon-btn notice-x"
                type="button"
                aria-label={hideLabel(item)}
                title={hideLabel(item)}
                onclick={() => void dismissNotices([item])}
              >
                <X size={15} strokeWidth={1.75} aria-hidden="true" />
              </button>
            </li>
          {/each}
        </ul>
      {:else if split.hidden.length === 0}
        <p class="notices-empty">Nothing needs a look.</p>
      {/if}
      {#if split.hidden.length > 0}
        <div class="notices-sub">
          <button class="text-btn" type="button" aria-expanded={notices.showDismissed} onclick={() => (notices.showDismissed = !notices.showDismissed)}>
            {notices.showDismissed ? 'Hide dismissed' : `Dismissed (${split.hidden.length})`}
          </button>
        </div>
        {#if notices.showDismissed}
          <ul class="dismissed" aria-label="Dismissed">
            {#each split.hidden as item (item.key)}
              <li class={item.tone}>
                {@render line(item, item.tone === 'broken' ? `Hidden ${until(item)}` : '')}
                <button
                  class="icon-btn notice-x"
                  type="button"
                  aria-label="Show again"
                  title="Show again"
                  onclick={() => void restoreNotices([item])}
                >
                  <Undo2 size={15} strokeWidth={1.75} aria-hidden="true" />
                </button>
              </li>
            {/each}
          </ul>
        {/if}
      {/if}
    </Popover.Content>
  </Popover.Portal>
</Popover.Root>
