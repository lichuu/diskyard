// Plain words for the live storage status of saved folder placement rules.
// The server is the authority; this only turns what GET /api/v1/storage/folders
// reports into one badge and its reasons per rule.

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