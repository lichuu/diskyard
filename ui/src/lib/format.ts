// Small formatters shared by the status pages.

// Disk makers count in powers of ten, and so does the label on the box.
export function bytes(n: number | null | undefined): string {
  if (n == null) return '';
  const units = ['B', 'kB', 'MB', 'GB', 'TB', 'PB'];
  let i = 0;
  let v = n;
  while (v >= 1000 && i < units.length - 1) {
    v /= 1000;
    i++;
  }
  return `${v >= 100 || i === 0 ? Math.round(v) : v.toFixed(1)} ${units[i]}`;
}

export function ago(iso: string | null | undefined, now = Date.now()): string {
  if (!iso) return '';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  const s = Math.max(0, Math.round((now - t) / 1000));
  if (s < 60) return 'just now';
  const m = Math.round(s / 60);
  if (m < 60) return `${m} minute${m === 1 ? '' : 's'} ago`;
  const h = Math.round(m / 60);
  if (h < 48) return `${h} hour${h === 1 ? '' : 's'} ago`;
  const d = Math.round(h / 24);
  return `${d} days ago`;
}

export function when(iso: string): string {
  const t = new Date(iso);
  return Number.isNaN(t.getTime()) ? iso : t.toLocaleString();
}

// 27861 hours means little; "3.2 years" does.
export function runtime(hours: number | null | undefined): string {
  if (hours == null) return '';
  if (hours < 48) return `${hours} hours`;
  if (hours < 24 * 60) return `${Math.round(hours / 24)} days`;
  return `${(hours / 8766).toFixed(1)} years`;
}
