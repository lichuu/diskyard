// Pure job edit helpers — zero runtime dependencies so Node unit tests can import directly.

import type { PoolLike } from './helpers';

export interface JobRecordLike {
  updatedAt?: string;
  id: string;
  name: string;
  kind: string;
  schedule: string;
  enabled: boolean;
  spec: unknown;
}

export interface ShareOptionLike {
  id?: string;
  name: string;
  path: string;
}

export interface RepoCredentialFieldLike {
  key: string;
  label: string;
  secret: boolean;
  set: boolean;
  value?: string;
  required?: boolean;
  multiline?: boolean;
  help?: string;
}

/** The program that reads or writes a restic-format backup. */
export type BackupProgram = 'restic' | 'rustic';

/** A job without an engine uses restic. */
export function jobProgram(spec: Record<string, unknown>): BackupProgram {
  return spec.engine === 'rustic' ? 'rustic' : 'restic';
}

/** Writes the program into an edited spec; a job that names none gets one only when it changes. */
function setProgram(spec: Record<string, unknown>, program: BackupProgram) {
  if (program !== jobProgram(spec)) spec.engine = program;
}

export interface JobEditorState {
  expectedUpdatedAt?: string;
  id: string;
  kind: string;
  name: string;
  schedule: string;
  enabled: boolean;
  originalSpec: Record<string, unknown>;
  hasStoredSecret: boolean;
  secret: string;
  clearSecret: boolean;

  // Common share target
  shareName: string;

  // snap.create (shareName & prefix immutable on edit)
  snapPrefix: string;
  snapKeepCount: number;

  // recycle.prune
  pruneOlderThanDays: number;

  // maint.scrub
  poolChoice: string;
  poolKind: string;
  poolName: string;
  poolMountpoint: string;

  // backup.restic, backup.verify
  backupProgram: BackupProgram;

  // backup.restic
  backupSourceMode: 'share' | 'paths';
  backupShareId: string;
  backupPathsText: string;
  backupRepo: string;
  keepDaily: number;
  keepWeekly: number;
  keepMonthly: number;
  // '' removes the data of forgotten backups after every run, 'week' once a week.
  pruneEvery: '' | 'week';
  backupExcludeText: string;
  // Also back up Diskyard's own database and key.
  backupSettings: boolean;
  // Run as root; one per line (see parseCommandLines, parseLvmLines).
  backupBeforeText: string;
  backupAfterText: string;
  backupLvmText: string;

  // backup.verify
  verifyReadDataSubset: string;
  verifyRandomFile: boolean;
  verifyMaxSampleMB: number;
  verifyPingUrl: string;

  // backup.watch
  watchTool: 'restic' | 'borg' | 'kopia' | 'pbs';
  watchRepo: string;
  watchMaxAgeHours: number;
  watchHost: string;
  watchNamespace: string;
  watchBackupId: string;
  // Folders on this machine the watched backup holds, one per line.
  watchPathsText: string;

  // mirror.rclone
  remoteName: string;
  destPath: string;
  mirrorMode: 'copy' | 'sync';
  maxDelete: number;
  dryRun: boolean;

  // repl.send
  replTarget: string;
  replSshHost: string;
  replKeepOnCopy: number;

  // backup.pull.ssh
  pullSshHost: string;
  pullPort: number;
  pullRemotePath: string;
  pullDestMode: 'share' | 'custom';
  pullDestSubdir: string;
  pullDestPath: string;
  pullExcludes: string;
  pullBandwidthKbps: number;
  pullDelete: boolean;

  // placement.move
  placementRuleId: string;
  placementMinAgeHours: number;
  placementCloseFolder: boolean;
  placementStopNfsV3: boolean;

  // Repository storage credentials (key -> newly typed value; blank keeps stored)
  repoCredValues: Record<string, string>;
  repoCredClear: Record<string, boolean>;

  // Any kind: report each run to an uptime monitor: gatus or healthchecks,
  // or a type a newer server knows; '' sends none.
  reportType: string;
  reportUrl: string;
  reportHasToken: boolean;
  // Newly typed token; blank keeps the stored one.
  reportToken: string;
}

export interface JobUpdatePayload {
  expectedUpdatedAt?: string;
  name: string;
  kind: string;
  schedule: string;
  enabled: boolean;
  spec: Record<string, unknown>;
  secret?: string;
  clearSecret?: boolean;
  repoCredentials?: Record<string, string>;
  clearRepoCredentials?: string[];
  reportToken?: string;
}

export type JobUpdateBuildResult =
  | { ok: true; body: JobUpdatePayload; runChange: boolean }
  | { ok: false; error: string };

/** Safely coerce a job's spec into a shallow-cloned plain object. */
export function asSpecObject(spec: unknown): Record<string, unknown> {
  if (typeof spec === 'string') {
    try {
      const parsed = JSON.parse(spec);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        return { ...(parsed as Record<string, unknown>) };
      }
    } catch {
      return {};
    }
    return {};
  }
  if (spec && typeof spec === 'object' && !Array.isArray(spec)) {
    return { ...(spec as Record<string, unknown>) };
  }
  return {};
}

function specStr(spec: Record<string, unknown>, key: string): string {
  const v = spec[key];
  return typeof v === 'string' ? v : '';
}

function specNum(spec: Record<string, unknown>, key: string, fallback: number): number {
  const v = spec[key];
  if (typeof v === 'number' && Number.isFinite(v)) return v;
  return fallback;
}

function specBool(spec: Record<string, unknown>, key: string, fallback: boolean): boolean {
  const v = spec[key];
  return typeof v === 'boolean' ? v : fallback;
}

function lookupSharePath(shares: ReadonlyArray<ShareOptionLike>, shareName: string): string {
  const match = shares.find((s) => s.name === shareName);
  return match?.path?.trim() ?? '';
}

function validateSshHost(raw: string): string {
  const host = raw.trim();
  if (!host) return 'SSH host is required (e.g. backup@nas.local).';
  if (host.startsWith('-') || /[\s\x00-\x1f\x7f]/.test(host)) {
    return 'SSH host cannot start with "-" or contain spaces.';
  }
  const at = host.split('@');
  if (at.length > 2 || at.some((p) => !p)) return 'SSH host must look like user@host.';
  const name = at[at.length - 1];
  if (at.length === 2 && !/^[A-Za-z_][A-Za-z0-9._-]{0,63}$/.test(at[0])) return 'Invalid SSH username.';
  if (!/^(\[[0-9A-Fa-f:.]+\]|[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*|[A-Za-z0-9.-]+)$/.test(name) || name.startsWith('-')) {
    return 'Invalid SSH host name or address.';
  }
  return '';
}

function validateRemotePath(p: string): string {
  if (!p.startsWith('/')) return 'Remote path must be absolute (start with "/").';
  if (/[\s\x00-\x1f\x7f;&|`$(){}\[\]<>*?!~#\\'"%]/.test(p)) {
    return 'Remote path cannot contain spaces or shell characters.';
  }
  if (p.replace(/\/+$/, '').split('/').slice(1).some((seg) => !seg || seg === '.' || seg === '..')) {
    return 'Remote path must be a clean absolute path.';
  }
  return '';
}

function validateAbsPath(p: string): string {
  if (!p.startsWith('/')) return `Path "${p}" must be an absolute path starting with "/".`;
  if (/[\x00-\x1f\x7f]/.test(p)) return `Path "${p}" cannot contain control characters.`;
  if (p.split('/').some((seg) => seg === '..')) return `Path "${p}" cannot contain "..".`;
  return '';
}

/** Return the backup tool and repository URL for a job that supports repo credentials. */
export function jobRepoInfo(
  kind: string,
  spec: unknown,
): { tool: 'restic' | 'borg' | 'kopia' | 'pbs'; repo: string } | null {
  const obj = asSpecObject(spec);
  const repo = specStr(obj, 'repo').trim();
  if (!repo) return null;
  if (kind === 'backup.restic' || kind === 'backup.verify') {
    return { tool: 'restic', repo };
  }
  if (kind === 'backup.watch') {
    const tool = specStr(obj, 'tool').trim().toLowerCase();
    if (tool === 'restic' || tool === 'borg' || tool === 'kopia' || tool === 'pbs') {
      return { tool, repo };
    }
  }
  return null;
}

/**
 * Hydrate typed editor state from a Job record while preserving originalSpec
 * (including hidden/unknown keys and secretName).
 */
export function jobToEditorState(
  job: JobRecordLike,
  shares: ReadonlyArray<ShareOptionLike> = [],
  pools: ReadonlyArray<PoolLike> = [],
): JobEditorState {
  const spec = asSpecObject(job.spec);

  // Resolve backup.restic source mode
  const shareId = specStr(spec, 'shareId');
  const rawPaths = Array.isArray(spec.paths)
    ? spec.paths.filter((p): p is string => typeof p === 'string')
    : [];
  const matchedShareById = shareId ? shares.find((s) => s.id === shareId) : undefined;
  const backupSourceMode: 'share' | 'paths' =
    shareId ? 'share' : 'paths';

  // Resolve shareName for share-based jobs
  let shareName = specStr(spec, 'shareName');
  if (job.kind === 'backup.restic') {
    shareName = matchedShareById?.name || '';
  }

  // Resolve maint.scrub pool
  const scrubPools = pools.filter((p) => ['zfs', 'btrfs', 'mdadm', 'snapraid'].includes(p.kind));
  const poolKind = specStr(spec, 'kind') || scrubPools[0]?.kind || 'zfs';
  const poolName = specStr(spec, 'pool') || '';
  const poolMountpoint = specStr(spec, 'mountpoint') || '';
  const matchedPool = scrubPools.find((p) => p.kind === poolKind && p.name === poolName);
  const poolChoice = matchedPool
    ? `${matchedPool.kind}::${matchedPool.name}`
    : poolName
      ? '__custom__'
      : scrubPools[0]
        ? `${scrubPools[0].kind}::${scrubPools[0].name}`
        : '__custom__';

  // Resolve backup.pull.ssh destPath against shares (longest matching share path first)
  const rawPullDestPath = specStr(spec, 'destPath').replace(/\/+$/, '');
  let pullDestMode: 'share' | 'custom' = 'share';
  let pullDestSubdir = '';
  let pullShareName = shareName;
  if (job.kind === 'backup.pull.ssh' && rawPullDestPath) {
    const sortedShares = [...shares]
      .filter((s) => Boolean(s.path?.trim()))
      .sort((a, b) => b.path.trim().length - a.path.trim().length);
    const match = sortedShares.find((s) => {
      const sp = s.path.trim().replace(/\/+$/, '');
      return rawPullDestPath === sp || rawPullDestPath.startsWith(sp + '/');
    });
    if (match) {
      const sp = match.path.trim().replace(/\/+$/, '');
      pullShareName = match.name;
      pullDestSubdir = rawPullDestPath === sp ? '' : rawPullDestPath.slice(sp.length + 1);
      pullDestMode = 'share';
    } else {
      pullDestMode = 'custom';
    }
  }

  // Resolve backup.watch tool
  const rawTool = specStr(spec, 'tool').toLowerCase();
  const watchTool: 'restic' | 'borg' | 'kopia' | 'pbs' =
    rawTool === 'borg' || rawTool === 'kopia' || rawTool === 'pbs' ? rawTool : 'restic';

  const report = specReport(spec);

  // Resolve backup.pull.ssh excludes
  const pullExcludes = Array.isArray(spec.excludes)
    ? spec.excludes.filter((e): e is string => typeof e === 'string').join('\n')
    : '';

  return {
    id: job.id,
    kind: job.kind,
    name: job.name,
    schedule: job.schedule || '',
    enabled: Boolean(job.enabled),
    expectedUpdatedAt: job.updatedAt,
    originalSpec: spec,
    hasStoredSecret: Boolean(specStr(spec, 'secretName')),
    secret: '',
    clearSecret: false,

    shareName: job.kind === 'backup.pull.ssh' ? pullShareName : shareName,

    snapPrefix: specStr(spec, 'prefix') || 'auto',
    snapKeepCount: specNum(spec, 'keepCount', 0),

    pruneOlderThanDays: specNum(spec, 'olderThanDays', 30),

    poolChoice,
    poolKind,
    poolName,
    poolMountpoint,

    backupProgram: jobProgram(spec),
    backupSourceMode,
    backupShareId: shareId,
    backupPathsText: rawPaths.join('\n'),
    backupRepo: specStr(spec, 'repo'),
    keepDaily: specNum(spec, 'keepDaily', 0),
    keepWeekly: specNum(spec, 'keepWeekly', 0),
    keepMonthly: specNum(spec, 'keepMonthly', 0),
    pruneEvery: specStr(spec, 'pruneEvery') === 'week' ? 'week' : '',
    backupExcludeText: Array.isArray(spec.exclude)
      ? spec.exclude.filter((e): e is string => typeof e === 'string').join('\n')
      : '',
    backupSettings: specBool(spec, 'settings', false),
    backupBeforeText: formatCommandLines(spec.before),
    backupAfterText: formatCommandLines(spec.after),
    backupLvmText: formatLvmLines(spec.lvmSnapshots),

    verifyReadDataSubset: specStr(spec, 'readDataSubset'),
    verifyRandomFile: specBool(spec, 'verifyRandomFile', true),
    verifyMaxSampleMB: specNum(spec, 'maxSampleMB', 50),
    verifyPingUrl: specStr(spec, 'pingUrl'),

    watchTool,
    watchRepo: specStr(spec, 'repo'),
    watchMaxAgeHours: specNum(spec, 'maxAgeHours', 48),
    watchHost: specStr(spec, 'host'),
    watchNamespace: specStr(spec, 'namespace'),
    watchBackupId: specStr(spec, 'backupId'),
    watchPathsText: rawPaths.join('\n'),

    remoteName: specStr(spec, 'remoteName'),
    destPath: specStr(spec, 'destPath'),
    mirrorMode: specStr(spec, 'mode') === 'sync' ? 'sync' : 'copy',
    maxDelete: specNum(spec, 'maxDelete', 0),
    dryRun: specBool(spec, 'dryRun', false),

    replTarget: specStr(spec, 'target'),
    replSshHost: specStr(spec, 'sshHost'),
    replKeepOnCopy: specNum(spec, 'keepOnCopy', 14),

    pullSshHost: specStr(spec, 'sshHost'),
    pullPort: specNum(spec, 'port', 22),
    pullRemotePath: specStr(spec, 'remotePath'),
    pullDestMode,
    pullDestSubdir,
    pullDestPath: rawPullDestPath,
    pullExcludes,
    pullBandwidthKbps: specNum(spec, 'bandwidthKbps', 0),
    pullDelete: specBool(spec, 'delete', false),

    placementRuleId: specStr(spec, 'ruleId'),
    placementMinAgeHours: specNum(spec, 'minAgeHours', 0),
    placementCloseFolder: specBool(spec, 'closeFolder', false),
    placementStopNfsV3: specBool(spec, 'stopNfsV3', false),

    repoCredValues: {},
    repoCredClear: {},

    reportType: report?.type ?? '',
    reportUrl: report?.url ?? '',
    reportHasToken: Boolean(report?.hasToken),
    reportToken: '',
  };
}

export interface JobReportLike {
  type: string;
  url: string;
  hasToken?: boolean;
}

/** The monitors a job can report to. */
export const REPORT_TYPES: ReadonlyArray<{ value: string; label: string }> = [
  { value: '', label: 'None' },
  { value: 'gatus', label: 'Gatus' },
  { value: 'healthchecks', label: 'Healthchecks' },
];

function specReport(spec: Record<string, unknown>): JobReportLike | null {
  const r = spec.report;
  if (!r || typeof r !== 'object' || Array.isArray(r)) return null;
  const o = r as Record<string, unknown>;
  const type = typeof o.type === 'string' && o.type ? o.type : 'gatus';
  return { type, url: typeof o.url === 'string' ? o.url : '', hasToken: o.hasToken === true };
}

/** A restic job's retention, as "7 daily, 4 weekly, 6 monthly"; a count of 0 is left out. */
export function keepWords(daily: number, weekly: number, monthly = 0): string {
  const parts: string[] = [];
  for (const [n, word] of [[daily, 'daily'], [weekly, 'weekly'], [monthly, 'monthly']] as const) {
    const v = Math.floor(Number(n));
    if (Number.isFinite(v) && v > 0) parts.push(`${v} ${word}`);
  }
  return parts.length ? parts.join(', ') : 'all';
}

/** Absolute folders, one per line; blank lines are skipped. */
export function parsePathLines(text: string): { paths: string[]; error?: string } {
  const paths = text
    .split('\n')
    .map((p) => p.trim())
    .filter(Boolean);
  for (const p of paths) {
    const error = validateAbsPath(p);
    if (error) return { paths: [], error };
  }
  return { paths };
}

/** Restic exclude patterns, one per line; blank lines are skipped. */
export function parseExcludeLines(text: string): { patterns: string[]; error?: string } {
  const patterns = text
    .split('\n')
    .map((p) => p.trim())
    .filter(Boolean);
  for (const p of patterns) {
    if (p.startsWith('!')) return { patterns: [], error: `Exclude "${p}": a pattern that includes again (!) is not supported.` };
    if (p.replace(/^[/*]+|[/*]+$/g, '') === '') return { patterns: [], error: `Exclude "${p}" would leave out everything.` };
    if (/[\x00-\x1f\x7f]/.test(p)) return { patterns: [], error: 'An exclude pattern cannot contain control characters.' };
  }
  if (patterns.length > 256) return { patterns: [], error: 'At most 256 exclude patterns.' };
  return { patterns };
}

function canonicalSpec(obj: Record<string, unknown>): string {
  const sortValue = (v: unknown): unknown => {
    if (Array.isArray(v)) return v.map(sortValue);
    if (v && typeof v === 'object') {
      const out: Record<string, unknown> = {};
      for (const k of Object.keys(v as Record<string, unknown>).sort()) {
        out[k] = sortValue((v as Record<string, unknown>)[k]);
      }
      return out;
    }
    return v;
  };
  return JSON.stringify(sortValue(obj));
}

/**
 * Build a validated PUT /api/v1/jobs/{id} request body from editor state.
 *
 * Guarantees:
 * - Preserves unknown/hidden spec fields from originalSpec.
 * - Preserves `secretName` unless `clearSecret` is explicitly set.
 * - Enforces `snap.create` immutability for `shareName` and `prefix`.
 * - Only sends non-empty `repoCredentials` values and explicitly cleared credential keys.
 */
export function buildJobUpdatePayload(
  state: JobEditorState,
  shares: ReadonlyArray<ShareOptionLike> = [],
  pools: ReadonlyArray<PoolLike> = [],
): JobUpdateBuildResult {
  const name = state.name.trim();
  if (!name) {
    return { ok: false, error: 'Job name is required.' };
  }

  const secret = state.secret.trim();
  if (state.clearSecret && secret) {
    return { ok: false, error: 'Enter a new secret or check "Clear stored secret", not both.' };
  }

  // Start from originalSpec so hidden/unknown fields are preserved.
  const spec: Record<string, unknown> = { ...state.originalSpec };
  const kind = state.kind;

  if (kind === 'snap.create') {
    const origShare = specStr(state.originalSpec, 'shareName');
    const origPrefix = specStr(state.originalSpec, 'prefix') || 'auto';
    const nextShare = state.shareName.trim() || origShare;
    const nextPrefix = state.snapPrefix.trim() || 'auto';
    if (origShare && nextShare !== origShare) {
      return {
        ok: false,
        error: "A snapshot job's share cannot change because it owns its existing snapshots. Create a new job instead.",
      };
    }
    if (nextPrefix !== origPrefix) {
      return {
        ok: false,
        error: "A snapshot job's prefix cannot change because it identifies the snapshots the job prunes. Create a new job instead.",
      };
    }
    const keepCount = Math.floor(Number(state.snapKeepCount));
    if (!Number.isFinite(keepCount) || keepCount < 0) {
      return { ok: false, error: 'Keep count must be 0 or greater.' };
    }
    spec.shareName = origShare || nextShare;
    if ('prefix' in spec) spec.prefix = origPrefix;
    if (keepCount || 'keepCount' in spec) spec.keepCount = keepCount;
  } else if (kind === 'backup.restic') {
    const repo = state.backupRepo.trim();
    if (!repo) {
      return { ok: false, error: 'Repository URL or path is required for restic backups.' };
    }
    const keepDaily = Math.floor(Number(state.keepDaily));
    const keepWeekly = Math.floor(Number(state.keepWeekly));
    const keepMonthly = Math.floor(Number(state.keepMonthly ?? 0));
    if ([keepDaily, keepWeekly, keepMonthly].some((n) => !Number.isFinite(n) || n < 0)) {
      return { ok: false, error: 'Retention counts must be 0 or greater.' };
    }
    spec.repo = repo;
    setProgram(spec, state.backupProgram);
    if (keepDaily || 'keepDaily' in spec) spec.keepDaily = keepDaily;
    if (keepWeekly || 'keepWeekly' in spec) spec.keepWeekly = keepWeekly;
    if (keepMonthly > 0) spec.keepMonthly = keepMonthly;
    else delete spec.keepMonthly;
    if (state.pruneEvery === 'week') spec.pruneEvery = 'week';
    else delete spec.pruneEvery;
    const exclude = parseExcludeLines(state.backupExcludeText ?? '');
    if (exclude.error) return { ok: false, error: exclude.error };
    if (exclude.patterns.length > 0) spec.exclude = exclude.patterns;
    else delete spec.exclude;
    if (state.backupSettings) spec.settings = true;
    else delete spec.settings;

    const lvm = parseLvmLines(state.backupLvmText);
    if (lvm.error) return { ok: false, error: lvm.error };
    const before = parseCommandLines(state.backupBeforeText);
    if (before.error) return { ok: false, error: `Commands before the backup: ${before.error}` };
    const after = parseCommandLines(state.backupAfterText);
    if (after.error) return { ok: false, error: `Commands after the backup: ${after.error}` };
    for (const [key, list] of [['lvmSnapshots', lvm.sources], ['before', before.commands], ['after', after.commands]] as const) {
      if (list.length > 0) spec[key] = list;
      else delete spec[key];
    }

    if (state.backupSourceMode === 'paths') {
      const paths = state.backupPathsText
        .split('\n')
        .map((p) => p.trim())
        .filter(Boolean);
      if (paths.length === 0 && lvm.sources.length === 0 && !state.backupSettings) {
        return { ok: false, error: "Enter at least one absolute path or LVM volume to back up, or Diskyard's settings." };
      }
      for (const p of paths) {
        const pathErr = validateAbsPath(p);
        if (pathErr) return { ok: false, error: pathErr };
      }
      if (paths.length > 0) spec.paths = paths;
      else delete spec.paths;
      delete spec.shareId;
    } else {
      const resolvedId = state.backupShareId.trim();
      if (!resolvedId) {
        return { ok: false, error: 'Select a share to back up or switch to fixed paths.' };
      }
      spec.shareId = resolvedId;
      delete spec.paths;
    }
  } else if (kind === 'backup.watch') {
    const tool = state.watchTool.trim().toLowerCase();
    if (!['restic', 'borg', 'kopia', 'pbs'].includes(tool)) {
      return { ok: false, error: 'Select a valid backup tool (restic, borg, kopia, or pbs).' };
    }
    const repo = state.watchRepo.trim();
    if (!repo) {
      return { ok: false, error: 'Repository URL or path is required for external backup monitoring.' };
    }
    if (repo.startsWith('-')) {
      return { ok: false, error: 'Repository URL or path cannot start with "-".' };
    }
    const maxAgeHours = Number(state.watchMaxAgeHours);
    if (!Number.isFinite(maxAgeHours) || maxAgeHours <= 0) {
      return { ok: false, error: 'Max age (hours) must be greater than 0.' };
    }
    spec.tool = tool;
    spec.repo = repo;
    spec.maxAgeHours = Math.floor(maxAgeHours);
    const folders = parsePathLines(state.watchPathsText ?? '');
    if (folders.error) return { ok: false, error: folders.error };
    if (folders.paths.length > 0) spec.paths = folders.paths;
    else delete spec.paths;

    const host = state.watchHost.trim();
    const namespace = state.watchNamespace.trim();
    const backupId = state.watchBackupId.trim();

    if (tool === 'restic') setProgram(spec, state.backupProgram);
    else delete spec.engine;
    if (tool === 'restic' || tool === 'kopia') {
      if (host) spec.host = host;
      else delete spec.host;
      delete spec.namespace;
      delete spec.backupId;
    } else if (tool === 'pbs') {
      if (namespace) spec.namespace = namespace;
      else delete spec.namespace;
      if (backupId) spec.backupId = backupId;
      else delete spec.backupId;
      delete spec.host;
    } else {
      delete spec.host;
      delete spec.namespace;
      delete spec.backupId;
    }
  } else if (kind === 'backup.pull.ssh') {
    const hostErr = validateSshHost(state.pullSshHost);
    if (hostErr) return { ok: false, error: hostErr };
    const port = Number(state.pullPort);
    if (!Number.isInteger(port) || port < 1 || port > 65535) {
      return { ok: false, error: 'SSH port must be a whole number between 1 and 65535.' };
    }
    const remotePath = state.pullRemotePath.trim();
    const remoteErr = validateRemotePath(remotePath);
    if (remoteErr) return { ok: false, error: remoteErr };

    let destPath = '';
    if (state.pullDestMode === 'custom') {
      destPath = state.pullDestPath.trim();
      const destErr = validateAbsPath(destPath);
      if (destErr) return { ok: false, error: destErr };
    } else {
      const sharePath = lookupSharePath(shares, state.shareName.trim()).replace(/\/+$/, '');
      if (!sharePath) {
        return { ok: false, error: 'Select the share that receives the pulled files.' };
      }
      const subdir = state.pullDestSubdir.trim().replace(/^\/+|\/+$/g, '');
      if (subdir && subdir.split('/').some((seg) => !seg || seg === '.' || seg === '..')) {
        return { ok: false, error: 'Destination folder must be a plain path inside the share (no "..").' };
      }
      if (/[\x00-\x1f\x7f]/.test(subdir)) {
        return { ok: false, error: 'Destination folder cannot contain control characters.' };
      }
      destPath = subdir ? `${sharePath}/${subdir}` : sharePath;
    }

    const excludes = state.pullExcludes
      .split('\n')
      .map((e) => e.trim())
      .filter(Boolean);
    if (excludes.some((e) => e.startsWith('-'))) {
      return { ok: false, error: 'Exclude patterns cannot start with "-".' };
    }
    const bandwidth = Number(state.pullBandwidthKbps ?? 0);
    if (!Number.isFinite(bandwidth) || bandwidth < 0) {
      return { ok: false, error: 'Bandwidth limit must be 0 (unlimited) or more KB/s.' };
    }

    spec.sshHost = state.pullSshHost.trim();
    if (port !== 22 || 'port' in spec) spec.port = port;
    spec.remotePath = remotePath;
    spec.destPath = destPath;
    if (state.pullDelete) spec.delete = true;
    else delete spec.delete;
    if (bandwidth > 0) spec.bandwidthKbps = Math.floor(bandwidth);
    else delete spec.bandwidthKbps;
    if (excludes.length > 0) spec.excludes = excludes;
    else delete spec.excludes;
  } else if (kind === 'backup.verify') {
    const repo = state.backupRepo.trim();
    if (!repo) {
      return { ok: false, error: 'Repository URL or path is required for backup verification.' };
    }
    const verifyRandomFile = Boolean(state.verifyRandomFile);
    spec.repo = repo;
    setProgram(spec, state.backupProgram);
    spec.verifyRandomFile = verifyRandomFile;

    const readDataSubset = state.verifyReadDataSubset.trim();
    if (readDataSubset) spec.readDataSubset = readDataSubset;
    else delete spec.readDataSubset;

    if (verifyRandomFile) {
      const maxSampleMB = Number(state.verifyMaxSampleMB);
      if (!Number.isFinite(maxSampleMB) || maxSampleMB <= 0) {
        return { ok: false, error: 'Max sample size (MB) must be greater than 0.' };
      }
      spec.maxSampleMB = Math.floor(maxSampleMB);
    } else {
      delete spec.maxSampleMB;
    }

    const pingUrl = state.verifyPingUrl.trim();
    if (pingUrl) {
      if (!/^https?:\/\//i.test(pingUrl)) {
        return { ok: false, error: 'Ping URL must start with http:// or https://.' };
      }
      spec.pingUrl = pingUrl;
    } else {
      delete spec.pingUrl;
    }
  } else if (kind === 'mirror.rclone') {
    const shareName = state.shareName.trim();
    if (!shareName) {
      return { ok: false, error: 'Select a valid share to mirror.' };
    }
    const remoteName = state.remoteName.trim();
    if (!remoteName) {
      return { ok: false, error: 'Select a configured cloud remote.' };
    }
    const destPath = state.destPath.trim();
    const mode = state.mirrorMode === 'sync' ? 'sync' : 'copy';
    spec.shareName = shareName;
    spec.remoteName = remoteName;
    if (destPath || 'destPath' in spec) spec.destPath = destPath;
    if (mode === 'sync' || 'mode' in spec) spec.mode = mode;
    if (state.dryRun || 'dryRun' in spec) spec.dryRun = Boolean(state.dryRun);
    if (mode === 'sync') {
      const maxDelete = Math.floor(Number(state.maxDelete ?? 0));
      if (!Number.isFinite(maxDelete) || maxDelete < 0) {
        return { ok: false, error: 'Maximum deletions per run must be 0 or greater.' };
      }
      if (maxDelete || 'maxDelete' in spec) spec.maxDelete = maxDelete;
    } else {
      delete spec.maxDelete;
    }
  } else if (kind === 'repl.send') {
    const shareName = state.shareName.trim();
    if (!shareName) {
      return { ok: false, error: 'Select a valid share for snapshot replication.' };
    }
    const target = state.replTarget.trim();
    if (!target) {
      return { ok: false, error: 'Destination dataset / pool is required for replication.' };
    }
    const keepOnCopy = Math.floor(Number(state.replKeepOnCopy));
    if (!Number.isFinite(keepOnCopy) || keepOnCopy < 1 || keepOnCopy > 1000) {
      return { ok: false, error: 'Snapshots to keep on the copy must be 1 to 1000.' };
    }
    spec.shareName = shareName;
    spec.target = target;
    spec.keepOnCopy = keepOnCopy;
    const sshHost = state.replSshHost.trim();
    if (sshHost) spec.sshHost = sshHost;
    else delete spec.sshHost;
  } else if (kind === 'maint.scrub') {
    const poolName = state.poolName.trim();
    const matchedPool = pools.find(
      (p) => p.name === poolName && (!state.poolKind || p.kind === state.poolKind),
    );
    const poolKind = (matchedPool?.kind || state.poolKind || '').trim();
    if (!['zfs', 'btrfs', 'mdadm', 'snapraid'].includes(poolKind)) {
      return { ok: false, error: 'Select a valid pool kind (zfs, btrfs, mdadm, or snapraid).' };
    }
    if (!poolName) {
      return { ok: false, error: 'Pool or array name is required for scrub jobs.' };
    }
    const mountpoint = (state.poolMountpoint || matchedPool?.mountpoint || '').trim();
    spec.kind = poolKind;
    spec.pool = poolName;
    if (mountpoint) spec.mountpoint = mountpoint;
    else delete spec.mountpoint;
  } else if (kind === 'recycle.prune') {
    const shareName = state.shareName.trim();
    if (!shareName) {
      return { ok: false, error: 'Select a valid share for recycle bin pruning.' };
    }
    const olderThanDays = Math.floor(Number(state.pruneOlderThanDays));
    if (!Number.isFinite(olderThanDays) || olderThanDays <= 0) {
      return { ok: false, error: 'Retention days must be greater than 0.' };
    }
    spec.shareName = shareName;
    spec.olderThanDays = olderThanDays;
  } else if (kind === 'placement.move') {
    const ruleId = state.placementRuleId.trim();
    if (!ruleId) {
      return { ok: false, error: 'Pick the folder whose files move.' };
    }
    const hours = Number(state.placementMinAgeHours);
    if (!Number.isInteger(hours) || hours < 0 || hours > 87600) {
      return { ok: false, error: 'Hours unchanged must be a whole number from 0 to 87600.' };
    }
    spec.ruleId = ruleId;
    if (hours > 0) spec.minAgeHours = hours;
    else delete spec.minAgeHours;
    // The server records who consented and when; the edit sends only the
    // choice.
    delete spec.consentBy;
    delete spec.consentAt;
    if (state.placementCloseFolder) {
      spec.closeFolder = true;
      spec.stopNfsV3 = state.placementStopNfsV3;
    } else {
      delete spec.closeFolder;
      delete spec.stopNfsV3;
    }
  } else if (kind === 'maint.snapraid.sync') {
    // Preserve any hidden fields in spec as-is.
  }

  // Secret handling: preserve secretName unless explicitly clearing.
  if (state.clearSecret) {
    delete spec.secretName;
  } else if (specStr(state.originalSpec, 'secretName')) {
    spec.secretName = specStr(state.originalSpec, 'secretName');
  }

  // Report: none removes it; the token goes beside the spec, never in it.
  const reportType = state.reportType ?? '';
  const reportToken = (state.reportToken ?? '').trim();
  if (reportType === '') {
    delete spec.report;
  } else {
    const url = (state.reportUrl ?? '').trim();
    if (!/^https?:\/\/[^/\s@]+/i.test(url)) {
      return { ok: false, error: 'Report address must start with http:// or https:// and name a host, without a user name.' };
    }
    const orig = state.originalSpec.report;
    const next: Record<string, unknown> = orig && typeof orig === 'object' && !Array.isArray(orig) ? { ...(orig as Record<string, unknown>) } : {};
    const same = next.type === reportType && next.url === url;
    next.type = reportType;
    next.url = url;
    if (!same) delete next.hasToken;
    spec.report = next;
  }

  const enabled = Boolean(state.enabled);

  // Repository storage credentials diffing
  const repoCredentials: Record<string, string> = {};
  const clearRepoCredentials: string[] = [];
  for (const [k, clearFlag] of Object.entries(state.repoCredClear)) {
    if (clearFlag) clearRepoCredentials.push(k);
  }
  for (const [k, rawVal] of Object.entries(state.repoCredValues)) {
    const v = rawVal.trim();
    if (!v) continue;
    if (state.repoCredClear[k]) {
      return { ok: false, error: `Credential "${k}" cannot be both updated and cleared.` };
    }
    repoCredentials[k] = v;
  }

  const hasRepoCreds = Object.keys(repoCredentials).length > 0;
  const hasClearRepoCreds = clearRepoCredentials.length > 0;

  const body: JobUpdatePayload = {
    name,
    kind,
    schedule: state.schedule.trim(),
    enabled,
    spec,
  };
  if (state.expectedUpdatedAt) body.expectedUpdatedAt = state.expectedUpdatedAt;
  if (secret) body.secret = secret;
  if (state.clearSecret) body.clearSecret = true;
  if (hasRepoCreds) body.repoCredentials = repoCredentials;
  if (hasClearRepoCreds) body.clearRepoCredentials = clearRepoCredentials;
  const sendToken = reportType !== '' && reportToken !== '';
  if (sendToken) body.reportToken = reportToken;

  const runChange =
    canonicalSpec(state.originalSpec) !== canonicalSpec(spec) ||
    Boolean(secret) ||
    Boolean(state.clearSecret) ||
    hasRepoCreds ||
    hasClearRepoCreds ||
    sendToken;

  return { ok: true, body, runChange };
}

/** Format a job's destination preview for backup.pull.ssh in either share or custom mode. */
export function pullDestPreviewForState(
  state: Pick<JobEditorState, 'pullDestMode' | 'shareName' | 'pullDestSubdir' | 'pullDestPath'>,
  shares: ReadonlyArray<ShareOptionLike>,
): string {
  if (state.pullDestMode === 'custom') {
    return state.pullDestPath.trim();
  }
  const base = lookupSharePath(shares, state.shareName).replace(/\/+$/, '');
  const sub = state.pullDestSubdir.trim().replace(/^\/+|\/+$/g, '');
  return base ? (sub ? `${base}/${sub}` : base) : '';
}

// --- backup.restic: commands before/after and LVM snapshot sources ---
// Each command is an argument list with the program's full path first; there
// is no shell. In the editor it is one line, words split at spaces, with
// 'single' or "double" quotes around a word that holds spaces.

export interface LvmSnapshotSourceLike {
  volume: string;
  mount?: string;
  mountOptions?: string;
}

const plainArg = /^[A-Za-z0-9._/:=,%+@-]+$/;

/** Show an argument list as one line a person would type. */
export function formatCommand(argv: ReadonlyArray<string>): string {
  return argv.map((a) => (plainArg.test(a) ? a : `'${a.replace(/'/g, `'\\''`)}'`)).join(' ');
}

/** Split one line into words: spaces separate, quotes group, backslash escapes. */
export function parseCommand(line: string): { argv: string[]; error?: string } {
  const argv: string[] = [];
  let cur = '';
  let inWord = false;
  let quote: '' | "'" | '"' = '';
  for (let i = 0; i < line.length; i++) {
    const c = line[i];
    if (quote === "'") {
      if (c === "'") quote = '';
      else cur += c;
    } else if (quote === '"') {
      if (c === '"') quote = '';
      else if (c === '\\' && (line[i + 1] === '"' || line[i + 1] === '\\')) cur += line[++i];
      else cur += c;
    } else if (c === "'" || c === '"') {
      quote = c;
      inWord = true;
    } else if (c === '\\' && i + 1 < line.length) {
      cur += line[++i];
      inWord = true;
    } else if (c === ' ' || c === '\t') {
      if (inWord) argv.push(cur);
      cur = '';
      inWord = false;
    } else {
      cur += c;
      inWord = true;
    }
  }
  if (quote) return { argv: [], error: `a ${quote === "'" ? 'single' : 'double'} quote is not closed` };
  if (inWord) argv.push(cur);
  return { argv };
}

function formatCommandLines(raw: unknown): string {
  if (!Array.isArray(raw)) return '';
  return raw
    .filter((c): c is string[] => Array.isArray(c) && c.every((a) => typeof a === 'string'))
    .map(formatCommand)
    .join('\n');
}

/** Parse one command per line; blank lines are skipped. */
export function parseCommandLines(text: string): { commands: string[][]; error?: string } {
  const commands: string[][] = [];
  for (const [i, line] of text.split('\n').entries()) {
    if (!line.trim()) continue;
    const { argv, error } = parseCommand(line.trim());
    if (error) return { commands: [], error: `line ${i + 1}: ${error}.` };
    if (!argv[0]?.startsWith('/')) {
      return { commands: [], error: `line ${i + 1}: start with the program's full path, such as /usr/bin/systemctl.` };
    }
    commands.push(argv);
  }
  if (commands.length > 16) return { commands: [], error: 'at most 16 commands.' };
  return { commands };
}

function formatLvmLines(raw: unknown): string {
  if (!Array.isArray(raw)) return '';
  return raw
    .filter((s): s is LvmSnapshotSourceLike => !!s && typeof s === 'object' && typeof (s as LvmSnapshotSourceLike).volume === 'string')
    .map((s) => [s.volume, s.mount || '', s.mountOptions || ''].filter(Boolean).join(' '))
    .join('\n');
}

/**
 * Parse LVM volumes, one per line: "group/volume", then optionally the
 * folder to mount its snapshot on (starting with /) and mount options.
 */
export function parseLvmLines(text: string): { sources: LvmSnapshotSourceLike[]; error?: string } {
  const sources: LvmSnapshotSourceLike[] = [];
  for (const [i, line] of text.split('\n').entries()) {
    const words = line.trim().split(/\s+/).filter(Boolean);
    if (words.length === 0) continue;
    const where = `LVM volumes, line ${i + 1}`;
    const [volume, ...rest] = words;
    if (!/^[A-Za-z0-9+_.][A-Za-z0-9+_.-]*\/[A-Za-z0-9+_.][A-Za-z0-9+_.-]*$/.test(volume)) {
      return { sources: [], error: `${where}: write the volume as group/volume, such as vg0/vm-101-disk-0.` };
    }
    const src: LvmSnapshotSourceLike = { volume };
    if (rest[0]?.startsWith('/')) src.mount = rest.shift();
    if (rest.length > 0) src.mountOptions = rest.shift();
    if (rest.length > 0) {
      return { sources: [], error: `${where}: give the volume, then optionally a folder and mount options, separated by spaces.` };
    }
    if (src.mount) {
      const err = validateAbsPath(src.mount);
      if (err) return { sources: [], error: `${where}: ${err}` };
    }
    sources.push(src);
  }
  return { sources };
}
