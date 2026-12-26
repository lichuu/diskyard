<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import { clearDirty, trackDirty } from '../lib/dirty.svelte';
  import { sshHostError, type ResticRepoSuggestion } from '../lib/helpers';
  import { SCHEDULE_CHOICES, moveFolderHasNfs, scheduleChoice, scheduleFor, type FolderRuleLike } from '../lib/protection';
  import BackupProgram from './BackupProgram.svelte';
  import FolderRulePicker from './FolderRulePicker.svelte';
  import {
    REPORT_TYPES,
    buildJobUpdatePayload,
    jobRepoInfo,
    keepWords,
    jobToEditorState,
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
  type RepoPrice = components['schemas']['RepoPrice'];
  type SchedulePreview = components['schemas']['SchedulePreview'];

  let {
    job,
    shares,
    pools,
    remotes,
    folderRules = [],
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
    folderRules?: FolderRuleLike[];
    repoSuggestions: ResticRepoSuggestion[];
    running?: boolean;
    readOnly?: boolean;
    onSaved: (updated: Job) => void;
    onClose: () => void;
  } = $props();

  let loadedJobId = $state('');
  let draft = $state<JobEditorState>(untrack(() => jobToEditorState(job, shares, pools)));
  let saving = $state(false);
  let schedPick = $state(untrack(() => scheduleChoice(job.schedule || '')));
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
  // What the repository's storage costs, as loaded and as typed.
  let savedPrice = $state<RepoPrice | null>(null);
  let pricePerTB = $state<number | null>(null);
  let priceFreeGB = $state<number | null>(null);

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

  let hasPrice = $derived(draft.kind === 'backup.restic' && credBackend !== 'local');

  function setPrice(p: RepoPrice | null) {
    savedPrice = p;
    pricePerTB = p?.pricePerTB ?? null;
    priceFreeGB = p?.pricePerTB === undefined ? null : p.freeGB;
  }

  // Credentials typed for one repository must never follow a destination edit.
  let repoKey = $derived(currentRepoInfo ? JSON.stringify([currentRepoInfo.tool, currentRepoInfo.repo]) : '');
  let requestNumber = 0;
  $effect(() => {
    repoKey;
    untrack(() => {
      requestNumber++;
      credLoadedKey = '';
      credLoading = false;
      credFields = [];
      credBackend = '';
      credPasswordSet = false;
      credErr = '';
      setPrice(null);
      draft.repoCredValues = {};
      draft.repoCredClear = {};
    });
  });

  let supportsSecret = $derived(
    draft.kind === 'backup.restic' ||
      draft.kind === 'backup.verify' ||
      draft.kind === 'backup.watch' ||
      draft.kind === 'backup.pull.ssh',
  );

  let secretLabel = $derived(
    draft.kind === 'backup.pull.ssh'
      ? 'SSH private key'
      : draft.kind === 'backup.watch'
        ? 'Repository password'
        : 'Backup password',
  );
  let secretStored = $derived(draft.hasStoredSecret || credPasswordSet);
  // Open when it holds something besides the counts; then left to the person.
  let keepOpen = $state(untrack(() => Boolean(draft.backupExcludeText.trim()) || draft.pruneEvery === 'week'));
  let hooksOpen = $state(untrack(() => hasHooks(draft)));
  function hasHooks(d: JobEditorState): boolean {
    return Boolean(d.backupLvmText.trim() || d.backupBeforeText.trim() || d.backupAfterText.trim());
  }
  let excludeCount = $derived(draft.backupExcludeText.split('\n').filter((l) => l.trim()).length);
  let reportChoices = $derived(
    REPORT_TYPES.some((r) => r.value === draft.reportType)
      ? REPORT_TYPES
      : [...REPORT_TYPES, { value: draft.reportType, label: draft.reportType }],
  );
  // A stored token goes only to the monitor it was saved for.
  let reportTokenStored = $derived.by(() => {
    const r = draft.originalSpec.report as { type?: unknown; url?: unknown } | undefined;
    return draft.reportHasToken && r?.type === draft.reportType && r?.url === draft.reportUrl.trim();
  });
  let reportSummary = $derived(
    draft.reportType
      ? `Report, ${reportChoices.find((r) => r.value === draft.reportType)?.label ?? draft.reportType}${reportTokenStored ? ', token saved' : ''}`
      : 'Report, none',
  );

  function resetForJob(nextJob: Job) {
    draft = jobToEditorState(nextJob, shares, pools);
    loadedJobId = nextJob.id;
    keepOpen = Boolean(draft.backupExcludeText.trim()) || draft.pruneEvery === 'week';
    hooksOpen = hasHooks(draft);
    schedPick = scheduleChoice(nextJob.schedule || '');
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

  function pickSchedule(value: string) {
    schedPick = value;
    if (value === 'custom') return;
    draft.schedule = scheduleFor(value, draft.schedule);
    void fetchSchedulePreview(draft.schedule);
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
    const key = JSON.stringify([tool, cleanRepo]);
    const request = ++requestNumber;
    credLoading = true;
    credErr = '';
    const res = await api.GET('/api/v1/backups/credentials', {
      params: { query: { tool, repo: cleanRepo } },
    });
    if (request !== requestNumber || key !== repoKey) return;
    credLoading = false;
    if (res.error) {
      credErr = apiErr(res.error);
      return;
    }
    if (res.data) {
      credBackend = res.data.backend || '';
      credPasswordSet = Boolean(res.data.passwordSet);
      credFields = res.data.fields ?? [];
      setPrice(res.data.price ?? null);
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
      confirmLabel: 'Trust this key',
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
    if (savedPrice && hasPrice && currentRepoInfo) {
      const next = pricePerTB === null ? { freeGB: 0 } : { pricePerTB, freeGB: priceFreeGB ?? 0 };
      if (next.pricePerTB !== savedPrice.pricePerTB || next.freeGB !== savedPrice.freeGB) {
        const set = await api.PUT('/api/v1/backups/price', { body: { repo: currentRepoInfo.repo, ...next } });
        if (set.error) {
          saving = false;
          formErr = apiErr(set.error);
          toast.err(formErr);
          return;
        }
        savedPrice = next;
      }
    }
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
    onSaved(res.data);
  }
</script>

<section class="inset stack" aria-label={readOnly ? `Settings of ${job.name}` : `Edit ${job.name}`}>
  <div class="between">
    <h3>{readOnly ? 'Settings' : 'Change this job'}</h3>
    <button class="btn sm" type="button" onclick={onClose}>Close</button>
  </div>

  {#if running && !readOnly}
    <div class="notice warn-box">Running now. Until it finishes you can only change the name, the schedule and pausing.</div>
  {/if}

  <form class="stack" onsubmit={submitEdit} {@attach trackDirty({ id: 'job-edit', label: 'the job editor' })}>
    <fieldset class="edit-fieldset stack" disabled={readOnly || saving}>
      <label class="field">Name
        <input type="text" bind:value={draft.name} required />
      </label>

      <div>
        <span class="field-title">When</span>
        <div class="choices short">
          {#each SCHEDULE_CHOICES as c (c.value)}
            <label class={['choice', { picked: schedPick === c.value }]}>
              <input type="radio" name={`edit-schedule-${job.id}`} checked={schedPick === c.value} onchange={() => pickSchedule(c.value)} />
              <span>{c.label}</span>
            </label>
          {/each}
        </div>
      </div>
      {#if schedPick === 'custom'}
        <label class="field">Cron schedule
          <input
            type="text"
            bind:value={draft.schedule}
            oninput={onScheduleInput}
            placeholder="30 2 * * *"
            spellcheck="false"
          />
        </label>
      {/if}
      {#if draft.schedule.trim()}
        <div class="sched-preview small">
          {#if schedLoading}
            <span class="muted">Checking…</span>
          {:else if schedPreview && !schedPreview.valid}
            <span class="bad-text">Not a valid schedule: {schedPreview.error}</span>
          {:else if schedPreview && (schedPreview.next?.length ?? 0) > 0}
            <span class="muted">Next ({schedPreview.timeZone}):</span>
            {#each schedPreview.next ?? [] as nextIso}
              <span>{formatRunTime(nextIso)}</span>
            {/each}
          {/if}
        </div>
      {/if}

      <label class="tick">
        <input type="checkbox" bind:checked={draft.enabled} />
        <span>Run on schedule (off pauses it)</span>
      </label>

      {#if draft.kind === 'snap.create'}
        <div class="well">
          <span class="well-name">Share, cannot change</span>
          <span>{draft.shareName}, names start with “{draft.snapPrefix}”</span>
        </div>
        <label class="field narrow">Snapshots to keep
          <input type="number" bind:value={draft.snapKeepCount} min="0" required />
        </label>

      {:else if draft.kind === 'recycle.prune'}
        <div class="grid-2">
          <label class="field">Share
            {#if shares.length > 0}
              <select bind:value={draft.shareName} required>
                {#if draft.shareName && !shares.some((s) => s.name === draft.shareName)}
                  <option value={draft.shareName}>{draft.shareName} (current)</option>
                {/if}
                {#each shares as sh}
                  <option value={sh.name}>{sh.name}</option>
                {/each}
              </select>
            {:else}
              <input type="text" bind:value={draft.shareName} required />
            {/if}
          </label>
          <label class="field">Delete files deleted more than (days) ago
            <input type="number" bind:value={draft.pruneOlderThanDays} min="1" required />
          </label>
        </div>

      {:else if draft.kind === 'placement.move'}
        <FolderRulePicker rules={folderRules} bind:value={draft.placementRuleId} name="edit-job-folder" />
        <label class="field narrow">Only move files unchanged for (hours)
          <input type="number" bind:value={draft.placementMinAgeHours} min="0" max="87600" step="1" />
        </label>
        <label class="tick">
          <input type="checkbox" bind:checked={draft.placementCloseFolder} />
          <span>Close the folder while files move<br /><span class="muted small">Disconnects its users for a few minutes.</span></span>
        </label>
        {#if draft.placementCloseFolder && moveFolderHasNfs(shares, folderRules, draft.placementRuleId)}
          <label class="tick">
            <input type="checkbox" bind:checked={draft.placementStopNfsV3} />
            <span>Also stop its NFS export meanwhile</span>
          </label>
        {/if}

      {:else if draft.kind === 'maint.snapraid.sync'}
        {#if snapraidPools.length > 0}<p class="small">Pool: {snapraidPools.map((p) => p.name).join(', ')}</p>{/if}

      {:else if draft.kind === 'maint.scrub'}
        <div>
          <span class="field-title">Pool</span>
          <div class="choices">
            {#each scrubbablePools as p (p.kind + p.name)}
              {const v = $derived(`${p.kind}::${p.name}`)}
              <label class={['choice', { picked: draft.poolChoice === v }]}>
                <input type="radio" name={`edit-pool-${job.id}`} checked={draft.poolChoice === v} onchange={() => applyPoolChoice(v)} />
                <span class="choice-text"><span>{p.name}</span><span class="muted small">{p.kind.toUpperCase()}{p.mountpoint ? `, ${p.mountpoint}` : ''}</span></span>
              </label>
            {/each}
            <label class={['choice', { picked: scrubbablePools.length === 0 || draft.poolChoice === '__custom__' }]}>
              <input type="radio" name={`edit-pool-${job.id}`} checked={scrubbablePools.length === 0 || draft.poolChoice === '__custom__'} onchange={() => applyPoolChoice('__custom__')} />
              <span>Another pool</span>
            </label>
          </div>
        </div>
        {#if scrubbablePools.length === 0 || draft.poolChoice === '__custom__'}
          <div class="grid-2">
            <label class="field">Pool type
              <select bind:value={draft.poolKind}>
                <option value="zfs">ZFS</option>
                <option value="btrfs">Btrfs</option>
                <option value="mdadm">mdadm</option>
                <option value="snapraid">SnapRAID</option>
              </select>
            </label>
            <label class="field">Pool name
              <input type="text" bind:value={draft.poolName} placeholder="tank" required />
            </label>
          </div>
          {#if draft.poolKind === 'btrfs'}
            <label class="field">Folder it is mounted on
              <input type="text" bind:value={draft.poolMountpoint} placeholder="/mnt/pool" />
            </label>
          {/if}
        {/if}

      {:else if draft.kind === 'backup.restic'}
        <div>
          <span class="field-title">What to back up</span>
          <div class="choices">
            <label class={['choice', { picked: draft.backupSourceMode === 'share' }]}>
              <input type="radio" name={`edit-source-${job.id}`} checked={draft.backupSourceMode === 'share'} onchange={() => { draft.backupSourceMode = 'share'; }} />
              <span>A share</span>
            </label>
            <label class={['choice', { picked: draft.backupSourceMode === 'paths' }]}>
              <input type="radio" name={`edit-source-${job.id}`} checked={draft.backupSourceMode === 'paths'} onchange={() => { draft.backupSourceMode = 'paths'; }} />
              <span>Folders</span>
            </label>
          </div>
        </div>
        {#if draft.backupSourceMode === 'share'}
          <label class="field">Share
            {#if shares.length > 0}
              <select bind:value={draft.backupShareId} required>
                <option value="" disabled>Select a share</option>
                {#if draft.backupShareId && !shares.some((s) => s.id === draft.backupShareId)}
                  <option value={draft.backupShareId}>Keep the current share ({draft.backupShareId})</option>
                {/if}
                {#each shares as sh}
                  <option value={sh.id}>{sh.name}</option>
                {/each}
              </select>
            {:else}
              <input type="text" value={draft.backupShareId || 'No shares yet'} disabled />
            {/if}
          </label>
        {:else}
          <label class="field">Folders (one per line)
            <textarea rows="3" bind:value={draft.backupPathsText} placeholder={'/srv/media\n/srv/photos'} spellcheck="false"></textarea>
          </label>
        {/if}
        <label class="tick">
          <input type="checkbox" bind:checked={draft.backupSettings} />
          <span>Diskyard's settings</span>
        </label>

        <label class="field">Where the backup goes
          <input type="text" bind:value={draft.backupRepo} placeholder="s3:https://... or /mnt/backup-repo" required />
        </label>
        <BackupProgram bind:value={draft.backupProgram} name={`edit-program-${job.id}`} />

        <details class="reveal" bind:open={keepOpen}>
          <summary>Keep {keepWords(draft.keepDaily, draft.keepWeekly, draft.keepMonthly)}{excludeCount ? `, ${excludeCount} excluded` : ''}</summary>
          <div class="stack sub">
            <div class="trio">
              <label class="field">Daily
                <input type="number" bind:value={draft.keepDaily} min="0" required />
              </label>
              <label class="field">Weekly
                <input type="number" bind:value={draft.keepWeekly} min="0" required />
              </label>
              <label class="field">Monthly
                <input type="number" bind:value={draft.keepMonthly} min="0" />
              </label>
            </div>
            <div>
              <span class="field-title">Prune</span>
              <div class="choices short">
                <label class={['choice', { picked: draft.pruneEvery === '' }]}>
                  <input type="radio" name={`edit-prune-${job.id}`} value="" bind:group={draft.pruneEvery} />
                  <span>After every backup</span>
                </label>
                <label class={['choice', { picked: draft.pruneEvery === 'week' }]}>
                  <input type="radio" name={`edit-prune-${job.id}`} value="week" bind:group={draft.pruneEvery} />
                  <span>Weekly</span>
                </label>
              </div>
            </div>
            <label class="field">Exclude (one pattern per line)
              <textarea rows="2" bind:value={draft.backupExcludeText} placeholder={'*.tmp\n/srv/media/cache'} spellcheck="false"></textarea>
            </label>
          </div>
        </details>

        <details class="reveal" bind:open={hooksOpen}>
          <summary>Commands before and after, LVM volumes</summary>
          <div class="stack sub">
            <label class="field">Commands before the backup (one per line)
              <textarea rows="2" bind:value={draft.backupBeforeText} placeholder="/usr/bin/systemctl stop app.service" spellcheck="false"></textarea>
            </label>
            <label class="field">Commands after the backup (one per line)
              <textarea rows="2" bind:value={draft.backupAfterText} placeholder="/usr/bin/systemctl start app.service" spellcheck="false"></textarea>
            </label>
            <label class="field">LVM volumes (one per line)
              <textarea rows="2" bind:value={draft.backupLvmText} placeholder="vg0/vm-101-disk-0" spellcheck="false"></textarea>
            </label>
            <ul class="facts small muted">
              <li>Commands run as root, with the program's full path and no shell. Quote an argument with spaces.</li>
              <li>If a command before fails, nothing is backed up. The commands after always run.</li>
              <li>A volume is <code>group/volume</code>, read through a snapshot that is removed afterwards. Add a folder and mount options to mount it: <code>vg0/db /mnt/snap/db ro,nouuid,norecovery</code>.</li>
              <li>The server's owner allows these in <code>/etc/diskyard/agent.json</code> (<code>allowBackupHooks</code>, <code>allowLVMSnapshots</code>).</li>
            </ul>
          </div>
        </details>

      {:else if draft.kind === 'backup.verify'}
        <label class="field">Backup to check
          <input
            type="text"
            list={`edit-verify-repo-${job.id}`}
            bind:value={draft.backupRepo}
            placeholder="s3:https://... or /mnt/backup-repo"
            required
          />
          <datalist id={`edit-verify-repo-${job.id}`}>
            {#each repoSuggestions as item}
              <option value={item.repo}>{item.jobNames.join(', ')}</option>
            {/each}
          </datalist>
        </label>
        <BackupProgram bind:value={draft.backupProgram} name={`edit-program-${job.id}`} />
        <label class="tick">
          <input type="checkbox" bind:checked={draft.verifyRandomFile} />
          <span>Test-restore a random file and compare its checksum</span>
        </label>
        <details class="reveal">
          <summary>Check settings</summary>
          <div class="stack sub">
            <div class="grid-2">
              <label class="field">Also read this much data
                <input type="text" bind:value={draft.verifyReadDataSubset} placeholder="5% or 500M" />
              </label>
              {#if draft.verifyRandomFile}
                <label class="field">Largest test file (MB)
                  <input type="number" bind:value={draft.verifyMaxSampleMB} min="1" />
                </label>
              {/if}
            </div>
            <label class="field">Ping this address when done
              <input type="text" bind:value={draft.verifyPingUrl} placeholder="https://hc-ping.com/..." />
            </label>
          </div>
        </details>

      {:else if draft.kind === 'backup.watch'}
        <div>
          <span class="field-title">Backup tool</span>
          <div class="choices">
            {#each [['restic', 'Restic'], ['borg', 'BorgBackup'], ['kopia', 'Kopia'], ['pbs', 'Proxmox Backup Server']] as [v, l] (v)}
              <label class={['choice', { picked: draft.watchTool === v }]}>
                <input type="radio" name={`edit-tool-${job.id}`} value={v} bind:group={draft.watchTool} />
                <span>{l}</span>
              </label>
            {/each}
          </div>
        </div>
        <label class="field">Where the backup is
          <input type="text" bind:value={draft.watchRepo} placeholder="s3:https://..., ssh://..., or /mnt/backup-repo" required />
        </label>
        {#if draft.watchTool === 'restic'}
          <BackupProgram bind:value={draft.backupProgram} name={`edit-program-${job.id}`} />
        {/if}
        <label class="field">Folders in the backup (one per line)
          <textarea rows="3" bind:value={draft.watchPathsText} placeholder={'/srv/media\n/srv/photos'} spellcheck="false"></textarea>
        </label>
        <label class="field narrow">Warn when older than (hours)
          <input type="number" bind:value={draft.watchMaxAgeHours} min="1" required />
        </label>
        {#if draft.watchTool === 'restic' || draft.watchTool === 'kopia'}
          <details class="reveal">
            <summary>Only one machine's backups</summary>
            <label class="field">Host name
              <input type="text" bind:value={draft.watchHost} placeholder="nas01" spellcheck="false" />
            </label>
          </details>
        {:else if draft.watchTool === 'pbs'}
          <details class="reveal">
            <summary>Namespace and backup ID</summary>
            <div class="grid-2">
              <label class="field">Namespace
                <input type="text" bind:value={draft.watchNamespace} placeholder="prod" spellcheck="false" />
              </label>
              <label class="field">Backup ID
                <input type="text" bind:value={draft.watchBackupId} placeholder="host/nas" spellcheck="false" />
              </label>
            </div>
          </details>
        {/if}

      {:else if draft.kind === 'mirror.rclone'}
        <div class="grid-2">
          <label class="field">Share
            {#if shares.length > 0}
              <select bind:value={draft.shareName} required>
                {#if draft.shareName && !shares.some((s) => s.name === draft.shareName)}
                  <option value={draft.shareName}>{draft.shareName} (current)</option>
                {/if}
                {#each shares as sh}
                  <option value={sh.name}>{sh.name}</option>
                {/each}
              </select>
            {:else}
              <input type="text" bind:value={draft.shareName} required />
            {/if}
          </label>
          <label class="field">Cloud storage
            {#if remotes.length > 0}
              <select bind:value={draft.remoteName} required>
                {#if draft.remoteName && !remotes.some((r) => r.name === draft.remoteName)}
                  <option value={draft.remoteName}>{draft.remoteName} (current)</option>
                {/if}
                {#each remotes as r}
                  <option value={r.name}>{r.name}</option>
                {/each}
              </select>
            {:else}
              <input type="text" bind:value={draft.remoteName} required />
            {/if}
          </label>
        </div>
        <div class="choices">
          <label class={['choice', { picked: draft.mirrorMode === 'copy' }]}>
            <input type="radio" name={`edit-mode-${job.id}`} value="copy" bind:group={draft.mirrorMode} />
            <span>Copy</span>
          </label>
          <label class={['choice', { picked: draft.mirrorMode === 'sync' }]}>
            <input type="radio" name={`edit-mode-${job.id}`} value="sync" bind:group={draft.mirrorMode} />
            <span class="choice-text"><span>Mirror</span><span class="muted small">Also deletes what is gone here</span></span>
          </label>
        </div>
        {#if draft.mirrorMode === 'sync'}
          <label class="field narrow">Most deletions per run (0 stops all)
            <input type="number" bind:value={draft.maxDelete} min="0" required />
          </label>
        {/if}
        <details class="reveal">
          <summary>Folder in the cloud, {draft.destPath || 'remote root'}</summary>
          <div class="stack sub">
            <label class="field">Folder in the cloud
              <input type="text" bind:value={draft.destPath} placeholder="Remote root" required={Boolean(draft.originalSpec.destPath)} />
            </label>
            <label class="tick">
              <input type="checkbox" bind:checked={draft.dryRun} />
              <span>Practice run only, write nothing</span>
            </label>
          </div>
        </details>

      {:else if draft.kind === 'repl.send'}
        <div class="grid-2">
          <label class="field">Share
            {#if shares.length > 0}
              <select bind:value={draft.shareName} required>
                {#if draft.shareName && !shares.some((s) => s.name === draft.shareName)}
                  <option value={draft.shareName}>{draft.shareName} (current)</option>
                {/if}
                {#each shares as sh}
                  <option value={sh.name}>{sh.name}</option>
                {/each}
              </select>
            {:else}
              <input type="text" bind:value={draft.shareName} required />
            {/if}
          </label>
          <label class="field">Send to (pool or dataset)
            <input type="text" bind:value={draft.replTarget} placeholder="backup-pool/media" required />
          </label>
        </div>
        <details class="reveal">
          <summary>Another machine, snapshots kept there</summary>
          <div class="grid-2">
            <label class="field">SSH host
              <input type="text" bind:value={draft.replSshHost} placeholder="root@nas2.local" />
            </label>
            <label class="field">Snapshots to keep on the copy
              <input type="number" bind:value={draft.replKeepOnCopy} min="1" max="1000" required />
            </label>
          </div>
        </details>

      {:else if draft.kind === 'backup.pull.ssh'}
        <div class="grid-2">
          <label class="field">Machine (user@host)
            <input type="text" bind:value={draft.pullSshHost} placeholder="backup@nas.local" autocomplete="off" spellcheck="false" required />
          </label>
          <label class="field">Folder on it
            <input type="text" bind:value={draft.pullRemotePath} placeholder="/srv/data" spellcheck="false" required />
          </label>
        </div>

        <div>
          <span class="field-title">Where the files go</span>
          <div class="choices">
            <label class={['choice', { picked: draft.pullDestMode === 'share' }]}>
              <input type="radio" name={`edit-dest-${job.id}`} checked={draft.pullDestMode === 'share'} onchange={() => { draft.pullDestMode = 'share'; }} />
              <span>A share</span>
            </label>
            <label class={['choice', { picked: draft.pullDestMode === 'custom' }]}>
              <input type="radio" name={`edit-dest-${job.id}`} checked={draft.pullDestMode === 'custom'} onchange={() => { draft.pullDestMode = 'custom'; }} />
              <span>Another folder</span>
            </label>
          </div>
        </div>
        {#if draft.pullDestMode === 'share'}
          <div class="grid-2">
            <label class="field">Share
              <select bind:value={draft.shareName} required>
                {#each shares as sh}
                  <option value={sh.name}>{sh.name}</option>
                {/each}
              </select>
            </label>
            <label class="field">Folder inside it
              <input type="text" bind:value={draft.pullDestSubdir} placeholder="nas-backup" spellcheck="false" />
            </label>
          </div>
        {:else}
          <label class="field">Folder
            <input type="text" bind:value={draft.pullDestPath} placeholder="/srv/backups/nas" spellcheck="false" required />
          </label>
        {/if}
        {#if pullDestPreview}<span class="muted small">Files land in <span class="path">{pullDestPreview}</span></span>{/if}

        <details class="reveal">
          <summary>Port, speed limit, skipped files, deletions</summary>
          <div class="stack sub">
            <div class="grid-2">
              <label class="field">SSH port
                <input type="number" bind:value={draft.pullPort} min="1" max="65535" required />
              </label>
              <label class="field">Speed limit (KB/s, 0 = none)
                <input type="number" bind:value={draft.pullBandwidthKbps} min="0" />
              </label>
            </div>
            <label class="field">Skip these (one pattern per line)
              <textarea rows="2" bind:value={draft.pullExcludes} placeholder={'*.tmp\n.cache/'} spellcheck="false"></textarea>
            </label>
            <label class="tick">
              <input type="checkbox" bind:checked={draft.pullDelete} />
              <span>Delete files here that were deleted there</span>
            </label>
          </div>
        </details>

        {#if !readOnly}
          <div class="well stack sub">
            <span class="well-name">Check the connection</span>
            <div class="row">
              <button type="button" class="btn sm" onclick={testPullConnection} disabled={pullTesting}>
                {pullTesting ? 'Testing…' : 'Test connection'}
              </button>
              <button type="button" class="btn sm" onclick={scanPullHostKey} disabled={pullScanning}>
                {pullScanning ? 'Scanning…' : 'Scan host key'}
              </button>
            </div>
            {#if pullScanTarget === pullTarget}
              {#if pullScanErr}
                <div class="notice bad">{pullScanErr}</div>
              {:else if pullScanKeys.length > 0}
                {#each pullScanKeys as key (key.keyType + key.fingerprint)}
                  <div class="between hostkey-row">
                    <div>
                      <code>{key.keyType}</code>
                      <div class="hostkey-fp">{key.fingerprint}</div>
                    </div>
                    {#if key.trusted}
                      <span class="badge state on">Trusted</span>
                    {:else}
                      <button
                        type="button"
                        class="btn sm primary"
                        onclick={() => trustPullHostKey(key)}
                        disabled={pullTrusting !== ''}
                      >
                        {pullTrusting === key.fingerprint ? 'Trusting…' : 'Trust this key'}
                      </button>
                    {/if}
                  </div>
                {/each}
              {/if}
            {/if}
            {#if pullTestTarget === pullTestKey}
              {#if pullTestErr}
                <div class="notice bad">{pullTestErr}</div>
              {:else if pullTestResult}
                <div class="notice {pullTestResult.ok ? 'ok' : 'bad'}">
                  {pullTestResult.ok ? 'Connected' : 'Failed'} ({pullTestResult.latencyMs} ms): {pullTestResult.detail}
                </div>
              {/if}
            {/if}
          </div>
        {/if}
      {/if}

      {#if supportsSecret}
        <details class="reveal">
          <summary>{secretLabel}, {secretStored ? 'saved' : 'not saved'}</summary>
          <div class="stack sub">
            {#if !readOnly}
              {#if draft.kind === 'backup.pull.ssh'}
                <label class="field">New SSH private key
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
                <label class="field">New {secretLabel.toLowerCase()}
                  <input
                    type="password"
                    bind:value={draft.secret}
                    disabled={draft.clearSecret}
                    placeholder={secretStored ? 'Saved' : ''}
                    autocomplete="new-password"
                  />
                </label>
              {/if}
              {#if draft.hasStoredSecret}
                <label class="tick">
                  <input
                    type="checkbox"
                    bind:checked={draft.clearSecret}
                    onchange={() => { if (draft.clearSecret) draft.secret = ''; }}
                  />
                  <span>Forget this job’s saved {secretLabel.toLowerCase()}</span>
                </label>
              {/if}
            {/if}
          </div>
        </details>
      {/if}

      <details class="reveal">
        <summary>{reportSummary}</summary>
        <div class="stack sub">
          <div class="choices short">
            {#each reportChoices as r (r.value)}
              <label class={['choice', { picked: draft.reportType === r.value }]}>
                <input type="radio" name={`edit-report-${job.id}`} value={r.value} bind:group={draft.reportType} />
                <span>{r.label}</span>
              </label>
            {/each}
          </div>
          {#if draft.reportType}
            <label class="field">Address
              <input type="text" inputmode="url" bind:value={draft.reportUrl} placeholder={draft.reportType === 'gatus' ? 'https://status.example/api/v1/endpoints/…/external' : 'https://hc-ping.com/…'} spellcheck="false" required />
            </label>
            {#if !readOnly}
              <label class="field">Token
                <input type="password" bind:value={draft.reportToken} placeholder={reportTokenStored ? 'Saved' : ''} autocomplete="new-password" />
              </label>
            {/if}
          {/if}
        </div>
      </details>

      {#if currentRepoInfo}
        <details class="reveal">
          <summary>Storage login{hasPrice ? ' and price' : ''}{credBackend ? `, ${credBackend}` : ''}</summary>
          <div class="stack sub">
            {#if credLoadedKey !== repoKey}
              <div>
                <button
                  type="button"
                  class="btn sm"
                  disabled={credLoading}
                  onclick={() => loadRepoCredentials(currentRepoInfo.tool, currentRepoInfo.repo)}
                >
                  {credLoading ? 'Loading…' : 'Load the saved login'}
                </button>
              </div>
            {/if}
            {#if credErr}
              <div class="notice bad">{credErr}</div>
            {:else if credLoading}
              <span class="muted small">Checking…</span>
            {:else if credLoadedKey !== repoKey}
              <span class="muted small">Load this repository to edit its credentials.</span>
            {:else if credFields.length === 0}
              <span class="muted small">None needed.</span>
            {:else}
              {#each credFields as f (f.key)}
                <div class="cred-row">
                  <div class="between">
                    <span class="small">
                      <strong>{f.label}</strong>{#if f.required}<span class="muted"> (required)</span>{/if}
                    </span>
                    <span class="badge state {f.set ? 'on' : ''}">{f.set ? 'Saved' : 'Not set'}</span>
                  </div>
                  {#if f.help}
                    <span class="muted small">{f.help}</span>
                  {/if}
                  {#if !readOnly}
                    {#if f.multiline}
                      <textarea
                        rows="2"
                        aria-label={f.label}
                        value={draft.repoCredValues[f.key] ?? ''}
                        disabled={Boolean(draft.repoCredClear[f.key])}
                        placeholder={f.set ? 'Empty keeps the saved value' : (f.value || '')}
                        oninput={(e) => {
                          draft.repoCredValues = { ...draft.repoCredValues, [f.key]: (e.currentTarget as HTMLTextAreaElement).value };
                        }}
                      ></textarea>
                    {:else}
                      <input
                        type={f.secret ? 'password' : 'text'}
                        aria-label={f.label}
                        value={draft.repoCredValues[f.key] ?? ''}
                        disabled={Boolean(draft.repoCredClear[f.key])}
                        placeholder={f.set ? (f.secret ? 'Saved' : (f.value || 'Saved')) : ''}
                        autocomplete="off"
                        oninput={(e) => {
                          draft.repoCredValues = { ...draft.repoCredValues, [f.key]: (e.currentTarget as HTMLInputElement).value };
                        }}
                      />
                    {/if}
                    {#if f.set}
                      <label class="tick small">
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
                        <span>Forget {f.label}</span>
                      </label>
                    {/if}
                  {:else if !f.secret && f.value}
                    <code class="small">{f.value}</code>
                  {/if}
                  <span class="muted small"><code>{f.key}</code></span>
                </div>
              {/each}
            {/if}
            {#if hasPrice && savedPrice}
              <div class="grid-2">
                <label class="field">Price per TB a month ($)
                  <input type="number" bind:value={pricePerTB} min="0" max="100000" step="any" />
                </label>
                <label class="field">Free (GB)
                  <input type="number" bind:value={priceFreeGB} min="0" step="any" disabled={pricePerTB === null} />
                </label>
              </div>
            {/if}
          </div>
        </details>
      {/if}
    </fieldset>

    {#if formErr}
      <div class="notice bad" role="alert">{formErr}</div>
    {/if}

    <div class="row">
      {#if !readOnly}
        <button class="btn primary" type="submit" disabled={saving}>
          {saving ? 'Saving…' : 'Save changes'}
        </button>
      {/if}
      <button class="btn" type="button" onclick={onClose} disabled={saving}>
        {readOnly ? 'Close' : 'Cancel'}
      </button>
    </div>
  </form>
</section>

<style>
  h3 { margin: 0; font-size: 14px; }
  p { margin: 0; }
  .notice { margin: 0; }
  .stack { gap: 12px; }
  .sub { gap: 10px; }
  .edit-fieldset { border: 0; padding: 0; margin: 0; min-width: 0; }
  .warn-box { border-color: var(--warn); color: var(--warn); background: color-mix(in srgb, var(--warn) 10%, transparent); }
  .narrow { max-width: 260px; }
  /* Short labels: two to a row on a phone. */
  .choices.short { grid-template-columns: repeat(auto-fit, minmax(min(100%, 140px), 1fr)); }
  .choice-text { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
  .cred-row { display: flex; flex-direction: column; gap: 6px; padding-top: 8px; border-top: 1px solid var(--border); }
  .cred-row:first-child { padding-top: 0; border-top: none; }
  .sched-preview { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 10px; }
  .bad-text { color: var(--bad); }
  .hostkey-row { padding: 6px 0; border-top: 1px solid var(--border); }
  .hostkey-fp { font-family: var(--mono); font-size: 12px; word-break: break-all; }
  .facts code { overflow-wrap: anywhere; }
</style>
