// The measurements charted on the Overview, each in its own color (see the
// --chart-* tokens in app.css).
export const activityCharts = [
  { key: 'cpu_pct', label: 'Processor', unit: '%', color: 'var(--chart-cpu)' },
  { key: 'mem_pct', label: 'Memory', unit: '%', color: 'var(--chart-mem)' },
  { key: 'disk_mbps', label: 'Disk speed', unit: 'MB/s', color: 'var(--chart-disk)' },
  { key: 'net_mbps', label: 'Network speed', unit: 'MB/s', color: 'var(--chart-net)' },
] as const;
