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
  | 'balance_pool'
  | 'sync_array'
  | 'fix_array'
  | 'destroy_pool'
  | 'export_pool'
  | 'import_pool'
  | 'adopt_disk'
  | 'release_disk';

export type StorageKind =
  | 'zfs'
  | 'btrfs'
  | 'mdadm'
  | 'lvm'
  | 'snapraid'
  | 'mergerfs'
  | 'disk';

export type CreatePoolKind = 'zfs' | 'btrfs' | 'mdadm' | 'lvm' | 'snapraid' | 'mergerfs';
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
  activity?: { what?: string } | null;
  allocation?: { metadataLow?: boolean } | null;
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
  disks?: PlanDiskLike[] | null;
  expiresAt?: string;
}

/** A disk a plan formats ("erased") or keeps as it is ("kept"). */
export interface PlanDiskLike {
  device: string;
  model?: string;
  serial?: string;
  sizeBytes: number;
  role: string;
  fate: string;
  mountpoint?: string;
}

export interface StorageOpPayload {
  action: StorageAction;
  kind: StorageKind;
  pool?: string;
  layout?: string;
  targetMember?: string;
  targetMembers?: string[];
  devices?: string[];
  parityDevices?: string[];
  branches?: string[];
  filesystem?: StorageFilesystem;
  mountpoint?: string;
  keep?: string[];
  compression?: string;
}

export interface StorageOpInput {
  action: StorageAction;
  kind: StorageKind;
  pool?: string;
  layout?: string;
  targetMember?: string;
  targetMembers?: readonly string[];
  devices?: readonly string[];
  parityDevices?: readonly string[];
  branches?: readonly string[];
  filesystem?: string;
  mountpoint?: string;
  keep?: readonly string[];
  compression?: string;
}

export interface SnapRAIDReplacePair {
  member: string;
  device: string;
}

export interface SnapRAIDRecoveryAssessment {
  totalParityCount: number;
  healthyParityCount: number;
  maxRecoverable: number;
  degradedDataMembers: string[];
  degradedParityMembers: string[];
  warnings: string[];
  blockers: string[];
}

export type StorageOpBuildResult =
  | { ok: true; body: StorageOpPayload }
  | { ok: false; error: string };

export interface PoolActionFlags {
  canSync: boolean;
  canScrub: boolean;
  canBalance: boolean;
  balanceAdvised: boolean;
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
  'mergerfs',
];

export const STORAGE_FILESYSTEMS: readonly StorageFilesystem[] = ['ext4', 'xfs'];

interface StorageOpSpec {
  layouts?: readonly string[];
  minDevices: number;
  maxDevices?: number; // undefined means no upper limit when minDevices > 0
  target?: boolean;
  multiTarget?: boolean;
  optTarget?: boolean;
  branch?: boolean;
  branches?: boolean; // uses branches: string[] instead of devices
  altBranch?: boolean; // accepts either devices or branches: string[] (mutually exclusive)
  minBranches?: number;
  maxBranches?: number;
  parity?: boolean;
  fs?: boolean;
  mount?: boolean;
  requireMount?: boolean;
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
    mergerfs: { minDevices: 0, maxDevices: 0, branches: true, minBranches: 1, mount: true, requireMount: true },
  },
  add_disk: {
    zfs: { layouts: ['mirror', 'single', 'raidz1', 'raidz2', 'raidz3'], minDevices: 1 },
    btrfs: { minDevices: 1 },
    mdadm: { layouts: ['grow', 'spare'], minDevices: 1, maxDevices: 1 },
    lvm: { minDevices: 1 },
    snapraid: { minDevices: 1, maxDevices: 1, fs: true },
    mergerfs: { minDevices: 1, maxDevices: 1, altBranch: true, minBranches: 1, maxBranches: 1, fs: true },
  },
  attach_disk: {
    zfs: { minDevices: 1, maxDevices: 1, target: true },
  },
  replace_disk: {
    zfs: { minDevices: 1, maxDevices: 1, target: true },
    btrfs: { minDevices: 1, maxDevices: 1, target: true },
    mdadm: { minDevices: 1, maxDevices: 1, target: true },
    snapraid: { minDevices: 1, maxDevices: 6, target: true, multiTarget: true, fs: true },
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
  balance_pool: {
    btrfs: { minDevices: 0, maxDevices: 0 },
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
  adopt_disk: {
    disk: { layouts: ['readonly', 'readwrite'], minDevices: 1, maxDevices: 1, noPool: true, mount: true },
  },
  release_disk: {
    disk: { minDevices: 1, maxDevices: 1, noPool: true, mount: true },
  },
};

const BTRFS_COMPRESSION_RE = /^(zstd(:([1-9]|1[0-5]))?|zlib(:[1-9])?|lzo)$/;

const POOL_NAME_RE = /^[A-Za-z][A-Za-z0-9._-]{0,62}$/;
const MD_ARRAY_NAME_RE = /^md[0-9]{1,4}$/;
const ZFS_RESERVED_NAME_RE = /^(mirror|raidz|draid|spare|log|cache|special|dedup)|^c[0-9]/;
const SNAPRAID_DISK_NAME_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$/;
const TARGET_MEMBER_RE = /^[A-Za-z0-9_/][A-Za-z0-9._:/+-]{0,254}$/;
const DEV_PATH_RE = /^\/dev\/[A-Za-z0-9._:/+-]+$/;
const SNAPRAID_PARITY_NAME_RE = /^(?:[2-6]-)?parity$|^z-parity$/i;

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
  return kind === 'snapraid' || kind === 'mergerfs' ? `/srv/${clean}` : `/mnt/${clean}`;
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

/** Returns the canonical target identifier for a pool member based on pool kind. */
export function memberSelectionId(
  poolKind: string,
  member: Pick<StoragePoolMemberLike, 'name' | 'path'>,
): string {
  if (poolKind === 'snapraid') return (member.name || '').trim();
  return (member.path || member.name || '').trim();
}

/** Returns only SnapRAID data disks (excluding parity / 2-parity / z-parity entries). */
export function snapRAIDDataMembers<T extends StoragePoolMemberLike>(
  pool: Pick<StoragePoolLike, 'kind' | 'members'> | null | undefined,
): T[] {
  if (!pool || pool.kind !== 'snapraid') return [];
  return ((pool.members ?? []) as T[]).filter(
    (m) => !SNAPRAID_PARITY_NAME_RE.test((m.name || '').trim()),
  );
}

/** Returns only SnapRAID parity disks (parity, 2-parity..6-parity, z-parity). */
export function snapRAIDParityMembers<T extends StoragePoolMemberLike>(
  pool: Pick<StoragePoolLike, 'kind' | 'members'> | null | undefined,
): T[] {
  if (!pool || pool.kind !== 'snapraid') return [];
  return ((pool.members ?? []) as T[]).filter((m) =>
    SNAPRAID_PARITY_NAME_RE.test((m.name || '').trim()),
  );
}

function isMemberOnline(m: Pick<StoragePoolMemberLike, 'state'>): boolean {
  return (m.state || '').trim().toLowerCase() === 'online';
}

/**
 * Assesses SnapRAID data-disk recovery eligibility, parity capacity, and
 * user-facing warnings/blockers for replacing 1 or 2 data disks.
 */
export function snapRAIDRecoveryAssessment(
  pool: Pick<StoragePoolLike, 'kind' | 'members'> | null | undefined,
  pairs: readonly SnapRAIDReplacePair[] = [],
): SnapRAIDRecoveryAssessment {
  const data = snapRAIDDataMembers(pool);
  const parity = snapRAIDParityMembers(pool);
  const totalParityCount = parity.length;
  const healthyParity = parity.filter(isMemberOnline);
  const healthyParityCount = healthyParity.length;
  const degradedParityMembers = parity.filter((m) => !isMemberOnline(m)).map((m) => m.name);
  const degradedDataMembers = data.filter((m) => !isMemberOnline(m)).map((m) => m.name);
  const maxRecoverable = Math.min(2, totalParityCount, data.length);

  const warnings: string[] = [];
  const blockers: string[] = [];

  if (totalParityCount === 0) {
    blockers.push('This SnapRAID array has no configured parity disks and cannot rebuild data disks.');
  }
  if (pairs.length >= 2 && totalParityCount < 2) {
    blockers.push(
      `Replacing 2 data disks at once requires at least 2 parity disks (this array has ${totalParityCount}).`,
    );
  }
  const missing = degradedDataMembers.filter(name => !pairs.some(p => p.member === name));
  if (missing.length) blockers.push("Include all missing disks in this recovery. Missing: " + missing.join(', '));
  if (degradedParityMembers.length > 0) {
    blockers.push(
      `Parity disk${degradedParityMembers.length === 1 ? '' : 's'} ${degradedParityMembers.join(', ')} ${degradedParityMembers.length === 1 ? 'is' : 'are'} not online. Parity must be healthy and mounted to rebuild data disks.`,
    );
  }
  if (degradedDataMembers.length > healthyParityCount && degradedDataMembers.length > 0) {
    warnings.push(
      `${degradedDataMembers.length} data disk${degradedDataMembers.length === 1 ? '' : 's'} (${degradedDataMembers.join(', ')}) ${degradedDataMembers.length === 1 ? 'is' : 'are'} unhealthy, which exceeds the ${healthyParityCount} online parity disk${healthyParityCount === 1 ? '' : 's'}. SnapRAID can only recover as many simultaneously failed data disks as it has healthy parity disks.`,
    );
  }

  const byName = new Map(data.map((m) => [m.name, m]));
  const onlineSelected = pairs
    .map((p) => p.member.trim())
    .filter((name) => {
      const m = byName.get(name);
      return m ? isMemberOnline(m) : false;
    });
  if (onlineSelected.length > 0) {
    warnings.push(
      `Selected data disk${onlineSelected.length === 1 ? '' : 's'} ${onlineSelected.join(', ')} ${onlineSelected.length === 1 ? 'is' : 'are'} currently online. Replacing ${onlineSelected.length === 1 ? 'it' : 'them'} will unmount the existing filesystem, format the replacement disk${onlineSelected.length === 1 ? '' : 's'}, and rebuild from parity.`,
    );
  }

  if (pairs.length >= 2) {
    warnings.push(
      'Both replacement disks will be formatted and rebuilt together from dual parity. Do not run SnapRAID Sync before both failed disks are recovered.',
    );
  } else {
    warnings.push(
      'The replacement disk will be formatted and all existing data on it erased. Files changed since the last SnapRAID Sync cannot be rebuilt from parity.',
    );
  }

  return {
    totalParityCount,
    healthyParityCount,
    maxRecoverable,
    degradedDataMembers,
    degradedParityMembers,
    warnings,
    blockers,
  };
}

/**
 * Builds a SnapRAID `replace_disk` StorageOpInput from explicit member-to-device
 * pairs: 1 pair uses `targetMember` (existing single contract), 2+ pairs use
 * ordered `targetMembers` paired 1-to-1 with `devices` (never both).
 */
export function buildSnapRAIDReplaceInput(
  poolName: string,
  pairs: readonly SnapRAIDReplacePair[],
  filesystem?: string,
): StorageOpInput {
  const cleaned = pairs.map((p) => ({
    member: p.member.trim(),
    device: p.device.trim(),
  }));
  if (cleaned.length <= 1) {
    const first = cleaned[0];
    return {
      action: 'replace_disk',
      kind: 'snapraid',
      pool: poolName,
      targetMember: first?.member ?? '',
      devices: first?.device ? [first.device] : [],
      filesystem,
    };
  }
  return {
    action: 'replace_disk',
    kind: 'snapraid',
    pool: poolName,
    targetMembers: cleaned.map((p) => p.member),
    devices: cleaned.map((p) => p.device).filter(Boolean),
    filesystem,
  };
}

/**
 * The replacements a SnapRAID replace form starts with: its failed data
 * disks, at most two, each with no new disk picked.
 */
export function initialSnapRAIDReplacePairs(
  pool: Pick<StoragePoolLike, 'kind' | 'members'> | null | undefined,
): SnapRAIDReplacePair[] {
  const failed = snapRAIDRecoveryAssessment(pool).degradedDataMembers;
  return (failed.length ? failed.slice(0, 2) : ['']).map((member) => ({ member, device: '' }));
}

/**
 * Switches a SnapRAID replace form between one and two replacements. It
 * never picks a new disk. A second old disk is filled in only when it is
 * the one other failed data disk.
 */
export function resizeSnapRAIDReplacePairs(
  pool: Pick<StoragePoolLike, 'kind' | 'members'> | null | undefined,
  pairs: readonly SnapRAIDReplacePair[],
  count: 1 | 2,
): SnapRAIDReplacePair[] {
  const first = pairs[0] ?? { member: '', device: '' };
  if (count === 1) return [{ ...first }];
  if (pairs.length >= 2) return pairs.slice(0, 2).map((p) => ({ ...p }));
  const others = snapRAIDRecoveryAssessment(pool).degradedDataMembers.filter((m) => m !== first.member);
  return [{ ...first }, { member: others.length === 1 ? others[0] : '', device: '' }];
}

/**
 * Sets the old disk of one replacement. A different old disk drops the new
 * disk picked for the one before, and an old disk another replacement
 * already has is refused.
 */
export function pickSnapRAIDReplaceMember(
  pairs: readonly SnapRAIDReplacePair[],
  index: number,
  member: string,
): SnapRAIDReplacePair[] {
  if (pairs.some((p, i) => i !== index && member && p.member === member)) return [...pairs];
  return pairs.map((p, i) => (i !== index || p.member === member ? p : { member, device: '' }));
}

/**
 * Sets the new disk of one replacement. A disk another replacement already
 * has is refused.
 */
export function pickSnapRAIDReplaceDevice(
  pairs: readonly SnapRAIDReplacePair[],
  index: number,
  device: string,
): SnapRAIDReplacePair[] {
  if (pairs.some((p, i) => i !== index && device && p.device === device)) return [...pairs];
  return pairs.map((p, i) => (i === index ? { ...p, device } : p));
}

/** The disk a SnapRAID data disk is mounted from, if it is there. */
export function snapRAIDMemberDisk<D extends { filesystems?: readonly { mountpoint?: string }[] | null }>(
  member: Pick<StoragePoolMemberLike, 'path'>,
  disks: readonly D[],
): D | undefined {
  const mp = normalizeBranchPath(member.path ?? '');
  if (!mp) return undefined;
  return disks.find((d) => (d.filesystems ?? []).some((f) => f.mountpoint && normalizeBranchPath(f.mountpoint) === mp));
}

/**
 * Reconciles explicit member-to-device pairs after a live inventory refresh:
 * keeps valid member selections, clears disappeared replacement devices, and
 * never guesses or swaps user pairings.
 */
export function reconcileReplacePairs(
  pairs: readonly SnapRAIDReplacePair[],
  validMemberIds: readonly string[],
  eligibleDevicePaths: readonly string[],
): SnapRAIDReplacePair[] {
  const validMembers = new Set(validMemberIds);
  const validDevices = new Set(eligibleDevicePaths);
  return pairs.map((p) => ({
    member: p.member && validMembers.has(p.member) ? p.member : '',
    device: p.device && validDevices.has(p.device) ? p.device : '',
  }));
}

function normalizeBranchPath(raw: string): string {
  const trimmed = raw.trim();
  if (trimmed.length > 1) {
    return trimmed.replace(/\/+$/, '');
  }
  return trimmed;
}

/**
 * Extracts existing mounted directory paths from live disks and non-mergerfs
 * pools for use as quick-pick branch suggestions in mergerfs forms.
 */
export function mountedBranchSuggestions(
  disks: readonly Pick<StorageDiskLike, 'inUseBy'>[] = [],
  pools: readonly Pick<StoragePoolLike, 'kind' | 'mountpoint'>[] = [],
  exclude: readonly string[] = [],
): string[] {
  const excluded = new Set(exclude.map(normalizeBranchPath).filter(Boolean));
  const blocked = new Set(['/', '/boot', '/boot/efi']);
  const found: string[] = [];
  const seen = new Set<string>();

  const add = (raw: string) => {
    const p = normalizeBranchPath(raw);
    if (!p || blocked.has(p) || excluded.has(p) || seen.has(p)) return;
    if (validateMergerfsBranch(p)) return;
    seen.add(p);
    found.push(p);
  };

  for (const d of disks) {
    for (const r of splitUsageReasons(d.inUseBy)) {
      const m = /^mounted at\s+(.+)$/i.exec(r);
      if (m) add(m[1]);
    }
  }
  for (const p of pools) {
    if (p.kind === 'mergerfs') continue;
    if (p.mountpoint) add(p.mountpoint);
  }
  return found;
}

/** Determines which backend-supported storage actions are eligible for a given pool. */
export function poolActions(pool: StoragePoolLike): PoolActionFlags {
  const kind = pool.kind;
  const members = pool.members ?? [];
  const state = (pool.state || '').toLowerCase();
  const layout = (pool.layout || '').toLowerCase();
  const busy = Boolean(pool.activity);
  const snapHasUnhealthyMember =
    kind === 'snapraid' && members.some((m) => !isMemberOnline(m));

  const canSync =
    kind === 'snapraid' && Boolean(pool.canSync) && !snapHasUnhealthyMember && !busy;
  const canScrub =
    Boolean(pool.canScrub) &&
    ['zfs', 'btrfs', 'mdadm', 'snapraid'].includes(kind) &&
    !busy &&
    !snapHasUnhealthyMember;
  // A balance of mostly empty data chunks: for a mounted Btrfs pool whose
  // chunks were read, while nothing else runs on it.
  const canBalance = kind === 'btrfs' && Boolean(pool.mountpoint) && Boolean(pool.allocation) && !busy;
  const balanceAdvised = canBalance && Boolean(pool.allocation?.metadataLow);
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
    canBalance,
    balanceAdvised,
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

  // Branches (mergerfs create_pool or mergerfs add_disk existing folder mode)
  const rawBranches = (input.branches ?? []).map(normalizeBranchPath).filter(Boolean);
  const devices = (input.devices ?? []).map((d) => d.trim()).filter(Boolean);

  if (rawBranches.length > 0 && !op.branches && !op.altBranch) {
    return { ok: false, error: `branches is not valid for ${input.action} (${input.kind}).` };
  }

  const usingBranches = Boolean(op.branches || (op.altBranch && rawBranches.length > 0));
  if (op.altBranch && rawBranches.length > 0 && devices.length > 0) {
    return {
      ok: false,
      error: 'Choose either a blank physical disk or an existing mounted branch folder, not both.',
    };
  }
  if (op.branches && devices.length > 0) {
    return {
      ok: false,
      error: `${input.action} (${input.kind}) uses existing mounted branch directories, not raw devices.`,
    };
  }

  if (usingBranches) {
    const minBr = op.minBranches ?? 1;
    if (rawBranches.length < minBr) {
      return {
        ok: false,
        error: `${input.action} (${input.kind}) needs at least ${minBr} mounted branch director${minBr === 1 ? 'y' : 'ies'}.`,
      };
    }
    if (op.maxBranches !== undefined && rawBranches.length > op.maxBranches) {
      return {
        ok: false,
        error: `${input.action} (${input.kind}) takes at most ${op.maxBranches} branch director${op.maxBranches === 1 ? 'y' : 'ies'}.`,
      };
    }
    const seenBranches = new Set<string>();
    for (const br of rawBranches) {
      const brErr = validateMergerfsBranch(br);
      if (brErr) return { ok: false, error: brErr };
      if (seenBranches.has(br)) {
        return { ok: false, error: `Branch directory "${br}" is listed more than once.` };
      }
      seenBranches.add(br);
    }
    body.branches = rawBranches;
  }

  // Target member / targetMembers / branch
  const targetMember = (input.targetMember ?? '').trim();
  const targetMembers = (input.targetMembers ?? []).map((m) => m.trim()).filter(Boolean);

  if (targetMembers.length > 0 && !op.multiTarget) {
    return { ok: false, error: `targetMembers is not valid for ${input.action} (${input.kind}).` };
  }
  if (targetMember && targetMembers.length > 0) {
    return { ok: false, error: 'Specify either targetMember or targetMembers, not both.' };
  }

  const usingMultiTarget = Boolean(op.multiTarget && targetMembers.length > 0);

  // Devices (skip when using mergerfs branches)
  if (!usingBranches) {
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
    const maxDevs = op.multiTarget && !usingMultiTarget ? 1 : req.max;
    if (maxDevs !== undefined && devices.length > maxDevs) {
      return {
        ok: false,
        error: `${input.action} (${input.kind}) takes at most ${maxDevs} device${maxDevs === 1 ? '' : 's'}.`,
      };
    }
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

  if (op.branch) {
    const brErr = validateMergerfsBranch(targetMember);
    if (brErr) return { ok: false, error: brErr };
    body.targetMember = targetMember;
  } else if (usingMultiTarget) {
    if (targetMembers.length !== devices.length) {
      return {
        ok: false,
        error: 'Each target data disk must be paired with exactly one replacement device.',
      };
    }
    const seenMembers = new Set<string>();
    for (const m of targetMembers) {
      const snErr = validateSnapRAIDDiskName(m);
      if (snErr) return { ok: false, error: snErr };
      if (SNAPRAID_PARITY_NAME_RE.test(m)) {
        return { ok: false, error: `Parity disk "${m}" cannot be replaced as a SnapRAID data disk.` };
      }
      if (seenMembers.has(m)) {
        return { ok: false, error: `SnapRAID data disk "${m}" is selected more than once.` };
      }
      seenMembers.add(m);
    }
    body.targetMembers = targetMembers;
  } else if (op.target) {
    if (input.kind === 'snapraid') {
      if (!targetMember) return { ok: false, error: 'Select a SnapRAID data disk to replace.' };
      const snErr = validateSnapRAIDDiskName(targetMember);
      if (snErr) return { ok: false, error: snErr };
      if (SNAPRAID_PARITY_NAME_RE.test(targetMember)) {
        return {
          ok: false,
          error: `Parity disk "${targetMember}" cannot be replaced as a SnapRAID data disk.`,
        };
      }
    } else {
      const tgtErr = validateTargetMember(targetMember);
      if (tgtErr) return { ok: false, error: tgtErr };
    }
    body.targetMember = targetMember;
  } else if (op.optTarget && targetMember) {
    const snErr = validateSnapRAIDDiskName(targetMember);
    if (snErr) return { ok: false, error: snErr };
    body.targetMember = targetMember;
  }

  // Filesystem (never sent when attaching existing mergerfs branches without formatting)
  const fs = (input.filesystem ?? '').trim().toLowerCase();
  if (op.fs && !usingBranches && fs) {
    if (fs !== 'ext4' && fs !== 'xfs') {
      return { ok: false, error: `Filesystem must be ext4 or xfs, not "${fs}".` };
    }
    body.filesystem = fs;
  }

  // Mountpoint
  const mp = (input.mountpoint ?? '').trim();
  if (op.requireMount && !mp) {
    return { ok: false, error: `Mountpoint is required for ${input.action} (${input.kind}).` };
  }
  if (op.mount && mp) {
    const mpErr = validateMountpoint(mp);
    if (mpErr) return { ok: false, error: mpErr };
    if (usingBranches) {
      const normMp = normalizeBranchPath(mp);
      if (rawBranches.includes(normMp)) {
        return {
          ok: false,
          error: `Mountpoint "${normMp}" cannot also be one of its own mergerfs branches.`,
        };
      }
    }
    body.mountpoint = mp;
  }

  // Kept SnapRAID data disks and adopted Btrfs compression
  const keep = (input.keep ?? []).map((d) => d.trim()).filter(Boolean);
  if (keep.length > 0) {
    if (input.action !== 'create_pool' || input.kind !== 'snapraid') {
      return { ok: false, error: 'Only a new SnapRAID array keeps disks as they are.' };
    }
    for (const k of keep) {
      if (!devices.includes(k)) return { ok: false, error: `Kept disk ${k} is not one of the disks for files.` };
    }
    body.keep = [...new Set(keep)];
  }
  const compression = (input.compression ?? '').trim();
  if (compression) {
    if (input.action !== 'adopt_disk' || effectiveLayout !== 'readwrite') {
      return { ok: false, error: 'Compression is set when a disk with files is put to use.' };
    }
    if (!BTRFS_COMPRESSION_RE.test(compression)) return { ok: false, error: `Compression "${compression}" is not one Btrfs knows.` };
    body.compression = compression;
  }
  if (input.action === 'adopt_disk' && effectiveLayout === 'readonly' && !mp) {
    return { ok: false, error: 'Choose the folder to show the files in.' };
  }

  return { ok: true, body };
}

/**
 * The plan's notes, without the per-disk lines its disk list already shows.
 */
export function planNotes(plan: Pick<StoragePlanLike, 'warnings' | 'disks'>): string[] {
  const notes = plan.warnings ?? [];
  if (!(plan.disks ?? []).length) return [...notes];
  return notes.filter((w) => !/^(Kept as is, |ERASED, )/.test(w));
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
  plan: Pick<StoragePlanLike, 'destructive' | 'kind' | 'action'> | null | undefined,
): boolean {
  // Typing a phrase is for plans that erase something. Folder-rule actions
  // erase nothing and are refused by the machine when they would hide a
  // file, so they take one clear button.
  return Boolean(plan?.destructive);
}

export function canExecutePlan(
  plan: Pick<
    StoragePlanLike,
    'destructive' | 'kind' | 'action' | 'confirmPhrase' | 'expiresAt'
  > | null | undefined,
  confirmInput: string,
  nowMs = Date.now(),
): boolean {
  if (!plan) return false;
  if (isPlanExpired(plan, nowMs)) return false;
  if (planRequiresTypedPhrase(plan)) {
    return confirmInput.trim() === plan.confirmPhrase;
  }
  return true;
}
