<script lang="ts">
  import { onDestroy } from 'svelte';
  import { api } from '../lib/api';
  import { bytes } from '../lib/format';
  import { canChange, onLive, ui } from '../lib/store.svelte';
  import { list, nfsSummary, smbSummary, type Summary } from '../lib/summary';
  import type { RemoteFolder, RemotesView, Share, View, Volume } from '../lib/types';
  import ImportShares from './ImportShares.svelte';
  import ShareEditor from './ShareEditor.svelte';

  let { data }: { data: View } = $props();

  // null: closed. { share: null }: a new share. { share }: that share.
  let editing = $state<{ share: Share | null } | null>(null);

  // How full each share's folder is and how many snapshots it has, where the
  // folder is something that knows (a ZFS dataset or a Btrfs subvolume).
  let volumes = $state<Record<string, Volume>>({});
  async function loadVolumes() {
    if (!ui.session?.features?.volumes) return;
    try {
      const r = await api<{ volumes: Volume[] | null }>('GET', 'volumes');
      volumes = Object.fromEntries((r.volumes ?? []).map((v) => [v.share, v]));
    } catch {
      // The list still shows every share; the editor says what went wrong.
    }
  }
  $effect(() => {
    void data.revision;
    loadVolumes();
  });
  onDestroy(onLive('snapshots', loadVolumes));
  function size(v: Volume | undefined): string {
    if (!v || v.kind === 'directory') return '';
    const n = v.snapshots.count;
    return [
      v.usedBytes != null ? `${bytes(v.usedBytes)} used${v.limitBytes ? ` of ${bytes(v.limitBytes)}` : ''}` : v.limitBytes ? `limited to ${bytes(v.limitBytes)}` : '',
      n ? `${n} snapshot${n === 1 ? '' : 's'}` : '',
    ].filter(Boolean).join(', ');
  }

  // Folders from other servers: a share on one that is not connected says so.
  let remotes = $state<RemoteFolder[]>([]);
  async function loadRemotes() {
    if (!ui.session?.features?.remotes) return;
    try {
      remotes = (await api<RemotesView>('GET', 'remotes')).remotes ?? [];
    } catch {
      // The Storage page says what went wrong.
    }
  }
  $effect(() => {
    void data.revision;
    loadRemotes();
  });
  onDestroy(onLive('storage', loadRemotes));
  function remoteDown(s: Share): string {
    const r = remotes.find((r) => s.path === r.mountPoint || s.path.startsWith(r.mountPoint + '/'));
    if (!r || r.state === 'connected' || r.state === 'waiting') return '';
    return `On ${r.mountPoint} from ${r.server}, which is not connected: nobody can reach this share until it is.`;
  }

  // A share asked for from the Go to box.
  $effect(() => {
    const name = ui.wanted;
    if (name == null) return;
    ui.wanted = null;
    if (name === '') editing = { share: null };
    else {
      const share = data.shares.find((s) => s.name === name);
      if (share) editing = { share };
    }
  });
</script>

<ImportShares />

{#snippet lane(kind: string, label: string, sum: Summary)}
  <span class="lane {kind} {sum.on ? 'on' : 'off'}">
    <b><span class="proto">{label}: </span>{sum.main}</b>
    {#if sum.detail}<small>{sum.detail}</small>{/if}
  </span>
{/snippet}

<div class="heading">
  <div>
    <h1>Shares</h1>
    <p>Each share is a folder on this server and who may reach it.</p>
  </div>
  <div class="spacer"></div>
  {#if data.shares.length}
    {#if canChange()}<button class="btn primary" type="button" onclick={() => (editing = { share: null })}>New share</button>{/if}
  {/if}
</div>

<div class="deck">
  {#if !data.shares.length}
    <div class="empty">
      <h2>No shares yet</h2>
      {#if canChange()}
        <p>Pick a folder inside {list(data.shareRoots)} and choose who can open it over SMB, NFS or both.</p>
      {:else}
        <p>Nothing on this server is shared over SMB or NFS.</p>
      {/if}
      {#if canChange()}<button class="btn primary" type="button" onclick={() => (editing = { share: null })}>New share</button>{/if}
    </div>
  {:else}
    <div class="deck-head" aria-hidden="true"><span>Share</span><span>SMB <small>Windows, macOS, phones</small></span><span>NFS <small>Linux machines</small></span></div>
    {#each data.shares as s (s.name)}
      <button class="share" type="button" onclick={() => (editing = { share: s })}>
        <span>
          <span class="name">{s.name}</span>
          {#if s.smb.enabled && s.smb.timeMachine}<span class="tag">Time Machine (beta)</span>{/if}
          <span class="path">{s.path}</span>
          {#if s.comment}<span class="note">{s.comment}</span>{/if}
          {#if remoteDown(s)}<span class="note bad">{remoteDown(s)}</span>{/if}
          {#if size(volumes[s.name])}<span class="note">{size(volumes[s.name])}</span>{/if}
        </span>
        {@render lane('smb', 'SMB', smbSummary(s.smb))}
        {@render lane('nfs', 'NFS', nfsSummary(s.nfs))}
        <svg class="go" viewBox="0 0 16 16" width="16" height="16" aria-hidden="true"><path d="M6 3l5 5-5 5" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" /></svg>
      </button>
    {/each}
  {/if}
</div>

{#if editing}
  <ShareEditor {data} existing={editing.share} onclose={() => { editing = null; loadVolumes(); }} />
{/if}
