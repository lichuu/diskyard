<script lang="ts">
  import type { HTMLInputAttributes } from 'svelte/elements';

  // The accessible name is the label alone; the hint stays visible below.
  let { label, value = $bindable(), hint = '', ...rest }: { label: string; value: string; hint?: string } & HTMLInputAttributes = $props();
</script>

<label class="field">
  <span>{label}</span>
  <input type="text" aria-label={label} bind:value spellcheck="false" autocomplete="off" {...rest} />
  {#if hint}<span class="hint">{hint}</span>{/if}
</label>
