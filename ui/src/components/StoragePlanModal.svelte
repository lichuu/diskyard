<script lang="ts">
  import { tick } from 'svelte';
  import {
    canExecutePlan,
    formatStorageStep,
    isPlanExpired,
    planNotes,
    planRequiresTypedPhrase,
    type StoragePlanLike,
  } from '../lib/storage';
  import { fmtBytes } from '../lib/client';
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
  let notes = $derived(plan ? planNotes(plan) : []);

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
          {operation.status === 'running' ? 'Working on it' : operation.status === 'ok' ? 'Done' : 'This did not finish'}
        </h2>
        <StorageOperationView op={operation} showLog={true} />
        {#if operation.status === 'running'}
          <div class="muted" style="font-size: 12.5px;">
            You can close this. It keeps going, and the Storage page shows progress.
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
      <div class="between plan-head">
        <h2 id="storage-plan-title">{plan.summary}</h2>
        {#if plan.destructive}<span class="badge bad">Erases data</span>{/if}
      </div>
      <p id="storage-plan-summary" class="sr-only">{plan.summary}</p>

      {#if expired}
        <div class="notice bad" role="alert" style="margin: 0;">
          This took too long to confirm. Close it and start again.
        </div>
      {/if}

      {#if error}
        <div class="notice bad" role="alert" style="margin: 0;">{error}</div>
      {/if}

      {#if (plan.disks ?? []).length > 0}
        <ul class="plan-disks" aria-label="What happens to each disk">
          {#each plan.disks ?? [] as d (d.device)}
            <li data-fate={d.fate}>
              <span class="badge state {d.fate === 'kept' ? 'on' : 'broken'}">{d.fate === 'kept' ? 'Kept as is' : 'ERASED'}</span>
              <span>
                <strong>{d.model || d.device}</strong>
                <span class="muted small">{fmtBytes(d.sizeBytes)}{d.serial ? `, serial ${d.serial}` : ''}, {d.role === 'parity' ? 'parity' : 'for files'}</span>
              </span>
            </li>
          {/each}
        </ul>
      {/if}

      {#if notes.length > 0}
        {#if plan.destructive}
          <div class="stack" style="gap: 8px;" role="alert">
            {#each notes as warning}
              <div class="notice bad" style="margin: 0;">{warning}</div>
            {/each}
          </div>
        {:else}
          <ul class="plan-notes" role="status">
            {#each notes as warning}<li>{warning}</li>{/each}
          </ul>
        {/if}
      {/if}

      {#if formattedSteps.length > 0}
        <details class="plan-exact" open={plan.destructive}>
          <summary>{formattedSteps.length === 1 ? 'Show the step' : `Show the ${formattedSteps.length} steps`}</summary>
          <ol class="step-list">
            {#each formattedSteps as step, i}
              <li class="step-item">
                <div class="step-head">
                  <span class="step-num">{i + 1}.</span>
                  <span>{step.title}</span>
                </div>
                <pre class="step-code">{step.detail}</pre>
              </li>
            {/each}
          </ol>
        </details>
      {/if}

      {#if requiresPhrase}
        <label class="field">
          <span>Type <code>{plan.confirmPhrase}</code> to confirm</span>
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
          {busy ? 'Starting…' : plan.destructive ? 'Erase and continue' : 'Go ahead'}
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
  .plan-head { align-items: flex-start; gap: 12px; }
  .plan-head h2 { margin: 0; font-size: 17px; line-height: 1.35; }
  .sr-only { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); white-space: nowrap; }
  .plan-disks { margin: 0; padding: 0; list-style: none; display: grid; gap: 6px; }
  .plan-disks li { display: flex; align-items: center; gap: 10px; font-size: 13px; }
  .plan-notes { margin: 0; padding-left: 18px; display: grid; gap: 4px; color: var(--muted); font-size: 13px; }
  .plan-exact > summary { cursor: pointer; color: var(--muted); font-size: 12.5px; }
  .plan-exact[open] > summary { margin-bottom: 8px; }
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
