// The measurements charted on the Overview, each in its own color (see the
// --chart-* tokens in app.css).
export const activityCharts = [
  { key: 'cpu_pct', label: 'Processor', unit: '%', color: 'var(--chart-cpu)' },
  { key: 'mem_pct', label: 'Memory', unit: '%', color: 'var(--chart-mem)' },
  { key: 'disk_mbps', label: 'Disk speed', unit: 'MB/s', color: 'var(--chart-disk)' },
  { key: 'net_mbps', label: 'Network speed', unit: 'MB/s', color: 'var(--chart-net)' },
] as const;

/**
 * What to ask the server for. A day is a reading every 15 seconds, far more
 * than a tile a few hundred pixels wide can draw: 600 points are the low and
 * the high of every five minutes, about a pixel. The other ranges have few
 * enough as they are.
 */
export function activityQuery<R extends string>(range: R): { range: R; series: string[]; points?: number } {
  const series = activityCharts.map((c) => c.key);
  return range === '24h' ? { range, series, points: 600 } : { range, series };
}
