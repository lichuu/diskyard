<script lang="ts">
  // The "…" menu of a disk, pool or task row, and the page's More menu.
  // Destructive entries go last, after a line, in red. One label per entry.
  import { DropdownMenu } from 'bits-ui';
  import Ellipsis from '@lucide/svelte/icons/ellipsis';
  import { onOutsideTap } from '../lib/outsideTap';

  export interface MenuEntry {
    id: string;
    label: string;
    danger?: boolean;
    disabled?: boolean;
  }
  interface Props {
    items: MenuEntry[];
    /** What the trigger is called, for screen readers ("Actions for tank"); the button variant shows it. */
    label: string;
    variant?: 'icon' | 'button';
    disabled?: boolean;
    onPick: (id: string) => void;
  }
  let { items, label, variant = 'icon', disabled = false, onPick }: Props = $props();
  let open = $state(false);
  const safe = $derived(items.filter((i) => !i.danger));
  const danger = $derived(items.filter((i) => i.danger));

  $effect(() => {
    if (open) return onOutsideTap(() => (open = false));
  });
</script>

{#if items.length > 0}
  <DropdownMenu.Root bind:open>
    <DropdownMenu.Trigger
      class={variant === 'icon' ? 'icon-btn' : 'btn'}
      aria-label={variant === 'icon' ? label : undefined}
      {disabled}
    >
      {#if variant === 'icon'}
        <Ellipsis size={17} strokeWidth={1.75} aria-hidden="true" />
      {:else}
        {label}
      {/if}
    </DropdownMenu.Trigger>
    <DropdownMenu.Portal>
      <DropdownMenu.Content class="menu" side="bottom" align="end" sideOffset={4} collisionPadding={10}>
        {#each safe as item (item.id)}
          <DropdownMenu.Item class="menu-item" textValue={item.label} disabled={item.disabled} onSelect={() => onPick(item.id)}>
            <span class="menu-label">{item.label}</span>
          </DropdownMenu.Item>
        {/each}
        {#if safe.length > 0 && danger.length > 0}<DropdownMenu.Separator class="menu-sep" />{/if}
        {#each danger as item (item.id)}
          <DropdownMenu.Item class="menu-item danger" textValue={item.label} disabled={item.disabled} onSelect={() => onPick(item.id)}>
            <span class="menu-label">{item.label}</span>
          </DropdownMenu.Item>
        {/each}
      </DropdownMenu.Content>
    </DropdownMenu.Portal>
  </DropdownMenu.Root>
{/if}
