// Storage operations (scrub, sync, rebuild, create, wipe) run in diskyardd,
// not in the browser's request. These helpers turn one into plain words.

export interface ProgressLike {
  percent?: number | null;
  eta?: string | null;
  detail?: string | null;
}

export interface StorageOperationLike {
  id: string;
  status: string;
  summary: string;
  step?: string | null;
  stepIndex?: number | null;
  stepCount: number;
  progress?: ProgressLike | null;
  result?: string | null;
  startedAt: string;
  finishedAt?: string | null;
}

export interface PoolActivityLike extends ProgressLike {
  what: string;
}

const STATUS_WORDS: Record<string, string> = {
  running: 'Running',
  ok: 'Finished',
  failed: 'Failed',
  stopped: 'Stopped',
  interrupted: 'Interrupted',
};

export function opStatusLabel(status: string): string {
  return STATUS_WORDS[status] ?? status;
}

export function opStatusClass(status: string): string {
  switch (status) {
    case 'ok':
      return 'ok';
    case 'running':
      return 'warn';
    case 'failed':
    case 'interrupted':
      return 'bad';
    default:
      return '';
  }
}

/** "45.6% done, 1h 2m left · 12 GiB of 40 GiB checked", or '' when nothing is known. */
export function progressLabel(p: ProgressLike | null | undefined): string {
  if (!p) return '';
  const parts: string[] = [];
  if (typeof p.percent === 'number') parts.push(`${p.percent.toFixed(p.percent % 1 === 0 ? 0 : 1)}% done`);
  if (p.eta) parts.push(`${p.eta} left`);
  let s = parts.join(', ');
  if (p.detail) s = s ? `${s} · ${p.detail}` : p.detail;
  return s;
}

/** Bar width in percent, or null for a step that reports no percentage. */
export function progressPercent(p: ProgressLike | null | undefined): number | null {
  if (!p || typeof p.percent !== 'number' || !Number.isFinite(p.percent)) return null;
  return Math.max(0, Math.min(100, p.percent));
}

/** "Step 2 of 3: Wait for the scrub to finish". */
export function opStepLabel(op: StorageOperationLike): string {
  if (op.status !== 'running' || !op.step) return '';
  return op.stepCount > 1 && op.stepIndex ? `Step ${op.stepIndex} of ${op.stepCount}: ${op.step}` : op.step;
}

const ACTIVITY_WORDS: Record<string, string> = {
  scrub: 'Scrub',
  resilver: 'Resilver',
  resync: 'Resync',
  recovery: 'Rebuild',
  check: 'Check',
  repair: 'Repair',
  reshape: 'Reshape',
  balance: 'Balance',
  replace: 'Disk replace',
};

/** What a pool is busy with, from the machine: "Rebuild: 31% done, 2h 3m left". */
export function activityLabel(a: PoolActivityLike | null | undefined): string {
  if (!a) return '';
  const what = ACTIVITY_WORDS[a.what] ?? a.what;
  const p = progressLabel({ percent: a.percent, eta: a.eta });
  const s = p ? `${what}: ${p}` : `${what} running`;
  return a.detail ? `${s} (${a.detail})` : s;
}

/** Running operations first, then the most recent finished ones, at most max. */
export function visibleOperations<T extends StorageOperationLike>(ops: T[], max = 5): T[] {
  const running = ops.filter((o) => o.status === 'running');
  const done = ops.filter((o) => o.status !== 'running');
  return [...running, ...done].slice(0, Math.max(max, running.length));
}

// followOperation reads a running operation again until it is stopped: every
// two seconds, and a few times soon after the start, because many end within
// a fraction of a second. An early read is left out while another read has
// not come back, so a slow connection gets no more of them at a time.
const EARLY_READS_MS = [200, 400, 700, 1200];
const READ_EVERY_MS = 2000;

export function followOperation(read: () => Promise<void>): () => void {
  let reading = 0;
  const run = async () => {
    reading += 1;
    try {
      await read();
    } finally {
      reading -= 1;
    }
  };
  const early = EARLY_READS_MS.map((ms) =>
    setTimeout(() => {
      if (!reading) void run();
    }, ms),
  );
  const timer = setInterval(() => void run(), READ_EVERY_MS);
  return () => {
    early.forEach(clearTimeout);
    clearInterval(timer);
  };
}
