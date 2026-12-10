<script lang="ts">
  // Getting a file or folder back from a restic backup: its snapshots, one
  // folder of one at a time, where what is restored goes, and the restore
  // itself with its progress (admins only, like the snapshot browser).
  import { onDestroy, untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { ago, bytes, whenShort } from '../lib/format';
  import { confirm, fail, toast } from '../lib/store.svelte';
  import type { BackupFiles, BackupRestoreRecord, BackupSnapshots, ResticSnapshot, SnapshotEntry } from '../lib/types';
  import FolderPicker from './FolderPicker.svelte';
  import Modal from './Modal.svelte';

  let { backup, roots, onclose }: { backup: string; roots: string[]; onclose: () => void } = $props();
  const base = `backups/${encodeURIComponent(untrack(() => backup))}`;

  let view = $state<BackupSnapshots | null>(null);
  let error = $state('');

  function failed(err: unknown, show: (m: string) => void) {
    const a = asApiError(err);
    if (a.status === 401) {
      onclose();
      fail(a);
    } else show(a.message);
  }

  async function load() {
    try {
      view = await api<BackupSnapshots>('GET', `${base}/snapshots`);
      error = '';
      settle(view.restore);
    } catch (err) {
      failed(err, (m) => (error = m));
    }
  }
  load();

  // ---- the latest restore, watched while it runs
  let latest = $state<BackupRestoreRecord | null>(null);
  let startError = $state('');
  let poll: ReturnType<typeof setInterval> | undefined;
  const running = $derived(latest?.outcome === 'running');

  function settle(r: BackupRestoreRecord | null) {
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
      settle((await api<{ restore: BackupRestoreRecord | null }>('GET', `${base}/restore`)).restore);
    } catch (err) {
      if (asApiError(err).status === 401) {
        onclose();
        fail(err);
      }
    }
  }
  onDestroy(() => poll && clearInterval(poll));

  // ---- browsing one snapshot
  let browsing = $state<ResticSnapshot | null>(null);
  let folder = $state('/');
  let files = $state<BackupFiles | null>(null);
  let filesError = $state('');
  // The folder of a share chosen to restore into, instead of where it came from.
  let chosen = $state<string | null>(null);
  let picking = $state(false);

  async function open(s: ResticSnapshot, path: string) {
    if (browsing?.id !== s.id) files = null;
    browsing = s;
    filesError = '';
    try {
      const f = await api<BackupFiles>('GET', `${base}/snapshots/${encodeURIComponent(s.id)}/files?path=${encodeURIComponent(path)}`);
      files = f;
      folder = path;
      settle(f.restore);
    } catch (err) {
      failed(err, (m) => (filesError = m));
    }
  }
  function back() {
    browsing = null;
    files = null;
    folder = '/';
    filesError = '';
  }

  const join = (dir: string, name: string) => (dir === '/' ? `/${name}` : `${dir}/${name}`);
  const baseName = (p: string) => p.slice(p.lastIndexOf('/') + 1);
  // A name with a newline or another control character shows ? for it, as ls does.
  const shown = (name: string) => name.replace(/[\u0000-\u001f\u007f]/g, '?');
  const dayTime = (iso: string) => new Date(iso).toLocaleString(undefined, { day: 'numeric', month: 'long', hour: '2-digit', minute: '2-digit' });
  const kindWords: Record<string, string> = { folder: 'Folder', file: 'File', link: 'Link', other: 'Other' };
  const dest = $derived(chosen ?? files?.original?.path ?? null);

  async function restore(e: SnapshotEntry) {
    const s = browsing;
    if (!s || !dest) return;
    const ok = await confirm(
      `Restore ${shown(e.name)}?`,
      `${shown(e.name)} from ${dayTime(files?.taken ?? s.time)} goes to ${dest}. Existing files aren’t replaced.`,
      'Restore',
    );
    if (!ok) return;
    startError = '';
    try {
      settle(await api<BackupRestoreRecord>('POST', `${base}/restore`, { snapshot: s.id, path: join(folder, e.name), to: chosen ?? '' }));
    } catch (err) {
      const a = asApiError(err);
      // The unit is missing: say so where it can be read, with what to run instead.
      if (a.status === 503) startError = a.message;
      else failed(err, (m) => toast(m, true));
    }
  }

  async function stop() {
    const ok = await confirm('Stop the restore?', 'Files restored so far are removed. Nothing in the share changes.', 'Stop the restore');
    if (!ok) return;
    try {
      await api('POST', `${base}/restore/stop`);
      toast('Stopping restore');
      await readRestore();
    } catch (err) {
      fail(err);
    }
  }

  const percent = (r: BackupRestoreRecord) => Math.max(0, Math.min(100, Math.floor((r.progress?.percent ?? 0) * 100)));
  const progressWords = (r: BackupRestoreRecord) => {
    const p = r.progress;
    if (!p || !p.filesTotal) return 'Starting';
    return `${percent(r)}%, ${p.filesDone} of ${p.filesTotal} ${p.filesTotal === 1 ? 'item' : 'items'}${p.bytesTotal ? `, ${bytes(p.bytesDone)} of ${bytes(p.bytesTotal)}` : ''}`;
  };
  const list = $derived(view?.snapshots ?? []);
  const parts = $derived(folder === '/' ? [] : folder.slice(1).split('/'));
</script>

<Modal kind="joblog" label={`Restore files from ${backup}`} {onclose}>
  <div class="bar">
    <h2>Restore files from {backup}</h2>
    <div class="spacer"></div>
    <button class="btn quiet" type="button" onclick={onclose}>Close</button>
  </div>
  <div class="body snaps bfiles">
    {#if startError}<p class="error" role="alert">{startError}</p>{/if}
    {#if latest}
      {#if latest.outcome === 'running'}
        <div class="brestore" aria-live="polite">
          <div>
            <p><b>Restoring {shown(baseName(latest.path))}</b> into <span class="path">{latest.to}</span></p>
            <p class="small muted">{progressWords(latest)}</p>
            <div class="meter" role="progressbar" aria-label="Restore progress" aria-valuemin="0" aria-valuemax="100" aria-valuenow={percent(latest)}><span style:width={`${percent(latest)}%`}></span></div>
          </div>
          <button class="btn danger" type="button" onclick={stop}>Stop</button>
        </div>
      {:else}
        <p class="small {latest.outcome === 'failed' ? 'bad' : 'muted'}" aria-live="polite">Last restore, {ago(latest.finished ?? latest.started)}: {latest.result}</p>
      {/if}
    {/if}

    {#if error}
      <p class="error">{error}</p>
    {:else if !view}
      <p class="muted">Loading snapshots…</p>
    {:else if browsing}
      {@const taken = files?.taken ?? browsing.time}
      <nav class="crumbs" aria-label="Snapshot path">
        <button class="btn quiet" type="button" onclick={back}>All snapshots</button>
        <span aria-hidden="true">/</span>
        {#if parts.length}
          <button class="btn quiet" type="button" onclick={() => browsing && open(browsing, '/')}>Top</button>
        {:else}
          <span aria-current="page">Top</span>
        {/if}
        {#each parts as p, i (i)}
          <span aria-hidden="true">/</span>
          {#if i < parts.length - 1}
            <button class="btn quiet" type="button" onclick={() => browsing && open(browsing, '/' + parts.slice(0, i + 1).join('/'))}>{shown(p)}</button>
          {:else}
            <span aria-current="page">{shown(p)}</span>
          {/if}
        {/each}
      </nav>
      <p class="small muted">Taken {ago(taken)} ({whenShort(taken)}) on {browsing.host}. Read-only.</p>
      {#if files}
        <div class="dest">
          {#if dest}
            <p class="small">Restores go to <span class="path">{dest}</span>{chosen ? '' : ', where they came from'}.</p>
          {:else}
            <p class="small">The original folder isn’t in a share anymore. Choose a folder to restore into.</p>
          {/if}
          <div class="acts">
            <button class="btn" type="button" onclick={() => (picking = true)}>Choose a folder</button>
            {#if chosen && files.original}
              <button class="btn quiet" type="button" onclick={() => (chosen = null)}>Use original folder</button>
            {/if}
          </div>
        </div>
      {/if}
      {#if filesError}
        <p class="error">{filesError}</p>
      {:else if !files}
        <p class="muted">Loading snapshot…</p>
      {:else if !files.entries?.length}
        <p class="muted">This folder is empty.</p>
      {:else}
        <ul class="snaplist filelist">
          {#each files.entries as e, i (i)}
            {@const here = running && latest?.snapshot === browsing.id && latest?.path === join(folder, e.name)}
            <li>
              <span class="name">
                {#if e.kind === 'folder'}
                  <button class="open" type="button" onclick={() => browsing && open(browsing, join(folder, e.name))}>{shown(e.name)}</button>
                {:else}
                  {shown(e.name)}
                {/if}
                {#if !e.canRestore && e.kind !== 'other'}<small>Restore the parent folder</small>{/if}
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
                  <button class="btn quiet" type="button" disabled={running || !dest} aria-label={`Restore ${shown(e.name)}`} onclick={() => restore(e)}>Restore</button>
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
      <details>
        <summary>How restoring works</summary>
        <p>Files go back to their original folder, or to one you choose. Nothing is overwritten. If the name is taken, the snapshot’s date is added to it. <a href="#/help/backups/restoring-files">Help</a></p>
      </details>
      {#if !list.length}
        <p class="muted">No snapshots yet.</p>
      {:else}
        <ul class="snaplist bsnaps">
          {#each list as s (s.id)}
            <li>
              <span class="when">{whenShort(s.time)}<small class="path">{s.shortId}</small></span>
              <span class="kind muted">
                <span>{s.host}</span>
                <small class="path">{s.paths.map(shown).join(', ')}</small>
              </span>
              <span class="holds muted">{s.tags.join(', ')}</span>
              <span class="act">
                <button class="btn quiet" type="button" aria-label={`Open the snapshot from ${whenShort(s.time)}`} onclick={() => open(s, '/')}>Open</button>
              </span>
            </li>
          {/each}
        </ul>
        {#if list.length >= 1000}<p class="muted small">Showing the newest 1000.</p>{/if}
      {/if}
    {/if}
  </div>
</Modal>

{#if picking}
  <FolderPicker start={dest ?? roots[0] ?? ''} {roots} onclose={() => (picking = false)} onpick={(p) => { chosen = p; picking = false; }} />
{/if}
