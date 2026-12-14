<script lang="ts">
  import { api, apiErr } from '../lib/client';
  import { visibleOperations } from '../lib/storageOps';
  import { toast } from '../lib/ui.svelte';
  import StorageOperationView from './StorageOperationView.svelte';
  import type { components } from '../lib/api.gen';

  type Op = components['schemas']['StorageOperation'];

  interface Props {
    operations: Op[];
    readOnly?: boolean;
    onChanged: () => void;
  }
  let { operations, readOnly = false, onChanged }: Props = $props();

  let shown = $derived(visibleOperations(operations, 5));
  let openId = $state('');
  let detail = $state<Op | null>(null);
  let stopping = $state('');

  // The log loads when its reveal opens and follows the list's updates.
  async function onToggle(op: Op, open: boolean) {
    if (!open) {
      if (openId === op.id) {
        openId = '';
        detail = null;
      }
      return;
    }
    openId = op.id;
    await refreshDetail();
  }

  async function refreshDetail() {
    if (!openId) return;
    const res = await api.GET('/api/v1/storage/operations/{id}', { params: { path: { id: openId } } });
    if (res.data && res.data.id === openId) detail = res.data;
  }

  // The open output follows the list's updates.
  $effect(() => {
    void operations;
    if (openId) void refreshDetail();
  });

  async function stop(op: Op) {
    if (stopping) return;
    stopping = op.id;
    try {
      const res = await api.POST('/api/v1/storage/operations/{id}/stop', { params: { path: { id: op.id } } });
      if (res.error) toast.err(apiErr(res.error));
      else toast.ok(`Stopped: ${op.summary}`);
      onChanged();
    } finally {
      stopping = '';
    }
  }
</script>

{#if shown.length > 0}
  <section class="card stack ops" aria-labelledby="ops-h">
    <h2 id="ops-h">Storage tasks</h2>
    {#each shown as op (op.id)}
      <div class="op-row">
        <div class="op-main">
          <StorageOperationView op={openId === op.id && detail ? { ...op, log: detail.log } : op} showLog={false} />
          <details class="reveal" ontoggle={(e) => onToggle(op, (e.currentTarget as HTMLDetailsElement).open)}>
            <summary>Show the log</summary>
            {#if openId === op.id && detail}
              <pre class="op-log">{detail.log || 'Nothing written yet.'}</pre>
            {:else}
              <span class="muted small">Loading…</span>
            {/if}
          </details>
        </div>
        {#if op.status === 'running' && !readOnly}
          <button class="btn" type="button" disabled={stopping === op.id} onclick={() => stop(op)}>
            {stopping === op.id ? 'Stopping…' : 'Stop'}
          </button>
        {/if}
      </div>
    {/each}
  </section>
{/if}

<style>
  .ops { margin-bottom: 16px; gap: 12px; }
  .ops h2 { margin: 0; font-size: 16px; }
  .op-row {
    display: flex;
    gap: 12px;
    align-items: flex-start;
    justify-content: space-between;
    padding-top: 12px;
    border-top: 1px solid var(--border);
  }
  .op-main { display: flex; flex-direction: column; gap: 6px; flex: 1 1 auto; min-width: 0; }
  .op-log {
    margin: 0;
    max-height: 260px;
    overflow: auto;
    font-size: 12px;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
  @media (max-width: 600px) {
    .op-row { flex-direction: column; align-items: stretch; }
    .op-row > .btn { min-height: 40px; }
  }
</style>
