// Words for the Protection page: what a job does, when it runs and how its
// last run went, in the person's words, and which jobs look after a share.
// Only type imports, so unit tests can load it.
import type { ShareGroup, ShareGroupId } from './overview';

export type Tone = 'on' | 'hold' | 'broken' | '';

export type JobGroup = 'backups' | 'snapshots' | 'upkeep';

export interface RunLike {
  status: string;
  startedAt?: string;
  finishedAt?: string;
}

export interface ShareLike {
  id?: string;
  name: string;
  path: string;
}

export type JobGoal = 'backup' | 'versions' | 'upkeep';

/** Step one of the new-job flow: what the person is after. */
export const JOB_GOALS: ReadonlyArray<{ goal: JobGoal; label: string }> = [
  { goal: 'backup', label: 'Backup' },
  { goal: 'versions', label: 'Snapshots' },
  { goal: 'upkeep', label: 'Maintenance' },
];

/** Step two: the ways to do it, the usual one first. */
export const JOB_CHOICES: ReadonlyArray<{ goal: JobGoal; kind: string; label: string }> = [
  { goal: 'backup', kind: 'backup.restic', label: 'Back up a share (restic, Rustic)' },
  { goal: 'backup', kind: 'mirror.rclone', label: 'Copy a share to cloud storage (rclone)' },
  { goal: 'backup', kind: 'backup.pull.ssh', label: 'Pull from another machine over SSH' },
  { goal: 'versions', kind: 'snap.create', label: 'Snapshot a share' },
  { goal: 'versions', kind: 'repl.send', label: 'Replicate snapshots to another pool' },
  { goal: 'upkeep', kind: 'maint.scrub', label: 'Scrub a pool' },
  { goal: 'upkeep', kind: 'maint.snapraid.sync', label: 'SnapRAID sync' },
  { goal: 'upkeep', kind: 'backup.verify', label: 'Verify a backup' },
  { goal: 'upkeep', kind: 'backup.watch', label: 'Monitor another backup' },
  { goal: 'upkeep', kind: 'recycle.prune', label: 'Empty a recycle bin' },
  { goal: 'upkeep', kind: 'placement.move', label: 'Move finished files to slow storage' },
];

/** A saved folder rule, as GET /api/v1/storage/folders lists it. */
export interface FolderRuleLike {
  id: string;
  state?: string;
  rule?: { clientPath?: string; direction?: string; secondary?: unknown };
}

/** The folders a scheduled move can work on: saved, with fast and slow
 * storage, and a direction to move in. */
export function movableFolders<T extends FolderRuleLike>(rules: readonly T[]): T[] {
  return rules.filter((r) => r.state !== 'draft' && r.rule?.secondary && (r.rule?.direction ?? 'off') !== 'off');
}

/** Whether a folder rule's folder has an NFS export at or under it: the
 * shares a scheduled move withdraws while it closes the folder. */
export function moveFolderHasNfs(
  shares: readonly { path: string; nfs?: { enabled?: boolean } | null }[],
  folders: readonly FolderRuleLike[],
  ruleId: string,
): boolean {
  const clientPath = folders.find((f) => f.id === ruleId)?.rule?.clientPath;
  if (!clientPath) return false;
  return shares.some((s) => (s.path === clientPath || s.path.startsWith(clientPath + '/')) && !!s.nfs?.enabled);
}

/** Where a folder's finished files go, in the person's words. */
export function moveWords(direction: string | undefined): string {
  if (direction === 'to_secondary') return 'to slow storage';
  if (direction === 'to_primary') return 'to fast storage';
  return '';
}

export function choicesFor(goal: JobGoal) {
  return JOB_CHOICES.filter((c) => c.goal === goal);
}

/** The schedules most people want, and Custom for everything else. */
export const SCHEDULE_CHOICES: ReadonlyArray<{ value: string; label: string; cron: string }> = [
  { value: 'night', label: 'Every night', cron: '0 2 * * *' },
  { value: 'week', label: 'Every week', cron: '0 3 * * 0' },
  { value: 'month', label: 'Every month', cron: '0 3 1 * *' },
  { value: 'hour', label: 'Every hour', cron: '0 * * * *' },
  { value: 'custom', label: 'Custom', cron: '' },
];

/** The preset a new job of this kind starts on. */
export function defaultScheduleChoice(kind: string): string {
  return kind === 'maint.scrub' ? 'month' : 'night';
}

/** Which preset a schedule is, or 'custom'. */
export function scheduleChoice(expr: string): string {
  const s = expr.trim();
  const hit = SCHEDULE_CHOICES.find((c) => c.cron && c.cron === s);
  return hit ? hit.value : 'custom';
}

/** The cron text for a picked preset; Custom keeps what was typed. */
export function scheduleFor(choice: string, custom: string): string {
  const hit = SCHEDULE_CHOICES.find((c) => c.value === choice);
  return hit && hit.cron ? hit.cron : custom.trim();
}

const DAYS = ['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday', 'Sunday'];

function ordinal(n: number): string {
  const tens = n % 100;
  if (tens >= 11 && tens <= 13) return `${n}th`;
  return `${n}${['th', 'st', 'nd', 'rd'][n % 10] ?? 'th'}`;
}

/** When a job runs, as a person would say it. */
export function scheduleWords(expr: string | undefined): string {
  const s = (expr ?? '').trim();
  if (!s) return 'Only when you run it';
  const named: Record<string, string> = {
    '@hourly': '0 * * * *',
    '@daily': '0 0 * * *',
    '@midnight': '0 0 * * *',
    '@weekly': '0 0 * * 0',
    '@monthly': '0 0 1 * *',
  };
  const parts = (named[s] ?? s).split(/\s+/);
  if (parts.length !== 5) return 'Custom schedule';
  const [min, hr, dom, mon, dow] = parts;
  const num = (v: string) => /^\d+$/.test(v);
  if (!num(min) || mon !== '*') return 'Custom schedule';
  const mm = min.padStart(2, '0');
  if (hr === '*' && dom === '*' && dow === '*') return min === '0' ? 'Every hour' : `Every hour at :${mm}`;
  if (!num(hr)) return 'Custom schedule';
  const h = Number(hr);
  const at = `${h}:${mm}`;
  if (dom === '*' && dow === '*') return h < 6 || h >= 21 ? `Every night at ${at}` : `Every day at ${at}`;
  if (dom === '*' && /^[0-7]$/.test(dow)) return `Every ${DAYS[Number(dow)]} at ${at}`;
  if (num(dom) && dow === '*') return `Every month on the ${ordinal(Number(dom))} at ${at}`;
  return 'Custom schedule';
}

/** Which heading a job sits under: what it protects against. */
export function jobGroup(kind: string): JobGroup {
  if (kind === 'snap.create') return 'snapshots';
  if (['backup.restic', 'backup.pull.ssh', 'mirror.rclone', 'repl.send'].includes(kind)) return 'backups';
  return 'upkeep';
}

function str(spec: Record<string, unknown>, key: string): string {
  const v = spec[key];
  return typeof v === 'string' ? v.trim() : '';
}

function num(spec: Record<string, unknown>, key: string): number | undefined {
  const v = spec[key];
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined;
}

/** A folder by its share's name when it is one, else the folder itself. */
function folderName(path: string, shares: readonly ShareLike[]): string {
  const clean = path.replace(/\/+$/, '');
  const share = shares.find((s) => s.path.replace(/\/+$/, '') === clean);
  return share ? share.name : path;
}

/** What a job does, in one short line. */
export function jobWhat(
  kind: string,
  rawSpec: unknown,
  shares: readonly ShareLike[] = [],
  folders: readonly FolderRuleLike[] = [],
): string {
  const spec = (rawSpec && typeof rawSpec === 'object' ? rawSpec : {}) as Record<string, unknown>;
  const share = str(spec, 'shareName');
  switch (kind) {
    case 'snap.create': {
      const keep = num(spec, 'keepCount');
      return keep ? `Keeps ${keep} snapshots of ${share || 'a share'}` : `Snapshots of ${share || 'a share'}`;
    }
    case 'backup.restic': {
      let source = 'a share';
      const id = str(spec, 'shareId');
      if (id) source = shares.find((s) => s.id === id)?.name ?? 'a share that is gone';
      else if (Array.isArray(spec.paths) && spec.paths.length > 0) {
        source = spec.paths.map((p) => folderName(String(p), shares)).join(', ');
      }
      const repo = str(spec, 'repo');
      const by = spec.engine === 'rustic' ? ' with Rustic' : '';
      return repo ? `Backs up ${source} to ${repo}${by}` : `Backs up ${source}${by}`;
    }
    case 'mirror.rclone': {
      const remote = str(spec, 'remoteName') || 'the cloud';
      const verb = str(spec, 'mode') === 'sync' ? 'Mirrors' : 'Copies';
      return `${verb} ${share || 'a share'} to ${remote}`;
    }
    case 'backup.pull.ssh': {
      const from = [str(spec, 'sshHost'), str(spec, 'remotePath')].filter(Boolean).join(':');
      const into = str(spec, 'destPath');
      return `Pulls ${from || 'another machine'} into ${into ? folderName(into, shares) : 'a share'}`;
    }
    case 'repl.send': {
      const target = str(spec, 'target') || 'another pool';
      const host = str(spec, 'sshHost');
      return `Sends snapshots of ${share || 'a share'} to ${target}${host ? ` on ${host}` : ''}`;
    }
    case 'backup.verify':
      return `Checks the backup in ${str(spec, 'repo') || 'a repository'}${spec.engine === 'rustic' ? ' with Rustic' : ''}`;
    case 'backup.watch': {
      const hours = num(spec, 'maxAgeHours');
      const repo = str(spec, 'repo') || 'a repository';
      return hours ? `Warns when ${repo} is over ${hours} hours old` : `Watches ${repo}`;
    }
    case 'maint.scrub':
      return `Checks ${str(spec, 'pool') || 'a pool'} for damaged data`;
    case 'maint.snapraid.sync':
      return 'Updates the SnapRAID parity';
    case 'recycle.prune': {
      const days = num(spec, 'olderThanDays');
      return `Empties the recycle bin of ${share || 'a share'}${days ? ` after ${days} days` : ''}`;
    }
    case 'placement.move': {
      const rule = folders.find((f) => f.id === str(spec, 'ruleId'))?.rule;
      const where = moveWords(rule?.direction);
      const how = spec.closeFolder === true ? ', closing the folder while it works' : ' when nobody is using it';
      return `Moves finished files in ${rule?.clientPath || 'a folder'}${where ? ` ${where}` : ''}${how}`;
    }
    default:
      return kind;
  }
}

/** How long ago, in words a person would say. */
export function ago(iso: string | undefined, now: number = Date.now()): string {
  const t = iso ? Date.parse(iso) : NaN;
  if (!Number.isFinite(t)) return '';
  const min = Math.floor((now - t) / 60000);
  if (min < 1) return 'just now';
  if (min < 60) return min === 1 ? '1 minute ago' : `${min} minutes ago`;
  const hours = Math.floor(min / 60);
  if (hours < 24) return hours === 1 ? '1 hour ago' : `${hours} hours ago`;
  const days = Math.floor(hours / 24);
  if (days === 1) return 'yesterday';
  if (days < 60) return `${days} days ago`;
  return `on ${new Date(t).toLocaleDateString()}`;
}

/** One word for a run's outcome. */
export function runWord(status: string): string {
  switch (status) {
    case 'ok':
      return 'Successful';
    case 'failed':
      return 'Failed';
    case 'canceled':
      return 'Stopped';
    case 'running':
      return 'Running';
    default:
      return status || 'Unknown';
  }
}

export function runTone(status: string): Tone {
  if (status === 'ok') return 'on';
  if (status === 'failed') return 'broken';
  if (status === 'canceled') return 'hold';
  return '';
}

/** The pill on a job card: how its last run went, and when. */
export function lastRunPill(run: RunLike | undefined | null, now: number = Date.now()): { text: string; tone: Tone } {
  if (!run) return { text: 'Never run', tone: '' };
  if (run.status === 'running') return { text: 'Running now', tone: 'on' };
  const when = ago(run.finishedAt || run.startedAt, now);
  return { text: when ? `${runWord(run.status)}, ${when}` : runWord(run.status), tone: runTone(run.status) };
}

/** The pill for all jobs together: how many failed, or that every one that is
 * not paused succeeded. Null while one has never run, was stopped or runs. */
export function jobsPill(jobs: { enabled: boolean; lastRun?: RunLike | null }[]): { text: string; tone: Tone } | null {
  const active = jobs.filter((j) => j.enabled);
  const failed = active.filter((j) => j.lastRun?.status === 'failed').length;
  if (failed) return { text: `${failed} failed`, tone: 'broken' };
  if (active.length && active.every((j) => j.lastRun?.status === 'ok')) return { text: 'All jobs successful', tone: 'on' };
  return null;
}

const groupPill: Partial<Record<ShareGroupId, (shares: string) => string>> = {
  'backup-failing': (s) => `Backup of ${s} failing`,
  'check-failing': (s) => `Backup check of ${s} failing`,
  'not-backed-up': (s) => `${s} not backed up`,
  'never-checked': (s) => `Backup of ${s} not checked`,
  'check-outdated': (s) => `Backup check of ${s} out of date`,
};

/**
 * The pill beside the Protection title: the shares and the jobs together, in
 * the worse of their tones. Shares that need something give the words, then
 * jobs that do; it is good only when both are. groups is null until the
 * protection report is there, and failed says that it could not be read.
 */
export function protectionPill(
  jobs: Parameters<typeof jobsPill>[0],
  groups: readonly Pick<ShareGroup, 'id' | 'tone' | 'shares'>[] | null,
  failed = false,
): { text: string; tone: Tone } | null {
  const job = jobsPill(jobs);
  if (groups === null) return failed && job?.tone === 'on' ? null : job;
  const count = (n: number) => (n === 1 ? '1 share' : `${n} shares`);
  const worst = groups.find((g) => groupPill[g.id]);
  if (worst) {
    const broken = job?.tone === 'broken' || groups.some((g) => g.tone === 'broken');
    return { text: groupPill[worst.id]!(count(worst.shares.length)), tone: broken ? 'broken' : 'hold' };
  }
  const safe = groups.find((g) => g.id === 'backed-up');
  return job?.tone === 'on' && safe ? { text: `${count(safe.shares.length)} backed up`, tone: 'on' } : job;
}

/** What says which shares and repository a job works on. */
export interface CoverJob {
  id: string;
  kind: string;
  enabled: boolean;
  spec?: unknown;
  lastRun?: RunLike | null;
}

// The next functions mirror the server's (internal/web/recovery.go), which
// decides from the same jobs whether a share is backed up and checked.

/** Surrounding space and a trailing slash do not make another repository. */
export function normalizeRepo(repo: string): string {
  const r = repo.trim();
  return r.length > 1 ? r.replace(/\/+$/, '') : r;
}

function cleanPath(p: string): string | null {
  if (!p.startsWith('/')) return null;
  const parts = p.split('/');
  if (parts.includes('..')) return null;
  return '/' + parts.filter((s) => s && s !== '.').join('/');
}

/** Whether target is parent or a folder under it. */
export function pathCovers(parent: string, target: string): boolean {
  const p = cleanPath(parent);
  const t = cleanPath(target);
  if (p === null || t === null) return false;
  return p === t || p === '/' || t.startsWith(p + '/');
}

function specOf(job: CoverJob): Record<string, unknown> {
  return (job.spec && typeof job.spec === 'object' ? job.spec : {}) as Record<string, unknown>;
}

/** The address of a job's repository as it is saved. */
function repoOf(job: CoverJob): string {
  return str(specOf(job), 'repo');
}

/** Whether a backup.restic or backup.watch job looks after the share. */
export function jobCoversShare(job: CoverJob, share: { id?: string; path: string }): boolean {
  if (job.kind !== 'backup.restic' && job.kind !== 'backup.watch') return false;
  const spec = specOf(job);
  if (job.kind === 'backup.restic' && spec.shareId) return spec.shareId === share.id;
  const paths = Array.isArray(spec.paths) ? spec.paths : [];
  return paths.some((p) => typeof p === 'string' && pathCovers(p, share.path));
}

/** The jobs that look after a share: backups before watches, those that run
 * before paused ones. */
export function coveringJobs<T extends CoverJob>(jobs: readonly T[], share: { id?: string; path: string }): T[] {
  const rank = (j: T) => (j.kind === 'backup.restic' ? 0 : 2) + (j.enabled ? 0 : 1);
  return jobs.filter((j) => jobCoversShare(j, share)).sort((a, b) => rank(a) - rank(b));
}

/** The job to look at when a share's backup is not as it should be. */
export function jobToShow<T extends CoverJob>(jobs: readonly T[], share: { id?: string; path: string }): T | undefined {
  const list = coveringJobs(jobs, share);
  return list.find((j) => j.enabled && j.lastRun?.status === 'failed') ?? list[0];
}

/** The backup job to restore a share from: the newest that worked, else any.
 * Undefined when only a watch job, whose backups are another tool's, has it. */
export function jobToRestoreFrom<T extends CoverJob>(jobs: readonly T[], share: { id?: string; path: string }): T | undefined {
  const at = (j: T) => (j.lastRun?.status === 'ok' ? (j.lastRun.finishedAt ?? j.lastRun.startedAt ?? '') : '');
  return coveringJobs(jobs, share)
    .filter((j) => j.kind === 'backup.restic')
    .sort((a, b) => at(b).localeCompare(at(a)))[0];
}

/** What can be done about the checks of some shares' backups. */
export type CheckAction<T> =
  | { kind: 'run'; jobs: T[] }
  | { kind: 'add'; repo: string }
  /** The only check is paused. */
  | { kind: 'show'; job: T };

/**
 * The checks of the repositories the shares are backed up to: the enabled
 * verify jobs, else the first repository that has none, else a paused one.
 * Null when nothing here can check them (another tool's backups).
 */
export function checkAction<T extends CoverJob>(
  jobs: readonly T[],
  shares: readonly { id?: string; path: string }[],
): CheckAction<T> | null {
  const repos = new Map<string, string>();
  for (const share of shares) {
    for (const j of coveringJobs(jobs, share)) {
      // Verify opens restic repositories only.
      if (j.kind === 'backup.watch' && specOf(j).tool !== 'restic') continue;
      const repo = repoOf(j);
      if (repo && !repos.has(normalizeRepo(repo))) repos.set(normalizeRepo(repo), repo);
    }
  }
  const verify = jobs.filter((j) => j.kind === 'backup.verify' && repos.has(normalizeRepo(repoOf(j))));
  const run = verify.filter((j) => j.enabled);
  if (run.length > 0) return { kind: 'run', jobs: run };
  for (const [key, repo] of repos) {
    if (!verify.some((j) => normalizeRepo(repoOf(j)) === key)) return { kind: 'add', repo };
  }
  return verify.length > 0 ? { kind: 'show', job: verify[0] } : null;
}

/** The repository every backup.restic job writes to, or '' when they use
 * several or there is none. */
export function onlyRepo(jobs: readonly CoverJob[]): string {
  const repos = jobs.filter((j) => j.kind === 'backup.restic').map(repoOf).filter(Boolean);
  return new Set(repos.map(normalizeRepo)).size === 1 ? repos[0] : '';
}

/** How long a run took. */
export function tookWords(ms: number | undefined): string {
  const n = Number(ms);
  if (!Number.isFinite(n) || n < 0) return '';
  if (n < 1000) return 'under 1 s';
  const s = Math.round(n / 1000);
  if (s < 60) return `${s} s`;
  const m = Math.floor(s / 60);
  if (m < 60) return s % 60 ? `${m} min ${s % 60} s` : `${m} min`;
  const h = Math.floor(m / 60);
  return m % 60 ? `${h} h ${m % 60} min` : `${h} h`;
}

/** What started a run. */
export function triggerWords(trigger: string | undefined): string {
  switch (trigger) {
    case 'schedule':
      return 'On schedule';
    case 'manual':
      return 'By hand';
    case 'restore':
      return 'Restore';
    default:
      return trigger || '';
  }
}

/** A date and time to read, without seconds. */
export function whenWords(iso: string | undefined): string {
  if (!iso) return '';
  return iso.slice(0, 16).replace('T', ' ');
}

/** Cloud storage providers by their product names. */
export const PROVIDERS: ReadonlyArray<{ value: string; label: string }> = [
  { value: 'b2', label: 'Backblaze B2' },
  { value: 's3', label: 'S3, R2 or MinIO' },
  { value: 'sftp', label: 'SFTP' },
  { value: 'webdav', label: 'WebDAV' },
];

export function providerWords(provider: string): string {
  return PROVIDERS.find((p) => p.value === provider)?.label ?? provider;
}

/** Snapshots newest first. */
export function newestFirst<T extends { createdAt?: string }>(list: readonly T[]): T[] {
  return [...list].sort((a, b) => (b.createdAt ?? '').localeCompare(a.createdAt ?? ''));
}
