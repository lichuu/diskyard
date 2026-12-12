// Pure storage UI helpers & backend-contract validators — zero runtime dependencies
// so Node unit tests can import this module directly.

export type StorageAction =
  | 'create_pool'
  | 'add_disk'
  | 'attach_disk'
  | 'replace_disk'
  | 'readd_disk'
  | 'remove_disk'
  | 'wipe_disk'
  | 'scrub_pool'
  | 'sync_array'
  | 'fix_array'
  | 'destroy_pool'
  | 'export_pool'
  | 'import_pool';

export type StorageKind =
  | 'zfs'
  | 'btrfs'
  | 'mdadm'
  | 'lvm'
  | 'snapraid'
  | 'mergerfs'
  | 'disk';

export type CreatePoolKind = 'zfs' | 'btrfs' | 'mdadm' | 'lvm' | 'snapraid';
export type StorageFilesystem = 'ext4' | 'xfs';

export interface StorageDiskLike {
  name: string;
  path: string;
  byId?: string;
  sizeBytes: number;
  health?: string;
  inUseBy?: string;
  available: boolean;
}

export interface StoragePoolMemberLike {
  name: string;
  path?: string;
  state: string;
  readErr?: number;
  writeErr?: number;
  cksumErr?: number;
}

export interface StoragePoolLike {
  kind: string;
  name: string;
  state: string;
  mountpoint?: string;
  layout?: string;
  members?: StoragePoolMemberLike[] | null;
  canScrub?: boolean;
  canSync?: boolean;
  canModify?: boolean;
}

export interface StorageStepLike {
  description: string;
  program?: string;
  args?: string[] | null;
  op?: string;
  file?: string;
  text?: string;
  newText?: string;
  cancel?: string[] | null;
}

export interface StoragePlanLike {
  planId: string;
  action: string;
  kind: string;
  pool?: string;
  summary: string;
  destructive: boolean;
  confirmPhrase: string;
  warnings?: string[] | null;
  steps?: StorageStepLike[] | null;
  mountpoints?: string[] | null;
  expiresAt?: string;
}

export interface StorageOpPayload {
  action: StorageAction;
  kind: StorageKind;
  pool?: string;
  layout?: string;
  targetMember?: string;
  devices?: string[];
  parityDevices?: string[];
  filesystem?: StorageFilesystem;
  mountpoint?: string;
}

export interface StorageOpInput {
  action: StorageAction;
  kind: StorageKind;
  pool?: string;
  layout?: string;
  targetMember?: string;
  devices?: readonly string[];
  parityDevices?: readonly string[];
  filesystem?: string;
  mountpoint?: string;
}

export type StorageOpBuildResult =
  | { ok: true; body: StorageOpPayload }
  | { ok: false; error: string };

export interface PoolActionFlags {
  canSync: boolean;
  canScrub: boolean;
  canFix: boolean;
  canAddDisk: boolean;
  canAttachDisk: boolean;
  canReplaceDisk: boolean;
  canReaddDisk: boolean;
  canRemoveBranch: boolean;
  canExport: boolean;
  canDestroy: boolean;
  destroyLabel: string;
  destroyIsDanger: boolean;
}

export interface FormattedStorageStep {
  title: string;
  detail: string;
  kind: 'command' | 'op';
}

export const CREATE_POOL_KINDS: readonly CreatePoolKind[] = [
  'zfs',
  'btrfs',
  'mdadm',
  'lvm',
  'snapraid',
];

export const STORAGE_FILESYSTEMS: readonly StorageFilesystem[] = ['ext4', 'xfs'];

interface StorageOpSpec {
  layouts?: readonly string[];
  minDevices: number;
  maxDevices?: number; // undefined means no upper limit when minDevices > 0
  target?: boolean;
  optTarget?: boolean;
  branch?: boolean;
  parity?: boolean;
  fs?: boolean;
  mount?: boolean;
  noPool?: boolean;
}

// Mirrors internal/domain/storage.go storageOps.
const STORAGE_OPS: Record<StorageAction, Partial<Record<StorageKind, StorageOpSpec>>> = {
  create_pool: {
    zfs: { layouts: ['mirror', 'single', 'raidz1', 'raidz2', 'raidz3'], minDevices: 1, mount: true },
    btrfs: { layouts: ['raid1', 'single', 'raid1c3', 'raid1c4', 'raid10'], minDevices: 1, mount: true },
    mdadm: { layouts: ['raid1', 'raid5', 'raid6', 'raid10'], minDevices: 2, fs: true, mount: true },
    lvm: { layouts: ['linear'], minDevices: 1, fs: true, mount: true },
    snapraid: { minDevices: 1, parity: true, fs: true, mount: true },
  },
  add_disk: {
    zfs: { layouts: ['mirror', 'single', 'raidz1', 'raidz2', 'raidz3'], minDevices: 1 },
    btrfs: { minDevices: 1 },
    mdadm: { layouts: ['grow', 'spare'], minDevices: 1, maxDevices: 1 },
    lvm: { minDevices: 1 },
    snapraid: { minDevices: 1, maxDevices: 1, fs: true },
    mergerfs: { minDevices: 1, maxDevices: 1, fs: true },
  },
  attach_disk: {
    zfs: { minDevices: 1, maxDevices: 1, target: true },
  },
  replace_disk: {
    zfs: { minDevices: 1, maxDevices: 1, target: true },
    btrfs: { minDevices: 1, maxDevices: 1, target: true },
    mdadm: { minDevices: 1, maxDevices: 1, target: true },
    snapraid: { minDevices: 1, maxDevices: 1, target: true, fs: true },
  },
  readd_disk: {
    mdadm: { minDevices: 1, maxDevices: 1 },
  },
  remove_disk: {
    mergerfs: { minDevices: 0, maxDevices: 0, branch: true },
  },
  wipe_disk: {
    disk: { minDevices: 1, maxDevices: 1, noPool: true },
  },
  scrub_pool: {
    zfs: { minDevices: 0, maxDevices: 0 },
    btrfs: { minDevices: 0, maxDevices: 0, mount: true },
    mdadm: { minDevices: 0, maxDevices: 0 },
    snapraid: { minDevices: 0, maxDevices: 0 },
  },
  sync_array: {
    snapraid: { minDevices: 0, maxDevices: 0 },
  },
  fix_array: {
    snapraid: { minDevices: 0, maxDevices: 0, optTarget: true },
  },
  destroy_pool: {
    zfs: { minDevices: 0, maxDevices: 0 },
    btrfs: { minDevices: 0, maxDevices: 0 },
    mdadm: { minDevices: 0, maxDevices: 0 },
    lvm: { minDevices: 0, maxDevices: 0 },
    mergerfs: { minDevices: 0, maxDevices: 0 },
  },
  export_pool: {
    zfs: { minDevices: 0, maxDevices: 0 },
  },
  import_pool: {
    zfs: { minDevices: 0, maxDevices: 0 },
  },
};

const POOL_NAME_RE = /^[A-Za-z][A-Za-z0-9._-]{0,62}$/;
const MD_ARRAY_NAME_RE = /^md[0-9]{1,4}$/;
const ZFS_RESERVED_NAME_RE = /^(mirror|raidz|draid|spare|log|cache|special|dedup)|^c[0-9]/;
const SNAPRAID_DISK_NAME_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$/;
const TARGET_MEMBER_RE = /^[A-Za-z0-9_/][A-Za-z0-9._:/+-]{0,254}$/;
const DEV_PATH_RE = /^\/dev\/[A-Za-z0-9._:/+-]+$/;
const SNAPRAID_PARITY_NAME_RE = /^(?:[2-6]-)?parity$/i;

const ZFS_MIN_DISKS: Record<string, number> = {
  single: 1,
  mirror: 2,
  raidz1: 3,
  raidz2: 4,
  raidz3: 5,
};

const BTRFS_MIN_DISKS: Record<string, number> = {
  single: 1,
  raid1: 2,
  raid1c3: 3,
  raid1c4: 4,
  raid10: 4,
};

const MD_MIN_DISKS: Record<string, number> = {
  raid1: 2,
  raid5: 3,
  raid6: 4,
  raid10: 4,
};

export function storageLayoutsFor(action: StorageAction, kind: string): readonly string[] {
  const op = STORAGE_OPS[action]?.[kind as StorageKind];
  return op?.layouts ?? [];
}

export function defaultLayoutFor(action: StorageAction, kind: string): string {
  return storageLayoutsFor(action, kind)[0] ?? '';
}

export function actionAcceptsFilesystem(action: StorageAction, kind: string): boolean {
  return Boolean(STORAGE_OPS[action]?.[kind as StorageKind]?.fs);
}

export function actionAcceptsMountpoint(action: StorageAction, kind: string): boolean {
  return Boolean(STORAGE_OPS[action]?.[kind as StorageKind]?.mount);
}

export function defaultMountpointFor(kind: string, poolName: string): string {
  const clean = poolName.trim() || (kind === 'mdadm' ? 'md0' : 'archive');
  return kind === 'snapraid' ? `/srv/${clean}` : `/mnt/${clean}`;
}

export function layoutDiskRequirement(
  action: StorageAction,
  kind: string,
  layout: string,
): { min: number; max?: number; exact?: number } {
  const op = STORAGE_OPS[action]?.[kind as StorageKind];
  if (!op) return { min: 0, max: 0 };
  if (action === 'create_pool') {
    if (kind === 'zfs') {
      if (layout === 'single') return { min: 1, max: 1, exact: 1 };
      return { min: ZFS_MIN_DISKS[layout] ?? op.minDevices };
    }
    if (kind === 'btrfs') {
      return { min: BTRFS_MIN_DISKS[layout] ?? op.minDevices };
    }
    if (kind === 'mdadm') {
      return { min: MD_MIN_DISKS[layout] ?? op.minDevices };
    }
  }
  if (action === 'add_disk' && kind === 'zfs') {
    return { min: ZFS_MIN_DISKS[layout] ?? op.minDevices };
  }
  return { min: op.minDevices, max: op.maxDevices };
}

export function validatePoolName(kind: string, raw: string): string {
  const name = raw.trim();
  if (!POOL_NAME_RE.test(name)) {
    if (kind === 'mdadm') {
      return 'An mdadm array must be named md followed by digits (e.g. md0, md100).';
    }
    return 'Pool name must start with a letter and contain only letters, digits, ".", "_" or "-".';
  }
  if (kind === 'mdadm' && !MD_ARRAY_NAME_RE.test(name)) {
    return `An mdadm array must be named md and a number (md0 to md9999), not "${name}".`;
  }
  if (kind === 'zfs' && ZFS_RESERVED_NAME_RE.test(name)) {
    return `"${name}" is a reserved ZFS name.`;
  }
  return '';
}

export function validateDevPath(raw: string): string {
  const dev = raw.trim();
  if (!DEV_PATH_RE.test(dev) || dev.split('/').includes('..')) {
    return `Invalid device path "${dev}".`;
  }
  return '';
}

export function validateMountpoint(raw: string): string {
  const mp = raw.trim();
  if (!mp) return '';
  if (!mp.startsWith('/')) return 'Mountpoint must be an absolute path starting with "/".';
  if (mp === '/') return 'Mountpoint cannot be "/".';
  if (/[\s\x00-\x1f\x7f\\#"']/.test(mp)) {
    return 'Mountpoint cannot contain spaces, quotes, backslashes, or "#".';
  }
  if (mp.split('/').includes('..')) {
    return 'Mountpoint cannot contain "..".';
  }
  return '';
}

export function validateTargetMember(raw: string): string {
  const m = raw.trim();
  if (!m) return 'Select or enter a target member.';
  if (!TARGET_MEMBER_RE.test(m)) return `Invalid target member "${m}".`;
  if (m.startsWith('/') && !DEV_PATH_RE.test(m)) {
    return `Target member "${m}" must be a /dev path.`;
  }
  if (m.split('/').includes('..')) {
    return `Invalid target member "${m}".`;
  }
  return '';
}

export function validateMergerfsBranch(raw: string): string {
  const b = raw.trim();
  if (!b || !b.startsWith('/') || b === '/' || /[\s\x00-\x1f\x7f\\#:,=]/.test(b) || b.split('/').includes('..')) {
    return `Invalid mergerfs branch "${b}".`;
  }
  return '';
}

export function validateSnapRAIDDiskName(raw: string): string {
  const n = raw.trim();
  if (!n) return '';
  if (!SNAPRAID_DISK_NAME_RE.test(n)) {
    return `Invalid SnapRAID data disk name "${n}".`;
  }
  return '';
}

/** Matches internal/driver/inventory.go poolLabel. */
export function poolLabel(p: Pick<StoragePoolLike, 'kind' | 'name'>): string {
  switch (p.kind) {
    case 'zfs':
      return `ZFS pool ${p.name}`;
    case 'btrfs':
      return `Btrfs filesystem ${p.name}`;
    case 'mdadm':
      return `mdadm array ${p.name}`;
    case 'lvm':
      return `LVM volume group ${p.name}`;
    case 'snapraid':
      return 'SnapRAID array';
    case 'mergerfs':
      return `mergerfs pool ${p.name}`;
    default:
      return `${p.kind} ${p.name}`;
  }
}

function splitUsageReasons(inUseBy?: string): string[] {
  if (!inUseBy) return [];
  return inUseBy
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);
}

/**
 * True when a disk is not actively in use by the OS, swap, a live mount,
 * or any currently imported/active pool. Disks with only leftover partitions
 * or unmounted filesystem/RAID/ZFS signatures ARE wipe-eligible so the user
 * can clear them before adding them to a pool.
 */
export function canWipeDisk(
  disk: Pick<StorageDiskLike, 'available' | 'inUseBy' | 'health'>,
  pools: readonly Pick<StoragePoolLike, 'kind' | 'name'>[] = [],
): boolean {
  if (disk.available) return true;
  const reasons = splitUsageReasons(disk.inUseBy);
  if (reasons.length === 0) {
    // No usage reasons, e.g. failing or read-only disk; allow wipe only if not failing.
    return disk.health !== 'failing';
  }
  const activePoolLabels = new Set(pools.map((p) => poolLabel(p).toLowerCase()));
  for (const r of reasons) {
    const low = r.toLowerCase();
    if (low === 'the operating system' || low === 'swap' || low.startsWith('mounted at ')) {
      return false;
    }
    if (activePoolLabels.has(low)) {
      return false;
    }
  }
  return true;
}

/**
 * Candidate disks for mdadm `readd_disk`: former members are not blank (they carry
 * a `linux_raid_member` superblock), so we exclude only OS, swap, mounted, and
 * disks belonging to other active pools.
 */
export function canReaddCandidateDisk(
  disk: Pick<StorageDiskLike, 'available' | 'inUseBy' | 'health'>,
  pools: readonly Pick<StoragePoolLike, 'kind' | 'name'>[] = [],
  targetPoolName = '',
): boolean {
  if (disk.health === 'failing') return false;
  const reasons = splitUsageReasons(disk.inUseBy);
  const otherPoolLabels = new Set(
    pools
      .filter((p) => !(p.kind === 'mdadm' && p.name === targetPoolName))
      .map((p) => poolLabel(p).toLowerCase()),
  );
  for (const r of reasons) {
    const low = r.toLowerCase();
    if (low === 'the operating system' || low === 'swap' || low.startsWith('mounted at ')) {
      return false;
    }
    if (otherPoolLabels.has(low)) {
      return false;
    }
  }
  return true;
}

/** Returns only SnapRAID data disks (excluding parity / 2-parity / ... entries). */
export function snapRAIDDataMembers<T extends StoragePoolMemberLike>(
  pool: Pick<StoragePoolLike, 'kind' | 'members'> | null | undefined,
): T[] {
  if (!pool || pool.kind !== 'snapraid') return [];
  return ((pool.members ?? []) as T[]).filter(
    (m) => !SNAPRAID_PARITY_NAME_RE.test((m.name || '').trim()),
  );
}

/** Determines which backend-supported storage actions are eligible for a given pool. */
export function poolActions(pool: StoragePoolLike): PoolActionFlags {
  const kind = pool.kind;
  const members = pool.members ?? [];
  const state = (pool.state || '').toLowerCase();
  const layout = (pool.layout || '').toLowerCase();

  const canSync = kind === 'snapraid' && Boolean(pool.canSync);
  const canScrub =
    Boolean(pool.canScrub) && ['zfs', 'btrfs', 'mdadm', 'snapraid'].includes(kind);
  const canFix = kind === 'snapraid';
  const canAddDisk = ['zfs', 'btrfs', 'mdadm', 'lvm', 'snapraid', 'mergerfs'].includes(kind);
  const canAttachDisk = kind === 'zfs' && members.length > 0;
  const canReplaceDisk =
    (['zfs', 'btrfs', 'mdadm'].includes(kind) &&
      !(kind === 'mdadm' && (layout === 'raid0' || layout === 'linear')) &&
      (members.length > 0 || state === 'degraded')) ||
    (kind === 'snapraid' && snapRAIDDataMembers(pool).length > 0);
  const canReaddDisk =
    kind === 'mdadm' &&
    (state === 'degraded' ||
      members.some((m) => {
        const ms = (m.state || '').toLowerCase();
        return ms !== 'online' && ms !== 'spare';
      }));
  const canRemoveBranch = kind === 'mergerfs' && members.length >= 2;
  const canExport = kind === 'zfs';
  const canDestroy = ['zfs', 'btrfs', 'mdadm', 'lvm', 'mergerfs'].includes(kind);

  return {
    canSync,
    canScrub,
    canFix,
    canAddDisk,
    canAttachDisk,
    canReplaceDisk,
    canReaddDisk,
    canRemoveBranch,
    canExport,
    canDestroy,
    destroyLabel: kind === 'mergerfs' ? 'Remove Pool' : 'Destroy',
    destroyIsDanger: kind !== 'mergerfs',
  };
}

/**
 * Builds and validates a `POST /api/v1/storage/plan` request body matching
 * `internal/domain/storage.go` (`StorageOpRequest.Validate`) and
 * `internal/driver/storage_plan.go`. Disallowed fields are never included.
 */
export function buildStorageOpRequest(
  input: StorageOpInput,
  disks: readonly StorageDiskLike[] = [],
): StorageOpBuildResult {
  const op = STORAGE_OPS[input.action]?.[input.kind];
  if (!op) {
    return { ok: false, error: `${input.action} is not supported for ${input.kind}.` };
  }

  const body: StorageOpPayload = {
    action: input.action,
    kind: input.kind,
  };

  // Pool name
  const pool = (input.pool ?? '').trim();
  if (op.noPool) {
    if (pool) return { ok: false, error: `${input.action} does not take a pool name.` };
  } else {
    const poolErr = validatePoolName(input.kind, pool);
    if (poolErr) return { ok: false, error: poolErr };
    body.pool = pool;
  }

  // Layout
  let effectiveLayout = '';
  if (op.layouts && op.layouts.length > 0) {
    const chosen = (input.layout ?? '').trim() || op.layouts[0];
    if (!op.layouts.includes(chosen)) {
      return {
        ok: false,
        error: `Layout "${chosen}" is not valid for ${input.action} (${input.kind}). Allowed: ${op.layouts.join(', ')}.`,
      };
    }
    effectiveLayout = chosen;
    body.layout = chosen;
  }

  // Devices
  const devices = (input.devices ?? []).map((d) => d.trim()).filter(Boolean);
  const req = layoutDiskRequirement(input.action, input.kind, effectiveLayout);
  if (req.exact !== undefined && devices.length !== req.exact) {
    return {
      ok: false,
      error: `A ${effectiveLayout} ${input.kind.toUpperCase()} pool takes exactly ${req.exact} disk.`,
    };
  }
  if (devices.length < req.min) {
    const label = effectiveLayout ? `${effectiveLayout} layout` : `${input.action} (${input.kind})`;
    return {
      ok: false,
      error: `${label} needs at least ${req.min} disk${req.min === 1 ? '' : 's'}.`,
    };
  }
  if (req.max !== undefined && devices.length > req.max) {
    return {
      ok: false,
      error: `${input.action} (${input.kind}) takes at most ${req.max} device${req.max === 1 ? '' : 's'}.`,
    };
  }

  // Parity devices (create_pool snapraid)
  const parityDevices = (input.parityDevices ?? []).map((d) => d.trim()).filter(Boolean);
  if (op.parity) {
    if (parityDevices.length < 1 || parityDevices.length > 6) {
      return { ok: false, error: 'A SnapRAID array needs 1 to 6 parity disks.' };
    }
  }

  // Validate all device paths and check for duplicates across devices + parityDevices
  const seen = new Set<string>();
  for (const dev of [...devices, ...(op.parity ? parityDevices : [])]) {
    const devErr = validateDevPath(dev);
    if (devErr) return { ok: false, error: devErr };
    if (seen.has(dev)) {
      return { ok: false, error: `Device ${dev} is selected more than once.` };
    }
    seen.add(dev);
  }

  if (devices.length > 0) body.devices = devices;
  if (op.parity) {
    body.parityDevices = parityDevices;
    if (disks.length > 0) {
      const byPath = new Map(disks.map((d) => [d.path, d]));
      let largestData = 0;
      for (const dev of devices) {
        const d = byPath.get(dev);
        if (d && d.sizeBytes > largestData) largestData = d.sizeBytes;
      }
      if (largestData > 0) {
        for (const pDev of parityDevices) {
          const pd = byPath.get(pDev);
          if (pd && pd.sizeBytes > 0 && pd.sizeBytes < largestData) {
            return {
              ok: false,
              error: `Parity disk ${pd.name} (${pd.path}) is smaller than the largest data disk; each parity disk must be at least as large.`,
            };
          }
        }
      }
    }
  }

  // Target member / branch
  const targetMember = (input.targetMember ?? '').trim();
  if (op.branch) {
    const brErr = validateMergerfsBranch(targetMember);
    if (brErr) return { ok: false, error: brErr };
    body.targetMember = targetMember;
  } else if (op.target) {
    const tgtErr = validateTargetMember(targetMember);
    if (tgtErr) return { ok: false, error: tgtErr };
    body.targetMember = targetMember;
  } else if (op.optTarget && targetMember) {
    const snErr = validateSnapRAIDDiskName(targetMember);
    if (snErr) return { ok: false, error: snErr };
    body.targetMember = targetMember;
  }

  // Filesystem
  const fs = (input.filesystem ?? '').trim().toLowerCase();
  if (op.fs && fs) {
    if (fs !== 'ext4' && fs !== 'xfs') {
      return { ok: false, error: `Filesystem must be ext4 or xfs, not "${fs}".` };
    }
    body.filesystem = fs;
  }

  // Mountpoint
  const mp = (input.mountpoint ?? '').trim();
  if (op.mount && mp) {
    const mpErr = validateMountpoint(mp);
    if (mpErr) return { ok: false, error: mpErr };
    body.mountpoint = mp;
  }

  return { ok: true, body };
}

/** Removes any selected device paths that are no longer in the eligible list. */
export function pruneSelectedPaths(
  selected: readonly string[],
  eligiblePaths: readonly string[],
): string[] {
  const allowed = new Set(eligiblePaths);
  return selected.filter((p) => allowed.has(p));
}

/**
 * Keeps the current target member selection if still present in `members` (or
 * if `allowCustom` is true and non-empty), otherwise falls back to the first member.
 */
export function reconcileMemberSelection(
  current: string,
  memberIds: readonly string[],
  allowCustom = false,
): string {
  if (current && memberIds.includes(current)) return current;
  if (allowCustom && current.trim()) return current;
  return memberIds[0] ?? '';
}

/** Formats a StorageStep (either external program or internal diskyardd op) for human review. */
export function formatStorageStep(step: StorageStepLike): FormattedStorageStep {
  const title = step.description || 'Execute step';
  if (step.op) {
    const file = step.file || '';
    const text = step.text || '';
    const newText = step.newText || '';
    switch (step.op) {
      case 'mkdir':
        return { title, detail: `mkdir ${file}`, kind: 'op' };
      case 'append':
        return { title, detail: `append to ${file}:\n${text}`, kind: 'op' };
      case 'remove':
        return { title, detail: `remove from ${file}:\n- ${text}`, kind: 'op' };
      case 'replace':
        return { title, detail: `edit ${file}:\n- ${text}\n+ ${newText}`, kind: 'op' };
      case 'copy':
        return { title, detail: `copy ${text} -> ${file}`, kind: 'op' };
      case 'branches':
        return { title, detail: `mergerfs branches (${file}): ${text}`, kind: 'op' };
      case 'await': {
        const kind = step.program || 'pool';
        const mode = (step.args ?? []).join(' ');
        return {
          title,
          detail: `wait for ${kind}${mode ? ` ${mode}` : ''} on ${text || file}`.trim(),
          kind: 'op',
        };
      }
      case 'result':
        return {
          title,
          detail: `report ${step.program || 'scrub'} result${file ? ` for ${file}` : ''}`,
          kind: 'op',
        };
      default: {
        const parts = [step.op, file, text].filter(Boolean);
        return { title, detail: parts.join(' '), kind: 'op' };
      }
    }
  }
  const cmd = [step.program, ...(step.args ?? [])].filter(Boolean).join(' ');
  return { title, detail: cmd || '(no command)', kind: 'command' };
}

export function isPlanExpired(
  plan: Pick<StoragePlanLike, 'expiresAt'> | null | undefined,
  nowMs = Date.now(),
): boolean {
  if (!plan?.expiresAt) return false;
  const ts = Date.parse(plan.expiresAt);
  if (!Number.isFinite(ts)) return false;
  return nowMs >= ts;
}

export function planRequiresTypedPhrase(
  plan: Pick<StoragePlanLike, 'destructive'> | null | undefined,
): boolean {
  return Boolean(plan?.destructive);
}

export function canExecutePlan(
  plan: Pick<StoragePlanLike, 'destructive' | 'confirmPhrase' | 'expiresAt'> | null | undefined,
  confirmInput: string,
  nowMs = Date.now(),
): boolean {
  if (!plan) return false;
  if (isPlanExpired(plan, nowMs)) return false;
  if (plan.destructive) {
    return confirmInput.trim() === plan.confirmPhrase;
  }
  return true;
}
