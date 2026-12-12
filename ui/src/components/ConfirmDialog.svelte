<script lang="ts">
  import { tick } from 'svelte';
  import { uiState, resolveConfirm } from '../lib/ui.svelte';

  let cancelBtn = $state<HTMLButtonElement | null>(null);
  let confirmBtn = $state<HTMLButtonElement | null>(null);
  let previousFocus: HTMLElement | null = null;

  $effect(() => {
    const active = uiState.confirm;
    if (active) {
      previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      tick().then(() => {
        if (active.danger) cancelBtn?.focus();
        else confirmBtn?.focus();
      });
    } else if (previousFocus) {
      const target = previousFocus;
      previousFocus = null;
      target.focus();
    }
  });

  function onKeydown(e: KeyboardEvent) {
    if (!uiState.confirm) return;
    if (e.key === 'Escape') {
      e.preventDefault();
      resolveConfirm(false);
    }
  }
</script>

<svelte:window onkeydown={onKeydown} />

{#if uiState.confirm}
  {@const dlg = uiState.confirm}
  <div
    class="modal-backdrop"
    role="presentation"
    onclick={(e) => { if (e.target === e.currentTarget) resolveConfirm(false); }}
  >
    <div
      class="modal-card stack"
      role="alertdialog"
      aria-modal="true"
      aria-labelledby="confirm-dialog-title"
      aria-describedby="confirm-dialog-message"
    >
      <div class="between">
        <h2 id="confirm-dialog-title" style="margin: 0;">{dlg.title}</h2>
        {#if dlg.danger}<span class="badge bad">Confirm action</span>{/if}
      </div>
      <p id="confirm-dialog-message" class="muted" style="margin: 0; color: var(--text);">
        {dlg.message}
      </p>
      <div class="row" style="justify-content: flex-end; margin-top: 4px;">
        <button
          bind:this={cancelBtn}
          type="button"
          class="btn"
          onclick={() => resolveConfirm(false)}
        >
          {dlg.cancelLabel || 'Cancel'}
        </button>
        <button
          bind:this={confirmBtn}
          type="button"
          class="btn {dlg.danger ? 'danger' : 'primary'}"
          onclick={() => resolveConfirm(true)}
        >
          {dlg.confirmLabel || 'Confirm'}
        </button>
      </div>
    </div>
  </div>
{/if}
