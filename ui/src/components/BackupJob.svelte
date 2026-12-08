<script lang="ts">
  import { api, asApiError } from '../lib/api';
  import { canChange, fail, toast, ui } from '../lib/store.svelte';
  import { ago, bytes, scheduleText, took, until, whenShort } from '../lib/format';
  import type { BackupJob, JobRecord } from '../lib/types';
  import Modal from './Modal.svelte';

  let { name, job, changed }: { name: string; job: BackupJob; changed: () => void } = $props();

  let busy = $state(false);
  let showing = $state(false);
  let which = $state<'run' | 'verify'>('run');
  let log = $state<{ text: string; truncated: boolean } | null>(null);
  let runs = $state<JobRecord[]>([]);

  // Fetching folders from another machine depends on an SSH key that machine
  // accepts. Testing it takes seconds; finding out at 3 a.m. takes a night.
  type SshResult = { source: string; host: string; ok: boolean; seconds: number; error: string };
  const canTest = $derived(canChange() && ui.session?.features?.testSSH && (job.sources ?? []).some((s) => s.kind === 'pull'));
  let testing = $state(false);
  let ssh = $state<SshResult[] | null>(null);
  let sshError = $state('');
  async function testSSH() {
    testing = true;
    sshError = '';
    try {
      ssh = (await api<{ results: SshResult[] | null }>('POST', `backups/${encodeURIComponent(name)}/test-ssh`)).results ?? [];
    } catch (err) {
      const e = asApiError(err);
      if (e.status === 401) fail(e);
      else sshError = e.message;
      ssh = null;
    }
    testing = false;
  }
  const later = $derived((job.nextRuns ?? []).slice(1));

  const steps: Record<string, string> = {
    prepare: 'getting ready',
    'cleanup-leftovers': 'clearing up after an earlier run',
    unlock: 'unlocking the repository',
    before: 'running the commands that come first',
    snapshot: 'taking snapshots',
    pull: 'fetching remote folders',
    guard: 'checking the folders are really there',
    backup: 'backing up',
    forget: 'dropping old snapshots',
    prune: 'freeing space in the repository',
    after: 'running the commands that come last',
    cleanup: 'removing its snapshots',
    check: 'checking the repository',
    sample: 'restoring one file as a test',
    heartbeat: 'reporting the result',
  };
  const sourceWords: Record<string, string> = { path: 'Folder', lvm: 'Snapshot of', pull: 'Fetched from' };
  const stateWords: Record<string, string> = { ok: 'Worked', warning: 'Finished with a warning', failed: 'Failed', running: 'Running' };
  const shortWords: Record<string, string> = { ok: 'Worked', warning: 'Warning', failed: 'Failed', running: 'Running' };
  const days: Record<string, string> = { mon: 'Mondays', tue: 'Tuesdays', wed: 'Wednesdays', thu: 'Thursdays', fri: 'Fridays', sat: 'Saturdays', sun: 'Sundays' };
  const reporters: Record<string, string> = { gatus: 'Gatus', 'uptime-kuma': 'Uptime Kuma', healthchecks: 'Healthchecks' };
  const tone: Record<string, string> = { ok: 'healthy', warning: 'degraded', failed: 'failed', running: 'unknown' };

  function outcome(r: JobRecord): string {
    const s = r.summary;
    if (r.kind === 'verify') return r.sampledFile ? `The repository checked out and one file was restored as a test.` : 'The repository checked out.';
    if (!s) return '';
    return `${s.filesNew.toLocaleString()} new and ${s.filesChanged.toLocaleString()} changed files, ${bytes(s.dataAdded)} added.`;
  }

  const keeps = $derived.by(() => {
    const r = job.retention;
    if (!r) return '';
    const parts = [
      r.keepLast ? `the last ${r.keepLast}` : '',
      r.keepDaily ? `${r.keepDaily} daily` : '',
      r.keepWeekly ? `${r.keepWeekly} weekly` : '',
      r.keepMonthly ? `${r.keepMonthly} monthly` : '',
      r.keepYearly ? `${r.keepYearly} yearly` : '',
    ].filter(Boolean);
    return parts.length ? `Keeps ${parts.join(', ')} snapshots.` : '';
  });

  async function start(kind: 'run' | 'verify') {
    busy = true;
    try {
      await api('POST', `backups/${encodeURIComponent(name)}/${kind}`);
      toast(kind === 'run' ? `Backup ${name} started` : `Test of ${name} started`);
      changed();
    } catch (err) {
      fail(err);
    }
    busy = false;
  }

  async function loadLog() {
    try {
      log = await api<{ text: string; truncated: boolean }>('GET', `backups/${encodeURIComponent(name)}/log?which=${which}`);
    } catch (err) {
      log = { text: asApiError(err).message, truncated: false };
    }
  }

  async function open() {
    showing = true;
    log = null;
    loadLog();
    try {
      runs = (await api<{ runs: JobRecord[] | null }>('GET', `backups/${encodeURIComponent(name)}/history`)).runs ?? [];
    } catch (err) {
      fail(err);
    }
  }

  function show(w: 'run' | 'verify') {
    which = w;
    log = null;
    loadLog();
  }
</script>

<div class="job">
  {#if job.error}<p class="small bad">{job.error}</p>{/if}
  {#if job.startError}<p class="small bad">{job.startError}</p>{/if}

  {#if job.running}
    <p class="working" role="status">{job.runningKind === 'verify' ? 'Testing' : 'Running'} now: {steps[job.step] ?? job.step}…</p>
  {/if}

  <dl class="facts">
    <dt>Runs</dt>
    <dd><span>{scheduleText(job.schedule)}</span>{#if job.nextRun && !job.running}<span class="muted" title={later.length ? `Then ${later.map(whenShort).join(' and ')}` : undefined}>next {until(job.nextRun)}</span>{/if}</dd>

    <dt>Last run</dt>
    <dd>
      {#if job.lastRun}
        <span class="state {tone[job.lastRun.state] ?? 'unknown'}">{stateWords[job.lastRun.state] ?? job.lastRun.state}</span>
        <span class="muted">{ago(job.lastRun.started)}{job.lastRun.finished ? `, took ${took(job.lastRun.durationSeconds)}` : ''}</span>
        {#if job.lastRun.error}<span class="detail bad">{job.lastRun.error}</span>
        {:else if outcome(job.lastRun)}<span class="detail muted">{outcome(job.lastRun)}</span>{/if}
        {#if job.lastRun.heartbeatError}<span class="detail bad">The result could not be reported: {job.lastRun.heartbeatError}</span>{/if}
      {:else}
        <span class="muted">Not run yet</span>
      {/if}
    </dd>

    {#if job.verifySchedule}
      <dt>Tested</dt>
      <dd>
        {#if job.lastVerify}
          <span class="state {tone[job.lastVerify.state] ?? 'unknown'}">{stateWords[job.lastVerify.state] ?? job.lastVerify.state}</span>
          <span class="muted">{ago(job.lastVerify.started)}</span>
          {#if job.lastVerify.error}<span class="detail bad">{job.lastVerify.error}</span>
          {:else if job.lastVerify.sampledFile}<span class="detail muted">Restored <span class="path">{job.lastVerify.sampledFile}</span> as a test.</span>{/if}
        {:else}
          <span class="muted">Not tested yet</span>
        {/if}
        <span class="detail muted">{scheduleText(job.verifySchedule)}{job.nextVerify ? `, next ${until(job.nextVerify)}` : ''}</span>
      </dd>
    {/if}
  </dl>

  {#if job.sources?.length}
    <details>
      <summary>Backs up {job.sources.length} place{job.sources.length === 1 ? '' : 's'}</summary>
      <ul class="sources">
        {#each job.sources as s (s.kind + s.label)}
          <li><span class="muted">{sourceWords[s.kind] ?? s.kind}</span> <span class="path">{s.label}</span>{#if s.requireContent}{' '}<span class="muted">(must not be empty)</span>{/if}</li>
        {/each}
      </ul>
      {#if keeps}<p class="muted small">{keeps}{job.retention?.pruneOn ? ` Space is freed ${job.retention.pruneOn === 'daily' ? 'every day' : `on ${days[job.retention.pruneOn] ?? job.retention.pruneOn}`}.` : ''}</p>{/if}
      {#if job.heartbeat}<p class="muted small">Reports each result to {reporters[job.heartbeat.kind] ?? job.heartbeat.kind}.</p>{/if}
    </details>
  {/if}

  <div class="actions">
    {#if canChange()}
      <button class="btn" type="button" disabled={busy || job.running} onclick={() => start('run')}>Run now</button>
      {#if job.verifySchedule}<button class="btn" type="button" disabled={busy || job.running} onclick={() => start('verify')}>Test now</button>{/if}
    {/if}
    {#if canTest}<button class="btn" type="button" disabled={testing || job.running} onclick={testSSH}>{testing ? 'Testing…' : 'Test SSH'}</button>{/if}
    <button class="btn quiet" type="button" onclick={open}>History and log</button>
  </div>
  {#if sshError}<p class="small bad" role="status">The connection could not be tested: {sshError}</p>{/if}
  <div role="status">
  {#if ssh}
    <ul class="sshtest">
      {#each ssh as r (r.source + r.host)}
        <li>
          <span class="state {r.ok ? 'healthy' : 'failed'}">{r.ok ? 'Connected' : 'Could not connect'}</span>
          <span class="path">{r.host}</span>
          {#if r.ok}<span class="muted">in {r.seconds < 1 ? 'under a second' : took(r.seconds)}</span>{:else}<span class="detail bad">{r.error}</span>{/if}
        </li>
      {/each}
    </ul>
  {/if}
  </div>
</div>

{#if showing}
<Modal kind="joblog" label={`History of backup ${name}`} onclose={() => (showing = false)}>
  <div class="bar">
    <h2>{name}</h2>
    <div class="spacer"></div>
    <button class="btn quiet" type="button" onclick={() => (showing = false)}>Close</button>
  </div>
  <div class="body">
    {#if runs.length}
      <table class="history">
        <thead><tr><th>Started</th><th>What</th><th>Result</th><th>Took</th><th></th></tr></thead>
        <tbody>
          {#each runs as r (r.started + r.kind)}
            <tr>
              <td>{whenShort(r.started)}</td>
              <td>{r.kind === 'verify' ? 'Test' : 'Backup'}{r.trigger === 'manual' ? ', by hand' : r.trigger === 'catch-up' ? ', caught up' : ''}</td>
              <td><span class="state {tone[r.state] ?? 'unknown'}">{shortWords[r.state] ?? r.state}</span></td>
              <td>{r.finished ? took(r.durationSeconds) : ''}</td>
              <td class="muted">{r.error || outcome(r)}</td>
            </tr>
          {/each}
        </tbody>
      </table>
    {:else}
      <p class="muted">Nothing has run yet.</p>
    {/if}

    <div class="logpick">
      <button class="btn quiet" type="button" aria-pressed={which === 'run'} onclick={() => show('run')}>Last backup</button>
      {#if job.verifySchedule}<button class="btn quiet" type="button" aria-pressed={which === 'verify'} onclick={() => show('verify')}>Last test</button>{/if}
    </div>
    {#if !log}
      <p class="muted">Reading the log…</p>
    {:else if !log.text}
      <p class="muted">No log yet.</p>
    {:else}
      {#if log.truncated}<p class="muted small">Only the end of the log is shown.</p>{/if}
      <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
      <pre class="logtext" tabindex="0" aria-label="Log">{log.text}</pre>
    {/if}
  </div>
</Modal>
{/if}
