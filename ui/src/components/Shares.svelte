<script lang="ts">
  import { canChange, ui } from '../lib/store.svelte';
  import { list, nfsSummary, smbSummary, type Summary } from '../lib/summary';
  import type { Share, View } from '../lib/types';
  import ImportShares from './ImportShares.svelte';
  import ShareEditor from './ShareEditor.svelte';

  let { data }: { data: View } = $props();

  // null: closed. { share: null }: a new share. { share }: that share.
  let editing = $state<{ share: Share | null } | null>(null);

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
    <p>Each share is a folder on this server and who may reach it. Select one to change it.</p>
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
    <div class="deck-head" aria-hidden="true"><span>Share</span><span>SMB</span><span>NFS</span></div>
    {#each data.shares as s (s.name)}
      <button class="share" type="button" onclick={() => (editing = { share: s })}>
        <span>
          <span class="name">{s.name}</span>
          <span class="path">{s.path}</span>
          {#if s.comment}<span class="note">{s.comment}</span>{/if}
        </span>
        {@render lane('smb', 'SMB', smbSummary(s.smb))}
        {@render lane('nfs', 'NFS', nfsSummary(s.nfs))}
      </button>
    {/each}
  {/if}
</div>

{#if editing}
  <ShareEditor {data} existing={editing.share} onclose={() => (editing = null)} />
{/if}
