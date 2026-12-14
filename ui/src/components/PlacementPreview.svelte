<script lang="ts">
  import { api, apiErr, fmtBytes } from '../lib/client';
  import type { components } from '../lib/api.gen';

  const mib = 1024 ** 2;
  let open = $state(false);
  let clientPath = $state('');
  let primary = $state('');
  let secondary = $state('');
  let primaryReserve = $state(16);
  let secondaryReserve = $state(16);
  let recoveryTarget = $state(32);
  let direction = $state<'off' | 'to_secondary' | 'to_primary'>('off');
  let preview = $state<components['schemas']['PlacementPreview'] | null>(null);
  let error = $state('');
  let busy = $state(false);

  function tier(paths: string, reserve: number) {
    return { directories: paths.split('\n').map(p => p.trim()).filter(Boolean), reserveBytes: reserve * mib };
  }

  function clear() {
    preview = null;
    error = '';
  }

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    if (busy) return;
    clear();
    busy = true;
    try {
      const proposed = {
        clientPath: clientPath.trim(), direction,
        primary: tier(primary, primaryReserve),
        ...(secondary.trim() && { secondary: tier(secondary, secondaryReserve) }),
        ...(direction === 'to_primary' && { recoveryTargetBytes: recoveryTarget * mib }),
      };
      const res = await api.POST('/api/v1/storage/plan', {
        body: { kind: 'placement', action: 'preview', placement: { proposed } },
      });
      if (res.error) error = apiErr(res.error);
      else if (res.data?.placement) preview = res.data.placement;
      else error = 'No preview returned.';
    } catch (err) {
      error = err instanceof Error ? err.message : 'Scan failed.';
    } finally {
      busy = false;
    }
  }
</script>

<div class="card stack">
  <div class="between">
    <h2>Folder placement</h2>
    <button class="btn sm" disabled={busy} aria-expanded={open} onclick={() => { open = !open; clear(); }}>
      {open ? 'Close' : 'Preview placement'}
    </button>
  </div>
  {#if open}
    <div class="muted">Enter one mounted directory per line. This preview changes no files or settings.</div>
    <form class="stack" onsubmit={submit} oninput={clear} onchange={clear}>
      <fieldset class="stack" disabled={busy}>
        <label class="field">Client path<input bind:value={clientPath} placeholder="/srv/imports" required /></label>
        <label class="field">Move finished files
          <select bind:value={direction}>
            <option value="off">Off</option>
            <option value="to_secondary">Primary to secondary</option>
            <option value="to_primary">Secondary to primary</option>
          </select>
        </label>
        <label class="field">Primary directories<textarea rows="2" bind:value={primary} placeholder="/mnt/fast/imports" required></textarea></label>
        <label class="field">Primary reserve (MiB)<input type="number" bind:value={primaryReserve} min="0" required /></label>
        {#if direction === 'to_primary'}
          <label class="field">Primary recovery target (MiB)<input type="number" bind:value={recoveryTarget} min={primaryReserve + 1} required /></label>
        {/if}
        <label class="field">Secondary directories{direction === 'off' ? ' (optional)' : ''}
          <textarea rows="2" bind:value={secondary} placeholder="/mnt/archive/imports" required={direction !== 'off'}></textarea>
        </label>
        {#if secondary.trim()}
          <label class="field">Secondary reserve (MiB)<input type="number" bind:value={secondaryReserve} min="0" required /></label>
        {/if}
        <button class="btn primary" type="submit">{busy ? 'Scanning…' : 'Run preview'}</button>
      </fieldset>
    </form>
    {#if error}<div class="notice bad" role="alert">{error}</div>{/if}
    {#if preview}
      {#if !preview.complete || preview.blockers?.length}
        <div class="notice bad" role="alert">{preview.complete ? 'Placement blocked.' : 'Scan incomplete. Placement blocked.'}</div>
      {:else}
        <div class="notice" role="status">Next new file goes to {preview.nextWrite}. Files may exist on only one device.</div>
      {/if}
      <div>{preview.eligibleFiles} potentially eligible files · {fmtBytes(preview.eligibleBytes)} · {preview.emptyDirectories} empty directories</div>
      {#each preview.branches ?? [] as b}
        <div class="branch"><strong>{b.tier} · {b.directory}</strong> · {fmtBytes(b.freeBytes)} free
          <div>{b.files} file names · {fmtBytes(b.logicalBytes)} logical size</div>
          <div class="muted">{b.identity} · Redundancy {b.redundancy}</div>
        </div>
      {/each}
      {#each [preview.blockers, preview.skipped] as list, i}
        {#if list?.length}
          <strong>{i === 0 ? 'Blockers' : 'Skipped'}</strong>
          {#each list as finding}
            <div class="branch">{finding.code === 'demo_no_filesystem' ? 'Demo mode cannot scan real directories.' : finding.code.replaceAll('_', ' ')} × {finding.count}
              <div class="muted">{finding.examples?.join(', ')}</div>
            </div>
          {/each}
        {/if}
      {/each}
    {/if}
  {/if}
</div>

<style>
  h2, fieldset { margin: 0; }
  fieldset { border: 0; padding: 0; min-width: 0; }
  .branch { overflow-wrap: anywhere; }
</style>
