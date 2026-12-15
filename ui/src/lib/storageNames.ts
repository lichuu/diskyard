// What disks and pools are called and what they are for, in words a person
// would use: "disk1, part of user, protected by parity", not
// "Pools btrfs-9c44b902, snapraid and user". No imports, so unit tests can
// load it.

export interface NamedMember {
  name: string;
  path?: string;
}

export interface NamedPool {
  kind: string;
  name: string;
  mountpoint?: string;
  layout?: string;
  members?: readonly NamedMember[] | null;
}

export interface NamedDisk {
  name: string;
  model?: string;
  transport?: string;
  inUseBy?: string;
  available: boolean;
  health: string;
  hasFiles?: boolean;
  filesystems?: readonly { device: string; fsType: string; label?: string; mountpoint?: string; readOnly?: boolean; inFstab?: boolean; adoptable?: boolean }[] | null;
}

/** Btrfs pools made without a name get one like btrfs-9c44b902. */
const GENERATED = /^btrfs-[0-9a-f]{6,}$/;

/** The last part of a folder: /mnt/disk1 is disk1. */
export function folderName(path: string): string {
  return path.split('/').filter(Boolean).pop() || path;
}

/**
 * What a person calls a pool: the folder it shows up as when its own name
 * was made up by the machine, else its name. The same rule as the
 * Overview's Space card.
 */
export function placeName(p: Pick<NamedPool, 'name' | 'mountpoint'>): string {
  if (p.mountpoint && GENERATED.test(p.name)) return folderName(p.mountpoint);
  return p.name;
}

/** How the inventory names a pool in a disk's inUseBy. */
function inventoryLabel(p: Pick<NamedPool, 'kind' | 'name'>): string {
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

function reasons(inUseBy?: string): string[] {
  return (inUseBy ?? '')
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);
}

const PARITY_NAME = /^(?:[2-6]-)?parity$|^z-parity$/i;

export function isParityMember(m: Pick<NamedMember, 'name'>): boolean {
  return PARITY_NAME.test(m.name);
}

/** Whether a member path (a folder, or a file in one) lies on a mount point. */
function onMount(memberPath: string | undefined, mounts: readonly string[]): boolean {
  if (!memberPath || !memberPath.startsWith('/') || memberPath.startsWith('/dev/')) return false;
  return memberPath
    .split(',')
    .some((part) => mounts.some((mp) => mp !== '/' && (part === mp || part.startsWith(mp + '/'))));
}

export type DiskGroup = 'files' | 'parity' | 'free' | 'system';

export const DISK_GROUP_WORDS: Record<DiskGroup, string> = {
  files: 'Your files',
  parity: 'Parity',
  free: 'Not in use',
  system: 'System and USB',
};

export interface DiskRole {
  group: DiskGroup;
  /** What the disk is for, in a few words. */
  text: string;
  /** Pools the disk is part of. */
  pools: NamedPool[];
}

const FS_WORDS: Record<string, string> = { btrfs: 'Btrfs', xfs: 'XFS', ext4: 'ext4', vfat: 'FAT', exfat: 'exFAT', ntfs: 'NTFS' };

function fsWords(fsType: string, label?: string): string {
  const kind = FS_WORDS[fsType] ?? fsType;
  return label ? `${kind} ${label}` : kind;
}

function upperFirst(s: string): string {
  return s.replace(/^./, (c) => c.toUpperCase());
}

/** A reason the inventory gives that is no pool, in plain words. */
function otherWords(r: string): string {
  const low = r.toLowerCase();
  if (low.startsWith('mounted at ')) return `Files at ${r.slice(11)}`;
  const fs = /^(\S+) filesystem$/.exec(r);
  if (fs) return `${FS_WORDS[fs[1].toLowerCase()] ?? fs[1]} filesystem`;
  if (low === 'swap') return 'Swap';
  return upperFirst(r);
}

/**
 * What one disk is for and which group it belongs in: the disks that hold
 * files, parity, the ones nothing uses, then the system disk and USB
 * sticks.
 */
export function diskRole(d: NamedDisk, pools: readonly NamedPool[]): DiskRole {
  const rs = reasons(d.inUseBy);
  const byLabel = new Map(pools.map((p) => [inventoryLabel(p).toLowerCase(), p]));
  const mine: NamedPool[] = [];
  const other: string[] = [];
  for (const r of rs) {
    const p = byLabel.get(r.toLowerCase());
    if (p) mine.push(p);
    else other.push(r);
  }
  // SnapRAID is one label for any array; find the arrays by their folders too.
  const mounts = new Set<string>();
  for (const f of d.filesystems ?? []) if (f.mountpoint) mounts.add(f.mountpoint);
  for (const r of other) if (r.toLowerCase().startsWith('mounted at ')) mounts.add(r.slice(11));
  for (const p of mine) if (p.mountpoint && p.kind !== 'mergerfs' && p.kind !== 'snapraid') mounts.add(p.mountpoint);
  const mountList = [...mounts];

  if (rs.some((r) => r.toLowerCase() === 'the operating system')) return { group: 'system', text: 'System disk', pools: mine };

  // A disk with files nobody has taken over yet: what is on it.
  const fsAll = d.filesystems ?? [];
  if (d.hasFiles && fsAll.length === 1 && fsAll[0].adoptable && mine.length === 0) {
    const fs = fsAll[0];
    if (!fs.mountpoint) return { group: 'files', text: `Has files, ${fsWords(fs.fsType, fs.label)}`, pools: mine };
    if (fs.readOnly && !fs.inFstab) return { group: 'files', text: `Read-only at ${fs.mountpoint}`, pools: mine };
  }

  if (mine.length === 0) {
    const usb = d.transport === 'usb';
    if (other.length === 0) {
      const text = d.available ? 'Empty' : d.health === 'failing' ? 'Empty, failing' : 'Not offered';
      return { group: usb ? 'system' : 'free', text, pools: mine };
    }
    if (other.some((r) => r.toLowerCase() === 'swap')) return { group: 'system', text: other.map(otherWords).join(', '), pools: mine };
    const mounted = mountList.length > 0;
    return { group: usb ? 'system' : mounted ? 'files' : 'free', text: other.map(otherWords).join(', '), pools: mine };
  }

  const snap = mine.filter((p) => p.kind === 'snapraid');
  const merged = mine.filter((p) => p.kind === 'mergerfs');
  const own = mine.filter((p) => p.kind !== 'snapraid' && p.kind !== 'mergerfs');

  const parityOf = snap.filter((p) => (p.members ?? []).some((m) => isParityMember(m) && onMount(m.path, mountList)));
  const dataOf = snap.filter((p) => (p.members ?? []).some((m) => !isParityMember(m) && onMount(m.path, mountList)));
  if (parityOf.length > 0 && dataOf.length === 0 && own.length === 0 && merged.length === 0) {
    return { group: 'parity', text: 'Parity', pools: mine };
  }

  const parts: string[] = [];
  if (own.length > 0) {
    const p = own[0];
    parts.push((p.members ?? []).length > 1 ? `Part of ${placeName(p)}` : placeName(p));
  } else {
    const dataMount = mountList.find((mp) => merged.some((m) => onMount((m.members ?? []).map((x) => x.path).join(','), [mp]))) ?? mountList[0];
    if (dataMount) parts.push(folderName(dataMount));
  }
  for (const m of merged) parts.push(`${parts.length ? 'part' : 'Part'} of ${placeName(m)}`);
  if (dataOf.length > 0) parts.push(parts.length ? 'protected by parity' : 'Protected by parity');
  else if (snap.length > 0 && parityOf.length === 0) parts.push(parts.length ? 'in the parity set' : 'In the parity set');
  return { group: 'files', text: parts.join(', '), pools: mine };
}

const GROUP_ORDER: DiskGroup[] = ['files', 'parity', 'free', 'system'];

export interface DiskGroupRows<D> {
  group: DiskGroup;
  label: string;
  disks: { disk: D; role: DiskRole }[];
}

/**
 * Disks in the order the page shows them: the ones with files, sorted by
 * what they are called (disk1 before disk2 before disk10), then parity,
 * unused, and the system disk and USB sticks last. Empty groups are left out.
 */
export function groupDisks<D extends NamedDisk>(disks: readonly D[], pools: readonly NamedPool[]): DiskGroupRows<D>[] {
  const all = disks.map((disk) => ({ disk, role: diskRole(disk, pools) }));
  const cmp = (a: string, b: string) => a.localeCompare(b, undefined, { numeric: true, sensitivity: 'base' });
  const usb = all.some((x) => x.role.group === 'system' && x.disk.transport === 'usb');
  const system = all.some((x) => x.role.group === 'system' && x.disk.transport !== 'usb');
  return GROUP_ORDER.map((group) => ({
    group,
    label: group === 'system' ? (usb && system ? 'System and USB' : usb ? 'USB' : 'System') : DISK_GROUP_WORDS[group],
    disks: all
      .filter((x) => x.role.group === group)
      .sort((a, b) =>
        group === 'files'
          ? cmp(a.role.text, b.role.text) || cmp(a.disk.name, b.disk.name)
          : Number(a.disk.transport === 'usb') - Number(b.disk.transport === 'usb') || cmp(a.disk.name, b.disk.name),
      ),
  })).filter((g) => g.disks.length > 0);
}

function count(n: number, one: string, many = `${one}s`): string {
  return `${n} ${n === 1 ? one : many}`;
}

function andList(xs: readonly string[]): string {
  if (xs.length <= 1) return xs.join('');
  if (xs.length > 4) return `${xs.slice(0, 3).join(', ')} and ${xs.length - 3} more`;
  return `${xs.slice(0, -1).join(', ')} and ${xs[xs.length - 1]}`;
}

/** The name a member folder goes by: the pool shown there, or the folder's own name. */
export function memberPlace(path: string | undefined, name: string, pools: readonly NamedPool[]): string {
  if (!path || !path.startsWith('/') || path.startsWith('/dev/')) return name;
  const at = pools.find((p) => p.mountpoint === path);
  return at ? placeName(at) : folderName(path);
}

/**
 * What a pool is, in plain words: "Joins disk1 and disk2", "Mirror of 2
 * disks", "Protects 2 disks with 1 parity disk", "One disk".
 */
export function poolWhat(p: NamedPool, pools: readonly NamedPool[] = []): string {
  const members = p.members ?? [];
  if (p.kind === 'mergerfs') {
    if (members.length === 0) return 'Joins folders';
    return `Joins ${andList(members.map((m) => memberPlace(m.path, m.name, pools)))}`;
  }
  if (p.kind === 'snapraid') {
    const parity = members.filter(isParityMember).length;
    const data = members.length - parity;
    return `Protects ${count(data, 'disk')} with ${count(parity, 'parity disk')}`;
  }
  const n = members.length;
  const layout = (p.layout ?? '').toLowerCase();
  if (n <= 1) return layout === 'dup' ? 'One disk, two copies of every file' : 'One disk';
  const disks = count(n, 'disk');
  if (layout === 'mirror' || (layout === 'raid1' && p.kind !== 'btrfs')) return `Mirror of ${disks}`;
  if (layout === 'raid1') return `${disks}, two copies of every file`;
  if (layout === 'raid1c3') return `${disks}, three copies of every file`;
  if (layout === 'raid1c4') return `${disks}, four copies of every file`;
  if (layout === 'raidz1' || layout === 'raid5') return `${disks}, survives one failing`;
  if (layout === 'raidz2' || layout === 'raid6') return `${disks}, survives two failing`;
  if (layout === 'raidz3') return `${disks}, survives three failing`;
  if (layout === 'raid10') return `${disks}, copies striped for speed`;
  return `${disks} joined, no copies`;
}

const POOL_ORDER: Record<string, number> = { mergerfs: 0, zfs: 1, btrfs: 1, mdadm: 1, lvm: 1, snapraid: 2 };

/** Pools as the page lists them: joined folders first, then the rest by name, parity sets last. */
export function sortPools<P extends NamedPool>(pools: readonly P[]): P[] {
  const cmp = (a: string, b: string) => a.localeCompare(b, undefined, { numeric: true, sensitivity: 'base' });
  return [...pools].sort(
    (a, b) => (POOL_ORDER[a.kind] ?? 1) - (POOL_ORDER[b.kind] ?? 1) || cmp(placeName(a), placeName(b)),
  );
}

/**
 * The badge a disk row shows, or null when there is nothing to say. A
 * healthy disk is quiet; so is a sleeping one, and a USB stick, which
 * cannot report its health at all.
 */
export function diskBadge(d: Pick<NamedDisk, 'health' | 'transport'> & { lastHealth?: string }): { tone: 'hold' | 'broken' | ''; label: string } | null {
  const h = d.health === 'asleep' ? d.lastHealth || 'ok' : d.health;
  switch (h) {
    case 'ok':
      return null;
    case 'warning':
      return { tone: 'hold', label: 'Wearing out' };
    case 'failing':
      return { tone: 'broken', label: 'Failing' };
    default:
      return d.transport === 'usb' ? null : { tone: '', label: 'Health unknown' };
  }
}
