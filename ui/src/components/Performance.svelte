<script lang="ts">
  import { onMount } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { bytes } from '../lib/format';
  import {
    durationText, find, niceMax, percentOf, pointTime, sinceText, timeText, valueText,
    type HistoryView, type RangeName, type Series,
  } from '../lib/perf';
  import PerfChart, { type Line, type Row } from './PerfChart.svelte';
  import PerfSpark from './PerfSpark.svelte';

  const ranges: { id: RangeName; label: string; every: number }[] = [
    { id: 'hour', label: 'Hour', every: 10_000 },
    { id: 'day', label: 'Day', every: 60_000 },
    { id: 'month', label: 'Month', every: 300_000 },
    { id: 'year', label: 'Year', every: 900_000 },
  ];

  let range = $state<RangeName>('hour');
  let view = $state<HistoryView | null>(null);
  let error = $state('');
  let loading = $state(false);
  let cursor = $state<number | null>(null);
  let asked = 0;

  // The server samples every 10 seconds, so the page reads again at the
  // pace the range moves on (every 10 s for the hour, every 15 min for the
  // year) while it is shown and visible. Each read replaces the numbers in
  // place; the charts keep their size and scale.
  async function load() {
    const mine = ++asked;
    const want = range;
    loading = true;
    try {
      const v = await api<HistoryView>('GET', 'history?range=' + want);
      if (mine === asked) {
        view = v;
        error = '';
      }
    } catch (err) {
      if (mine === asked) error = asApiError(err).message;
    }
    if (mine === asked) loading = false;
  }
  $effect(() => {
    const every = ranges.find((r) => r.id === range)!.every;
    cursor = null;
    load();
    const t = setInterval(() => {
      if (document.visibilityState === 'visible') load();
    }, every);
    return () => clearInterval(t);
  });
  onMount(() => {
    const seen = () => {
      if (document.visibilityState === 'visible') load();
    };
    document.addEventListener('visibilitychange', seen);
    return () => document.removeEventListener('visibilitychange', seen);
  });

  const v = $derived(view);
  const shownRange = $derived(v?.range ?? range);
  const at = (i: number) => (v ? timeText(pointTime(v, i), shownRange) : '');
  const val = (s: Series | undefined, i: number) => valueText(s?.mean[i] ?? null, s?.unit ?? '');
  const row = (label: string, slot: 1 | 2 | 3 | null, s: Series | undefined, unit?: string): Row => ({
    label, slot,
    now: valueText(s?.now, unit ?? s?.unit ?? ''),
    average: valueText(s?.average, unit ?? s?.unit ?? ''),
    peak: valueText(s?.max, unit ?? s?.unit ?? ''),
  });
  const said = (i: number, parts: [string, string][]) =>
    parts.every(([, x]) => x === '–') ? `${at(i)}: nothing recorded` : `${at(i)}: ` + parts.map(([w, x]) => `${w} ${x}`).join(', ');

  // Disks: all of them together.
  const dRead = $derived(find(v, 'disk', '', 'read'));
  const dWrite = $derived(find(v, 'disk', '', 'write'));
  // Network: every interface shown, together, and the SMB clients.
  const nIn = $derived(find(v, 'net', '', 'in'));
  const nOut = $derived(find(v, 'net', '', 'out'));
  const smb = $derived(find(v, 'clients', 'smb', 'connected'));
  // Processor and memory.
  const cpu = $derived(find(v, 'system', '', 'cpu'));
  const mem = $derived(find(v, 'system', '', 'memory'));
  const load1 = $derived(find(v, 'system', '', 'load'));
  const memPct = $derived(mem ? percentOf(mem.mean, mem.capacity) : []);
  // Space: the three fullest pools get a line; every pool is listed.
  const pools = $derived((v?.series ?? []).filter((s) => s.group === 'space').sort((a, b) => (b.average ?? 0) / (b.capacity || 1) - (a.average ?? 0) / (a.capacity || 1)));
  const drawn = $derived(pools.slice(0, 3));

  const blank = $derived(v ? Array.from({ length: v.series[0]?.mean.length ?? Math.round((Date.parse(v.end) - Date.parse(v.start)) / 1000 / v.step) }, () => null) : []);
  const or = (s: Series | undefined) => s?.mean ?? blank;

  const pct = (x: number | null | undefined) => valueText(x, '%');
  const poolPct = (s: Series, x: number | null | undefined) => (x == null || !s.capacity ? '–' : pct((x / s.capacity) * 100));

  // Each disk and each interface, by name.
  const disks = $derived([...new Set((v?.series ?? []).filter((s) => s.group === 'disk' && s.subject).map((s) => s.subject))].sort());
  const ifaces = $derived([...new Set((v?.series ?? []).filter((s) => s.group === 'net' && s.subject).map((s) => s.subject))].sort());
  const netMax = $derived(niceMax(Math.max(0, ...(v?.series ?? []).filter((s) => s.group === 'net' && s.subject).flatMap((s) => s.mean.filter((x): x is number => x != null)))));

  const busyMax = $derived(Math.min(100, niceMax(Math.max(0, ...(v?.series ?? []).filter((s) => s.group === 'disk' && s.metric === 'busy').flatMap((s) => s.mean.filter((x): x is number => x != null))))));

  const started = $derived(v?.since ? Date.parse(v.since) : null);
  const late = $derived(v != null && (started == null || started > Date.parse(v.start)));
</script>

{#snippet numbers(rs: Row[])}
  <table class="perf-stats">
    <thead><tr><th scope="col"><span class="sr">What</span></th><th scope="col">Now</th><th scope="col">Average</th><th scope="col">Peak</th></tr></thead>
    <tbody>
      {#each rs as r (r.label)}
        <tr>
          <th scope="row">{#if r.slot}<svg class="perf-key" width="18" height="8" aria-hidden="true"><line class={`perf-line s${r.slot}`} x1="1" x2="17" y1="4" y2="4" /></svg>{/if}{r.label}</th>
          <td>{r.now}</td><td>{r.average}</td><td>{r.peak}</td>
        </tr>
      {/each}
    </tbody>
  </table>
{/snippet}

<div class="heading">
  <div>
    <h1>Performance</h1>
    <p>How hard this server has been working, and how full it is getting.</p>
  </div>
</div>

<div class="perf-ranges" role="group" aria-label="Show the last">
  {#each ranges as r (r.id)}
    <button class="btn" type="button" aria-pressed={range === r.id} onclick={() => (range = r.id)}>{r.label}</button>
  {/each}
</div>

{#if error}
  <div class="notice"><strong>{error}</strong></div>
{/if}

{#if !v}
  <p class="muted">{loading ? 'Reading the history…' : ''}</p>
{:else}
  {#if late}
    <p class="perf-since" role="note">
      {#if started == null}
        diskyard has not recorded anything yet. The first numbers appear within a minute.
      {:else}
        diskyard started recording {sinceText(v.since as string, Date.now())} ago, so the charts begin there.
      {/if}
    </p>
  {/if}

  <div class="perf-charts" class:perf-stale={loading && v.range !== range}>
    <PerfChart title="Disks" view={v} unit="B/s" bind:cursor
      lines={[{ label: 'Read', values: or(dRead), slot: 1 }, { label: 'Written', values: or(dWrite), slot: 2 }] as Line[]}
      rows={[row('Read', 1, dRead), row('Written', 2, dWrite)]}
      readout={(i) => said(i, [['read', val(dRead, i)], ['written', val(dWrite, i)]])} />
    <PerfChart title="Network" view={v} unit="B/s" bind:cursor
      lines={[{ label: 'In', values: or(nIn), slot: 1 }, { label: 'Out', values: or(nOut), slot: 2 }] as Line[]}
      rows={[row('In', 1, nIn), row('Out', 2, nOut), ...(smb ? [row('SMB clients', null, smb)] : [])]}
      readout={(i) => said(i, [['in', val(nIn, i)], ['out', val(nOut, i)], ...(smb ? [['SMB clients', val(smb, i)] as [string, string]] : [])])} />
    <PerfChart title="Processor and memory" view={v} unit="%" fixedMax={100} bind:cursor
      foot={mem?.capacity ? `The server has ${bytes(mem.capacity)} of memory.` : ''}
      lines={[{ label: 'Processor', values: or(cpu), slot: 1 }, { label: 'Memory', values: mem ? memPct : blank, slot: 2 }] as Line[]}
      rows={[row('Processor busy', 1, cpu), row('Memory used', 2, mem), row('Load average', null, load1)]}
      readout={(i) => said(i, [['processor', val(cpu, i)], ['memory', pct(memPct[i])], ['load', val(load1, i)]])} />
    <PerfChart title="Space used" view={v} unit="%" fixedMax={100} bind:cursor
      empty="No pool reports its used space"
      foot={pools.length ? '' : 'ZFS pools report their used space. Linux RAID, SnapRAID and mergerfs pools do not.'}
      lines={drawn.map((s, k) => ({ label: s.subject, values: percentOf(s.mean, s.capacity), slot: (k + 1) as 1 | 2 | 3 }))}
      rows={pools.map((s, k) => ({ label: s.subject, slot: k < 3 ? ((k + 1) as 1 | 2 | 3) : null, now: poolPct(s, s.now), average: poolPct(s, s.average), peak: poolPct(s, s.max) }))}
      readout={(i) => said(i, drawn.map((s) => [s.subject, poolPct(s, s.mean[i])] as [string, string]))} />
  </div>

  {#if pools.length}
    <ul class="perf-pools">
      {#each pools as s (s.subject)}
        <li>
          <strong>{s.subject}</strong>: {s.now != null && s.capacity ? `${bytes(s.now)} of ${bytes(s.capacity)} used.` : 'not read lately.'}
          {#if s.fullIn}At this rate, full in about {durationText(s.fullIn.days)}.{/if}
        </li>
      {/each}
      {#if pools.length > 3}<li class="muted">The chart draws the three fullest pools.</li>{/if}
    </ul>
  {/if}

  {#if disks.length}
    <h2 class="section">Each disk</h2>
    <p class="muted small perf-hint">Busy is the share of time the disk was working. A disk near 100% is the one holding the others up. The lines share one scale, from 0 to {busyMax}%.</p>
    <div class="perf-subjects">
      {#each disks as d (d)}
        {@const busy = find(v, 'disk', d, 'busy')}
        {@const rd = find(v, 'disk', d, 'read')}
        {@const wr = find(v, 'disk', d, 'write')}
        <section class="perf-subject" aria-label={`Disk ${d}`}>
          <h3>{d}</h3>
          <PerfSpark lines={[{ values: or(busy), slot: 1 }]} max={busyMax} {cursor} />
          {@render numbers([row('Busy', 1, busy), row('Read', null, rd), row('Written', null, wr)])}
        </section>
      {/each}
    </div>
  {/if}

  {#if ifaces.length}
    <h2 class="section">Each network interface</h2>
    <p class="muted small perf-hint">Interfaces inside a bridge or bond (a virtual machine's network, the port under a bridge) are counted in the bridge, not on their own. The lines share one scale, from 0 to {valueText(netMax, 'B/s')}.</p>
    <div class="perf-subjects">
      {#each ifaces as n (n)}
        {@const i = find(v, 'net', n, 'in')}
        {@const o = find(v, 'net', n, 'out')}
        <section class="perf-subject" aria-label={`Interface ${n}`}>
          <h3>{n}</h3>
          <PerfSpark lines={[{ values: or(i), slot: 1 }, { values: or(o), slot: 2 }]} max={netMax} {cursor} />
          {@render numbers([row('In', 1, i), row('Out', 2, o)])}
        </section>
      {/each}
    </div>
  {/if}

  {#if v.notes.length}
    <ul class="perf-notes muted small">
      {#each v.notes as n (n)}<li>{n}</li>{/each}
    </ul>
  {/if}
{/if}
