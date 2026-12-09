<script lang="ts">
  import { onMount } from 'svelte';
  import { api } from '../lib/api';
  import { fail, onLive } from '../lib/store.svelte';
  import { ago, bytes, runtime } from '../lib/format';
  import type { Disk, Pool, PoolCheck, StorageReport } from '../lib/types';
  import PoolCare from './PoolCare.svelte';

  let report = $state<StorageReport | null>(null);
  let busy = $state(false);

  // quiet: a look for progress, which should not grey the button out.
  async function load(refresh = false, quiet = false) {
    if (!quiet) busy = true;
    try {
      report = await api<StorageReport>('GET', refresh ? 'storage?refresh=1' : 'storage');
    } catch (err) {
      fail(err);
    }
    if (!quiet) busy = false;
  }
  onMount(() => {
    load();
    return onLive('storage', () => load(false, true));
  });

  // While something runs, look again every few seconds for its progress; the
  // server also says when it starts and ends.
  $effect(() => {
    if (!report?.pools.some((p) => p.running)) return;
    const t = setTimeout(() => load(false, true), 4000);
    return () => clearTimeout(t);
  });

  const kinds: Record<string, string> = { zfs: 'ZFS', mdadm: 'Linux RAID', snapraid: 'SnapRAID', mergerfs: 'mergerfs' };
  const checks: Record<string, string> = { scrub: 'scrub', sync: 'sync', check: 'check', rebuild: 'rebuild' };

  function kindOf(d: Disk): string {
    if (d.transport === 'nvme') return 'NVMe';
    if (d.transport === 'usb') return 'USB';
    if (d.rotational === true) return 'Hard disk';
    if (d.rotational === false) return 'SSD';
    return '';
  }

  const healthWord: Record<string, string> = { ok: 'Healthy', failing: 'Failing', asleep: 'Asleep', unknown: 'Not known', unsupported: 'No health report' };

  function lastCheck(c: PoolCheck | null): string {
    if (!c) return '';
    const word = checks[c.kind] ?? c.kind;
    if (c.inProgress) return `A ${word} is running${c.percentDone != null ? `, ${Math.round(c.percentDone)}% done` : ''}.`;
    if (!c.finishedAt) return `No ${word} on record.`;
    return `Last ${word} ${ago(c.finishedAt)}${c.errors ? `, ${c.errors} error${c.errors === 1 ? '' : 's'}` : ', no errors'}.`;
  }

  // The server's sentence for a healthy pool opens with "Healthy: ", which
  // the state beside the name has just said.
  function said(p: Pool): string {
    const m = p.state === 'healthy' ? /^Healthy: (all \d+ .*)$/s.exec(p.summary) : null;
    return m ? 'A' + m[1].slice(1) : p.summary;
  }

  // The maintenance block under the members says how diskyard's own last
  // scrub, check or sync went. When that is the run the pool reports too,
  // saying it twice on one card is noise. A newer run made by something else
  // (the distribution's monthly scrub, say) is still shown.
  function shownBelow(p: Pool): boolean {
    const c = p.lastCheck;
    if (!c || c.inProgress || !c.finishedAt) return false;
    const at = Date.parse(c.finishedAt);
    return (p.operations ?? []).some((o) => {
      const r = o.lastRun;
      return o.name === c.kind && r != null && r.outcome !== 'running' && r.finished != null && Date.parse(r.finished) >= at - 5 * 60_000;
    });
  }

  function errors(m: { readErrors: number | null; writeErrors: number | null; checksumErrors: number | null }): string {
    const parts = [
      m.readErrors ? `${m.readErrors} read` : '',
      m.writeErrors ? `${m.writeErrors} write` : '',
      m.checksumErrors ? `${m.checksumErrors} checksum` : '',
    ].filter(Boolean);
    return parts.length ? `${parts.join(', ')} errors` : '';
  }

  function used(p: Pool): number | null {
    return p.sizeBytes && p.usedBytes != null ? Math.min(100, (p.usedBytes / p.sizeBytes) * 100) : null;
  }

  // Sources that are simply not installed are not news; ones that failed are.
  const failedSources = $derived((report?.sources ?? []).filter((s) => s.error));
</script>

<div class="heading">
  <div>
    <h1>Storage</h1>
    <p>The disks in this server and the pools built on them.</p>
  </div>
  <div class="spacer"></div>
  <button class="btn" type="button" disabled={busy} onclick={() => load(true)}>{busy && report ? 'Checking…' : 'Check again'}</button>
</div>

{#if !report}
  <p class="muted">{busy ? 'Reading the disks…' : 'Storage status could not be read.'}</p>
{:else}
  {#each report.problems as problem (problem)}
    <div class="notice"><strong>{problem}</strong></div>
  {/each}
  {#if report.problems.length === 0}
    <p class="allwell">No problems found{report.checkedAt ? `, checked ${ago(report.checkedAt)}` : ''}.</p>
  {/if}

  {#if report.pools.length}
    <h2 class="section">Pools</h2>
    <div class="pools">
      {#each report.pools as p (p.kind + p.name)}
        <section class="pool" aria-label={`Pool ${p.name}`}>
          <header>
            <h3>{p.name}</h3>
            <span class="tag">{kinds[p.kind] ?? p.kind}</span>
            <span class="state {p.state}">{p.state === 'unknown' ? 'State not known' : p.state[0].toUpperCase() + p.state.slice(1)}</span>
          </header>
          <p>{said(p)}</p>
          {#if used(p) != null}
            <div class="meter" role="img" aria-label={`${Math.round(used(p)!)}% used`}><span style:width={`${used(p)}%`}></span></div>
            <p class="muted small">{bytes(p.usedBytes)} used of {bytes(p.sizeBytes)}{p.freeBytes != null ? `, ${bytes(p.freeBytes)} free` : ''}</p>
          {/if}
          {#if p.lastCheck && !shownBelow(p)}<p class="muted small">{lastCheck(p.lastCheck)}</p>{/if}
          {#if p.mountpoint}<p class="muted small">Mounted at <span class="path">{p.mountpoint}</span></p>{/if}
          {#if p.members.length}
            <ul class="members">
              {#each p.members as m (m.role + m.name)}
                <li>
                  <span class="path">{m.name}</span>
                  <span class="muted small">{m.role}</span>
                  <span class="state {m.state === 'healthy' || m.state === 'spare' ? 'healthy' : m.state === 'unknown' ? 'unknown' : 'degraded'}">{m.state}</span>
                  {#if errors(m)}<span class="small bad">{errors(m)}</span>{/if}
                </li>
              {/each}
            </ul>
          {/if}
          <PoolCare pool={p} changed={() => load(false, true)} />
        </section>
      {/each}
    </div>
  {/if}

  <h2 class="section">Disks</h2>
  {#if report.disks === null}
    <p class="muted">The disks could not be listed.</p>
  {:else if report.disks.length === 0}
    <p class="muted">No disks found.</p>
  {:else}
    <div class="deck disks">
      {#each report.disks as d (d.name)}
        <div class="disk">
          <div>
            <span class="name">{d.model || d.name}</span>
            <span class="path">{d.path}</span>
            {#if d.serial}<span class="note">Serial {d.serial}</span>{/if}
          </div>
          <div>
            <span class="strongish">{bytes(d.sizeBytes)}</span>
            <span class="note">{kindOf(d)}</span>
          </div>
          <div>
            {#if d.health}
              <span class="state {d.health.status === 'ok' ? 'healthy' : d.health.status === 'failing' ? 'failed' : 'unknown'}">{healthWord[d.health.status] ?? d.health.status}</span>
              <span class="note">
                {[
                  d.health.temperatureC != null ? `${d.health.temperatureC} °C` : '',
                  d.health.powerOnHours != null ? `running ${runtime(d.health.powerOnHours)}` : '',
                  d.health.percentageUsed != null ? `${d.health.percentageUsed}% of rated life used` : '',
                  d.health.reallocatedSectors ? `${d.health.reallocatedSectors} reallocated sectors` : '',
                  d.health.pendingSectors ? `${d.health.pendingSectors} pending sectors` : '',
                  d.health.mediaErrors ? `${d.health.mediaErrors} media errors` : '',
                ].filter(Boolean).join(', ')}
                {d.health.status === 'asleep' ? 'Spun down; not woken to check.' : ''}
                {d.health.status === 'unknown' ? d.health.error : ''}
                {d.health.status === 'unsupported' ? d.health.note || 'This disk has no SMART, so it cannot say how it is.' : ''}
              </span>
            {:else}
              <span class="state unknown">Not checked</span>
            {/if}
          </div>
        </div>
      {/each}
    </div>
  {/if}

  {#each failedSources as s (s.name)}
    <p class="muted small footnote">{s.name}: {s.error}</p>
  {/each}
{/if}
