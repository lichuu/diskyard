<script lang="ts">
  import { Popover } from 'bits-ui';
  import Bell from '@lucide/svelte/icons/bell';
  import { notices, refreshNotices } from '../lib/notices.svelte';

  const count = $derived(notices.items.length);
  const worst = $derived(notices.items.some((i) => i.tone === 'broken') ? 'broken' : count > 0 ? 'hold' : 'on');

  function placeName(href: string): string {
    const name = href.replace(/^#\//, '').split('/')[0];
    return name.charAt(0).toUpperCase() + name.slice(1);
  }
</script>

<Popover.Root bind:open={notices.open} onOpenChange={(open) => open && void refreshNotices(true)}>
  <Popover.Trigger
    class="bell {worst}"
    aria-label={count === 0 ? 'Notifications, nothing needs a look' : `Notifications, ${count} need a look`}
  >
    <Bell size={17} strokeWidth={1.75} aria-hidden="true" />
    {#if count > 0}<span class="bell-count">{count}</span>{/if}
  </Popover.Trigger>
  <Popover.Portal>
    <Popover.Content class="notices" side="bottom" align="end" sideOffset={8} collisionPadding={10} aria-label="Notifications">
      <div class="notices-head">
        <span>Notifications</span>
        <Popover.Close class="btn sm">Close</Popover.Close>
      </div>
      {#if count === 0}
        <p class="notices-empty">Nothing needs a look.</p>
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
    </Popover.Content>
  </Popover.Portal>
</Popover.Root>
