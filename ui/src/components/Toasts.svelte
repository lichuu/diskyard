<script lang="ts">
  import { uiState, dismissToast } from '../lib/ui.svelte';
</script>

{#if uiState.toasts.length > 0}
  <div class="toast-region" role="region" aria-label="Notifications" aria-live="polite">
    {#each uiState.toasts as t (t.id)}
      <!-- A tap anywhere on a message dismisses it; the × does the same for keyboards. -->
      <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions -->
      <div class="toast {t.kind}" role={t.kind === 'bad' ? 'alert' : 'status'} onclick={() => dismissToast(t.id)}>
        <span class="toast-msg">{t.message}</span>
        <button
          type="button"
          class="toast-close"
          aria-label="Dismiss notification"
          onclick={() => dismissToast(t.id)}
        >
          ×
        </button>
      </div>
    {/each}
  </div>
{/if}
