// The measurements charted on the Overview.
export const activityCharts = [
  { key: 'cpu_pct', label: 'Processor', unit: '%' },
  { key: 'mem_pct', label: 'Memory', unit: '%' },
  { key: 'disk_mbps', label: 'Disk speed', unit: 'MB/s' },
  { key: 'net_mbps', label: 'Network speed', unit: 'MB/s' },
  { key: 'storage_used_pct', label: 'Storage used', unit: '%' },
] as const;
