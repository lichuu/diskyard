<script lang="ts">
  import { uiState, dismissToast } from '../lib/ui.svelte';
</script>

{#if uiState.toasts.length > 0}
  <div class="toast-region" role="region" aria-label="Notifications" aria-live="polite">
    {#each uiState.toasts as t (t.id)}
      <div class="toast {t.kind}" role={t.kind === 'bad' ? 'alert' : 'status'}>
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
