<script lang="ts">
  import { fmtBytes } from '../lib/client';
  import { diskHealth, memberTone } from '../lib/storageView';
  import {
    STORAGE_FILESYSTEMS,
    pickSnapRAIDReplaceDevice,
    pickSnapRAIDReplaceMember,
    resizeSnapRAIDReplacePairs,
    snapRAIDMemberDisk,
    snapRAIDRecoveryAssessment,
    type SnapRAIDReplacePair,
    type StorageFilesystem,
    type StoragePoolLike,
    type StoragePoolMemberLike,
  } from '../lib/storage';
  import type { components } from '../lib/api.gen';

  type Disk = components['schemas']['Disk'];

  interface Props {
    pool: StoragePoolLike;
    dataMembers: readonly StoragePoolMemberLike[];
    availableDisks: readonly Disk[];
    disks: readonly Disk[];
    pairs: SnapRAIDReplacePair[];
    filesystem: StorageFilesystem;
    disabled?: boolean;
  }

  let {
    pool,
    dataMembers,
    availableDisks,
    disks,
    pairs = $bindable(),
    filesystem = $bindable(),
    disabled = false,
  }: Props = $props();

  let assessment = $derived(snapRAIDRecoveryAssessment(pool, pairs));
  let canRecoverTwo = $derived(dataMembers.length >= 2 && assessment.totalParityCount >= 2);
  let pairCount = $derived<1 | 2>(pairs.length >= 2 ? 2 : 1);

  function setMode(count: 1 | 2) {
    if (count !== pairCount) pairs = resizeSnapRAIDReplacePairs(pool, pairs, count);
  }

  function diskLine(d: Disk): string {
    return [fmtBytes(d.sizeBytes), d.name, d.serial].filter(Boolean).join(', ');
  }

  function shortDisk(path: string): string {
    const d = availableDisks.find((x) => x.path === path);
    return d ? `${d.model || d.name} (${d.name})` : '';
  }
</script>

<div class="stack" style="gap: 12px;">
  {#if dataMembers.length >= 2}
    <div class="choices">
      <label class={['choice', { picked: pairCount === 1 }]}>
        <input type="radio" name="snapraid-replace-count" checked={pairCount === 1} onchange={() => setMode(1)} disabled={disabled} />
        <span class="pick-text"><strong>One disk</strong></span>
      </label>
      <label class={['choice', { picked: pairCount === 2, off: !canRecoverTwo }]}>
        <input type="radio" name="snapraid-replace-count" checked={pairCount === 2} onchange={() => setMode(2)} disabled={disabled || !canRecoverTwo} />
        <span class="pick-text">
          <strong>Two disks at once</strong>
          {#if !canRecoverTwo}<span class="muted small">Needs two parity disks, this has {assessment.totalParityCount}</span>{/if}
        </span>
      </label>
    </div>
  {/if}

  {#each assessment.blockers as blocker}
    <div class="notice bad" role="alert" style="margin: 0;">{blocker}</div>
  {/each}

  {#if availableDisks.length > 0 && availableDisks.length < pairCount}
    <div class="notice bad" role="alert" style="margin: 0;">
      Needs {pairCount} blank disks, {availableDisks.length} found. Wipe an unused disk or plug one in.
    </div>
  {/if}

  {#each pairs as pair, idx}
    {const other = $derived(pairs.length === 2 ? pairs[1 - idx] : undefined)}
    {const n = $derived(idx + 1)}
    <svelte:element
      this={pairCount === 2 ? 'fieldset' : 'div'}
      class={pairCount === 2 ? 'well pair' : 'pair'}
      data-pair={n}
    >
      {#if pairCount === 2}
        <legend class="pair-name">
          <span class="pair-num">{n}</span>
          <span class="path">{pair.member || 'Old disk'}</span>
          <span aria-hidden="true">→</span>
          <span class="sr-only">replaced by</span>
          <span>{shortDisk(pair.device) || 'New disk'}</span>
        </legend>
      {/if}
      <div class="pair-grid">
        <div role="radiogroup" aria-labelledby="snapraid-old-{n}">
          <span class="field-title" id="snapraid-old-{n}">Old disk{pairCount === 2 ? ` ${n}` : ''}</span>
          <div class="choices">
            {#each dataMembers as m (m.name)}
              {const tone = $derived(memberTone(m.state))}
              {const d = $derived(snapRAIDMemberDisk(m, disks))}
              {const taken = $derived(other?.member === m.name)}
              <label class={['choice', { picked: pair.member === m.name, off: taken }]}>
                <input
                  type="radio"
                  name="snapraid-old-{n}"
                  value={m.name}
                  checked={pair.member === m.name}
                  onchange={() => (pairs = pickSnapRAIDReplaceMember(pairs, idx, m.name))}
                  disabled={disabled || taken}
                />
                <span class="pick-text">
                  <strong class="path">{m.name}</strong>
                  {#if d}
                    <span class="small">{d.model || d.name}</span>
                    <span class="muted small">{diskLine(d)}</span>
                  {:else if m.path}
                    <span class="muted small path">{m.path}</span>
                  {/if}
                  {#if taken}<span class="muted small">Old disk {2 - idx}</span>{/if}
                </span>
                {#if tone}<span class="badge state {tone}">{m.state}</span>{/if}
              </label>
            {/each}
          </div>
        </div>
        <div class="pair-arrow" aria-hidden="true">→</div>
        <div role="radiogroup" aria-labelledby="snapraid-new-{n}">
          <span class="field-title" id="snapraid-new-{n}">New disk{pairCount === 2 ? ` ${n}` : ''}</span>
          {#if availableDisks.length === 0}
            <div class="notice bad" style="margin: 0;">No blank disks. Wipe an unused disk or plug one in.</div>
          {:else}
            <div class="choices">
              {#each availableDisks as d (d.path)}
                {const h = $derived(diskHealth(d))}
                {const taken = $derived(other?.device === d.path)}
                <label class={['choice', { picked: pair.device === d.path, off: taken }]}>
                  <input
                    type="radio"
                    name="snapraid-new-{n}"
                    value={d.path}
                    checked={pair.device === d.path}
                    onchange={() => (pairs = pickSnapRAIDReplaceDevice(pairs, idx, d.path))}
                    disabled={disabled || taken}
                  />
                  <span class="pick-text">
                    <strong>{d.model || d.name}</strong>
                    <span class="muted small">{diskLine(d)}</span>
                    {#if taken}<span class="muted small">{other?.member ? `Replaces ${other.member}` : `New disk ${2 - idx}`}</span>{/if}
                  </span>
                  {#if h.tone !== 'on'}<span class="badge state {h.tone}">{h.label}</span>{/if}
                </label>
              {/each}
            </div>
          {/if}
        </div>
      </div>
    </svelte:element>
  {/each}

  {#if assessment.warnings.length > 0}
    <div class="stack" style="gap: 6px;" role="status">
      {#each assessment.warnings as warning}
        <div class="notice warn-notice" style="margin: 0;">{warning}</div>
      {/each}
    </div>
  {/if}

  <details class="reveal">
    <summary>More options</summary>
    <span class="field-title" id="snapraid-fs-title">Filesystem</span>
    <div class="segmented" role="radiogroup" aria-labelledby="snapraid-fs-title">
      {#each STORAGE_FILESYSTEMS as fs (fs)}
        <label class={{ picked: filesystem === fs }}>
          <input type="radio" name="snapraid-fs" value={fs} bind:group={filesystem} disabled={disabled} />
          {fs}
        </label>
      {/each}
    </div>
  </details>
</div>

<style>
  .pick-text { display: flex; flex-direction: column; gap: 2px; min-width: 0; flex: 1 1 auto; overflow-wrap: anywhere; }
  .choice .badge { flex: none; align-self: center; }
  .choice.off { opacity: 0.55; cursor: not-allowed; }
  fieldset.pair { margin: 0; gap: 10px; }
  .pair-name {
    display: flex;
    gap: 8px;
    align-items: center;
    flex-wrap: wrap;
    padding: 0;
    float: left;
    width: 100%;
    font-weight: 600;
    overflow-wrap: anywhere;
  }
  .pair-num {
    display: inline-grid;
    place-items: center;
    width: 22px;
    height: 22px;
    border-radius: 50%;
    background: var(--accent-bg);
    color: var(--accent);
    font-size: 12px;
  }
  .pair-grid {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto minmax(0, 1fr);
    gap: 10px;
    align-items: start;
    clear: both;
  }
  .pair-grid .choices { grid-template-columns: minmax(0, 1fr); }
  .pair-arrow {
    align-self: center;
    font-size: 18px;
    color: var(--muted);
  }
  .warn-notice {
    border-color: var(--warn);
    color: var(--text);
    background: color-mix(in srgb, var(--warn) 12%, transparent);
  }
  .sr-only {
    position: absolute;
    width: 1px;
    height: 1px;
    overflow: hidden;
    clip: rect(0 0 0 0);
    white-space: nowrap;
  }
  @media (max-width: 720px) {
    .pair-grid {
      grid-template-columns: minmax(0, 1fr);
    }
    .pair-arrow {
      justify-self: center;
      transform: rotate(90deg);
    }
  }
</style>
