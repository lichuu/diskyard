// The alert limits form: each limit is a field that reads Off when empty.
// The server takes 0 for off; the form never shows a 0.

export interface AlertLimitsLike {
  hddWarnC: number;
  hddCriticalC: number;
  ssdWarnC: number;
  ssdCriticalC: number;
  /** Optional in the API: left out, the server decides. */
  nvmeOwnLimits?: boolean;
  poolWarnPct: number;
  poolCriticalPct: number;
  /** Optional in the API: left out, the server takes its default. */
  poolFullDays?: number;
  scrubDays: number;
  diskErrors: boolean;
}

export const DEFAULT_LIMITS: AlertLimitsLike = {
  hddWarnC: 55,
  hddCriticalC: 60,
  ssdWarnC: 70,
  ssdCriticalC: 80,
  nvmeOwnLimits: true,
  poolWarnPct: 90,
  poolCriticalPct: 95,
  poolFullDays: 14,
  scrubDays: 35,
  diskErrors: true,
};

export type LimitField =
  | 'hddWarnC'
  | 'hddCriticalC'
  | 'ssdWarnC'
  | 'ssdCriticalC'
  | 'poolWarnPct'
  | 'poolCriticalPct'
  | 'poolFullDays'
  | 'scrubDays'
  | 'remindHours';

export interface LimitPair {
  label: string;
  warn: LimitField;
  critical: LimitField;
  unit: string;
  min: number;
  max: number;
}

/** The rows with a warning and a critical limit, in the server's ranges. */
export const LIMIT_PAIRS: readonly LimitPair[] = [
  { label: 'Hard disk temperature', warn: 'hddWarnC', critical: 'hddCriticalC', unit: '°C', min: 25, max: 100 },
  { label: 'SSD temperature', warn: 'ssdWarnC', critical: 'ssdCriticalC', unit: '°C', min: 25, max: 120 },
  { label: 'Pool space', warn: 'poolWarnPct', critical: 'poolCriticalPct', unit: '%', min: 1, max: 100 },
];

/** The single limits, each with one field. */
export const LIMIT_SINGLES: readonly { label: string; field: LimitField; unit: string; min: number; max: number }[] = [
  { label: 'Pool full in', field: 'poolFullDays', unit: 'days', min: 1, max: 365 },
  { label: 'Last scrub', field: 'scrubDays', unit: 'days', min: 1, max: 365 },
  { label: 'Reminder', field: 'remindHours', unit: 'hours', min: 1, max: 720 },
];

export interface LimitsForm {
  values: Record<LimitField, string>;
  nvmeOwnLimits: boolean;
  diskErrors: boolean;
}

const off = (n: number | undefined) => (n && n > 0 ? String(n) : '');

/** The form for the settings as GET /api/v1/alerts reports them. */
export function limitsToForm(limits: AlertLimitsLike | null | undefined, remindHours: number): LimitsForm {
  const l = limits ?? DEFAULT_LIMITS;
  return {
    values: {
      hddWarnC: off(l.hddWarnC),
      hddCriticalC: off(l.hddCriticalC),
      ssdWarnC: off(l.ssdWarnC),
      ssdCriticalC: off(l.ssdCriticalC),
      poolWarnPct: off(l.poolWarnPct),
      poolCriticalPct: off(l.poolCriticalPct),
      poolFullDays: off(l.poolFullDays),
      scrubDays: off(l.scrubDays),
      remindHours: off(remindHours),
    },
    nvmeOwnLimits: l.nvmeOwnLimits ?? false,
    diskErrors: l.diskErrors,
  };
}

export type ParsedLimits =
  | { ok: true; limits: AlertLimitsLike; remindHours: number }
  | { ok: false; errors: Partial<Record<LimitField, string>> };

/** One field: empty or 0 is off; otherwise a whole number in range. */
function parseOne(raw: string, min: number, max: number, unit: string): { value: number; error?: string } {
  const s = raw.trim();
  if (s === '' || /^0+$/.test(s)) return { value: 0 };
  if (!/^\d+$/.test(s)) return { value: 0, error: 'Whole number' };
  const n = Number(s);
  if (n < min || n > max) return { value: 0, error: `${min}–${max}${unit === 'days' || unit === 'hours' ? ' ' : ''}${unit}` };
  return { value: n };
}

/** The limits to send, or what is wrong with each field. */
export function parseLimitsForm(form: LimitsForm): ParsedLimits {
  const errors: Partial<Record<LimitField, string>> = {};
  const got = {} as Record<LimitField, number>;
  for (const p of LIMIT_PAIRS) {
    const w = parseOne(form.values[p.warn], p.min, p.max, p.unit);
    const c = parseOne(form.values[p.critical], p.min, p.max, p.unit);
    if (w.error) errors[p.warn] = w.error;
    if (c.error) errors[p.critical] = c.error;
    got[p.warn] = w.value;
    got[p.critical] = c.value;
    if (!w.error && !c.error && w.value > 0 && c.value > 0 && c.value <= w.value) {
      errors[p.critical] = 'Above warning';
    }
  }
  for (const s of LIMIT_SINGLES) {
    const v = parseOne(form.values[s.field], s.min, s.max, s.unit);
    if (v.error) errors[s.field] = v.error;
    got[s.field] = v.value;
  }
  if (Object.keys(errors).length > 0) return { ok: false, errors };
  return {
    ok: true,
    limits: {
      hddWarnC: got.hddWarnC,
      hddCriticalC: got.hddCriticalC,
      ssdWarnC: got.ssdWarnC,
      ssdCriticalC: got.ssdCriticalC,
      nvmeOwnLimits: form.nvmeOwnLimits,
      poolWarnPct: got.poolWarnPct,
      poolCriticalPct: got.poolCriticalPct,
      poolFullDays: got.poolFullDays,
      scrubDays: got.scrubDays,
      diskErrors: form.diskErrors,
    },
    remindHours: got.remindHours,
  };
}

/** The temperature limits that apply to a disk, as AlertLimits.DiskTemp has
 *  them on the server: hard disk, SSD or an NVMe drive's own. 0 is off. */
export function diskTempLimits(
  disk: { rotational: boolean; tempWarnC?: number; tempCriticalC?: number },
  limits: AlertLimitsLike | null | undefined,
): { warn: number; critical: number } {
  const l = limits ?? DEFAULT_LIMITS;
  if (disk.rotational) return { warn: l.hddWarnC, critical: l.hddCriticalC };
  const { tempWarnC: w = 0, tempCriticalC: c = 0 } = disk;
  if (!l.nvmeOwnLimits || w < 50 || c < w || c > 120) return { warn: l.ssdWarnC, critical: l.ssdCriticalC };
  return { warn: l.ssdWarnC && w, critical: l.ssdCriticalC && c };
}

/** The metrics series a disk's temperature is kept under. */
export function diskTempSeries(disk: { serial?: string; name: string }): string {
  return `disk_temp_c:${disk.serial || disk.name}`;
}
