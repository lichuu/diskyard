// Plain words for the live storage status of saved folder placement rules.
// The server is the authority; this only turns what GET /api/v1/storage/folders
// reports into one badge and its reasons per rule, and what the placement
// preview of a rule reports into one fullness reading per side.

// The verdict kinds the server knows today. The shapes below stay open on
// purpose: a kind this build has never heard of is handled as "not
// confirmed", not as a crash.
export type VerdictKind =
  | 'same'
  | 'missing'
  | 'wrong'
  | 'ambiguous'
  | 'degraded'
  | 'read-only'
  | 'not-mounted';

export interface BranchVerdict {
  kind: string;
  reason?: string;
  expected?: string;
  observed?: string;
}

export interface BranchWatch {
  dir: string;
  tier: string;
  verdict: BranchVerdict;
  // The filesystem under the directory, as the watch measured it: free and
  // total size in bytes. Absent when the watch did not confirm the approved
  // storage there, so a card shows no meter rather than a wrong one.
  freeBytes?: number;
  sizeBytes?: number;
}

export interface RuleWatch {
  id: string;
  clientPath: string;
  viewOK: boolean;
  viewReason?: string;
  branches?: BranchWatch[] | null;
}

export type WatchLevel = 'ok' | 'warning' | 'critical';

export interface WatchStatus {
  id: string;
  clientPath: string;
  level: WatchLevel;
  badge: string;
  reasons: string[];
}

const BADGES: Record<WatchLevel, string> = {
  ok: 'Storage as approved',
  warning: 'Storage needs attention',
  critical: 'Storage not as approved',
};

// The badge style class: green when the storage is what was approved, amber
// for reduced redundancy or a read-only mount, red when it is not.
export function watchBadgeClass(level: WatchLevel): string {
  return level === 'ok' ? 'ok' : level === 'warning' ? 'warn' : 'bad';
}

// watchStatuses turns the watch list into one badge per rule. A rule whose
// view is not up as recorded, or whose branch is not the approved storage,
// lists the reasons under it; a branch that reads "same" says nothing.
export function watchStatuses(watch: RuleWatch[] | null | undefined): WatchStatus[] {
  const out: WatchStatus[] = [];
  for (const w of watch ?? []) {
    const reasons: string[] = [];
    let level: WatchLevel = 'ok';
    if (!w.viewOK) {
      reasons.push(w.viewReason?.trim() || `The view at ${w.clientPath} is not mounted as recorded.`);
      level = 'critical';
    }
    for (const b of w.branches ?? []) {
      if (b.verdict?.kind === 'same') continue;
      reasons.push(`${b.tier} branch ${b.dir}: ${b.verdict?.reason?.trim() || 'no reason was given.'}`);
      if (b.verdict?.kind === 'degraded' || b.verdict?.kind === 'read-only') {
        if (level !== 'critical') level = 'warning';
      } else {
        level = 'critical';
      }
    }
    out.push({ id: w.id, clientPath: w.clientPath, level, badge: BADGES[level], reasons });
  }
  return out;
}

// One side's fullness, from the watch's branches. A side the watch did not
// report, or reported without confirmed sizes, is null: the card shows
// nothing for it rather than a zero.
export interface SideFill {
  // Used percent of the side, for the meter fill.
  pct: number;
  // Meter colour class: amber below keep free plus 10%, red below keep free.
  cls: '' | 'warn' | 'bad';
  // "410 GiB free of 930 GiB", formatted by the caller's fmt.
  text: string;
}

// sideFill reads one side of a rule from the branches the watch reports for
// it. A side may list more than one directory: when they sit on different
// filesystems the reading is the one with the least free space, so the card
// never claims more room than the fullest filesystem leaves. A directory the
// watch did not report, or reported without sizes, makes the whole side
// unknown. statfs can report a little less than nothing (reserved blocks),
// which is read as no room left.
export function sideFill(
  branches: BranchWatch[] | null | undefined,
  dirs: string[] | null | undefined,
  reserveBytes: number,
  fmt: (bytes: number) => string,
): SideFill | null {
  const wanted = (dirs ?? []).filter((d) => d !== '');
  if (wanted.length === 0) return null;
  let leastFree = -1;
  let size = 0;
  for (const d of wanted) {
    const b = (branches ?? []).find((x) => x.dir === d);
    if (!b || b.freeBytes == null || b.sizeBytes == null || b.sizeBytes <= 0) return null;
    if (leastFree < 0 || b.freeBytes < leastFree) {
      leastFree = b.freeBytes;
      size = b.sizeBytes;
    }
  }
  const free = Math.max(0, leastFree);
  const pct = Math.min(100, Math.max(0, Math.round(((size - free) / size) * 100)));
  const cls = free < reserveBytes ? 'bad' : free < reserveBytes * 1.1 ? 'warn' : '';
  return { pct, cls, text: `${fmt(free)} free of ${fmt(size)}` };
}
