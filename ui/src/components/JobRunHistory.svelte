<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import type { components } from '../lib/api.gen';

  type Job = components['schemas']['Job'];
  type JobRun = components['schemas']['JobRun'];

  let {
    job,
    liveTick = 0,
    selectedRunId = '',
    onViewLog,
    onClose,
  }: {
    job: Job;
    liveTick?: number;
    selectedRunId?: string;
    onViewLog: (run: JobRun) => void;
    onClose: () => void;
  } = $props();

  let runs = $state<JobRun[]>([]);
  let limit = $state(20);
  let loading = $state(false);
  let err = $state('');
  let loadedJobId = $state('');
  let seenTick = -1;
  let now = $state(Date.now());

  async function loadRuns(silent = false) {
    if (!silent) {
      loading = true;
      err = '';
    }
    const res = await api.GET('/api/v1/jobs/{id}/runs', {
      params: { path: { id: job.id }, query: { limit } },
    });
    loading = false;
    if (res.error) {
      if (!silent) err = apiErr(res.error);
      return;
    }
    runs = res.data?.runs ?? [];
    now = Date.now();
  }

  // While a run is going, read the history again every few seconds so its
  // time so far (and its end) show without a click.
  $effect(() => {
    if (!runs.some((r) => r.status === 'running')) return;
    const timer = setInterval(() => {
      now = Date.now();
      void loadRuns(true);
    }, 5000);
    return () => clearInterval(timer);
  });

  function duration(r: JobRun): string {
    if (r.status !== 'running') return `${r.durationMs}ms`;
    const s = Math.max(0, Math.round((now - Date.parse(r.startedAt)) / 1000));
    return `running ${Math.floor(s / 60)}m ${s % 60}s`;
  }

  function showMore() {
    limit = limit < 50 ? 50 : 100;
    void loadRuns(false);
  }

  $effect(() => {
    const id = job.id;
    const tick = liveTick;
    if (id !== loadedJobId) {
      loadedJobId = id;
      limit = 20;
      seenTick = tick;
      untrack(() => void loadRuns(false));
      return;
    }
    if (tick !== seenTick) {
      seenTick = tick;
      untrack(() => void loadRuns(true));
    }
  });
</script>

<div class="card stack" style="border-color: var(--accent);">
  <div class="between">
    <div class="row">
      <h2 style="margin: 0;">Run History — {job.name}</h2>
      <span class="badge"><code>{job.kind}</code></span>
    </div>
    <div class="row">
      <button class="btn sm" type="button" onclick={() => loadRuns(false)} disabled={loading}>
        {loading ? 'Loading…' : 'Refresh'}
      </button>
      <button class="btn sm" type="button" onclick={onClose}>Close</button>
    </div>
  </div>

  {#if err}
    <div class="notice bad" style="margin: 0;">{err}</div>
  {/if}

  {#if loading && runs.length === 0}
    <p class="muted" style="margin: 0;" role="status">Loading run history…</p>
  {:else if runs.length === 0}
    <p class="muted" style="margin: 0;">No runs recorded yet for "{job.name}".</p>
  {:else}
    <div class="table-wrap">
      <table class="cards">
        <thead>
          <tr>
            <th>Started</th>
            <th>Status</th>
            <th>Trigger</th>
            <th>Duration</th>
            <th>Summary</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          {#each runs as r (r.id)}
            <tr>
              <td>
                <strong>{r.startedAt.slice(0, 19).replace('T', ' ')}</strong>
              </td>
              <td data-label="Status">
                <span class="badge {r.status === 'ok' ? 'ok' : r.status === 'running' || r.status === 'canceled' ? 'warn' : 'bad'}">
                  {r.status}
                </span>
              </td>
              <td data-label="Trigger"><code>{r.trigger}</code></td>
              <td data-label="Duration">{duration(r)}</td>
              <td data-label="Summary" class="long">
                <span class="muted cell-note">{r.summary || (r.status === 'running' ? 'In progress…' : '—')}</span>
              </td>
              <td class="actions">
                <button class="btn sm" type="button" onclick={() => onViewLog(r)}>
                  {selectedRunId === r.id ? 'Viewing' : r.status === 'running' ? 'Live Log' : 'Log'}
                </button>
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
    {#if runs.length >= limit && limit < 100}
      <div>
        <button class="btn sm" type="button" onclick={showMore} disabled={loading}>
          Load more runs
        </button>
      </div>
    {/if}
  {/if}
</div>
