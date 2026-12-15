// A disk's temperature over time: the scale of its chart and its words.

export interface TempPoint {
  ts: number;
  c: number;
}

export interface TempScale {
  lo: number;
  hi: number;
  ticks: number[];
}

/**
 * The °C axis: round numbers a little past the readings, and far enough up
 * that the warning limit is on the chart even when the disk runs cool.
 */
export function tempScale(min: number, max: number, warn: number): TempScale {
  const top = Math.max(max, warn > 0 ? warn : max);
  // The finest step that needs no more than four labels on a 60px axis.
  for (const step of [5, 10, 20, 50]) {
    const lo = Math.floor((min - 1) / step) * step;
    let hi = Math.ceil((top + 1) / step) * step;
    if (hi - lo < 2 * step) hi = lo + 2 * step;
    if ((hi - lo) / step > 3 && step < 50) continue;
    const ticks: number[] = [];
    for (let v = lo; v <= hi; v += step) ticks.push(v);
    return { lo, hi, ticks };
  }
  return { lo: 0, hi: 100, ticks: [0, 50, 100] };
}

/** The readings of one series as points, oldest first, skipping gaps in the data. */
export function tempPoints(series: readonly { ts: number; mean: number }[] | null | undefined): TempPoint[] {
  return (series ?? [])
    .filter((p) => Number.isFinite(p.mean) && p.mean > 0)
    .map((p) => ({ ts: p.ts, c: Math.round(p.mean * 10) / 10 }))
    .sort((a, b) => a.ts - b.ts);
}

/** "31–37°C" over the shown span, or one value when it did not move. */
export function tempRangeWords(pts: readonly TempPoint[]): string {
  if (pts.length === 0) return '';
  const lo = Math.round(Math.min(...pts.map((p) => p.c)));
  const hi = Math.round(Math.max(...pts.map((p) => p.c)));
  return lo === hi ? `${lo}°C` : `${lo}–${hi}°C`;
}
