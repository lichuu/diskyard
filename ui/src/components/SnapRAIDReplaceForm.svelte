<script lang="ts">
  import { memberTone } from '../lib/storageView';
  import {
    STORAGE_FILESYSTEMS,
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
    pairs: SnapRAIDReplacePair[];
    filesystem: StorageFilesystem;
    disabled?: boolean;
    diskLabel: (d: Disk) => string;
  }

  let {
    pool,
    dataMembers,
    availableDisks,
    pairs = $bindable(),
    filesystem = $bindable(),
    disabled = false,
    diskLabel,
  }: Props = $props();

  let assessment = $derived(snapRAIDRecoveryAssessment(pool, pairs));
  let canRecoverTwo = $derived(dataMembers.length >= 2 && assessment.totalParityCount >= 2);
  let pairCount = $derived<1 | 2>(pairs.length >= 2 ? 2 : 1);
  let dataByName = $derived(new Map(dataMembers.map((m) => [m.name, m])));

  function setMode(nextCount: 1 | 2) {
    if (nextCount === pairCount) return;
    if (nextCount === 1) {
      pairs = [pairs[0] ?? { member: dataMembers[0]?.name ?? '', device: '' }];
      return;
    }
    const first = pairs[0] ?? { member: dataMembers[0]?.name ?? '', device: '' };
    const nextMember = dataMembers.find((m) => m.name !== first.member)?.name ?? '';
    pairs = [first, { member: nextMember, device: '' }];
  }

  function updatePair(index: number, patch: Partial<SnapRAIDReplacePair>) {
    pairs = pairs.map((p, i) => (i === index ? { ...p, ...patch } : p));
  }

  function memberOptionLabel(m: StoragePoolMemberLike): string {
    const s = (m.state || '').toLowerCase();
    return s && s !== 'online' ? `${m.name} (${m.state})` : m.name;
  }

  const FS_WORDS: Record<StorageFilesystem, string> = { ext4: 'The safe default', xfs: 'Good for very large files' };
</script>

<div class="stack" style="gap: 12px;">
  {#if dataMembers.length >= 2}
    <div class="choices">
      <label class="choice" class:picked={pairCount === 1}>
        <input type="radio" name="snapraid-replace-count" checked={pairCount === 1} onchange={() => setMode(1)} disabled={disabled} />
        <span class="pick-text"><strong>One disk</strong><span class="muted small">Rebuilt from parity</span></span>
      </label>
      <label class="choice" class:picked={pairCount === 2} class:off={!canRecoverTwo}>
        <input type="radio" name="snapraid-replace-count" checked={pairCount === 2} onchange={() => setMode(2)} disabled={disabled || !canRecoverTwo} />
        <span class="pick-text">
          <strong>Two disks at once</strong>
          <span class="muted small">{canRecoverTwo ? 'Needs two parity disks' : `Needs two parity disks, this has ${assessment.totalParityCount}`}</span>
        </span>
      </label>
    </div>
  {/if}

  {#each assessment.blockers as blocker}
    <div class="notice bad" role="alert" style="margin: 0;">{blocker}</div>
  {/each}

  {#if availableDisks.length < pairCount}
    <div class="notice bad" role="alert" style="margin: 0;">
      Needs {pairCount} blank {pairCount === 1 ? 'disk' : 'disks'}, {availableDisks.length} found. Wipe an unused disk or plug one in.
    </div>
  {/if}

  {#each pairs as pair, idx}
    {@const otherMembers = new Set(pairs.filter((_, i) => i !== idx).map((p) => p.member).filter(Boolean))}
    {@const otherDevices = new Set(pairs.filter((_, i) => i !== idx).map((p) => p.device).filter(Boolean))}
    {@const chosenMember = dataByName.get(pair.member)}
    {@const tone = memberTone(chosenMember?.state)}
    <div class="pair-grid">
      <div class="well">
        <label class="field">
          <span class="label-line">
            Old disk{pairCount === 2 ? ` ${idx + 1}` : ''}
            {#if chosenMember && tone}<span class="badge state {tone}">{chosenMember.state}</span>{/if}
          </span>
          <select
            value={pair.member}
            onchange={(e) => updatePair(idx, { member: (e.currentTarget as HTMLSelectElement).value })}
            disabled={disabled}
            required
          >
            <option value="">Pick a disk…</option>
            {#each dataMembers as m}
              <option value={m.name} disabled={otherMembers.has(m.name)}>{memberOptionLabel(m)}</option>
            {/each}
          </select>
        </label>
      </div>
      <div class="pair-arrow" aria-hidden="true">→</div>
      <div class="well">
        <label class="field">
          New disk{pairCount === 2 ? ` ${idx + 1}` : ''}
          <select
            value={pair.device}
            onchange={(e) => updatePair(idx, { device: (e.currentTarget as HTMLSelectElement).value })}
            disabled={disabled || availableDisks.length === 0}
            required
          >
            <option value="">Pick a blank disk…</option>
            {#each availableDisks as d}
              <option value={d.path} disabled={otherDevices.has(d.path)}>{diskLabel(d)}</option>
            {/each}
          </select>
        </label>
      </div>
    </div>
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
    <span class="field-title">Filesystem for the new {pairCount === 2 ? 'disks' : 'disk'}</span>
    <div class="choices">
      {#each STORAGE_FILESYSTEMS as fs (fs)}
        <label class="choice" class:picked={filesystem === fs}>
          <input type="radio" name="snapraid-fs" value={fs} bind:group={filesystem} disabled={disabled} />
          <span class="pick-text"><strong>{fs}</strong><span class="muted small">{FS_WORDS[fs]}</span></span>
        </label>
      {/each}
    </div>
  </details>
</div>

<style>
  .pick-text { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
  .choice.off { opacity: 0.6; cursor: not-allowed; }
  .label-line { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  .pair-grid {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto minmax(0, 1fr);
    gap: 8px;
    align-items: center;
  }
  .pair-grid select { width: 100%; min-width: 0; }
  .pair-arrow {
    font-size: 18px;
    color: var(--muted);
  }
  .warn-notice {
    border-color: var(--warn);
    color: var(--text);
    background: color-mix(in srgb, var(--warn) 12%, transparent);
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
