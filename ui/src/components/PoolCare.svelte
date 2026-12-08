<script lang="ts">
  // The routine operations of one pool: a scrub, a check or a sync, started
  // here or on a schedule, with what the last one found.
  import { api, asApiError } from '../lib/api';
  import { canChange, confirm, fail, toast } from '../lib/store.svelte';
  import { ago, scheduleText, took, until, whenShort } from '../lib/format';
  import type { Pool, PoolOperation, PoolRecord } from '../lib/types';
  import Modal from './Modal.svelte';

  let { pool, changed }: { pool: Pool; changed: () => void } = $props();

  let busy = $state(false);
  let showing = $state(false);
  let which = $state('');
  let runs = $state<PoolRecord[]>([]);
  let log = $state<{ text: string; truncated: boolean } | null>(null);

  const ops = $derived(pool.operations ?? []);
  const running = $derived(pool.running ?? null);
  const at = $derived(`storage/pools/${encodeURIComponent(pool.name)}`);

  const words: Record<string, string> = { ok: 'No errors', errors: 'Found errors', failed: 'Failed', refused: 'Not run', stopped: 'Stopped', running: 'Running' };
  const tone: Record<string, string> = { ok: 'healthy', errors: 'failed', failed: 'failed', refused: 'degraded', stopped: 'unknown', running: 'unknown' };
  const doing: Record<string, string> = { scrub: 'Scrubbing', check: 'Checking', sync: 'Syncing' };
  const steps: Record<string, string> = { starting: 'starting', diff: 'looking at what changed', scrub: '', scrubbing: '', sync: '', syncing: '', check: '', checking: '', finished: 'finishing' };
  const label = (name: string) => ops.find((o) => o.name === name)?.label ?? name;

  // A sync that was refused by its guards can be started anyway, by hand.
  const refused = (o: PoolOperation) => pool.kind === 'snapraid' && o.name === 'sync' && o.lastRun?.outcome === 'refused';

  async function start(o: PoolOperation, force = false) {
    if (force && !(await confirm('Sync anyway?', `${o.lastRun?.result ?? ''} Syncing makes parity match the disks as they are now, so files that are gone can no longer be recovered from parity. Do this only if the change was meant.`.trim(), 'Sync anyway'))) return;
    busy = true;
    try {
      await api('POST', `${at}/${encodeURIComponent(o.name)}`, force ? { force: true } : undefined);
      toast(`${o.label} of ${pool.name} started`);
      changed();
    } catch (err) {
      fail(err);
    }
    busy = false;
  }

  async function stop() {
    if (!running) return;
    const what = label(running.operation).toLowerCase();
    if (!(await confirm(`Stop the ${what} of ${pool.name}?`, `What it has covered so far is kept; the next ${what} starts over.`, `Stop the ${what}`))) return;
    busy = true;
    try {
      await api('POST', `${at}/stop`);
      toast(`Stopping the ${what} of ${pool.name}`);
      changed();
    } catch (err) {
      fail(err);
    }
    busy = false;
  }

  async function loadLog() {
    log = null;
    try {
      log = await api<{ text: string; truncated: boolean }>('GET', `${at}/log?operation=${encodeURIComponent(which)}`);
    } catch (err) {
      log = { text: asApiError(err).message, truncated: false };
    }
  }

  async function open() {
    showing = true;
    which = running?.operation ?? ops[0]?.name ?? '';
    loadLog();
    try {
      runs = (await api<{ runs: PoolRecord[] | null }>('GET', `${at}/history`)).runs ?? [];
    } catch (err) {
      fail(err);
    }
  }

  // Who started something: a person's name, or "the key NAME" for an API key.
  const who = (by: string) => (by.startsWith('key:') ? `the key ${by.slice(4)}` : by);

  function how(r: PoolRecord): string {
    if (r.trigger === 'manual') return r.by ? `, by ${who(r.by)}` : ', by hand';
    return r.trigger === 'catch-up' ? ', caught up' : '';
  }
</script>

{#if ops.length}
  <div class="job care">
    {#if pool.maintenanceError}<p class="small bad">{pool.maintenanceError}</p>{/if}

    {#if running}
      <div class="progress" role="status">
        <p class="working">{doing[running.operation] ?? label(running.operation)} now{running.percent != null ? `: ${Math.floor(running.percent)}% done` : steps[running.step] ? `: ${steps[running.step]}` : ''}{running.trigger === 'manual' && running.by ? `, started by ${who(running.by)}` : ''}</p>
        {#if running.percent != null}<div class="meter" role="img" aria-label={`${Math.floor(running.percent)}% done`}><span style:width={`${Math.min(100, running.percent)}%`}></span></div>{/if}
      </div>
    {/if}

    <dl class="facts">
      {#each ops as o (o.name)}
        <dt>{o.label}</dt>
        <dd>
          {#if o.schedule}
            <span>{scheduleText(o.schedule)}</span>{#if o.nextRun && running?.operation !== o.name}<span class="muted">next {until(o.nextRun)}</span>{/if}
          {:else}
            <span class="muted">Only when started here</span>
          {/if}
          {#if o.lastRun && o.lastRun.outcome !== 'running'}
            <span class="detail">
              <span class="state {tone[o.lastRun.outcome] ?? 'unknown'}">{words[o.lastRun.outcome] ?? o.lastRun.outcome}</span>
              <span class="muted">{ago(o.lastRun.finished ?? o.lastRun.started)}{o.lastRun.finished && o.lastRun.outcome !== 'refused' ? `, took ${took(o.lastRun.durationSeconds)}` : ''}</span>
            </span>
            {#if o.lastRun.outcome !== 'ok'}<span class="detail {o.lastRun.outcome === 'stopped' ? 'muted' : 'bad'}">{o.lastRun.result}</span>{/if}
          {:else if !o.lastRun}
            <span class="detail muted">Not run by diskyard yet</span>
          {/if}
          {#if o.startError}<span class="detail bad">{o.startError}</span>{/if}
          {#if !o.canStart && o.reason && !running}<span class="detail muted">{o.reason}</span>{/if}
        </dd>
      {/each}
    </dl>

    <div class="actions">
      {#if canChange()}
        {#if running}
          <button class="btn" type="button" disabled={busy || !running.canStop} title={running.canStop ? undefined : running.stopReason} onclick={stop}>Stop the {label(running.operation).toLowerCase()}</button>
        {:else}
          {#each ops as o (o.name)}
            <button class="btn" type="button" disabled={busy || !o.canStart} onclick={() => start(o)}>{o.label} now</button>
            {#if refused(o) && o.canStart}<button class="btn" type="button" disabled={busy} onclick={() => start(o, true)}>Sync anyway</button>{/if}
          {/each}
        {/if}
      {/if}
      <button class="btn quiet" type="button" onclick={open}>History and log</button>
    </div>
  </div>
{/if}

{#if showing}
<Modal kind="joblog" label={`History of ${pool.name}`} onclose={() => (showing = false)}>
  <div class="bar">
    <h2>{pool.name}</h2>
    <div class="spacer"></div>
    <button class="btn quiet" type="button" onclick={() => (showing = false)}>Close</button>
  </div>
  <div class="body">
    {#if runs.length}
      <table class="history">
        <thead><tr><th>Started</th><th>What</th><th>Result</th><th>Took</th><th></th></tr></thead>
        <tbody>
          {#each runs as r (r.started + r.operation)}
            <tr>
              <td>{whenShort(r.started)}</td>
              <td>{label(r.operation)}{how(r)}{r.force ? ', anyway' : ''}</td>
              <td><span class="state {tone[r.outcome] ?? 'unknown'}">{words[r.outcome] ?? r.outcome}</span></td>
              <td>{r.finished && r.outcome !== 'refused' ? took(r.durationSeconds) : ''}</td>
              <td class="muted">{r.result}</td>
            </tr>
          {/each}
        </tbody>
      </table>
    {:else}
      <p class="muted">diskyard has not run anything on this pool yet.</p>
    {/if}

    <div class="logpick">
      {#each ops as o (o.name)}
        <button class="btn quiet" type="button" aria-pressed={which === o.name} onclick={() => { which = o.name; loadLog(); }}>Last {o.label.toLowerCase()}</button>
      {/each}
    </div>
    {#if !log}
      <p class="muted">Reading the log…</p>
    {:else if !log.text}
      <p class="muted">No log yet.</p>
    {:else}
      {#if log.truncated}<p class="muted small">Only the end of the log is shown.</p>{/if}
      <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
      <pre class="logtext" tabindex="0" aria-label="Log">{log.text}</pre>
    {/if}
  </div>
</Modal>
{/if}
