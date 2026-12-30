<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr, requestError, fmtBytes } from '../lib/client';
  import {
    backupBreadcrumbs,
    baseName,
    buildRestoreBody,
    cleanPath,
    describeRestore,
    fmtSnapshotTime,
    isJobSnapshot,
    parentPath,
    snapshotsToShow,
    startFolder,
    type RestoreChoice,
  } from '../lib/backupRestore';
  import { toast } from '../lib/ui.svelte';
  import type { components } from '../lib/api.gen';

  type Job = components['schemas']['Job'];
  type JobRun = components['schemas']['JobRun'];
  type Share = components['schemas']['Share'];
  type BackupSnapshot = components['schemas']['BackupSnapshot'];
  type SnapshotFile = components['schemas']['SnapshotFile'];
  type Listing = { folder: string; files: SnapshotFile[]; truncated: boolean };

  let {
    job,
    shares = [],
    onStarted,
    onClose,
  }: {
    job: Job;
    shares?: Share[];
    onStarted: (run: JobRun) => void;
    onClose: () => void;
  } = $props();

  let snaps = $state<BackupSnapshot[]>([]);
  let snapsLoading = $state(false);
  let snapsErr = $state('');
  let showAll = $state(false);

  let snap = $state<BackupSnapshot | null>(null);
  let folder = $state('/');
  let files = $state<SnapshotFile[]>([]);
  let truncated = $state(false);
  let filesLoading = $state(false);
  let filesErr = $state('');
  // A snapshot never changes, so a folder is read once, by snapshot and path.
  let listings = new Map<string, Listing>();
  let folderRequest = 0;

  // The item being restored: null until one is picked ('' = whole snapshot).
  let picked = $state<string | null>(null);
  let mode = $state<'new' | 'inplace'>('new');
  let targetDir = $state('');
  let confirmed = $state(false);
  let starting = $state(false);
  let startErr = $state('');

  let shown = $derived(snapshotsToShow(job.id, snaps, showAll));
  let crumbs = $derived(backupBreadcrumbs(folder));
  let choice = $derived<RestoreChoice>({ path: picked ?? '', mode, targetDir, confirmed });
  let built = $derived(snap && picked !== null ? buildRestoreBody(choice, snap) : null);
  let preview = $derived(snap && picked !== null ? describeRestore(choice, snap) : '');

  async function loadSnapshots() {
    snapsLoading = true;
    snapsErr = '';
    const source = loadedFor;
    const res = await api.GET('/api/v1/jobs/{id}/backups', { params: { path: { id: job.id } } }).catch(requestError);
    if (source !== loadedFor) return;
    snapsLoading = false;
    if (res.error) {
      snapsErr = apiErr(res.error);
      snaps = [];
      return;
    }
    snaps = res.data?.snapshots ?? [];
  }

  async function openFolder(path: string) {
    if (!snap) return;
    const request = ++folderRequest;
    const known = listings;
    const key = `${snap.id}:${cleanPath(path)}`;
    let listing = known.get(key);
    filesErr = '';
    filesLoading = !listing;
    if (!listing) {
      const res = await api.GET('/api/v1/jobs/{id}/backups/{snapshot}/files', {
        params: { path: { id: job.id, snapshot: snap.id }, query: { path } },
      }).catch(requestError);
      if (res.data) {
        listing = { folder: res.data.path, files: res.data.files ?? [], truncated: Boolean(res.data.truncated) };
        known.set(key, listing);
      }
      if (request !== folderRequest) return;
      filesLoading = false;
      if (!listing) {
        filesErr = apiErr(res.error);
        return;
      }
    }
    folder = listing.folder;
    files = listing.files;
    truncated = listing.truncated;
  }

  function closeSnapshot() {
    folderRequest++;
    filesLoading = false;
    snap = null;
    picked = null;
  }

  function openSnapshot(s: BackupSnapshot) {
    snap = s;
    picked = null;
    files = [];
    void openFolder(startFolder(s));
  }

  function pick(path: string) {
    picked = path;
    mode = 'new';
    targetDir = '';
    confirmed = false;
    startErr = '';
  }

  async function startRestore() {
    if (!snap || !built || starting) return;
    if (!built.ok) {
      startErr = built.error;
      return;
    }
    starting = true;
    startErr = '';
    const res = await api.POST('/api/v1/jobs/{id}/backups/{snapshot}/restore', {
      params: { path: { id: job.id, snapshot: snap.id } },
      body: built.body,
    }).catch(requestError);
    starting = false;
    if (res.error) {
      startErr = apiErr(res.error);
      return;
    }
    toast.ok(`Restore started into ${res.data.targetDir}. Follow it in the run log.`);
    onStarted(res.data.run);
  }

  let loadedFor = '';
  $effect(() => {
    // The job's settings name its repository.
    const source = JSON.stringify([job.id, job.spec]);
    if (source === loadedFor) return;
    loadedFor = source;
    untrack(() => {
      closeSnapshot();
      listings = new Map();
      snaps = [];
      showAll = false;
      void loadSnapshots();
    });
  });
</script>

<section class="inset stack" aria-label={`Restore from ${job.name}`}>
  <div class="between">
    <h3>{snap ? `Backup from ${fmtSnapshotTime(snap.time)}` : 'Restore from a backup'}</h3>
    <div class="row">
      {#if snap}
        <button class="btn sm" type="button" onclick={closeSnapshot}>All backups</button>
      {/if}
      <button class="btn sm" type="button" onclick={onClose}>Close</button>
    </div>
  </div>

  {#if !snap}
    {#if snapsErr}<div class="notice bad">{snapsErr}</div>{/if}
    {#if snapsLoading}
      <p class="muted" role="status">Reading the backups…</p>
    {:else if shown.list.length === 0 && !snapsErr}
      <p class="muted">No backups.</p>
    {:else if shown.list.length > 0}
      <div class="table-wrap">
        <table class="cards">
          <thead><tr><th>Taken</th><th>Size</th><th>Folders</th><th></th></tr></thead>
          <tbody>
            {#each shown.list as s (s.id)}
              <tr>
                <td>
                  <strong>{fmtSnapshotTime(s.time)}</strong>
                  {#if !isJobSnapshot(job.id, s)}<span class="badge cell-note">Other backup</span>{/if}
                </td>
                <td data-label="Size">{s.sizeBytes ? fmtBytes(s.sizeBytes) : '—'}</td>
                <td data-label="Folders" class="long"><span class="path cell-note">{(s.paths ?? []).join(', ')}</span></td>
                <td class="actions">
                  <button class="btn primary sm" type="button" onclick={() => openSnapshot(s)}>Browse</button>
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    {/if}
    {#if shown.others > 0 && shown.others < snaps.length}
      <label class="tick small">
        <input type="checkbox" bind:checked={showAll} />
        <span>Also show other backups in this repository ({shown.others})</span>
      </label>
    {/if}
  {:else}
    <div class="between">
      <nav class="row crumbs" aria-label="Folder in the backup">
        {#each crumbs as c, idx (c.path)}
          {#if idx > 1}<span class="muted">/</span>{/if}
          <button
            type="button"
            class="chip-btn {c.path === folder ? 'active' : ''}"
            disabled={filesLoading}
            onclick={() => openFolder(c.path)}
          >{c.label}</button>
        {/each}
        {#if folder !== '/'}
          <button class="btn sm" type="button" disabled={filesLoading} onclick={() => openFolder(parentPath(folder))}>Up</button>
        {/if}
      </nav>
      <button class="btn sm" type="button" onclick={() => pick('')}>Restore everything…</button>
    </div>

    {#if filesErr}<div class="notice bad">{filesErr}</div>{/if}
    {#if filesLoading}
      <p class="muted" role="status">Reading the folder…</p>
    {:else if files.length === 0 && !filesErr}
      <p class="muted">This folder is empty.</p>
    {:else if files.length > 0}
      {#if truncated}
        <p class="muted small">First {files.length} items shown.</p>
      {/if}
      <div class="table-wrap">
        <table class="cards">
          <thead><tr><th>Name</th><th>Size</th><th>Modified</th><th></th></tr></thead>
          <tbody>
            {#each files as f (f.path)}
              <tr class={{ picked: picked === f.path }}>
                <td>
                  {#if f.isDir}
                    <button type="button" class="btn sm" onclick={() => openFolder(f.path)}>{f.name}/</button>
                  {:else}
                    <strong class="name">{f.name}</strong>
                  {/if}
                </td>
                <td data-label="Size">{f.isDir ? '—' : fmtBytes(f.sizeBytes)}</td>
                <td data-label="Modified" class="muted small">{fmtSnapshotTime(f.modTime)}</td>
                <td class="actions">
                  <button class="btn primary sm" type="button" onclick={() => pick(f.path)}>Restore…</button>
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    {/if}

    {#if picked !== null}
      <form class="well stack restore-form" onsubmit={(e) => { e.preventDefault(); void startRestore(); }}>
        <h3>Restore {picked ? baseName(picked) : 'everything'}</h3>
        {#if picked}<span class="path muted small">{picked}</span>{/if}
        <div class="choices">
          <label class={['choice', { picked: mode === 'new' }]}>
            <input type="radio" name="restore-mode" value="new" bind:group={mode} />
            <span class="choice-text"><span>Into a new folder</span><span class="muted small">Nothing is overwritten</span></span>
          </label>
          <label class={['choice', { picked: mode === 'inplace' }]}>
            <input type="radio" name="restore-mode" value="inplace" bind:group={mode} />
            <span class="choice-text"><span>Over the original</span><span class="muted small">The current version is kept beside it</span></span>
          </label>
        </div>
        {#if mode === 'new'}
          <label class="field">Put the new folder in
            <input
              type="text"
              list="backup-restore-dest"
              bind:value={targetDir}
              placeholder={picked ? `${parentPath(picked)} (beside the original)` : 'A folder inside a share'}
            />
            <datalist id="backup-restore-dest">
              {#each shares as sh (sh.name)}<option value={sh.path}>{sh.name}</option>{/each}
            </datalist>
          </label>
        {:else}
          <label class="tick">
            <input type="checkbox" bind:checked={confirmed} />
            <span>Replace the current files. Files added since the backup stay only in the kept copy.</span>
          </label>
        {/if}
        {#if preview}<p class="muted small">{preview}</p>{/if}
        {#if startErr}<div class="notice bad">{startErr}</div>{/if}
        <div class="row">
          <button class="btn primary" type="submit" disabled={starting || !built || !built.ok}>
            {starting ? 'Starting…' : mode === 'inplace' ? 'Replace with the backup' : 'Start restore'}
          </button>
          <button class="btn" type="button" onclick={() => { picked = null; }}>Cancel</button>
        </div>
      </form>
    {/if}
  {/if}
</section>

<style>
  h3 { margin: 0; font-size: 14px; overflow-wrap: anywhere; }
  p { margin: 0; }
  .notice { margin: 0; }
  .stack { gap: 10px; }
  .crumbs { gap: 6px; font-size: 13px; }
  .name { word-break: break-all; }
  tr.picked td { background: var(--accent-bg); }
  .restore-form { gap: 10px; }
  .choice-text { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
</style>
