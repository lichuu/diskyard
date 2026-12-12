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

  async function toggleOutput(op: Op) {
    if (openId === op.id) {
      openId = '';
      detail = null;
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
  <div class="card stack" style="margin-bottom: 16px; gap: 12px;">
    <div>
      <h2 style="margin: 0 0 2px;">Storage operations</h2>
      <div class="muted" style="font-size: 12.5px;">
        They run on the server: closing this page does not stop them.
      </div>
    </div>
    {#each shown as op (op.id)}
      <div class="op-row">
        <StorageOperationView op={openId === op.id && detail ? { ...op, log: detail.log } : op} showLog={openId === op.id} />
        <div class="op-actions">
          <button class="btn sm" type="button" onclick={() => toggleOutput(op)}>
            {openId === op.id ? 'Hide output' : 'Output'}
          </button>
          {#if op.status === 'running' && !readOnly}
            <button class="btn sm danger" type="button" disabled={stopping === op.id} onclick={() => stop(op)}>
              {stopping === op.id ? 'Stopping…' : 'Stop'}
            </button>
          {/if}
        </div>
      </div>
    {/each}
  </div>
{/if}

<style>
  .op-row {
    display: flex;
    gap: 12px;
    align-items: flex-start;
    justify-content: space-between;
    padding-top: 10px;
    border-top: 1px solid var(--border);
  }
  .op-row > :global(.op) {
    flex: 1 1 auto;
  }
  .op-actions {
    display: flex;
    gap: 6px;
    flex: 0 0 auto;
  }
  @media (max-width: 600px) {
    .op-row {
      flex-direction: column;
      align-items: stretch;
    }
    .op-actions .btn {
      flex: 1 1 0;
      min-height: 40px;
    }
  }
</style>
