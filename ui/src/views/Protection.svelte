<script lang="ts">
  import DocsLink from '../components/DocsLink.svelte';
  import HostKeys from '../components/HostKeys.svelte';
  import { tick, untrack } from 'svelte';
  import { isReadOnlySession, type SessionLike } from '../lib/access';
  import { api, apiErr, requestError, fmtBytes } from '../lib/client';
  import { answerOrder } from '../lib/latest';
  import {
    buildJobSpec,
    extractResticRepos,
    resolveSharePath,
    sshHostError,
  } from '../lib/helpers';
  import {
    ago,
    JOB_CHOICES,
    JOB_GOALS,
    choicesFor,
    defaultScheduleChoice,
    type JobGoal,
    jobFacts,
    jobGroup,
    jobWhat,
    onlyRepo,
    protectionPill,
    lastRunPill,
    moveFolderHasNfs,
    newestFirst,
    PROVIDERS,
    providerWords,
    runTone,
    runWord,
    SCHEDULE_CHOICES,
    scheduleFor,
    scheduleWords,
    tookWords,
    triggerWords,
    whenWords,
    type FolderRuleLike,
    type JobGroup,
  } from '../lib/protection';
  import {
    getRecoveryReadiness,
    listSnapshotFiles,
    restoreSnapshotFile,
    scanSSHHostKey,
    testSSHConnection,
    trustSSHHostKey,
    type SSHHostKeyEntry,
    type SSHTestResult,
    type ShareRecoveryStatus,
    type SnapshotFile,
  } from '../lib/recovery';
  import { shareGroups, type ShareGroupId } from '../lib/overview';
  import { refreshNotices } from '../lib/notices.svelte';
  import { setNoBackup } from '../lib/noBackup.svelte';
  import { confirmAction, submitOnce, toast, uiState } from '../lib/ui.svelte';
  import { clearDirty, confirmDiscard, trackDirty } from '../lib/dirty.svelte';
  import { GROWTH_RANGE, costWords, fmtDecimal, growthReadings, usageFacts, withUsage } from '../lib/backupSize';
  import { usagePoints, usageWords } from '../lib/usage';
  import UsageChart from '../components/UsageChart.svelte';
  import { keepWords, parseExcludeLines, parsePathLines, type BackupProgram as BackupProgramName } from '../lib/jobEdit';
  import BackupProgram from '../components/BackupProgram.svelte';
  import JobEditPanel from '../components/JobEditPanel.svelte';
  import FolderRulePicker from '../components/FolderRulePicker.svelte';
  import JobRunHistory from '../components/JobRunHistory.svelte';
  import BackupRestore from '../components/BackupRestore.svelte';
  import ShareProtection from '../components/ShareProtection.svelte';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import MoreMenu, { type MenuAction } from '../components/MoreMenu.svelte';
  import RunLog from '../components/RunLog.svelte';
  import type { components } from '../lib/api.gen';

  type Job = components['schemas']['Job'];
  type JobRun = components['schemas']['JobRun'];
  type RepoUsage = components['schemas']['RepoUsage'];
  type Share = components['schemas']['Share'];
  type Pool = components['schemas']['Pool'];
  type Snapshot = components['schemas']['Snapshot'];
  type CloudRemote = components['schemas']['CloudRemote'];
  type RemoteField = components['schemas']['RemoteField'];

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
    'backup.restic': 'Nightly Backup',
    'backup.verify': 'Weekly Backup Integrity Check',
    'backup.watch': 'External Backup Freshness Watch',
    'backup.pull.ssh': 'Nightly SSH Pull Backup',
    'mirror.rclone': 'Offsite Cloud Mirror',
    'repl.send': 'Snapshot Replication',
    'maint.snapraid.sync': 'SnapRAID Parity Sync',
    'maint.scrub': 'Monthly Pool Scrub',
    'recycle.prune': 'Recycle Bin Prune',
    'placement.move': 'Move Finished Files',
  };

  const GROUPS: ReadonlyArray<{ id: JobGroup; title: string }> = [
    { id: 'backups', title: 'Backups' },
    { id: 'snapshots', title: 'Snapshots' },
    { id: 'upkeep', title: 'Maintenance' },
  ];

  type ProtectionTab = 'jobs' | 'snapshots' | 'cloud';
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
  let jobsLoaded = $state(false);
  // Whether each share is backed up and checked: null until it is read.
  let readiness = $state<ShareRecoveryStatus[] | null>(null);
  let readinessFailed = $state(false);
  const groups = $derived(readiness && shareGroups(readiness));
  const pagePill = $derived(protectionPill(jobs, groups, readinessFailed));
  let openGroups = $state<Partial<Record<ShareGroupId, boolean>>>({});
  let shareList = $state<ShareProtection | null>(null);
  // Nothing is backed up yet: what to do about it shows without a click.
  $effect(() => {
    if (!jobsLoaded || !groups?.length || jobs.some((j) => j.kind === 'backup.restic')) return;
    untrack(() => (openGroups['not-backed-up'] ??= true));
  });
  let runs = $state<JobRun[]>([]);
  let shares = $state<Share[]>([]);
  let pools = $state<Pool[]>([]);
  let snapsByShare = $state<Record<string, Snapshot[]>>({});
  // The Snapshots tab is open and its lists are not read yet.
  let snapsLoading = $state(true);
  let remotes = $state<CloudRemote[]>([]);
  let folderRules = $state<FolderRuleLike[]>([]);

  // The run whose log is open on its job's card; editor, history and restore
  // also open inside the card of the job they belong to.
  let selectedRun = $state<JobRun | null>(null);
  let recentLogId = $state('');
  let editingJobId = $state('');
  let historyJobId = $state('');
  let togglingJobId = $state('');
  let openJobs = $state<Record<string, boolean>>({});
  let restoreJobId = $state('');
  let err = $state('');
  let now = $state(Date.now());

  // New job: first what to do, then only the fields that choice needs.
  let jobFormOpen = $state(false);
  let jobFormErr = $state('');
  let jName = $state('');
  let jNameCustom = $state(false);
  let jKind = $state('');
  let jGoal = $state<JobGoal | ''>('');
  const jStep = $derived(jKind ? 3 : jGoal ? 2 : 1);
  const jChoice = $derived(JOB_CHOICES.find((c) => c.kind === jKind));
  let jSchedPick = $state('night');
  // Picking a kind sets its usual schedule until the person picks one.
  let jSchedTouched = $state(false);
  let jScheduleCustom = $state('');
  let jShare = $state('');
  let jPoolChoice = $state(''); // "kind::name" or "__custom__"
  let jPoolKind = $state('zfs');
  let jPoolName = $state('');
  let jPoolMountpoint = $state('');
  let jBackupRepo = $state('');
  let jBackupPassword = $state('');
  // The program the server would choose for the job, until the person
  // picks one; '' while it is not known. Only a picked one is sent: the
  // server chooses again when it saves the job.
  let jProgram = $state<BackupProgramName | ''>('');
  let jProgramPicked = $state(false);
  // What the chosen share holds and would cost there, where that is known.
  let jShareSize = $state('');
  // The repository whose password the server already has.
  let jSavedRepo = $state('');
  const jPasswordSaved = $derived(jSavedRepo !== '' && jSavedRepo === jBackupRepo.trim());
  $effect(() => {
    const kind = jKind;
    const repo = jBackupRepo.trim();
    const shareId = kind === 'backup.restic' ? shares.find((s) => s.name === jShare)?.id : undefined;
    const exclude = kind === 'backup.restic' ? parseExcludeLines(jExcludeText).patterns : [];
    const picked = jProgramPicked;
    if (!picked) jProgram = '';
    jShareSize = '';
    if (!repo || (kind !== 'backup.restic' && kind !== 'backup.verify')) return;
    let stale = false;
    const timer = setTimeout(async () => {
      const res = await api.GET('/api/v1/backups/credentials', {
        params: { query: { tool: 'restic', repo, shareId, exclude: exclude.length ? exclude : undefined } },
      }).catch(requestError);
      if (stale) return;
      jSavedRepo = res.data?.passwordSet ? repo : '';
      const { shareBytes, shareMonthlyCost: cost } = res.data ?? {};
      jShareSize = shareBytes ? `${fmtDecimal(shareBytes)}${cost === undefined ? '' : `, ${costWords(cost)}`}` : '';
      if (picked) return;
      jProgram = (kind === 'backup.verify' ? res.data?.verifyEngine : res.data?.backupEngine) ?? '';
    }, 250);
    return () => {
      stale = true;
      clearTimeout(timer);
    };
  });
  let jKeepDaily = $state(7);
  let jKeepWeekly = $state(4);
  let jKeepMonthly = $state(0);
  let jPruneEvery = $state<'' | 'week'>('');
  let jExcludeText = $state('');
  let jSnapPrefix = $state('auto');
  let jSnapKeep = $state(14);
  let jPruneDays = $state(30);
  let jRuleId = $state('');
  let jMinAgeHours = $state(0);
  let jCloseFolder = $state(false);
  let jStopNfsV3 = $state(false);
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
  let jWatchPaths = $state('');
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
  let snapFormOpen = $state(false);
  let snapShare = $state('');
  let newSnapName = $state(defaultManualSnapName());
  let browseShare = $state('');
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
  let providerFields = $state<Record<string, RemoteField[] | null>>({});
  // What is typed, by provider and field, so switching between two keeps it.
  let crValues = $state<Record<string, string>>({});
  let crFields = $derived(providerFields[crProvider] ?? []);

  function crValue(f: RemoteField): string {
    return crValues[`${crProvider}.${f.key}`] ?? (f.required && f.choices ? f.choices[0] : '');
  }
  function setCrValue(f: RemoteField, v: string) {
    crValues[`${crProvider}.${f.key}`] = v;
  }
  function crByKey(key: string): string {
    const f = crFields.find((x) => x.key === key);
    return f ? crValue(f) : '';
  }
  function choiceWords(c: string): string {
    return ({ '': 'Default', true: 'Yes', false: 'No' } as Record<string, string>)[c] ?? c;
  }

  let scrubbablePools = $derived(
    pools.filter((p) => ['zfs', 'btrfs', 'mdadm', 'snapraid'].includes(p.kind)),
  );
  let snapraidPools = $derived(pools.filter((p) => p.kind === 'snapraid'));
  let repoSuggestions = $derived(extractResticRepos(jobs));
  let resolvedJobPath = $derived(resolveSharePath(shares, jShare));
  // For the tab's title, on every tab: null while the report is not known.
  let snapCount = $derived(readiness && readiness.reduce((n, s) => n + s.snapshotCount, 0));
  let orphanRun = $derived(selectedRun && !jobs.some((j) => j.id === selectedRun?.jobId) ? selectedRun : null);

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
      confirmLabel: 'Trust this key',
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

  function activeRunForJob(job: Job): JobRun | undefined {
    const runningRun = runs.find((r) => r.jobId === job.id && r.status === 'running');
    if (runningRun) return runningRun;
    if (job.lastRun?.status === 'running') return job.lastRun;
    return undefined;
  }

  let starting = $state<Record<string, boolean>>({});
  function isJobRunning(job: Job): boolean {
    return starting[job.id] || Boolean(activeRunForJob(job));
  }

  function pickKind(kind: string) {
    jKind = kind;
    jobFormErr = '';
    jProgramPicked = false;
    if (!jNameCustom && defaultJobNames[jKind]) {
      jName = defaultJobNames[jKind];
    }
    if (!jSchedTouched) jSchedPick = defaultScheduleChoice(jKind);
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

  // The report behind the Shares list. The bell says the same, so when a
  // group changes the bell reads it again too.
  const readinessOrder = answerOrder();
  let lastGroups = '';
  async function loadReadiness() {
    const newest = readinessOrder.ask();
    const res = await getRecoveryReadiness();
    if (!newest()) return;
    readinessFailed = !res.data;
    readiness = res.data ? (res.data.shares ?? []) : null;
    if (!groups) return;
    const sig = JSON.stringify(groups.map((g) => [g.id, g.shares.map((s) => s.name)]));
    if (lastGroups && sig !== lastGroups) void refreshNotices(true);
    lastGroups = sig;
  }

  const loadOrder = answerOrder();
  async function load(silent = false) {
    if (!silent) {
      err = '';
      loadOrder.forget();
      readinessOrder.forget();
    }
    const newest = loadOrder.ask();
    const report = loadReadiness();
    const [jRes, sRes, cRes, stRes, sessRes, fRes, pRes] = await Promise.all([
      api.GET('/api/v1/jobs').catch(requestError),
      api.GET('/api/v1/shares').catch(requestError),
      api.GET('/api/v1/cloud/remotes').catch(requestError),
      api.GET('/api/v1/storage').catch(requestError),
      session && silent ? Promise.resolve(null) : api.GET('/api/v1/session').catch(requestError),
      api.GET('/api/v1/storage/folders').catch(requestError),
      Object.keys(providerFields).length > 0 ? Promise.resolve(null) : api.GET('/api/v1/cloud/providers').catch(requestError),
    ]);
    if (!newest()) return;
    if (pRes?.data) providerFields = pRes.data.providers ?? {};
    if (fRes.data) folderRules = fRes.data.rules ?? [];

    if (sessRes && sessRes.data) {
      session = sessRes.data;
    }

    now = Date.now();
    if (jRes.error && !silent) err = apiErr(jRes.error);
    if (jRes.data) {
      jobs = jRes.data.jobs ?? [];
      jobsLoaded = true;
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
        if (!snapShare || (!snapFormOpen && !shares.some((x) => x.name === snapShare))) {
          snapShare = shares[0].name;
        }
        if (!jShare || (!jobFormOpen && !shares.some((x) => x.name === jShare))) {
          jShare = shares[0].name;
          if (!jDestPath) jDestPath = shares[0].name;
        }
      }
    }

    if (cRes.data) {
      remotes = cRes.data.remotes ?? [];
      if (remotes.length > 0 && (!jRemoteName || (!jobFormOpen && !remotes.some((r) => r.name === jRemoteName)))) {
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

    await Promise.all([loadSnaps(), report]);
  }

  // One request per share, so only the Snapshots tab reads the lists. One
  // reading runs at a time; a change during it makes it read once more.
  let snapsReading: Promise<void> | null = null;
  let snapsStale = true;
  async function loadSnaps() {
    snapsStale = true;
    if (subtab !== 'snapshots' || shares.length === 0) return;
    snapsReading ??= readSnaps();
    await snapsReading;
  }

  async function readSnaps() {
    do {
      snapsStale = false;
      const names = shares.map((s) => s.name);
      const next: Record<string, Snapshot[]> = {};
      // Not all at once: hundreds of them would hold up every other request.
      for (let i = 0; i < names.length; i += 25) {
        await Promise.all(names.slice(i, i + 25).map(async (name) => {
          const res = await api.GET('/api/v1/shares/{name}/snapshots', { params: { path: { name } } }).catch(() => null);
          next[name] = res?.data ? newestFirst(res.data.snapshots ?? []) : (snapsByShare[name] ?? []);
        }));
      }
      snapsByShare = next;
      snapsLoading = false;
      if (browseSnap && !(next[browseShare] ?? []).some((s) => s.name === browseSnap)) {
        closeBrowser();
      }
    } while (snapsStale && subtab === 'snapshots');
    snapsReading = null;
  }

  // Opening the tab reads the lists, unless nothing changed since last time.
  $effect(() => {
    if (subtab !== 'snapshots') return;
    untrack(() => {
      if (!snapsStale) return;
      snapsLoading = true;
      void loadSnaps();
    });
  });

  let browseRequest = 0;
  function closeBrowser() {
    browseRequest++;
    browseLoading = false;
    browseShare = '';
    browseSnap = '';
    browsePath = '';
    browseFiles = [];
    browseErr = '';
    snapRestoreResult = '';
  }

  async function loadSnapFiles(snapName: string, relPath = '') {
    if (!browseShare || !snapName) return;
    const request = ++browseRequest;
    browseLoading = true;
    browseErr = '';
    const res = await listSnapshotFiles(browseShare, snapName, relPath);
    if (request !== browseRequest) return;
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
    browsePath = relPath;
    browseFiles = entries;
  }

  function openSnapshotBrowser(share: string, snapName: string) {
    snapRestoreResult = '';
    if (browseShare !== share || !snapRestoreDest) {
      snapRestoreDest = resolveSharePath(shares, share);
    }
    browseShare = share;
    browseSnap = snapName;
    browsePath = '';
    browseFiles = [];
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
    if (!browseShare || !browseSnap || snapRestoringPath) return;
    const request = browseRequest;
    const targetDir = snapRestoreDest.trim();
    const ok = await confirmAction({
      title: `Restore "${entry.name}"?`,
      message: `A copy of "${entry.path}" from this snapshot goes into ${targetDir || 'a new folder on the share'}. Nothing is overwritten.`,
      confirmLabel: 'Restore',
      danger: false,
    });
    if (!ok || request !== browseRequest) return;
    browseErr = '';
    snapRestoreResult = '';
    snapRestoringPath = entry.path;
    try {
      const res = await restoreSnapshotFile(browseShare, browseSnap, {
        path: entry.path,
        targetDir: targetDir || undefined,
      });
      if (res.error) {
        if (request === browseRequest) browseErr = res.error;
        toast.err(res.error);
      } else if (res.data) {
        const summary = res.data.summary || `Restored to ${res.data.restoredPath}`;
        if (request === browseRequest) snapRestoreResult = summary;
        toast.ok(summary);
      }
    } finally {
      snapRestoringPath = '';
    }
  }

  async function createJob(e: SubmitEvent) {
    e.preventDefault();
    jobFormErr = '';
    const watched = jKind === 'backup.watch' ? parsePathLines(jWatchPaths) : { paths: [] };
    if (watched.error) {
      jobFormErr = watched.error;
      toast.err(jobFormErr);
      return;
    }
    const exclude = jKind === 'backup.restic' ? parseExcludeLines(jExcludeText) : { patterns: [] };
    if (exclude.error) {
      jobFormErr = exclude.error;
      toast.err(jobFormErr);
      return;
    }
    const built = buildJobSpec(
      {
        kind: jKind,
        shareName: jShare,
        poolKind: jPoolKind,
        poolName: jPoolName,
        poolMountpoint: jPoolMountpoint,
        backupRepo: jBackupRepo,
        backupProgram: jProgramPicked ? jProgram : '',
        keepDaily: jKeepDaily,
        keepWeekly: jKeepWeekly,
        keepMonthly: jKeepMonthly,
        pruneEvery: jPruneEvery,
        backupExclude: exclude.patterns,
        backupSecretName: jPasswordSaved && !jBackupPassword ? `restic:${jSavedRepo}` : '',
        snapPrefix: jSnapPrefix,
        snapKeepCount: jSnapKeep,
        pruneOlderThanDays: jPruneDays,
        remoteName: remotes.some((r) => r.name === jRemoteName) ? jRemoteName : '',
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
        watchPaths: watched.paths,
        pullSshHost: jPullHost,
        pullPort: jPullPort,
        pullRemotePath: jPullRemotePath,
        pullDestSubdir: jPullSubdir,
        pullExcludes: jPullExcludes,
        pullBandwidthKbps: jPullBwKbps,
        pullDelete: jPullDelete,
        placementRuleId: jRuleId,
        placementMinAgeHours: jMinAgeHours,
        placementCloseFolder: jCloseFolder,
        placementStopNfsV3: jCloseFolder && jStopNfsV3 && moveFolderHasNfs(shares, folderRules, jRuleId),
      },
      shares,
      pools,
    );
    if (!built.ok) {
      jobFormErr = built.error;
      toast.err(jobFormErr);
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
        schedule: scheduleFor(jSchedPick, jScheduleCustom),
        enabled: true,
        spec: built.spec,
        secret,
      },
    }).catch(requestError);
    if (res.error) {
      jobFormErr = apiErr(res.error);
      toast.err(jobFormErr);
    } else {
      const engine = (res.data?.spec as Record<string, unknown> | undefined)?.engine;
      const program = engine === 'rustic' ? ' It uses Rustic.' : engine === 'restic' ? ' It uses restic.' : '';
      toast.ok(`Job "${jName.trim()}" created.${program}`);
      clearDirty('job-create');
      jBackupPassword = '';
      jWatchSecret = '';
      jWatchPaths = '';
      jPullKey = '';
      jobFormOpen = false;
      jKind = '';
      jNameCustom = false;
      jSchedTouched = false;
      await load();
      if (jobFormFromShares) void shareList?.refocus();
    }
  }

  function openJobForm() {
    jobFormOpen = true;
    jobFormErr = '';
    jobFormFromShares = false;
  }

  // From the Shares list the dialog opens on its last step, with what the
  // list knows filled in and nothing left from a form given up before.
  let jobFormFromShares = false;
  function openJobFormFor(kind: string, repo: string, share = '') {
    openJobForm();
    jobFormFromShares = true;
    jNameCustom = false;
    jSchedTouched = false;
    jBackupPassword = '';
    jExcludeText = '';
    jBackupRepo = repo;
    if (share) jShare = share;
    pickKind(kind);
  }

  async function runChecks(list: Job[]) {
    if (isReadOnly) return;
    err = '';
    const waiting = list.filter((j) => !isJobRunning(j));
    if (!waiting.length) return;
    for (const j of waiting) starting[j.id] = true;
    const started = await Promise.all(
      waiting.map((j) => api.POST('/api/v1/jobs/{id}/trigger', { params: { path: { id: j.id } } }).catch(requestError)),
    );
    for (const j of waiting) delete starting[j.id];
    started.forEach((res, i) => {
      if (res.error) {
        err = apiErr(res.error);
        toast.err(err);
      } else toast.info(`Started "${waiting[i].name}".`);
    });
    await load(true);
  }

  async function markNoBackup(name: string, noBackup: boolean) {
    const sh = shares.find((s) => s.name === name);
    if (isReadOnly || !sh) return;
    err = await setNoBackup(sh, noBackup);
    await load(true);
  }

  async function showRestore(job: Job) {
    restoreJobId = job.id;
    await tick();
    focusJob(job.id, 'start');
  }

  function focusJob(id: string, block: ScrollLogicalPosition = 'center') {
    const el = document.querySelector<HTMLElement>(`[data-job="${CSS.escape(id)}"]`);
    el?.scrollIntoView({ block });
    el?.focus({ preventScroll: true });
  }

  async function closeJobForm() {
    if (!(await confirmDiscard(['job-create']))) return;
    clearDirty('job-create');
    jobFormOpen = false;
    jKind = '';
    jGoal = '';
    jNameCustom = false;
    jSchedTouched = false;
    if (jobFormFromShares) void shareList?.refocus();
  }

  // The choice button disappears when the step changes. Keep Escape
  // and the next Tab inside the dialog.
  let jobCard = $state<HTMLDivElement | null>(null);
  $effect(() => {
    jStep;
    if (jobFormOpen) jobCard?.focus();
  });

  // Back to the list of ways; what was typed stays in case the same one is picked again.
  function backToChoices() {
    const goal = jChoice?.goal ?? jGoal;
    jKind = '';
    jGoal = goal;
    jobFormErr = '';
  }

  async function trigger(job: Job) {
    if (isReadOnly || starting[job.id]) return;
    starting[job.id] = true;
    err = '';
    const res = await api.POST('/api/v1/jobs/{id}/trigger', { params: { path: { id: job.id } } }).catch(requestError);
    delete starting[job.id];
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.info(`Started "${job.name}".`);
      selectedRun = res.data;
      await load(true);
    }
  }

  async function pauseJob(job: Job) {
    if (isReadOnly || togglingJobId) return;
    err = '';
    togglingJobId = job.id;
    const res = await api.POST('/api/v1/jobs/{id}/pause', { params: { path: { id: job.id } } }).catch(requestError);
    togglingJobId = '';
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Paused "${job.name}".`);
      await load(true);
    }
  }

  async function resumeJob(job: Job) {
    if (isReadOnly || togglingJobId) return;
    err = '';
    togglingJobId = job.id;
    const res = await api.POST('/api/v1/jobs/{id}/resume', { params: { path: { id: job.id } } }).catch(requestError);
    togglingJobId = '';
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Resumed "${job.name}".`);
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

  function openRestore(job: Job) {
    restoreJobId = restoreJobId === job.id ? '' : job.id;
  }

  async function onJobSaved(updated: Job) {
    if (editingJobId === updated.id) editingJobId = '';
    toast.ok(`Saved changes to "${updated.name}".`);
    await load(true);
  }

  async function cancelJob(job: Job) {
    const ok = await confirmAction({
      title: `Stop "${job.name}"?`,
      message: 'This run stops now. The job and its schedule stay.',
      confirmLabel: 'Stop',
      danger: false,
    });
    if (!ok) return;
    err = '';
    const res = await api.POST('/api/v1/jobs/{id}/cancel', { params: { path: { id: job.id } } }).catch(requestError);
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else if (res.data?.canceled) {
      toast.ok(`Stopped "${job.name}".`);
      await load(true);
    } else {
      toast.info(`"${job.name}" was not running.`);
      await load(true);
    }
  }

  async function deleteJob(job: Job) {
    const running = isJobRunning(job);
    const ok = await confirmAction({
      title: `Delete "${job.name}"?`,
      message: running
        ? 'It stops now and never runs again. Backups and snapshots it made stay.'
        : 'It never runs again. Backups and snapshots it made stay.',
      confirmLabel: 'Delete',
      danger: true,
    });
    if (!ok) return;
    err = '';
    const res = await api.DELETE('/api/v1/jobs/{id}', { params: { path: { id: job.id } } }).catch(requestError);
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Deleted "${job.name}".`);
      await load(true);
    }
  }

  function viewLog(run: JobRun) {
    selectedRun = selectedRun?.id === run.id ? null : run;
  }

  function toggleJob(id: string) {
    openJobs[id] = !openJobs[id];
  }

  // A click anywhere on a job's line opens its facts, except on its buttons and menu.
  function jobLineClick(e: MouseEvent, id: string) {
    if ((e.target as HTMLElement).closest('button, a, details')) return;
    if (window.getSelection()?.toString()) return;
    toggleJob(id);
    // The row itself takes focus only when a link leads to it.
    (e.currentTarget as HTMLElement).querySelector<HTMLElement>('.row-toggle')?.focus({ preventScroll: true });
  }

  type MainAction = 'stop' | 'resume' | 'whatwrong' | 'run' | 'history';

  function mainAction(job: Job, run: JobRun | undefined, running: boolean): MainAction {
    if (isReadOnly) return run?.status === 'failed' ? 'whatwrong' : 'history';
    if (running) return 'stop';
    if (!job.enabled) return 'resume';
    if (run?.status === 'failed') return 'whatwrong';
    return 'run';
  }

  const MAIN_LABEL: Record<MainAction, string> = {
    stop: 'Stop',
    resume: 'Resume',
    whatwrong: 'See what went wrong',
    run: 'Run now',
    history: 'History',
  };

  function jobMenu(job: Job, run: JobRun | undefined, running: boolean, main: MainAction): MenuAction[] {
    const acts: MenuAction[] = [];
    if (!isReadOnly && !running && main !== 'run') acts.push({ id: 'run', label: 'Run now' });
    if (run && main !== 'whatwrong') acts.push({ id: 'log', label: 'Last log' });
    if (isReadOnly) {
      acts.push({ id: 'edit', label: 'Settings' });
    } else {
      acts.push({ id: 'edit', label: 'Edit' });
      if (job.enabled) acts.push({ id: 'pause', label: 'Pause' });
      else if (main !== 'resume') acts.push({ id: 'resume', label: 'Resume' });
    }
    if (main !== 'history') acts.push({ id: 'history', label: 'History' });
    if (!isReadOnly && job.kind === 'backup.restic') acts.push({ id: 'restore', label: 'Restore' });
    if (!isReadOnly && job.kind === 'backup.restic' && !repoUsage[job.id]?.measuring) acts.push({ id: 'measure', label: 'Measure now' });
    if (!isReadOnly) acts.push({ id: 'delete', label: 'Delete', danger: true });
    return acts;
  }

  // The size and cost of the repositories of opened backup jobs, by job ID;
  // read again whenever the jobs are.
  let repoUsage = $state<Record<string, RepoUsage | undefined>>({});

  async function loadUsage(id: string) {
    const res = await api.GET('/api/v1/jobs/{id}/usage', { params: { path: { id } } }).catch(requestError);
    if (res.data) repoUsage[id] = res.data;
  }

  $effect(() => {
    for (const j of jobs) if (j.kind === 'backup.restic' && openJobs[j.id]) untrack(() => void loadUsage(j.id));
  });

  async function measureRepo(job: Job) {
    openJobs[job.id] = true;
    const res = await api.POST('/api/v1/jobs/{id}/usage/measure', { params: { path: { id: job.id } } }).catch(requestError);
    if (res.error) toast.err(apiErr(res.error));
    else repoUsage[job.id] = res.data;
  }

  function growth(u: RepoUsage | undefined) {
    const t1 = Math.floor(now / 1000);
    const points = usagePoints({ bytes: growthReadings(u), sizeBytes: 0, bucket: GROWTH_RANGE.bucket, since: t1 - GROWTH_RANGE.seconds, now: t1 });
    if (points.length < 2) return null;
    return { points, t0: points[0].from, t1, now: t1, bucket: GROWTH_RANGE.bucket, words: usageWords(points, 0, null, GROWTH_RANGE, t1, fmtDecimal) };
  }

  function doJobAction(id: string, job: Job, run: JobRun | undefined) {
    switch (id) {
      case 'run': void trigger(job); break;
      case 'stop': void cancelJob(job); break;
      case 'resume': void resumeJob(job); break;
      case 'pause': void pauseJob(job); break;
      case 'whatwrong':
      case 'log': if (run) viewLog(run); break;
      case 'edit': void openEditJob(job); break;
      case 'history': openJobHistory(job); break;
      case 'restore': openRestore(job); break;
      case 'measure': void measureRepo(job); break;
      case 'delete': void deleteJob(job); break;
    }
  }

  async function takeSnap(e: SubmitEvent) {
    e.preventDefault();
    if (!shares.some((s) => s.name === snapShare)) return;
    err = '';
    const res = await api.POST('/api/v1/shares/{name}/snapshots', {
      params: { path: { name: snapShare } },
      body: { snapName: newSnapName.trim() },
    }).catch(requestError);
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Snapshot of ${snapShare} taken.`);
      clearDirty('snapshot-create');
      snapFormOpen = false;
      newSnapName = defaultManualSnapName();
      await Promise.all([loadSnaps(), loadReadiness()]);
    }
  }

  async function closeSnapForm() {
    if (!(await confirmDiscard(['snapshot-create']))) return;
    clearDirty('snapshot-create');
    snapFormOpen = false;
  }

  async function deleteSnap(share: string, snap: string) {
    const ok = await confirmAction({
      title: `Delete this snapshot of ${share}?`,
      message: `"${snap}" is gone for good. The share's files now are not touched.`,
      confirmLabel: 'Delete',
      danger: true,
    });
    if (!ok) return;
    const res = await api.DELETE('/api/v1/shares/{name}/snapshots/{snap}', {
      params: { path: { name: share, snap } },
    }).catch(requestError);
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok('Snapshot deleted.');
      await Promise.all([loadSnaps(), loadReadiness()]);
    }
  }

  async function saveRemote(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    const name = crName.trim();
    const typed = (secret: boolean) =>
      Object.fromEntries(crFields.filter((f) => !!f.secret === secret && crValue(f).trim()).map((f) => [f.key, secret ? crValue(f) : crValue(f).trim()]));
    const res = await api.POST('/api/v1/cloud/remotes', {
      body: {
        remote: { name, provider: crProvider, options: typed(false), hasSecret: false },
        secrets: typed(true),
      },
    }).catch(requestError);
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Saved "${name}".`);
      clearDirty('cloud-remote');
      for (const f of crFields) if (f.secret) setCrValue(f, '');
      await load();
    }
  }

  async function deleteRemote(name: string) {
    const ok = await confirmAction({
      title: `Delete "${name}"?`,
      message: 'Its saved login goes too. Jobs that copy to it stop working. Files already in the cloud stay.',
      confirmLabel: 'Delete',
      danger: true,
    });
    if (!ok) return;
    const res = await api.DELETE('/api/v1/cloud/remotes/{name}', { params: { path: { name } } }).catch(requestError);
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Deleted "${name}".`);
      await load();
    }
  }

  function remoteUsers(name: string): string[] {
    return jobs
      .filter((j) => j.kind === 'mirror.rclone' && j.spec && typeof j.spec === 'object' && (j.spec as Record<string, unknown>).remoteName === name)
      .map((j) => j.name);
  }

  // Non-destructive SSE live refresh: silently refreshes jobs, runs, logs, shares, pools without clobbering forms.
  // A link from an alert or the bell names a job: scroll to its row once the jobs are in.
  $effect(() => {
    const r = uiState.reveal;
    if (!r || r.kind !== 'job' || subtab !== 'jobs' || !jobs.some((j) => j.id === r.name)) return;
    untrack(() => {
      uiState.reveal = null;
      void tick().then(() => focusJob(r.name));
    });
  });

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

{#snippet shareField(label: string)}
              <label class="field">{label}
                {#if shares.length === 0}
                  <input type="text" value="" placeholder="No shares" disabled />
                {:else}
                  <select
                    bind:value={jShare}
                    onchange={() => { if (jKind === 'mirror.rclone') jDestPath = jShare; }}
                    required
                  >
                    {#each shares as sh}
                      <option value={sh.name}>{sh.name}</option>
                    {/each}
                  </select>
                {/if}
              </label>
{/snippet}

{#snippet logPanel(run: JobRun)}
  <section class="inset stack" aria-label={`Log of ${run.jobName || run.jobId}`}>
    <div class="between">
      <div class="row log-head">
        <h3>Log</h3>
        <span class="badge state {runTone(run.status)}">{runWord(run.status)}</span>
        <span class="muted small">{whenWords(run.startedAt)}, {triggerWords(run.trigger).toLowerCase()}{run.status !== 'running' ? `, took ${tookWords(run.durationMs)}` : ''}</span>
      </div>
      <button class="btn sm" type="button" onclick={() => { selectedRun = null; }}>Close</button>
    </div>
    {#if run.summary}<p class="small line">{run.summary}</p>{/if}
    <RunLog {run} />
    <details class="reveal">
      <summary>Run details</summary>
      <ul class="facts small muted">
        <li>Type <code>{run.kind}</code></li>
        <li>Run <code>{run.id}</code></li>
      </ul>
    </details>
  </section>
{/snippet}

<div class="page-head head">
  <div class="title-line">
    <h1>Protection</h1>
    {#if subtab === 'jobs' && pagePill}<span class="badge state {pagePill.tone}">{pagePill.text}</span>{/if}
  </div>
  <div class="head-acts">
    {#if !isReadOnly && subtab === 'jobs' && !jobFormOpen}
      <button class="btn primary" type="button" onclick={openJobForm}>New job</button>
    {:else if !isReadOnly && subtab === 'snapshots' && !snapFormOpen && shares.length > 0}
      <button class="btn primary" type="button" onclick={() => (snapFormOpen = true)}>Take snapshot</button>
    {/if}
    <button class="btn" type="button" onclick={() => load(false)}>Refresh</button>
    <DocsLink section="protection" label="Protection" />
  </div>
</div>

<div class="subtabs">
  <button class="subtab {subtab === 'jobs' ? 'active' : ''}" onclick={() => selectSubtab('jobs')}>Jobs ({jobs.length})</button>
  <button class="subtab {subtab === 'snapshots' ? 'active' : ''}" onclick={() => selectSubtab('snapshots')}>Snapshots{snapCount === null ? '' : ` (${snapCount})`}</button>
  <button class="subtab {subtab === 'cloud' ? 'active' : ''}" onclick={() => selectSubtab('cloud')}>Cloud storage ({remotes.length})</button>
</div>

{#if err}<div class="notice bad" role="alert">{err}</div>{/if}

{#if subtab === 'jobs'}
  <div class="stack">
    {#if jobFormOpen && !isReadOnly}
      <!-- svelte-ignore a11y_no_static_element_interactions -->
      <div
        class="modal-backdrop"
        role="presentation"
        onclick={(e) => { if (e.target === e.currentTarget) void closeJobForm(); }}
        onkeydown={(e) => { if (e.key === 'Escape' && !uiState.confirm) { e.stopPropagation(); void closeJobForm(); } }}
      >
      <div class="modal-card flow panel" role="dialog" aria-modal="true" aria-label="New job" tabindex="-1" bind:this={jobCard}>
      <form class="stack" onsubmit={submitOnce(createJob)} {@attach trackDirty({ id: 'job-create', label: 'the new job', onDiscard: () => { jobFormOpen = false; jKind = ''; jGoal = ''; } })}>
        <div class="flow-bar">
          {#if jStep > 1}
            <button class="flow-back" type="button" onclick={() => (jStep === 3 ? backToChoices() : (jGoal = ''))}>
              <svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M10 3 5 8l5 5" /></svg>
              Back
            </button>
          {:else}
            <span></span>
          {/if}
          <span class="flow-steps" role="img" aria-label="Step {jStep} of 3">
            {#each [1, 2, 3] as n}<span class={{ done: n <= jStep }}></span>{/each}
          </span>
          <button class="flow-close" type="button" aria-label="Close" onclick={closeJobForm}>
            <svg viewBox="0 0 16 16" width="14" height="14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true"><path d="m3.5 3.5 9 9m0-9-9 9" /></svg>
          </button>
        </div>
        <h2 id="job-flow-title" class="flow-title" aria-live="polite">
          {jStep === 1 ? 'New job' : jStep === 2 ? JOB_GOALS.find((g) => g.goal === jGoal)?.label : jChoice?.label}
        </h2>

        {#if jStep === 1}
          <div role="group" aria-labelledby="job-flow-title">
            <div class="goals">
              {#each JOB_GOALS as g (g.goal)}
                <button type="button" class="pick" onclick={() => (jGoal = g.goal)}>
                  <span class="pick-name">{g.label}</span>
                </button>
              {/each}
            </div>
          </div>
        {:else if jStep === 2 && jGoal}
          <div role="group" aria-labelledby="job-flow-title">
            <div class="ways">
              {#each choicesFor(jGoal) as c (c.kind)}
                <button type="button" class="pick" onclick={() => pickKind(c.kind)}>
                  <span class="pick-name">{c.label}</span>
                </button>
              {/each}
            </div>
          </div>
        {/if}

        {#if jKind}
          <div class="well stack fields">
            {#if jKind === 'maint.snapraid.sync'}
              {#if snapraidPools.length > 0}<p class="small">Pool: {snapraidPools.map((p) => p.name).join(', ')}</p>{/if}
            {:else if jKind === 'maint.scrub'}
              <div>
                <span class="field-title">Pool</span>
                <div class="choices">
                  {#each scrubbablePools as p (p.kind + p.name)}
                    {const v = $derived(`${p.kind}::${p.name}`)}
                    <label class={['choice', { picked: jPoolChoice === v }]}>
                      <input type="radio" name="job-pool" checked={jPoolChoice === v} onchange={() => applyPoolChoice(v)} />
                      <span class="choice-text"><span>{p.name}</span><span class="muted small">{p.kind.toUpperCase()}{p.mountpoint ? `, ${p.mountpoint}` : ''}</span></span>
                    </label>
                  {/each}
                  <label class={['choice', { picked: scrubbablePools.length === 0 || jPoolChoice === '__custom__' }]}>
                    <input type="radio" name="job-pool" checked={scrubbablePools.length === 0 || jPoolChoice === '__custom__'} onchange={() => applyPoolChoice('__custom__')} />
                    <span>Another pool</span>
                  </label>
                </div>
              </div>
              {#if scrubbablePools.length === 0 || jPoolChoice === '__custom__'}
                <div class="grid-2">
                  <label class="field">Pool type
                    <select bind:value={jPoolKind}>
                      <option value="zfs">ZFS</option>
                      <option value="btrfs">Btrfs</option>
                      <option value="mdadm">mdadm</option>
                      <option value="snapraid">SnapRAID</option>
                    </select>
                  </label>
                  <label class="field">Pool name
                    <input type="text" bind:value={jPoolName} placeholder="tank" required />
                  </label>
                </div>
                {#if jPoolKind === 'btrfs'}
                  <label class="field">Folder it is mounted on
                    <input type="text" bind:value={jPoolMountpoint} placeholder="/mnt/pool" />
                  </label>
                {/if}
              {/if}
            {:else if jKind === 'placement.move'}
              <FolderRulePicker rules={folderRules} bind:value={jRuleId} />
              <details class="reveal">
                <summary>{jMinAgeHours > 0 ? `Only files unchanged for ${jMinAgeHours} hours` : 'Every finished file'}</summary>
                <label class="field narrow">Only move files unchanged for (hours)
                  <input type="number" bind:value={jMinAgeHours} min="0" max="87600" step="1" />
                </label>
              </details>
              <label class="tick">
                <input type="checkbox" bind:checked={jCloseFolder} />
                <span>Close the folder while files move<br /><span class="muted small">Disconnects its users for a few minutes.</span></span>
              </label>
              {#if jCloseFolder && moveFolderHasNfs(shares, folderRules, jRuleId)}
                <label class="tick">
                  <input type="checkbox" bind:checked={jStopNfsV3} />
                  <span>Also stop its NFS export meanwhile</span>
                </label>
              {/if}
            {:else if jKind !== 'backup.verify' && jKind !== 'backup.watch' && jKind !== 'backup.pull.ssh'}
              {@render shareField('Share')}
            {/if}

            {#if jKind === 'snap.create'}
              <details class="reveal">
                <summary>Keep {jSnapKeep}, names start with “{jSnapPrefix}”</summary>
                <div class="grid-2">
                  <label class="field">Snapshots to keep<input type="number" bind:value={jSnapKeep} min="0" /></label>
                  <label class="field">Names start with<input type="text" bind:value={jSnapPrefix} placeholder="auto" /></label>
                </div>
              </details>
            {:else if jKind === 'recycle.prune'}
              <label class="field narrow">Delete files deleted more than (days) ago
                <input type="number" bind:value={jPruneDays} min="1" required />
              </label>
            {:else if jKind === 'backup.restic'}
              <label class="field">Where the backup goes
                <input type="text" bind:value={jBackupRepo} placeholder="s3:https://... or /mnt/backup-repo" required />
              </label>
              {#if jShareSize}<p class="small flat">{jShare}: {jShareSize}</p>{/if}
              <label class="field">Backup password (saved encrypted)
                <input type="password" bind:value={jBackupPassword} placeholder={jPasswordSaved ? 'Saved' : ''} autocomplete="new-password" />
              </label>
              <BackupProgram bind:value={jProgram} name="job-program" onpick={() => { jProgramPicked = true; }} />
              {const excludeCount = $derived(jExcludeText.split('\n').filter((l) => l.trim()).length)}
              <details class="reveal">
                <summary>Keep {keepWords(jKeepDaily, jKeepWeekly, jKeepMonthly)}{excludeCount ? `, ${excludeCount} excluded` : ''}</summary>
                <div class="stack sub">
                  <div class="trio">
                    <label class="field">Daily<input type="number" bind:value={jKeepDaily} min="0" /></label>
                    <label class="field">Weekly<input type="number" bind:value={jKeepWeekly} min="0" /></label>
                    <label class="field">Monthly<input type="number" bind:value={jKeepMonthly} min="0" /></label>
                  </div>
                  <div>
                    <span class="field-title">Prune</span>
                    <div class="choices short">
                      <label class={['choice', { picked: jPruneEvery === '' }]}>
                        <input type="radio" name="job-prune" value="" bind:group={jPruneEvery} />
                        <span>After every backup</span>
                      </label>
                      <label class={['choice', { picked: jPruneEvery === 'week' }]}>
                        <input type="radio" name="job-prune" value="week" bind:group={jPruneEvery} />
                        <span>Weekly</span>
                      </label>
                    </div>
                  </div>
                  <label class="field">Exclude (one pattern per line)
                    <textarea rows="2" bind:value={jExcludeText} placeholder={'*.tmp\n/srv/media/cache'} spellcheck="false"></textarea>
                  </label>
                </div>
              </details>
            {:else if jKind === 'backup.verify'}
              <label class="field">Backup to check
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
              <BackupProgram bind:value={jProgram} name="job-program" onpick={() => { jProgramPicked = true; }} />
              <label class="tick">
                <input type="checkbox" bind:checked={jVerifyRandomFile} />
                <span>Test-restore a random file and compare its checksum</span>
              </label>
              <details class="reveal">
                <summary>Password, if it is not saved yet</summary>
                <label class="field">Backup password
                  <input type="password" bind:value={jBackupPassword} placeholder={jPasswordSaved ? 'Saved' : ''} autocomplete="new-password" />
                </label>
              </details>
              <details class="reveal">
                <summary>Check settings</summary>
                <div class="stack sub">
                  <div class="grid-2">
                    <label class="field">Also read this much data
                      <input type="text" bind:value={jVerifyReadDataSubset} placeholder="5% or 500M" />
                    </label>
                    {#if jVerifyRandomFile}
                      <label class="field">Largest test file (MB)
                        <input type="number" bind:value={jVerifyMaxSampleMB} min="1" />
                      </label>
                    {/if}
                  </div>
                  <label class="field">Ping this address when done
                    <input type="text" bind:value={jVerifyPingUrl} placeholder="https://hc-ping.com/..." />
                  </label>
                </div>
              </details>
            {:else if jKind === 'backup.watch'}
              <div>
                <span class="field-title">Backup tool</span>
                <div class="choices">
                  {#each [['restic', 'Restic'], ['borg', 'BorgBackup'], ['kopia', 'Kopia'], ['pbs', 'Proxmox Backup Server']] as [v, l] (v)}
                    <label class={['choice', { picked: jWatchTool === v }]}>
                      <input type="radio" name="job-watch-tool" value={v} bind:group={jWatchTool} />
                      <span>{l}</span>
                    </label>
                  {/each}
                </div>
              </div>
              <label class="field">Where the backup is
                <input type="text" bind:value={jWatchRepo} placeholder="s3:https://..., ssh://..., or /mnt/backup-repo" required />
              </label>
              <label class="field">Folders in the backup (one per line)
                <textarea rows="3" bind:value={jWatchPaths} placeholder={'/srv/media\n/srv/photos'} spellcheck="false"></textarea>
              </label>
              <label class="field narrow">Warn when older than (hours)
                <input type="number" bind:value={jWatchMaxAgeHours} min="1" required />
              </label>
              <details class="reveal">
                <summary>Repository password</summary>
                <label class="field">Password (optional, saved encrypted)
                  <input type="password" bind:value={jWatchSecret} autocomplete="new-password" />
                </label>
              </details>
            {:else if jKind === 'mirror.rclone'}
              <label class="field">Cloud storage
                {#if remotes.length === 0}
                  <input type="text" value="" placeholder="No cloud storage" disabled />
                {:else}
                  <select bind:value={jRemoteName} required>
                    {#each remotes as r}
                      <option value={r.name}>{r.name} ({providerWords(r.provider)})</option>
                    {/each}
                  </select>
                {/if}
              </label>
              <div class="choices">
                <label class={['choice', { picked: jMirrorMode === 'copy' }]}>
                  <input type="radio" name="job-mirror-mode" value="copy" bind:group={jMirrorMode} />
                  <span>Copy</span>
                </label>
                <label class={['choice', { picked: jMirrorMode === 'sync' }]}>
                  <input type="radio" name="job-mirror-mode" value="sync" bind:group={jMirrorMode} />
                  <span class="choice-text"><span>Mirror</span><span class="muted small">Also deletes what is gone here</span></span>
                </label>
              </div>
              {#if jMirrorMode === 'sync'}
                <label class="field narrow">Most deletions per run (0 stops all)
                  <input type="number" bind:value={jMaxDelete} min="0" required />
                </label>
              {/if}
              <details class="reveal">
                <summary>Folder in the cloud, {jDestPath || jShare}</summary>
                <div class="stack sub">
                  <label class="field">Folder in the cloud
                    <input type="text" bind:value={jDestPath} placeholder={jShare || 'backups'} required />
                  </label>
                  <label class="tick"><input type="checkbox" bind:checked={jDryRun} /><span>Practice run only, write nothing</span></label>
                </div>
              </details>
            {:else if jKind === 'repl.send'}
              <label class="field">Send to (pool or dataset)
                <input type="text" bind:value={jReplTarget} placeholder="backup-pool/media" required />
              </label>
              <details class="reveal">
                <summary>Another machine, {jReplKeepOnCopy} snapshots kept there</summary>
                <div class="grid-2">
                  <label class="field">SSH host
                    <input type="text" bind:value={jReplSshHost} placeholder="root@nas2.local" />
                  </label>
                  <label class="field">Snapshots to keep on the copy
                    <input type="number" bind:value={jReplKeepOnCopy} min="1" max="1000" required />
                  </label>
                </div>
              </details>
            {:else if jKind === 'backup.pull.ssh'}
              <div class="grid-2">
                <label class="field">Machine (user@host)
                  <input type="text" bind:value={jPullHost} placeholder="backup@nas.local" autocomplete="off" spellcheck="false" required />
                </label>
                <label class="field">Folder on it
                  <input type="text" bind:value={jPullRemotePath} placeholder="/srv/data" spellcheck="false" required />
                </label>
              </div>
              <div class="grid-2">
                {@render shareField('Into share')}
                <label class="field">Folder inside the share
                  <input type="text" bind:value={jPullSubdir} placeholder="nas-backup" spellcheck="false" />
                </label>
              </div>
              {#if pullDestPreview}<span class="muted small">Files land in <span class="path">{pullDestPreview}</span></span>{/if}
              <details class="reveal">
                <summary>Port, speed limit, skipped files, deletions</summary>
                <div class="stack sub">
                  <div class="grid-2">
                    <label class="field">SSH port
                      <input type="number" bind:value={jPullPort} min="1" max="65535" required />
                    </label>
                    <label class="field">Speed limit (KB/s, 0 = none)
                      <input type="number" bind:value={jPullBwKbps} min="0" />
                    </label>
                  </div>
                  <label class="field">Skip these (one pattern per line)
                    <textarea rows="2" bind:value={jPullExcludes} placeholder={'*.tmp\n.cache/'} spellcheck="false"></textarea>
                  </label>
                  <label class="tick">
                    <input type="checkbox" bind:checked={jPullDelete} />
                    <span>Delete files here that were deleted there</span>
                  </label>
                </div>
              </details>
              <details class="reveal">
                <summary>SSH private key</summary>
                <label class="field">Private key (optional, saved encrypted)
                  <textarea
                    rows="3"
                    bind:value={jPullKey}
                    placeholder="-----BEGIN OPENSSH PRIVATE KEY-----"
                    autocomplete="off"
                    spellcheck="false"
                  ></textarea>
                </label>
              </details>
              <div class="stack sub">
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
                    <span class="muted small">Trust a key only if it matches <code>ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub</code> on that machine.</span>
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
                      {#if !pullTestResult.ok && /host key/i.test(pullTestResult.detail)}
                        <div class="small">Scan and trust the host key, then test again.</div>
                      {/if}
                    </div>
                  {/if}
                {/if}
              </div>
            {/if}
          </div>

          <div>
            <span class="field-title">When</span>
            <div class="choices short">
              {#each SCHEDULE_CHOICES as c (c.value)}
                <label class={['choice', { picked: jSchedPick === c.value }]}>
                  <input type="radio" name="job-schedule" value={c.value} bind:group={jSchedPick} onchange={() => { jSchedTouched = true; }} />
                  <span>{c.label}</span>
                </label>
              {/each}
            </div>
          </div>
          {#if jSchedPick === 'custom'}
            <label class="field">Cron schedule
              <input type="text" bind:value={jScheduleCustom} placeholder="30 2 * * *" spellcheck="false" />
            </label>
          {/if}

          <label class="field">Name
            <input
              type="text"
              bind:value={jName}
              oninput={() => { jNameCustom = true; }}
              required
            />
          </label>

          {#if jobFormErr}<div class="notice bad" role="alert">{jobFormErr}</div>{/if}
          <div class="row">
            <button class="btn primary" type="submit">Create job</button>
            <button class="btn" type="button" onclick={closeJobForm}>Cancel</button>
          </div>
        {/if}
      </form>
      </div>
      </div>
    {/if}

    {#if orphanRun}
      <div class="card">{@render logPanel(orphanRun)}</div>
    {/if}

    {#if jobsLoaded && (groups?.length || (readinessFailed && shares.length > 0))}
      <ShareProtection
        bind:this={shareList}
        bind:open={openGroups}
        {groups}
        {jobs}
        {shares}
        {now}
        readOnly={isReadOnly}
        isRunning={isJobRunning}
        onBackUp={(share) => openJobFormFor('backup.restic', onlyRepo(jobs), share)}
        onAddCheck={(repo) => openJobFormFor('backup.verify', repo)}
        onCheck={runChecks}
        onShowJob={(job) => focusJob(job.id)}
        onRestore={showRestore}
        onNoBackup={markNoBackup}
      />
    {/if}

    {#if jobs.length === 0}
      <p class="muted">No jobs.</p>
    {/if}

    {#each GROUPS as g (g.id)}
      {const list = $derived(jobs.filter((j) => jobGroup(j.kind) === g.id))}
      {#if list.length > 0}
        <section class="stack group" aria-label={g.title}>
          <h2>{g.title}</h2>
          <ul class="rows job-rows">
            {#each list as j (j.id)}
              {const activeRun = $derived(activeRunForJob(j))}
              {const running = $derived(Boolean(activeRun))}
              {const displayRun = $derived(activeRun || j.lastRun)}
              {const pill = $derived(lastRunPill(displayRun, now))}
              {const main = $derived(mainAction(j, displayRun, running))}
              {const urgent = $derived(main === 'whatwrong' || main === 'resume')}
              {const logOpen = $derived(selectedRun?.jobId === j.id)}
              {const factsOpen = $derived(Boolean(openJobs[j.id]))}
              {const open = $derived(factsOpen || editingJobId === j.id || historyJobId === j.id || (restoreJobId === j.id && !isReadOnly) || logOpen)}
              <li class={['row', { open }]} data-job={j.id} tabindex="-1">
                <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions (the toggle button is the keyboard way in) -->
                <div class={['row-line', { urgent }]} onclick={(e) => jobLineClick(e, j.id)}>
                  <button class="row-toggle" type="button" aria-expanded={factsOpen} aria-controls="job-{j.id}-facts" aria-label="Details of {j.name}" onclick={() => toggleJob(j.id)}>
                    <ChevronRight size={16} strokeWidth={1.75} aria-hidden="true" />
                  </button>
                  <div class="job-what">
                    <span class="row-title">{j.name}</span>
                    <span class="muted small">{jobWhat(j.kind, j.spec, shares, folderRules)}</span>
                  </div>
                  <span class="job-when small">{scheduleWords(j.schedule)}</span>
                  <span class="pills">
                    {#if !j.enabled}<span class="badge state hold">Paused</span>{/if}
                    <span class="badge state {pill.tone}">{pill.text}</span>
                  </span>
                  <div class="row-end">
                    <button
                      class={['btn sm', { primary: urgent }]}
                      type="button"
                      disabled={starting[j.id] || (main === 'resume' && togglingJobId === j.id)}
                      onclick={() => doJobAction(main, j, displayRun)}
                    >
                      {main === 'resume' && togglingJobId === j.id ? 'Resuming…' : MAIN_LABEL[main]}
                    </button>
                    <MoreMenu
                      sm
                      actions={jobMenu(j, displayRun, running, main)}
                      disabled={togglingJobId === j.id}
                      onPick={(id) => doJobAction(id, j, displayRun)}
                    />
                  </div>
                </div>
                {#if open}
                  <div class="row-detail">
                    {#if factsOpen}
                      {const usage = $derived(j.kind === 'backup.restic' ? repoUsage[j.id] : undefined)}
                      {const grown = $derived(growth(usage))}
                      <dl class="kv" id="job-{j.id}-facts">
                        {#each withUsage(jobFacts(j.kind, j.spec, shares), usageFacts(usage, j.id, (t) => ago(t, now))) as fact (fact.label)}
                          <dt>{fact.label}</dt>
                          <dd>{#each fact.values as value, i (i)}<div>{#if fact.code}<code>{value}</code>{:else}{value}{/if}</div>{/each}</dd>
                        {/each}
                        <dt>Type</dt><dd><code>{j.kind}</code></dd>
                        <dt>ID</dt><dd><code>{j.id}</code></dd>
                        <dt>Schedule</dt><dd><code>{j.schedule || 'none'}</code></dd>
                        {#if displayRun?.summary}<dt>Last run</dt><dd>{displayRun.summary}</dd>{/if}
                        {#if grown}
                          <dt>Growth</dt>
                          <dd class="growth"><UsageChart {...grown} size={0} decimal joined verb="stored" label="Bytes stored in the repository of {j.name}" /></dd>
                        {/if}
                      </dl>
                      {#if usage?.error && !usage.measuring}
                        <div class="notice bad">The repository could not be measured: {usage.error}</div>
                      {/if}
                    {/if}
                    {#if editingJobId === j.id}
                      <JobEditPanel
                        job={j}
                        {shares}
                        {pools}
                        {remotes}
                        {folderRules}
                        {repoSuggestions}
                        running={running}
                        readOnly={isReadOnly}
                        onSaved={onJobSaved}
                        onClose={async () => { if (await confirmDiscard(['job-edit'])) editingJobId = ''; }}
                      />
                    {/if}
                    {#if restoreJobId === j.id && !isReadOnly}
                      <BackupRestore
                        job={j}
                        {shares}
                        onStarted={(run) => { if (restoreJobId === j.id) restoreJobId = ''; selectedRun = run; void load(true); }}
                        onClose={() => { restoreJobId = ''; }}
                      />
                    {/if}
                    {#if historyJobId === j.id}
                      <JobRunHistory job={j} {liveTick} onClose={() => { historyJobId = ''; }} />
                    {/if}
                    {#if logOpen && selectedRun}
                      {@render logPanel(selectedRun)}
                    {/if}
                  </div>
                {/if}
              </li>
            {/each}
          </ul>
        </section>
      {/if}
    {/each}

    {#if runs.length > 0}
      <section class="card stack" aria-label="Recent runs">
        <h2>Recent runs</h2>
        <div class="table-wrap">
          <table class="cards">
            <thead><tr><th>Job</th><th>Result</th><th>Took</th><th></th></tr></thead>
            <tbody>
              {#each runs as r (r.id)}
                <tr>
                  <td>
                    <strong>{r.jobName || r.jobId}</strong>
                    <div class="muted small">{whenWords(r.startedAt)}</div>
                  </td>
                  <td data-label="Result"><span class="badge state {runTone(r.status)}">{runWord(r.status)}</span></td>
                  <td data-label="Took">{r.status === 'running' ? '…' : tookWords(r.durationMs)}</td>
                  <td class="actions">
                    <button
                      class="btn sm"
                      type="button"
                      aria-expanded={recentLogId === r.id}
                      onclick={() => (recentLogId = recentLogId === r.id ? '' : r.id)}
                    >
                      {recentLogId === r.id ? 'Hide log' : 'Show log'}
                    </button>
                  </td>
                </tr>
                {#if recentLogId === r.id}
                  <tr class="log-row"><td colspan="4"><RunLog run={r} /></td></tr>
                {/if}
              {/each}
            </tbody>
          </table>
        </div>
      </section>
    {/if}
  </div>
{:else if subtab === 'snapshots'}
  <div class="stack">
    {#if snapFormOpen && !isReadOnly}
      <form class="card stack panel" onsubmit={submitOnce(takeSnap)} {@attach trackDirty({ id: 'snapshot-create', label: 'the new snapshot', onDiscard: () => { snapFormOpen = false; } })}>
        <div class="between">
          <h2>Take a snapshot</h2>
          <button class="btn sm" type="button" onclick={closeSnapForm}>Close</button>
        </div>
        <label class="field narrow-wide">Share
          <select bind:value={snapShare} required>
            {#each shares as sh}<option value={sh.name}>{sh.name}</option>{/each}
          </select>
        </label>
        <details class="reveal">
          <summary>Name, {newSnapName}</summary>
          <label class="field">Snapshot name<input type="text" bind:value={newSnapName} required /></label>
        </details>
        <div class="row">
          <button class="btn primary" type="submit" disabled={!shares.some((s) => s.name === snapShare)}>Take snapshot</button>
          <button class="btn" type="button" onclick={closeSnapForm}>Cancel</button>
        </div>
      </form>
    {/if}

    {#if shares.length === 0}
      <p class="muted">No shares.</p>
    {:else if snapsLoading}
      <p class="muted" role="status">Loading…</p>
    {:else if Object.values(snapsByShare).every((list) => list.length === 0)}
      <p class="muted">No snapshots.</p>
    {:else}
      {#each shares as sh (sh.name)}
        {const list = $derived(snapsByShare[sh.name] ?? [])}
        <section class="stack group" aria-label={`Snapshots of ${sh.name}`}>
          <div class="between">
            <h2>{sh.name}</h2>
            {#if list.length === 0}<span class="muted small">None</span>{/if}
          </div>

          {#if browseShare === sh.name && browseSnap}
            {const browsing = $derived(list.find((x) => x.name === browseSnap))}
            <section class="card stack panel" aria-label="Files in the snapshot">
              <div class="between">
                <h2>Files from {browsing ? whenWords(browsing.createdAt) : browseSnap}</h2>
                <div class="row">
                  <button class="btn sm" type="button" onclick={() => loadSnapFiles(browseSnap, browsePath)} disabled={browseLoading}>Refresh</button>
                  <button class="btn sm" type="button" onclick={closeBrowser}>Close</button>
                </div>
              </div>

              <nav class="row crumbs" aria-label="Folder in the snapshot">
                <button
                  type="button"
                  class="chip-btn {browsePath === '' ? 'active' : ''}"
                  onclick={() => loadSnapFiles(browseSnap, '')}
                  disabled={browseLoading}
                >
                  {sh.name}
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
              </nav>

              {#if !isReadOnly}
                <label class="field">Restore into
                  <input
                    type="text"
                    list="snap-restore-dest-suggestions"
                    bind:value={snapRestoreDest}
                    placeholder="A new folder beside the original"
                    disabled={!!snapRestoringPath}
                  />
                  <datalist id="snap-restore-dest-suggestions">
                    {#each shares as s2}
                      <option value={s2.path}>{s2.name}</option>
                    {/each}
                  </datalist>
                </label>
              {/if}

              {#if browseErr}<div class="notice bad">{browseErr}</div>{/if}
              {#if snapRestoreResult}<div class="notice ok">{snapRestoreResult}</div>{/if}

              {#if browseLoading}
                <p class="muted" role="status">Loading…</p>
              {:else if browseFiles.length === 0}
                <p class="muted">This folder is empty.</p>
              {:else}
                <div class="table-wrap">
                  <table class="cards">
                    <thead><tr><th>Name</th><th>Size</th><th>Modified</th><th></th></tr></thead>
                    <tbody>
                      {#each browseFiles as f}
                        <tr>
                          <td>
                            {#if f.isDir}
                              <button type="button" class="btn sm" onclick={() => loadSnapFiles(browseSnap, f.path)}>{f.name}/</button>
                            {:else}
                              <strong class="name">{f.name}</strong>
                            {/if}
                          </td>
                          <td data-label="Size">{f.isDir ? '—' : fmtBytes(f.sizeBytes)}</td>
                          <td data-label="Modified" class="muted small">{f.modTime ? whenWords(f.modTime) : '—'}</td>
                          <td class="actions">
                            {#if !isReadOnly}
                              <button
                                class="btn primary sm"
                                type="button"
                                disabled={!!snapRestoringPath}
                                onclick={() => restoreFromSnapshot(f)}
                              >
                                {snapRestoringPath === f.path ? 'Restoring…' : 'Restore'}
                              </button>
                            {/if}
                          </td>
                        </tr>
                      {/each}
                    </tbody>
                  </table>
                </div>
              {/if}
            </section>
          {/if}

          {#if list.length > 0}
            <ul class="cards-grid">
              {#each list as sn (sn.name)}
                <li class="card" data-snapshot={sn.name}>
                  <div class="card-top">
                    <div class="title-block">
                      <span class="card-title">{whenWords(sn.createdAt)}</span>
                      <span class="muted small">{ago(sn.createdAt, now)}</span>
                    </div>
                    <span class="pills"><span class="badge">Uses {fmtBytes(sn.usedBytes)}</span></span>
                  </div>
                  <details class="reveal">
                    <summary>Details</summary>
                    <ul class="facts small muted">
                      <li>Name <code>{sn.name}</code></li>
                      <li>Kept by <code>{sn.backend}</code></li>
                    </ul>
                  </details>
                  <div class="card-acts">
                    <button class="btn primary" type="button" onclick={() => openSnapshotBrowser(sh.name, sn.name)}>Browse files</button>
                    {#if !isReadOnly}
                      <MoreMenu
                        actions={[{ id: 'delete', label: 'Delete', danger: true }]}
                        onPick={() => deleteSnap(sh.name, sn.name)}
                      />
                    {/if}
                  </div>
                </li>
              {/each}
            </ul>
          {/if}
        </section>
      {/each}
    {/if}
  </div>
{:else if subtab === 'cloud'}
  <div class="stack">
    {#if remotes.length === 0}
      <p class="muted">No cloud storage.</p>
    {:else}
      <ul class="cards-grid">
        {#each remotes as r (r.name)}
          {const users = $derived(remoteUsers(r.name))}
          <li class="card" data-remote={r.name}>
            <div class="card-top">
              <span class="card-title">{r.name}</span>
              <span class="pills">
                <span class="badge">{providerWords(r.provider)}</span>
                <span class="badge state {r.hasSecret ? 'on' : 'hold'}">{r.hasSecret ? 'Key saved' : 'No key'}</span>
              </span>
            </div>
            {#if r.endpoint || r.bucket}
              <div class="well">
                <span class="well-name">Address</span>
                <span class="path">{r.endpoint || r.bucket}</span>
              </div>
            {/if}
            {#if users.length > 0}<p class="muted small line">Used by {users.join(', ')}</p>{/if}
            {#if !isReadOnly}
              <div class="card-acts">
                <MoreMenu
                  actions={[{ id: 'delete', label: 'Delete', danger: true }]}
                  onPick={() => deleteRemote(r.name)}
                />
              </div>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}

    {#if !isReadOnly}
      <form class="card stack" onsubmit={submitOnce(saveRemote)} {@attach trackDirty({ id: 'cloud-remote', label: 'the new cloud remote' })}>
        <h2>Add cloud storage</h2>
        <div>
          <span class="field-title">Provider</span>
          <div class="choices short">
            {#each PROVIDERS as p (p.value)}
              <label class={['choice', { picked: crProvider === p.value }]}>
                <input type="radio" name="cloud-provider" value={p.value} bind:group={crProvider} />
                <span>{p.label}</span>
              </label>
            {/each}
          </div>
        </div>
        <div class="grid-2">
          <label class="field">Name<input type="text" bind:value={crName} required /></label>
          {#each crFields.filter((f) => !f.multiline) as f (crProvider + f.key)}
            <label class="field">{f.label}
              {#if f.choices}
                <select bind:value={() => crValue(f), (v) => setCrValue(f, v)}>
                  {#each f.choices as c (c)}<option value={c}>{choiceWords(c)}</option>{/each}
                </select>
              {:else if f.secret}
                <input type="password" bind:value={() => crValue(f), (v) => setCrValue(f, v)} required={f.required} autocomplete="new-password" />
              {:else}
                <input type="text" bind:value={() => crValue(f), (v) => setCrValue(f, v)} required={f.required} autocomplete="off" spellcheck="false" />
              {/if}
            </label>
          {/each}
        </div>
        {#each crFields.filter((f) => f.multiline) as f (crProvider + f.key)}
          <label class="field">{f.label}
            <textarea rows="3" bind:value={() => crValue(f), (v) => setCrValue(f, v)} autocomplete="off" spellcheck="false"></textarea>
          </label>
        {/each}
        {#if crProvider === 'sftp'}
          <HostKeys host={crByKey('host')} port={Number(crByKey('port')) || 22} />
        {/if}
        <div><button class="btn primary" type="submit">Save</button></div>
      </form>
    {/if}
  </div>
{/if}

<style>
  .head { margin-bottom: 12px; align-items: center; }
  .head h1 { margin: 0; }
  .head-acts { display: flex; gap: 8px; align-items: center; }
  h2 { margin: 0; }
  h3 { margin: 0; font-size: 14px; }
  p { margin: 0; }
  .notice { margin: 0 0 14px; }
  .stack .notice { margin: 0; }
  /* The chart takes the width of both columns, under its name. */
  .growth { grid-column: 1 / -1; }
  .line { overflow-wrap: anywhere; }
  .pills .badge { white-space: nowrap; }
  /* On a phone the state goes under the name, which leaves the buttons their place beside it. */
  .title-line { display: flex; align-items: center; flex-wrap: wrap; gap: 0 14px; flex: 1 1 96px; }
  .title-block { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
  /* Short labels: two to a row on a phone. */
  .choices.short { grid-template-columns: repeat(auto-fit, minmax(min(100%, 140px), 1fr)); }
  .choice-text { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
  .group { gap: 10px; }
  .group + :global(section) { margin-top: 8px; }
  .fields { gap: 12px; }
  .sub { gap: 10px; }
  .narrow { max-width: 300px; }
  .narrow-wide { max-width: 420px; }

  /* A job: name and what it does, when, how the last run went, what to do. */
  .job-rows { --row-cols: 20px minmax(0, 1.9fr) minmax(0, 1fr) 172px 206px; }
  .job-rows .row-line { padding-block: 9px; cursor: pointer; }
  .job-rows .pills { justify-content: flex-start; }
  .job-what { display: flex; flex-direction: column; gap: 1px; min-width: 0; overflow-wrap: anywhere; text-wrap: pretty; }
  .job-what .row-title { white-space: normal; }
  @media (max-width: 1220px) {
    /* No room for columns: name, state, what it does, when. */
    .job-rows .row-line { grid-template-columns: 20px minmax(0, 1fr) auto; gap: 3px 12px; }
    .job-rows .row-toggle { align-self: start; }
    .job-what { display: contents; }
    .job-rows :is(.row-title, .pills, .job-what > .small, .job-when) { grid-column: 2; }
    .job-rows .pills { grid-row: 2; }
    .job-what > .small { grid-row: 3; }
    .job-when { grid-row: 4; }
    .job-rows .row-end { grid-column: 3; grid-row: 1 / 5; }
  }
  @media (max-width: 640px) {
    .job-rows .job-what > .small { grid-column: 2 / -1; }
    .job-rows .row-end { grid-row: 4; }
    .job-rows .urgent .row-end { grid-column: 2 / -1; grid-row: 5; justify-content: flex-start; margin-top: 6px; }
  }
  .log-head { flex: 1 1 0; gap: 4px 8px; }
  .log-row td { padding-top: 0; }
  .crumbs { gap: 6px; font-size: 13px; }
  .name { word-break: break-all; }
  .hostkey-row { padding: 6px 0; border-top: 1px solid var(--border); }
  .hostkey-fp { font-family: var(--mono); font-size: 12px; word-break: break-all; }
  .facts code { overflow-wrap: anywhere; }
</style>
