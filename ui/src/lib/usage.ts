// Space used over time, for the chart under each pool on the Overview: the
// readings in bytes, a scale that neither flattens nor blows up a change, the
// time labels, and the words (how much it changed, when it is full at this
// rate). No imports, so unit tests can load it.

const MINUTE = 60;
const HOUR = 3600;
const DAY = 86400;

export type UsageRange = '24h' | '7d' | '30d' | '1y';

export interface UsageRangeInfo {
  key: UsageRange;
  /** After "in": "+20 GiB in 7 days". */
  words: string;
  seconds: number;
  /** What the server keeps for this span: a reading every five minutes (0), or the mean of each hour or day. */
  bucket: 0 | 3600 | 86400;
  /** The history range to ask the server for. */
  source: '24h' | '7d' | '1y';
}

export const USAGE_RANGES: readonly UsageRangeInfo[] = [
  { key: '24h', words: '24 hours', seconds: DAY, bucket: 0, source: '24h' },
  { key: '7d', words: '7 days', seconds: 7 * DAY, bucket: HOUR, source: '7d' },
  { key: '30d', words: '30 days', seconds: 30 * DAY, bucket: DAY, source: '1y' },
  { key: '1y', words: 'a year', seconds: 365 * DAY, bucket: DAY, source: '1y' },
];

/** Least history worth a chart; less is a line of words. */
export const MIN_CHART = 3 * HOUR;

export function usageRange(key: UsageRange): UsageRangeInfo {
  return USAGE_RANGES.find((r) => r.key === key) ?? USAGE_RANGES[0];
}

/** A range is offered once the history clearly outlasts the shorter one. */
const OFFER_AFTER: Record<UsageRange, number> = { '24h': 0, '7d': 1.5 * DAY, '30d': 10 * DAY, '1y': 45 * DAY };

/** The ranges worth a button, given when the oldest reading was taken. */
export function usageRanges(first: number | null, now: number): UsageRange[] {
  if (first === null) return [];
  return USAGE_RANGES.filter((r) => now - first > OFFER_AFTER[r.key]).map((r) => r.key);
}

/** A month once there is one, else the longest there is; a year only on request. */
export function defaultUsageRange(offered: readonly UsageRange[]): UsageRange {
  for (const k of ['30d', '7d'] as const) if (offered.includes(k)) return k;
  return '24h';
}

export interface Reading {
  ts: number;
  mean: number;
}

export type SeriesMap = Record<string, readonly Reading[] | undefined>;

/**
 * When the oldest kept reading of these series was taken. Raw readings are
 * kept a day and hourly means a month: a tier that reaches back to its limit
 * has lost its start, so the next coarser one says.
 */
export function firstReading(
  tiers: { raw?: SeriesMap | null; hourly?: SeriesMap | null; daily?: SeriesMap | null },
  keys: readonly string[],
  now: number,
): number | null {
  const first = (m: SeriesMap | null | undefined) => {
    let t = Infinity;
    for (const k of keys) {
      const s = m?.[k];
      if (s && s.length > 0) t = Math.min(t, s[0].ts);
    }
    return t;
  };
  const raw = first(tiers.raw);
  const hourly = first(tiers.hourly);
  const daily = first(tiers.daily);
  if (Number.isFinite(raw) && raw > now - 23 * HOUR) return raw;
  if (Number.isFinite(hourly) && hourly > now - 6.9 * DAY) return Math.min(hourly, raw);
  const t = Math.min(raw, hourly, daily);
  return Number.isFinite(t) ? t : null;
}

export interface UsagePoint {
  /** Where it is drawn: when the reading was taken, or the middle of the hour or day a mean covers. */
  ts: number;
  /** When the reading, or the hour or day it covers, starts. */
  from: number;
  used: number;
  /** The pool as the storage report sees it now, not a kept reading. */
  now?: boolean;
}

/**
 * One pool's space used, in bytes, oldest first. Readings from before the
 * server kept bytes are a percent of the pool's size today. The pool as it is
 * now ends the line, so the chart ends where the meter above it is.
 */
export function usagePoints(input: {
  pct?: readonly Reading[] | null;
  bytes?: readonly Reading[] | null;
  sizeBytes: number;
  bucket: number;
  since: number;
  now: number;
  live?: { ts: number; used: number } | null;
}): UsagePoint[] {
  const used = new Map<number, number>();
  if (input.sizeBytes > 0) for (const r of input.pct ?? []) used.set(r.ts, (r.mean / 100) * input.sizeBytes);
  for (const r of input.bytes ?? []) used.set(r.ts, r.mean);
  const out: UsagePoint[] = [];
  for (const [from, bytes] of [...used].sort((a, b) => a[0] - b[0])) {
    const ts = from + Math.max(0, Math.min(input.bucket, input.now - from)) / 2;
    if (ts < input.since || ts > input.now || !Number.isFinite(bytes)) continue;
    out.push({ ts, from, used: Math.max(0, bytes) });
  }
  const live = input.live;
  const last = out[out.length - 1];
  if (live && Number.isFinite(live.used) && live.ts >= input.since && (!last || live.ts > last.ts + MINUTE)) {
    out.push({ ts: live.ts, from: live.ts, used: Math.max(0, live.used), now: true });
  }
  return out;
}

/** The line's runs: a gap of a few missed readings (the server was off) is not drawn across. */
export function usageRuns(pts: readonly UsagePoint[], bucket: number): UsagePoint[][] {
  const gap = bucket === 0 ? 30 * MINUTE : 3 * bucket;
  const runs: UsagePoint[][] = [];
  for (const p of pts) {
    const run = runs[runs.length - 1];
    if (run && p.ts - run[run.length - 1].ts <= gap) run.push(p);
    else runs.push([p]);
  }
  return runs;
}

const UNITS = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];

function byteUnit(v: number): { size: number; name: string } {
  let i = 0;
  while (v >= 1024 && i < UNITS.length - 1) {
    v /= 1024;
    i++;
  }
  return { size: 1024 ** i, name: UNITS[i] };
}

/** Three figures, for a read-out: 5.12 TiB, 47.3 GiB, 468 GiB. */
export function fmtUsed(bytes: number): string {
  if (!(bytes > 0)) return '0 B';
  const u = byteUnit(bytes);
  const v = bytes / u.size;
  return `${v.toFixed(u.size === 1 || v >= 100 ? 0 : v >= 10 ? 1 : 2)} ${u.name}`;
}

/** The next round step down: 5, 2, 1, 0.5, 0.2, ... */
function smallerStep(s: number): number {
  const p = 10 ** Math.floor(Math.log10(s) + 1e-9);
  const m = Math.round(s / p);
  return m >= 5 ? 2 * p : m >= 2 ? p : p / 2;
}

export interface UsageScale {
  lo: number;
  hi: number;
  /** Round values between lo and hi; every other one is labelled when there are three or more. */
  ticks: { value: number; label: string | null }[];
  /** The top is the pool's size, drawn as the line where it is full. */
  full: boolean;
}

/**
 * The span the chart shows: the line with a little room, and at least a
 * fortieth of the pool, so a wiggle stays flat instead of filling the chart.
 * Up to the pool's size when the line gets close to it, so how near full it
 * is shows.
 */
export const MIN_SPAN = 1 / 40;

export function usageScale(min: number, max: number, size: number): UsageScale {
  let lo = Math.min(min, max);
  let hi = Math.max(min, max);
  const least = size > 0 ? size * MIN_SPAN : Math.max(hi / 20, 1);
  if (hi - lo < least) {
    const mid = (lo + hi) / 2;
    lo = mid - least / 2;
    hi = mid + least / 2;
  }
  const pad = (hi - lo) * 0.1;
  lo -= pad;
  hi += pad;
  if (lo < 0) {
    hi -= lo;
    lo = 0;
  }
  let full = false;
  if (size > 0 && size >= max && size - hi < (hi - lo) / 2) {
    const span = hi - lo;
    full = true;
    hi = size;
    lo = Math.max(0, Math.min(lo, size - span));
  }
  const unit = byteUnit(Math.max(hi, 1));
  // The biggest round step that puts at least two lines inside; none so close
  // under the full line that their labels would touch.
  const top = full ? hi - 0.22 * (hi - lo) : hi;
  const inside = (s: number) => {
    const first = Math.ceil(lo / s - 1e-9);
    const last = Math.floor(top / s + 1e-9);
    return { first, count: last - first + 1 };
  };
  let step = 10 ** Math.ceil(Math.log10((hi - lo) / unit.size)) * unit.size;
  while (inside(step).count < 2 && step > unit.size / 1000) step = smallerStep(step / unit.size) * unit.size;
  const { first, count } = inside(step);
  const digits = Math.max(0, -Math.floor(Math.log10(step / unit.size) + 1e-9));
  const ticks: UsageScale['ticks'] = [];
  for (let i = 0; i < count; i++) {
    const n = first + i;
    const value = n * step;
    // Three or more lines: every other one is labelled, the lowest always.
    const label = count < 3 || i % 2 === 0 ? `${(value / unit.size).toFixed(digits)} ${unit.name}` : null;
    ticks.push({ value, label });
  }
  return { lo, hi, ticks, full };
}

const fmtCache = new Map<string, Intl.DateTimeFormat>();
function dtf(locale: string | undefined, opts: Intl.DateTimeFormatOptions): Intl.DateTimeFormat {
  const key = `${locale ?? ''}|${JSON.stringify(opts)}`;
  let f = fmtCache.get(key);
  if (!f) {
    f = new Intl.DateTimeFormat(locale, opts);
    fmtCache.set(key, f);
  }
  return f;
}
const at = (ts: number) => new Date(ts * 1000);
const fmtHour = (ts: number, locale?: string) => dtf(locale, { hour: 'numeric' }).format(at(ts));
const fmtClock = (ts: number, locale?: string) => dtf(locale, { hour: 'numeric', minute: '2-digit' }).format(at(ts));
const fmtDate = (ts: number, locale?: string) => dtf(locale, { month: 'short', day: 'numeric' }).format(at(ts));
const fmtWeekday = (ts: number, locale?: string) => dtf(locale, { weekday: 'short' }).format(at(ts));

export interface TimeTick {
  ts: number;
  label: string;
}

type TickKind = { unit: 'hour' | 'day' | 'week' | 'month'; n: number };
const TICK_STEPS: TickKind[] = [
  { unit: 'hour', n: 1 }, { unit: 'hour', n: 2 }, { unit: 'hour', n: 3 }, { unit: 'hour', n: 6 }, { unit: 'hour', n: 12 },
  { unit: 'day', n: 1 }, { unit: 'day', n: 2 }, { unit: 'week', n: 1 }, { unit: 'week', n: 2 },
  { unit: 'month', n: 1 }, { unit: 'month', n: 2 }, { unit: 'month', n: 3 }, { unit: 'month', n: 6 },
];

const dayNumber = (d: Date) => Math.round(Date.UTC(d.getFullYear(), d.getMonth(), d.getDate()) / 86400000);

/** Walks local hours, days or months from t0 to t1 and keeps the round ones; null past the limit. */
function ticksOf(step: TickKind, t0: number, t1: number, limit: number): Date[] | null {
  const d = at(t0);
  d.setMinutes(0, 0, 0);
  if (step.unit !== 'hour') d.setHours(0);
  if (step.unit === 'month') d.setDate(1);
  const aligned = (x: Date) => {
    if (step.unit === 'hour') return x.getHours() % step.n === 0;
    if (step.unit === 'day') return dayNumber(x) % step.n === 0;
    if (step.unit === 'week') return x.getDay() === 1 && Math.floor(dayNumber(x) / 7) % step.n === 0;
    return x.getMonth() % step.n === 0;
  };
  const out: Date[] = [];
  for (let guard = 0; guard < 4000 && d.getTime() <= t1 * 1000; guard++) {
    if (d.getTime() >= t0 * 1000 && aligned(d)) {
      out.push(new Date(d));
      if (out.length > limit) return null;
    }
    if (step.unit === 'hour') d.setHours(d.getHours() + 1);
    else if (step.unit === 'month') d.setMonth(d.getMonth() + 1);
    else d.setDate(d.getDate() + 1);
  }
  return out;
}

/** Labels along the time axis: the finest step that leaves room, on round hours, days or months. */
export function timeTicks(t0: number, t1: number, maxTicks: number, locale?: string): TimeTick[] {
  for (const step of TICK_STEPS) {
    const ds = ticksOf(step, t0, t1, maxTicks);
    if (!ds || ds.length === 0) continue;
    return ds.map((d) => {
      const ts = d.getTime() / 1000;
      let label: string;
      if (step.unit === 'hour') label = d.getHours() === 0 ? fmtDate(ts, locale) : fmtHour(ts, locale);
      else if (step.unit === 'month') label = d.getMonth() === 0 ? String(d.getFullYear()) : dtf(locale, { month: 'short' }).format(d);
      else if (step.unit === 'day' && t1 - t0 <= 8 * DAY) label = fmtWeekday(ts, locale);
      else label = fmtDate(ts, locale);
      return { ts, label };
    });
  }
  return [];
}

const sameDay = (a: number, b: number) => at(a).toDateString() === at(b).toDateString();

/** When a reading was taken, after "since" or as a read-out: "3:05 PM", "9 PM yesterday", "Dec 9". */
export function whenWords(ts: number, now: number, bucket: number, locale?: string): string {
  // A day's mean covers a day in UTC; its middle names the day here.
  if (bucket >= DAY) return fmtDate(ts + DAY / 2, locale);
  const clock = bucket >= HOUR ? fmtHour(ts, locale) : fmtClock(ts, locale);
  if (sameDay(ts, now)) return clock;
  if (sameDay(ts + DAY, now)) return `${clock} yesterday`;
  if (sameDay(ts - DAY, now)) return `${clock} tomorrow`;
  return `${fmtDate(ts, locale)}, ${clock}`;
}

/** What one point of the line says, for the read-out under the pointer. */
export function readoutWords(p: UsagePoint, now: number, bucket: number, locale?: string): string {
  if (p.now) return `${fmtUsed(p.used)} used now`;
  const recent = bucket < DAY && (sameDay(p.from, now) || sameDay(p.from + DAY, now));
  return `${fmtUsed(p.used)} used ${recent ? 'at' : 'on'} ${whenWords(p.from, now, bucket, locale)}`;
}

/** How well a straight line fits: 1 for steady growth, low for one jump or a fill-and-empty cycle. */
export function steadiness(pts: readonly UsagePoint[]): number {
  const n = pts.length;
  if (n < 3) return 0;
  const mx = pts.reduce((s, p) => s + p.ts, 0) / n;
  const my = pts.reduce((s, p) => s + p.used, 0) / n;
  let sxx = 0;
  let syy = 0;
  let sxy = 0;
  for (const p of pts) {
    const dx = p.ts - mx;
    const dy = p.used - my;
    sxx += dx * dx;
    syy += dy * dy;
    sxy += dx * dy;
  }
  return sxx > 0 && syy > 0 ? (sxy * sxy) / (sxx * syy) : 0;
}

/** Furthest ahead a rate is carried, as a multiple of the time it was measured over. */
export const REACH = 30;
const MAX_AHEAD = 5 * 365 * DAY;

/**
 * Seconds until the pool is full if it keeps filling as it did over these
 * points, or null when the points do not support saying so: too short, not
 * growing, growing in one jump or in cycles, already full, or so far ahead
 * that the history behind it is too short to carry the rate there.
 */
export function fullIn(pts: readonly UsagePoint[], size: number): number | null {
  if (pts.length < 3 || !(size > 0)) return null;
  const first = pts[0];
  const last = pts[pts.length - 1];
  const span = last.ts - first.ts;
  if (span < 2 * HOUR) return null;
  const rate = (last.used - first.used) / span;
  const free = size - last.used;
  if (!(rate > 0) || free <= size * 0.005) return null;
  if (steadiness(pts) < 0.5) return null;
  const t = free / rate;
  return t <= REACH * span && t <= MAX_AHEAD ? t : null;
}

export function durationWords(s: number): string {
  if (s < HOUR) return 'under an hour';
  if (s < 36 * HOUR) {
    const h = Math.round(s / HOUR);
    return h === 1 ? 'about an hour' : `about ${h} hours`;
  }
  if (s < 60 * DAY) return `about ${Math.round(s / DAY)} days`;
  if (s < 548 * DAY) return `about ${Math.round(s / (30.44 * DAY))} months`;
  return `about ${Math.round(s / (365.25 * DAY))} years`;
}

export interface UsageWords {
  /** "+218 GiB in 24 hours", "No change since 3:05 PM". */
  change: string;
  /** "Full in about 4 months at this rate", when the history supports it. */
  full: string | null;
  /** Seconds until full, for anything that wants to rank or flag it. */
  fullInSeconds: number | null;
}

/** The line under a pool's chart. */
export function usageWords(
  pts: readonly UsagePoint[],
  size: number,
  range: UsageRangeInfo,
  now: number,
  fmt: (bytes: number) => string,
  locale?: string,
): UsageWords | null {
  if (pts.length < 2) return null;
  const first = pts[0];
  const last = pts[pts.length - 1];
  // The history starts inside the range: say from when, not "in 24 hours".
  const partial = first.from > now - range.seconds + Math.max(range.bucket, 15 * MINUTE);
  const period = partial ? `since ${whenWords(first.from, now, range.bucket, locale)}` : `in ${range.words}`;
  const delta = last.used - first.used;
  const change =
    Math.abs(delta) < Math.max(size * 1e-4, 1024 ** 2)
      ? `No change ${period}`
      : `${delta > 0 ? '+' : '−'}${fmt(Math.abs(delta))} ${period}`;
  const t = fullIn(pts, size);
  return { change, full: t === null ? null : `Full in ${durationWords(t)} at this rate`, fullInSeconds: t };
}
