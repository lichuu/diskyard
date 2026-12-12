<script lang="ts">
  import { untrack } from 'svelte';
  import { isReadOnlySession, type SessionLike } from '../lib/access';
  import { api, apiErr, fmtBytes } from '../lib/client';
  import {
    backupSource,
    buildJobSpec,
    extractResticRepos,
    resolveSharePath,
    sshHostError,
  } from '../lib/helpers';
  import { canQuickRunOrResume, getMigrationReview } from '../lib/jobEdit';
  import {
    listSnapshotFiles,
    restoreSnapshotFile,
    scanSSHHostKey,
    testSSHConnection,
    trustSSHHostKey,
    type SSHHostKeyEntry,
    type SSHTestResult,
    type SnapshotFile,
  } from '../lib/recovery';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import { clearDirty, confirmDiscard, trackDirty } from '../lib/dirty.svelte';
  import JobEditPanel from '../components/JobEditPanel.svelte';
  import JobRunHistory from '../components/JobRunHistory.svelte';
  import type { components } from '../lib/api.gen';

  type Job = components['schemas']['Job'];
  type JobRun = components['schemas']['JobRun'];
  type Share = components['schemas']['Share'];
  type Pool = components['schemas']['Pool'];
  type Snapshot = components['schemas']['Snapshot'];
  type CloudRemote = components['schemas']['CloudRemote'];
  type BackupSnapshot = components['schemas']['BackupSnapshot'];

  let {
    liveTick = 0,
    liveTopic = '',
    readOnly = false,
    tab,
    onSelectTab,
  }: {
    liveTick?: number;
    liveTopic?: string;
    readOnly?: boolean;
    tab?: ProtectionTab;
    onSelectTab?: (tab: ProtectionTab) => Promise<boolean>;
  } = $props();

  let session = $state<SessionLike | null>(null);
  let isReadOnly = $derived(readOnly || isReadOnlySession(session));

  const defaultJobNames: Record<string, string> = {
    'snap.create': 'Daily Snapshot',
    'backup.restic': 'Nightly Restic Backup',
    'backup.verify': 'Weekly Backup Integrity Check',
    'backup.watch': 'External Backup Freshness Watch',
    'backup.pull.ssh': 'Nightly SSH Pull Backup',
    'mirror.rclone': 'Offsite Cloud Mirror',
    'repl.send': 'Snapshot Replication',
    'maint.snapraid.sync': 'SnapRAID Parity Sync',
    'maint.scrub': 'Monthly Pool Scrub',
    'recycle.prune': 'Recycle Bin Prune',
  };

  type ProtectionTab = 'jobs' | 'snapshots' | 'cloud' | 'restore';
  let localSubtab = $state<ProtectionTab>('jobs');
  const subtab = $derived(tab ?? localSubtab);
  async function selectSubtab(next: ProtectionTab): Promise<boolean> {
    if (next === subtab) return true;
    if (onSelectTab) return onSelectTab(next);
    if (!(await confirmDiscard())) return false;
    localSubtab = next;
    return true;
  }
  let jobs = $state<Job[]>([]);
  let runs = $state<JobRun[]>([]);
  let shares = $state<Share[]>([]);
  let pools = $state<Pool[]>([]);
  let selectedShare = $state('');
  let snaps = $state<Snapshot[]>([]);
  let remotes = $state<CloudRemote[]>([]);
  let bSnaps = $state<BackupSnapshot[]>([]);
  let bSnapsRepoLoaded = $state('');
  let loadingBackupSnaps = $state(false);

  // Live Log Viewer, Job Editor, and Run History state
  let selectedRun = $state<JobRun | null>(null);
  let selectedLog = $state('');
  let editingJobId = $state('');
  let historyJobId = $state('');
  let togglingJobId = $state('');
  let restoreLog = $state('');
  let err = $state('');
  let msg = $state('');

  // Unified Job form — always uses real shares, pools, remotes, and real paths
  let jName = $state(defaultJobNames['snap.create']);
  let jNameCustom = $state(false);
  let jKind = $state('snap.create');
  let jSchedule = $state('0 2 * * *');
  let jShare = $state('');
  let jPoolChoice = $state(''); // "kind::name" or "__custom__"
  let jPoolKind = $state('zfs');
  let jPoolName = $state('');
  let jPoolMountpoint = $state('');
  let jBackupRepo = $state('');
  let jBackupPassword = $state('');
  let jKeepDaily = $state(7);
  let jKeepWeekly = $state(4);
  let jSnapPrefix = $state('auto');
  let jSnapKeep = $state(14);
  let jPruneDays = $state(30);
  let jRemoteName = $state('');
  let jDestPath = $state('');
  let jMirrorMode = $state<'copy' | 'sync'>('copy');
  let jMaxDelete = $state(50);
  let jDryRun = $state(false);
  let jReplTarget = $state('');
  let jReplSshHost = $state('');
  let jReplKeepOnCopy = $state(14);
  let jVerifyReadDataSubset = $state('');
  let jVerifyRandomFile = $state(true);
  let jVerifyMaxSampleMB = $state(50);
  let jVerifyPingUrl = $state('');
  let jWatchTool = $state<'restic' | 'borg' | 'kopia' | 'pbs'>('restic');
  let jWatchRepo = $state('');
  let jWatchMaxAgeHours = $state(48);
  let jWatchSecret = $state('');
  let jPullHost = $state('');
  let jPullPort = $state(22);
  let jPullRemotePath = $state('');
  let jPullSubdir = $state('');
  let jPullExcludes = $state('');
  let jPullBwKbps = $state(0);
  let jPullDelete = $state(false);
  let jPullKey = $state('');

  // SSH pull host key pinning & connection test (results are tied to the host:port they were run for)
  let pullScanTarget = $state('');
  let pullScanKeys = $state<SSHHostKeyEntry[]>([]);
  let pullScanErr = $state('');
  let pullScanning = $state(false);
  let pullTrusting = $state('');
  let pullTesting = $state(false);
  let pullTestTarget = $state('');
  let pullTestResult = $state<SSHTestResult | null>(null);
  let pullTestErr = $state('');
  let pullTarget = $derived(`${jPullHost.trim()}:${Number(jPullPort) || 22}`);
  let pullTestKey = $derived(`${pullTarget}${jPullRemotePath.trim()}`);
  let pullDestPreview = $derived.by(() => {
    const base = resolvedJobPath.replace(/\/+$/, '');
    const sub = jPullSubdir.trim().replace(/^\/+|\/+$/g, '');
    return base ? (sub ? `${base}/${sub}` : base) : '';
  });

  // Snapshot form & inline Snapshot File Browser (manual_YYYYMMDD-HHMMSS matches Samba shadow_copy2)
  function defaultManualSnapName(): string {
    const iso = new Date().toISOString();
    return 'manual_' + iso.slice(0, 10).replaceAll('-', '') + '-' + iso.slice(11, 19).replaceAll(':', '');
  }
  let newSnapName = $state(defaultManualSnapName());
  let browseSnap = $state('');
  let browsePath = $state('');
  let browseFiles = $state<SnapshotFile[]>([]);
  let browseLoading = $state(false);
  let browseErr = $state('');
  let snapRestoreDest = $state('');
  let snapRestoringPath = $state('');
  let snapRestoreResult = $state('');

  let browseBreadcrumbs = $derived.by(() => {
    const clean = browsePath.replace(/^\/+|\/+$/g, '');
    if (!clean) return [] as { label: string; path: string }[];
    const parts = clean.split('/');
    return parts.map((label, idx) => ({
      label,
      path: parts.slice(0, idx + 1).join('/'),
    }));
  });

  // Cloud remote form
  let crName = $state('b2-vault');
  let crProvider = $state('b2');
  let crEndpoint = $state('');
  let crSecret = $state('');

  // Backup restore — populated from configured backup.restic jobs + free-text input
  let restoreRepo = $state('');
  let restoreRepoTouched = $state(false);
  let restoreTarget = $state('');
  let restoring = $state('');

  let scrubbablePools = $derived(
    pools.filter((p) => ['zfs', 'btrfs', 'mdadm', 'snapraid'].includes(p.kind)),
  );
  let snapraidPools = $derived(pools.filter((p) => p.kind === 'snapraid'));
  let repoSuggestions = $derived(extractResticRepos(jobs));
  let resolvedJobPath = $derived(resolveSharePath(shares, jShare));
  let editingJob = $derived(jobs.find((j) => j.id === editingJobId) ?? null);
  let historyJob = $derived(jobs.find((j) => j.id === historyJobId) ?? null);
  let reviewPendingJobs = $derived(jobs.filter((j) => Boolean(getMigrationReview(j))));

  async function scanPullHostKey() {
    const hostErr = sshHostError(jPullHost);
    pullScanErr = '';
    pullScanKeys = [];
    if (hostErr) {
      pullScanTarget = pullTarget;
      pullScanErr = hostErr;
      return;
    }
    pullScanning = true;
    const target = pullTarget;
    const res = await scanSSHHostKey(jPullHost.trim(), Number(jPullPort) || 22);
    pullScanning = false;
    pullScanTarget = target;
    if (res.error || !res.data) {
      pullScanErr = res.error ?? 'Host key scan failed.';
      return;
    }
    pullScanKeys = res.data.keys ?? [];
  }

  async function trustPullHostKey(key: SSHHostKeyEntry) {
    const ok = await confirmAction({
      title: `Trust ${key.keyType} host key?`,
      message: `Pin ${key.fingerprint} for ${pullTarget}. Only continue if it matches the fingerprint shown on the server itself (ssh-keygen -lf /etc/ssh/ssh_host_*_key.pub).`,
      confirmLabel: 'Trust Host Key',
    });
    if (!ok) return;
    pullTrusting = key.fingerprint;
    const res = await trustSSHHostKey(jPullHost.trim(), Number(jPullPort) || 22, key.line, key.fingerprint);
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
    const hostErr = sshHostError(jPullHost);
    if (hostErr || !jPullRemotePath.trim().startsWith('/')) {
      pullTestTarget = pullTestKey;
      pullTestErr = hostErr || 'Enter the absolute remote path to test.';
      return;
    }
    pullTesting = true;
    const key = pullTestKey;
    const res = await testSSHConnection({
      sshHost: jPullHost.trim(),
      port: Number(jPullPort) || 22,
      remotePath: jPullRemotePath.trim(),
      privateKeyPem: jPullKey.trim() || undefined,
    });
    pullTesting = false;
    pullTestTarget = key;
    if (res.error || !res.data) {
      pullTestErr = res.error ?? 'SSH connection test failed.';
      return;
    }
    pullTestResult = res.data;
  }

  function formatSchedule(expr?: string): string {
    const s = (expr ?? '').trim();
    if (!s) return 'Manual only';
    const presets: Record<string, string> = {
      '@hourly': 'Every hour',
      '0 * * * *': 'Every hour',
      '@daily': 'Daily at 00:00',
      '0 0 * * *': 'Daily at 00:00',
      '0 2 * * *': 'Daily at 02:00',
      '0 3 * * *': 'Daily at 03:00',
      '0 4 * * *': 'Daily at 04:00',
      '@weekly': 'Weekly (Sun 00:00)',
      '0 3 * * 0': 'Weekly (Sun 03:00)',
      '0 4 1 * *': 'Monthly (1st 04:00)',
    };
    if (presets[s]) return presets[s];
    const parts = s.split(/\s+/);
    if (parts.length === 5) {
      const [min, hr, dom, mon, dow] = parts;
      const pad = (v: string) => v.padStart(2, '0');
      if (/^\d+$/.test(min) && /^\d+$/.test(hr) && dom === '*' && mon === '*' && dow === '*') {
        return `Daily at ${pad(hr)}:${pad(min)}`;
      }
      if (/^\d+$/.test(min) && hr === '*' && dom === '*' && mon === '*' && dow === '*') {
        return `Hourly at :${pad(min)}`;
      }
    }
    return s;
  }

  function activeRunForJob(job: Job): JobRun | undefined {
    const runningRun = runs.find((r) => r.jobId === job.id && r.status === 'running');
    if (runningRun) return runningRun;
    if (job.lastRun?.status === 'running') return job.lastRun;
    return undefined;
  }

  function isJobRunning(job: Job): boolean {
    return Boolean(activeRunForJob(job));
  }

  function onKindChange() {
    if (!jNameCustom && defaultJobNames[jKind]) {
      jName = defaultJobNames[jKind];
    }
    if (jKind === 'maint.scrub' && scrubbablePools.length > 0 && !jPoolName) {
      applyPoolChoice(`${scrubbablePools[0].kind}::${scrubbablePools[0].name}`);
    }
    if (jKind === 'mirror.rclone' && !jDestPath && jShare) {
      jDestPath = jShare;
    }
    if (jKind === 'backup.verify' && !jBackupRepo && repoSuggestions.length > 0) {
      jBackupRepo = repoSuggestions[0].repo;
    }
  }

  function applyPoolChoice(value: string) {
    jPoolChoice = value;
    if (value === '__custom__' || !value) return;
    const sep = value.indexOf('::');
    if (sep === -1) return;
    const kind = value.slice(0, sep);
    const name = value.slice(sep + 2);
    const match = scrubbablePools.find((p) => p.kind === kind && p.name === name);
    if (match) {
      jPoolKind = match.kind;
      jPoolName = match.name;
      jPoolMountpoint = match.mountpoint || '';
    }
  }

  async function load(silent = false) {
    if (!silent) err = '';
    const [jRes, sRes, cRes, stRes, sessRes] = await Promise.all([
      api.GET('/api/v1/jobs'),
      api.GET('/api/v1/shares'),
      api.GET('/api/v1/cloud/remotes'),
      api.GET('/api/v1/storage'),
      session && silent ? Promise.resolve(null) : api.GET('/api/v1/session'),
    ]);

    if (sessRes && sessRes.data) {
      session = sessRes.data;
    }

    if (jRes.error && !silent) err = apiErr(jRes.error);
    if (jRes.data) {
      jobs = jRes.data.jobs ?? [];
      runs = jRes.data.runs ?? [];
      if (selectedRun) {
        const updated = runs.find((r) => r.id === selectedRun!.id);
        if (updated) selectedRun = updated;
      }
      if (editingJobId && !jobs.some((j) => j.id === editingJobId)) {
        editingJobId = '';
      }
      if (historyJobId && !jobs.some((j) => j.id === historyJobId)) {
        historyJobId = '';
      }
    }

    if (sRes.data) {
      shares = sRes.data.shares ?? [];
      if (shares.length > 0) {
        if (!selectedShare || !shares.some((x) => x.name === selectedShare)) {
          selectedShare = shares[0].name;
        }
        if (!jShare || !shares.some((x) => x.name === jShare)) {
          jShare = shares[0].name;
          if (!jDestPath) jDestPath = shares[0].name;
        }
      }
    }

    if (cRes.data) {
      remotes = cRes.data.remotes ?? [];
      if (remotes.length > 0 && (!jRemoteName || !remotes.some((r) => r.name === jRemoteName))) {
        jRemoteName = remotes[0].name;
      }
    }

    if (stRes.data) {
      pools = stRes.data.pools ?? [];
      const scrubPools = pools.filter((p) => ['zfs', 'btrfs', 'mdadm', 'snapraid'].includes(p.kind));
      if (scrubPools.length > 0 && !jPoolChoice) {
        const first = scrubPools[0];
        jPoolChoice = `${first.kind}::${first.name}`;
        jPoolKind = first.kind;
        jPoolName = first.name;
        jPoolMountpoint = first.mountpoint || '';
      }
    }

    // Auto-suggest first real configured restic repo (never a fake/empty repo).
    const configuredRepos = extractResticRepos(jobs);
    if (!restoreRepoTouched && !restoreRepo && configuredRepos.length > 0) {
      restoreRepo = configuredRepos[0].repo;
    }

    if (selectedShare) await loadSnaps();
    if (selectedRun) await refreshSelectedLog(true);
  }

  async function loadSnaps(resetBrowser = false) {
    if (resetBrowser) {
      browseSnap = '';
      browsePath = '';
      browseFiles = [];
      browseErr = '';
      snapRestoreDest = '';
      snapRestoreResult = '';
    }
    if (!selectedShare) {
      snaps = [];
      return;
    }
    const res = await api.GET('/api/v1/shares/{name}/snapshots', { params: { path: { name: selectedShare } } });
    if (res.data) {
      snaps = res.data.snapshots ?? [];
      if (browseSnap && !snaps.some((s) => s.name === browseSnap)) {
        browseSnap = '';
        browseFiles = [];
      }
    }
  }

  async function loadSnapFiles(snapName: string, relPath = '') {
    if (!selectedShare || !snapName) return;
    browseLoading = true;
    browseErr = '';
    const res = await listSnapshotFiles(selectedShare, snapName, relPath);
    browseLoading = false;
    if (res.error) {
      browseErr = res.error;
      browseFiles = [];
      toast.err(res.error);
      return;
    }
    const entries = [...(res.data?.files ?? [])].sort((a, b) => {
      if (a.isDir !== b.isDir) return a.isDir ? -1 : 1;
      return a.name.localeCompare(b.name);
    });
    browseSnap = snapName;
    browsePath = relPath;
    browseFiles = entries;
  }

  function openSnapshotBrowser(snapName: string) {
    snapRestoreResult = '';
    if (!snapRestoreDest) {
      snapRestoreDest = resolveSharePath(shares, selectedShare);
    }
    void loadSnapFiles(snapName, '');
  }

  function browseUp() {
    const clean = browsePath.replace(/^\/+|\/+$/g, '');
    if (!clean) return;
    const parts = clean.split('/');
    parts.pop();
    void loadSnapFiles(browseSnap, parts.join('/'));
  }

  async function restoreFromSnapshot(entry: SnapshotFile) {
    if (!selectedShare || !browseSnap || snapRestoringPath) return;
    const targetDir = snapRestoreDest.trim();
    const ok = await confirmAction({
      title: `Restore "${entry.name}" from snapshot?`,
      message: `Diskyard will copy "${entry.path}" from snapshot "${browseSnap}" side-by-side into ${targetDir || 'a safe restore folder on the share'}. Existing live files will not be overwritten.`,
      confirmLabel: 'Restore File',
      danger: false,
    });
    if (!ok) return;
    browseErr = '';
    snapRestoreResult = '';
    snapRestoringPath = entry.path;
    try {
      const res = await restoreSnapshotFile(selectedShare, browseSnap, {
        path: entry.path,
        targetDir: targetDir || undefined,
      });
      if (res.error) {
        browseErr = res.error;
        toast.err(res.error);
      } else if (res.data) {
        snapRestoreResult = res.data.summary || `Restored to ${res.data.restoredPath}`;
        toast.ok(snapRestoreResult);
      }
    } finally {
      snapRestoringPath = '';
    }
  }

  async function loadBackupSnapshots(repoOverride?: string) {
    const repo = (repoOverride ?? restoreRepo).trim();
    if (!repo) {
      err = 'Enter a restic repository URL or select one from a configured backup.restic job.';
      toast.warn(err);
      return;
    }
    restoreRepo = repo;
    err = '';
    loadingBackupSnaps = true;
    const res = await api.GET('/api/v1/backups/snapshots', { params: { query: { repo } } });
    loadingBackupSnaps = false;
    if (res.error) {
      bSnaps = [];
      bSnapsRepoLoaded = '';
      err = apiErr(res.error);
      toast.err(err);
      return;
    }
    bSnaps = res.data.snapshots ?? [];
    bSnapsRepoLoaded = repo;
    toast.info(`Loaded ${bSnaps.length} backup snapshot${bSnaps.length === 1 ? '' : 's'} from ${repo}.`);
  }

  async function createJob(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    msg = '';
    const built = buildJobSpec(
      {
        kind: jKind,
        shareName: jShare,
        poolKind: jPoolKind,
        poolName: jPoolName,
        poolMountpoint: jPoolMountpoint,
        backupRepo: jBackupRepo,
        keepDaily: jKeepDaily,
        keepWeekly: jKeepWeekly,
        snapPrefix: jSnapPrefix,
        snapKeepCount: jSnapKeep,
        pruneOlderThanDays: jPruneDays,
        remoteName: jRemoteName,
        destPath: jDestPath || jShare,
        mirrorMode: jMirrorMode,
        maxDelete: jMaxDelete,
        dryRun: jDryRun,
        replTarget: jReplTarget,
        replSshHost: jReplSshHost,
        replKeepOnCopy: jReplKeepOnCopy,
        verifyReadDataSubset: jVerifyReadDataSubset,
        verifyRandomFile: jVerifyRandomFile,
        verifyMaxSampleMB: jVerifyRandomFile ? jVerifyMaxSampleMB : undefined,
        verifyPingUrl: jVerifyPingUrl,
        watchTool: jWatchTool,
        watchRepo: jWatchRepo,
        watchMaxAgeHours: jWatchMaxAgeHours,
        pullSshHost: jPullHost,
        pullPort: jPullPort,
        pullRemotePath: jPullRemotePath,
        pullDestSubdir: jPullSubdir,
        pullExcludes: jPullExcludes,
        pullBandwidthKbps: jPullBwKbps,
        pullDelete: jPullDelete,
      },
      shares,
      pools,
    );
    if (!built.ok) {
      err = built.error;
      toast.err(err);
      return;
    }

    const secret =
      (jKind === 'backup.restic' || jKind === 'backup.verify') && jBackupPassword
        ? jBackupPassword
        : jKind === 'backup.watch' && jWatchSecret
          ? jWatchSecret
          : jKind === 'backup.pull.ssh' && jPullKey.trim()
            ? jPullKey.trim()
            : undefined;
    const res = await api.POST('/api/v1/jobs', {
      body: {
        name: jName.trim(),
        kind: jKind,
        schedule: jSchedule.trim(),
        enabled: true,
        spec: built.spec,
        secret,
      },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Job "${jName.trim()}" created.`;
      toast.ok(msg);
      clearDirty('job-create');
      jBackupPassword = '';
      jWatchSecret = '';
      jPullKey = '';
      await load();
    }
  }

  async function trigger(job: Job) {
    if (isReadOnly) return;
    if (!canQuickRunOrResume(job)) {
      editingJobId = job.id;
      toast.warn(`Review "${job.name}" before running it.`);
      return;
    }
    err = '';
    const res = await api.POST('/api/v1/jobs/{id}/trigger', { params: { path: { id: job.id } } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Triggered "${job.name}" (run ${res.data.id}).`;
      toast.info(msg);
      selectedRun = res.data;
      selectedLog = `Run ${res.data.id} started… waiting for output.`;
      await load(true);
    }
  }

  async function pauseJob(job: Job) {
    if (isReadOnly || togglingJobId) return;
    err = '';
    togglingJobId = job.id;
    const res = await api.POST('/api/v1/jobs/{id}/pause', { params: { path: { id: job.id } } });
    togglingJobId = '';
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Paused "${job.name}".`;
      toast.ok(msg);
      await load(true);
    }
  }

  async function resumeJob(job: Job) {
    if (isReadOnly || togglingJobId) return;
    if (!canQuickRunOrResume(job)) {
      editingJobId = job.id;
      toast.warn(`Review "${job.name}" before resuming it.`);
      return;
    }
    err = '';
    togglingJobId = job.id;
    const res = await api.POST('/api/v1/jobs/{id}/resume', { params: { path: { id: job.id } } });
    togglingJobId = '';
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Resumed "${job.name}".`;
      toast.ok(msg);
      await load(true);
    }
  }

  async function openEditJob(job: Job) {
    if (!(await confirmDiscard(['job-edit']))) return;
    editingJobId = editingJobId === job.id ? '' : job.id;
  }

  function openJobHistory(job: Job) {
    historyJobId = historyJobId === job.id ? '' : job.id;
  }

  async function onJobSaved(updated: Job, reviewCleared: boolean) {
    editingJobId = '';
    msg = reviewCleared
      ? `Reviewed and saved "${updated.name}" (${updated.enabled ? 'schedule enabled' : 'kept paused'}).`
      : `Saved changes to "${updated.name}".`;
    toast.ok(msg);
    await load(true);
  }

  async function cancelJob(job: Job) {
    const ok = await confirmAction({
      title: `Cancel running job "${job.name}"?`,
      message: `Stop the active run of "${job.name}"? The job and its schedule (${job.schedule || 'manual'}) will be preserved.`,
      confirmLabel: 'Cancel Run',
      danger: true,
    });
    if (!ok) return;
    err = '';
    const res = await api.POST('/api/v1/jobs/{id}/cancel', { params: { path: { id: job.id } } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else if (res.data?.canceled) {
      msg = `Canceled active run of "${job.name}".`;
      toast.ok(msg);
      await load(true);
    } else {
      toast.info(`No active run to cancel for "${job.name}".`);
      await load(true);
    }
  }

  async function deleteJob(job: Job) {
    const running = isJobRunning(job);
    const ok = await confirmAction({
      title: `Delete job "${job.name}"?`,
      message: running
        ? `This cancels the active run of "${job.name}" and permanently removes the job from the schedule. Past snapshots and backups remain untouched.`
        : `Permanently remove scheduled job "${job.name}" (${job.kind})? Past snapshots and backups remain untouched.`,
      confirmLabel: 'Delete Job',
      danger: true,
    });
    if (!ok) return;
    err = '';
    const res = await api.DELETE('/api/v1/jobs/{id}', { params: { path: { id: job.id } } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Deleted job "${job.name}".`);
      await load(true);
    }
  }

  async function viewLog(run: JobRun) {
    selectedRun = run;
    await refreshSelectedLog(false);
  }

  async function refreshSelectedLog(silent = false) {
    if (!selectedRun) return;
    const res = await api.GET('/api/v1/jobs/runs/{runId}/log', { params: { path: { runId: selectedRun.id } } });
    if (res.data) {
      selectedLog = res.data.log || (selectedRun.status === 'running' ? 'Job is currently running…' : '(no log output)');
    } else if (res.error && !silent) {
      err = apiErr(res.error);
      toast.err(err);
    }
  }

  async function takeSnap(e: SubmitEvent) {
    e.preventDefault();
    if (!selectedShare) return;
    err = '';
    const res = await api.POST('/api/v1/shares/{name}/snapshots', {
      params: { path: { name: selectedShare } },
      body: { snapName: newSnapName.trim() },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Snapshot ${res.data.name} created.`;
      toast.ok(msg);
      clearDirty('snapshot-create');
      await loadSnaps();
    }
  }

  async function deleteSnap(snap: string) {
    const ok = await confirmAction({
      title: `Delete snapshot "${snap}"?`,
      message: `Permanently delete snapshot "${snap}" on share "${selectedShare}"?`,
      confirmLabel: 'Delete Snapshot',
      danger: true,
    });
    if (!ok) return;
    const res = await api.DELETE('/api/v1/shares/{name}/snapshots/{snap}', {
      params: { path: { name: selectedShare, snap } },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Deleted snapshot "${snap}".`);
      await loadSnaps();
    }
  }

  async function saveRemote(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    const name = crName.trim();
    const res = await api.POST('/api/v1/cloud/remotes', {
      body: {
        remote: { name, provider: crProvider, endpoint: crEndpoint.trim(), hasSecret: false },
        secret: crSecret || undefined,
      },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Cloud remote "${name}" saved directly in diskyard.`;
      toast.ok(msg);
      clearDirty('cloud-remote');
      crSecret = '';
      await load();
    }
  }

  async function deleteRemote(name: string) {
    const ok = await confirmAction({
      title: `Delete cloud remote "${name}"?`,
      message: `Remove rclone remote "${name}" and its stored credentials? Existing mirror jobs referencing it will stop working.`,
      confirmLabel: 'Delete Remote',
      danger: true,
    });
    if (!ok) return;
    const res = await api.DELETE('/api/v1/cloud/remotes/{name}', { params: { path: { name } } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Deleted cloud remote "${name}".`);
      await load();
    }
  }

  async function restoreSnap(snapshotId: string) {
    if (restoring || loadingBackupSnaps || restoreRepo.trim() !== bSnapsRepoLoaded) return;
    const repo = bSnapsRepoLoaded;
    const targetDir = restoreTarget.trim();
    if (!repo || !targetDir) {
      err = 'Both repository and restore destination folder are required.';
      toast.err(err);
      return;
    }
    const ok = await confirmAction({
      title: `Restore snapshot ${snapshotId}?`,
      message: `Diskyard will create a new folder inside ${targetDir} for this copy. Existing files stay in place.\n\nRepository: ${repo}`,
      confirmLabel: 'Restore Snapshot',
      danger: false,
    });
    if (!ok) return;
    err = '';
    restoring = snapshotId;
    restoreLog = '';
    try {
      const res = await api.POST('/api/v1/backups/restore', {
        body: { repo, snapshotId, targetDir },
      });
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
      } else {
        msg = res.data.summary;
        toast.ok(msg);
        restoreLog = res.data.log;
      }
    } finally {
      restoring = '';
    }
  }

  // Non-destructive SSE live refresh: silently refreshes jobs, runs, logs, shares, pools without clobbering forms.
  let seenTick = -1;
  $effect(() => {
    const tick = liveTick;
    const topic = liveTopic;
    if (seenTick === -1) {
      seenTick = tick;
      untrack(() => void load(false));
      return;
    }
    if (tick !== seenTick) {
      seenTick = tick;
      if (!topic || topic === 'jobs' || topic === 'shares' || topic === 'storage' || topic === 'config') {
        untrack(() => void load(true));
      }
    }
  });
</script>

<div class="between" style="margin-bottom: 12px;">
  <h1 style="margin: 0;">Protection & Jobs</h1>
  <button class="btn sm" onclick={() => load(false)}>Refresh</button>
</div>

<div class="subtabs">
  <button class="subtab {subtab === 'jobs' ? 'active' : ''}" onclick={() => selectSubtab('jobs')}>Scheduled Jobs ({jobs.length})</button>
  <button class="subtab {subtab === 'snapshots' ? 'active' : ''}" onclick={() => selectSubtab('snapshots')}>Snapshots ({snaps.length})</button>
  <button class="subtab {subtab === 'cloud' ? 'active' : ''}" onclick={() => selectSubtab('cloud')}>Cloud Remotes ({remotes.length})</button>
  <button class="subtab {subtab === 'restore' ? 'active' : ''}" onclick={() => selectSubtab('restore')}>Backup Restore ({bSnaps.length})</button>
</div>

{#if isReadOnly}
  <div class="notice">Read-only viewer: you can inspect jobs, run history, logs, and snapshots, but changes are disabled.</div>
{/if}
{#if err}<div class="notice bad">{err}</div>{/if}
{#if msg}<div class="notice ok">{msg}</div>{/if}

{#if subtab === 'jobs'}
  <div class="stack">
    {#if reviewPendingJobs.length > 0}
      <div class="notice warn-notice" style="margin: 0;">
        <strong>{reviewPendingJobs.length} migrated {reviewPendingJobs.length === 1 ? 'job needs' : 'jobs need'} review</strong>
        before {reviewPendingJobs.length === 1 ? 'it' : 'they'} can run or be scheduled.
        {isReadOnly
          ? 'Inspect each flagged job to see which V1 settings were affected.'
          : 'Click "Review & Edit" on each flagged job to inspect affected settings and approve.'}
      </div>
    {/if}

    <div class="card">
      <h2>Scheduled Jobs</h2>
      {#if jobs.length === 0}
        <p class="muted" style="margin: 0;">No jobs configured yet.{isReadOnly ? '' : ' Create one below.'}</p>
      {:else}
        <div class="table-wrap">
          <table class="cards">
            <thead><tr><th>Name</th><th>Type</th><th>Schedule</th><th>Last Run</th><th></th></tr></thead>
            <tbody>
              {#each jobs as j (j.id)}
                {@const activeRun = activeRunForJob(j)}
                {@const running = Boolean(activeRun)}
                {@const review = getMigrationReview(j)}
                {@const displayRun = activeRun || j.lastRun}
                {@const resticRepo = j.kind === 'backup.restic' ? extractResticRepos([j])[0]?.repo : undefined}
                <tr>
                  <td>
                    <strong>{j.name}</strong>
                    {#if review}<span class="muted cell-note">{review}</span>{/if}
                    {#if j.kind === 'backup.restic'}<span class="muted cell-note">{backupSource(j.spec, shares)}</span>{/if}
                  </td>
                  <td data-label="Type"><code>{j.kind}</code></td>
                  <td data-label="Schedule" title={j.schedule || 'Manual only'}>
                    {#if review}
                      <span class="badge warn">Needs review</span>
                      {#if j.schedule}<span class="muted cell-note">{formatSchedule(j.schedule)}</span>{/if}
                    {:else if !j.enabled}
                      <span class="badge">Paused</span>
                      {#if j.schedule}<span class="muted cell-note">{formatSchedule(j.schedule)}</span>{/if}
                    {:else}
                      {formatSchedule(j.schedule)}
                    {/if}
                  </td>
                  <td data-label="Last run" class="long">
                    {#if displayRun}
                      <span class="badge {displayRun.status === 'ok' ? 'ok' : displayRun.status === 'running' || displayRun.status === 'canceled' ? 'warn' : 'bad'}">
                        {displayRun.status}
                      </span>
                      <span class="muted cell-note">{displayRun.summary || (running ? 'In progress…' : '')}</span>
                    {:else}
                      <span class="muted">Never run</span>
                    {/if}
                  </td>
                  <td class="actions">
                    <div class="row job-actions">
                      {#if displayRun}
                        <button class="btn sm" type="button" onclick={() => viewLog(displayRun)}>
                          {running ? 'Live Log' : 'Log'}
                        </button>
                      {/if}
                      <button class="btn sm" type="button" onclick={() => openJobHistory(j)}>
                        {historyJobId === j.id ? 'Hide History' : 'History'}
                      </button>

                      {#if isReadOnly}
                        <button class="btn sm" type="button" onclick={() => openEditJob(j)}>
                          {editingJobId === j.id ? 'Close' : 'Inspect'}
                        </button>
                        {#if j.kind === 'backup.restic' && !j.enabled && resticRepo}
                          <button class="btn sm" type="button" disabled={loadingBackupSnaps || !!restoring} onclick={() => {
                            void selectSubtab('restore').then((ok) => { if (ok) void loadBackupSnapshots(resticRepo); });
                          }}>Browse backups</button>
                        {/if}
                      {:else if review}
                        <button class="btn warn sm" type="button" onclick={() => openEditJob(j)}>
                          {editingJobId === j.id ? 'Close Review' : 'Review & Edit'}
                        </button>
                        {#if j.kind === 'backup.restic' && resticRepo}
                          <button class="btn sm" type="button" disabled={loadingBackupSnaps || !!restoring} onclick={() => {
                            void selectSubtab('restore').then((ok) => { if (ok) void loadBackupSnapshots(resticRepo); });
                          }}>Browse backups</button>
                        {/if}
                        <button class="btn danger sm" type="button" onclick={() => deleteJob(j)}>
                          Delete
                        </button>
                      {:else}
                        <button class="btn sm" type="button" onclick={() => openEditJob(j)}>
                          {editingJobId === j.id ? 'Close Edit' : 'Edit'}
                        </button>
                        {#if j.enabled}
                          <button
                            class="btn sm"
                            type="button"
                            disabled={togglingJobId === j.id}
                            onclick={() => pauseJob(j)}
                          >
                            {togglingJobId === j.id ? 'Pausing…' : 'Pause'}
                          </button>
                        {:else}
                          <button
                            class="btn sm"
                            type="button"
                            disabled={togglingJobId === j.id}
                            onclick={() => resumeJob(j)}
                          >
                            {togglingJobId === j.id ? 'Resuming…' : 'Resume'}
                          </button>
                        {/if}
                        {#if running}
                          <button class="btn warn sm" type="button" onclick={() => cancelJob(j)}>
                            Cancel Run
                          </button>
                        {:else if j.kind === 'backup.restic' && !j.enabled && resticRepo}
                          <button class="btn primary sm" type="button" disabled={loadingBackupSnaps || !!restoring} onclick={() => {
                            void selectSubtab('restore').then((ok) => { if (ok) void loadBackupSnapshots(resticRepo); });
                          }}>Browse backups</button>
                        {:else}
                          <button class="btn primary sm" type="button" onclick={() => trigger(j)}>
                            Run now
                          </button>
                        {/if}
                        <button class="btn danger sm" type="button" onclick={() => deleteJob(j)}>
                          Delete
                        </button>
                      {/if}
                    </div>
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    </div>

    {#if editingJob}
      <JobEditPanel
        job={editingJob}
        {shares}
        {pools}
        {remotes}
        {repoSuggestions}
        running={isJobRunning(editingJob)}
        readOnly={isReadOnly}
        onSaved={onJobSaved}
        onClose={async () => { if (await confirmDiscard(['job-edit'])) editingJobId = ''; }}
      />
    {/if}

    {#if historyJob}
      <JobRunHistory
        job={historyJob}
        {liveTick}
        selectedRunId={selectedRun?.id ?? ''}
        onViewLog={viewLog}
        onClose={() => { historyJobId = ''; }}
      />
    {/if}

    {#if selectedRun}
      <div class="card stack" style="border-color: var(--accent);">
        <div class="between">
          <div class="row">
            <h2 style="margin: 0;">Run Log — {selectedRun.jobName || selectedRun.jobId}</h2>
            <span class="badge {selectedRun.status === 'ok' ? 'ok' : selectedRun.status === 'running' || selectedRun.status === 'canceled' ? 'warn' : 'bad'}">
              {selectedRun.status}
            </span>
            <span class="muted" style="font-size: 12px;">
              <code>{selectedRun.kind}</code> · {selectedRun.trigger} · {selectedRun.durationMs}ms
            </span>
          </div>
          <div class="row">
            {#if selectedRun.status === 'running' && !isReadOnly}
              {@const activeJob = jobs.find((item) => item.id === selectedRun?.jobId)}
              {#if activeJob}
                <button class="btn warn sm" type="button" onclick={() => cancelJob(activeJob)}>Cancel Run</button>
              {/if}
            {/if}
            <button class="btn sm" type="button" onclick={() => refreshSelectedLog(false)}>Refresh Log</button>
            <button class="btn sm" type="button" onclick={() => { selectedRun = null; selectedLog = ''; }}>Close</button>
          </div>
        </div>
        <pre>{selectedLog || '(waiting for log output…)'}</pre>
      </div>
    {/if}

    <div class={isReadOnly ? 'stack' : 'grid-2'}>
      {#if !isReadOnly}
      <form class="card stack" onsubmit={createJob} use:trackDirty={{ id: 'job-create', label: 'the new job' }}>
        <h2>New Scheduled Job</h2>
        <label class="field">Name
          <input
            type="text"
            bind:value={jName}
            oninput={() => { jNameCustom = true; }}
            required
          />
        </label>
        <label class="field">Driver
          <select bind:value={jKind} onchange={onKindChange}>
            <option value="snap.create">ZFS / Btrfs Snapshot (snap.create)</option>
            <option value="backup.restic">Restic Encrypted Backup (backup.restic)</option>
            <option value="backup.verify">Backup Integrity &amp; Test Restore (backup.verify)</option>
            <option value="backup.watch">Monitor External Backups (backup.watch)</option>
            <option value="backup.pull.ssh">Pull Backup over SSH (rsync) (backup.pull.ssh)</option>
            <option value="mirror.rclone">Cloud Mirror (mirror.rclone)</option>
            <option value="repl.send">Snapshot Replication (repl.send)</option>
            <option value="maint.snapraid.sync">SnapRAID Parity Sync (maint.snapraid.sync)</option>
            <option value="maint.scrub">Pool Scrub (maint.scrub)</option>
            <option value="recycle.prune">Recycle Bin Auto-Prune (recycle.prune)</option>
          </select>
        </label>

        {#if jKind === 'maint.snapraid.sync'}
          <div class="muted" style="font-size: 12.5px;">
            {#if snapraidPools.length > 0}
              Syncs detected SnapRAID array: <code>{snapraidPools.map((p) => p.name).join(', ')}</code>.
            {:else}
              Syncs the host's configured SnapRAID parity array (with delete-threshold safety guard).
            {/if}
          </div>
        {:else if jKind === 'maint.scrub'}
          {#if scrubbablePools.length > 0}
            <label class="field">Detected Pool / Array
              <select
                value={jPoolChoice}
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
          {#if scrubbablePools.length === 0 || jPoolChoice === '__custom__'}
            <div class="grid-2">
              <label class="field">Pool Kind
                <select bind:value={jPoolKind}>
                  <option value="zfs">ZFS</option>
                  <option value="btrfs">Btrfs</option>
                  <option value="mdadm">mdadm</option>
                  <option value="snapraid">SnapRAID</option>
                </select>
              </label>
              <label class="field">Pool / Array Name
                <input type="text" bind:value={jPoolName} placeholder="tank" required />
              </label>
            </div>
            {#if jPoolKind === 'btrfs'}
              <label class="field">Mountpoint (for Btrfs scrub)
                <input type="text" bind:value={jPoolMountpoint} placeholder="/mnt/pool" />
              </label>
            {/if}
          {:else}
            <div class="muted" style="font-size: 12px;">
              Selected target: <code>{jPoolKind}</code> pool <code>{jPoolName}</code>{jPoolMountpoint ? ` at ${jPoolMountpoint}` : ''}.
            </div>
          {/if}
        {:else if jKind === 'backup.verify' || jKind === 'backup.watch'}
          <!-- Repository-level backup check/watch jobs do not target a single share -->
        {:else}
          <label class="field">{jKind === 'backup.pull.ssh' ? 'Destination Share' : 'Target Share'}
            {#if shares.length === 0}
              <input type="text" value="" placeholder="Create a share first" disabled />
            {:else}
              <select
                bind:value={jShare}
                onchange={() => { if (jKind === 'mirror.rclone') jDestPath = jShare; }}
                required
              >
                {#each shares as sh}
                  <option value={sh.name}>{sh.name} ({sh.path})</option>
                {/each}
              </select>
            {/if}
          </label>
        {/if}

        {#if jKind === 'snap.create'}
          <div class="grid-2">
            <label class="field">Snapshot Prefix<input type="text" bind:value={jSnapPrefix} placeholder="auto" /></label>
            <label class="field">Keep Count<input type="number" bind:value={jSnapKeep} min="0" /></label>
          </div>
        {:else if jKind === 'recycle.prune'}
          <label class="field">Delete Recycled Files Older Than (days)
            <input type="number" bind:value={jPruneDays} min="1" required />
          </label>
        {:else if jKind === 'backup.restic'}
          <div class="muted" style="font-size: 12px;">
            Backups follow this share when its folder changes. Current folder: <code>{resolvedJobPath || 'select a share'}</code>
          </div>
          <label class="field">Restic Repository
            <input type="text" bind:value={jBackupRepo} placeholder="s3:https://... or /mnt/backup-repo" required />
          </label>
          <label class="field">Repository Password (encrypted at rest)
            <input type="password" bind:value={jBackupPassword} placeholder="restic repo password" />
          </label>
          <div class="grid-2">
            <label class="field">Keep Daily<input type="number" bind:value={jKeepDaily} min="0" /></label>
            <label class="field">Keep Weekly<input type="number" bind:value={jKeepWeekly} min="0" /></label>
          </div>
        {:else if jKind === 'backup.verify'}
          <label class="field">Restic Repository
            <input
              type="text"
              list="verify-repo-suggestions"
              bind:value={jBackupRepo}
              placeholder="s3:https://... or /mnt/backup-repo"
              required
            />
            <datalist id="verify-repo-suggestions">
              {#each repoSuggestions as item}
                <option value={item.repo}>{item.jobNames.join(', ')}</option>
              {/each}
            </datalist>
          </label>
          <label class="field">Repository Password (optional if already saved for repo)
            <input type="password" bind:value={jBackupPassword} placeholder="restic repo password" />
          </label>
          <div class="grid-2">
            <label class="field">Read Data Subset (optional)
              <input type="text" bind:value={jVerifyReadDataSubset} placeholder="e.g. 5% or 500M" />
            </label>
            {#if jVerifyRandomFile}
              <label class="field">Max Sample File Size (MB)
                <input type="number" bind:value={jVerifyMaxSampleMB} min="1" />
              </label>
            {/if}
          </div>
          <label class="check">
            <input type="checkbox" bind:checked={jVerifyRandomFile} />
            Test-restore a random file and verify SHA-256 checksum
          </label>
          <label class="field">Heartbeat / Ping URL (optional)
            <input type="text" bind:value={jVerifyPingUrl} placeholder="https://hc-ping.com/..." />
          </label>
        {:else if jKind === 'backup.watch'}
          <label class="field">Backup Tool
            <select bind:value={jWatchTool}>
              <option value="restic">Restic</option>
              <option value="borg">BorgBackup</option>
              <option value="kopia">Kopia</option>
              <option value="pbs">Proxmox Backup Server (PBS)</option>
            </select>
          </label>
          <label class="field">Repository URL / Path
            <input type="text" bind:value={jWatchRepo} placeholder="s3:https://..., ssh://..., or /mnt/backup-repo" required />
          </label>
          <div class="grid-2">
            <label class="field">Max Backup Age (hours)
              <input type="number" bind:value={jWatchMaxAgeHours} min="1" required />
            </label>
            <label class="field">Repository Secret / Passphrase (optional)
              <input type="password" bind:value={jWatchSecret} placeholder="encrypted at rest" />
            </label>
          </div>
        {:else if jKind === 'mirror.rclone'}
          <label class="field">Cloud Remote
            {#if remotes.length === 0}
              <input type="text" value="" placeholder="Add a Cloud Remote first (Cloud Remotes tab)" disabled />
            {:else}
              <select bind:value={jRemoteName} required>
                {#each remotes as r}
                  <option value={r.name}>{r.name} ({r.provider})</option>
                {/each}
              </select>
            {/if}
          </label>
          <div class="grid-2">
            <label class="field">Destination Path on Remote
              <input type="text" bind:value={jDestPath} placeholder={jShare || 'backups'} required />
            </label>
            <label class="field">Mode
              <select bind:value={jMirrorMode}>
                <option value="copy">Copy: never delete at the destination</option>
                <option value="sync">Sync: also delete what is gone from the share</option>
              </select>
            </label>
          </div>
          {#if jMirrorMode === 'sync'}
            <label class="field">Maximum deletions per run (0 prevents deletions)
              <input type="number" bind:value={jMaxDelete} min="0" required />
            </label>
          {/if}
          <label class="check"><input type="checkbox" bind:checked={jDryRun} /> Dry-run only (no remote writes)</label>
        {:else if jKind === 'repl.send'}
          <label class="field">Destination Dataset / Pool
            <input type="text" bind:value={jReplTarget} placeholder="backup-pool/media" required />
          </label>
          <label class="field">Remote SSH Host (optional)
            <input type="text" bind:value={jReplSshHost} placeholder="root@nas2.local" />
          </label>
          <label class="field">Snapshots to keep on the copy (to roll it back after a deletion reaches it)
            <input type="number" bind:value={jReplKeepOnCopy} min="1" max="1000" required />
          </label>
        {:else if jKind === 'backup.pull.ssh'}
          <div class="grid-2">
            <label class="field">SSH Host
              <input type="text" bind:value={jPullHost} placeholder="backup@nas.local" autocomplete="off" spellcheck="false" required />
            </label>
            <label class="field">SSH Port
              <input type="number" bind:value={jPullPort} min="1" max="65535" required />
            </label>
          </div>
          <label class="field">Remote Path
            <input type="text" bind:value={jPullRemotePath} placeholder="/srv/data" spellcheck="false" required />
          </label>
          <label class="field">Folder inside Destination Share (optional)
            <input type="text" bind:value={jPullSubdir} placeholder="nas-backup" spellcheck="false" />
          </label>
          <div class="muted" style="font-size: 12px;">
            Pulled files land in <code>{pullDestPreview || 'select a share'}</code>.
          </div>
          <div class="grid-2">
            <label class="field">Bandwidth Limit (KB/s, 0 = unlimited)
              <input type="number" bind:value={jPullBwKbps} min="0" />
            </label>
            <label class="field">Exclude Patterns (one per line, optional)
              <textarea rows="2" bind:value={jPullExcludes} placeholder={'*.tmp\n.cache/'} spellcheck="false"></textarea>
            </label>
          </div>
          <label class="check">
            <input type="checkbox" bind:checked={jPullDelete} />
            Mirror deletions (remove destination files that were deleted on the remote)
          </label>
          <label class="field">SSH Private Key (optional, encrypted at rest)
            <textarea
              rows="3"
              bind:value={jPullKey}
              placeholder="-----BEGIN OPENSSH PRIVATE KEY-----"
              autocomplete="off"
              spellcheck="false"
            ></textarea>
          </label>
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
                <div class="notice bad">{pullScanErr}</div>
              {:else if pullScanKeys.length > 0}
                <div class="muted" style="font-size: 12px;">
                  Compare with the server's own fingerprints (<code>ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub</code>) before trusting.
                </div>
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
                <div class="notice bad">{pullTestErr}</div>
              {:else if pullTestResult}
                <div class="notice {pullTestResult.ok ? 'ok' : 'bad'}">
                  {pullTestResult.ok ? 'Connected' : 'Failed'} ({pullTestResult.latencyMs} ms): {pullTestResult.detail}
                  {#if !pullTestResult.ok && /host key/i.test(pullTestResult.detail)}
                    <div style="font-size: 12px;">Scan and trust the host key above, then test again.</div>
                  {/if}
                </div>
              {/if}
            {/if}
          </div>
        {/if}

        <label class="field">Schedule (leave blank for manual-only)
          <input type="text" bind:value={jSchedule} placeholder="0 2 * * * (Daily at 02:00)" />
        </label>
        <div><button class="btn primary" type="submit">Create Job</button></div>
      </form>
      {/if}

      <div class="card">
        <h2>Recent Runs</h2>
        {#if runs.length === 0}
          <p class="muted" style="margin: 0;">No job runs recorded yet.</p>
        {:else}
          <div class="table-wrap">
            <table class="cards">
              <thead><tr><th>Job</th><th>Status</th><th>Duration</th><th></th></tr></thead>
              <tbody>
                {#each runs as r}
                  <tr>
                    <td>
                      <strong>{r.jobName || r.jobId}</strong>
                      <div class="muted" style="font-size: 11.5px;">{r.startedAt.slice(0, 19).replace('T', ' ')}</div>
                    </td>
                    <td data-label="Status"><span class="badge {r.status === 'ok' ? 'ok' : r.status === 'running' || r.status === 'canceled' ? 'warn' : 'bad'}">{r.status}</span></td>
                    <td data-label="Duration">{r.durationMs}ms</td>
                    <td class="actions">
                      <button class="btn sm" onclick={() => viewLog(r)}>
                        {selectedRun?.id === r.id ? 'Viewing' : 'Log'}
                      </button>
                    </td>
                  </tr>
                {/each}
              </tbody>
            </table>
          </div>
        {/if}
      </div>
    </div>
  </div>
{:else if subtab === 'snapshots'}
  <div class="stack">
    {#if browseSnap}
      <div class="card stack" style="border-color: var(--accent);">
        <div class="between">
          <div>
            <h2 style="margin: 0 0 2px;">Snapshot File Browser — <code>{selectedShare}@{browseSnap}</code></h2>
            <div class="muted" style="font-size: 12px;">
              Browse read-only snapshot files and restore individual items side-by-side without overwriting live data.
            </div>
          </div>
          <div class="row">
            <button class="btn sm" type="button" onclick={() => loadSnapFiles(browseSnap, browsePath)} disabled={browseLoading}>Refresh</button>
            <button class="btn sm" type="button" onclick={() => { browseSnap = ''; browsePath = ''; browseFiles = []; browseErr = ''; snapRestoreResult = ''; }}>Close</button>
          </div>
        </div>

        <div class="between">
          <div class="row" style="gap: 6px; font-size: 13px;">
            <button
              type="button"
              class="chip-btn {browsePath === '' ? 'active' : ''}"
              onclick={() => loadSnapFiles(browseSnap, '')}
              disabled={browseLoading}
            >
              /
            </button>
            {#each browseBreadcrumbs as crumb, idx}
              <span class="muted">/</span>
              <button
                type="button"
                class="chip-btn {idx === browseBreadcrumbs.length - 1 ? 'active' : ''}"
                onclick={() => loadSnapFiles(browseSnap, crumb.path)}
                disabled={browseLoading}
              >
                {crumb.label}
              </button>
            {/each}
            {#if browsePath}
              <button class="btn sm" type="button" onclick={browseUp} disabled={browseLoading}>Up</button>
            {/if}
          </div>

          {#if !isReadOnly}
          <label class="row" style="font-size: 12.5px;">
            <span class="muted">Restore folder:</span>
            <input
              type="text"
              style="width: 220px;"
              list="snap-restore-dest-suggestions"
              bind:value={snapRestoreDest}
              placeholder="Default side-by-side folder"
              disabled={!!snapRestoringPath}
            />
            <datalist id="snap-restore-dest-suggestions">
              {#each shares as sh}
                <option value={sh.path}>{sh.name}</option>
              {/each}
            </datalist>
          </label>
          {/if}
        </div>

        {#if browseErr}<div class="notice bad" style="margin: 0;">{browseErr}</div>{/if}
        {#if snapRestoreResult}<div class="notice ok" style="margin: 0;">{snapRestoreResult}</div>{/if}

        {#if browseLoading}
          <p class="muted" style="margin: 0;" role="status">Loading snapshot directory…</p>
        {:else if browseFiles.length === 0}
          <p class="muted" style="margin: 0;">Directory is empty.</p>
        {:else}
          <div class="table-wrap">
            <table class="cards">
              <thead><tr><th>Name</th><th>Type</th><th>Size</th><th>Modified</th><th></th></tr></thead>
              <tbody>
                {#each browseFiles as f}
                  <tr>
                    <td>
                      {#if f.isDir}
                        <button
                          type="button"
                          class="btn sm"
                          onclick={() => loadSnapFiles(browseSnap, f.path)}
                        >
                          {f.name}/
                        </button>
                      {:else}
                        <strong>{f.name}</strong>
                      {/if}
                    </td>
                    <td data-label="Type"><span class="badge">{f.isDir ? 'dir' : 'file'}</span></td>
                    <td data-label="Size">{f.isDir ? '—' : fmtBytes(f.sizeBytes)}</td>
                    <td data-label="Modified" class="muted" style="font-size: 12px;">
                      {f.modTime ? f.modTime.slice(0, 19).replace('T', ' ') : '—'}
                    </td>
                    <td class="row actions">
                      {#if f.isDir}
                        <button class="btn sm" type="button" onclick={() => loadSnapFiles(browseSnap, f.path)}>Open</button>
                      {/if}
                      {#if !isReadOnly}
                        <button
                          class="btn primary sm"
                          type="button"
                          disabled={!!snapRestoringPath}
                          onclick={() => restoreFromSnapshot(f)}
                        >
                          {snapRestoringPath === f.path ? 'Restoring…' : 'Restore File'}
                        </button>
                      {/if}
                    </td>
                  </tr>
                {/each}
              </tbody>
            </table>
          </div>
        {/if}
      </div>
    {/if}

    <div class={isReadOnly ? 'stack' : 'grid-2'}>
      <div class="card">
        <div class="between" style="margin-bottom: 10px;">
          <h2 style="margin: 0;">Share Snapshots</h2>
          <select style="width: 170px;" bind:value={selectedShare} onchange={() => loadSnaps(true)}>
            {#each shares as sh}<option value={sh.name}>{sh.name}</option>{/each}
          </select>
        </div>
        {#if snaps.length === 0}
          <p class="muted" style="margin: 0;">No snapshots found for {selectedShare || 'selected share'}.</p>
        {:else}
          <div class="table-wrap"><table class="cards">
            <thead><tr><th>Name</th><th>Backend</th><th>Used</th><th></th></tr></thead>
            <tbody>
              {#each snaps as sn}
                <tr>
                  <td><strong>{sn.name}</strong><div class="muted" style="font-size:12px;">{sn.createdAt.slice(0, 19).replace('T', ' ')}</div></td>
                  <td data-label="Backend"><code>{sn.backend}</code></td>
                  <td data-label="Used">{fmtBytes(sn.usedBytes)}</td>
                  <td class="row actions">
                    <button class="btn sm" onclick={() => openSnapshotBrowser(sn.name)}>
                      {browseSnap === sn.name ? 'Browsing' : 'Browse Files'}
                    </button>
                    {#if !isReadOnly}
                      <button class="btn danger sm" onclick={() => deleteSnap(sn.name)}>Delete</button>
                    {/if}
                  </td>
                </tr>
              {/each}
            </tbody>
          </table></div>
        {/if}
      </div>
      {#if !isReadOnly}
      <form class="card stack" onsubmit={takeSnap} use:trackDirty={{ id: 'snapshot-create', label: 'the new snapshot' }}>
        <h2>Take Snapshot Now</h2>
        <label class="field">Share<input type="text" value={selectedShare} disabled /></label>
        <label class="field">Snapshot Name<input type="text" bind:value={newSnapName} required /></label>
        <div><button class="btn primary" type="submit" disabled={!selectedShare}>Take Snapshot</button></div>
      </form>
      {/if}
    </div>
  </div>
{:else if subtab === 'cloud'}
  <div class={isReadOnly ? 'stack' : 'grid-2'}>
    <div class="card">
      <h2>rclone Cloud Remotes</h2>
      {#if remotes.length === 0}
        <p class="muted" style="margin: 0;">No cloud remotes configured yet.</p>
      {:else}
        <div class="table-wrap"><table class="cards">
          <thead><tr><th>Name</th><th>Provider</th><th>Credentials</th><th></th></tr></thead>
          <tbody>
            {#each remotes as r}
              <tr>
                <td><strong>{r.name}</strong><div class="muted" style="font-size:12px;">{r.endpoint || r.bucket || ''}</div></td>
                <td data-label="Provider"><code>{r.provider}</code></td>
                <td data-label="Credentials"><span class="badge {r.hasSecret ? 'ok' : ''}">{r.hasSecret ? 'Stored' : 'None'}</span></td>
                <td class="actions">
                  {#if !isReadOnly}
                    <button class="btn danger sm" onclick={() => deleteRemote(r.name)}>Delete</button>
                  {/if}
                </td>
              </tr>
            {/each}
          </tbody>
        </table></div>
      {/if}
    </div>
    {#if !isReadOnly}
    <form class="card stack" onsubmit={saveRemote} use:trackDirty={{ id: 'cloud-remote', label: 'the new cloud remote' }}>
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
    {/if}
  </div>
{:else}
  <div class="card stack">
    <div class="between">
      <div>
        <h2 style="margin: 0 0 4px;">Side-by-Side Backup Restore</h2>
        <p class="muted" style="margin: 0;">Choose a destination to restore a copy. Diskyard creates a separate folder for each restore.</p>
      </div>
    </div>

    {#if repoSuggestions.length > 0}
      <div class="row" style="gap: 6px;">
        <span class="muted" style="font-size: 12px;">Configured backup repos:</span>
        {#each repoSuggestions as item}
          <button
            type="button"
            class="chip-btn {restoreRepo.trim() === item.repo ? 'active' : ''}"
            disabled={loadingBackupSnaps || !!restoring}
            onclick={() => loadBackupSnapshots(item.repo)}
            title={`Used by: ${item.jobNames.join(', ')}`}
          >
            <code>{item.repo}</code>
            {#if item.jobNames.length > 0}
              <span class="muted"> ({item.jobNames[0]})</span>
            {/if}
          </button>
        {/each}
      </div>
    {/if}

    <form
      class="grid-2"
      onsubmit={(e) => { e.preventDefault(); loadBackupSnapshots(); }}
    >
      <label class="field">Restic Repository URL or Path
        <input
          type="text"
          list="restic-repo-suggestions"
          bind:value={restoreRepo}
          disabled={loadingBackupSnaps || !!restoring}
          oninput={() => { restoreRepoTouched = true; }}
          placeholder="s3:https://... or /mnt/backup-repo"
          required
        />
        <datalist id="restic-repo-suggestions">
          {#each repoSuggestions as item}
            <option value={item.repo}>{item.jobNames.join(', ')}</option>
          {/each}
        </datalist>
      </label>
      <label class="field">Restore Destination Folder
        <input
          type="text"
          list="restore-target-suggestions"
          bind:value={restoreTarget}
          placeholder="Choose a destination"
          disabled={!!restoring}
        />
        <datalist id="restore-target-suggestions">
          {#each shares as sh}
            <option value={sh.path}>{sh.name}</option>
          {/each}
        </datalist>
      </label>
      <div class="row">
        <button
          class="btn primary"
          type="submit"
          disabled={!restoreRepo.trim() || loadingBackupSnaps || !!restoring}
        >
          {loadingBackupSnaps ? 'Loading Snapshots…' : 'Load Snapshots'}
        </button>
        {#if bSnapsRepoLoaded && restoreRepo.trim() === bSnapsRepoLoaded}
          <span class="muted" style="font-size: 12px;">Showing snapshots for <code>{bSnapsRepoLoaded}</code></span>
        {/if}
      </div>
    </form>

    {#if loadingBackupSnaps}
      <p role="status">Loading snapshots…</p>
    {:else if !bSnapsRepoLoaded || restoreRepo.trim() !== bSnapsRepoLoaded}
      <p class="muted" style="margin: 0;">
        {repoSuggestions.length > 0
          ? 'Select a configured repository above or enter any restic repository URL, then click Load Snapshots.'
          : 'No backup.restic jobs configured yet. Enter a restic repository URL or path above and click Load Snapshots.'}
      </p>
    {:else if bSnaps.length === 0}
      <p class="muted" style="margin: 0;">No restic snapshots found in <code>{bSnapsRepoLoaded}</code>.</p>
    {:else}
      <div class="table-wrap"><table class="cards">
        <thead><tr><th>Snapshot ID</th><th>Time</th><th>Paths</th><th>Size</th><th></th></tr></thead>
        <tbody>
          {#each bSnaps as b}
            <tr>
              <td><code>{b.id}</code></td>
              <td data-label="Time">{b.time.slice(0, 19).replace('T', ' ')}</td>
              <td data-label="Paths"><code>{(b.paths ?? []).join(', ')}</code></td>
              <td data-label="Size">{fmtBytes(b.sizeBytes ?? 0)}</td>
              <td class="actions">
                {#if !isReadOnly}
                  <button class="btn primary sm" disabled={!restoreTarget.trim() || !!restoring} onclick={() => restoreSnap(b.id)}>
                    {restoring === b.id ? 'Restoring…' : 'Restore'}
                  </button>
                {/if}
              </td>
            </tr>
          {/each}
        </tbody>
      </table></div>
    {/if}

    {#if restoreLog}
      <div class="stack" style="gap: 8px;">
        <div class="between">
          <strong style="font-size: 13px;">Restore Output</strong>
          <button class="btn sm" type="button" onclick={() => (restoreLog = '')}>Dismiss</button>
        </div>
        <pre>{restoreLog}</pre>
      </div>
    {/if}
  </div>
{/if}

<style>
  .btn.warn {
    background: color-mix(in srgb, var(--warn) 18%, transparent);
    border-color: var(--warn);
    color: var(--warn);
  }
  .warn-notice {
    border-color: var(--warn);
    color: var(--warn);
    background: color-mix(in srgb, var(--warn) 10%, transparent);
  }
  .job-actions {
    justify-content: flex-end;
    gap: 6px;
  }
  @media (max-width: 960px) {
    .job-actions {
      justify-content: flex-start;
    }
  }
  .pull-ssh-tools {
    gap: 8px;
    padding: 10px 12px;
    border: 1px dashed var(--border);
    border-radius: 8px;
  }
  .pull-ssh-tools .notice {
    margin: 0;
  }
  .hostkey-row {
    padding: 6px 0;
    border-top: 1px solid var(--border);
  }
  .hostkey-fp {
    font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
    font-size: 12px;
    word-break: break-all;
  }
</style>
