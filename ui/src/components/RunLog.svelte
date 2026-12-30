<script lang="ts">
  // One run's output, read when shown and again every few seconds while the
  // run is still going.
  import { api, apiErr, requestError } from '../lib/client';
  import { answerOrder } from '../lib/latest';
  import type { components } from '../lib/api.gen';

  type JobRun = components['schemas']['JobRun'];

  let { run }: { run: JobRun } = $props();

  let text = $state('');
  let err = $state('');
  let loading = $state(false);

  const order = answerOrder();
  let shownRun = '';
  async function read(silent = false) {
    const newest = order.ask();
    const id = run.id;
    if (id !== shownRun) {
      shownRun = id;
      text = '';
      err = '';
    }
    if (!silent) loading = true;
    const res = await api.GET('/api/v1/jobs/runs/{runId}/log', { params: { path: { runId: id } } }).catch(requestError);
    if (!silent) loading = false;
    if (id !== run.id || !newest()) return;
    if (res.data) {
      err = '';
      text = res.data.log || (run.status === 'running' ? '' : '(no output)');
    } else if (res.error && (!silent || !text)) {
      err = apiErr(res.error);
    }
  }

  $effect(() => {
    void run.id;
    void run.status;
    void read(true);
  });

  $effect(() => {
    if (run.status !== 'running') return;
    const timer = setInterval(() => void read(true), 3000);
    return () => clearInterval(timer);
  });
</script>

<div class="run-log">
  {#if err}<div class="notice bad">{err}</div>{/if}
  {#if text || !err}<pre>{text || 'Waiting for output…'}</pre>{/if}
  <div><button class="btn sm" type="button" disabled={loading} onclick={() => read(false)}>Refresh log</button></div>
</div>

<style>
  .run-log { display: flex; flex-direction: column; gap: 8px; min-width: 0; }
  .run-log .notice { margin: 0; }
  pre { max-height: 360px; overflow: auto; white-space: pre-wrap; overflow-wrap: anywhere; }
</style>
