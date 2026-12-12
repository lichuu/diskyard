<script lang="ts">
  import { onMount } from 'svelte';
  import { api, apiErr, fmtBytes } from '../lib/client';
  import type { components } from '../lib/api.gen';

  type Job = components['schemas']['Job'];
  type JobRun = components['schemas']['JobRun'];
  type Share = components['schemas']['Share'];
  type Snapshot = components['schemas']['Snapshot'];
  type CloudRemote = components['schemas']['CloudRemote'];
  type BackupSnapshot = components['schemas']['BackupSnapshot'];

  let subtab = $state<'jobs' | 'snapshots' | 'cloud' | 'restore'>('jobs');
  let jobs = $state<Job[]>([]);
  let runs = $state<JobRun[]>([]);
  let shares = $state<Share[]>([]);
  let selectedShare = $state('media');
  let snaps = $state<Snapshot[]>([]);
  let remotes = $state<CloudRemote[]>([]);
  let bSnaps = $state<BackupSnapshot[]>([]);

  let selectedLog = $state('');
  let err = $state('');
  let msg = $state('');

  // Quick job form — resolves ACTUAL share path (never fabricates /srv/<name>, fixes Bug B)
  let jName = $state('Daily Snapshot');
  let jKind = $state('snap.create');
  let jSchedule = $state('0 2 * * *');
  let jTarget = $state('media');
  let jPoolKind = $state('zfs');
  let jBackupRepo = $state('');
  let jBackupPassword = $state('');
  let jReplTarget = $state('');

  // Snapshot form
  let newSnapName = $state('manual-' + new Date().toISOString().slice(0, 10));

  // Cloud remote form
  let crName = $state('b2-vault');
  let crProvider = $state('b2');
  let crEndpoint = $state('');
  let crSecret = $state('');

  // Backup restore
  let restoreRepo = $state('');
  let restoreTarget = $state('/srv/backups');

  async function load() {
    err = '';
    const [jRes, sRes, cRes, bRes] = await Promise.all([
      api.GET('/api/v1/jobs'),
      api.GET('/api/v1/shares'),
      api.GET('/api/v1/cloud/remotes'),
      api.GET('/api/v1/backups/snapshots', { params: { query: { repo: restoreRepo } } }),
    ]);
    if (jRes.data) {
      jobs = jRes.data.jobs ?? [];
      runs = jRes.data.runs ?? [];
    }
    if (sRes.data) {
      shares = sRes.data.shares ?? [];
      if (shares.length > 0 && !shares.some((x) => x.name === selectedShare)) selectedShare = shares[0].name;
      if (shares.length > 0 && !shares.some((x) => x.name === jTarget) && jKind !== 'maint.scrub' && jKind !== 'maint.snapraid.sync') {
        jTarget = shares[0].name;
      }
    }
    if (cRes.data) remotes = cRes.data.remotes ?? [];
    if (bRes.data) bSnaps = bRes.data.snapshots ?? [];
    if (selectedShare) await loadSnaps();
  }

  async function loadSnaps() {
    if (!selectedShare) return;
    const res = await api.GET('/api/v1/shares/{name}/snapshots', { params: { path: { name: selectedShare } } });
    if (res.data) snaps = res.data.snapshots ?? [];
  }

  function resolvedSharePath(name: string): string {
    return shares.find((s) => s.name === name)?.path ?? '';
  }

  async function createJob(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    let spec: Record<string, unknown> = {};
    let secret: string | undefined;

    if (jKind === 'maint.scrub') {
      spec = { kind: jPoolKind, pool: jTarget.trim() };
    } else if (jKind === 'maint.snapraid.sync') {
      spec = {};
    } else if (jKind === 'snap.create') {
      spec = { shareName: jTarget, prefix: 'auto', keepCount: 14 };
    } else if (jKind === 'recycle.prune') {
      spec = { shareName: jTarget, olderThanDays: 30 };
    } else if (jKind === 'mirror.rclone') {
      spec = { shareName: jTarget, remoteName: remotes[0]?.name || '', destPath: jTarget, maxDelete: 50 };
    } else if (jKind === 'backup.restic') {
      const actualPath = resolvedSharePath(jTarget);
      if (!actualPath) {
        err = `Select a valid share so its real folder path is backed up (not a guessed path).`;
        return;
      }
      if (!jBackupRepo.trim()) {
        err = 'Repository URL or path is required for restic backups.';
        return;
      }
      spec = { repo: jBackupRepo.trim(), paths: [actualPath], keepDaily: 7, keepWeekly: 4 };
      secret = jBackupPassword || undefined;
    } else if (jKind === 'repl.send') {
      spec = { shareName: jTarget, target: jReplTarget.trim() };
    }

    const res = await api.POST('/api/v1/jobs', {
      body: { name: jName.trim(), kind: jKind, schedule: jSchedule.trim(), enabled: true, spec, secret },
    });
    if (res.error) err = apiErr(res.error);
    else {
      msg = `Job "${jName}" created.`;
      jBackupPassword = '';
      await load();
    }
  }

  async function trigger(id: string) {
    err = '';
    const res = await api.POST('/api/v1/jobs/{id}/trigger', { params: { path: { id } } });
    if (res.error) err = apiErr(res.error);
    else {
      msg = `Triggered run ${res.data.id}.`;
      setTimeout(load, 250);
    }
  }

  async function viewLog(runId: string) {
    const res = await api.GET('/api/v1/jobs/runs/{runId}/log', { params: { path: { runId } } });
    if (res.data) selectedLog = res.data.log;
  }

  async function takeSnap(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    const res = await api.POST('/api/v1/shares/{name}/snapshots', {
      params: { path: { name: selectedShare } },
      body: { snapName: newSnapName.trim() },
    });
    if (res.error) err = apiErr(res.error);
    else {
      msg = `Snapshot ${res.data.name} created.`;
      await loadSnaps();
    }
  }

  async function deleteSnap(snap: string) {
    const res = await api.DELETE('/api/v1/shares/{name}/snapshots/{snap}', {
      params: { path: { name: selectedShare, snap } },
    });
    if (res.error) err = apiErr(res.error);
    else await loadSnaps();
  }

  async function saveRemote(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    const res = await api.POST('/api/v1/cloud/remotes', {
      body: {
        remote: { name: crName.trim(), provider: crProvider, endpoint: crEndpoint.trim(), hasSecret: false },
        secret: crSecret || undefined,
      },
    });
    if (res.error) err = apiErr(res.error);
    else {
      msg = `Cloud remote "${crName}" saved directly in diskyard.`;
      crSecret = '';
      await load();
    }
  }

  async function deleteRemote(name: string) {
    const res = await api.DELETE('/api/v1/cloud/remotes/{name}', { params: { path: { name } } });
    if (res.error) err = apiErr(res.error);
    else await load();
  }

  async function restoreSnap(snapshotId: string) {
    err = '';
    const res = await api.POST('/api/v1/backups/restore', {
      body: { repo: restoreRepo, snapshotId, targetDir: restoreTarget },
    });
    if (res.error) err = apiErr(res.error);
    else {
      msg = res.data.summary;
      selectedLog = res.data.log;
    }
  }

  onMount(load);
</script>

<div class="between" style="margin-bottom: 12px;">
  <h1 style="margin: 0;">Protection & Jobs</h1>
  <button class="btn sm" onclick={load}>Refresh</button>
</div>

<div class="subtabs">
  <button class="subtab {subtab === 'jobs' ? 'active' : ''}" onclick={() => (subtab = 'jobs')}>Unified Jobs ({jobs.length})</button>
  <button class="subtab {subtab === 'snapshots' ? 'active' : ''}" onclick={() => (subtab = 'snapshots')}>Snapshots ({snaps.length})</button>
  <button class="subtab {subtab === 'cloud' ? 'active' : ''}" onclick={() => (subtab = 'cloud')}>Cloud Remotes ({remotes.length})</button>
  <button class="subtab {subtab === 'restore' ? 'active' : ''}" onclick={() => (subtab = 'restore')}>Backup Restore ({bSnaps.length})</button>
</div>

{#if err}<div class="notice bad">{err}</div>{/if}
{#if msg}<div class="notice ok">{msg}</div>{/if}

{#if subtab === 'jobs'}
  <div class="stack">
    <div class="card">
      <h2>All Scheduled & Manual Jobs</h2>
      <table>
        <thead><tr><th>Name</th><th>Driver</th><th>Cron</th><th>Last Run</th><th></th></tr></thead>
        <tbody>
          {#each jobs as j}
            <tr>
              <td><strong>{j.name}</strong></td>
              <td><code>{j.kind}</code></td>
              <td><code>{j.schedule || 'manual'}</code></td>
              <td>
                {#if j.lastRun}
                  <span class="badge {j.lastRun.status === 'ok' ? 'ok' : j.lastRun.status === 'running' ? 'warn' : 'bad'}">{j.lastRun.status}</span>
                  <span class="muted" style="margin-left: 6px;">{j.lastRun.summary}</span>
                {:else}
                  <span class="muted">Never run</span>
                {/if}
              </td>
              <td style="text-align:right;"><button class="btn primary sm" onclick={() => trigger(j.id)}>Run now</button></td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>

    <div class="grid-2">
      <form class="card stack" onsubmit={createJob}>
        <h2>Add Unified Job</h2>
        <label class="field">Name<input type="text" bind:value={jName} required /></label>
        <label class="field">Driver
          <select bind:value={jKind}>
            <option value="snap.create">ZFS / Btrfs Snapshot</option>
            <option value="backup.restic">Restic Encrypted Backup</option>
            <option value="mirror.rclone">Cloud Mirror (rclone)</option>
            <option value="repl.send">Snapshot Replication (ZFS/SSH)</option>
            <option value="maint.snapraid.sync">SnapRAID Parity Sync</option>
            <option value="maint.scrub">Pool Scrub (ZFS / Btrfs / mdadm / SnapRAID)</option>
            <option value="recycle.prune">Recycle Bin Auto-Prune</option>
          </select>
        </label>
        {#if jKind === 'maint.scrub'}
          <div class="grid-2">
            <label class="field">Pool Kind
              <select bind:value={jPoolKind}>
                <option value="zfs">ZFS</option>
                <option value="btrfs">Btrfs</option>
                <option value="mdadm">mdadm</option>
                <option value="snapraid">SnapRAID</option>
              </select>
            </label>
            <label class="field">Pool / Array Name<input type="text" bind:value={jTarget} required /></label>
          </div>
        {:else if jKind !== 'maint.snapraid.sync'}
          <label class="field">Target Share
            <select bind:value={jTarget} required>
              {#each shares as sh}
                <option value={sh.name}>{sh.name} ({sh.path})</option>
              {/each}
            </select>
          </label>
        {/if}
        {#if jKind === 'backup.restic'}
          <div class="muted" style="font-size: 12px;">Source folder to back up: <code>{resolvedSharePath(jTarget) || 'select a share'}</code></div>
          <label class="field">Restic Repository<input type="text" bind:value={jBackupRepo} placeholder="s3:https://... or /mnt/backup-repo" required /></label>
          <label class="field">Repository Password (encrypted at rest)<input type="password" bind:value={jBackupPassword} placeholder="restic repo password" /></label>
        {/if}
        {#if jKind === 'repl.send'}
          <label class="field">Destination Dataset / Pool<input type="text" bind:value={jReplTarget} placeholder="backup-pool/media" required /></label>
        {/if}
        <label class="field">Cron Schedule<input type="text" bind:value={jSchedule} placeholder="0 2 * * *" /></label>
        <div><button class="btn primary" type="submit">Create Job</button></div>
      </form>

      <div class="card">
        <h2>Recent Runs</h2>
        <table>
          <thead><tr><th>Job</th><th>Status</th><th>Duration</th><th></th></tr></thead>
          <tbody>
            {#each runs as r}
              <tr>
                <td>{r.jobName || r.jobId}</td>
                <td><span class="badge {r.status === 'ok' ? 'ok' : 'bad'}">{r.status}</span></td>
                <td>{r.durationMs}ms</td>
                <td style="text-align:right;"><button class="btn sm" onclick={() => viewLog(r.id)}>Log</button></td>
              </tr>
            {/each}
          </tbody>
        </table>
        {#if selectedLog}<pre style="margin-top: 12px;">{selectedLog}</pre>{/if}
      </div>
    </div>
  </div>
{:else if subtab === 'snapshots'}
  <div class="grid-2">
    <div class="card">
      <div class="between" style="margin-bottom: 10px;">
        <h2 style="margin: 0;">Share Snapshots</h2>
        <select style="width: 150px;" bind:value={selectedShare} onchange={loadSnaps}>
          {#each shares as sh}<option value={sh.name}>{sh.name}</option>{/each}
        </select>
      </div>
      <table>
        <thead><tr><th>Name</th><th>Backend</th><th>Used</th><th></th></tr></thead>
        <tbody>
          {#each snaps as sn}
            <tr>
              <td><strong>{sn.name}</strong><div class="muted" style="font-size:12px;">{sn.createdAt.slice(0, 19).replace('T', ' ')}</div></td>
              <td><code>{sn.backend}</code></td>
              <td>{fmtBytes(sn.usedBytes)}</td>
              <td style="text-align:right;"><button class="btn danger sm" onclick={() => deleteSnap(sn.name)}>Delete</button></td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
    <form class="card stack" onsubmit={takeSnap}>
      <h2>Take Snapshot Now</h2>
      <label class="field">Share<input type="text" value={selectedShare} disabled /></label>
      <label class="field">Snapshot Name<input type="text" bind:value={newSnapName} required /></label>
      <div><button class="btn primary" type="submit">Take Snapshot</button></div>
    </form>
  </div>
{:else if subtab === 'cloud'}
  <div class="grid-2">
    <div class="card">
      <h2>rclone Cloud Remotes</h2>
      <table>
        <thead><tr><th>Name</th><th>Provider</th><th>Credentials</th><th></th></tr></thead>
        <tbody>
          {#each remotes as r}
            <tr>
              <td><strong>{r.name}</strong><div class="muted" style="font-size:12px;">{r.endpoint || r.bucket || ''}</div></td>
              <td><code>{r.provider}</code></td>
              <td><span class="badge {r.hasSecret ? 'ok' : ''}">{r.hasSecret ? 'Stored' : 'None'}</span></td>
              <td style="text-align:right;"><button class="btn danger sm" onclick={() => deleteRemote(r.name)}>Delete</button></td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
    <form class="card stack" onsubmit={saveRemote}>
      <h2>Add Cloud Remote (No SSH Needed)</h2>
      <label class="field">Remote Name<input type="text" bind:value={crName} required /></label>
      <label class="field">Provider
        <select bind:value={crProvider}>
          <option value="b2">Backblaze B2</option>
          <option value="s3">S3 / R2 / MinIO</option>
          <option value="sftp">SFTP</option>
          <option value="webdav">WebDAV</option>
        </select>
      </label>
      <label class="field">Endpoint (optional)<input type="text" bind:value={crEndpoint} placeholder="https://s3.us-east-1.amazonaws.com" /></label>
      <label class="field">Access Secret / Key<input type="password" bind:value={crSecret} /></label>
      <div><button class="btn primary" type="submit">Save Remote</button></div>
    </form>
  </div>
{:else}
  <div class="card stack">
    <div class="between">
      <h2 style="margin: 0;">Side-by-Side Backup Restore</h2>
      <div class="row">
        <input type="text" style="width: 240px;" bind:value={restoreTarget} placeholder="Restore destination folder" />
      </div>
    </div>
    <p class="muted" style="margin: 0;">Restores always write into a fresh timestamped folder — never overwriting live files.</p>
    <table>
      <thead><tr><th>Snapshot ID</th><th>Time</th><th>Paths</th><th>Size</th><th></th></tr></thead>
      <tbody>
        {#each bSnaps as b}
          <tr>
            <td><code>{b.id}</code></td>
            <td>{b.time.slice(0, 19).replace('T', ' ')}</td>
            <td><code>{(b.paths ?? []).join(', ')}</code></td>
            <td>{fmtBytes(b.sizeBytes ?? 0)}</td>
            <td style="text-align:right;"><button class="btn primary sm" onclick={() => restoreSnap(b.id)}>Restore</button></td>
          </tr>
        {/each}
      </tbody>
    </table>
    {#if selectedLog}<pre>{selectedLog}</pre>{/if}
  </div>
{/if}
