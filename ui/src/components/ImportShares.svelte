<script lang="ts">
  // Shares this server already had before diskyard, found in the files a
  // person wrote. diskyard can take them over; it never edits those files, so
  // it says which lines to remove afterwards.
  import { onMount } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { canChange, fail, onLive, refresh, toast, ui, warn } from '../lib/store.svelte';
  import { nfsSummary, smbSummary } from '../lib/summary';
  import type { ImportItem, ImportResult, ImportView, Removal } from '../lib/types';
  import Modal from './Modal.svelte';

  let view = $state<ImportView | null>(null);
  let open = $state(false);
  let picked = $state<Record<string, boolean>>({});
  let busy = $state(false);
  let problem = $state('');
  let done = $state<ImportResult | null>(null);

  // A share that was imported and still has its hand-written lines is reported
  // at the top of the page as defined twice; it is not offered again here.
  const twice = $derived(new Set((ui.data?.status.duplicates ?? []).map((d) => d.share)));
  const items = $derived((view?.items ?? []).filter((i) => !twice.has(i.name)));
  const usable = $derived(items.some((i) => i.status !== 'blocked'));
  const can = $derived(canChange() && ui.session?.features?.import !== false);

  async function load() {
    if (!can) return;
    try {
      view = await api<ImportView>('GET', 'import');
    } catch (err) {
      if (asApiError(err).status === 401) fail(err);
      view = null; // an older server, or nothing to offer
    }
  }
  onMount(() => {
    load();
    return onLive('state', load);
  });

  function show() {
    picked = Object.fromEntries(items.map((i) => [i.name, i.status === 'ready']));
    problem = '';
    done = null;
    open = true;
  }

  const names = $derived(items.filter((i) => picked[i.name] && i.status !== 'blocked').map((i) => i.name));
  const where = (i: ImportItem) => [...(i.samba ?? []).map((s) => `${s.file}, lines ${s.lines}`), ...(i.nfs ? [`${i.nfs.file}, line${i.nfs.lines.includes('-') ? 's' : ''} ${i.nfs.lines}`] : [])].join(' and ');
  const lines = (r: Removal) => `${r.lines.includes('-') ? 'lines' : 'line'} ${r.lines} of ${r.file}`;

  async function run() {
    busy = true;
    problem = '';
    try {
      const partial = items.some((i) => picked[i.name] && i.status === 'partial');
      done = await api<ImportResult>('POST', 'import', { revision: view!.revision, names, acceptDropped: partial });
      warn(done.warnings);
      toast(names.length === 1 ? `Imported share ${names[0]}` : `Imported ${names.length} shares`);
      refresh();
      load();
    } catch (err) {
      const e = asApiError(err);
      if (e.status === 401) fail(e);
      else if (e.code === 'stale') problem = 'The shares changed since this list was read. Close this and open it again.';
      else problem = e.message;
    }
    busy = false;
  }
</script>

{#if can && items.length}
  <div class="notice calm">
    <strong>{items.length === 1 ? `This server already has a share, ${items[0].name}, set up outside diskyard.` : `This server already has ${items.length} shares set up outside diskyard.`}</strong>
    {#if usable}
      <span>diskyard can take {items.length === 1 ? 'it' : 'them'} over, so everything is managed in one place.</span>
      <div class="row"><button class="btn" type="button" onclick={show}>Review and import</button></div>
    {:else}
      <span>diskyard cannot take {items.length === 1 ? 'it' : 'them'} over as {items.length === 1 ? 'it is' : 'they are'}. {items.length === 1 ? 'It keeps' : 'They keep'} working as before.</span>
      <div class="row"><button class="btn" type="button" onclick={show}>See why</button></div>
    {/if}
  </div>
{/if}

{#if open}
<Modal kind="joblog" label="Import shares" onclose={() => (open = false)}>
  <div class="bar">
    <h2>{done ? 'Imported' : 'Import shares'}</h2>
    <div class="spacer"></div>
    <button class="btn quiet" type="button" onclick={() => (open = false)}>Close</button>
  </div>
  <div class="body import">
    {#if done}
      <p><strong>One thing is left for you to do.</strong> diskyard never edits a file a person wrote, so the old definitions are still there. Remove them on the server:</p>
      <ul class="todo">
        {#each done.imported as s (s.name)}
          {#each s.removeFrom ?? [] as r (r.file + r.lines)}
            <li><span class="path">{r.what}</span>: {lines(r)}</li>
          {/each}
        {/each}
      </ul>
      <p class="muted">Until then each share is defined twice. diskyard keeps a reminder at the top of the page, with a button to press once the lines are gone.</p>
      <div class="foot"><button class="btn primary" type="button" onclick={() => (open = false)}>Done</button></div>
    {:else}
      <p class="muted">Choose what diskyard should take over. Nothing changes for people who are connected; diskyard writes the same share into its own files.</p>
      {#each items as i (i.name)}
        {@const smb = smbSummary(i.share.smb)}
        {@const nfs = nfsSummary(i.share.nfs)}
        <div class="found {i.status}">
          <label class="check">
            <input type="checkbox" aria-label={`Import ${i.name}`} disabled={i.status === 'blocked'} bind:checked={picked[i.name]} />
            <b>{i.name}</b>
            <span class="path">{i.share.path}</span>
          </label>
          <p class="muted small">Found in {where(i)}.</p>
          <p class="small">
            {#if smb.on}<span class="tag">SMB</span> {smb.main}{smb.detail ? `. ${smb.detail}` : ''}. {/if}
            {#if nfs.on}<span class="tag">NFS</span> {nfs.main}. {nfs.detail}.{/if}
          </p>
          {#if i.share.smb.extra && Object.keys(i.share.smb.extra).length}
            <p class="muted small">Kept as extra settings: {Object.keys(i.share.smb.extra).sort().join(', ')}.</p>
          {/if}
          {#each i.problems ?? [] as p (p)}<p class="small bad">{p}</p>{/each}
          {#if i.addRoot}<p class="small bad">Its folder is outside the folders diskyard may share. Add <span class="path">{i.addRoot}</span> to share_roots in the config first.</p>{/if}
          {#if i.usersWithoutPassword?.length}<p class="small bad">{i.usersWithoutPassword.join(', ')} {i.usersWithoutPassword.length === 1 ? 'has' : 'have'} no SMB password in diskyard yet. Add {i.usersWithoutPassword.length === 1 ? 'that person' : 'them'} under Users first.</p>{/if}
          {#if i.dropped?.length}
            <p class="small {i.status === 'partial' ? 'warned' : 'muted'}">{i.status === 'blocked' ? 'Also not carried over' : 'Would be imported without'}: {i.dropped.join('; ')}.</p>
          {/if}
          {#if i.status === 'blocked'}<p class="small muted">This one cannot be imported as it is.</p>{/if}
        </div>
      {/each}
      {#each view?.errors ?? [] as e (e)}<p class="small bad">{e}</p>{/each}
      {#if problem}<p class="error" role="alert">{problem}</p>{/if}
      <div class="foot">
        <button class="btn" type="button" onclick={() => (open = false)}>Cancel</button>
        <button class="btn primary" type="button" disabled={busy || !names.length} onclick={run}>{names.length > 1 ? `Import ${names.length} shares` : 'Import share'}</button>
      </div>
    {/if}
  </div>
</Modal>
{/if}
