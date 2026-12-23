// Pure UI helpers — zero runtime dependencies so Node unit tests can import directly.

export interface NFSClientLike {
  host: string;
  readOnly: boolean;
  squash: string;
  async: boolean;
  anonUid?: number;
  anonGid?: number;
}

export interface SMBConfigLike {
  enabled: boolean;
  browseable: boolean;
  access: string;
  users?: Record<string, string>;
  forceUser?: string;
  forceGroup?: string;
  createMask?: string;
  directoryMask?: string;
  extra?: Record<string, string>;
  recycleBin: boolean;
  recycleRetentionDays?: number;
  timeMachine: boolean;
  timeMachineMaxGb?: number;
  windowsAcls: boolean;
  audit: boolean;
  previousVersions?: boolean;
  previousVersionsBackend?: string;
}

export interface NFSConfigLike {
  enabled: boolean;
  fsid?: number;
  clients?: NFSClientLike[] | null;
}

export interface ShareLike {
  id?: string;
  name: string;
  path: string;
  comment?: string;
  revision?: number;
  updatedAt?: string;
  smb: SMBConfigLike;
  nfs: NFSConfigLike;
}

export interface ShareEditorState {
  id: string;
  revision: number;
  name: string;
  path: string;
  comment: string;
  quotaGb?: number;
  smbEnabled: boolean;
  browseable: boolean;
  access: string;
  usersText: string;
  recycleBin: boolean;
  recycleRetentionDays: number;
  timeMachine: boolean;
  timeMachineMaxGb: number;
  windowsAcls: boolean;
  audit: boolean;
  previousVersions?: boolean;
  nfsEnabled: boolean;
  nfsClients: NFSClientLike[];
}

export interface MetricPointLike {
  ts: number;
  mean: number;
  max: number;
}

export interface PoolMemberLike {
  name: string;
  path?: string;
  state: string;
  readErr?: number;
  writeErr?: number;
  cksumErr?: number;
}

export interface PoolLike {
  name: string;
  kind: string;
  mountpoint?: string;
  state?: string;
  canScrub?: boolean;
  canSync?: boolean;
}

export interface JobLike {
  id: string;
  name: string;
  kind: string;
  spec: unknown;
}

export interface ResticRepoSuggestion {
  repo: string;
  jobNames: string[];
}

export interface JobSpecInput {
  kind: string;
  shareName?: string;
  poolKind?: string;
  poolName?: string;
  poolMountpoint?: string;
  backupRepo?: string;
  /** Left out, the server chooses. */
  backupProgram?: 'restic' | 'rustic' | '';
  keepDaily?: number;
  keepWeekly?: number;
  keepMonthly?: number;
  pruneEvery?: '' | 'week';
  /** Checked with parseExcludeLines (jobEdit.ts). */
  backupExclude?: string[];
  snapPrefix?: string;
  snapKeepCount?: number;
  pruneOlderThanDays?: number;
  remoteName?: string;
  destPath?: string;
  mirrorMode?: 'copy' | 'sync';
  maxDelete?: number;
  dryRun?: boolean;
  replTarget?: string;
  replSshHost?: string;
  replKeepOnCopy?: number;
  verifyReadDataSubset?: string;
  verifyRandomFile?: boolean;
  verifyMaxSampleMB?: number;
  verifyPingUrl?: string;
  watchTool?: string;
  watchRepo?: string;
  watchMaxAgeHours?: number;
  watchSecretName?: string;
  /** The stored password a new backup job uses when none was typed. */
  backupSecretName?: string;
  /** Checked with parsePathLines (jobEdit.ts). */
  watchPaths?: string[];
  pullSshHost?: string;
  pullPort?: number;
  pullRemotePath?: string;
  pullDestSubdir?: string;
  pullExcludes?: string;
  pullBandwidthKbps?: number;
  pullDelete?: boolean;
  placementRuleId?: string;
  placementMinAgeHours?: number;
  placementCloseFolder?: boolean;
  placementStopNfsV3?: boolean;
}

export type JobSpecResult =
  | { ok: true; spec: Record<string, unknown> }
  | { ok: false; error: string };

export function fmtBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
  // The divisor is 1024, so the units are the binary ones: calling them KB
  // or GB overstates what a disk-sized number means by ~8% per step.
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];
  let i = 0;
  let n = bytes;
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024;
    i++;
  }
  return `${n.toFixed(n >= 10 || i === 0 ? 0 : 1)} ${units[i]}`;
}

export function svgPoints(
  pts: ReadonlyArray<MetricPointLike> | null | undefined,
  width = 260,
  height = 64,
  topMargin = 8,
): string {
  if (!pts || pts.length < 2) return '';
  const maxV = Math.max(1, ...pts.map((p) => p.max || p.mean || 0));
  const usableHeight = Math.max(1, height - topMargin);
  return pts
    .map((p, i) => {
      const x = (i / (pts.length - 1)) * width;
      const clamped = Math.max(0, p.mean || 0);
      const y = height - (clamped / maxV) * usableHeight;
      return `${x.toFixed(1)},${y.toFixed(1)}`;
    })
    .join(' ');
}

export function latestMetricVal(
  pts: ReadonlyArray<MetricPointLike> | null | undefined,
  unit: string,
): string {
  if (!pts || pts.length === 0) return '—';
  return `${pts[pts.length - 1].mean.toFixed(1)} ${unit}`;
}

export function parseUsersText(text: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const pair of text.split(',').map((s) => s.trim()).filter(Boolean)) {
    const [u, perm = 'rw'] = pair.split(':').map((s) => s.trim());
    if (u) out[u] = perm || 'rw';
  }
  return out;
}

export function shareToEditorState(sh: ShareLike): ShareEditorState {
  return {
    id: sh.id ?? '',
    revision: sh.revision ?? 0,
    name: sh.name,
    path: sh.path,
    comment: sh.comment || '',
    quotaGb: 0,
    smbEnabled: sh.smb.enabled,
    browseable: sh.smb.browseable,
    access: sh.smb.access || 'public',
    usersText: Object.entries(sh.smb.users ?? {})
      .map(([u, p]) => `${u}:${p}`)
      .join(', '),
    recycleBin: sh.smb.recycleBin,
    recycleRetentionDays: sh.smb.recycleRetentionDays ?? 0,
    timeMachine: sh.smb.timeMachine,
    timeMachineMaxGb: sh.smb.timeMachineMaxGb ?? 0,
    windowsAcls: sh.smb.windowsAcls,
    audit: sh.smb.audit,
    previousVersions: Boolean(sh.smb.previousVersions),
    nfsEnabled: sh.nfs.enabled,
    nfsClients: (sh.nfs.clients ?? []).map((c) => ({ ...c })),
  };
}

export function isShareAccessUserScoped(access: string): boolean {
  return access !== 'public' && access !== 'readonly';
}

/**
 * Build a Share payload from editor state while preserving ALL untouched SMB fields
 * (forceUser, forceGroup, createMask, directoryMask, extra), share identity/revision,
 * and ALL NFS fields/clients (fsid, multiple clients, readOnly, squash, async, anonUid/anonGid).
 */
export function buildDraftShare(
  draft: ShareEditorState,
  base?: ShareLike | null,
): ShareLike {
  let parsedUsers: Record<string, string> | undefined;
  if (draft.smbEnabled && isShareAccessUserScoped(draft.access)) {
    parsedUsers = parseUsersText(draft.usersText);
  }
  const baseSmb = base?.smb;
  const baseNfs = base?.nfs;
  const preservedExtra = baseSmb?.extra ? { ...baseSmb.extra } : undefined;
  const recycleEnabled = draft.recycleBin && !draft.timeMachine;
  const previousVersions =
    (draft.previousVersions !== undefined
      ? Boolean(draft.previousVersions)
      : Boolean(baseSmb?.previousVersions)) && !draft.timeMachine;

  return {
    id: draft.id || base?.id || undefined,
    name: draft.name.trim(),
    path: draft.path.trim(),
    comment: draft.comment.trim(),
    revision: draft.revision,
    smb: {
      enabled: draft.smbEnabled,
      browseable: draft.browseable,
      access: draft.access,
      users: parsedUsers,
      forceUser: baseSmb?.forceUser,
      forceGroup: baseSmb?.forceGroup,
      createMask: baseSmb?.createMask,
      directoryMask: baseSmb?.directoryMask,
      extra: preservedExtra,
      recycleBin: recycleEnabled,
      recycleRetentionDays: recycleEnabled ? Number(draft.recycleRetentionDays) : 0,
      timeMachine: draft.timeMachine,
      timeMachineMaxGb: draft.timeMachine ? Number(draft.timeMachineMaxGb) : 0,
      windowsAcls: draft.windowsAcls,
      audit: draft.audit,
      previousVersions,
      previousVersionsBackend: baseSmb?.previousVersionsBackend,
    },
    nfs: {
      enabled: draft.nfsEnabled,
      fsid: baseNfs?.fsid,
      clients: draft.nfsEnabled
        ? draft.nfsClients.map((c) => ({ ...c, host: c.host.trim() }))
        : undefined,
    },
  };
}

/**
 * Always resolves the share's actual configured path from the share catalog.
 * Returns '' if not found — NEVER fabricates `/srv/<name>`.
 */
export function resolveSharePath(
  shares: ReadonlyArray<{ name: string; path: string }>,
  shareName: string,
): string {
  const match = shares.find((s) => s.name === shareName);
  return match?.path?.trim() ?? '';
}

/**
 * Extract unique configured restic repository URLs/paths from existing `backup.restic` jobs.
 * Never returns a fake/default repository.
 */
export function extractResticRepos(jobs: ReadonlyArray<JobLike>): ResticRepoSuggestion[] {
  const byRepo = new Map<string, string[]>();
  for (const job of jobs) {
    if (job.kind !== 'backup.restic') continue;
    let specObj: Record<string, unknown> | null = null;
    if (typeof job.spec === 'string') {
      try {
        const parsed = JSON.parse(job.spec);
        if (parsed && typeof parsed === 'object') specObj = parsed as Record<string, unknown>;
      } catch {
        specObj = null;
      }
    } else if (job.spec && typeof job.spec === 'object') {
      specObj = job.spec as Record<string, unknown>;
    }
    const repo = typeof specObj?.repo === 'string' ? specObj.repo.trim() : '';
    if (!repo) continue;
    const names = byRepo.get(repo) ?? [];
    if (job.name && !names.includes(job.name)) names.push(job.name);
    byRepo.set(repo, names);
  }
  return Array.from(byRepo.entries()).map(([repo, jobNames]) => ({ repo, jobNames }));
}

/** Client-side mirror of the server's `[user@]host` check for SSH pulls. */
export function sshHostError(raw: string): string {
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

function remotePathError(p: string): string {
  if (!p.startsWith('/')) return 'Remote path must be absolute (start with "/").';
  if (/[\s\x00-\x1f\x7f;&|`$(){}\[\]<>*?!~#\\'"%]/.test(p)) {
    return 'Remote path cannot contain spaces or shell characters.';
  }
  if (p.replace(/\/+$/, '').split('/').slice(1).some((seg) => !seg || seg === '.' || seg === '..')) {
    return 'Remote path must be a clean absolute path.';
  }
  return '';
}

/**
 * Decode a base64url VAPID public key into the bytes
 * `pushManager.subscribe({ applicationServerKey })` expects.
 */
export function urlBase64ToUint8Array(base64Url: string): Uint8Array<ArrayBuffer> {
  const clean = base64Url.trim();
  const padded = clean + '='.repeat((4 - (clean.length % 4)) % 4);
  const b64 = padded.replace(/-/g, '+').replace(/_/g, '/');
  if (!/^[A-Za-z0-9+/]*={0,2}$/.test(b64)) throw new Error('VAPID key is not valid base64url.');
  const bin = atob(b64);
  const out = new Uint8Array(new ArrayBuffer(bin.length));
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

/**
 * Build and validate the job `spec` payload for the diskyard v2 job drivers.
 */
export function buildJobSpec(
  input: JobSpecInput,
  shares: ReadonlyArray<{ id?: string; name: string; path: string }>,
  pools: ReadonlyArray<PoolLike> = [],
): JobSpecResult {
  switch (input.kind) {
    case 'maint.snapraid.sync':
      return { ok: true, spec: {} };

    case 'maint.scrub': {
      const poolName = (input.poolName ?? '').trim();
      const matchedPool = pools.find(
        (p) => p.name === poolName && (!input.poolKind || p.kind === input.poolKind),
      );
      const kind = (matchedPool?.kind || input.poolKind || '').trim();
      if (!['zfs', 'btrfs', 'mdadm', 'snapraid'].includes(kind)) {
        return { ok: false, error: 'Select a valid pool kind (zfs, btrfs, mdadm, or snapraid).' };
      }
      if (!poolName) {
        return { ok: false, error: 'Pool or array name is required for scrub jobs.' };
      }
      const mountpoint = (input.poolMountpoint ?? matchedPool?.mountpoint ?? '').trim();
      const spec: Record<string, unknown> = { kind, pool: poolName };
      if (mountpoint) spec.mountpoint = mountpoint;
      return { ok: true, spec };
    }

    case 'snap.create': {
      const shareName = (input.shareName ?? '').trim();
      if (!resolveSharePath(shares, shareName)) {
        return { ok: false, error: 'Select a valid share to snapshot.' };
      }
      const keepCount = Math.max(0, Number(input.snapKeepCount ?? 14) || 0);
      return {
        ok: true,
        spec: {
          shareName,
          prefix: (input.snapPrefix ?? 'auto').trim() || 'auto',
          keepCount,
        },
      };
    }

    case 'placement.move': {
      const ruleId = (input.placementRuleId ?? '').trim();
      if (!ruleId) return { ok: false, error: 'Pick the folder whose files move.' };
      const hours = Number(input.placementMinAgeHours ?? 0);
      if (!Number.isInteger(hours) || hours < 0 || hours > 87600) {
        return { ok: false, error: 'Hours unchanged must be a whole number from 0 to 87600.' };
      }
      const spec: Record<string, unknown> = { ruleId };
      if (hours > 0) spec.minAgeHours = hours;
      if (input.placementCloseFolder) {
        spec.closeFolder = true;
        if (input.placementStopNfsV3) spec.stopNfsV3 = true;
      }
      return { ok: true, spec };
    }

    case 'recycle.prune': {
      const shareName = (input.shareName ?? '').trim();
      if (!resolveSharePath(shares, shareName)) {
        return { ok: false, error: 'Select a valid share for recycle bin pruning.' };
      }
      const olderThanDays = Number(input.pruneOlderThanDays ?? 30);
      if (!Number.isFinite(olderThanDays) || olderThanDays <= 0) {
        return { ok: false, error: 'Retention days must be greater than 0.' };
      }
      return { ok: true, spec: { shareName, olderThanDays } };
    }

    case 'mirror.rclone': {
      const shareName = (input.shareName ?? '').trim();
      if (!resolveSharePath(shares, shareName)) {
        return { ok: false, error: 'Select a valid share to mirror.' };
      }
      const remoteName = (input.remoteName ?? '').trim();
      if (!remoteName) {
        return { ok: false, error: 'Select a configured cloud remote before creating a mirror job.' };
      }
      const destPath = (input.destPath ?? shareName).trim() || shareName;
      // Copy never deletes at the destination; sync deletes at most maxDelete files a run.
      const mode = input.mirrorMode === 'sync' ? 'sync' : 'copy';
      const spec: Record<string, unknown> = { shareName, remoteName, destPath, mode, dryRun: Boolean(input.dryRun) };
      if (mode === 'sync') spec.maxDelete = Math.max(0, Number(input.maxDelete ?? 50) || 0);
      return { ok: true, spec };
    }

    case 'backup.restic': {
      const shareName = (input.shareName ?? '').trim();
      const share = shares.find((s) => s.name === shareName);
      if (!share?.id || !share.path) {
        return {
          ok: false,
          error: 'Refresh the share list and select a backup source.',
        };
      }
      const repo = (input.backupRepo ?? '').trim();
      if (!repo) {
        return { ok: false, error: 'Repository URL or path is required for restic backups.' };
      }
      const keepDaily = Math.max(0, Number(input.keepDaily ?? 7) || 0);
      const keepWeekly = Math.max(0, Number(input.keepWeekly ?? 4) || 0);
      const keepMonthly = Math.max(0, Math.floor(Number(input.keepMonthly ?? 0) || 0));
      const spec: Record<string, unknown> = { repo, shareId: share.id, keepDaily, keepWeekly };
      if (input.backupProgram) spec.engine = input.backupProgram;
      if (keepMonthly > 0) spec.keepMonthly = keepMonthly;
      if (input.pruneEvery === 'week') spec.pruneEvery = 'week';
      if (input.backupExclude && input.backupExclude.length > 0) spec.exclude = [...input.backupExclude];
      if (input.backupSecretName) spec.secretName = input.backupSecretName;
      return { ok: true, spec };
    }

    case 'repl.send': {
      const shareName = (input.shareName ?? '').trim();
      if (!resolveSharePath(shares, shareName)) {
        return { ok: false, error: 'Select a valid share for snapshot replication.' };
      }
      const target = (input.replTarget ?? '').trim();
      if (!target) {
        return { ok: false, error: 'Destination dataset / pool is required for replication.' };
      }
      const sshHost = (input.replSshHost ?? '').trim();
      const keepOnCopy = Math.floor(Number(input.replKeepOnCopy ?? 14));
      if (!Number.isFinite(keepOnCopy) || keepOnCopy < 1 || keepOnCopy > 1000) {
        return { ok: false, error: 'Snapshots to keep on the copy must be 1 to 1000.' };
      }
      const spec: Record<string, unknown> = { shareName, target, keepOnCopy };
      if (sshHost) spec.sshHost = sshHost;
      return { ok: true, spec };
    }

    case 'backup.verify': {
      const repo = (input.backupRepo ?? '').trim();
      if (!repo) {
        return { ok: false, error: 'Repository URL or path is required for backup verification.' };
      }
      const verifyRandomFile = input.verifyRandomFile ?? true;
      const spec: Record<string, unknown> = { repo, verifyRandomFile };
      if (input.backupProgram) spec.engine = input.backupProgram;
      const readDataSubset = (input.verifyReadDataSubset ?? '').trim();
      if (readDataSubset) spec.readDataSubset = readDataSubset;
      if (input.verifyMaxSampleMB !== undefined) {
        const maxSampleMB = Number(input.verifyMaxSampleMB);
        if (!Number.isFinite(maxSampleMB) || maxSampleMB <= 0) {
          return { ok: false, error: 'Max sample size (MB) must be greater than 0.' };
        }
        spec.maxSampleMB = Math.floor(maxSampleMB);
      }
      const pingUrl = (input.verifyPingUrl ?? '').trim();
      if (pingUrl) {
        if (!/^https?:\/\//i.test(pingUrl)) {
          return { ok: false, error: 'Ping URL must start with http:// or https://.' };
        }
        spec.pingUrl = pingUrl;
      }
      return { ok: true, spec };
    }

    case 'backup.watch': {
      const tool = (input.watchTool ?? '').trim().toLowerCase();
      if (!['restic', 'borg', 'kopia', 'pbs'].includes(tool)) {
        return { ok: false, error: 'Select a valid backup tool (restic, borg, kopia, or pbs).' };
      }
      const repo = (input.watchRepo ?? input.backupRepo ?? '').trim();
      if (!repo) {
        return { ok: false, error: 'Repository URL or path is required for external backup monitoring.' };
      }
      if (repo.startsWith('-')) {
        return { ok: false, error: 'Repository URL or path cannot start with "-".' };
      }
      const maxAgeHours = Number(input.watchMaxAgeHours ?? 48);
      if (!Number.isFinite(maxAgeHours) || maxAgeHours <= 0) {
        return { ok: false, error: 'Max age (hours) must be greater than 0.' };
      }
      const spec: Record<string, unknown> = {
        tool,
        repo,
        maxAgeHours: Math.floor(maxAgeHours),
      };
      if (input.watchPaths && input.watchPaths.length > 0) spec.paths = [...input.watchPaths];
      const secretName = (input.watchSecretName ?? '').trim();
      if (secretName) spec.secretName = secretName;
      return { ok: true, spec };
    }

    case 'backup.pull.ssh': {
      const sshHost = (input.pullSshHost ?? '').trim();
      const hostErr = sshHostError(sshHost);
      if (hostErr) return { ok: false, error: hostErr };
      const port = Number(input.pullPort ?? 22);
      if (!Number.isInteger(port) || port < 1 || port > 65535) {
        return { ok: false, error: 'SSH port must be a whole number between 1 and 65535.' };
      }
      const remotePath = (input.pullRemotePath ?? '').trim();
      const remoteErr = remotePathError(remotePath);
      if (remoteErr) return { ok: false, error: remoteErr };
      const shareName = (input.shareName ?? '').trim();
      const sharePath = resolveSharePath(shares, shareName).replace(/\/+$/, '');
      if (!sharePath) {
        return { ok: false, error: 'Select the share that receives the pulled files.' };
      }
      const subdir = (input.pullDestSubdir ?? '').trim().replace(/^\/+|\/+$/g, '');
      if (subdir && subdir.split('/').some((seg) => !seg || seg === '.' || seg === '..')) {
        return { ok: false, error: 'Destination folder must be a plain path inside the share (no "..").' };
      }
      if (/[\x00-\x1f\x7f]/.test(subdir)) {
        return { ok: false, error: 'Destination folder cannot contain control characters.' };
      }
      const excludes = (input.pullExcludes ?? '')
        .split(/[\n,]/)
        .map((e) => e.trim())
        .filter(Boolean);
      if (excludes.some((e) => e.startsWith('-'))) {
        return { ok: false, error: 'Exclude patterns cannot start with "-".' };
      }
      const bandwidth = Number(input.pullBandwidthKbps ?? 0);
      if (!Number.isFinite(bandwidth) || bandwidth < 0) {
        return { ok: false, error: 'Bandwidth limit must be 0 (unlimited) or more KB/s.' };
      }
      const spec: Record<string, unknown> = {
        sshHost,
        port,
        remotePath,
        destPath: subdir ? `${sharePath}/${subdir}` : sharePath,
      };
      if (input.pullDelete) spec.delete = true;
      if (bandwidth > 0) spec.bandwidthKbps = Math.floor(bandwidth);
      if (excludes.length > 0) spec.excludes = excludes;
      return { ok: true, spec };
    }

    default:
      return { ok: false, error: `Unsupported job driver "${input.kind}".` };
  }
}

function memberReplacementRank(m: PoolMemberLike): number {
  const s = (m.state || '').trim().toLowerCase();
  if (s === 'faulted') return 0;
  if (s === 'degraded') return 1;
  if (s === 'offline') return 2;
  if (s !== 'online' && s !== 'spare') return 3;
  const errs = (m.readErr ?? 0) + (m.writeErr ?? 0) + (m.cksumErr ?? 0);
  if (s === 'online' && errs > 0) return 4;
  if (s === 'online') return 5;
  return 6; // spare
}

/**
 * Sorts pool members for the explicit disk replacement picker so faulted,
 * degraded, and offline disks always appear first (and are never guessed blindly).
 */
export function sortReplacementCandidates<T extends PoolMemberLike>(
  members: ReadonlyArray<T> | null | undefined,
): T[] {
  if (!members || members.length === 0) return [];
  return [...members].sort((a, b) => {
    const rankDiff = memberReplacementRank(a) - memberReplacementRank(b);
    if (rankDiff !== 0) return rankDiff;
    const errA = (a.readErr ?? 0) + (a.writeErr ?? 0) + (a.cksumErr ?? 0);
    const errB = (b.readErr ?? 0) + (b.writeErr ?? 0) + (b.cksumErr ?? 0);
    if (errA !== errB) return errB - errA;
    return a.name.localeCompare(b.name);
  });
}

// An item marked searchOnly (a docs page) is listed only once something is
// typed, so the empty palette stays the short list of places and actions.
export function filterPaletteItems<
  T extends { label: string; description?: string; keywords?: readonly string[]; searchOnly?: boolean },
>(items: readonly T[], query: string): T[] {
  const q = query.trim().toLowerCase();
  if (!q) return items.filter((item) => !item.searchOnly);
  return items.filter((item) => {
    const haystack = [item.label, item.description ?? '', ...(item.keywords ?? [])]
      .join(' ')
      .toLowerCase();
    return q.split(/\s+/).every((term) => haystack.includes(term));
  });
}

export function backupSource(spec: unknown, shares: ReadonlyArray<{ id?: string; name: string; path: string }>): string {
  if (!spec || typeof spec !== 'object') return 'Source unavailable';
  if ('shareId' in spec && spec.shareId) {
    const share = shares.find((s) => s.id === spec.shareId);
    return share ? `Follows ${share.name} · ${share.path}` : 'Source share unavailable';
  }
  if ('paths' in spec && Array.isArray(spec.paths)) return `Fixed path · ${spec.paths.join(', ')}`;
  return 'Source unavailable';
}

export function shareChangeMessage(
  share: { id: string; name: string; path: string },
  jobs: readonly JobLike[],
  nextPath?: string,
): string {
  const backups: string[] = [];
  const linked: string[] = [];
  const fixed: string[] = [];
  for (const { name, kind, spec } of jobs) {
    if (!spec || typeof spec !== 'object') continue;
    if (kind === 'backup.restic') {
      if ('shareId' in spec && spec.shareId === share.id) backups.push(name);
      else if ('paths' in spec && Array.isArray(spec.paths) && spec.paths.includes(share.path)) fixed.push(name);
    } else if ('shareName' in spec && typeof spec.shareName === 'string' && spec.shareName.toLowerCase() === share.name.toLowerCase()) {
      linked.push(name);
    }
  }
  if (nextPath) {
    const following = [...backups, ...linked];
    return [
      `Share ${nextPath} instead of ${share.path}. Files will not be moved.`,
      following.length && `Jobs that will use the new folder: ${following.join(', ')}.`,
      fixed.length && `Backups that will keep using ${share.path}: ${fixed.join(', ')}.`,
    ].filter(Boolean).join('\n\n');
  }
  return [
    `Sharing stops for ${share.path}. Files and existing backups stay in place.`,
    backups.length && `Backups that will stop: ${backups.join(', ')}. You can still restore them.`,
    linked.length && `Jobs that will be removed: ${linked.join(', ')}.`,
    fixed.length && `Fixed-path backups that will continue: ${fixed.join(', ')}.`,
  ].filter(Boolean).join('\n\n');
}

/**
 * True when a signed-in browser session has no admin console access and should
 * only see the member self-service page. Non-admin SSO logins are issued the
 * "viewer" role with no scopes (internal/auth CompleteOIDC), so every console
 * API call would 403; "member" is accepted too for forward compatibility.
 */
export function isSelfServiceSession(
  session: { authenticated?: boolean; role?: string } | null | undefined,
): boolean {
  return Boolean(session?.authenticated) && (session?.role ?? '') !== 'admin';
}

/**
 * Decide which quota (GiB) the share editor should send to
 * POST /api/v1/shares/{name}/quota after saving, or null to leave it alone.
 * The share API does not report the current quota, so an empty field means
 * "unchanged". On an existing share an explicit 0 clears the quota; on a new
 * share 0 means "no quota" and needs no call.
 */
export function quotaToApply(raw: unknown, editingExisting: boolean): number | null {
  if (raw === null || raw === undefined || (typeof raw === 'string' && raw.trim() === '')) return null;
  const n = Number(raw);
  if (!Number.isFinite(n) || n < 0) return null;
  const gb = Math.floor(n);
  if (gb === 0 && !editingExisting) return null;
  return gb;
}

export interface AlertRouteFields {
  chatId?: string;
  smtpFrom?: string;
  smtpTo?: string;
  smtpUsername?: string;
  failEndpoint?: string;
  appriseTag?: string;
  appriseUrls?: string;
  pushoverApiUrl?: string;
}

export type AlertRouteConfigResult =
  | { ok: true; config: Record<string, string> | undefined }
  | { ok: false; error: string };

/**
 * Build the `config` map an alert route kind needs to deliver
 * (internal/alerts deliver; checked by AlertRoute.Validate).
 */
export function buildAlertRouteConfig(kind: string, f: AlertRouteFields, existing?: Record<string, string>): AlertRouteConfigResult {
  // Retain same-kind options with no control in this form, such as TLS and heartbeat intervals.
  const config = { ...existing };
  const t = (v?: string) => (v ?? '').trim();
  switch (kind) {
    case 'telegram':
      if (!t(f.chatId)) return { ok: false, error: 'Telegram needs a chat ID.' };
      config.chatId = t(f.chatId);
      break;
    case 'smtp':
      if (!t(f.smtpFrom) || !t(f.smtpTo)) return { ok: false, error: 'SMTP needs From and To addresses.' };
      config.from = t(f.smtpFrom);
      config.to = t(f.smtpTo);
      if (t(f.smtpUsername)) config.username = t(f.smtpUsername);
      else delete config.username;
      break;
    case 'heartbeat':
      if (t(f.failEndpoint)) {
        if (!/^https?:\/\//i.test(t(f.failEndpoint))) return { ok: false, error: 'Failure URL must start with http:// or https://.' };
        config.failEndpoint = t(f.failEndpoint);
      }
      break;
    case 'pushover':
      if (t(f.pushoverApiUrl)) config.apiUrl = t(f.pushoverApiUrl);
      break;
    case 'apprise':
      if (t(f.appriseTag)) config.tag = t(f.appriseTag);
      else delete config.tag;
      if (t(f.appriseUrls)) config.urls = t(f.appriseUrls);
      break;
  }
  return { ok: true, config: Object.keys(config).length > 0 ? config : undefined };
}
