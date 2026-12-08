<script lang="ts">
  import { onMount } from 'svelte';
  import { api } from '../lib/api';
  import { fail, onLive } from '../lib/store.svelte';
  import { ago, when } from '../lib/format';
  import type { ClientsReport } from '../lib/types';

  let report = $state<ClientsReport | null>(null);
  let busy = $state(false);

  async function load() {
    busy = true;
    try {
      report = await api<ClientsReport>('GET', 'clients');
    } catch (err) {
      fail(err);
    }
    busy = false;
  }
  onMount(() => {
    load();
    return onLive('clients', load);
  });

  const source = (name: string) => report?.sources.find((s) => s.name === name);
  // Samba's names for the protocol versions, as people know them.
  const protocols: Record<string, string> = { NT1: 'SMB 1 (old, insecure)', SMB2_02: 'SMB 2.0', SMB2_10: 'SMB 2.1', SMB3_00: 'SMB 3.0', SMB3_02: 'SMB 3.0.2', SMB3_11: 'SMB 3.1.1' };
  const security = (s: { encrypted: boolean; signed: boolean }) => (s.encrypted ? 'Encrypted' : s.signed ? 'Signed, not encrypted' : 'Not encrypted');
</script>

<div class="heading">
  <div>
    <h1>Connected</h1>
    <p>Who is using the shares right now.</p>
  </div>
  <div class="spacer"></div>
  <button class="btn" type="button" disabled={busy} onclick={load}>{busy && report ? 'Looking…' : 'Look again'}</button>
</div>

{#if !report}
  <p class="muted">{busy ? 'Looking…' : 'The connections could not be read.'}</p>
{:else}
  <h2 class="section first">SMB</h2>
  {#if source('smb')?.error}
    <p class="muted">{source('smb')?.error}</p>
  {:else if report.smb.length === 0}
    <p class="muted">Nobody is connected over SMB.</p>
  {:else}
    <div class="deck">
      {#each report.smb as s, i (i)}
        <div class="disk">
          <div>
            <span class="name">{s.user || 'Signing in'}</span>
            <span class="path">{s.clientName ? `${s.clientName} · ` : ''}{s.address}</span>
          </div>
          <div>
            <span class="strongish">{protocols[s.protocol] ?? s.protocol}</span>
            <span class="note">{security(s)}</span>
          </div>
          <div>
            {#each s.shares as sh (sh.name)}
              <span class="strongish">{sh.name}</span> <span class="note inline" title={when(sh.since)}>since {ago(sh.since)}</span><br />
            {/each}
            <span class="note">{s.openFiles} file{s.openFiles === 1 ? '' : 's'} open</span>
          </div>
        </div>
      {/each}
    </div>
  {/if}

  <h2 class="section">NFS</h2>
  {#if source('nfs')?.error}
    <p class="muted">{source('nfs')?.error}</p>
  {:else if report.nfs.length === 0}
    <p class="muted">No NFS version 4 client is connected.</p>
  {:else}
    <div class="deck">
      {#each report.nfs as c, i (i)}
        <div class="disk">
          <div><span class="name">{c.address}</span><span class="note">{c.name}</span></div>
          <div><span class="strongish">{c.minorVersion != null ? `NFS 4.${c.minorVersion}` : 'NFS 4'}</span></div>
          <div><span class="note">{c.state}</span></div>
        </div>
      {/each}
    </div>
  {/if}

  {#each report.notes as note (note)}
    <p class="muted small footnote">{note}</p>
  {/each}
{/if}
