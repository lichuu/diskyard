// The live measurements shown in the sidebar and on the Overview.
export const activityCharts = [
  { key: 'cpu_pct', label: 'Processor', unit: '%', color: '#4c9aff' },
  { key: 'mem_pct', label: 'Memory', unit: '%', color: '#36d399' },
  { key: 'disk_mbps', label: 'Disk speed', short: 'Disk', unit: 'MB/s', color: '#fbbf24' },
  { key: 'net_mbps', label: 'Network speed', short: 'Network', unit: 'MB/s', color: '#a78bfa' },
  { key: 'storage_used_pct', label: 'Storage used', unit: '%', color: '#f472b6' },
] as const;
