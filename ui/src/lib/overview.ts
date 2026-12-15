// Words and ordering for the Overview page: is everything working, is the
// data protected, how full is each pool. No imports, so unit tests can load it.

export type Tone = 'on' | 'hold' | 'broken';

export interface LookItem {
  text: string;
  tone: Tone;
  /** Where to go to deal with it. */
  href?: string;
  /** The one thing fixable from the Overview itself. */
  fix?: 'shares';
}

export interface ShareProtectionLike {
  name: string;
  status: string;
  lastBackupAt?: string;
  lastSnapshotAt?: string;
  lastVerifiedAt?: string;
}

export interface OverviewFacts {
  inSync: boolean;
  includeActive: boolean;
  smbActive: boolean;
  nfsActive: boolean;
  problems: readonly string[];
  shares: readonly ShareProtectionLike[];
}

/** How long ago, in words a person would say. */
export function ago(iso: string | undefined, now: number = Date.now()): string {
  const t = iso ? Date.parse(iso) : NaN;
  if (!Number.isFinite(t)) return 'never';
  const min = Math.floor((now - t) / 60000);
  if (min < 1) return 'just now';
  if (min < 60) return min === 1 ? '1 minute ago' : `${min} minutes ago`;
  const hours = Math.floor(min / 60);
  if (hours < 24) return hours === 1 ? '1 hour ago' : `${hours} hours ago`;
  const days = Math.floor(hours / 24);
  if (days === 1) return 'yesterday';
  if (days < 60) return `${days} days ago`;
  return `on ${new Date(t).toLocaleDateString()}`;
}

export function shareTone(status: string | undefined): Tone {
  const s = (status || '').toLowerCase();
  if (s === 'protected') return 'on';
  if (s === 'at_risk') return 'broken';
  return 'hold';
}

export function shareToneLabel(status: string | undefined): string {
  const tone = shareTone(status);
  return tone === 'on' ? 'Protected' : tone === 'broken' ? 'At risk' : 'Needs a look';
}

/** One short line: what protects this share and how recently. */
export function shareLine(sh: ShareProtectionLike, now: number = Date.now()): string {
  const parts = [sh.lastBackupAt ? `Backed up ${ago(sh.lastBackupAt, now)}` : 'No backup yet'];
  if (sh.lastSnapshotAt) parts.push(`snapshot ${ago(sh.lastSnapshotAt, now)}`);
  if (sh.lastVerifiedAt) parts.push(`checked ${ago(sh.lastVerifiedAt, now)}`);
  return parts.join(', ');
}

const toneRank: Record<Tone, number> = { broken: 0, hold: 1, on: 2 };

/** Worst first, then by name. */
export function worstFirst<T extends ShareProtectionLike>(shares: readonly T[]): T[] {
  return [...shares].sort(
    (a, b) => toneRank[shareTone(a.status)] - toneRank[shareTone(b.status)] || a.name.localeCompare(b.name),
  );
}

const neverScrubbed = / has never been scrubbed\.?$/;

/** Everything that needs a look, most serious first. Empty means all is well. */
export function thingsToLookAt(f: OverviewFacts): LookItem[] {
  const out: LookItem[] = [];
  // A filesystem nobody has scrubbed yet is a chore, not a failure, and three
  // of them are one chore.
  const never = f.problems.filter((p) => neverScrubbed.test(p));
  for (const p of f.problems) {
    if (!neverScrubbed.test(p)) out.push({ text: p, tone: 'broken', href: '#/storage' });
  }
  if (!f.smbActive) out.push({ text: 'Windows and Mac sharing (SMB) is stopped.', tone: 'broken', href: '#/shares' });
  if (!f.nfsActive) out.push({ text: 'Linux sharing (NFS) is stopped.', tone: 'broken', href: '#/shares' });
  if (never.length === 1) {
    out.push({ text: never[0], tone: 'hold', href: '#/storage' });
  } else if (never.length > 1) {
    out.push({ text: `${never.length} filesystems have never been scrubbed.`, tone: 'hold', href: '#/storage' });
  }
  if (!f.inSync) out.push({ text: 'Shares on this server do not match what is saved here.', tone: 'hold', fix: 'shares' });
  if (!f.includeActive) {
    out.push({ text: 'Sharing is not set up yet. Run "diskyard setup" on the server.', tone: 'hold' });
  }
  const open = f.shares.filter((s) => shareTone(s.status) !== 'on');
  if (open.length === 1) {
    out.push({ text: `"${open[0].name}" is not fully protected.`, tone: 'hold', href: '#/protection' });
  } else if (open.length > 1) {
    out.push({ text: `${open.length} shares are not fully protected.`, tone: 'hold', href: '#/protection' });
  }
  return out;
}

export function headline(items: readonly LookItem[]): { text: string; tone: Tone } {
  if (items.length === 0) return { text: 'Everything is working', tone: 'on' };
  const tone: Tone = items.some((i) => i.tone === 'broken') ? 'broken' : 'hold';
  return { text: items.length === 1 ? '1 thing needs a look' : `${items.length} things need a look`, tone };
}

/** How full a pool is, for a meter. */
export function poolFill(
  p: { sizeBytes: number; usedBytes: number },
  fmt: (bytes: number) => string,
): { pct: number; cls: '' | 'warn' | 'bad'; text: string } {
  const size = Number.isFinite(p.sizeBytes) && p.sizeBytes > 0 ? p.sizeBytes : 0;
  if (size === 0) return { pct: 0, cls: '', text: 'Size unknown' };
  const pct = Math.min(100, Math.max(0, Math.round((p.usedBytes / size) * 100)));
  return {
    pct,
    cls: pct >= 90 ? 'bad' : pct >= 80 ? 'warn' : '',
    text: `${fmt(p.usedBytes)} of ${fmt(size)} used`,
  };
}

export interface PoolLike {
  kind: string;
  name: string;
  mountpoint?: string;
  sizeBytes: number;
  usedBytes: number;
  members?: readonly { name: string; path?: string }[] | null;
}

export interface SpaceRow<T> {
  pool: T;
  /** What a person calls it: the folder it shows up as, not an id. */
  title: string;
  /** The disks a combined pool is made of. */
  parts: SpaceRow<T>[];
}

const generatedName = /^btrfs-[0-9a-f]{6,}$/;

function spaceTitle(p: PoolLike): string {
  if (p.mountpoint && generatedName.test(p.name)) {
    return p.mountpoint.split('/').filter(Boolean).pop() || p.mountpoint;
  }
  return p.name;
}

/**
 * The places files live, for the Space card: a combined pool first with its
 * disks under it, then the rest. A filesystem that is not mounted holds no
 * files anyone can reach, so it is counted in idle instead; an LVM volume
 * group's "used" is space handed out to volumes, not fullness, so it is left
 * to the Storage page.
 */
export function spaceRows<T extends PoolLike>(pools: readonly T[]): { rows: SpaceRow<T>[]; idle: number } {
  const byMount = new Map<string, T>();
  for (const p of pools) if (p.mountpoint) byMount.set(p.mountpoint, p);
  const nested = new Set<T>();
  const rows: SpaceRow<T>[] = [];
  for (const p of pools) {
    if (p.kind !== 'mergerfs') continue;
    const parts: SpaceRow<T>[] = [];
    for (const m of p.members ?? []) {
      const part = m.path ? byMount.get(m.path) : undefined;
      if (part && part !== p && !nested.has(part)) {
        nested.add(part);
        parts.push({ pool: part, title: spaceTitle(part), parts: [] });
      }
    }
    rows.push({ pool: p, title: spaceTitle(p), parts });
  }
  let idle = 0;
  for (const p of pools) {
    if (p.kind === 'mergerfs' || nested.has(p)) continue;
    if (!p.mountpoint && p.kind === 'btrfs') {
      idle += 1;
      continue;
    }
    if (!p.mountpoint && p.kind === 'lvm') continue;
    // Nowhere to put files and no size to show (a parity set): not space.
    if (!p.mountpoint && !(p.sizeBytes > 0)) continue;
    rows.push({ pool: p, title: spaceTitle(p), parts: [] });
  }
  return { rows, idle };
}

export interface ProtectionGroup {
  tone: Tone;
  /** What these shares have in common, e.g. "No backup yet". */
  line: string;
  names: string[];
}

/** Shares in the same state as one row, worst first. */
export function protectionGroups(shares: readonly ShareProtectionLike[], now: number = Date.now()): ProtectionGroup[] {
  const groups = new Map<string, ProtectionGroup>();
  for (const sh of worstFirst(shares)) {
    const tone = shareTone(sh.status);
    const line = tone === 'on' ? 'Protected' : shareLine(sh, now);
    const key = `${tone}\n${line}`;
    const g = groups.get(key) ?? { tone, line, names: [] };
    g.names.push(sh.name);
    groups.set(key, g);
  }
  return [...groups.values()];
}

export interface TrendPoint {
  ts: number;
  mean: number;
}

/**
 * How a pool has filled over the time its history covers: a line scaled to
 * its own low and high, so slow growth shows, and the change in words.
 * Nothing when there are not two points to compare yet.
 */
/** Fewest readings worth drawing as a line. */
export const TREND_LINE_MIN = 6;

export function usageTrend(
  pts: readonly TrendPoint[] | null | undefined,
  sizeBytes: number,
  fmt: (bytes: number) => string,
  width = 72,
  height = 16,
): { points: string; text: string } | null {
  if (!pts || pts.length < 2 || !(sizeBytes > 0)) return null;
  const lo = Math.min(...pts.map((p) => p.mean));
  const hi = Math.max(...pts.map((p) => p.mean));
  const span = hi - lo;
  const t0 = pts[0].ts;
  const tSpan = Math.max(1, pts[pts.length - 1].ts - t0);
  // Two or three readings draw a ruler line that says nothing the words do not.
  const points = pts.length < TREND_LINE_MIN ? '' : pts
    .map((p) => {
      const x = ((p.ts - t0) / tSpan) * width;
      const y = span > 0 ? height - 2 - ((p.mean - lo) / span) * (height - 4) : height / 2;
      return `${x.toFixed(1)},${y.toFixed(1)}`;
    })
    .join(' ');
  const hours = tSpan / 3600;
  const over = hours >= 48 ? `${Math.round(hours / 24)} days` : hours >= 1.5 ? `${Math.round(hours)} hours` : 'the last hour';
  const delta = ((pts[pts.length - 1].mean - pts[0].mean) / 100) * sizeBytes;
  // Under a thousandth of the pool is measuring noise, not a change.
  const change = Math.abs(delta) < sizeBytes / 1000 ? 'No change' : `${delta > 0 ? '+' : '−'}${fmt(Math.abs(delta))}`;
  return { points, text: `${change} in ${over}` };
}
