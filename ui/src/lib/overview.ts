// Words and ordering for the Overview page: is everything working, is the
// data protected, how full is each pool. No imports, so unit tests can load it.

export type Tone = 'on' | 'hold' | 'broken';
/** A share's pill: a Tone, or none for a share that needs no backup. */
export type ShareTone = Tone | 'none';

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
  /** A current backup covers it. Older servers leave it out. */
  backedUp?: boolean;
  lastBackupStatus?: string;
  lastBackupAt?: string;
  lastSnapshotAt?: string;
  lastVerifiedAt?: string;
  lastVerifiedSummary?: string;
}

export interface OverviewFacts {
  inSync: boolean;
  includeActive: boolean;
  smbActive: boolean;
  nfsActive: boolean;
  problems: readonly string[];
  /** Null when the protection report could not be read. */
  shares: readonly ShareProtectionLike[] | null;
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

export function shareTone(status: string | undefined): ShareTone {
  const s = (status || '').toLowerCase();
  if (s === 'protected') return 'on';
  if (s === 'at_risk') return 'broken';
  if (s === 'not_needed') return 'none';
  return 'hold';
}

export function shareToneLabel(status: string | undefined): string {
  const tone = shareTone(status);
  return tone === 'on' ? 'Backed up' : tone === 'broken' ? 'At risk' : tone === 'none' ? 'No backup needed' : 'Needs a look';
}

/** Whether a current backup covers the share; a readiness from before
 * backedUp existed counts a protected share or a backup whose last run worked. */
export function shareBackedUp(sh: ShareProtectionLike): boolean {
  return sh.backedUp ?? (shareTone(sh.status) === 'on' || sh.lastBackupStatus === 'ok');
}

// The readiness timestamps are for attempts, including unsuccessful ones.
function runLine(kind: 'Backup' | 'check', status: string | undefined, at: string | undefined, now: number): string {
  const when = at ? ` ${ago(at, now)}` : '';
  switch (status) {
    case 'failed':
    case 'canceled': return `${kind} ${status}${when}`;
    case 'disabled':
    case 'overdue': return `${kind} ${status}`;
    case 'stale': return `${kind} out of date`;
    case 'ok':
    case undefined:
      if (kind === 'check') return `checked${when}`;
      return when ? `Backed up${when}` : 'No backup yet';
    default: return `${kind} status unknown`;
  }
}

/** One short line: what protects this share and how recently. */
export function shareLine(sh: ShareProtectionLike, now: number = Date.now()): string {
  const parts = [runLine('Backup', sh.lastBackupStatus, sh.lastBackupAt, now)];
  if (sh.lastSnapshotAt) parts.push(`snapshot ${ago(sh.lastSnapshotAt, now)}`);
  if (sh.lastVerifiedAt) {
    // The server prefixes non-current verification summaries with their status.
    const status = sh.lastVerifiedSummary?.match(/^(failed|canceled|disabled|stale|overdue):/)?.[1];
    parts.push(runLine('check', status, sh.lastVerifiedAt, now));
  }
  return parts.join(', ');
}

const toneRank: Record<ShareTone, number> = { broken: 0, hold: 1, on: 2, none: 3 };

/** Worst first, then by name. */
export function worstFirst<T extends ShareProtectionLike>(shares: readonly T[]): T[] {
  return [...shares].sort(
    (a, b) => toneRank[shareTone(a.status)] - toneRank[shareTone(b.status)] || a.name.localeCompare(b.name),
  );
}

const neverScrubbed = / has never been scrubbed\.?$/;
const snapraidChore = /^SnapRAID parity (is out of date|could not be checked)/;

/** Everything that needs a look, most serious first. Empty means all is well. */
export function thingsToLookAt(f: OverviewFacts): LookItem[] {
  const out: LookItem[] = [];
  // A filesystem nobody has scrubbed yet is a chore, not a failure, and three
  // of them are one chore.
  const never = f.problems.filter((p) => neverScrubbed.test(p));
  for (const p of f.problems) {
    if (neverScrubbed.test(p)) continue;
    // A sync that is due is a chore, not a failure.
    out.push({ text: p, tone: snapraidChore.test(p) ? 'hold' : 'broken', href: '#/storage' });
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
  if (f.shares === null) {
    out.push({ text: 'Could not check backup protection.', tone: 'hold', href: '#/protection' });
    return out;
  }
  const tone = (s: ShareProtectionLike) => shareTone(s.status);
  const backed = f.shares.filter((s) => shareBackedUp(s));
  const shareNotice = (list: readonly ShareProtectionLike[], one: (name: string) => string, many: (n: number) => string, t: Tone) => {
    if (list.length === 1) out.push({ text: one(list[0].name), tone: t, href: '#/protection' });
    else if (list.length > 1) out.push({ text: many(list.length), tone: t, href: '#/protection' });
  };
  // A failed last run also means no current backup: say it failed.
  const failing = (s: ShareProtectionLike) => tone(s) === 'broken' && s.lastBackupStatus === 'failed';
  shareNotice(
    f.shares.filter(failing),
    (name) => `The backup of "${name}" is failing.`,
    (n) => `The backup of ${n} shares is failing.`,
    'broken',
  );
  shareNotice(
    backed.filter((s) => tone(s) === 'broken' && !failing(s)),
    (name) => `The backup check for "${name}" is failing.`,
    (n) => `The backup check for ${n} shares is failing.`,
    'broken',
  );
  shareNotice(
    f.shares.filter((s) => !shareBackedUp(s) && !failing(s) && tone(s) !== 'none'),
    (name) => `"${name}" is not backed up.`,
    (n) => `${n} shares are not backed up.`,
    'hold',
  );
  shareNotice(
    backed.filter((s) => tone(s) === 'hold'),
    (name) => `The backup of "${name}" has not been checked.`,
    (n) => `The backup of ${n} shares has not been checked.`,
    'hold',
  );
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
  tone: ShareTone;
  /** What these shares have in common, e.g. "No backup yet". */
  line: string;
  names: string[];
}

/** Shares in the same state as one row, worst first. */
export function protectionGroups(shares: readonly ShareProtectionLike[], now: number = Date.now()): ProtectionGroup[] {
  const groups = new Map<string, ProtectionGroup>();
  for (const sh of worstFirst(shares)) {
    const tone = shareTone(sh.status);
    const line = tone === 'on' || tone === 'none' ? shareToneLabel(sh.status) : shareLine(sh, now);
    const key = `${tone}\n${line}`;
    const g = groups.get(key) ?? { tone, line, names: [] };
    g.names.push(sh.name);
    groups.set(key, g);
  }
  return [...groups.values()];
}
