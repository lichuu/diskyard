<script lang="ts">
  // Storage tasks as rows. "running" sits near the top of the page and is
  // there only while something runs; "recent" is the finished ones, folded
  // away at the bottom.
  import { api, apiErr, requestError } from '../lib/client';
  import { answerOrder } from '../lib/latest';
  import { opStatusLabel, opStepLabel, progressLabel, progressPercent } from '../lib/storageOps';
  import { toast } from '../lib/ui.svelte';
  import StorageMenu from './StorageMenu.svelte';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import type { components } from '../lib/api.gen';

  type Op = components['schemas']['StorageOperation'];

  interface Props {
    operations: Op[];
    mode: 'running' | 'recent';
    readOnly?: boolean;
    onChanged: () => void;
  }
  let { operations, mode, readOnly = false, onChanged }: Props = $props();

  let shown = $derived(
    mode === 'running' ? operations.filter((o) => o.status === 'running') : operations.filter((o) => o.status !== 'running').slice(0, 8),
  );
  let openId = $state('');
  let detail = $state<Op | null>(null);
  let stopping = $state('');
  let logErr = $state('');
  const order = answerOrder();

  function toggle(op: Op) {
    logErr = '';
    if (openId === op.id) {
      openId = '';
      detail = null;
      return;
    }
    openId = op.id;
    detail = null;
  }

  async function refreshDetail() {
    if (!openId) return;
    const newest = order.ask();
    const id = openId;
    const res = await api.GET('/api/v1/storage/operations/{id}', { params: { path: { id } } }).catch(requestError);
    if (id !== openId || !newest()) return;
    logErr = res.error ? apiErr(res.error) : '';
    if (res.data && res.data.id === openId) detail = res.data;
  }

  // The open log follows the list's updates.
  $effect(() => {
    void operations;
    if (openId) void refreshDetail();
  });

  async function stop(op: Op) {
    if (stopping) return;
    stopping = op.id;
    try {
      const res = await api.POST('/api/v1/storage/operations/{id}/stop', { params: { path: { id: op.id } } }).catch(requestError);
      if (res.error) toast.err(apiErr(res.error));
      else toast.ok(`Stopped: ${op.summary}`);
      onChanged();
    } finally {
      stopping = '';
    }
  }

  function when(ts?: string | null): string {
    if (!ts) return '';
    const d = new Date(ts);
    return Number.isNaN(d.getTime()) ? ts : d.toLocaleString();
  }

  const BAD = new Set(['failed', 'interrupted']);
</script>

{#snippet rows()}
  <ul class="rows ops">
    {#each shown as op (op.id)}
      {const pct = $derived(op.status === 'running' ? progressPercent(op.progress) : null)}
      {const isOpen = $derived(openId === op.id)}
      <li class={['row op-row', { open: isOpen }]} data-op={op.id}>
        <div class="row-line">
          <button class="row-toggle" type="button" aria-expanded={isOpen} aria-controls="op-{op.id}" aria-label="Details of {op.summary}" onclick={() => toggle(op)}>
            <ChevronRight size={15} aria-hidden="true" />
          </button>
          <span class="row-title op-title">{op.summary}</span>
          {#if op.status === 'running'}
            <span class="row-cell op-progress">
              <span
                class={['op-bar', { unknown: pct === null }]}
                role="progressbar"
                aria-label={op.summary}
                aria-valuemin="0"
                aria-valuemax="100"
                aria-valuenow={pct ?? undefined}
              ><span style="width: {pct ?? 100}%"></span></span>
              <span class="muted">{progressLabel(op.progress) || 'Working…'}</span>
            </span>
          {:else}
            <span class="row-cell muted">{when(op.finishedAt || op.startedAt)}</span>
          {/if}
          <span class="row-end">
            {#if op.status !== 'running' && op.status !== 'ok'}
              <span class="badge {BAD.has(op.status) ? 'state broken' : ''}">{opStatusLabel(op.status)}</span>
            {/if}
            {#if op.status === 'running' && !readOnly}
              <StorageMenu
                label="Actions for {op.summary}"
                items={[{ id: 'stop', label: stopping === op.id ? 'Stopping…' : 'Stop', disabled: stopping === op.id }]}
                onPick={() => stop(op)}
              />
            {/if}
          </span>
        </div>
        {#if isOpen}
          <div class="row-detail" id="op-{op.id}">
            <dl class="kv">
              <dt>Started</dt><dd>{when(op.startedAt)}</dd>
              {#if op.finishedAt}<dt>Ended</dt><dd>{when(op.finishedAt)}</dd>{/if}
              {#if opStepLabel(op)}<dt>Now</dt><dd>{opStepLabel(op)}</dd>{/if}
              {#if op.result && op.status !== 'running'}<dt>Result</dt><dd class={{ 'bad-text': op.status !== 'ok' }}>{op.result}</dd>{/if}
            </dl>
            {#if logErr}<div class="notice bad">{logErr}</div>{/if}
            {#if detail}
              <pre class="op-log">{detail.log || 'Nothing written yet.'}</pre>
            {:else if !logErr}
              <span class="muted small">Loading the log…</span>
            {/if}
          </div>
        {/if}
      </li>
    {/each}
  </ul>
{/snippet}

{#if shown.length > 0}
  {#if mode === 'running'}
    <section class="running" aria-labelledby="ops-h">
      <h2 id="ops-h">Running now</h2>
      {@render rows()}
    </section>
  {:else}
    <details class="reveal recent">
      <summary>Recent storage tasks <span class="muted">({shown.length})</span></summary>
      {@render rows()}
    </details>
  {/if}
{/if}

<style>
  .running { margin-bottom: 20px; }
  .running h2 { margin: 0 0 8px; font-size: 15px; font-weight: 600; }
  .recent { margin-top: 24px; }
  .ops { --row-cols: 20px minmax(0, 1.4fr) minmax(0, 1.6fr) auto; }
  .op-title { font-weight: 500; }
  .op-progress { display: grid; grid-template-columns: minmax(60px, 140px) minmax(0, 1fr); gap: 10px; align-items: center; }
  .op-bar { display: block; height: 4px; border-radius: 999px; background: var(--track); overflow: hidden; }
  .op-bar > span { display: block; height: 100%; background: var(--accent); border-radius: 999px; }
  .op-bar.unknown > span { opacity: 0.4; }
  .bad-text { color: var(--bad); }
  .op-log {
    margin: 0;
    max-height: 260px;
    overflow: auto;
    font-family: var(--mono);
    font-size: 12px;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
    padding: 8px 10px;
    border-radius: 6px;
    background: var(--bg);
    border: 1px solid var(--border);
  }
</style>
