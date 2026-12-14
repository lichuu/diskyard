// Words, pills and the one main action for the Storage page's cards. No
// imports, so unit tests can load it.

export type Tone = 'on' | 'hold' | 'broken';

export interface ViewMember {
  name: string;
  path?: string;
  state?: string;
}

export interface ViewPool {
  kind: string;
  name: string;
  state: string;
  layout?: string;
  members?: ViewMember[] | null;
  activity?: { what: string } | null;
}

export interface ViewDisk {
  name: string;
  model?: string;
  health: string;
  healthNote?: string;
  inUseBy?: string;
  available: boolean;
}

export interface PoolFlags {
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
  destroyIsDanger: boolean;
}

export type PoolAction =
  | 'sync'
  | 'scrub'
  | 'fix'
  | 'add_disk'
  | 'attach_disk'
  | 'replace_disk'
  | 'readd_disk'
  | 'remove_disk'
  | 'export'
  | 'destroy';

const HEALTHY_MEMBER = new Set(['online', 'spare', '']);
const BROKEN_POOL = new Set(['faulted', 'unavail', 'unavailable', 'offline', 'suspended', 'failed', 'inactive', 'missing']);
const REPAIRING = new Set(['resilver', 'resync', 'recovery', 'replace', 'reshape']);

/** Healthy, needs a look, or broken, from the pool's state, its disks and what it is doing. */
export function poolHealth(p: ViewPool): { tone: Tone; label: string } {
  const state = (p.state || '').toLowerCase();
  if (BROKEN_POOL.has(state)) return { tone: 'broken', label: 'Broken' };
  if (p.activity && REPAIRING.has(p.activity.what)) return { tone: 'hold', label: 'Repairing' };
  const membersOk = (p.members ?? []).every((m) => HEALTHY_MEMBER.has((m.state || '').toLowerCase()));
  if ((state === 'online' || state === 'scrubbing') && membersOk) return { tone: 'on', label: 'Healthy' };
  return { tone: 'hold', label: 'Needs a look' };
}

/** A member that is not working, for a red or amber chip. */
export function memberTone(state: string | undefined): Tone | '' {
  const s = (state || '').toLowerCase();
  if (HEALTHY_MEMBER.has(s)) return '';
  return s === 'degraded' ? 'hold' : 'broken';
}

/** The one button a pool card shows: what its state is for. */
export function poolMainAction(p: ViewPool, f: PoolFlags): PoolAction | null {
  const tone = poolHealth(p).tone;
  if (tone !== 'on' && !p.activity) {
    if (f.canReplaceDisk) return 'replace_disk';
    if (f.canReaddDisk) return 'readd_disk';
    if (f.canFix) return 'fix';
  }
  if (f.canSync) return 'sync';
  if (f.canScrub) return 'scrub';
  if ((p.kind === 'mergerfs' || p.kind === 'lvm') && f.canAddDisk) return 'add_disk';
  return null;
}

/** Everything else the pool offers, in a steady order, for its More menu. */
export function poolMoreActions(f: PoolFlags, main: PoolAction | null): PoolAction[] {
  const all: [PoolAction, boolean][] = [
    ['sync', f.canSync],
    ['scrub', f.canScrub],
    ['fix', f.canFix],
    ['add_disk', f.canAddDisk],
    ['attach_disk', f.canAttachDisk],
    ['replace_disk', f.canReplaceDisk],
    ['readd_disk', f.canReaddDisk],
    ['remove_disk', f.canRemoveBranch],
    ['export', f.canExport],
    ['destroy', f.canDestroy],
  ];
  return all.filter(([a, ok]) => ok && a !== main).map(([a]) => a);
}

/** Button and menu words for a pool action. */
export function poolActionWords(a: PoolAction, kind: string, f: Pick<PoolFlags, 'destroyIsDanger'>): { label: string; hint: string; danger: boolean } {
  switch (a) {
    case 'sync':
      return { label: 'Sync', hint: 'Protect files added since last time', danger: false };
    case 'scrub':
      return { label: 'Scrub', hint: 'Check every file for damage', danger: false };
    case 'fix':
      return { label: 'Repair', hint: 'Fix damaged files from parity', danger: false };
    case 'add_disk':
      return { label: 'Add disk', hint: kind === 'mergerfs' ? 'Add a disk or a folder' : 'Grow the pool with a disk', danger: false };
    case 'attach_disk':
      return { label: 'Attach disk', hint: 'Mirror one of its disks', danger: false };
    case 'replace_disk':
      return { label: 'Replace disk', hint: 'Swap in a new disk', danger: false };
    case 'readd_disk':
      return { label: 'Put a disk back', hint: 'Re-add a disk it lost', danger: false };
    case 'remove_disk':
      return { label: 'Remove a folder', hint: 'Its files stay on the disk', danger: false };
    case 'export':
      return { label: 'Export', hint: 'Unplug safely to move it', danger: false };
    case 'destroy':
      return f.destroyIsDanger
        ? { label: 'Destroy', hint: 'Erases everything on it', danger: true }
        : { label: 'Remove pool', hint: 'Files stay on the disks', danger: false };
  }
}

/** A disk's health pill. Only a disk known to be fine is green. */
export function diskHealth(d: Pick<ViewDisk, 'health'>): { tone: Tone | ''; label: string } {
  switch (d.health) {
    case 'ok':
      return { tone: 'on', label: 'Healthy' };
    case 'warning':
      return { tone: 'hold', label: 'Wearing out' };
    case 'failing':
      return { tone: 'broken', label: 'Failing' };
    case 'asleep':
      return { tone: '', label: 'Asleep' };
    default:
      return { tone: '', label: 'Unknown' };
  }
}

export function isSystemDisk(d: Pick<ViewDisk, 'inUseBy'>): boolean {
  return reasons(d.inUseBy).some((r) => r.toLowerCase() === 'the operating system');
}

function reasons(inUseBy?: string): string[] {
  return (inUseBy ?? '')
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean);
}

/**
 * What a disk is used by, in a few words: "System disk", "Pool tank",
 * "Pools storage and snapraid", "Unused". pools pairs each pool's
 * inventory label ("ZFS pool tank") with its name.
 */
export function diskUse(d: ViewDisk, pools: readonly { label: string; name: string }[]): string {
  if (isSystemDisk(d)) return 'System disk';
  const rs = reasons(d.inUseBy);
  if (rs.length === 0) {
    if (d.available) return 'Unused';
    return d.health === 'failing' ? 'Unused, failing' : 'Not offered';
  }
  const byLabel = new Map(pools.map((p) => [p.label.toLowerCase(), p.name]));
  const names: string[] = [];
  const other: string[] = [];
  for (const r of rs) {
    const pool = byLabel.get(r.toLowerCase());
    if (pool !== undefined) names.push(pool);
    else other.push(r);
  }
  if (names.length === 0) {
    const shown = other.map((r) => (r.toLowerCase().startsWith('mounted at ') ? `Folder ${r.slice(11)}` : r));
    return shown.join(', ').replace(/^./, (c) => c.toUpperCase());
  }
  if (names.length === 1) return `Pool ${names[0]}`;
  return `Pools ${names.slice(0, -1).join(', ')} and ${names[names.length - 1]}`;
}

export interface Problem {
  text: string;
  tone: Tone;
  target?: { kind: 'disk' | 'pool'; name: string };
}

/**
 * One line per thing that is wrong, naming the disk or pool so the banner
 * can point at its card. The server's own sentences are kept when they say
 * more than the pill does.
 */
export function storageProblems(
  disks: readonly ViewDisk[],
  pools: readonly (ViewPool & { label: string })[],
  problems: readonly string[],
): Problem[] {
  const out: Problem[] = [];
  const told = new Set<string>();
  for (const d of disks) {
    if (d.health !== 'warning' && d.health !== 'failing') continue;
    const what = d.model ? `Disk ${d.name} (${d.model})` : `Disk ${d.name}`;
    out.push(
      d.health === 'failing'
        ? { text: `${what} is failing. Replace it soon.`, tone: 'broken', target: { kind: 'disk', name: d.name } }
        : { text: `${what} is wearing out. Plan to replace it.`, tone: 'hold', target: { kind: 'disk', name: d.name } },
    );
    told.add(d.name);
  }
  const poolsTold = new Set<string>();
  for (const raw of problems) {
    const disk = disks.find((d) => raw.startsWith(`Disk ${d.name} `));
    if (disk) {
      if (told.has(disk.name) && /is failing|early signs of failure/.test(raw)) continue;
      out.push({ text: raw, tone: 'hold', target: { kind: 'disk', name: disk.name } });
      continue;
    }
    const pool = pools.find((p) => raw.toLowerCase().includes(p.label.toLowerCase()) || new RegExp(`\\b${escapeRe(p.name)}\\b`).test(raw));
    if (pool) poolsTold.add(pool.name);
    out.push({ text: raw, tone: pool && poolHealth(pool).tone === 'broken' ? 'broken' : 'hold', target: pool ? { kind: 'pool', name: pool.name } : undefined });
  }
  for (const p of pools) {
    const h = poolHealth(p);
    if (h.tone === 'on' || h.label === 'Repairing' || poolsTold.has(p.name)) continue;
    out.push(
      h.tone === 'broken'
        ? { text: `Pool ${p.name} is not working.`, tone: 'broken', target: { kind: 'pool', name: p.name } }
        : { text: `Pool ${p.name} has a disk that is not working.`, tone: 'hold', target: { kind: 'pool', name: p.name } },
    );
  }
  return out.sort((a, b) => (a.tone === 'broken' ? 0 : 1) - (b.tone === 'broken' ? 0 : 1));
}

function escapeRe(s: string): string {
  return s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

/** Step one of the new-pool flow: what matters most. */
export type PoolGoal = 'safe' | 'space' | 'join';

export const POOL_GOALS: ReadonlyArray<{ goal: PoolGoal; label: string; hint: string }> = [
  { goal: 'safe', label: 'Keep my files safe if a disk fails', hint: 'Copies or parity spread the files across disks' },
  { goal: 'space', label: 'Use every bit of space', hint: 'No copies: every disk is usable space' },
  { goal: 'join', label: 'Join folders I already have', hint: 'One place for folders already on the disks' },
];

/** Step two: the kinds that serve a goal, the usual one first. */
export const POOL_KIND_GOALS: ReadonlyArray<{ goal: PoolGoal; kind: string }> = [
  { goal: 'safe', kind: 'zfs' },
  { goal: 'safe', kind: 'btrfs' },
  { goal: 'safe', kind: 'mdadm' },
  { goal: 'safe', kind: 'snapraid' },
  { goal: 'space', kind: 'lvm' },
  { goal: 'join', kind: 'mergerfs' },
];

export function kindsForGoal(goal: PoolGoal): readonly string[] {
  return POOL_KIND_GOALS.filter((c) => c.goal === goal).map((c) => c.kind);
}

/** The kind of pool in plain words, with the storage term kept small next to it. */
export const KIND_WORDS: Record<string, { label: string; hint: string }> = {
  zfs: { label: 'ZFS', hint: 'Strongest protection, matching disks' },
  btrfs: { label: 'Btrfs', hint: 'Flexible, snapshots, mixed sizes' },
  mdadm: { label: 'Linux RAID', hint: 'Classic RAID, any filesystem' },
  lvm: { label: 'LVM', hint: 'Joins disks, no protection' },
  snapraid: { label: 'SnapRAID', hint: 'Mixed disks, parity on demand' },
  mergerfs: { label: 'Join folders', hint: 'Combine folders already on disks' },
};

/** Layout choices: what each one means for the person's data. */
export function layoutWords(kind: string, layout: string): { label: string; hint: string } {
  const copies = (n: string) => ({ label: `${n} copies`, hint: `${n} copies of every file` });
  const survive = (n: number) => `Survives ${n === 1 ? 'one disk' : n === 2 ? 'two disks' : 'three disks'} failing`;
  switch (layout) {
    case 'mirror':
      return { label: 'Mirror', hint: 'Every disk holds a copy' };
    case 'single':
      return { label: 'No protection', hint: 'Full space, no copies' };
    case 'raidz1':
      return { label: 'RAIDZ1', hint: survive(1) };
    case 'raidz2':
      return { label: 'RAIDZ2', hint: survive(2) };
    case 'raidz3':
      return { label: 'RAIDZ3', hint: survive(3) };
    case 'raid1':
      return kind === 'btrfs' ? copies('Two') : { label: 'Mirror', hint: 'Every disk holds a copy' };
    case 'raid1c3':
      return copies('Three');
    case 'raid1c4':
      return copies('Four');
    case 'raid5':
      return { label: 'RAID 5', hint: survive(1) };
    case 'raid6':
      return { label: 'RAID 6', hint: survive(2) };
    case 'raid10':
      return { label: 'RAID 10', hint: 'Copies, striped for speed' };
    case 'grow':
      return { label: 'More space', hint: 'Grow the array onto it' };
    case 'spare':
      return { label: 'Spare', hint: 'Waits to replace a failure' };
    case 'linear':
      return { label: 'One after another', hint: 'Fills disks in turn' };
    default:
      return { label: layout, hint: '' };
  }
}

/** "Pick 2 or more", "Pick exactly 1". */
export function pickNeed(req: { min: number; max?: number; exact?: number }): string {
  if (req.exact !== undefined) return `Pick exactly ${req.exact}`;
  if (req.max !== undefined && req.max === req.min) return `Pick ${req.min}`;
  return `Pick ${req.min} or more`;
}
