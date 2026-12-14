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

/** Everything that needs a look, most serious first. Empty means all is well. */
export function thingsToLookAt(f: OverviewFacts): LookItem[] {
  const out: LookItem[] = [];
  for (const p of f.problems) out.push({ text: p, tone: 'broken', href: '#/storage' });
  if (!f.smbActive) out.push({ text: 'Windows and Mac sharing (SMB) is stopped.', tone: 'broken', href: '#/shares' });
  if (!f.nfsActive) out.push({ text: 'Linux sharing (NFS) is stopped.', tone: 'broken', href: '#/shares' });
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
