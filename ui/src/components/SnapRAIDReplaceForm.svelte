<script lang="ts">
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
    const pathPart = m.path ? ` (${m.path})` : '';
    const statePart = m.state ? ` [${m.state}]` : '';
    return `${m.name}${pathPart}${statePart}`;
  }

  function memberBadgeClass(state?: string): string {
    const s = (state || '').toLowerCase();
    if (s === 'faulted' || s === 'offline' || s === 'unavail' || s === 'removed') return 'bad';
    if (s === 'degraded') return 'warn';
    if (s === 'online') return 'ok';
    return '';
  }
</script>

<div class="stack" style="gap: 12px;">
  {#if dataMembers.length >= 2}
    <div class="stack" style="gap: 6px;">
      <span class="muted" style="font-size: 12.5px; font-weight: 600;">1. Recovery Scope</span>
      <div class="grid-2">
        <label class="mode-row {pairCount === 1 ? 'selected' : ''}">
          <input
            type="radio"
            name="snapraid-replace-count"
            checked={pairCount === 1}
            onchange={() => setMode(1)}
            disabled={disabled}
          />
          <div>
            <strong>Replace 1 data disk</strong>
            <div class="muted" style="font-size: 12px;">
              Single-disk rebuild using parity ({assessment.totalParityCount} parity disk{assessment.totalParityCount === 1 ? '' : 's'} configured).
            </div>
          </div>
        </label>
        <label class="mode-row {pairCount === 2 ? 'selected' : ''} {!canRecoverTwo ? 'disabled-mode' : ''}">
          <input
            type="radio"
            name="snapraid-replace-count"
            checked={pairCount === 2}
            onchange={() => setMode(2)}
            disabled={disabled || !canRecoverTwo}
          />
          <div>
            <strong>Replace 2 data disks at once</strong>
            <div class="muted" style="font-size: 12px;">
              {#if canRecoverTwo}
                Dual-disk recovery using {assessment.totalParityCount} parity disks. Each failed disk is explicitly paired to a blank replacement disk.
              {:else}
                Requires at least 2 parity disks (this array has {assessment.totalParityCount}).
              {/if}
            </div>
          </div>
        </label>
      </div>
    </div>
  {/if}

  {#each assessment.blockers as blocker}
    <div class="notice bad" role="alert" style="margin: 0;">{blocker}</div>
  {/each}

  {#if availableDisks.length < pairCount}
    <div class="notice bad" role="alert" style="margin: 0;">
      Need {pairCount} blank physical disk{pairCount === 1 ? '' : 's'} for {pairCount}-disk recovery
      ({availableDisks.length} available). Attach or wipe unused disk{pairCount === 1 ? '' : 's'} first.
    </div>
  {/if}

  <div class="stack" style="gap: 8px;">
    <span class="muted" style="font-size: 12.5px; font-weight: 600;">
      {dataMembers.length >= 2 ? '2.' : '1.'} Choose replacement disks
    </span>

    {#each pairs as pair, idx}
      {@const otherMembers = new Set(pairs.filter((_, i) => i !== idx).map((p) => p.member).filter(Boolean))}
      {@const otherDevices = new Set(pairs.filter((_, i) => i !== idx).map((p) => p.device).filter(Boolean))}
      {@const chosenMember = dataByName.get(pair.member)}
      <div class="pair-card stack">
        <div class="between">
          <strong style="font-size: 13px;">
            {pairCount === 2 ? `Replacement Pair ${idx + 1}` : 'Replacement Pair'}
          </strong>
          {#if chosenMember}
            <span class="badge {memberBadgeClass(chosenMember.state)}">
              {chosenMember.name}: {chosenMember.state || 'unknown'}
            </span>
          {/if}
        </div>
        <div class="pair-grid">
          <label class="field">
            SnapRAID Data Disk {pairCount === 2 ? idx + 1 : ''}
            <select
              value={pair.member}
              onchange={(e) => updatePair(idx, { member: (e.currentTarget as HTMLSelectElement).value })}
              disabled={disabled}
              required
            >
              <option value="">Select data disk…</option>
              {#each dataMembers as m}
                <option value={m.name} disabled={otherMembers.has(m.name)}>
                  {memberOptionLabel(m)}{otherMembers.has(m.name) ? ' — paired above' : ''}
                </option>
              {/each}
            </select>
          </label>
          <div class="pair-arrow" aria-hidden="true">←</div>
          <label class="field">
            Blank disk {pairCount === 2 ? idx + 1 : ''}
            <select
              value={pair.device}
              onchange={(e) => updatePair(idx, { device: (e.currentTarget as HTMLSelectElement).value })}
              disabled={disabled || availableDisks.length === 0}
              required
            >
              <option value="">Select blank physical disk…</option>
              {#each availableDisks as d}
                <option value={d.path} disabled={otherDevices.has(d.path)}>
                  {diskLabel(d)}{otherDevices.has(d.path) ? ' — paired above' : ''}
                </option>
              {/each}
            </select>
          </label>
        </div>
      </div>
    {/each}
  </div>

  {#if pairs.some((p) => p.member || p.device)}
    <div class="pair-summary">
      <div class="muted" style="font-size: 12px; font-weight: 600; margin-bottom: 4px;">
        Recovery plan
      </div>
      <ul class="pair-summary-list">
        {#each pairs as pair, idx}
          {@const m = dataByName.get(pair.member)}
          <li>
            <strong>{pair.member || `(pick data disk ${idx + 1})`}</strong>
            {#if m?.path}<code class="muted">{m.path}</code>{/if}
            <span>←</span>
            <code>{pair.device || `(pick blank disk ${idx + 1})`}</code>
          </li>
        {/each}
      </ul>
    </div>
  {/if}

  <label class="field" style="max-width: 260px;">
    Filesystem for Replacement Disk{pairCount === 2 ? 's' : ''}
    <select bind:value={filesystem} disabled={disabled}>
      {#each STORAGE_FILESYSTEMS as fs}
        <option value={fs}>{fs}</option>
      {/each}
    </select>
  </label>

  {#if assessment.warnings.length > 0}
    <div class="stack" style="gap: 6px;" role="status">
      {#each assessment.warnings as warning}
        <div class="notice warn-notice" style="margin: 0;">{warning}</div>
      {/each}
    </div>
  {/if}
</div>

<style>
  .mode-row {
    display: flex;
    align-items: flex-start;
    gap: 8px;
    padding: 9px 10px;
    border: 1px solid var(--border);
    border-radius: 8px;
    background: var(--bg);
    cursor: pointer;
    font-size: 13px;
  }
  .mode-row.selected {
    border-color: var(--accent);
    background: color-mix(in srgb, var(--accent) 8%, var(--bg));
  }
  .mode-row.disabled-mode {
    opacity: 0.6;
    cursor: not-allowed;
  }
  .pair-card {
    gap: 8px;
    padding: 10px 12px;
    border: 1px solid var(--border);
    border-radius: 8px;
    background: var(--bg);
  }
  .pair-grid {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto minmax(0, 1fr);
    gap: 10px;
    align-items: end;
  }
  .pair-arrow {
    padding-bottom: 9px;
    font-size: 16px;
    color: var(--muted);
    font-weight: 700;
  }
  .pair-summary {
    padding: 8px 10px;
    border: 1px solid var(--border);
    border-radius: 8px;
    background: var(--bg);
    font-size: 12.5px;
  }
  .pair-summary-list {
    margin: 0;
    padding-left: 18px;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .warn-notice {
    border-color: var(--warn);
    color: var(--text);
    background: color-mix(in srgb, var(--warn) 12%, transparent);
  }
  @media (max-width: 720px) {
    .pair-grid {
      grid-template-columns: 1fr;
    }
    .pair-arrow {
      display: none;
    }
  }
</style>
