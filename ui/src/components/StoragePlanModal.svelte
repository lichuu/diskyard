<script lang="ts">
  import { tick } from 'svelte';
  import {
    canExecutePlan,
    formatStorageStep,
    isPlanExpired,
    planRequiresTypedPhrase,
    type StoragePlanLike,
  } from '../lib/storage';
  import type { StorageOperationLike } from '../lib/storageOps';
  import StorageOperationView from './StorageOperationView.svelte';

  interface Props {
    plan: StoragePlanLike | null;
    busy?: boolean;
    error?: string;
    onExecute: (confirmPhrase: string) => void | Promise<void>;
    onClose: () => void;
    /** The operation the confirmed plan started: the dialog then follows it. */
    operation?: (StorageOperationLike & { log?: string | null }) | null;
    onStop?: () => void | Promise<void>;
    stopping?: boolean;
  }

  let {
    plan,
    busy = false,
    error = '',
    onExecute,
    onClose,
    operation = null,
    onStop,
    stopping = false,
  }: Props = $props();

  let confirmInput = $state('');
  let nowMs = $state(Date.now());
  let cancelBtn = $state<HTMLButtonElement | null>(null);
  let previousFocus: HTMLElement | null = null;
  let lastPlanId = '';

  let requiresPhrase = $derived(planRequiresTypedPhrase(plan));
  let expired = $derived(isPlanExpired(plan, nowMs));
  let readyToExecute = $derived(!busy && canExecutePlan(plan, confirmInput, nowMs));
  let formattedSteps = $derived((plan?.steps ?? []).map((s) => formatStorageStep(s)));

  function fmtExpiry(expiresAt?: string): string {
    if (!expiresAt) return '';
    const ts = Date.parse(expiresAt);
    if (!Number.isFinite(ts)) return expiresAt;
    const diffSec = Math.round((ts - nowMs) / 1000);
    if (diffSec <= 0) return 'Expired';
    const mins = Math.floor(diffSec / 60);
    const secs = diffSec % 60;
    return mins > 0 ? `Expires in ${mins}m ${secs}s` : `Expires in ${secs}s`;
  }

  $effect(() => {
    const active = plan;
    if (active) {
      if (active.planId !== lastPlanId) {
        lastPlanId = active.planId;
        confirmInput = '';
        nowMs = Date.now();
        previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
        tick().then(() => {
          if (active.destructive) {
            cancelBtn?.focus();
          } else {
            cancelBtn?.focus();
          }
        });
      }
      const timer = setInterval(() => {
        nowMs = Date.now();
      }, 5000);
      return () => clearInterval(timer);
    } else if (lastPlanId) {
      lastPlanId = '';
      confirmInput = '';
      if (previousFocus) {
        const target = previousFocus;
        previousFocus = null;
        target.focus();
      }
    }
  });

  function onKeydown(e: KeyboardEvent) {
    if (!plan || (busy && !operation)) return;
    if (e.key === 'Escape') {
      e.preventDefault();
      onClose();
    }
  }

  function submit(e: SubmitEvent) {
    e.preventDefault();
    if (!plan || !readyToExecute) return;
    const phrase = requiresPhrase ? confirmInput.trim() : plan.confirmPhrase;
    void onExecute(phrase);
  }
</script>

<svelte:window onkeydown={onKeydown} />

{#if plan}
  <div
    class="modal-backdrop"
    role="presentation"
    onclick={(e) => { if (e.target === e.currentTarget && (!busy || operation)) onClose(); }}
  >
    {#if operation}
      <div
        class="modal-card storage-plan-modal stack"
        role="dialog"
        aria-modal="true"
        aria-labelledby="storage-op-title"
      >
        <h2 id="storage-op-title" style="margin: 0;">
          {operation.status === 'running' ? 'Running on the server' : 'Storage operation ended'}
        </h2>
        <StorageOperationView op={operation} showLog={true} />
        {#if operation.status === 'running'}
          <div class="muted" style="font-size: 12.5px;">
            You can close this dialog or the browser: the operation goes on, and the Storage page shows how far it has got.
          </div>
        {/if}
        <div class="row plan-actions">
          {#if operation.status === 'running' && onStop}
            <button type="button" class="btn danger" disabled={stopping} onclick={() => onStop?.()}>
              {stopping ? 'Stopping…' : 'Stop'}
            </button>
          {/if}
          <button bind:this={cancelBtn} type="button" class="btn primary" onclick={onClose}>Close</button>
        </div>
      </div>
    {:else}
    <form
      class="modal-card storage-plan-modal stack"
      role={plan.destructive ? 'alertdialog' : 'dialog'}
      aria-modal="true"
      aria-labelledby="storage-plan-title"
      aria-describedby="storage-plan-summary"
      onsubmit={submit}
    >
      <div class="between">
        <div>
          <h2 id="storage-plan-title" style="margin: 0 0 2px;">Confirm Storage Plan</h2>
          <div class="muted plan-meta">
            <span><code>{plan.action}</code></span>
            <span>·</span>
            <span>{plan.kind.toUpperCase()}</span>
            {#if plan.pool}
              <span>·</span>
              <span><strong>{plan.pool}</strong></span>
            {/if}
            {#if plan.expiresAt}
              <span>·</span>
              <span class={expired ? 'expired-text' : ''}>{fmtExpiry(plan.expiresAt)}</span>
            {/if}
          </div>
        </div>
        <span class="badge {plan.destructive ? 'bad' : 'ok'}">
          {plan.destructive ? 'DESTRUCTIVE' : 'NON-DESTRUCTIVE'}
        </span>
      </div>

      <p id="storage-plan-summary" class="plan-summary">{plan.summary}</p>

      {#if (plan.mountpoints ?? []).length > 0}
        <div class="plan-mountpoints">
          <span class="muted">Mountpoints affected:</span>
          {#each plan.mountpoints ?? [] as mp}
            <code>{mp}</code>
          {/each}
        </div>
      {/if}

      {#if expired}
        <div class="notice bad" role="alert" style="margin: 0;">
          This storage plan has expired. Close this dialog and generate a fresh plan before executing.
        </div>
      {/if}

      {#if error}
        <div class="notice bad" role="alert" style="margin: 0;">{error}</div>
      {/if}

      {#if (plan.warnings ?? []).length > 0}
        <div class="stack" style="gap: 8px;" role={plan.destructive ? 'alert' : 'status'}>
          {#each plan.warnings ?? [] as warning}
            <div class="notice {plan.destructive ? 'bad' : 'warn-notice'}" style="margin: 0;">
              {warning}
            </div>
          {/each}
        </div>
      {/if}

      <div class="stack" style="gap: 8px;">
        <div class="muted" style="font-size: 12.5px; font-weight: 600;">
          Exact changes ({formattedSteps.length} {formattedSteps.length === 1 ? 'step' : 'steps'})
        </div>
        {#if formattedSteps.length === 0}
          <div class="muted" style="font-size: 12.5px;">No commands or file edits listed.</div>
        {:else}
          <ol class="step-list">
            {#each formattedSteps as step, i}
              <li class="step-item">
                <div class="step-head">
                  <span class="step-num">{i + 1}.</span>
                  <span>{step.title}</span>
                  {#if step.kind === 'op'}
                    <span class="badge">diskyardd</span>
                  {/if}
                </div>
                <pre class="step-code">{step.detail}</pre>
              </li>
            {/each}
          </ol>
        {/if}
      </div>

      {#if requiresPhrase}
        <label class="field">
          <span>
            Type <code>{plan.confirmPhrase}</code> to confirm permanent changes
          </span>
          <input
            type="text"
            bind:value={confirmInput}
            placeholder={plan.confirmPhrase}
            autocomplete="off"
            autocapitalize="none"
            spellcheck="false"
            disabled={busy || expired}
            required
          />
        </label>
      {:else}
        <div class="muted" style="font-size: 12.5px;">
          Review the steps above, then confirm to run this non-destructive operation.
        </div>
      {/if}

      <div class="row plan-actions">
        <button
          bind:this={cancelBtn}
          type="button"
          class="btn"
          disabled={busy}
          onclick={onClose}
        >
          Cancel
        </button>
        <button
          type="submit"
          class="btn {plan.destructive ? 'danger' : 'primary'}"
          disabled={!readyToExecute}
        >
          {busy ? 'Executing Plan…' : plan.destructive ? 'Confirm & Execute' : 'Execute Plan'}
        </button>
      </div>
    </form>
    {/if}
  </div>
{/if}

<style>
  .storage-plan-modal {
    max-width: 660px;
  }
  .plan-meta {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    align-items: center;
    font-size: 12px;
  }
  .plan-summary {
    margin: 0;
    font-size: 14px;
    font-weight: 500;
  }
  .plan-mountpoints {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    align-items: center;
    font-size: 12.5px;
  }
  .expired-text {
    color: var(--bad);
    font-weight: 600;
  }
  .warn-notice {
    border-color: var(--warn);
    color: var(--text);
    background: color-mix(in srgb, var(--warn) 12%, transparent);
  }
  .step-list {
    margin: 0;
    padding: 0;
    list-style: none;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .step-item {
    display: flex;
    flex-direction: column;
    gap: 5px;
    padding: 9px 11px;
    border: 1px solid var(--border);
    border-radius: 8px;
    background: var(--bg);
  }
  .step-head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px;
    font-size: 13px;
    font-weight: 500;
  }
  .step-num {
    color: var(--muted);
    font-weight: 600;
  }
  .step-code {
    margin: 0;
    padding: 8px 10px;
    font-size: 12px;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    background: var(--surface);
  }
  .plan-actions {
    justify-content: flex-end;
    margin-top: 4px;
  }
  @media (max-width: 600px) {
    .plan-actions {
      flex-direction: column-reverse;
      align-items: stretch;
    }
    .plan-actions .btn {
      min-height: 40px;
      width: 100%;
    }
  }
</style>
