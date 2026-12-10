<script lang="ts">
  // The snapshots of one share: what there is, taking one now, deleting one
  // diskyard made, what the scheduled runs did, and browsing one to put a
  // file or folder back (admins only: file names are not for viewers).
  import { onDestroy, untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { ago, bytes, snapshotRhythm, took, until, whenShort } from '../lib/format';
  import { canChange, confirm, fail, onLive, toast, ui } from '../lib/store.svelte';
  import type { Replication, RestoreRecord, Snapshot, SnapshotEntry, SnapshotFiles, SnapshotList, SnapshotRun, Volume } from '../lib/types';
  import Modal from './Modal.svelte';
  import SnapshotSchedule from './SnapshotSchedule.svelte';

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

  // The share's replication, in one line: null when it has none, undefined
  // while reading or when it could not be read.
  let replica = $state<Replication | null | undefined>(undefined);
  async function readReplica() {
    if (!ui.session?.features?.replication) return;
    try {
      replica = await api<Replication>('GET', `replications/${encodeURIComponent(share)}`);
    } catch (err) {
      replica = asApiError(err).status === 404 ? null : undefined;
    }
  }
  readReplica();
  onDestroy(onLive('replication', readReplica));
  function replicaWords(r: Replication): [string, boolean] {
    if (r.reason) return [r.reason, true];
    if (r.running) return ['a run is going on now', false];
    if (!r.lastRun) return ['not run yet', false];
    const o = r.lastRun.outcome;
    if (o === 'failed') return [`the last run failed, ${ago(r.lastRun.started)}`, true];
    if (r.behind) return [`behind; the last run was ${ago(r.lastRun.started)}`, true];
    return [`last run ${ago(r.lastRun.started)}${o === 'stopped' ? ', stopped' : ''}`, false];
  }

  onDestroy(
    onLive('snapshots', () => {
      load();
      if (canChange()) readRestore();
    }),
  );

  // ---- browsing a snapshot and restoring from it
  let browsing = $state<Snapshot | null>(null);
  let folder = $state('');
  let files = $state<SnapshotFiles | null>(null);
  let filesError = $state('');
  let latest = $state<RestoreRecord | null>(null);
  let poll: ReturnType<typeof setInterval> | undefined;
  const running = $derived(latest?.outcome === 'running');
  const join = (dir: string, name: string) => (dir ? `${dir}/${name}` : name);

  // settle takes the latest restore; one that was running and has now
  // finished says how it went.
  function settle(r: RestoreRecord | null) {
    const was = latest;
    latest = r;
    if (was?.outcome === 'running' && r && r.started === was.started && r.outcome !== 'running') toast(r.result, r.outcome === 'failed');
    if (r?.outcome === 'running' && !poll) poll = setInterval(readRestore, 1500);
    if (r?.outcome !== 'running' && poll) {
      clearInterval(poll);
      poll = undefined;
    }
  }
  async function readRestore() {
    try {
      settle((await api<{ restore: RestoreRecord | null }>('GET', `shares/${encodeURIComponent(share)}/restore`)).restore);
    } catch (err) {
      if (asApiError(err).status === 401) {
        onclose();
        fail(err);
      }
    }
  }
  if (canChange()) readRestore();
  onDestroy(() => poll && clearInterval(poll));

  async function open(s: Snapshot, path: string) {
    if (browsing?.name !== s.name) files = null;
    browsing = s;
    filesError = '';
    try {
      const f = await api<SnapshotFiles>('GET', `${base}/${encodeURIComponent(s.name)}/files?path=${encodeURIComponent(path)}`);
      files = f;
      folder = path;
      settle(f.restore);
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        onclose();
        fail(a);
      } else filesError = a.message;
    }
  }
  function back() {
    browsing = null;
    files = null;
    folder = '';
    filesError = '';
  }

  // "1 March 02:00": when a snapshot was taken, for sentences.
  const dayTime = (iso: string) => new Date(iso).toLocaleString(undefined, { day: 'numeric', month: 'long', hour: '2-digit', minute: '2-digit' });
  const kindWords: Record<string, string> = { folder: 'Folder', file: 'File', link: 'Link', other: 'Other' };

  async function restore(e: SnapshotEntry) {
    const s = browsing;
    if (!s) return;
    const path = join(folder, e.name);
    const into = folder ? folder.slice(folder.lastIndexOf('/') + 1) : share;
    const ok = await confirm(
      `Restore ${e.name}?`,
      `${e.name} from ${dayTime(files?.taken ?? s.created)} will be put back in ${into}. Nothing that is there now is changed.`,
      'Restore',
    );
    if (!ok) return;
    try {
      settle(await api<RestoreRecord>('POST', `${base}/${encodeURIComponent(s.name)}/restore`, { path }));
    } catch (err) {
      fail(err);
    }
  }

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
    <h2>{browsing ? 'Snapshot' : 'Snapshots'}</h2>
    <div class="spacer"></div>
    <button class="btn quiet" type="button" onclick={onclose}>Close</button>
  </div>
  <div class="body snaps">
    {#if error}
      <p class="error">{error}</p>
    {:else if !view || !vol}
      <p class="muted">Reading the snapshots…</p>
    {:else if browsing}
      {@const taken = files?.taken ?? browsing.created}
      {@const parts = folder ? folder.split('/') : []}
      <nav class="crumbs" aria-label="Where in the snapshot">
        <button class="btn quiet" type="button" onclick={back}>All snapshots</button>
        <span aria-hidden="true">/</span>
        {#if parts.length}
          <button class="btn quiet" type="button" onclick={() => browsing && open(browsing, '')}>{share}</button>
        {:else}
          <span aria-current="page">{share}</span>
        {/if}
        {#each parts as p, i (i)}
          <span aria-hidden="true">/</span>
          {#if i < parts.length - 1}
            <button class="btn quiet" type="button" onclick={() => browsing && open(browsing, parts.slice(0, i + 1).join('/'))}>{p}</button>
          {:else}
            <span aria-current="page">{p}</span>
          {/if}
        {/each}
      </nav>
      <p class="small muted">As it was {ago(taken)}, on {whenShort(taken)}. Read-only.</p>
      {#if latest}
        <p class="small {latest.outcome === 'failed' ? 'bad' : 'muted'}" aria-live="polite">
          {latest.outcome === 'running' ? `Restoring ${latest.path}…` : `Last restore, ${ago(latest.finished ?? latest.started)}: ${latest.result}`}
        </p>
      {/if}
      {#if filesError}
        <p class="error">{filesError}</p>
      {:else if !files}
        <p class="muted">Reading the snapshot…</p>
      {:else if !files.entries?.length}
        <p class="muted">This folder is empty in the snapshot.</p>
      {:else}
        <ul class="snaplist filelist">
          {#each files.entries as e (e.name)}
            {@const here = running && latest?.snapshot === browsing.name && latest?.path === join(folder, e.name)}
            <li>
              <span class="name">
                {#if e.kind === 'folder'}
                  <button class="open" type="button" onclick={() => browsing && open(browsing, join(folder, e.name))}>{e.name}</button>
                {:else}
                  {e.name}
                {/if}
                {#if e.kind === 'link'}<small class="path">to {e.target}</small>{/if}
              </span>
              <span class="meta muted">
                <span class="kind">{kindWords[e.kind] ?? e.kind}</span>
                <span class="mod">{e.modified ? whenShort(e.modified) : ''}</span>
                <span class="size">{e.kind === 'file' ? bytes(e.sizeBytes) : ''}</span>
              </span>
              <span class="act">
                {#if here}
                  <span class="state unknown">Restoring…</span>
                {:else if e.canRestore}
                  <button class="btn quiet" type="button" disabled={running} aria-label={`Restore ${e.name}`} onclick={() => restore(e)}>Restore</button>
                {/if}
              </span>
            </li>
          {/each}
        </ul>
        {#if files.more || files.entries.length < files.total}
          <p class="muted small">Showing the first {files.entries.length} of {files.more ? `more than ${files.total}` : files.total}.</p>
        {/if}
      {/if}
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
      {#if replica}
        {@const [w, bad] = replicaWords(replica)}
        <p class="small replline {bad ? 'bad' : 'muted'}">Replicated to <span class="path">{replica.targetText}</span>: {w}. <a href="#/backups">See replication</a></p>
      {:else if replica === null && canChange() && sn.canSnapshot}
        <p class="small muted replline">Not replicated to another server. <a href="#/backups">Set it up on the Backups page</a></p>
      {/if}
      {#if sn.startError}<p class="small bad">{sn.startError}</p>{/if}
      {#if sn.listError}<p class="small bad">{sn.listError}</p>{/if}
      {#if sn.lastRun && !['ok', 'running'].includes(sn.lastRun.outcome)}<p class="small bad">The last scheduled run {sn.lastRun.outcome === 'failed' ? 'failed' : 'had a warning'}: {sn.lastRun.result}</p>{/if}
      {#if latest?.outcome === 'running'}<p class="small muted" aria-live="polite">Restoring {latest.path} from the snapshot of {whenShort(latest.taken ?? latest.started)}…</p>{/if}

      <details>
        <summary>Getting a file back</summary>
        <p>Each snapshot holds the files as they were then. {canChange() ? 'Browse one to put a file or folder back, or copy' : 'Copy'} what you need out of one; diskyard never rolls a share back.</p>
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
                {#if canChange()}
                  <button class="btn quiet" type="button" aria-label={`Browse the snapshot from ${whenShort(s.created)}`} onclick={() => open(s, '')}>Browse</button>
                {/if}
                {#if canChange() && s.canDelete}
                  <button class="btn quiet danger" type="button" aria-label={`Delete the snapshot from ${whenShort(s.created)}`} onclick={() => remove(s)}>Delete</button>
                {/if}
              </span>
            </li>
          {/each}
        </ul>
        <p class="muted small">Scheduled snapshots go as newer ones come. One taken by hand stays until you delete it. Size is what deleting it alone would free.</p>
      {/if}

      <details ontoggle={history}>
        <summary>Schedule and past runs</summary>
        <SnapshotSchedule {share} volume={vol} onchange={(v) => { if (view) view.volume = v; runs = v.snapshots.schedule ? (runs ?? []) : null; onchange?.(v); }} />
        {#if sn.schedule}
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
