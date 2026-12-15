// Pure helpers for showing disks and pools — no runtime dependencies so Node
// unit tests can import them directly.

export interface DiskLike {
  health: string;
  healthNote?: string;
  lastHealth?: string;
  available: boolean;
  inUseBy?: string;
  powerHours?: number;
}

/** Badge class for a disk health value. */
export function diskHealthClass(health: string): string {
  switch (health) {
    case 'ok':
      return 'ok';
    case 'failing':
      return 'bad';
    case 'warning':
      return 'warn';
    default:
      return '';
  }
}

/** The health word shown for a disk; a sleeping disk also shows its last reading. */
export function diskHealthLabel(d: DiskLike): string {
  if (d.health === 'asleep') {
    return d.lastHealth ? `asleep (last: ${d.lastHealth})` : 'asleep';
  }
  return d.health || 'unknown';
}

/** What the Usage column says about a disk. */
export function diskUsageLabel(d: DiskLike): string {
  if (d.inUseBy) return `In use: ${d.inUseBy}`;
  if (d.available) return 'Unused';
  if (d.health === 'failing') return 'Unused, not offered: failing';
  return 'Not offered (read-only)';
}

/**
 * Uncorrectable errors (SMART 187) beyond the count acknowledged for the
 * drive, as the server judges them; 0 when there are none.
 */
export function unacknowledgedErrors(d: { uncorrectableErrors?: number; uncorrectableErrorsAcknowledged?: number }): number {
  if (d.uncorrectableErrors == null) return 0;
  return Math.max(d.uncorrectableErrors - (d.uncorrectableErrorsAcknowledged ?? 0), 0);
}

/** Power-on time: hours under two days, then days, then years. */
export function fmtPowerOn(hours: number | undefined | null): string {
  if (hours == null) return '—';
  if (hours < 48) return `${hours} h`;
  const days = hours / 24;
  if (days < 730) return `${Math.round(days)} days`;
  return `${(days / 365).toFixed(1)} years`;
}

/**
 * A pool's last scrub: a date when Diskyard has one, else the tool's own
 * words (zpool status, snapraid status, md check).
 */
export function fmtLastScrub(raw: string | undefined | null, now: Date = new Date()): string {
  if (!raw) return '—';
  const m = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2}))(.*)$/.exec(raw);
  if (!m) return raw;
  const t = new Date(m[1]);
  if (Number.isNaN(t.getTime())) return raw;
  const days = Math.floor((now.getTime() - t.getTime()) / 86_400_000);
  const ago = days <= 0 ? 'today' : days === 1 ? '1 day ago' : `${days} days ago`;
  return `${t.toLocaleDateString()} (${ago})${m[2]}`;
}
