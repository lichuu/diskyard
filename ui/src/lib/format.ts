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
  if (hours < 48) return `${hours} hour${hours === 1 ? '' : 's'}`;
  if (hours < 24 * 60) return `${Math.round(hours / 24)} days`;
  return `${(hours / 8766).toFixed(1)} years`;
}

// "in 3 hours" for a time still to come; "any moment" once it has passed.
export function until(iso: string | null | undefined, now = Date.now()): string {
  if (!iso) return '';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  const s = Math.round((t - now) / 1000);
  if (s < 60) return 'any moment';
  const m = Math.round(s / 60);
  if (m < 60) return `in ${m} minute${m === 1 ? '' : 's'}`;
  const h = Math.round(m / 60);
  if (h < 48) return `in ${h} hour${h === 1 ? '' : 's'}`;
  return `in ${Math.round(h / 24)} days`;
}

// How long something took: "41 minutes", "2 h 5 min".
export function took(seconds: number | null | undefined): string {
  if (seconds == null) return '';
  if (seconds < 1.5) return '1 second';
  if (seconds < 90) return `${Math.round(seconds)} seconds`;
  const m = Math.round(seconds / 60);
  if (m < 90) return `${m} minutes`;
  return `${Math.floor(m / 60)} h ${m % 60} min`;
}

// A date and time without seconds, for tables.
export function whenShort(iso: string): string {
  const t = new Date(iso);
  return Number.isNaN(t.getTime()) ? iso : t.toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });
}

// When something scheduled runs, in words: "04:00 on Sundays".
const dayNames: Record<string, string> = { mon: 'Mondays', tue: 'Tuesdays', wed: 'Wednesdays', thu: 'Thursdays', fri: 'Fridays', sat: 'Saturdays', sun: 'Sundays' };
const dayOrder = ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun'];
export function scheduleText(s: { at: string; days?: string[] | null; dayOfMonth?: number; text?: string }): string {
  if (s.dayOfMonth) return `${s.at} on day ${s.dayOfMonth} of every month`;
  const days = [...new Set(s.days ?? [])].filter((d) => d in dayNames).sort((a, b) => dayOrder.indexOf(a) - dayOrder.indexOf(b));
  if (!days.length || days.length === 7) return `${s.at} every day`;
  if (days.join() === 'mon,tue,wed,thu,fri') return `${s.at} on weekdays`;
  if (days.join() === 'sat,sun') return `${s.at} at weekends`;
  const names = days.map((d) => dayNames[d]);
  return `${s.at} on ${names.length === 1 ? names[0] : names.slice(0, -1).join(', ') + ' and ' + names[names.length - 1]}`;
}

// Who did something, as a person would name them. The server records a
// single sign-on account as "sub:<id> <email>" and an API key as "key:<name>";
// the id matters to the log, not to the reader, so it goes in the tooltip.
export function actorName(actor: string | null | undefined): { name: string; full: string } {
  const full = actor ?? '';
  if (!full) return { name: 'Someone', full: '' };
  const sso = /^sub:\S+\s+<([^>]+)>$/.exec(full);
  if (sso) return { name: sso[1], full };
  if (full.startsWith('sub:')) return { name: 'Single sign-on account', full };
  if (full.startsWith('key:')) return { name: `API key ${full.slice(4)}`, full };
  return { name: full, full: '' };
}

// How often snapshots are taken, in a few words: "Hourly, daily and weekly".
export function snapshotRhythm(keep: { frequent: number; hourly: number; daily: number; weekly: number; monthly: number }): string {
  const names = (
    [['frequent', 'every 15 minutes'], ['hourly', 'hourly'], ['daily', 'daily'], ['weekly', 'weekly'], ['monthly', 'monthly']] as const
  ).filter(([k]) => keep[k] > 0).map(([, n]) => n);
  if (!names.length) return 'Not taken on a schedule';
  const s = names.length === 1 ? names[0] : names.slice(0, -1).join(', ') + ' and ' + names[names.length - 1];
  return s[0].toUpperCase() + s.slice(1);
}
