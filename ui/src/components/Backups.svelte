<script lang="ts">
  import { onMount } from 'svelte';
  import { api } from '../lib/api';
  import { fail, toast, onLive } from '../lib/store.svelte';
  import { ago, bytes } from '../lib/format';
  import type { BackupsView } from '../lib/types';
  import BackupJob from './BackupJob.svelte';

  let view = $state<BackupsView | null>(null);
  let asked = $state(false);

  async function load() {
    try {
      view = await api<BackupsView>('GET', 'backups');
    } catch (err) {
      fail(err);
    }
  }
  onMount(() => {
    load();
    return onLive('backups', load);
  });

  // A check runs in the background on the server; look again until it is done.
  // A running job is watched the same way.
  $effect(() => {
    if (!view?.checking && !view?.backups?.some((b) => b.job?.running)) return;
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

  const kinds: Record<string, string> = { restic: 'restic', borg: 'Borg', pbs: 'Proxmox Backup Server', kopia: 'Kopia' };
  const words: Record<string, string> = { ok: 'Up to date', stale: 'Out of date', failed: 'Could not be read', never: 'No backups yet', unknown: 'Not checked' };
  const tone: Record<string, string> = { ok: 'healthy', stale: 'degraded', failed: 'failed', never: 'degraded', unknown: 'unknown' };

  const backups = $derived(view?.backups ?? []);
  const shares = $derived(view?.shares ?? []);
</script>

<div class="heading">
  <div>
    <h1>Backups</h1>
    <p>When each backup last ran and which shares it covers.</p>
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
    <p class="muted">restic, Borg, Kopia and Proxmox Backup Server backups show here once a <span class="path">backups</span> list is in the config file. <a href="#/help/backups/watching-backups">Help has an example.</a></p>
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
        <p class="muted small">
          {#if b.lastSnapshot}{b.snapshotCount} snapshot{b.snapshotCount === 1 ? '' : 's'}{b.lastSnapshot.sizeBytes != null ? `, ${bytes(b.lastSnapshot.sizeBytes)}` : ''}{b.checkedAt ? ', ' : ''}{/if}{#if b.checkedAt}{b.lastSnapshot ? 'checked' : 'Checked'} {ago(b.checkedAt)}{/if}
        </p>
        <details class="where">
          <summary>{b.job?.sources?.length ? 'Where it goes' : 'Where it goes and what it covers'}</summary>
          <dl>
            <dt>Goes to</dt><dd class="path">{b.repository}</dd>
            {#if b.lastSnapshot?.host}<dt>Newest from</dt><dd>{b.lastSnapshot.host}</dd>{/if}
            <!-- A backup diskyard runs lists its places below, with its schedule. -->
            {#if b.lastSnapshot?.paths?.length && !b.job?.sources?.length}
              <dt>Covers</dt><dd><ul>{#each b.lastSnapshot.paths as path (path)}<li class="path">{path}</li>{/each}</ul></dd>
            {/if}
          </dl>
        </details>
        {#if b.job}<BackupJob name={b.name} job={b.job} changed={load} />{/if}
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
    <p class="muted small footnote">“Not known”: Borg and Proxmox Backup Server do not list the folders they hold.</p>
  {/if}
{/if}
