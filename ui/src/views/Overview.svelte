<script lang="ts">
  import { untrack } from 'svelte';
  import { ToggleGroup } from 'bits-ui';
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import { api, apiErr, requestError } from '../lib/client';
  import { driftConfirmOptions, driftExplanation, formatApplySharesOutcome } from '../lib/drift';
  import { fmtBytes, svgPoints, latestMetricVal } from '../lib/helpers';
  import { answerOrder } from '../lib/latest';
  import { headline, poolFill, protectionGroups, shareToneLabel, spaceRows, thingsToLookAt } from '../lib/overview';
  import {
    MIN_CHART, defaultUsageRange, firstReading, usagePoints, usageRange, usageRanges, usageWords,
    type SeriesMap, type UsagePoint, type UsageRange, type UsageWords,
  } from '../lib/usage';
  import { activityCharts as charts, activityQuery } from '../lib/activity';
  import { bellItems, setNotices } from '../lib/notices.svelte';
  import { getRecoveryReadiness, type RecoveryReadiness } from '../lib/recovery';
  import { confirmAction, toast, uiState } from '../lib/ui.svelte';
  import UsageChart from '../components/UsageChart.svelte';
  import type { components } from '../lib/api.gen';

  type Overview = components['schemas']['OverviewOutBody'];
  type MetricsHistory = components['schemas']['MetricsHistory'];
  type ConnectedClient = components['schemas']['ConnectedClient'];
  type Pool = components['schemas']['Pool'];
  const METRIC_RANGES = ['1h', '24h', '7d', '30d', '90d', '1y', '2y'] as const;
  type MetricRange = (typeof METRIC_RANGES)[number];

  let { liveTick = 0, readOnly = false }: { liveTick?: number; readOnly?: boolean } = $props();

  let data = $state<Overview | null>(null);
  let metrics = $state<MetricsHistory | null>(null);
  let clients = $state<ConnectedClient[]>([]);
  // An entry with an error is not a client: that protocol's list could not be read.
  const listedClients = $derived(clients.filter((c) => !c.error));
  const unknownClients = $derived(clients.filter((c) => c.error));
  let readiness = $state<RecoveryReadiness | null>(null);
  let readinessChecked = $state(false);
  let pools = $state<Pool[] | null>(null);
  let poolsAt = 0;
  // When the storage report the meters show was made, Unix seconds.
  let storageAt = $state<number | null>(null);
  // Each pool's space used: readings of the last day, hourly means of the last
  // week and daily means of the last year.
  let usage = $state<{ raw: SeriesMap | null; hourly: SeriesMap | null; daily: SeriesMap | null }>({ raw: null, hourly: null, daily: null });
  let usageAt = 0;
  const RANGE_KEY = 'diskyard.spaceRange';
  let picked = $state<UsageRange | null>(null);
  try {
    picked = (localStorage.getItem(RANGE_KEY) as UsageRange | null) ?? null;
  } catch {
    // No storage: the range is picked for them.
  }
  const statusOrder = answerOrder();
  const metricsOrder = answerOrder();
  const clientsOrder = answerOrder();
  const readinessOrder = answerOrder();
  const poolOrder = answerOrder();
  let range = $state<MetricRange>('1h');
  let error = $state('');
  let applyBusy = $state(false);
  let applyResult = $state<{ ok: boolean; summary: string; warnings: string[] } | null>(null);

  const looks = $derived(
    data
      ? thingsToLookAt({
          inSync: data.host.inSync,
          includeActive: data.host.includeActive,
          smbActive: data.host.smb.active,
          nfsActive: data.host.nfs.active,
          problems: data.problems ?? [],
          shares: readiness?.shares ?? (readinessChecked ? null : []),
        })
      : [],
  );
  const attention = $derived(bellItems());
  const status = $derived(!readinessChecked && !attention.length
    ? { text: 'Checking protection…', tone: 'hold' }
    : headline(attention));
  let attentionOpen = $state(false);
  const groups = $derived(protectionGroups(readiness?.shares ?? []));
  const space = $derived(spaceRows(pools ?? []));
  function toneBadge(tone: string, n: number): string {
    if (tone === 'none') return n > 1 ? `${n} not needed` : 'Not needed';
    const label = shareToneLabel(tone === 'on' ? 'protected' : tone === 'broken' ? 'at_risk' : '');
    return n > 1 ? `${n} ${label.toLowerCase()}` : label;
  }
  const drift = $derived(looks.find((i) => i.fix === 'shares'));
  $effect(() => {
    if (data) setNotices(looks);
  });

  // The server's clock, not this device's: the newest reading or report.
  const usageNow = $derived.by(() => {
    let t = storageAt ?? 0;
    for (const s of Object.values(usage.raw ?? {})) if (s?.length) t = Math.max(t, s[s.length - 1].ts);
    return t > 0 ? t : null;
  });
  const usageKeys = $derived(
    space.rows.flatMap((r) => [`pool_used_pct:${r.pool.kind}:${r.pool.name}`, `pool_used_bytes:${r.pool.kind}:${r.pool.name}`]),
  );
  const usageOffered = $derived(usageNow === null ? [] : usageRanges(firstReading(usage, usageKeys, usageNow), usageNow));
  const shownRange = $derived(picked && usageOffered.includes(picked) ? picked : defaultUsageRange(usageOffered));

  function pickActivityRange(r: string) {
    if (!r || r === range) return; // a click on the range already shown keeps it
    range = r as MetricRange;
    void load(false);
  }

  function pickRange(r: string) {
    if (!r) return; // a click on the range already shown keeps it
    picked = r as UsageRange;
    try {
      localStorage.setItem(RANGE_KEY, r);
    } catch {
      // Not kept for next time; shown all the same.
    }
  }

  type PoolChart = { points: UsagePoint[]; t0: number; t1: number; bucket: number; now: number; words: UsageWords | null; label: string };
  /**
   * The chart under a pool, or nothing while its history is too short. A pool
   * newer than the range picked gets the longest range its history fills.
   */
  function poolUsage(pool: Pool, title: string): PoolChart | null {
    const now = usageNow;
    if (!(pool.sizeBytes > 0) || now === null) return null;
    const key = `${pool.kind}:${pool.name}`;
    const first = firstReading(usage, [`pool_used_pct:${key}`, `pool_used_bytes:${key}`], now);
    if (first === null) return null;
    if (now - first < MIN_CHART) return null;
    const own = usageRanges(first, now);
    const range = usageRange(own.includes(shownRange) ? shownRange : defaultUsageRange(own));
    const tier = range.source === '24h' ? usage.raw : range.source === '7d' ? usage.hourly : usage.daily;
    const since = now - range.seconds;
    const points = usagePoints({
      pct: tier?.[`pool_used_pct:${key}`],
      bytes: tier?.[`pool_used_bytes:${key}`],
      sizeBytes: pool.sizeBytes,
      bucket: range.bucket,
      since,
      now,
      live: storageAt === null ? null : { ts: storageAt, used: pool.usedBytes },
    });
    if (!points.some((p) => !p.now)) return null;
    return {
      points,
      t0: Math.max(since, points[0].ts),
      t1: now,
      bucket: range.bucket,
      now,
      words: usageWords(points, pool.sizeBytes, pool.fullInSeconds, range, now, fmtBytes),
      label: `Space used in ${title} over time`,
    };
  }
  const usages = $derived(space.rows.map((r) => poolUsage(r.pool, r.title)));

  // A reading lands every five minutes; the pools' series only.
  async function loadUsage() {
    if (Date.now() - usageAt < 5 * 60_000) return;
    usageAt = Date.now();
    const get = (range: '24h' | '7d' | '1y') =>
      api
        .GET('/api/v1/metrics/history', { params: { query: { range, prefix: 'pool_used_' } } })
        .then((r) => (r.data?.series ?? null) as SeriesMap | null)
        .catch(() => null);
    const [raw, hourly, daily] = await Promise.all([get('24h'), get('7d'), get('1y')]);
    usage = { raw: raw ?? usage.raw, hourly: hourly ?? usage.hourly, daily: daily ?? usage.daily };
  }

  // The storage report is the slow one: on live ticks, at most once a minute.
  async function loadPools(silent: boolean) {
    if (silent && Date.now() - poolsAt < 60_000) return;
    poolsAt = Date.now();
    const newest = poolOrder.ask();
    const res = await api.GET('/api/v1/storage').catch(() => null);
    if (res?.data && newest()) {
      pools = res.data.pools ?? [];
      const at = Date.parse(res.data.checkedAt ?? '');
      storageAt = Number.isFinite(at) ? at / 1000 : Date.now() / 1000;
    }
  }

  // What was on screen last time is shown at once while the server answers.
  const SNAPSHOT = 'diskyard.overview';
  try {
    const snap = JSON.parse(sessionStorage.getItem(SNAPSHOT) || 'null');
    if (snap?.data) {
      data = snap.data;
      readiness = snap.readiness ?? null;
      pools = snap.pools ?? null;
      clients = snap.clients ?? [];
      readinessChecked = Boolean(snap.readiness);
    }
  } catch {
    // A broken snapshot is the same as none.
  }
  $effect(() => {
    if (!data) return;
    try {
      sessionStorage.setItem(SNAPSHOT, JSON.stringify({ data, readiness, pools, clients }));
    } catch {
      // Storage full or off: the page still works.
    }
  });

  // Each part fills in when its own answer arrives; none waits for another.
  export async function load(silent = false) {
    // Asked for by hand or after a change: what was asked before is out of date.
    if (!silent) {
      error = '';
      for (const o of [statusOrder, metricsOrder, clientsOrder, readinessOrder, poolOrder]) o.forget();
    }
    const newestStatus = statusOrder.ask();
    const newestMetrics = metricsOrder.ask();
    const newestClients = clientsOrder.ask();
    const newestReadiness = readinessOrder.ask();
    const askedRange = range;
    void loadPools(silent);
    void loadUsage();
    void api
      .GET('/api/v1/metrics/history', { params: { query: activityQuery(range) } })
      .then((r) => {
        if (r.data && askedRange === range && newestMetrics()) metrics = r.data;
      })
      .catch(() => {});
    void api
      .GET('/api/v1/clients')
      .then((r) => {
        if (r.data && newestClients()) clients = r.data.clients ?? [];
      })
      .catch(() => {});
    void getRecoveryReadiness()
      .then((r) => {
        if (!newestReadiness()) return;
        readiness = r.data ?? null;
        readinessChecked = true;
      })
      .catch(() => {
        if (!newestReadiness()) return;
        readiness = null;
        readinessChecked = true;
      });
    const st = await api.GET('/api/v1/status').catch(() => null);
    if (!newestStatus()) return;
    if (!st) {
      if (!data) error = 'Could not load the overview. Try refreshing.';
      return;
    }
    if (st.error) {
      if (!silent) error = apiErr(st.error);
    } else {
      data = st.data;
    }
  }

  async function reapplyShares() {
    if (readOnly || applyBusy) return;
    const ok = await confirmAction(driftConfirmOptions(data?.shareCount ?? 0));
    if (!ok) return;
    applyBusy = true;
    applyResult = null;
    try {
      const res = await api.POST('/api/v1/shares/apply').catch(requestError);
      if (res.error) {
        applyResult = { ok: false, summary: `The shares were not put back: ${apiErr(res.error)}`, warnings: [] };
        return;
      }
      await load(false);
      applyResult = formatApplySharesOutcome(res.data, Boolean(data?.host.inSync));
    } finally {
      applyBusy = false;
    }
  }

  async function disconnectShare(share: string) {
    const ok = await confirmAction({
      title: `Disconnect everyone from "${share}"?`,
      message: 'Files they have open on this share are closed right away.',
      confirmLabel: 'Disconnect',
      danger: false,
    });
    if (!ok) return;
    const res = await api.POST('/api/v1/shares/{name}/disconnect', { params: { path: { name: share } } }).catch(requestError);
    if (res.error) {
      error = apiErr(res.error);
      toast.err(error);
    } else {
      toast.ok(`Disconnected everyone from "${share}".`);
      await load();
    }
  }

  let seenTick = -1;
  $effect(() => {
    const tick = liveTick;
    if (seenTick === -1) {
      seenTick = tick;
      untrack(() => void load(false));
      return;
    }
    if (tick !== seenTick) {
      seenTick = tick;
      untrack(() => void load(true));
    }
  });
</script>

<div class="page-head head">
  <h1>Overview</h1>
  <button class="btn sm" onclick={() => load(false)}>Refresh</button>
</div>

{#if error}
  <div class="notice bad">{error}</div>
{/if}

{#if data}
  <section class="status {status.tone}" role="status" aria-label="Server status">
    {#if attention.length > 0}
      <button
        class="status-line status-toggle"
        type="button"
        aria-expanded={attentionOpen}
        aria-controls="attention-list"
        onclick={() => (attentionOpen = !attentionOpen)}
      >
        <span class="status-dot" aria-hidden="true"></span>
        <span class="status-text">{status.text}</span>
        <ChevronDown class="status-chev" size={18} strokeWidth={1.75} aria-hidden="true" />
      </button>
      <ul id="attention-list" class="attention" aria-label="Needs a look" hidden={!attentionOpen}>
        {#each attention as item (item.key)}
          <li class={item.tone}>
            {#if item.href && item.fix !== 'shares'}
              <a class="link-row" href={item.href} onclick={() => (uiState.reveal = item.reveal ?? null)}>
                <span class="attention-text">{item.text}</span>
                <ChevronRight class="chev" size={15} strokeWidth={1.75} aria-hidden="true" />
              </a>
            {:else}
              <span class="attention-plain attention-text">{item.text}</span>
            {/if}
          </li>
        {/each}
      </ul>
    {:else}
      <div class="status-line">
        <span class="status-dot" aria-hidden="true"></span>
        <span class="status-text">{status.text}</span>
      </div>
    {/if}
    {#if drift}
      <div class="drift">
        <span class="look-text">{driftExplanation()}</span>
        {#if !readOnly}
          <button class="btn primary sm" type="button" disabled={applyBusy} onclick={reapplyShares}>
            {applyBusy ? 'Putting them back…' : 'Put them back'}
          </button>
        {/if}
      </div>
    {/if}
    {#if applyResult}
      <div class="notice {applyResult.ok ? 'ok' : 'bad'}">
        {applyResult.summary}
        {#each applyResult.warnings as w}<div>{w}</div>{/each}
      </div>
    {/if}
  </section>
{:else if !error}
  <section class="status" role="status" aria-label="Server status">
    <div class="status-line"><span class="status-text muted">Checking the server…</span></div>
  </section>
{/if}

  <section class="block activity" aria-labelledby="ov-activity">
    <div class="block-head">
      <h2 id="ov-activity">Activity</h2>
      <div class="head-acts">
        <ToggleGroup.Root type="single" class="seg" aria-label="Activity time range" bind:value={() => range, pickActivityRange}>
          {#each METRIC_RANGES as r}
            <ToggleGroup.Item class="seg-item" value={r}>{r}</ToggleGroup.Item>
          {/each}
        </ToggleGroup.Root>
      </div>
    </div>
    {#if metrics}
      <div class="tiles">
        {#each charts as ch}
          {const pts = $derived(metrics.series?.[ch.key])}
          {const poly = $derived(svgPoints(pts))}
            <div class="tile">
              <div class="tile-head">
                <span class="muted">{ch.label}</span>
                <strong>{latestMetricVal(pts, ch.unit)}</strong>
              </div>
              <svg viewBox="0 0 260 68" preserveAspectRatio="none" style="width: 100%; height: 56px; display: block;">
                {#if poly}
                  <polygon fill={ch.color} fill-opacity="0.1" points="0,64 {poly} 260,64" />
                  <polyline fill="none" stroke={ch.color} stroke-width="1.6" vector-effect="non-scaling-stroke" points={poly} />
                {/if}
              </svg>
            </div>
        {/each}
      </div>
    {:else}
      <p class="muted flat">Reading activity…</p>
    {/if}
  </section>

  <div class="cols">
    <section class="block" aria-labelledby="ov-space">
      <div class="block-head">
        <h2 id="ov-space">Space</h2>
        <div class="head-acts">
          {#if pools?.length && usageOffered.length > 1}
            <ToggleGroup.Root type="single" class="seg" aria-label="Space used over" bind:value={() => shownRange, pickRange}>
              {#each usageOffered as r}
                <ToggleGroup.Item class="seg-item" value={r}>{r}</ToggleGroup.Item>
              {/each}
            </ToggleGroup.Root>
          {/if}
          <a class="btn sm quiet" href="#/storage">Open Storage</a>
        </div>
      </div>
      {#if pools === null}
        <p class="muted flat">Checking the disks…</p>
      {:else if pools.length === 0}
        <p class="muted flat">No storage yet.</p>
        <p class="flat"><a class="btn primary sm" href="#/storage">Set up storage</a></p>
      {:else}
        <ul class="lines">
          {#each space.rows as row, i}
            {const fill = $derived(poolFill(row.pool, fmtBytes))}
            {const used = $derived(usages[i])}
            <li class="pool">
              <div class="between">
                <span><strong>{row.title}</strong> {#if row.pool.mountpoint && !row.pool.mountpoint.endsWith(`/${row.title}`)}<span class="path muted small">{row.pool.mountpoint}</span>{/if}</span>
                <span class="muted small">{fill.text}</span>
              </div>
              {#if row.pool.sizeBytes > 0}
                <div class="meter {fill.cls}" role="meter" aria-label="{row.title} used" aria-valuemin="0" aria-valuemax="100" aria-valuenow={fill.pct}>
                  <span style="width: {fill.pct}%"></span>
                </div>
              {/if}
              {#if row.parts.length > 0}
                <ul class="parts">
                  {#each row.parts as part}
                    {const pf = $derived(poolFill(part.pool, fmtBytes))}
                    <li>
                      <span>{part.title}</span>
                      <div class="meter thin {pf.cls}" role="meter" aria-label="{part.title} used" aria-valuemin="0" aria-valuemax="100" aria-valuenow={pf.pct}>
                        <span style="width: {pf.pct}%"></span>
                      </div>
                      <span class="muted small">{pf.text}</span>
                    </li>
                  {/each}
                </ul>
              {/if}
              {#if used}<UsageChart {...used} size={row.pool.sizeBytes} />{/if}
            </li>
          {/each}
        </ul>
        {#if space.idle > 0}
          <p class="muted small flat foot">{space.idle === 1 ? '1 filesystem is' : `${space.idle} filesystems are`} not mounted.</p>
        {/if}
      {/if}
    </section>

    <section class="block" aria-labelledby="ov-protection">
      <div class="block-head">
        <h2 id="ov-protection">Protection</h2>
        <a class="btn sm quiet" href="#/protection">Open Protection</a>
      </div>
      {#if !readinessChecked}
        <p class="muted flat">Checking protection…</p>
      {:else if !readiness}
        <p class="muted flat">Not available.</p>
      {:else if groups.length === 0}
        <p class="muted flat">Nothing to protect yet.</p>
        <p class="flat"><a class="btn primary sm" href="#/shares">Create a share</a></p>
      {:else}
        <ul class="lines">
          {#each groups as g}
            <li class="linked">
              <a class="link-row" href="#/protection" onclick={() => (uiState.reveal = { kind: 'shares', name: g.group })}>
                <div class="line-main">
                  <strong>{g.line}</strong>
                  <span class="muted small">{g.names.join(', ')}</span>
                </div>
                <span class="badge state {g.tone}">{toneBadge(g.tone, g.names.length)}</span>
                <ChevronRight class="chev" size={15} strokeWidth={1.75} aria-hidden="true" />
              </a>
            </li>
          {/each}
        </ul>
      {/if}
      {#if readiness && !readiness.hasConfigBackup}
        <p class="small flat foot">Settings not backed up. <a href="#/system/config">Back up now</a></p>
      {/if}
    </section>

    <section class="block" aria-labelledby="ov-connected">
      <div class="block-head"><h2 id="ov-connected">Connected now</h2></div>
      {#each unknownClients as u}
        <div class="notice warn-note">Could not list {u.protocol.toUpperCase()} connections. {u.error}</div>
      {/each}
      {#if listedClients.length === 0}
        {#if unknownClients.length < 2}<p class="muted flat">Nobody is connected.</p>{/if}
      {:else}
        <ul class="lines">
          {#each listedClients as cl}
            <li>
              <div class="line-main">
                <strong>{cl.share || 'No share'}</strong>
                <span class="muted small">
                  {cl.username ? `${cl.username} from ` : ''}<span class="path">{cl.address}</span> over {cl.protocol.toUpperCase()}
                </span>
              </div>
              {#if cl.protocol === 'smb' && cl.share}
                <button class="btn sm" aria-label="Disconnect {cl.share}" onclick={() => disconnectShare(cl.share!)}>Disconnect</button>
              {/if}
            </li>
          {/each}
        </ul>
      {/if}
    </section>
  </div>

<style>
  .head { margin-bottom: 14px; align-items: center; }
  .head h1 { margin: 0; }
  h2 { margin: 0; font-size: 14px; font-weight: 600; }

  /* Every part of the page is one panel; its lines run from edge to edge. */
  .status, .block { min-width: 0; border: 1px solid var(--border); border-radius: var(--radius); background: var(--surface); }
  .block-head { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 4px 10px; min-height: 48px; padding: 6px 16px; border-bottom: 1px solid var(--hairline); }
  .block-head > .btn.quiet, .head-acts > .btn.quiet { margin-right: -9px; }
  .flat { margin: 0; padding: 12px 16px; }
  .flat + .flat { padding-top: 0; }
  .foot { padding-block: 10px; border-top: 1px solid var(--hairline); }
  .block .notice { margin: 12px 16px; }

  /* The one line that answers "is everything OK?". */
  .status { --tone: var(--ok); margin-bottom: 16px; }
  .status.hold { --tone: var(--warn); }
  .status.broken { --tone: var(--bad); }
  .status-line { display: flex; align-items: center; gap: 12px; box-sizing: border-box; width: 100%; min-height: 48px; padding: 8px 16px; }
  .status-dot { flex: none; box-sizing: border-box; width: 18px; height: 18px; border: 5px solid color-mix(in srgb, var(--tone) 20%, transparent); border-radius: 50%; background: var(--tone) padding-box; }
  .status-text { flex: 1 1 auto; min-width: 0; font-size: 15px; font-weight: 600; letter-spacing: -0.01em; line-height: 1.4; }
  .status-toggle { border: 0; border-radius: calc(var(--radius) - 1px); background: none; text-align: left; cursor: pointer; }
  .status-toggle:hover { background: var(--surface-2); }
  .status-toggle:not(:last-child)[aria-expanded='true'] { border-bottom-left-radius: 0; border-bottom-right-radius: 0; }
  .status-toggle:focus-visible { outline-offset: -2px; }
  .status-toggle :global(.status-chev) { flex: none; color: var(--muted); }
  .status-toggle:hover :global(.status-chev) { color: var(--text); }
  .status-toggle[aria-expanded='true'] :global(.status-chev) { transform: rotate(180deg); }
  .attention { list-style: none; margin: 0; padding: 0; }
  .attention[hidden] { display: none; }
  .attention li { border-top: 1px solid var(--hairline); }
  .attention li > * { margin: 0; padding: 6px 17px 6px 46px; border-radius: 0; }
  .attention li:last-child > * { border-radius: 0 0 calc(var(--radius) - 1px) calc(var(--radius) - 1px); }
  .attention-text { min-width: 0; overflow-wrap: anywhere; }
  .attention-plain { display: flex; align-items: center; min-height: 44px; }
  .drift { display: flex; align-items: center; justify-content: space-between; gap: 8px 14px; flex-wrap: wrap; padding: 10px 16px 10px 46px; border-top: 1px solid var(--hairline); }
  .status .notice { margin: 0 16px 12px; }
  .look-text { flex: 1 1 260px; min-width: 0; overflow-wrap: anywhere; }

  .activity { margin-bottom: 16px; }
  /* The gaps are the dividers: the hairline color shows through them. */
  .tiles { display: grid; gap: 1px; grid-template-columns: repeat(4, minmax(0, 1fr)); overflow: hidden; border-radius: 0 0 calc(var(--radius) - 1px) calc(var(--radius) - 1px); background: var(--hairline); }
  .tile { padding: 12px 16px 16px; background: var(--surface); }
  .tile-head { display: flex; align-items: baseline; justify-content: space-between; flex-wrap: wrap; gap: 0 10px; margin-bottom: 10px; font-size: 13px; }
  .tile strong { font-size: 14px; font-weight: 600; }

  .cols { display: grid; gap: 16px; grid-template-columns: repeat(3, minmax(0, 1fr)); }
  .lines { list-style: none; margin: 0; padding: 0; }
  .lines > li { display: flex; align-items: center; justify-content: space-between; gap: 6px 12px; padding: 12px 16px; min-width: 0; }
  .lines > li + li { border-top: 1px solid var(--hairline); }
  /* The line is the link: its padding is the target's. */
  .lines > li.linked { display: block; padding: 0; }
  .linked > .link-row { gap: 6px 12px; margin: 0; padding: 12px 16px; border-radius: 0; }
  .lines:last-child > li.linked:last-child > .link-row { border-radius: 0 0 calc(var(--radius) - 1px) calc(var(--radius) - 1px); }
  .lines strong { font-weight: 600; }
  .line-main { display: flex; flex-direction: column; gap: 2px; min-width: 0; flex: 1 1 auto; overflow-wrap: anywhere; }
  .lines .badge, .lines .btn { flex: none; }
  .lines > li.pool { display: grid; grid-template-columns: minmax(0, 1fr); gap: 7px; }
  .parts { list-style: none; margin: 2px 0 0; padding: 0 0 0 12px; border-left: 1px solid var(--border); display: grid; gap: 6px; }
  .parts li { display: grid; grid-template-columns: minmax(56px, auto) minmax(40px, 1fr) auto; align-items: center; gap: 10px; font-size: 13px; }
  .head-acts { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
  /* Which stretch of time the charts under the pools cover. */
  .head-acts :global(.seg) { display: inline-flex; padding: 2px; gap: 2px; border: 1px solid var(--border); border-radius: 7px; background: var(--surface); }
  .head-acts :global(.seg-item) { all: unset; box-sizing: border-box; cursor: pointer; min-width: 34px; padding: 2px 8px; border-radius: 5px; text-align: center; font-size: 12px; font-weight: 500; color: var(--muted); }
  .head-acts :global(.seg-item:hover) { color: var(--text); }
  .head-acts :global(.seg-item[data-state='on']) { background: var(--surface-2); color: var(--text); }
  .head-acts :global(.seg-item:focus-visible) { outline: 2px solid var(--accent); outline-offset: 1px; }
  .warn-note { border-color: var(--warn); color: var(--warn); }

  @media (max-width: 1160px) {
    .tiles { grid-template-columns: repeat(2, minmax(0, 1fr)); }
    .cols { grid-template-columns: repeat(2, minmax(0, 1fr)); }
    .cols > .block:last-child { grid-column: 1 / -1; }
  }
  @media (max-width: 960px) {
    .cols { grid-template-columns: minmax(0, 1fr); }
  }
  @media (max-width: 430px) {
    /* Every value under its name, so the four charts stay level. */
    .tile-head { flex-direction: column; }
    .head-acts :global(.seg-item) { min-width: 30px; padding-inline: 5px; }
  }
</style>
