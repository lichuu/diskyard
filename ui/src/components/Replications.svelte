<script lang="ts">
  // Copies of shares' snapshots on another pool or server: one card each,
  // with the last run, how far the copy is behind, and a run going on.
  // Admins run, stop, edit and remove them; everyone else only looks.
  import { onMount } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { ago, bytes, took, until, whenShort } from '../lib/format';
  import { canChange, confirm, fail, onLive, toast } from '../lib/store.svelte';
  import type { Replication, ReplicationRun, ReplicationsView } from '../lib/types';
  import Modal from './Modal.svelte';
  import ReplicationForm from './ReplicationForm.svelte';

  let { adding = $bindable(false) }: { adding?: boolean } = $props();

  const admin = canChange();
  let view = $state<ReplicationsView | null>(null);
  let error = $state('');

  async function load() {
    try {
      view = await api<ReplicationsView>('GET', 'replications');
      error = '';
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else error = a.message;
    }
  }
  onMount(() => {
    load();
    return onLive('replication', load);
  });
  // A run going on is watched until it ends.
  $effect(() => {
    if (!view?.replications?.some((r) => r.running)) return;
    const t = setTimeout(load, 2000);
    return () => clearTimeout(t);
  });

  const list = $derived(view?.replications ?? []);

  let busy = $state<Record<string, boolean>>({});
  async function act(r: Replication, what: 'run' | 'stop') {
    busy[r.share] = true;
    try {
      await api('POST', `replications/${encodeURIComponent(r.share)}/${what}`);
      toast(what === 'run' ? `Replication of ${r.share} started` : `Stopping replication of ${r.share}`);
      await load();
    } catch (err) {
      fail(err);
    }
    busy[r.share] = false;
  }

  async function remove(r: Replication) {
    const ok = await confirm(
      `Stop replicating ${r.share}?`,
      `Snapshots stop going to ${r.targetText}. The copy there stays until you delete it.`,
      'Stop replicating',
    );
    if (!ok) return;
    try {
      await api('DELETE', `settings/replications/${encodeURIComponent(r.share)}`);
      toast(`${r.share} is no longer replicated`);
    } catch (err) {
      fail(err);
    }
    load();
  }

  let editing = $state<Replication | null>(null);

  // ---- history and log ----
  let showing = $state<string | null>(null);
  let runs = $state<ReplicationRun[] | null>(null);
  let log = $state<{ text: string; truncated: boolean } | null>(null);
  async function open(share: string) {
    showing = share;
    runs = null;
    log = null;
    const p = encodeURIComponent(share);
    try {
      runs = (await api<{ runs: ReplicationRun[] | null }>('GET', `replications/${p}/history`)).runs ?? [];
    } catch (err) {
      fail(err);
      runs = [];
    }
    try {
      log = await api<{ text: string; truncated: boolean }>('GET', `replications/${p}/log`);
    } catch (err) {
      log = { text: asApiError(err).message, truncated: false };
    }
  }

  // ---- words ----
  const kinds: Record<string, string> = { zfs: 'ZFS', btrfs: 'Btrfs' };
  const outcomeWords: Record<string, string> = { ok: 'Worked', warning: 'Finished with a warning', failed: 'Failed', stopped: 'Stopped', running: 'Running' };
  const shortWords: Record<string, string> = { ok: 'Worked', warning: 'Warning', failed: 'Failed', stopped: 'Stopped', running: 'Running' };
  const tone: Record<string, string> = { ok: 'healthy', warning: 'degraded', failed: 'failed', stopped: 'unknown', running: 'unknown' };
  const triggers: Record<string, string> = { manual: ', manual', 'catch-up': ', catch-up', 'after-snapshot': ', after a snapshot' };
  const steps: Record<string, string> = {
    look: 'comparing snapshots',
    snapshot: 'taking a snapshot',
    send: 'sending',
    prune: 'removing old snapshots',
  };

  function span(s: number): string {
    const m = Math.round(s / 60);
    if (m < 2) return 'a minute';
    if (m < 90) return `${m} minutes`;
    const h = Math.round(m / 60);
    if (h < 48) return `${h} hours`;
    return `${Math.round(h / 24)} days`;
  }

  // The state in a word or two, for the chip on the card.
  function chipOf(r: Replication): [string, string] {
    if (r.reason) return ['Can’t run', 'failed'];
    if (r.running) return ['Running', 'unknown'];
    const o = r.lastRun?.outcome;
    if (!r.lastRun) return ['Not run yet', 'unknown'];
    if (o === 'failed') return ['Failed', 'failed'];
    if (r.behind) return ['Behind', 'degraded'];
    if (o === 'stopped') return ['Stopped', 'degraded'];
    if (o === 'warning') return ['Up to date, with a warning', 'degraded'];
    return ['Up to date', 'healthy'];
  }

  function progress(run: ReplicationRun): string {
    const step = steps[run.step] ?? run.step;
    if (run.step !== 'send') return `${step[0].toUpperCase()}${step.slice(1)}…`;
    const what = run.sending ? `Sending ${run.sending}` : 'Sending';
    const amount = run.bytesTotal ? `${bytes(run.bytesSent)} of about ${bytes(run.bytesTotal)}` : run.bytesSent ? `${bytes(run.bytesSent)} so far` : '';
    return `${what}${run.resumed ? ', resumed' : ''}${amount ? `: ${amount}` : '…'}`;
  }

  function sentWords(run: ReplicationRun): string {
    const n = run.sent?.length ?? 0;
    const parts = [n ? `Sent ${n} snapshot${n === 1 ? '' : 's'}${run.bytesSent ? `, ${bytes(run.bytesSent)}` : ''}.` : ''];
    if (run.removed?.length) parts.push(`Removed ${run.removed.length} old snapshot${run.removed.length === 1 ? '' : 's'} from the copy.`);
    return parts.filter(Boolean).join(' ');
  }

  function keepWords(r: Replication): string {
    const k = r.keep;
    if (!k) return 'All kept.';
    const parts = [
      k.frequent ? `${k.frequent} of every 15 minutes` : '',
      k.hourly ? `${k.hourly} hourly` : '',
      k.daily ? `${k.daily} daily` : '',
      k.weekly ? `${k.weekly} weekly` : '',
      k.monthly ? `${k.monthly} monthly` : '',
    ].filter(Boolean);
    return parts.length ? `Keeps ${parts.join(', ')}. Older ones are removed.` : 'All kept.';
  }
</script>

<h2 class="section" id="copies">Replication</h2>
<p class="muted replintro">Sends a share’s snapshots to another pool or server. Each run sends only what changed. <a href="#/help/replication">Help</a></p>

{#if error}
  <div class="notice"><strong>Couldn’t load replications.</strong><span>{error}</span></div>
{:else if !view}
  <p class="muted">Loading…</p>
{:else}
  {#if view.settingsError}
    <div class="notice"><strong>Couldn’t load the replications set up here.</strong><span>{view.settingsError}</span></div>
  {/if}
  {#if !list.length}
    <p class="muted small">{admin ? 'No shares are replicated yet. Use Add a backup to set one up.' : 'No shares are replicated.'}</p>
  {:else}
    <div class="pools">
      {#each list as r (r.share)}
        {@const [word, chip] = chipOf(r)}
        {@const last = r.lastRun}
        <section class="pool repl" aria-label={`Replication of ${r.share}`}>
          <header>
            <h3>{r.share}</h3>
            {#if r.kind}<span class="tag">{kinds[r.kind] ?? r.kind}</span>{/if}
            <span class="state {chip}">{word}</span>
          </header>
          <p>To <span class="path">{r.targetText}</span></p>
          {#if r.reason}<p class="small bad">{r.reason}</p>{/if}
          <!-- A failed run's problem is its result, shown under Last run. -->
          {#each (r.problems ?? []).filter((p) => !(last?.outcome === 'failed' && last.result && p.includes(last.result.slice(0, 40)))) as p (p)}<p class="small bad">{p}</p>{/each}
          {#if r.startError && !(r.problems ?? []).some((p) => p.includes(r.startError))}<p class="small bad">{r.startError}</p>{/if}

          <details class="where">
            <summary>Where it goes</summary>
            <dl>
              <dt>Server</dt><dd>{r.server}</dd>
              <dt>{r.target.dataset ? 'Dataset' : 'Folder'}</dt><dd class="path">{r.target.dataset || r.target.path}</dd>
              {#if r.target.host}<dt>As</dt><dd>{r.target.user}{r.target.port && r.target.port !== 22 ? `, port ${r.target.port}` : ''}</dd>{/if}
              <dt>Old snapshots</dt><dd>{keepWords(r)}</dd>
              {#if r.limitKiB}<dt>Speed</dt><dd>Up to {bytes(r.limitKiB * 1024)}/s</dd>{/if}
              {#if admin}
                <dt>Set</dt><dd>{r.source === 'page' ? 'On this page' : 'In the config file, so it can’t be edited here.'}</dd>
              {/if}
            </dl>
          </details>

          <div class="job">
          {#if r.running && last}
            <div class="replrun" role="status">
              <p class="working">{progress(last)}</p>
              {#if last.step === 'send' && last.bytesTotal}
                <progress max={last.bytesTotal} value={Math.min(last.bytesSent, last.bytesTotal)} aria-label={`Sent so far: ${r.share}`}></progress>
              {/if}
            </div>
          {/if}

          <dl class="facts">
            <dt>Runs</dt>
            <dd>
              <span>{r.schedule.text}</span>
              {#if r.nextRun && !r.running && !r.schedule.afterSnapshots}<span class="muted">next {until(r.nextRun)}</span>{/if}
            </dd>

            <dt>Last run</dt>
            <dd>
              {#if last && !r.running}
                <span class="state {tone[last.outcome] ?? 'unknown'}">{outcomeWords[last.outcome] ?? last.outcome}</span>
                <span class="muted">{ago(last.started)}{last.finished ? `, took ${took(last.durationSeconds)}` : ''}</span>
                {#if last.outcome === 'ok' && sentWords(last)}<span class="detail muted">{sentWords(last)}</span>
                {:else if last.result && last.outcome !== 'ok'}<span class="detail {last.outcome === 'failed' ? 'bad' : 'muted'}">{last.result}</span>{/if}
              {:else if r.running && last}
                <span class="muted">Started {ago(last.started)}</span>
              {:else}
                <span class="muted">Not run yet</span>
              {/if}
            </dd>

            <dt>The copy</dt>
            <dd>
              {#if r.there?.time}
                <span>Has the snapshot from {whenShort(r.there.time)}</span>
                {#if r.behindSeconds != null && r.behindSeconds >= 120}
                  <span class={r.behind ? 'bad' : 'muted'}>{span(r.behindSeconds)} behind</span>
                {:else if r.behindSeconds != null}
                  <span class="muted">has everything</span>
                {/if}
              {:else}
                <span class="muted">Nothing sent yet</span>
              {/if}
            </dd>
          </dl>
          {#if r.encrypted}
            <p class="small muted">{r.share} is sent encrypted, and the copy can’t be opened without its key. Keep a copy of the key off this server.</p>
          {/if}

          {#if admin}
            <div class="actions">
              {#if r.running}
                <button class="btn" type="button" disabled={busy[r.share]} onclick={() => act(r, 'stop')} aria-label={`Stop: replication of ${r.share}`}>Stop</button>
              {:else}
                <button class="btn" type="button" disabled={busy[r.share] || !!r.reason} onclick={() => act(r, 'run')} aria-label={`Run now: replication of ${r.share}`}>Run now</button>
              {/if}
              {#if r.source === 'page'}
                <button class="btn" type="button" onclick={() => (editing = r)} aria-label={`Edit: replication of ${r.share}`}>Edit</button>
                <button class="btn danger" type="button" disabled={r.running} onclick={() => remove(r)} aria-label={`Remove: replication of ${r.share}`}>Remove</button>
              {/if}
              <button class="btn quiet" type="button" onclick={() => open(r.share)}>History and log</button>
            </div>
          {/if}
          </div>
        </section>
      {/each}
    </div>
  {/if}
{/if}

{#if adding || editing}
  <ReplicationForm editing={editing} taken={list.map((r) => r.share)} onclose={() => { adding = false; editing = null; }} onsaved={load} />
{/if}

{#if showing}
<Modal kind="joblog" label={`History of the replication of ${showing}`} onclose={() => (showing = null)}>
  <div class="bar">
    <h2>{showing}</h2>
    <div class="spacer"></div>
    <button class="btn quiet" type="button" onclick={() => (showing = null)}>Close</button>
  </div>
  <div class="body">
    {#if !runs}
      <p class="muted">Loading…</p>
    {:else if runs.length}
      <table class="history">
        <thead><tr><th>Started</th><th>Result</th><th>Took</th><th></th></tr></thead>
        <tbody>
          {#each runs as h (h.started)}
            <tr>
              <td>{whenShort(h.started)}{triggers[h.trigger] ?? ''}</td>
              <td><span class="state {tone[h.outcome] ?? 'unknown'}">{shortWords[h.outcome] ?? h.outcome}</span></td>
              <td>{h.finished ? took(h.durationSeconds) : ''}</td>
              <td class="muted">{h.outcome === 'ok' ? sentWords(h) || h.result : h.result}</td>
            </tr>
          {/each}
        </tbody>
      </table>
    {:else}
      <p class="muted">No runs yet.</p>
    {/if}
    <h3 class="loghead">Last run’s log</h3>
    {#if !log}
      <p class="muted">Loading…</p>
    {:else if !log.text}
      <p class="muted">No log yet.</p>
    {:else}
      {#if log.truncated}<p class="muted small">Showing the end of the log.</p>{/if}
      <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
      <pre class="logtext" tabindex="0" aria-label="Log">{log.text}</pre>
    {/if}
  </div>
</Modal>
{/if}
