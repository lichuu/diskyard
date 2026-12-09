// The Performance page's numbers: the shape GET /api/history returns, and
// the small sums and words the charts need. Pure, so they have unit tests.
import { bytes } from './format.ts';

export type RangeName = 'hour' | 'day' | 'month' | 'year';

export interface Forecast {
  days: number;
  basedOnDays: number;
  bytesPerDay: number;
}

export interface Series {
  group: 'disk' | 'net' | 'system' | 'space' | 'clients';
  subject: string;
  metric: string;
  unit: 'B/s' | '%' | 'B' | '';
  mean: (number | null)[];
  peak?: (number | null)[];
  now: number | null;
  average: number | null;
  max: number | null;
  capacity?: number;
  fullIn?: Forecast;
}

export interface HistoryView {
  range: RangeName;
  step: number;
  start: string;
  end: string;
  since: string | null;
  sampleSeconds: number;
  series: Series[];
  notes: string[];
}

export function find(v: HistoryView | null, group: string, subject: string, metric: string): Series | undefined {
  return v?.series.find((s) => s.group === group && s.subject === subject && s.metric === metric);
}

// A value in its unit: "12.3 MB/s", "41%", "4.1 TB", "0.52".
export function valueText(v: number | null | undefined, unit: string): string {
  if (v == null || Number.isNaN(v)) return '–';
  switch (unit) {
    case 'B/s':
      return bytes(v) + '/s';
    case 'B':
      return bytes(v);
    case '%':
      return v > 0 && v < 1 ? '<1%' : `${Math.round(v)}%`;
  }
  return Number.isInteger(v) ? String(v) : v.toFixed(2);
}

// The top of a chart's scale: the next round number at or above v (1, 1.5, 2,
// 2.5 or 5 times a power of ten), so the scale moves seldom as values come
// in and its labels are plain.
export function niceMax(v: number): number {
  if (!(v > 0) || !Number.isFinite(v)) return 1;
  const p = 10 ** Math.floor(Math.log10(v));
  for (const m of [1, 1.5, 2, 2.5, 5, 10]) if (m * p >= v * 0.999999) return m * p;
  return 10 * p;
}

// The runs of recorded values, each a list of [index, value]; a null ends a
// run, so a gap in the record is a gap in the line.
export function runs(values: (number | null)[]): [number, number][][] {
  const out: [number, number][][] = [];
  let cur: [number, number][] = [];
  values.forEach((v, i) => {
    if (v == null) {
      if (cur.length) out.push(cur);
      cur = [];
    } else cur.push([i, v]);
  });
  if (cur.length) out.push(cur);
  return out;
}

// How many points hold a value.
export function recorded(values: (number | null)[]): number {
  return values.reduce((n: number, v) => (v == null ? n : n + 1), 0);
}

// Used space as a share of the pool's size, point by point.
export function percentOf(values: (number | null)[], capacity: number | undefined): (number | null)[] {
  if (!capacity) return values.map(() => null);
  return values.map((v) => (v == null ? null : (v / capacity) * 100));
}

// "in about 5 months", from a forecast's days, as the server's DurationText.
export function durationText(days: number): string {
  const plural = (n: number, one: string) => (n === 1 ? `1 ${one}` : `${n} ${one}s`);
  if (days < 14) return plural(Math.max(1, Math.round(days)), 'day');
  if (days < 60) return plural(Math.round(days / 7), 'week');
  if (days < 730) return plural(Math.round(days / 30.4), 'month');
  return plural(Math.round(days / 365), 'year');
}

// How long ago recording began: "4 minutes", "3 hours", "2 days".
export function sinceText(since: string, now: number): string {
  const s = Math.max(0, (now - Date.parse(since)) / 1000);
  if (s < 90) return 'less than 2 minutes';
  const m = Math.round(s / 60);
  if (m < 90) return `${m} minutes`;
  const h = Math.round(m / 60);
  if (h < 48) return `${h} hours`;
  return `${Math.round(h / 24)} days`;
}

// The time of point i, in milliseconds: the middle of its step.
export function pointTime(v: HistoryView, i: number): number {
  return Date.parse(v.start) + (i + 0.5) * v.step * 1000;
}

// A time as the range wants it: seconds for the hour, the day and month
// for longer ranges.
export function timeText(ms: number, range: RangeName, locale?: string): string {
  const d = new Date(ms);
  switch (range) {
    case 'hour':
      return d.toLocaleTimeString(locale, { hour: '2-digit', minute: '2-digit', second: '2-digit' });
    case 'day':
      return d.toLocaleTimeString(locale, { hour: '2-digit', minute: '2-digit' });
    case 'month':
      return d.toLocaleString(locale, { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });
  }
  return d.toLocaleDateString(locale, { day: 'numeric', month: 'short', year: 'numeric' });
}

// Where the time axis is labelled: a few round times inside [start, end],
// as [ms, label].
export function timeTicks(startMs: number, endMs: number, range: RangeName, want: number, locale?: string): [number, string][] {
  const span = endMs - startMs;
  const steps: Record<RangeName, number[]> = {
    hour: [5, 10, 15, 20, 30].map((m) => m * 60_000),
    day: [1, 2, 3, 4, 6, 8, 12].map((h) => h * 3_600_000),
    month: [1, 2, 3, 5, 7, 10, 14].map((d) => d * 86_400_000),
    year: [1, 2, 3, 4, 6].map((mo) => mo * 30.4 * 86_400_000),
  };
  const every = steps[range].find((s) => span / s <= want) ?? steps[range][steps[range].length - 1];
  const out: [number, string][] = [];
  if (range === 'year') {
    // Firsts of months, every n months.
    const n = Math.round(every / (30.4 * 86_400_000));
    const d = new Date(startMs);
    d.setDate(1);
    d.setHours(0, 0, 0, 0);
    while (d.getTime() <= endMs) {
      if (d.getTime() >= startMs && d.getMonth() % n === 0) out.push([d.getTime(), d.toLocaleDateString(locale, { month: 'short', year: d.getMonth() === 0 ? 'numeric' : undefined })]);
      d.setMonth(d.getMonth() + 1);
    }
    return out;
  }
  // Round in local time: whole minutes, hours or midnights.
  const offset = new Date(startMs).getTimezoneOffset() * 60_000;
  let t = Math.ceil((startMs - offset) / every) * every + offset;
  for (; t <= endMs; t += every) {
    const d = new Date(t);
    const label =
      range === 'month'
        ? d.toLocaleDateString(locale, { day: 'numeric', month: 'short' })
        : d.toLocaleTimeString(locale, { hour: '2-digit', minute: '2-digit' });
    out.push([t, label]);
  }
  return out;
}
