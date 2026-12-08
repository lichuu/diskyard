<script lang="ts">
  // The snapshots of one share: what there is, taking one now, deleting one
  // diskyard made, and what the scheduled runs did.
  import { onDestroy, untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { ago, bytes, snapshotRhythm, took, until, whenShort } from '../lib/format';
  import { canChange, confirm, fail, onLive, toast } from '../lib/store.svelte';
  import type { Snapshot, SnapshotList, SnapshotRun, Volume } from '../lib/types';
  import Modal from './Modal.svelte';

  let { share, onclose, onchange }: { share: string; onclose: () => void; onchange?: (v: Volume) => void } = $props();
  const base = `shares/${encodeURIComponent(untrack(() => share))}/snapshots`;

  let view = $state<SnapshotList | null>(null);
  let error = $state('');
  let busy = $state(false);
  let runs = $state<SnapshotRun[] | null>(null);
  let log = $state<{ text: string; truncated: boolean } | null>(null);

  async function load() {
    try {
      view = await api<SnapshotList>('GET', base);
      error = '';
      onchange?.(view.volume);
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
      } else error = a.message;
    }
  }
  load();
  onDestroy(onLive('snapshots', load));

  const vol = $derived(view?.volume);
  const list = $derived(view?.snapshots ?? []);
  const periods: Record<string, string> = { frequent: 'Every 15 minutes', hourly: 'Hourly', daily: 'Daily', weekly: 'Weekly', monthly: 'Monthly' };
  const kindOf = (s: Snapshot) =>
    s.origin === 'manual' ? 'Taken by hand' : s.origin === 'scheduled' ? periods[s.keptAs || s.period] ?? 'Scheduled' : 'Made by something else';
  const tone: Record<string, string> = { ok: 'healthy', warning: 'degraded', failed: 'failed', running: 'unknown' };
  const words: Record<string, string> = { ok: 'Worked', warning: 'Worked, with a warning', failed: 'Failed', running: 'Running' };

  async function take() {
    busy = true;
    try {
      await api('POST', base);
      toast(`Took a snapshot of ${share}`);
      await load();
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
      } else toast(a.message, true);
    }
    busy = false;
  }

  async function remove(s: Snapshot) {
    const ok = await confirm(
      `Delete the snapshot from ${whenShort(s.created)}?`,
      `The files as they were then can no longer be brought back from it${s.usedBytes ? `, and about ${bytes(s.usedBytes)} is freed` : ''}. The files in the share now are not touched.`,
      'Delete snapshot',
    );
    if (!ok) return;
    try {
      await api('DELETE', `${base}/${encodeURIComponent(s.name)}`);
      toast('Deleted the snapshot');
    } catch (err) {
      fail(err);
    }
    load();
  }

  async function history(e: Event) {
    if (!(e.currentTarget as HTMLDetailsElement).open || runs || !vol?.snapshots.schedule) return;
    try {
      runs = (await api<{ runs: SnapshotRun[] | null }>('GET', `${base}/history`)).runs ?? [];
    } catch (err) {
      runs = [];
      fail(err);
    }
    try {
      log = await api<{ text: string; truncated: boolean }>('GET', `${base}/log`);
    } catch (err) {
      log = { text: asApiError(err).message, truncated: false };
    }
  }
</script>

<Modal kind="joblog" label={`Snapshots of ${share}`} {onclose}>
  <div class="bar">
    <h2>Snapshots</h2>
    <div class="spacer"></div>
    <button class="btn quiet" type="button" onclick={onclose}>Close</button>
  </div>
  <div class="body snaps">
    {#if error}
      <p class="error">{error}</p>
    {:else if !view || !vol}
      <p class="muted">Reading the snapshots…</p>
    {:else}
      {@const sn = vol.snapshots}
      <div class="snaphead">
        <div>
          <p><b>{list.length === 1 ? '1 snapshot' : `${list.length} snapshots`} of {share}</b></p>
          <p class="small muted">{[sn.newest ? `Newest ${ago(sn.newest)}` : '', sn.schedule ? `${sn.newest ? 'taken ' : 'Taken '}${snapshotRhythm(sn.schedule.keep).toLowerCase()}` : sn.newest ? 'none on a schedule' : 'None on a schedule'].filter(Boolean).join(', ')}</p>
          {#if sn.schedule && sn.nextRun}<p class="small muted">Next {until(sn.nextRun)}</p>{/if}
        </div>
        {#if canChange() && sn.canSnapshot}
          <button class="btn" type="button" disabled={busy || sn.running} onclick={take}>{busy ? 'Taking a snapshot…' : 'Take a snapshot now'}</button>
        {/if}
      </div>
      {#if sn.startError}<p class="small bad">{sn.startError}</p>{/if}
      {#if sn.listError}<p class="small bad">{sn.listError}</p>{/if}
      {#if sn.lastRun && !['ok', 'running'].includes(sn.lastRun.outcome)}<p class="small bad">The last scheduled run {sn.lastRun.outcome === 'failed' ? 'failed' : 'had a warning'}: {sn.lastRun.result}</p>{/if}

      <details>
        <summary>Getting a file back</summary>
        <p>Each snapshot holds the share’s files as they were at that moment. Copy the file you want out of one; diskyard never rolls a whole share back.</p>
        <dl class="facts">
          <dt>On the server</dt><dd><span class="path">{vol.path}/{vol.snapshotDir}</span></dd>
          {#if vol.previousVersions.enabled}<dt>Over SMB</dt><dd>{vol.previousVersions.where}</dd>{/if}
          {#if vol.nfsSnapshots.enabled}<dt>Over NFS</dt><dd>{vol.nfsSnapshots.where}</dd>{/if}
        </dl>
      </details>

      {#if list.length}
        <ul class="snaplist">
          {#each list as s (s.name)}
            <li>
              <span class="when">{whenShort(s.created)}{#if s.origin === 'other'}<small class="path">{s.name}</small>{/if}</span>
              <span class="kind muted">{kindOf(s)}</span>
              <span class="holds muted" title="What deleting only this snapshot would free">{s.usedBytes != null ? bytes(s.usedBytes) : ''}</span>
              <span class="act">
                {#if canChange() && s.canDelete}
                  <button class="btn quiet danger" type="button" aria-label={`Delete the snapshot from ${whenShort(s.created)}`} onclick={() => remove(s)}>Delete</button>
                {/if}
              </span>
            </li>
          {/each}
        </ul>
        <p class="muted small">Scheduled snapshots are removed as newer ones are taken. One taken by hand stays until you delete it. The size is what deleting that snapshot alone would free.</p>
      {/if}

      <details ontoggle={history}>
        <summary>Schedule and past runs</summary>
        {#if !sn.schedule}
          <p class="muted">No schedule. To have snapshots taken by themselves, add this share to the <span class="path">snapshots</span> list in <span class="path">/etc/diskyard/config.json</span> and restart diskyard. The README has an example.</p>
        {:else}
          <p>Taken {sn.schedule.text}.</p>
          {#if !runs}
            <p class="muted">Reading the history…</p>
          {:else if !runs.length}
            <p class="muted">Nothing has run yet.</p>
          {:else}
            <table class="history">
              <thead><tr><th>Started</th><th>Result</th><th>Took</th><th></th></tr></thead>
              <tbody>
                {#each runs as r (r.started)}
                  <tr>
                    <td>{whenShort(r.started)}{r.trigger === 'catch-up' ? ', caught up' : ''}</td>
                    <td><span class="state {tone[r.outcome] ?? 'unknown'}">{words[r.outcome] ?? r.outcome}</span></td>
                    <td>{r.finished ? took(r.durationSeconds) : ''}</td>
                    <td class="muted">{r.result}</td>
                  </tr>
                {/each}
              </tbody>
            </table>
          {/if}
          {#if log?.text}
            {#if log.truncated}<p class="muted small">Only the end of the log is shown.</p>{/if}
            <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
            <pre class="logtext" tabindex="0" aria-label="Log">{log.text}</pre>
          {/if}
        {/if}
      </details>
    {/if}
  </div>
</Modal>
