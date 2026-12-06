<script lang="ts">
  import { onMount } from 'svelte';
  import { api } from '../lib/api';
  import { fail, toast } from '../lib/store.svelte';
  import { ago, bytes } from '../lib/format';
  import type { BackupsView } from '../lib/types';

  let view = $state<BackupsView | null>(null);
  let asked = $state(false);

  async function load() {
    try {
      view = await api<BackupsView>('GET', 'backups');
    } catch (err) {
      fail(err);
    }
  }
  onMount(load);

  // A check runs in the background on the server; look again until it is done.
  $effect(() => {
    if (!view?.checking) return;
    const t = setTimeout(load, 3000);
    return () => clearTimeout(t);
  });

  async function check() {
    asked = true;
    try {
      await api('POST', 'backups/check');
      toast('Checking the backups');
      await load();
    } catch (err) {
      fail(err);
    }
    asked = false;
  }

  const kinds: Record<string, string> = { restic: 'restic', borg: 'Borg', pbs: 'Proxmox Backup Server' };
  const words: Record<string, string> = { ok: 'Up to date', stale: 'Out of date', failed: 'Could not be read', never: 'No backups yet', unknown: 'Not checked' };
  const tone: Record<string, string> = { ok: 'healthy', stale: 'degraded', failed: 'failed', never: 'degraded', unknown: 'unknown' };

  const backups = $derived(view?.backups ?? []);
  const shares = $derived(view?.shares ?? []);
</script>

<div class="heading">
  <div>
    <h1>Backups</h1>
    <p>When each backup last ran and which shares it covers. diskyard reads what your backup tools made; it does not run or change them.</p>
  </div>
  <div class="spacer"></div>
  {#if backups.length}
    <button class="btn" type="button" disabled={asked || view?.checking} onclick={check}>{view?.checking ? 'Checking…' : 'Check again'}</button>
  {/if}
</div>

{#if !view}
  <p class="muted">Reading the backups…</p>
{:else if backups.length === 0}
  <div class="empty">
    <h2>No backups are set up to watch</h2>
    <p class="muted">Tell diskyard where your restic, Borg or Proxmox Backup Server backups are by adding a <span class="path">backups</span> list to <span class="path">/etc/diskyard/config.json</span>, then restart diskyard. The README has an example.</p>
  </div>
{:else}
  {#each view.problems ?? [] as p (p.key)}
    <div class="notice"><strong>{p.message}</strong></div>
  {/each}
  {#if (view.problems ?? []).length === 0 && !view.checking}
    <p class="allwell">Every backup is up to date.</p>
  {/if}

  <div class="pools">
    {#each backups as b (b.name)}
      <section class="pool" aria-label={`Backup ${b.name}`}>
        <header>
          <h3>{b.name}</h3>
          <span class="tag">{kinds[b.kind] ?? b.kind}</span>
          <span class="state {tone[b.state] ?? 'unknown'}">{words[b.state] ?? b.state}</span>
        </header>
        <p>{b.summary}</p>
        {#if b.error && b.error !== b.summary}<p class="small bad">{b.error}</p>{/if}
        <p class="muted small path">{b.repository}</p>
        {#if b.lastSnapshot}
          <p class="muted small">
            {b.snapshotCount} snapshot{b.snapshotCount === 1 ? '' : 's'}{b.lastSnapshot.host ? `, newest from ${b.lastSnapshot.host}` : ''}{b.lastSnapshot.sizeBytes != null ? `, ${bytes(b.lastSnapshot.sizeBytes)}` : ''}
          </p>
          {#if b.lastSnapshot.paths?.length}
            <p class="muted small">Covers {#each b.lastSnapshot.paths as path, i (path)}{i ? ', ' : ''}<span class="path">{path}</span>{/each}</p>
          {/if}
        {/if}
        {#if b.checkedAt}<p class="muted small">Checked {ago(b.checkedAt)}.</p>{/if}
      </section>
    {/each}
  </div>

  {#if shares.length}
    <h2 class="section">Your shares</h2>
    <div class="deck">
      {#each shares as s (s.name)}
        <div class="cover">
          <div><span class="name">{s.name}</span> <span class="path">{s.path}</span></div>
          {#if s.backups?.length}
            <span class="state healthy">Backed up by {s.backups.join(', ')}</span>
          {:else if s.coverageKnown}
            <span class="state degraded">Not in any backup</span>
          {:else}
            <span class="state unknown">Not known</span>
          {/if}
        </div>
      {/each}
    </div>
    <p class="muted small footnote">“Not known” means the only backups left to ask do not list the folders they hold (Borg and Proxmox Backup Server).</p>
  {/if}
{/if}
