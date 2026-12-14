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

// One side's fullness, from the placement preview of a rule. The preview is
// the only place the machine reports free space under a branch directory, so
// a side it did not report is null: the card shows nothing for it rather
// than a zero.
export interface SideFill {
  // Used percent of the side, for the meter fill.
  pct: number;
  // Meter colour class: amber below keep free plus 10%, red below keep free.
  cls: '' | 'warn' | 'bad';
  // "410 GiB free of 930 GiB", formatted by the caller's fmt.
  text: string;
}

// A preview branch as far as the fullness reading goes.
interface PreviewBranch {
  directory: string;
  freeBytes: number;
  logicalBytes: number;
}

// sideFill reads one side of a rule from the preview's branches. A side may
// list more than one directory: used is their sum and free is the least of
// them, so the reading never claims more room than the fullest filesystem
// leaves. A directory of the side the preview did not report makes the whole
// side unknown. statfs can report a little less than nothing (reserved
// blocks), which is read as no room left.
export function sideFill(
  branches: PreviewBranch[] | null | undefined,
  dirs: string[] | null | undefined,
  reserveBytes: number,
  fmt: (bytes: number) => string,
): SideFill | null {
  const wanted = (dirs ?? []).filter((d) => d !== '');
  if (wanted.length === 0) return null;
  const found: PreviewBranch[] = [];
  for (const d of wanted) {
    const b = (branches ?? []).find((x) => x.directory === d);
    if (!b) return null;
    found.push(b);
  }
  const free = Math.max(0, Math.min(...found.map((b) => b.freeBytes)));
  const used = found.reduce((sum, b) => sum + b.logicalBytes, 0);
  const total = free + used;
  if (total <= 0) return null;
  const pct = Math.min(100, Math.max(0, Math.round((used / total) * 100)));
  const cls = free < reserveBytes ? 'bad' : free < reserveBytes * 1.1 ? 'warn' : '';
  return { pct, cls, text: `${fmt(free)} free of ${fmt(total)}` };
}

// waitingWords names what the preview says is waiting to move: the eligible
// files on the side new files do not land on. Empty when the preview reports
// nothing waiting, so the card says nothing rather than "0 B waiting".
export function waitingWords(
  preview: { eligibleFiles?: number; eligibleBytes?: number } | null | undefined,
  fmt: (bytes: number) => string,
): string {
  const bytes = preview?.eligibleBytes ?? 0;
  const files = preview?.eligibleFiles ?? 0;
  if (bytes > 0) return `${fmt(bytes)} waiting`;
  if (files > 0) return `${files} files waiting`;
  return '';
}