// How big a backup job's repository is and about what it costs: the facts in
// the job's opened row. Decimal units, as storage providers bill: 1 GB is
// 1000^3 bytes. Types only are imported, so unit tests can load it.
import type { JobFact } from './protection';
import type { UsageRangeInfo } from './usage';

export interface RepoUsageLike {
  currentBytes?: number;
  oldBytes?: number;
  measuredAt?: string;
  measuring: boolean;
  monthlyCost?: number;
  jobs: readonly { id: string; addedBytes?: number }[] | null;
  history?: readonly { ts: number; currentBytes: number; oldBytes?: number }[] | null;
}

const UNITS = ['B', 'kB', 'MB', 'GB', 'TB', 'PB'];

/** "136.4 GB", "4.2 TB", "512 B". */
export function fmtDecimal(bytes: number): string {
  if (!(bytes > 0)) return '0 B';
  if (bytes < 1000) return `${Math.round(bytes)} B`;
  let v = bytes;
  let i = 0;
  while (v >= 999.95 && i < UNITS.length - 1) {
    v /= 1000;
    i++;
  }
  return `${v.toFixed(1)} ${UNITS[i]}`;
}

/** "about $0.98 a month", "about $29 a month". */
export function costWords(cost: number): string {
  if (!(cost > 0)) return '$0 a month';
  if (cost < 0.01) return 'under $0.01 a month';
  return `about $${cost < 9.995 ? cost.toFixed(2) : Math.round(cost).toLocaleString('en-US')} a month`;
}

/** "136.4 GB, and 15.0 GB in old versions". */
export function storedWords(current: number, old: number | undefined): string {
  const now = fmtDecimal(current);
  if (old === undefined) return `${now}, old versions unknown`;
  return old > 0 ? `${now}, and ${fmtDecimal(old)} in old versions` : now;
}

/** A job's repository, for its opened row. when words a time: "3 hours ago". */
export function usageFacts(u: RepoUsageLike | undefined, jobId: string, when: (iso: string) => string): JobFact[] {
  if (!u) return [];
  const facts: JobFact[] = [];
  const add = (label: string, value: string) => facts.push({ label, values: [value] });
  if (u.currentBytes !== undefined) add('Stored', storedWords(u.currentBytes, u.oldBytes));
  const added = u.jobs?.find((j) => j.id === jobId)?.addedBytes;
  if (added !== undefined) add('Added by the last run', fmtDecimal(added));
  if (u.monthlyCost !== undefined) add('Cost', costWords(u.monthlyCost));
  add('Measured', u.measuring ? 'Measuring now' : u.measuredAt ? when(u.measuredAt) : 'never');
  return facts;
}

/** The job's facts with its repository's right after the repository. */
export function withUsage(facts: readonly JobFact[], usage: readonly JobFact[]): JobFact[] {
  const at = facts.findIndex((f) => f.label === 'Repository') + 1;
  return at === 0 ? [...facts, ...usage] : [...facts.slice(0, at), ...usage, ...facts.slice(at)];
}

/** What the growth chart covers: all that is kept of a year, one reading a day. */
export const GROWTH_RANGE: UsageRangeInfo = { key: '1y', words: 'a year', seconds: 365 * 86400, bucket: 86400, source: '1y' };

/**
 * The bytes stored on each day, old versions included when every day has
 * them: a day without would look like a drop. Nothing before two days.
 */
export function growthReadings(u: RepoUsageLike | undefined): { ts: number; mean: number }[] {
  const days = u?.history ?? [];
  if (days.length < 2) return [];
  const whole = days.every((d) => d.oldBytes !== undefined);
  return days.map((d) => ({ ts: d.ts, mean: d.currentBytes + (whole ? (d.oldBytes ?? 0) : 0) }));
}
