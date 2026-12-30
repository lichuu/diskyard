<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr, requestError } from '../lib/client';
  import { runTone, runWord, tookWords, triggerWords, whenWords } from '../lib/protection';
  import RunLog from './RunLog.svelte';
  import type { components } from '../lib/api.gen';

  type Job = components['schemas']['Job'];
  type JobRun = components['schemas']['JobRun'];

  let {
    job,
    liveTick = 0,
    onClose,
  }: {
    job: Job;
    liveTick?: number;
    onClose: () => void;
  } = $props();

  let runs = $state<JobRun[]>([]);
  let limit = $state(20);
  let loading = $state(false);
  let err = $state('');
  let loadedJobId = $state('');
  let seenTick = -1;
  let now = $state(Date.now());
  let openRunId = $state('');

  async function loadRuns(silent = false) {
    if (!silent) {
      loading = true;
      err = '';
    }
    const res = await api.GET('/api/v1/jobs/{id}/runs', {
      params: { path: { id: job.id }, query: { limit } },
    }).catch(requestError);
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
    if (r.status !== 'running') return tookWords(r.durationMs);
    return `${tookWords(Math.max(0, now - Date.parse(r.startedAt)))} so far`;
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

<section class="inset stack" aria-label={`Run history of ${job.name}`}>
  <div class="between">
    <h3>Run history</h3>
    <div class="row">
      <button class="btn sm" type="button" onclick={() => loadRuns(false)} disabled={loading}>
        {loading ? 'Loading…' : 'Refresh'}
      </button>
      <button class="btn sm" type="button" onclick={onClose}>Close</button>
    </div>
  </div>

  {#if err}
    <div class="notice bad">{err}</div>
  {/if}

  {#if loading && runs.length === 0}
    <p class="muted" role="status">Loading…</p>
  {:else if runs.length === 0}
    <p class="muted">Not run yet.</p>
  {:else}
    <div class="table-wrap">
      <table class="cards">
        <thead>
          <tr>
            <th>Started</th>
            <th>Result</th>
            <th>Took</th>
            <th>Summary</th>
            <th></th>
          </tr>
        </thead>
        <tbody>
          {#each runs as r (r.id)}
            <tr>
              <td>
                <strong>{whenWords(r.startedAt)}</strong>
                <span class="muted small cell-note">{triggerWords(r.trigger)}</span>
              </td>
              <td data-label="Result">
                <span class="badge state {runTone(r.status)}">{runWord(r.status)}</span>
              </td>
              <td data-label="Took">{duration(r)}</td>
              <td data-label="Summary" class="long">
                <span class="muted cell-note">{r.summary || (r.status === 'running' ? 'In progress…' : '—')}</span>
              </td>
              <td class="actions">
                <button
                  class="btn sm"
                  type="button"
                  aria-expanded={openRunId === r.id}
                  onclick={() => (openRunId = openRunId === r.id ? '' : r.id)}
                >
                  {openRunId === r.id ? 'Hide log' : 'Show log'}
                </button>
              </td>
            </tr>
            {#if openRunId === r.id}
              <tr class="log-row">
                <td colspan="5"><RunLog run={r} /></td>
              </tr>
            {/if}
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
</section>

<style>
  h3 { margin: 0; font-size: 14px; }
  p { margin: 0; }
  .notice { margin: 0; }
  .stack { gap: 10px; }
  .log-row td { padding-top: 0; }
</style>
