// The bell's list: what the Overview finds (thingsToLookAt) and the server's
// active alerts, as one list, worst first, each condition once. And which of
// them the owner has put away.
import type { LookItem, Tone } from './overview';

/** An active alert as GET /api/v1/alerts reports it. */
export interface AlertLike {
  key: string;
  source: string;
  level: string;
  message: string;
}

/** The one thing an item is about, for its page to open and scroll to. For
 * shares the name is their group's id (ShareGroupId). */
export interface Reveal {
  kind: 'pool' | 'disk' | 'job' | 'shares';
  name: string;
}

export interface BellItem extends LookItem {
  /**
   * Names what the item says. When the item changes (a count goes up, a
   * warning becomes a failure) the key changes too, so a dismissal of the
   * old one no longer hides it.
   */
  key: string;
  /** The pool, disk, job or group of shares it names, when there is one. */
  reveal?: Reveal;
}

/** One notice put away, as GET /api/v1/me/dismissed-notices stores it. */
export interface Dismissal {
  key: string;
  /** When it shows again. Absent: while it says the same thing. */
  until?: string;
}

/**
 * Something broken (data at risk, a failed disk, a stopped service) can be
 * put away for a day at most: long enough to stop it nagging while it is
 * being fixed, short enough that it cannot be forgotten.
 */
export const FAILURE_HIDE_MS = 24 * 60 * 60 * 1000;

const toneRank: Record<Tone, number> = { broken: 0, hold: 1, on: 2 };

// cyrb53: a short, stable digest, so a key stays small whatever the text.
function digest(s: string): string {
  let h1 = 0xdeadbeef;
  let h2 = 0x41c6ce57;
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    h1 = Math.imul(h1 ^ c, 2654435761);
    h2 = Math.imul(h2 ^ c, 1597334677);
  }
  h1 = Math.imul(h1 ^ (h1 >>> 16), 2246822507) ^ Math.imul(h2 ^ (h2 >>> 13), 3266489909);
  h2 = Math.imul(h2 ^ (h2 >>> 16), 2246822507) ^ Math.imul(h1 ^ (h1 >>> 13), 3266489909);
  return (4294967296 * (2097151 & h2) + (h1 >>> 0)).toString(36);
}

function keyOf(tone: Tone, parts: string[]): string {
  return `${tone}-${digest(`${tone}\n${parts.join('\n')}`)}`;
}

/**
 * What a notice is about, when an alert can report the same thing. The
 * texts are thingsToLookAt's and the storage report's own words.
 */
export function noticeSubject(text: string): string | null {
  const rules: [RegExp, (m: RegExpMatchArray) => string][] = [
    [/\(SMB\) is stopped/, () => 'service:samba'],
    [/\(NFS\) is stopped/, () => 'service:nfs'],
    [/^Shares on this server do not match/, () => 'files:drift'],
    [/^Sharing is not set up yet/, () => 'samba:include'],
    [/^Disk (\S+)(?: \(serial [^)]*\))? (is failing|shows early signs)/, (m) => `disk:${m[1]}:health`],
    [/^Disk (\S+)(?: \(serial [^)]*\))? temperature/, (m) => `disk:${m[1]}:temp`],
    [/^Btrfs filesystem (\S+) has never been scrubbed/, (m) => `pool:${m[1]}:scrub-never`],
    [/^Btrfs filesystem (\S+) was last scrubbed/, (m) => `pool:${m[1]}:scrub-overdue`],
    [/^Btrfs filesystem (\S+): the last scrub found errors/, (m) => `pool:${m[1]}:scrub-errors`],
    [/^ZFS pool (\S+): /, (m) => `pool:${m[1]}:state`],
    // The storage report's SnapRAID lines are all the array's state.
    [/^SnapRAID/, () => 'pool:snapraid:state'],
  ];
  for (const [re, subject] of rules) {
    const m = text.match(re);
    if (m) return subject(m);
  }
  return null;
}

/** What an alert is about, in noticeSubject's terms. */
export function alertSubject(key: string): string | null {
  let m: RegExpMatchArray | null;
  if ((m = key.match(/^service:(samba|nfs):(missing|stopped)$/))) return `service:${m[1]}`;
  if (key === 'files:drift') return 'files:drift';
  if (key === 'samba:include-missing') return 'samba:include';
  if ((m = key.match(/^disk:([^:]+):(failing|warning)$/))) return `disk:${m[1]}:health`;
  if ((m = key.match(/^disk:([^:]+):temp$/))) return `disk:${m[1]}:temp`;
  if ((m = key.match(/^pool:[^:]+:([^:]+):(scrub-never|scrub-overdue|scrub-errors|state)$/))) return `pool:${m[1]}:${m[2]}`;
  return null;
}

/** The pool, disk or job a subject or alert key names. */
export function revealOf(keyOrSubject: string | null): Reveal | undefined {
  if (!keyOrSubject) return undefined;
  let m: RegExpMatchArray | null;
  if ((m = keyOrSubject.match(/^pool:[^:]+:([^:]+):[^:]+$/)) || (m = keyOrSubject.match(/^pool:([^:]+):[^:]+$/))) {
    return { kind: 'pool', name: m[1] };
  }
  if ((m = keyOrSubject.match(/^disk:([^:]+):/))) return { kind: 'disk', name: m[1] };
  if ((m = keyOrSubject.match(/^job:([^:]+):/))) return { kind: 'job', name: m[1] };
  return undefined;
}

/** Where the owner can act on an alert. */
export function alertHref(a: AlertLike): string {
  if (a.key.startsWith('disk:')) return '#/storage';
  if (a.key.startsWith('remote:')) return '#/storage/remotes';
  if (a.key.startsWith('placement:')) return '#/storage/folders';
  switch (a.source) {
    case 'jobs':
      return '#/protection/jobs';
    case 'services':
      return '#/shares';
    default:
      return '#/storage';
  }
}

const neverGroup = /^(\d+) filesystems have never been scrubbed\.$/;
const neverOne = / has never been scrubbed\.?/;

interface Draft extends LookItem {
  parts: string[];
  subject: string | null;
  reveal?: Reveal;
}

/**
 * One list from both sources, worst first. When an alert reports what a
 * notice already says, they become one item: the alert's words (they name
 * things the way the owner does), the worse of the two tones, and the
 * notice's way to fix it. Filesystems never scrubbed stay one chore however
 * many there are and whichever source reports them.
 */
export function mergeAttention(items: readonly LookItem[], alerts: readonly AlertLike[]): BellItem[] {
  // Notices about the same thing (two SnapRAID lines) are one, in the words of the worse.
  const drafts: Draft[] = [];
  for (const i of items) {
    const subject = noticeSubject(i.text);
    const same = subject ? drafts.find((d) => d.subject === subject) : undefined;
    if (same) {
      same.parts.push(i.text);
      if (toneRank[i.tone] < toneRank[same.tone]) {
        same.tone = i.tone;
        same.text = i.text;
      }
      continue;
    }
    drafts.push({ ...i, parts: [i.text], subject, reveal: i.group ? { kind: 'shares', name: i.group } : revealOf(subject) });
  }
  const sorted = [...alerts].sort((a, b) => a.key.localeCompare(b.key));
  for (const a of sorted) {
    const tone: Tone = a.level === 'critical' ? 'broken' : 'hold';
    const subject = alertSubject(a.key);
    const same = subject ? drafts.find((d) => d.subject === subject) : undefined;
    const part = `alert ${a.key} ${a.level}`;
    if (same) {
      same.text = a.message;
      same.parts.push(part);
      if (toneRank[tone] < toneRank[same.tone]) same.tone = tone;
      if (!same.href && !same.fix) same.href = alertHref(a);
      same.reveal = revealOf(a.key) ?? same.reveal;
      continue;
    }
    drafts.push({ text: a.message, tone, href: alertHref(a), parts: [part], subject, reveal: revealOf(a.key) });
  }

  // Never scrubbed: one item, counted across both sources.
  const isNever = (d: Draft) => neverGroup.test(d.text) || (d.tone === 'hold' && neverOne.test(d.text));
  const never = drafts.filter(isNever);
  let out: Draft[] = drafts;
  if (never.length > 1) {
    const total = never.reduce((n, d) => n + Number(d.text.match(neverGroup)?.[1] ?? 1), 0);
    const first = never[0];
    const text = `${total} filesystems have never been scrubbed.`;
    out = drafts
      .filter((d) => d === first || !isNever(d))
      .map((d) => (d === first ? { ...d, text, parts: [text], href: d.href ?? '#/storage' } : d));
  }

  return out
    .map((d, i) => ({ d, i }))
    .sort((x, y) => toneRank[x.d.tone] - toneRank[y.d.tone] || x.i - y.i)
    .map(({ d }) => {
      const item: BellItem = { text: d.text, tone: d.tone, key: keyOf(d.tone, d.parts) };
      if (d.href) item.href = d.href;
      if (d.fix) item.fix = d.fix;
      if (d.reveal && (d.href || d.fix)) item.reveal = d.reveal;
      if (d.group) item.group = d.group;
      if (d.shareNames) item.shareNames = d.shareNames;
      return item;
    });
}

/**
 * Whether the owner put this item away. Something broken stays away only
 * until its day is up, whatever the stored list says.
 */
export function isDismissed(item: BellItem, list: readonly Dismissal[], now: number = Date.now()): boolean {
  const d = list.find((x) => x.key === item.key);
  if (!d) return false;
  const until = d.until ? Date.parse(d.until) : NaN;
  if (item.tone === 'broken') return until > now && until <= now + FAILURE_HIDE_MS + 60_000;
  return d.until ? until > now : true;
}

/** The list with these items put away: broken ones for a day, the rest while unchanged. */
export function dismiss(list: readonly Dismissal[], items: readonly BellItem[], now: number = Date.now()): Dismissal[] {
  const keys = new Set(items.map((i) => i.key));
  const next = list.filter((d) => !keys.has(d.key));
  for (const i of items) {
    next.push(i.tone === 'broken' ? { key: i.key, until: new Date(now + FAILURE_HIDE_MS).toISOString() } : { key: i.key });
  }
  return next;
}

/** The list with these items shown again. */
export function restore(list: readonly Dismissal[], items: readonly BellItem[]): Dismissal[] {
  const keys = new Set(items.map((i) => i.key));
  return list.filter((d) => !keys.has(d.key));
}

/**
 * The list without what no longer applies: items that are gone (so one that
 * comes back later shows again) and days that are up. Only for a list read
 * whole from the server.
 */
export function keepCurrent(list: readonly Dismissal[], items: readonly BellItem[], now: number = Date.now()): Dismissal[] {
  const keys = new Set(items.map((i) => i.key));
  return list.filter((d) => keys.has(d.key) && (!d.until || Date.parse(d.until) > now));
}

/** "until 14:30 tomorrow": when a hidden failure shows again. */
export function backAt(until: string | undefined, now: number = Date.now()): string {
  const t = until ? Date.parse(until) : NaN;
  if (!Number.isFinite(t)) return '';
  const at = new Date(t);
  const time = at.toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });
  const today = new Date(now);
  return at.toDateString() === today.toDateString() ? `until ${time} today` : `until ${time} tomorrow`;
}
