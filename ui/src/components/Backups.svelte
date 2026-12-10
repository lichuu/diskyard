<script lang="ts">
  import { onMount } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { canChange, confirm, fail, toast, onLive, ui } from '../lib/store.svelte';
  import { ago, bytes } from '../lib/format';
  import type { BackupSetting, BackupSettings, BackupsView, BackupStatus } from '../lib/types';
  import BackupFiles from './BackupFiles.svelte';
  import BackupForm from './BackupForm.svelte';
  import BackupJob from './BackupJob.svelte';
  import Mirrors from './Mirrors.svelte';
  import Replications from './Replications.svelte';

  let view = $state<BackupsView | null>(null);
  let asked = $state(false);
  // Backups set on the page, for an admin: what the forms edit.
  const admin = canChange();
  let settings = $state<BackupSettings | null>(null);
  let settingsError = $state('');

  async function load() {
    try {
      view = await api<BackupsView>('GET', 'backups');
    } catch (err) {
      fail(err);
    }
    if (!admin) return;
    try {
      settings = await api<BackupSettings>('GET', 'settings/backups');
      settingsError = '';
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else settingsError = a.message;
    }
  }
  onMount(() => {
    load();
    return onLive('backups', load);
  });

  // A check runs in the background on the server; look again until it is done.
  // A running job is watched the same way.
  $effect(() => {
    if (!view?.checking && !view?.backups?.some((b) => b.job?.running || b.summary === 'Not checked yet.')) return;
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

  let checking = $state<Record<string, boolean>>({});
  async function checkOne(name: string) {
    checking[name] = true;
    try {
      await api('POST', `backups/${encodeURIComponent(name)}/check`);
      toast(`Checking ${name}`);
      await load();
    } catch (err) {
      fail(err);
    }
    checking[name] = false;
  }

  // ---- adding, changing and deleting ----

  let form = $state<{ editing: BackupSetting | null; runs: boolean } | null>(null);
  // The backup whose files are being browsed to get some back.
  let gettingBack = $state<string | null>(null);
  let choosing = $state(false);
  const pageEntry = (name: string) => settings?.backups?.find((x) => x.name === name && !x.shadowed) ?? null;

  function add(runs: boolean) {
    choosing = false;
    form = { editing: null, runs };
  }
  // Adding a cloud mirror opens its form in the Mirrors section.
  let addingMirror = $state(false);
  function addMirror() {
    choosing = false;
    addingMirror = true;
  }
  // Replication is set up in its own form, in the section below.
  let replicating = $state(false);
  const canReplicate = $derived(!!ui.session?.features?.replication);
  function replicate() {
    choosing = false;
    replicating = true;
  }

  async function remove(x: BackupSetting) {
    const ok = await confirm(
      `Delete ${x.name}?`,
      x.job
        ? 'diskyard stops running it and deletes its password and keys from this server. The repository and its snapshots are not touched; the run history is kept aside on the server.'
        : 'diskyard stops watching it and deletes its password and keys from this server. The repository and its snapshots are not touched.',
      'Delete',
    );
    if (!ok) return;
    try {
      await api('DELETE', `settings/backups/${encodeURIComponent(x.name)}`);
      toast(`Deleted ${x.name}`);
    } catch (err) {
      fail(err);
    }
    load();
  }

  const kinds: Record<string, string> = { restic: 'restic', borg: 'Borg', pbs: 'Proxmox Backup Server', kopia: 'Kopia' };
  const words: Record<string, string> = { ok: 'Up to date', stale: 'Out of date', failed: 'Could not be read', never: 'No backups yet', unknown: 'Not checked' };
  const tone: Record<string, string> = { ok: 'healthy', stale: 'degraded', failed: 'failed', never: 'degraded', unknown: 'unknown' };

  const backups = $derived(view?.backups ?? []);
  const shares = $derived(view?.shares ?? []);
  const shadowed = $derived((settings?.backups ?? []).filter((x) => x.shadowed));
  const full = $derived(!!settings && backups.length >= settings.max);
  const setHere = (b: BackupStatus) => b.source === 'page';
</script>

{#snippet chooser()}
  <div class="choices addchoice" role="group" aria-label="Add a backup">
    <div class="choice">
      <button class="btn" type="button" onclick={() => add(true)} aria-describedby="add-runs">diskyard runs it</button>
      <small id="add-runs">restic, on a schedule, from folders on this server. diskyard forgets old snapshots and tests the repository.</small>
    </div>
    <div class="choice">
      <button class="btn" type="button" onclick={() => add(false)} aria-describedby="add-watches">Something else runs it, diskyard watches</button>
      <small id="add-watches">restic, Borg, Kopia or Proxmox Backup Server. diskyard reads the repository and says when it falls behind.</small>
    </div>
    <div class="choice">
      <button class="btn" type="button" onclick={addMirror} aria-describedby="add-mirror">Mirror a folder to cloud storage</button>
      <small id="add-mirror">A copy of one folder at B2, S3 or any rclone remote, kept up to date. Not a backup: it keeps no history.</small>
    </div>
    {#if canReplicate}
      <div class="choice">
        <button class="btn" type="button" onclick={replicate} aria-describedby="add-replicates">Replicate a share’s snapshots to another server</button>
        <small id="add-replicates">ZFS or Btrfs, to another server or pool. The copy keeps the share’s snapshots, and each run sends only what changed.</small>
      </div>
    {/if}
  </div>
{/snippet}

<div class="heading">
  <div>
    <h1>Backups</h1>
    <p>When each backup last ran and which shares it covers.</p>
  </div>
  <div class="spacer"></div>
  {#if backups.length}
    <button class="btn" type="button" disabled={asked || view?.checking} onclick={check}>{view?.checking ? 'Checking…' : 'Check again'}</button>
    {#if admin && settings && !full}<button class="btn primary" type="button" onclick={() => (choosing = !choosing)} aria-expanded={choosing}>Add a backup</button>{/if}
  {/if}
</div>

{#if settingsError}
  <div class="notice"><strong>The backups set on this page could not be read.</strong><span>{settingsError}</span></div>
{/if}
{#each shadowed as x (x.name)}
  <div class="notice">
    <strong>{x.name}, set on this page, is not in use: the config file has a backup with the same name.</strong>
    <span>The config file’s {x.name} is the one shown and run. Delete this one, or, to keep it instead, remove {x.name} from the config file and restart diskyard.</span>
    <div><button class="btn danger" type="button" onclick={() => remove(x)} aria-label={`Delete ${x.name} set on this page`}>Delete</button></div>
  </div>
{/each}

{#if !view}
  <p class="muted">Reading the backups…</p>
{:else if backups.length === 0}
  <div class="empty">
    {#if admin && settings}
      <h2>Add a backup</h2>
      <p class="muted">Who runs it? <a href="#/help/backups">Help</a></p>
      {@render chooser()}
    {:else}
      <h2>No backups are set up to watch</h2>
      <p class="muted">restic, Borg, Kopia and Proxmox Backup Server backups show here once an admin adds one, or once a <span class="path">backups</span> list is in the config file. <a href="#/help/backups/watching-backups">Help has an example.</a></p>
    {/if}
  </div>
  <Mirrors bind:adding={addingMirror} roots={settings?.shareRoots ?? []} />
  {#if canReplicate}<Replications bind:adding={replicating} />{/if}
{:else}
  {#if choosing}{@render chooser()}{/if}
  {#each view.problems ?? [] as p (p.key)}
    <div class="notice"><strong>{p.message}</strong></div>
  {/each}
  {#if (view.problems ?? []).length === 0 && !view.checking}
    <p class="allwell">Every backup is up to date.</p>
  {/if}

  <div class="pools">
    {#each backups as b (b.name)}
      {@const mine = admin && setHere(b) ? pageEntry(b.name) : null}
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
        <div class="acts backupacts">
          <button class="btn" type="button" disabled={checking[b.name] || view.checking} onclick={() => checkOne(b.name)} aria-label={`Check now: ${b.name}`}>Check now</button>
          {#if admin && b.kind === 'restic'}
            <button class="btn" type="button" onclick={() => (gettingBack = b.name)} aria-label={`Get files back from ${b.name}`}>Get files back</button>
          {/if}
          {#if mine}
            <button class="btn" type="button" onclick={() => (form = { editing: mine, runs: !!mine.job })} aria-label={`Edit ${b.name}`}>Edit</button>
            <button class="btn danger" type="button" onclick={() => remove(mine)} aria-label={`Delete ${b.name}`}>Delete</button>
          {/if}
        </div>
        {#if admin && b.kind !== 'restic'}
          <p class="muted small bfiles-other">diskyard gets files back from restic backups only. <a href="#/help/backups/by-hand-for-other-tools">How to get files back from {kinds[b.kind] ?? b.kind}</a></p>
        {/if}
        <details class="where">
          <summary>{b.job?.sources?.length ? 'Where it goes' : 'Where it goes and what it covers'}</summary>
          <dl>
            <dt>Goes to</dt><dd class="path">{b.repository}</dd>
            {#if b.lastSnapshot?.host}<dt>Newest from</dt><dd>{b.lastSnapshot.host}</dd>{/if}
            <!-- A backup diskyard runs lists its places below, with its schedule. -->
            {#if b.lastSnapshot?.paths?.length && !b.job?.sources?.length}
              <dt>Covers</dt><dd><ul>{#each b.lastSnapshot.paths as path (path)}<li class="path">{path}</li>{/each}</ul></dd>
            {/if}
            {#if admin}
              <dt>Set</dt><dd>{setHere(b) ? 'On this page' : 'In the config file. To change it here, remove it from the config file, restart diskyard, then add it on this page.'}</dd>
            {/if}
          </dl>
        </details>
        {#if b.job}<BackupJob name={b.name} job={b.job} changed={load} />{/if}
      </section>
    {/each}
  </div>
  {#if admin && full}
    <p class="muted small footnote">{settings?.max} backups is the most diskyard watches at once.</p>
  {/if}

  <Mirrors bind:adding={addingMirror} roots={settings?.shareRoots ?? []} />
  {#if canReplicate}<Replications bind:adding={replicating} />{/if}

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

{#if gettingBack}
  <BackupFiles backup={gettingBack} roots={settings?.shareRoots ?? []} onclose={() => (gettingBack = null)} />
{/if}

{#if form}
  <BackupForm editing={form.editing} runs={form.runs} roots={settings?.shareRoots ?? []} onclose={() => (form = null)} onsaved={load} />
{/if}
