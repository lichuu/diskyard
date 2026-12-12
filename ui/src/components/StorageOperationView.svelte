<script lang="ts">
  import {
    opStatusClass,
    opStatusLabel,
    opStepLabel,
    progressLabel,
    progressPercent,
    type StorageOperationLike,
  } from '../lib/storageOps';

  interface Props {
    op: StorageOperationLike & { log?: string | null };
    showLog?: boolean;
  }
  let { op, showLog = false }: Props = $props();

  let step = $derived(opStepLabel(op));
  let pct = $derived(op.status === 'running' ? progressPercent(op.progress) : null);
  let prog = $derived(op.status === 'running' ? progressLabel(op.progress) : '');

  function when(ts?: string | null): string {
    if (!ts) return '';
    const d = new Date(ts);
    return Number.isNaN(d.getTime()) ? ts : d.toLocaleString();
  }
</script>

<div class="op stack">
  <div class="op-head">
    <span class="badge {opStatusClass(op.status)}">{opStatusLabel(op.status)}</span>
    <strong class="op-summary">{op.summary}</strong>
  </div>
  <div class="muted op-meta">
    Started {when(op.startedAt)}{#if op.finishedAt} · ended {when(op.finishedAt)}{/if}
  </div>
  {#if step}<div class="op-step">{step}</div>{/if}
  {#if op.status === 'running'}
    <div
      class="op-bar {pct === null ? 'unknown' : ''}"
      role="progressbar"
      aria-label={op.summary}
      aria-valuemin="0"
      aria-valuemax="100"
      aria-valuenow={pct ?? undefined}
    >
      <span style="width: {pct ?? 100}%;"></span>
    </div>
    <div class="muted op-meta">{prog || 'Working…'}</div>
  {/if}
  {#if op.result && op.status !== 'running'}
    <div class="op-result {op.status === 'ok' ? '' : 'bad-text'}">{op.result}</div>
  {/if}
  {#if showLog && op.log}
    <pre class="op-log">{op.log}</pre>
  {/if}
</div>

<style>
  .op {
    gap: 6px;
    min-width: 0;
  }
  .op-head {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
  }
  .op-summary {
    font-size: 13.5px;
    overflow-wrap: anywhere;
  }
  .op-meta,
  .op-step,
  .op-result {
    font-size: 12.5px;
    overflow-wrap: anywhere;
  }
  .bad-text {
    color: var(--bad);
  }
  .op-bar {
    height: 8px;
    border-radius: 999px;
    background: var(--surface-2);
    border: 1px solid var(--border);
    overflow: hidden;
  }
  .op-bar span {
    display: block;
    height: 100%;
    background: var(--accent);
    transition: width 0.4s ease;
  }
  .op-bar.unknown span {
    opacity: 0.35;
  }
  .op-log {
    margin: 0;
    max-height: 260px;
    overflow: auto;
    font-size: 12px;
    white-space: pre-wrap;
    overflow-wrap: anywhere;
  }
</style>
