<script lang="ts">
  // The last changes people made in a share over SMB, from its audit log.
  import { untrack } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { whenShort } from '../lib/format';
  import Modal from './Modal.svelte';

  let { share, onclose }: { share: string; onclose: () => void } = $props();
  type Line = { time: string; user: string; address: string; operation: string; result: string; path: string };
  let lines = $state<Line[] | null>(null);
  let command = $state('');
  let error = $state('');

  const did: Record<string, string> = { mkdirat: 'Made a folder', renameat: 'Renamed', unlinkat: 'Deleted' };

  api<{ lines: Line[] | null; command: string }>('GET', `shares/${encodeURIComponent(untrack(() => share))}/audit?lines=200`)
    .then((r) => {
      lines = (r.lines ?? []).slice().reverse();
      command = r.command;
    })
    .catch((err) => (error = asApiError(err).message));
</script>

<Modal kind="joblog" label={`Changes in ${share}`} {onclose}>
  <div class="bar">
    <h2>Changes in {share}</h2>
    <div class="spacer"></div>
    <button class="btn quiet" type="button" onclick={onclose}>Close</button>
  </div>
  <div class="body">
    {#if error}
      <p class="error">{error}</p>
    {:else if !lines}
      <p class="muted">Reading the log…</p>
    {:else if !lines.length}
      <p class="muted">Nothing has been made, renamed or deleted since the log was turned on.</p>
    {:else}
      <table class="history">
        <thead><tr><th>When</th><th>Who</th><th>What</th><th>From</th><th></th></tr></thead>
        <tbody>
          {#each lines as l, i (i)}
            <tr>
              <td>{whenShort(l.time)}</td>
              <td>{l.user}</td>
              <td>{did[l.operation] ?? l.operation}{l.result === 'ok' ? '' : ', refused'}</td>
              <td>{l.address}</td>
              <td class="path">{l.path.replace('|', ' → ')}</td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
    {#if command}<p class="muted small footnote">The whole log, on the server: <span class="path">{command}</span></p>{/if}
  </div>
</Modal>
