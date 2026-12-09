<script lang="ts">
  // What a share's folder is on disk (a plain folder, a ZFS dataset, a Btrfs
  // subvolume), how full it is, its size limit and its snapshots.
  import { api, asApiError } from '../lib/api';
  import { ago, bytes, snapshotRhythm, until } from '../lib/format';
  import { canChange, fail, toast } from '../lib/store.svelte';
  import type { Volume } from '../lib/types';
  import ShareSnapshots from './ShareSnapshots.svelte';

  let { share, volume, onchange }: { share: string; volume: Volume; onchange: (v: Volume) => void } = $props();

  const kinds: Record<string, string> = { dataset: 'ZFS dataset', subvolume: 'Btrfs subvolume' };
  const fsNames: Record<string, string> = { zfs: 'ZFS', btrfs: 'Btrfs' };
  const poolNames: Record<string, string> = { zfs: 'ZFS pool', mdadm: 'Linux RAID array', snapraid: 'SnapRAID array', mergerfs: 'mergerfs pool', btrfs: 'Btrfs filesystem', lvm: 'LVM volume group' };
  // The pool the folder is on, where the dataset's name does not say it already.
  const inPool = $derived(volume.pool && volume.kind !== 'dataset' ? ` in ${poolNames[volume.pool.kind] ?? volume.pool.kind} ${volume.pool.name}` : '');
  const snaps = $derived(volume.snapshots);
  const full = $derived(volume.limitBytes && volume.usedBytes != null ? Math.min(100, (volume.usedBytes / volume.limitBytes) * 100) : null);
  const trouble = $derived(
    [snaps.startError, snaps.listError, snaps.lastRun && !['ok', 'running'].includes(snaps.lastRun.outcome) ? snaps.lastRun.result : ''].filter(Boolean),
  );

  // Limits are typed in gigabytes, the unit sizes are shown in everywhere else.
  const GB = 1e9;
  let editing = $state(false);
  let gb = $state('');
  let busy = $state(false);
  let error = $state('');
  let showing = $state(false);

  function edit() {
    gb = volume.limitBytes ? String(Math.round((volume.limitBytes / GB) * 10) / 10) : '';
    error = '';
    editing = true;
  }

  async function setLimit(limitBytes: number | null) {
    busy = true;
    error = '';
    try {
      onchange(await api<Volume>('PUT', `shares/${encodeURIComponent(share)}/limit`, { limitBytes }));
      editing = false;
      toast(limitBytes == null ? `Removed the size limit of ${share}` : `${share} is limited to ${bytes(limitBytes)}`);
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else error = a.message;
    }
    busy = false;
  }

  function save() {
    const n = Number(gb);
    if (!gb.trim() || !Number.isFinite(n) || n <= 0) error = 'Type a size in gigabytes, such as 500.';
    else setLimit(Math.round(n * GB));
  }
</script>

{#if volume.error}
  <p class="small bad">{volume.error}</p>
{:else if volume.kind === 'directory'}
  <details class="volume-plain">
    <summary>A plain folder{inPool || (fsNames[volume.filesystem] ? ` on ${fsNames[volume.filesystem]}` : '')}, with no size limit or snapshots of its own</summary>
    <p class="small muted">{snaps.reason || volume.limitReason}</p>
  </details>
{:else}
  <div class="volume">
    <div class="vrow">
      <div class="vmain">
        <span class="small muted">{kinds[volume.kind]}{#if volume.dataset}{' '}<span class="path">{volume.dataset}</span>{/if}{inPool}</span>
        {#if editing}
          <!-- Not a form: this sits inside the share's own form, and Enter here must not save the share. -->
          <div class="limit" role="group" aria-label="Size limit">
            <label class="unit"><input type="text" inputmode="decimal" aria-label="Size limit in GB" bind:value={gb} autocomplete="off"
              onkeydown={(e) => { if (e.key === 'Enter') { e.preventDefault(); save(); } }} /><span>GB</span></label>
            <button class="btn" type="button" disabled={busy} onclick={save}>Save limit</button>
            {#if volume.limitBytes}<button class="btn" type="button" disabled={busy} onclick={() => setLimit(null)}>Remove limit</button>{/if}
            <button class="btn quiet" type="button" onclick={() => (editing = false)}>Cancel</button>
          </div>
          {#if error}<span class="small bad" role="alert">{error}</span>{/if}
          <span class="small muted">Covers the files and their snapshots. Applies now, without saving the share.</span>
        {:else}
          {#if volume.usedBytes != null || volume.limitBytes}
            <b>{volume.usedBytes != null ? `${bytes(volume.usedBytes)} used${volume.limitBytes ? ` of ${bytes(volume.limitBytes)}` : ''}` : `Limited to ${bytes(volume.limitBytes)}`}</b>
          {/if}
          {#if full != null}<span class="meter" role="img" aria-label={`${Math.round(full)}% of the limit used`}><span style:width={`${full}%`}></span></span>{/if}
          {#if volume.snapshotsBytes}<span class="small muted">{bytes(volume.snapshotsBytes)} of it in snapshots</span>{/if}
          {#if !volume.canSetLimit && volume.limitReason}
            <details><summary>No size limit can be set</summary><p class="small muted">{volume.limitReason}</p></details>
          {/if}
        {/if}
      </div>
      {#if volume.canSetLimit && canChange() && !editing}
        <button class="btn" type="button" onclick={edit}>{volume.limitBytes ? 'Change limit' : 'Set a limit'}</button>
      {/if}
    </div>

    <div class="vrow">
      <div class="vmain">
        {#if snaps.canSnapshot}
          <b>{snaps.count === 0 ? 'No snapshots yet' : snaps.count === 1 ? '1 snapshot' : `${snaps.count} snapshots`}</b>
          <span class="small muted">{[
            snaps.running ? 'Taking one now' : snaps.newest ? `Newest ${ago(snaps.newest)}` : '',
            snaps.schedule ? `${snapshotRhythm(snaps.schedule.keep).toLowerCase()}${snaps.nextRun ? `, next ${until(snaps.nextRun)}` : ''}` : 'none on a schedule',
          ].filter(Boolean).join(', ').replace(/^./, (c) => c.toUpperCase())}</span>
          {#each trouble as t (t)}<span class="small bad">{t}</span>{/each}
        {:else}
          <details><summary>No snapshots can be taken</summary><p class="small muted">{snaps.reason}</p></details>
        {/if}
      </div>
      {#if snaps.canSnapshot}<button class="btn" type="button" onclick={() => (showing = true)}>See snapshots</button>{/if}
    </div>
  </div>
{/if}

{#if showing}<ShareSnapshots {share} onclose={() => (showing = false)} {onchange} />{/if}
