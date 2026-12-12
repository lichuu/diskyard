<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr, fmtBytes } from '../lib/client';
  import {
    backupBreadcrumbs,
    baseName,
    buildRestoreBody,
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
    const res = await api.GET('/api/v1/jobs/{id}/backups', { params: { path: { id: job.id } } });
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
    filesLoading = true;
    filesErr = '';
    const res = await api.GET('/api/v1/jobs/{id}/backups/{snapshot}/files', {
      params: { path: { id: job.id, snapshot: snap.id }, query: { path } },
    });
    filesLoading = false;
    if (res.error) {
      filesErr = apiErr(res.error);
      return;
    }
    folder = res.data?.path ?? path;
    files = res.data?.files ?? [];
    truncated = Boolean(res.data?.truncated);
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
    });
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
    const id = job.id;
    if (id === loadedFor) return;
    loadedFor = id;
    untrack(() => {
      snap = null;
      picked = null;
      showAll = false;
      void loadSnapshots();
    });
  });
</script>

<div class="card stack" style="border-color: var(--accent);">
  <div class="between">
    <div>
      <h2 style="margin: 0 0 2px;">Restore from backup — {job.name}</h2>
      <div class="muted" style="font-size: 12px;">
        Pick a snapshot, then a file or folder in it. It is restored into a new folder unless you choose to replace the original.
      </div>
    </div>
    <div class="row">
      {#if snap}
        <button class="btn sm" type="button" onclick={() => { snap = null; picked = null; }}>All snapshots</button>
      {/if}
      <button class="btn sm" type="button" onclick={onClose}>Close</button>
    </div>
  </div>

  {#if !snap}
    {#if snapsErr}<div class="notice bad" style="margin: 0;">{snapsErr}</div>{/if}
    {#if snapsLoading}
      <p class="muted" style="margin: 0;" role="status">Reading the repository…</p>
    {:else if shown.list.length === 0 && !snapsErr}
      <p class="muted" style="margin: 0;">This repository holds no snapshots yet. Run the backup first.</p>
    {:else if shown.list.length > 0}
      <div class="table-wrap">
        <table class="cards">
          <thead><tr><th>Taken</th><th>Size</th><th>Folders</th><th></th></tr></thead>
          <tbody>
            {#each shown.list as s (s.id)}
              <tr>
                <td>
                  <strong>{fmtSnapshotTime(s.time)}</strong>
                  <span class="muted cell-note"><code>{s.id}</code></span>
                  {#if !isJobSnapshot(job.id, s)}<span class="badge cell-note">other backup</span>{/if}
                </td>
                <td data-label="Size">{s.sizeBytes ? fmtBytes(s.sizeBytes) : '—'}</td>
                <td data-label="Folders" class="long"><code>{(s.paths ?? []).join(', ')}</code></td>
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
      <label class="check" style="font-size: 12.5px;">
        <input type="checkbox" bind:checked={showAll} />
        Also show snapshots of other backups in this repository ({shown.others})
      </label>
    {/if}
  {:else}
    <div class="muted" style="font-size: 12.5px;">
      Snapshot <code>{snap.id}</code> taken {fmtSnapshotTime(snap.time)}
    </div>
    <div class="between">
      <div class="row crumbs">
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
      </div>
      <button class="btn sm" type="button" onclick={() => pick('')}>Restore whole snapshot…</button>
    </div>

    {#if filesErr}<div class="notice bad" style="margin: 0;">{filesErr}</div>{/if}
    {#if filesLoading}
      <p class="muted" style="margin: 0;" role="status">Reading the folder…</p>
    {:else if files.length === 0 && !filesErr}
      <p class="muted" style="margin: 0;">This folder is empty.</p>
    {:else if files.length > 0}
      {#if truncated}
        <p class="muted" style="margin: 0;">This folder holds more than {files.length} items; only the first {files.length} are shown. Restore the folder to get all of them.</p>
      {/if}
      <div class="table-wrap">
        <table class="cards">
          <thead><tr><th>Name</th><th>Size</th><th>Modified</th><th></th></tr></thead>
          <tbody>
            {#each files as f (f.path)}
              <tr class:picked={picked === f.path}>
                <td>
                  {#if f.isDir}
                    <button type="button" class="btn sm" onclick={() => openFolder(f.path)}>{f.name}/</button>
                  {:else}
                    <strong class="name">{f.name}</strong>
                  {/if}
                </td>
                <td data-label="Size">{f.isDir ? '—' : fmtBytes(f.sizeBytes)}</td>
                <td data-label="Modified" class="muted" style="font-size: 12px;">{fmtSnapshotTime(f.modTime)}</td>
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
      <form class="card stack restore-form" onsubmit={(e) => { e.preventDefault(); void startRestore(); }}>
        <h2 style="margin: 0;">
          Restore {picked ? baseName(picked) : 'the whole snapshot'}
        </h2>
        {#if picked}<code class="muted" style="word-break: break-all;">{picked}</code>{/if}
        <div class="stack" style="gap: 8px;">
          <label class="check">
            <input type="radio" name="restore-mode" value="new" bind:group={mode} />
            Into a new folder — nothing is overwritten
          </label>
          <label class="check">
            <input type="radio" name="restore-mode" value="inplace" bind:group={mode} />
            Over the original — replaces the current files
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
          <div class="notice replace" style="margin: 0;">
            Programs and people using these files will see the backup's version. Files added since the backup stay only in the kept copy.
          </div>
          <label class="check">
            <input type="checkbox" bind:checked={confirmed} />
            Replace the current files (the current version is kept beside them)
          </label>
        {/if}
        {#if preview}<p class="muted" style="margin: 0;">{preview}</p>{/if}
        {#if startErr}<div class="notice bad" style="margin: 0;">{startErr}</div>{/if}
        <div class="row">
          <button
            class="btn {mode === 'inplace' ? 'warn' : 'primary'}"
            type="submit"
            disabled={starting || !built || !built.ok}
          >
            {starting ? 'Starting…' : mode === 'inplace' ? 'Replace with the backup' : 'Start restore'}
          </button>
          <button class="btn" type="button" onclick={() => { picked = null; }}>Cancel</button>
        </div>
      </form>
    {/if}
  {/if}
</div>

<style>
  .crumbs {
    gap: 6px;
    font-size: 13px;
  }
  .name {
    word-break: break-all;
  }
  tr.picked td {
    background: var(--accent-bg);
  }
  .restore-form {
    gap: 12px;
    background: var(--surface-2);
  }
  .notice.replace {
    border-color: var(--warn);
    color: var(--warn);
    background: color-mix(in srgb, var(--warn) 10%, transparent);
  }
</style>
