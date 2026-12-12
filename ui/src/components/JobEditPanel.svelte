<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import { clearDirty, trackDirty } from '../lib/dirty.svelte';
  import { sshHostError, type ResticRepoSuggestion } from '../lib/helpers';
  import {
    buildJobUpdatePayload,
    jobRepoInfo,
    jobToEditorState,
    migrationReviewSummary,
    pullDestPreviewForState,
    type JobEditorState,
  } from '../lib/jobEdit';
  import {
    scanSSHHostKey,
    testSSHConnection,
    trustSSHHostKey,
    type SSHHostKeyEntry,
    type SSHTestResult,
  } from '../lib/recovery';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import type { components } from '../lib/api.gen';

  type Job = components['schemas']['Job'];
  type Share = components['schemas']['Share'];
  type Pool = components['schemas']['Pool'];
  type CloudRemote = components['schemas']['CloudRemote'];
  type CredentialStatus = components['schemas']['CredentialStatus'];
  type SchedulePreview = components['schemas']['SchedulePreview'];

  let {
    job,
    shares,
    pools,
    remotes,
    repoSuggestions,
    running = false,
    readOnly = false,
    onSaved,
    onClose,
  }: {
    job: Job;
    shares: Share[];
    pools: Pool[];
    remotes: CloudRemote[];
    repoSuggestions: ResticRepoSuggestion[];
    running?: boolean;
    readOnly?: boolean;
    onSaved: (updated: Job, reviewCleared: boolean) => void;
    onClose: () => void;
  } = $props();

  let loadedJobId = $state('');
  let draft = $state<JobEditorState>(untrack(() => jobToEditorState(job, shares, pools)));
  let saving = $state(false);
  let formErr = $state('');

  // Schedule preview state
  let schedPreview = $state<SchedulePreview | null>(null);
  let schedLoading = $state(false);
  let schedTimer: ReturnType<typeof setTimeout> | null = null;

  // Repository storage credentials state
  let credBackend = $state('');
  let credPasswordSet = $state(false);
  let credFields = $state<CredentialStatus[]>([]);
  let credLoadedKey = $state('');
  let credLoading = $state(false);
  let credErr = $state('');

  // SSH pull tools state
  let pullScanTarget = $state('');
  let pullScanKeys = $state<SSHHostKeyEntry[]>([]);
  let pullScanErr = $state('');
  let pullScanning = $state(false);
  let pullTrusting = $state('');
  let pullTesting = $state(false);
  let pullTestTarget = $state('');
  let pullTestResult = $state<SSHTestResult | null>(null);
  let pullTestErr = $state('');

  let scrubbablePools = $derived(
    pools.filter((p) => ['zfs', 'btrfs', 'mdadm', 'snapraid'].includes(p.kind)),
  );
  let snapraidPools = $derived(pools.filter((p) => p.kind === 'snapraid'));
  let reviewInfo = $derived(migrationReviewSummary(job, shares));
  let affectedSet = $derived(new Set(reviewInfo?.affectedFields ?? []));

  let pullTarget = $derived(`${draft.pullSshHost.trim()}:${Number(draft.pullPort) || 22}`);
  let pullTestKey = $derived(`${pullTarget}${draft.pullRemotePath.trim()}`);
  let pullDestPreview = $derived(pullDestPreviewForState(draft, shares));

  let currentRepoInfo = $derived.by(() => {
    if (draft.kind === 'backup.restic' || draft.kind === 'backup.verify') {
      const repo = draft.backupRepo.trim();
      return repo ? { tool: 'restic' as const, repo } : null;
    }
    if (draft.kind === 'backup.watch') {
      const repo = draft.watchRepo.trim();
      return repo ? { tool: draft.watchTool, repo } : null;
    }
    return null;
  });

  let supportsSecret = $derived(
    draft.kind === 'backup.restic' ||
      draft.kind === 'backup.verify' ||
      draft.kind === 'backup.watch' ||
      draft.kind === 'backup.pull.ssh',
  );

  let secretLabel = $derived(
    draft.kind === 'backup.pull.ssh'
      ? 'SSH Private Key'
      : draft.kind === 'backup.watch'
        ? 'Repository Secret / Passphrase'
        : 'Repository Password',
  );

  function resetForJob(nextJob: Job) {
    draft = jobToEditorState(nextJob, shares, pools);
    loadedJobId = nextJob.id;
    formErr = '';
    schedPreview = null;
    credBackend = '';
    credPasswordSet = false;
    credFields = [];
    credLoadedKey = '';
    credErr = '';
    pullScanTarget = '';
    pullScanKeys = [];
    pullScanErr = '';
    pullTestTarget = '';
    pullTestResult = null;
    pullTestErr = '';
    void fetchSchedulePreview(nextJob.schedule || '');
    const repoInfo = jobRepoInfo(nextJob.kind, nextJob.spec);
    if (repoInfo) {
      void loadRepoCredentials(repoInfo.tool, repoInfo.repo);
    }
  }

  $effect(() => {
    const id = job.id;
    if (id !== loadedJobId) {
      untrack(() => resetForJob(job));
    }
  });

  async function fetchSchedulePreview(scheduleText: string) {
    const trimmed = scheduleText.trim();
    if (!trimmed) {
      schedPreview = null;
      return;
    }
    schedLoading = true;
    const res = await api.POST('/api/v1/schedule/preview', {
      body: { schedule: trimmed, count: 3 },
    });
    schedLoading = false;
    if (res.data) {
      schedPreview = res.data;
    }
  }

  function onScheduleInput() {
    if (schedTimer) clearTimeout(schedTimer);
    const val = draft.schedule;
    if (!val.trim()) {
      schedPreview = null;
      return;
    }
    schedTimer = setTimeout(() => {
      void fetchSchedulePreview(val);
    }, 320);
  }

  async function loadRepoCredentials(tool: 'restic' | 'borg' | 'kopia' | 'pbs', repo: string) {
    const cleanRepo = repo.trim();
    if (!cleanRepo) {
      credFields = [];
      credBackend = '';
      credPasswordSet = false;
      credLoadedKey = '';
      return;
    }
    const key = `${tool}::${cleanRepo}`;
    credLoading = true;
    credErr = '';
    const res = await api.GET('/api/v1/backups/credentials', {
      params: { query: { tool, repo: cleanRepo } },
    });
    credLoading = false;
    if (res.error) {
      credErr = apiErr(res.error);
      return;
    }
    if (res.data) {
      credBackend = res.data.backend || '';
      credPasswordSet = Boolean(res.data.passwordSet);
      credFields = res.data.fields ?? [];
      credLoadedKey = key;
    }
  }

  function applyPoolChoice(value: string) {
    draft.poolChoice = value;
    if (value === '__custom__' || !value) return;
    const sep = value.indexOf('::');
    if (sep === -1) return;
    const kind = value.slice(0, sep);
    const name = value.slice(sep + 2);
    const match = scrubbablePools.find((p) => p.kind === kind && p.name === name);
    if (match) {
      draft.poolKind = match.kind;
      draft.poolName = match.name;
      draft.poolMountpoint = match.mountpoint || '';
    }
  }

  async function scanPullHostKey() {
    const hostErr = sshHostError(draft.pullSshHost);
    pullScanErr = '';
    pullScanKeys = [];
    if (hostErr) {
      pullScanTarget = pullTarget;
      pullScanErr = hostErr;
      return;
    }
    pullScanning = true;
    const target = pullTarget;
    const res = await scanSSHHostKey(draft.pullSshHost.trim(), Number(draft.pullPort) || 22);
    pullScanning = false;
    pullScanTarget = target;
    if (res.error || !res.data) {
      pullScanErr = res.error ?? 'Host key scan failed.';
      return;
    }
    pullScanKeys = res.data.keys ?? [];
  }

  async function trustPullHostKey(key: SSHHostKeyEntry) {
    if (readOnly) return;
    const ok = await confirmAction({
      title: `Trust ${key.keyType} host key?`,
      message: `Pin ${key.fingerprint} for ${pullTarget}. Only continue if it matches the fingerprint shown on the server itself (ssh-keygen -lf /etc/ssh/ssh_host_*_key.pub).`,
      confirmLabel: 'Trust Host Key',
    });
    if (!ok) return;
    pullTrusting = key.fingerprint;
    const res = await trustSSHHostKey(draft.pullSshHost.trim(), Number(draft.pullPort) || 22, key.line, key.fingerprint);
    pullTrusting = '';
    if (res.error) {
      toast.err(res.error);
      return;
    }
    pullScanKeys = pullScanKeys.map((k) =>
      k.keyType === key.keyType ? { ...k, trusted: k.fingerprint === key.fingerprint } : k,
    );
    toast.ok(`Trusted ${key.keyType} host key for ${pullTarget}.`);
  }

  async function testPullConnection() {
    pullTestErr = '';
    pullTestResult = null;
    const hostErr = sshHostError(draft.pullSshHost);
    if (hostErr || !draft.pullRemotePath.trim().startsWith('/')) {
      pullTestTarget = pullTestKey;
      pullTestErr = hostErr || 'Enter the absolute remote path to test.';
      return;
    }
    pullTesting = true;
    const key = pullTestKey;
    const res = await testSSHConnection({
      sshHost: draft.pullSshHost.trim(),
      port: Number(draft.pullPort) || 22,
      remotePath: draft.pullRemotePath.trim(),
      privateKeyPem: draft.secret.trim() || undefined,
    });
    pullTesting = false;
    pullTestTarget = key;
    if (res.error || !res.data) {
      pullTestErr = res.error ?? 'SSH connection test failed.';
      return;
    }
    pullTestResult = res.data;
  }

  function formatRunTime(iso: string): string {
    return iso.slice(0, 19).replace('T', ' ');
  }

  async function submitEdit(e: SubmitEvent) {
    e.preventDefault();
    if (readOnly || saving) return;
    formErr = '';

    const built = buildJobUpdatePayload(draft, shares, pools);
    if (!built.ok) {
      formErr = built.error;
      toast.err(built.error);
      return;
    }

    saving = true;
    const res = await api.PUT('/api/v1/jobs/{id}', {
      params: { path: { id: job.id } },
      body: built.body,
    });
    saving = false;

    if (res.error) {
      formErr = apiErr(res.error);
      toast.err(formErr);
      return;
    }

    clearDirty('job-edit');
    onSaved(res.data, built.reviewCleared);
  }
</script>

<div class="card stack job-edit-card">
  <div class="between">
    <div class="row">
      <h2 style="margin: 0;">
        {readOnly
          ? `Inspect Job — ${job.name}`
          : reviewInfo
            ? `Review & Edit Job — ${job.name}`
            : `Edit Job — ${job.name}`}
      </h2>
      <span class="badge"><code>{job.kind}</code></span>
      <span class="muted" style="font-size: 12px;">ID: <code>{job.id}</code></span>
    </div>
    <button class="btn sm" type="button" onclick={onClose}>Close</button>
  </div>

  {#if readOnly}
    <div class="notice" style="margin: 0;">
      Read-only viewer: you can inspect this job's settings and schedule preview, but changes cannot be saved.
    </div>
  {/if}

  {#if running && !readOnly}
    <div class="notice warn-box" style="margin: 0;">
      This job is currently running. Name, schedule, and pause state can be updated now; changes to job settings or secrets are blocked until the run finishes.
    </div>
  {/if}

  {#if reviewInfo}
    <div class="review-box stack">
      <div class="row">
        <span class="badge warn">Migration Review Required</span>
        <strong>Action required before this job can run or be scheduled</strong>
      </div>
      <div class="review-reason">{reviewInfo.reason}</div>
      <div class="muted" style="font-size: 12.5px;">{reviewInfo.summary}</div>
      <div class="review-items">
        {#each reviewInfo.items as item}
          <div class="review-item">
            <div class="review-item-head">
              <strong>{item.label}</strong>
              <code>{item.value}</code>
            </div>
            <div class="muted" style="font-size: 12px;">{item.note}</div>
          </div>
        {/each}
      </div>
    </div>
  {/if}

  {#if formErr}
    <div class="notice bad" style="margin: 0;">{formErr}</div>
  {/if}

  <form class="stack" onsubmit={submitEdit} use:trackDirty={{ id: 'job-edit', label: 'the job editor' }}>
    <fieldset class="edit-fieldset stack" disabled={readOnly || saving}>
      <div class="grid-2">
        <label class="field">Name
          <input type="text" bind:value={draft.name} required />
        </label>
        <label class="field">
          <span>
            Schedule (leave blank for manual-only)
            {#if affectedSet.has('schedule')}<span class="badge warn" style="margin-left: 6px;">Review</span>{/if}
          </span>
          <input
            type="text"
            bind:value={draft.schedule}
            oninput={onScheduleInput}
            placeholder="0 2 * * * (Daily at 02:00)"
          />
        </label>
      </div>

      {#if draft.schedule.trim()}
        <div class="sched-preview">
          {#if schedLoading}
            <span class="muted">Checking schedule…</span>
          {:else if schedPreview && !schedPreview.valid}
            <span class="bad-text">Invalid schedule: {schedPreview.error}</span>
          {:else if schedPreview && (schedPreview.next?.length ?? 0) > 0}
            <span class="muted">Next runs ({schedPreview.timeZone}):</span>
            {#each schedPreview.next ?? [] as nextIso}
              <code>{formatRunTime(nextIso)}</code>
            {/each}
          {/if}
        </div>
      {/if}

      {#if !reviewInfo}
        <label class="check">
          <input type="checkbox" bind:checked={draft.enabled} />
          Schedule enabled (uncheck to pause scheduled runs)
        </label>
      {/if}

      <!-- Driver-specific typed settings -->
      {#if draft.kind === 'snap.create'}
        <div class="notice" style="margin: 0; font-size: 12.5px;">
          Target share (<code>{draft.shareName}</code>) and prefix (<code>{draft.snapPrefix}</code>) are locked on existing snapshot jobs so Diskyard keeps owning and pruning the snapshots it created.
        </div>
        <div class="grid-2">
          <label class="field">Target Share (immutable)
            <input type="text" value={draft.shareName} disabled />
          </label>
          <label class="field">Snapshot Prefix (immutable)
            <input type="text" value={draft.snapPrefix} disabled />
          </label>
        </div>
        <label class="field">Keep Count
          <input type="number" bind:value={draft.snapKeepCount} min="0" required />
        </label>

      {:else if draft.kind === 'recycle.prune'}
        <div class="grid-2">
          <label class="field">Target Share
            {#if shares.length > 0}
              <select bind:value={draft.shareName} required>
                {#if draft.shareName && !shares.some((s) => s.name === draft.shareName)}
                  <option value={draft.shareName}>{draft.shareName} (current)</option>
                {/if}
                {#each shares as sh}
                  <option value={sh.name}>{sh.name} ({sh.path})</option>
                {/each}
              </select>
            {:else}
              <input type="text" bind:value={draft.shareName} required />
            {/if}
          </label>
          <label class="field">Delete Recycled Files Older Than (days)
            <input type="number" bind:value={draft.pruneOlderThanDays} min="1" required />
          </label>
        </div>

      {:else if draft.kind === 'maint.snapraid.sync'}
        <div class="muted" style="font-size: 12.5px;">
          {#if snapraidPools.length > 0}
            Syncs detected SnapRAID array: <code>{snapraidPools.map((p) => p.name).join(', ')}</code>.
          {:else}
            Syncs the host's configured SnapRAID parity array (with delete-threshold safety guard).
          {/if}
        </div>

      {:else if draft.kind === 'maint.scrub'}
        {#if scrubbablePools.length > 0}
          <label class="field">Detected Pool / Array
            <select
              value={draft.poolChoice}
              onchange={(e) => applyPoolChoice((e.currentTarget as HTMLSelectElement).value)}
            >
              {#each scrubbablePools as p}
                <option value={`${p.kind}::${p.name}`}>
                  {p.name} ({p.kind.toUpperCase()}{p.mountpoint ? ` · ${p.mountpoint}` : ''})
                </option>
              {/each}
              <option value="__custom__">Other (specify manually)…</option>
            </select>
          </label>
        {/if}
        {#if scrubbablePools.length === 0 || draft.poolChoice === '__custom__'}
          <div class="grid-2">
            <label class="field">Pool Kind
              <select bind:value={draft.poolKind}>
                <option value="zfs">ZFS</option>
                <option value="btrfs">Btrfs</option>
                <option value="mdadm">mdadm</option>
                <option value="snapraid">SnapRAID</option>
              </select>
            </label>
            <label class="field">Pool / Array Name
              <input type="text" bind:value={draft.poolName} placeholder="tank" required />
            </label>
          </div>
          {#if draft.poolKind === 'btrfs'}
            <label class="field">Mountpoint (for Btrfs scrub)
              <input type="text" bind:value={draft.poolMountpoint} placeholder="/mnt/pool" />
            </label>
          {/if}
        {:else}
          <div class="muted" style="font-size: 12px;">
            Selected target: <code>{draft.poolKind}</code> pool <code>{draft.poolName}</code>{draft.poolMountpoint ? ` at ${draft.poolMountpoint}` : ''}.
          </div>
        {/if}

      {:else if draft.kind === 'backup.restic'}
        <div class="field-group {affectedSet.has('source') ? 'review-highlight' : ''}">
          <div class="between">
            <span class="field-caption">
              Backup Source
              {#if affectedSet.has('source')}<span class="badge warn" style="margin-left: 6px;">Review</span>{/if}
            </span>
            <div class="row" style="gap: 6px;">
              <button
                type="button"
                class="chip-btn {draft.backupSourceMode === 'share' ? 'active' : ''}"
                onclick={() => { draft.backupSourceMode = 'share'; }}
              >
                Follow Share
              </button>
              <button
                type="button"
                class="chip-btn {draft.backupSourceMode === 'paths' ? 'active' : ''}"
                onclick={() => { draft.backupSourceMode = 'paths'; }}
              >
                Fixed Paths
              </button>
            </div>
          </div>

          {#if draft.backupSourceMode === 'share'}
            <label class="field">Target Share
              {#if shares.length > 0}
                <select bind:value={draft.shareName}>
                  {#if draft.backupShareId && !shares.some((s) => s.id === draft.backupShareId)}
                    <option value="">Keep current Share ID ({draft.backupShareId})</option>
                  {/if}
                  {#each shares as sh}
                    <option value={sh.name}>{sh.name} ({sh.path})</option>
                  {/each}
                </select>
              {:else}
                <input type="text" value={draft.backupShareId || 'No shares available'} disabled />
              {/if}
            </label>
          {:else}
            <label class="field">Fixed Absolute Paths (one per line)
              <textarea rows="3" bind:value={draft.backupPathsText} placeholder="/srv/media" spellcheck="false"></textarea>
            </label>
          {/if}
        </div>

        <label class="field">
          <span>
            Restic Repository
            {#if affectedSet.has('repo')}<span class="badge warn" style="margin-left: 6px;">Review</span>{/if}
          </span>
          <input type="text" bind:value={draft.backupRepo} placeholder="s3:https://... or /mnt/backup-repo" required />
        </label>

        <div class="grid-2 {affectedSet.has('keepDaily') ? 'review-highlight' : ''}">
          <label class="field">
            <span>
              Keep Daily
              {#if affectedSet.has('keepDaily')}<span class="badge warn" style="margin-left: 6px;">Review</span>{/if}
            </span>
            <input type="number" bind:value={draft.keepDaily} min="0" required />
          </label>
          <label class="field">
            <span>
              Keep Weekly
              {#if affectedSet.has('keepWeekly')}<span class="badge warn" style="margin-left: 6px;">Review</span>{/if}
            </span>
            <input type="number" bind:value={draft.keepWeekly} min="0" required />
          </label>
        </div>

        <div class="field-group">
          <span class="field-caption">Run as root</span>
          <label class="field">LVM volumes (one per line)
            <textarea rows="2" bind:value={draft.backupLvmText} placeholder="vg0/vm-101-disk-0" spellcheck="false"></textarea>
          </label>
          <div class="muted" style="font-size: 12px;">
            A thin volume as <code>group/volume</code>, backed up through a read-only snapshot that is removed afterwards, also when the backup fails.
            Optionally add the folder to mount it on and mount options: <code>vg0/db /mnt/snap/db ro,nouuid,norecovery</code>.
          </div>
          <label class="field">Commands before the backup (one per line)
            <textarea rows="2" bind:value={draft.backupBeforeText} placeholder="/usr/bin/systemctl stop app.service" spellcheck="false"></textarea>
          </label>
          <label class="field">Commands after the backup (one per line)
            <textarea rows="2" bind:value={draft.backupAfterText} placeholder="/usr/bin/systemctl start app.service" spellcheck="false"></textarea>
          </label>
          <div class="muted" style="font-size: 12px;">
            Each starts with the program's full path. There is no shell: put quotes around an argument with spaces.
            If a command before fails, nothing is backed up. The commands after run whenever the commands before ran, also after a failure.
            Only an admin can change these, and the server's owner must allow them in <code>/etc/diskyard/agent.json</code>
            (<code>allowLVMSnapshots</code>, <code>allowBackupHooks</code>).
          </div>
        </div>

      {:else if draft.kind === 'backup.verify'}
        <label class="field">Restic Repository
          <input
            type="text"
            list="edit-verify-repo-suggestions"
            bind:value={draft.backupRepo}
            placeholder="s3:https://... or /mnt/backup-repo"
            required
          />
          <datalist id="edit-verify-repo-suggestions">
            {#each repoSuggestions as item}
              <option value={item.repo}>{item.jobNames.join(', ')}</option>
            {/each}
          </datalist>
        </label>
        <div class="grid-2">
          <label class="field">Read Data Subset (optional)
            <input type="text" bind:value={draft.verifyReadDataSubset} placeholder="e.g. 5% or 500M" />
          </label>
          {#if draft.verifyRandomFile}
            <label class="field">Max Sample File Size (MB)
              <input type="number" bind:value={draft.verifyMaxSampleMB} min="1" />
            </label>
          {/if}
        </div>
        <label class="check">
          <input type="checkbox" bind:checked={draft.verifyRandomFile} />
          Test-restore a random file and verify SHA-256 checksum
        </label>
        <label class="field">Heartbeat / Ping URL (optional)
          <input type="text" bind:value={draft.verifyPingUrl} placeholder="https://hc-ping.com/..." />
        </label>

      {:else if draft.kind === 'backup.watch'}
        <div class="grid-2">
          <label class="field">Backup Tool
            <select bind:value={draft.watchTool}>
              <option value="restic">Restic</option>
              <option value="borg">BorgBackup</option>
              <option value="kopia">Kopia</option>
              <option value="pbs">Proxmox Backup Server (PBS)</option>
            </select>
          </label>
          <label class="field">Max Backup Age (hours)
            <input type="number" bind:value={draft.watchMaxAgeHours} min="1" required />
          </label>
        </div>
        <label class="field">Repository URL / Path
          <input type="text" bind:value={draft.watchRepo} placeholder="s3:https://..., ssh://..., or /mnt/backup-repo" required />
        </label>
        {#if draft.watchTool === 'restic' || draft.watchTool === 'kopia'}
          <label class="field">Host Filter (optional, for shared repositories)
            <input type="text" bind:value={draft.watchHost} placeholder="nas01" spellcheck="false" />
          </label>
        {:else if draft.watchTool === 'pbs'}
          <div class="grid-2">
            <label class="field">PBS Namespace (optional)
              <input type="text" bind:value={draft.watchNamespace} placeholder="prod" spellcheck="false" />
            </label>
            <label class="field">PBS Backup ID (optional, e.g. host/nas or vm/101)
              <input type="text" bind:value={draft.watchBackupId} placeholder="host/nas" spellcheck="false" />
            </label>
          </div>
        {/if}

      {:else if draft.kind === 'mirror.rclone'}
        <div class="grid-2 {affectedSet.has('shareName') ? 'review-highlight' : ''}">
          <label class="field">
            <span>
              Target Share
              {#if affectedSet.has('shareName')}<span class="badge warn" style="margin-left: 6px;">Review</span>{/if}
            </span>
            {#if shares.length > 0}
              <select bind:value={draft.shareName} required>
                {#if draft.shareName && !shares.some((s) => s.name === draft.shareName)}
                  <option value={draft.shareName}>{draft.shareName} (current)</option>
                {/if}
                {#each shares as sh}
                  <option value={sh.name}>{sh.name} ({sh.path})</option>
                {/each}
              </select>
            {:else}
              <input type="text" bind:value={draft.shareName} required />
            {/if}
          </label>
          <label class="field">Cloud Remote
            {#if remotes.length > 0}
              <select bind:value={draft.remoteName} required>
                {#if draft.remoteName && !remotes.some((r) => r.name === draft.remoteName)}
                  <option value={draft.remoteName}>{draft.remoteName} (current)</option>
                {/if}
                {#each remotes as r}
                  <option value={r.name}>{r.name} ({r.provider})</option>
                {/each}
              </select>
            {:else}
              <input type="text" bind:value={draft.remoteName} required />
            {/if}
          </label>
        </div>
        <div class="grid-2 {affectedSet.has('mirrorMode') ? 'review-highlight' : ''}">
          <label class="field">Destination Path on Remote
            <input type="text" bind:value={draft.destPath} placeholder={draft.shareName || 'backups'} required />
          </label>
          <label class="field">
            <span>
              Mode
              {#if affectedSet.has('mirrorMode')}<span class="badge warn" style="margin-left: 6px;">Review</span>{/if}
            </span>
            <select bind:value={draft.mirrorMode}>
              <option value="copy">Copy: never delete at the destination</option>
              <option value="sync">Sync: also delete what is gone from the share</option>
            </select>
          </label>
        </div>
        {#if draft.mirrorMode === 'sync'}
          <label class="field">Maximum deletions per run (0 prevents deletions)
            <input type="number" bind:value={draft.maxDelete} min="0" required />
          </label>
        {/if}
        <label class="check">
          <input type="checkbox" bind:checked={draft.dryRun} />
          Dry-run only (no remote writes)
        </label>

      {:else if draft.kind === 'repl.send'}
        <div class="grid-2">
          <label class="field">Target Share
            {#if shares.length > 0}
              <select bind:value={draft.shareName} required>
                {#if draft.shareName && !shares.some((s) => s.name === draft.shareName)}
                  <option value={draft.shareName}>{draft.shareName} (current)</option>
                {/if}
                {#each shares as sh}
                  <option value={sh.name}>{sh.name} ({sh.path})</option>
                {/each}
              </select>
            {:else}
              <input type="text" bind:value={draft.shareName} required />
            {/if}
          </label>
          <label class="field">Destination Dataset / Pool
            <input type="text" bind:value={draft.replTarget} placeholder="backup-pool/media" required />
          </label>
        </div>
        <div class="grid-2 {affectedSet.has('replKeepOnCopy') ? 'review-highlight' : ''}">
          <label class="field">Remote SSH Host (optional)
            <input type="text" bind:value={draft.replSshHost} placeholder="root@nas2.local" />
          </label>
          <label class="field">
            <span>
              Snapshots to keep on the copy
              {#if affectedSet.has('replKeepOnCopy')}<span class="badge warn" style="margin-left: 6px;">Review</span>{/if}
            </span>
            <input type="number" bind:value={draft.replKeepOnCopy} min="1" max="1000" required />
          </label>
        </div>

      {:else if draft.kind === 'backup.pull.ssh'}
        <div class="grid-2">
          <label class="field">SSH Host
            <input type="text" bind:value={draft.pullSshHost} placeholder="backup@nas.local" autocomplete="off" spellcheck="false" required />
          </label>
          <label class="field">SSH Port
            <input type="number" bind:value={draft.pullPort} min="1" max="65535" required />
          </label>
        </div>
        <label class="field">Remote Path
          <input type="text" bind:value={draft.pullRemotePath} placeholder="/srv/data" spellcheck="false" required />
        </label>

        <div class="field-group">
          <div class="between">
            <span class="field-caption">Destination Folder</span>
            <div class="row" style="gap: 6px;">
              <button
                type="button"
                class="chip-btn {draft.pullDestMode === 'share' ? 'active' : ''}"
                onclick={() => { draft.pullDestMode = 'share'; }}
              >
                Share Folder
              </button>
              <button
                type="button"
                class="chip-btn {draft.pullDestMode === 'custom' ? 'active' : ''}"
                onclick={() => { draft.pullDestMode = 'custom'; }}
              >
                Custom Path
              </button>
            </div>
          </div>
          {#if draft.pullDestMode === 'share'}
            <div class="grid-2">
              <label class="field">Destination Share
                <select bind:value={draft.shareName} required>
                  {#each shares as sh}
                    <option value={sh.name}>{sh.name} ({sh.path})</option>
                  {/each}
                </select>
              </label>
              <label class="field">Folder inside Share (optional)
                <input type="text" bind:value={draft.pullDestSubdir} placeholder="nas-backup" spellcheck="false" />
              </label>
            </div>
          {:else}
            <label class="field">Absolute Destination Path
              <input type="text" bind:value={draft.pullDestPath} placeholder="/srv/backups/nas" spellcheck="false" required />
            </label>
          {/if}
          <div class="muted" style="font-size: 12px;">
            Pulled files land in <code>{pullDestPreview || 'select a destination'}</code>.
          </div>
        </div>

        <div class="grid-2">
          <label class="field">Bandwidth Limit (KB/s, 0 = unlimited)
            <input type="number" bind:value={draft.pullBandwidthKbps} min="0" />
          </label>
          <label class="field">Exclude Patterns (one per line, optional)
            <textarea rows="2" bind:value={draft.pullExcludes} placeholder={'*.tmp\n.cache/'} spellcheck="false"></textarea>
          </label>
        </div>
        <label class="check">
          <input type="checkbox" bind:checked={draft.pullDelete} />
          Mirror deletions (remove destination files that were deleted on the remote)
        </label>

        {#if !readOnly}
          <div class="stack pull-ssh-tools">
            <div class="row">
              <button type="button" class="btn sm" onclick={scanPullHostKey} disabled={pullScanning}>
                {pullScanning ? 'Scanning…' : 'Scan Host Key'}
              </button>
              <button type="button" class="btn sm" onclick={testPullConnection} disabled={pullTesting}>
                {pullTesting ? 'Testing…' : 'Test SSH Connection'}
              </button>
            </div>
            {#if pullScanTarget === pullTarget}
              {#if pullScanErr}
                <div class="notice bad" style="margin: 0;">{pullScanErr}</div>
              {:else if pullScanKeys.length > 0}
                {#each pullScanKeys as key (key.keyType + key.fingerprint)}
                  <div class="between hostkey-row">
                    <div>
                      <code>{key.keyType}</code>
                      <div class="hostkey-fp">{key.fingerprint}</div>
                    </div>
                    {#if key.trusted}
                      <span class="badge ok">Trusted</span>
                    {:else}
                      <button
                        type="button"
                        class="btn sm primary"
                        onclick={() => trustPullHostKey(key)}
                        disabled={pullTrusting !== ''}
                      >
                        {pullTrusting === key.fingerprint ? 'Trusting…' : 'Trust Host Key'}
                      </button>
                    {/if}
                  </div>
                {/each}
              {/if}
            {/if}
            {#if pullTestTarget === pullTestKey}
              {#if pullTestErr}
                <div class="notice bad" style="margin: 0;">{pullTestErr}</div>
              {:else if pullTestResult}
                <div class="notice {pullTestResult.ok ? 'ok' : 'bad'}" style="margin: 0;">
                  {pullTestResult.ok ? 'Connected' : 'Failed'} ({pullTestResult.latencyMs} ms): {pullTestResult.detail}
                </div>
              {/if}
            {/if}
          </div>
        {/if}
      {/if}

      <!-- Job Secret (password or SSH private key) -->
      {#if supportsSecret}
        <div class="field-group">
          <div class="between">
            <span class="field-caption">{secretLabel}</span>
            {#if draft.hasStoredSecret || credPasswordSet}
              <span class="badge ok">Stored (encrypted)</span>
            {:else}
              <span class="badge">Not stored</span>
            {/if}
          </div>
          {#if !readOnly}
            {#if draft.kind === 'backup.pull.ssh'}
              <label class="field">Replace SSH Private Key (leave blank to keep stored key)
                <textarea
                  rows="3"
                  bind:value={draft.secret}
                  disabled={draft.clearSecret}
                  placeholder="-----BEGIN OPENSSH PRIVATE KEY-----"
                  autocomplete="off"
                  spellcheck="false"
                ></textarea>
              </label>
            {:else}
              <label class="field">Replace {secretLabel} (leave blank to keep stored value)
                <input
                  type="password"
                  bind:value={draft.secret}
                  disabled={draft.clearSecret}
                  placeholder={draft.hasStoredSecret || credPasswordSet ? '•••••••• (unchanged)' : 'Enter secret'}
                  autocomplete="new-password"
                />
              </label>
            {/if}
            {#if draft.hasStoredSecret}
              <label class="check">
                <input
                  type="checkbox"
                  bind:checked={draft.clearSecret}
                  onchange={() => { if (draft.clearSecret) draft.secret = ''; }}
                />
                Clear stored job secret on save
              </label>
            {/if}
          {:else}
            <div class="muted" style="font-size: 12px;">
              Secrets are encrypted at rest and never displayed.
            </div>
          {/if}
        </div>
      {/if}

      <!-- Repository Storage Credentials (for S3/B2/etc. backends) -->
      {#if currentRepoInfo}
        {@const expectedKey = `${currentRepoInfo.tool}::${currentRepoInfo.repo}`}
        <div class="field-group">
          <div class="between">
            <div>
              <span class="field-caption">Repository Storage Credentials</span>
              {#if credBackend}
                <span class="badge" style="margin-left: 6px;">{credBackend}</span>
              {/if}
            </div>
            {#if credLoadedKey !== expectedKey}
              <button
                type="button"
                class="btn sm"
                disabled={credLoading}
                onclick={() => loadRepoCredentials(currentRepoInfo.tool, currentRepoInfo.repo)}
              >
                {credLoading ? 'Loading…' : 'Load Credentials'}
              </button>
            {/if}
          </div>
          {#if credErr}
            <div class="notice bad" style="margin: 0;">{credErr}</div>
          {:else if credLoading}
            <div class="muted" style="font-size: 12px;">Checking storage credentials…</div>
          {:else if credFields.length === 0}
            <div class="muted" style="font-size: 12px;">
              No extra storage backend credentials needed for this repository.
            </div>
          {:else}
            <div class="stack" style="gap: 10px;">
              {#each credFields as f (f.key)}
                <div class="cred-row">
                  <div class="between">
                    <span style="font-size: 12.5px;">
                      <strong>{f.label}</strong>
                      <code style="margin-left: 4px;">{f.key}</code>
                      {#if f.required}<span class="muted"> (required)</span>{/if}
                    </span>
                    <span class="badge {f.set ? 'ok' : ''}">{f.set ? 'Stored' : 'Not set'}</span>
                  </div>
                  {#if f.help}
                    <div class="muted" style="font-size: 12px;">{f.help}</div>
                  {/if}
                  {#if !readOnly}
                    {#if f.multiline}
                      <textarea
                        rows="2"
                        value={draft.repoCredValues[f.key] ?? ''}
                        disabled={Boolean(draft.repoCredClear[f.key])}
                        placeholder={f.set ? 'Leave blank to keep stored value' : (f.value || '')}
                        oninput={(e) => {
                          draft.repoCredValues = { ...draft.repoCredValues, [f.key]: (e.currentTarget as HTMLTextAreaElement).value };
                        }}
                      ></textarea>
                    {:else}
                      <input
                        type={f.secret ? 'password' : 'text'}
                        value={draft.repoCredValues[f.key] ?? ''}
                        disabled={Boolean(draft.repoCredClear[f.key])}
                        placeholder={f.set ? (f.secret ? '•••••••• (unchanged)' : (f.value || 'Leave blank to keep stored value')) : ''}
                        autocomplete="off"
                        oninput={(e) => {
                          draft.repoCredValues = { ...draft.repoCredValues, [f.key]: (e.currentTarget as HTMLInputElement).value };
                        }}
                      />
                    {/if}
                    {#if f.set}
                      <label class="check" style="font-size: 12px;">
                        <input
                          type="checkbox"
                          checked={Boolean(draft.repoCredClear[f.key])}
                          onchange={(e) => {
                            const checked = (e.currentTarget as HTMLInputElement).checked;
                            draft.repoCredClear = { ...draft.repoCredClear, [f.key]: checked };
                            if (checked) {
                              draft.repoCredValues = { ...draft.repoCredValues, [f.key]: '' };
                            }
                          }}
                        />
                        Clear stored {f.label}
                      </label>
                    {/if}
                  {:else if !f.secret && f.value}
                    <code style="font-size: 12px;">{f.value}</code>
                  {/if}
                </div>
              {/each}
            </div>
          {/if}
        </div>
      {/if}

      <!-- Explicit Migration Review Confirmation Gate -->
      {#if reviewInfo && !readOnly}
        <div class="review-gate stack">
          <label class="check">
            <input
              type="checkbox"
              bind:checked={draft.reviewConfirmed}
              onchange={() => { if (!draft.reviewConfirmed) draft.enableAfterReview = false; }}
            />
            <strong>I have reviewed the affected settings above and approve clearing the migration review block.</strong>
          </label>
          <label class="check {draft.reviewConfirmed ? '' : 'muted'}">
            <input
              type="checkbox"
              bind:checked={draft.enableAfterReview}
              disabled={!draft.reviewConfirmed}
            />
            Enable schedule immediately after saving (leave unchecked to keep paused)
          </label>
          <div class="muted" style="font-size: 12px;">
            {#if draft.reviewConfirmed}
              Saving will clear the migration review marker and {draft.enableAfterReview ? 'enable the schedule' : 'keep the job paused until you resume or run it'}.
            {:else}
              Saving without checking the box above keeps the migration review block in place and keeps the job paused.
            {/if}
          </div>
        </div>
      {/if}
    </fieldset>

    <div class="row">
      {#if !readOnly}
        <button class="btn primary" type="submit" disabled={saving}>
          {#if saving}
            Saving…
          {:else if reviewInfo && draft.reviewConfirmed}
            {draft.enableAfterReview ? 'Approve Review & Enable' : 'Approve Review & Save Paused'}
          {:else if reviewInfo}
            Save Draft (Keep Review Block)
          {:else}
            Save Changes
          {/if}
        </button>
      {/if}
      <button class="btn" type="button" onclick={onClose} disabled={saving}>
        {readOnly ? 'Close' : 'Cancel'}
      </button>
    </div>
  </form>
</div>

<style>
  .job-edit-card {
    border-color: var(--accent);
  }
  .edit-fieldset {
    border: 0;
    padding: 0;
    margin: 0;
    min-width: 0;
  }
  .warn-box {
    border-color: var(--warn);
    color: var(--warn);
    background: color-mix(in srgb, var(--warn) 10%, transparent);
  }
  .review-box {
    gap: 10px;
    padding: 12px 14px;
    border-radius: 8px;
    border: 1px solid var(--warn);
    background: color-mix(in srgb, var(--warn) 10%, transparent);
  }
  .review-reason {
    font-weight: 500;
    color: var(--text);
  }
  .review-items {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
    gap: 8px;
  }
  .review-item {
    padding: 8px 10px;
    border-radius: 7px;
    background: var(--surface);
    border: 1px solid var(--border);
    display: flex;
    flex-direction: column;
    gap: 4px;
    overflow-wrap: anywhere;
  }
  .review-item-head {
    display: flex;
    flex-direction: column;
    gap: 2px;
    font-size: 12.5px;
  }
  .review-highlight {
    padding: 10px 12px;
    border-radius: 8px;
    border: 1px solid color-mix(in srgb, var(--warn) 55%, var(--border));
    background: color-mix(in srgb, var(--warn) 6%, transparent);
  }
  .review-gate {
    gap: 8px;
    padding: 12px 14px;
    border-radius: 8px;
    border: 1px solid var(--border);
    background: var(--surface-2);
  }
  .field-group {
    display: flex;
    flex-direction: column;
    gap: 10px;
    padding: 10px 12px;
    border: 1px solid var(--border);
    border-radius: 8px;
    background: var(--bg);
  }
  .field-caption {
    font-size: 12.5px;
    font-weight: 600;
    color: var(--text);
  }
  .cred-row {
    display: flex;
    flex-direction: column;
    gap: 6px;
    padding-top: 8px;
    border-top: 1px solid var(--border);
  }
  .cred-row:first-child {
    padding-top: 0;
    border-top: none;
  }
  .sched-preview {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
    font-size: 12px;
    padding: 6px 10px;
    border-radius: 7px;
    background: var(--bg);
    border: 1px solid var(--border);
  }
  .bad-text {
    color: var(--bad);
  }
  .pull-ssh-tools {
    gap: 8px;
    padding: 10px 12px;
    border: 1px dashed var(--border);
    border-radius: 8px;
  }
  .hostkey-row {
    padding: 6px 0;
    border-top: 1px solid var(--border);
  }
  .hostkey-fp {
    font-family: var(--mono);
    font-size: 12px;
    word-break: break-all;
  }
</style>
