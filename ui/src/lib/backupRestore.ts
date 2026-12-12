// Helpers for browsing a restic backup job's snapshots and restoring from
// them (components/BackupRestore.svelte). Pure functions: the component does
// the requests, these decide what to show and what to send.

export interface BackupSnapshotLike {
  id: string;
  time: string;
  paths?: string[] | null;
  tags?: string[] | null;
  sizeBytes?: number;
}

/** True when the snapshot was taken by this job (restic tag diskyard-job:<id>). */
export function isJobSnapshot(jobId: string, snap: BackupSnapshotLike): boolean {
  return (snap.tags ?? []).includes(`diskyard-job:${jobId}`);
}

/**
 * The snapshots to list for a job. A repository can hold other jobs'
 * snapshots too; they are hidden unless asked for, except when the job has
 * none of its own yet (a job added to restore an existing repository).
 */
export function snapshotsToShow<T extends BackupSnapshotLike>(
  jobId: string,
  snaps: T[],
  showAll: boolean,
): { list: T[]; others: number } {
  const own = snaps.filter((s) => isJobSnapshot(jobId, s));
  const others = snaps.length - own.length;
  if (showAll || own.length === 0) return { list: snaps, others };
  return { list: own, others };
}

/** Clean absolute path: "/srv//docs/" -> "/srv/docs"; "" -> "/". */
export function cleanPath(p: string): string {
  const parts = p.split('/').filter((x) => x !== '' && x !== '.');
  return '/' + parts.join('/');
}

export function parentPath(p: string): string {
  const clean = cleanPath(p);
  if (clean === '/') return '/';
  return clean.slice(0, clean.lastIndexOf('/')) || '/';
}

export function baseName(p: string): string {
  const clean = cleanPath(p);
  return clean === '/' ? '/' : clean.slice(clean.lastIndexOf('/') + 1);
}

/** Breadcrumbs from / down to p, each with the path it opens. */
export function backupBreadcrumbs(p: string): { label: string; path: string }[] {
  const clean = cleanPath(p);
  const out = [{ label: '/', path: '/' }];
  if (clean === '/') return out;
  let acc = '';
  for (const part of clean.slice(1).split('/')) {
    acc += '/' + part;
    out.push({ label: part, path: acc });
  }
  return out;
}

/** The folder a snapshot opens at: its one backed-up folder, or / for several. */
export function startFolder(snap: BackupSnapshotLike): string {
  const paths = snap.paths ?? [];
  return paths.length === 1 ? cleanPath(paths[0]) : '/';
}

/** "2026-12-11T02:00:03.123Z" -> "2026-12-11 02:00" (as stored, UTC unless offset). */
export function fmtSnapshotTime(iso: string): string {
  if (!iso) return '—';
  return iso.slice(0, 16).replace('T', ' ');
}

export interface RestoreChoice {
  /** File or folder inside the snapshot; '' for the whole snapshot. */
  path: string;
  /** 'new' restores into a new folder; 'inplace' over the original. */
  mode: 'new' | 'inplace';
  /** Folder for the new restore folder; '' means beside the original. */
  targetDir: string;
  /** The admin ticked "replace the current files". */
  confirmed: boolean;
}

export interface RestoreBody {
  path?: string;
  targetDir?: string;
  inPlace?: boolean;
  confirmOverwrite?: boolean;
}

/** What a whole-snapshot restore really restores: its folder, when it has one. */
export function effectivePath(choice: RestoreChoice, snap: BackupSnapshotLike): string {
  if (choice.path) return cleanPath(choice.path);
  const paths = snap.paths ?? [];
  return paths.length === 1 ? cleanPath(paths[0]) : '';
}

/**
 * Checks a restore choice the way the server does and builds the request
 * body. The server refuses the same things; this only says so sooner.
 */
export function buildRestoreBody(
  choice: RestoreChoice,
  snap: BackupSnapshotLike,
): { ok: true; body: RestoreBody } | { ok: false; error: string } {
  const path = effectivePath(choice, snap);
  const target = choice.targetDir.trim();
  if (choice.mode === 'inplace') {
    if (!path) {
      return { ok: false, error: 'This snapshot holds several folders. Restore them over the originals one at a time.' };
    }
    if (!choice.confirmed) {
      return { ok: false, error: 'Tick the box to confirm that the current files will be replaced.' };
    }
    return { ok: true, body: { path, inPlace: true, confirmOverwrite: true } };
  }
  if (target && !target.startsWith('/')) {
    return { ok: false, error: 'The destination must be a full path, starting with /.' };
  }
  if (!path && !target) {
    return { ok: false, error: 'This snapshot holds several folders. Choose a folder to restore it into.' };
  }
  const body: RestoreBody = {};
  if (choice.path) body.path = cleanPath(choice.path);
  if (target) body.targetDir = cleanPath(target);
  return { ok: true, body };
}

/** One sentence saying where the restore will go, before it starts. */
export function describeRestore(choice: RestoreChoice, snap: BackupSnapshotLike): string {
  const path = effectivePath(choice, snap);
  const what = choice.path ? `"${baseName(choice.path)}"` : 'the whole snapshot';
  if (choice.mode === 'inplace') {
    if (!path) return 'A snapshot of several folders cannot be restored over the originals in one go.';
    return `${what} replaces ${path}. The current version is kept beside it as "${baseName(path)}.before-restore-…".`;
  }
  const target = choice.targetDir.trim() ? cleanPath(choice.targetDir) : path ? parentPath(path) : '';
  if (!target) return `Choose a folder to restore ${what} into.`;
  const beside = !choice.targetDir.trim() ? ' (beside the original)' : '';
  return `${what} goes into a new folder "diskyard-restore-…" in ${target}${beside}. Nothing is overwritten.`;
}
