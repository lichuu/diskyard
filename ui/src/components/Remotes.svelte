<script lang="ts">
  // Folders from other servers, on the Storage page: an SMB share or NFS
  // export of another machine mounted at a folder here. Anyone who may see
  // the page sees them; only an admin adds, changes, connects or removes.
  import { onMount } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { canChange, confirm, fail, onLive, toast, ui } from '../lib/store.svelte';
  import { ago, bytes } from '../lib/format';
  import type { RemoteFolder, RemotesView } from '../lib/types';
  import RemoteForm from './RemoteForm.svelte';

  // down: how many are not connected, for the Storage page's summary line.
  let { checks = 0, down = $bindable(0) }: { checks?: number; down?: number } = $props();

  let view = $state<RemotesView | null>(null);
  let readError = $state('');
  let busy = $state<string | null>(null);
  // null: closed. { editing: null }: a new one.
  let form = $state<{ editing: RemoteFolder | null } | null>(null);

  async function load(refresh = false) {
    try {
      view = await api<RemotesView>('GET', refresh ? 'remotes?refresh=1' : 'remotes');
      readError = '';
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else readError = a.message;
    }
  }
  onMount(() => {
    load();
    return onLive('storage', () => load());
  });
  // Check again on the Storage page: look at each folder afresh.
  let seen = 0;
  $effect(() => {
    if (checks > seen) {
      seen = checks;
      load(true);
    }
  });

  const roots = $derived(ui.data?.shareRoots ?? []);
  const admin = $derived(canChange());

  const stateWord: Record<RemoteFolder['state'], string> = {
    connected: 'Connected',
    waiting: 'Connects when used',
    down: 'Not connected',
    'not-answering': 'Not answering',
    other: 'Something else is there',
  };
  const stateClass = (s: RemoteFolder['state']) => (s === 'connected' ? 'healthy' : s === 'waiting' ? 'unknown' : 'failed');

  function used(r: RemoteFolder): number | null {
    return r.sizeBytes && r.usedBytes != null ? Math.min(100, (r.usedBytes / r.sizeBytes) * 100) : null;
  }

  function how(r: RemoteFolder): string {
    return [
      r.readOnly ? 'Read-only' : 'Read and write',
      r.onDemand ? 'connects when first used' : 'connects at start-up',
      r.allowExec ? 'programs on it may run' : '',
      r.version ? `${r.protocol === 'smb' ? 'SMB' : 'NFS'} ${r.version}` : '',
      r.protocol === 'smb' && r.owner ? `files belong to ${r.owner}:${r.group}` : '',
    ].filter(Boolean).join(', ');
  }

  async function connect(r: RemoteFolder) {
    busy = r.id;
    try {
      const v = await api<RemoteFolder>('POST', `remotes/${encodeURIComponent(r.id)}/connect`);
      toast(v.state === 'connected' || v.state === 'waiting' ? `${v.mountPoint} is connected` : `${v.mountPoint}: ${stateWord[v.state].toLowerCase()}`);
    } catch (err) {
      fail(err);
    }
    busy = null;
    await load();
  }

  async function remove(r: RemoteFolder) {
    const detail = `diskyard disconnects it and removes its units. The files on ${r.server} are not touched.` +
      (r.madeFolder ? ` The empty folder ${r.mountPoint} goes too.` : ` The empty folder ${r.mountPoint} stays.`);
    if (!(await confirm(`Remove ${r.mountPoint}?`, detail, 'Remove'))) return;
    busy = r.id;
    try {
      await api('DELETE', `remotes/${encodeURIComponent(r.id)}`);
      toast(`Removed ${r.mountPoint}`);
    } catch (err) {
      fail(err);
    }
    busy = null;
    await load();
  }

  $effect(() => {
    down = (view?.remotes ?? []).filter((r) => r.state !== 'connected' && r.state !== 'waiting').length;
  });

  const missing = $derived(view ? Object.entries(view.tools).filter(([, t]) => !t.installed) : []);
</script>

<div class="section-head remotes-head">
  <h2 class="section">Folders from other servers</h2>
  {#if admin && view && !view.error}
    <button class="btn" type="button" onclick={() => (form = { editing: null })}>Add a folder</button>
  {/if}
</div>
<p class="muted small remotes-intro">A share or export of another machine, mounted at a folder here: share it again, back it up, or just keep an eye on it.</p>

{#if readError}
  <p class="bad">The folders from other servers could not be read: {readError}</p>
{:else if !view}
  <p class="muted">Reading the folders from other servers…</p>
{:else if view.error}
  <p class="bad">{view.error}</p>
{:else}
  {#if admin && !view.helper.installed}
    <div class="notice"><strong>{view.helper.message}</strong></div>
  {/if}
  {#if admin}
    {#each missing as [proto, t] (proto)}
      <div class="notice calm">
        <span>This server cannot mount {proto === 'smb' ? 'SMB (Windows or Samba)' : 'NFS'} folders yet: install the {t.package} package{t.install ? ':' : ' from your distribution.'}</span>
        {#if t.install}<code>{t.install}</code>{/if}
      </div>
    {/each}
  {/if}

  {#if view.remotes && view.remotes.length}
    <div class="pools remotes">
      {#each view.remotes as r (r.id)}
        <section class="pool remote" aria-label={`Folder ${r.mountPoint}`}>
          <header>
            <h3 class="path">{r.mountPoint}</h3>
            <span class="tag">{r.protocol === 'smb' ? 'SMB' : 'NFS'}</span>
            <span class="state {stateClass(r.state)}">{stateWord[r.state]}</span>
          </header>
          <p class="from">From <span class="path">{r.source}</span></p>
          {#if r.problem}<p class="bad small problem">{r.problem}</p>{/if}
          {#if used(r) != null}
            <div class="meter" role="img" aria-label={`${Math.round(used(r)!)}% used`}><span style:width={`${used(r)}%`}></span></div>
            <p class="muted small">{bytes(r.usedBytes)} used of {bytes(r.sizeBytes)}, {bytes(r.freeBytes)} free</p>
          {/if}
          <p class="muted small">{how(r)}.</p>
          {#if r.shares.length}
            <p class="small">Shared as {r.shares.join(', ')}{r.state === 'connected' || r.state === 'waiting' ? '' : ', which cannot be reached until it is back'}.</p>
          {/if}
          {#if admin}
            <div class="acts">
              {#if r.state !== 'connected' && r.state !== 'waiting'}
                <button class="btn small" type="button" disabled={busy === r.id} onclick={() => connect(r)}>{busy === r.id ? 'Connecting…' : 'Connect'}</button>
              {/if}
              <button class="btn quiet small" type="button" disabled={busy === r.id} onclick={() => (form = { editing: r })} aria-label={`Edit ${r.mountPoint}`}>Edit</button>
              <button class="btn quiet small" type="button" disabled={busy === r.id} onclick={() => remove(r)} aria-label={`Remove ${r.mountPoint}`}>Remove</button>
            </div>
          {/if}
        </section>
      {/each}
    </div>
  {:else}
    <p class="muted">None yet.{admin ? ' Add a folder to mount a share or export of another server here.' : ''}</p>
  {/if}

  {#if view.outside.length}
    <h3 class="sub-section">Set outside diskyard</h3>
    <ul class="members outside" aria-label="Folders from other servers set outside diskyard">
      {#each view.outside as o (o.mountPoint)}
        <li><span class="path">{o.mountPoint}</span><span class="muted small">from <span class="path">{o.source}</span></span><span class="tag">{o.type}</span></li>
      {/each}
    </ul>
    <p class="muted small">Mounted by /etc/fstab or by hand. diskyard shows them and never changes them.</p>
  {/if}
  {#if view.outsideError}<p class="muted small">The mounts set outside diskyard could not be read: {view.outsideError}</p>{/if}
  {#if view.checkedAt}<p class="muted small footnote">Looked at {ago(view.checkedAt)}.</p>{/if}
{/if}

{#if form && view}
  <RemoteForm editing={form.editing} {view} {roots} onclose={() => (form = null)} onsaved={() => load()} />
{/if}
