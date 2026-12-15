<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import { driftConfirmOptions, driftExplanation, formatApplySharesOutcome } from '../lib/drift';
  import { fmtBytes, svgPoints, latestMetricVal } from '../lib/helpers';
  import { headline, poolFill, protectionGroups, shareToneLabel, spaceRows, thingsToLookAt, usageTrend, TREND_LINE_MIN } from '../lib/overview';
  import { activityCharts as charts } from '../lib/activity';
  import { notices, setNotices } from '../lib/notices.svelte';
  import { getRecoveryReadiness, type RecoveryReadiness } from '../lib/recovery';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import type { components } from '../lib/api.gen';

  type Overview = components['schemas']['OverviewOutBody'];
  type MetricsHistory = components['schemas']['MetricsHistory'];
  type ConnectedClient = components['schemas']['ConnectedClient'];
  type Pool = components['schemas']['Pool'];
  type MetricRange = '1h' | '24h' | '7d' | '30d' | '90d' | '1y' | '2y';

  let { liveTick = 0, readOnly = false }: { liveTick?: number; readOnly?: boolean } = $props();

  let data = $state<Overview | null>(null);
  let metrics = $state<MetricsHistory | null>(null);
  let clients = $state<ConnectedClient[]>([]);
  // An entry with an error is not a client: that protocol's list could not be read.
  const listedClients = $derived(clients.filter((c) => !c.error));
  const unknownClients = $derived(clients.filter((c) => c.error));
  let readiness = $state<RecoveryReadiness | null>(null);
  let pools = $state<Pool[] | null>(null);
  let poolsAt = 0;
  // How each pool has filled: a month when there is one, else the last day.
  let history = $state<{ month: MetricsHistory | null; day: MetricsHistory | null }>({ month: null, day: null });
  let historyAt = 0;
  let latestLoad = 0;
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
          shares: readiness?.shares ?? [],
        })
      : [],
  );
  const status = $derived(headline(looks));
  const groups = $derived(protectionGroups(readiness?.shares ?? []));
  const space = $derived(spaceRows(pools ?? []));
  function toneBadge(tone: string, n: number): string {
    const label = shareToneLabel(tone === 'on' ? 'protected' : tone === 'broken' ? 'at_risk' : '');
    return n > 1 ? `${n} ${label.toLowerCase()}` : label;
  }
  const drift = $derived(looks.find((i) => i.fix === 'shares'));
  $effect(() => {
    if (data) setNotices(looks);
  });

  function poolTrend(pool: Pool) {
    const key = `pool_used_pct:${pool.kind}:${pool.name}`;
    // The month once it has enough days to draw; the last day until then.
    const month = history.month?.series?.[key];
    const day = history.day?.series?.[key];
    const pts = (month?.length ?? 0) >= TREND_LINE_MIN || (day?.length ?? 0) < 2 ? month : day;
    return usageTrend(pts, pool.sizeBytes, fmtBytes);
  }

  async function loadHistory() {
    if (Date.now() - historyAt < 10 * 60_000) return;
    historyAt = Date.now();
    const [month, day] = await Promise.all([
      api.GET('/api/v1/metrics/history', { params: { query: { range: '30d' } } }),
      api.GET('/api/v1/metrics/history', { params: { query: { range: '24h' } } }),
    ]).catch(() => [null, null]);
    history = { month: month?.data ?? history.month, day: day?.data ?? history.day };
  }

  // The storage report is the slow one: on live ticks, at most once a minute.
  async function loadPools(silent: boolean) {
    if (silent && Date.now() - poolsAt < 60_000) return;
    poolsAt = Date.now();
    const res = await api.GET('/api/v1/storage').catch(() => null);
    if (res?.data) pools = res.data.pools ?? [];
  }

  // What was on screen last time is shown at once while the server answers.
  const SNAPSHOT = 'diskyard.overview';
  let readinessChecked = $state(false);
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
    if (!silent) error = '';
    const request = ++latestLoad;
    const current = () => request === latestLoad;
    void loadPools(silent);
    void loadHistory();
    void api
      .GET('/api/v1/metrics/history', { params: { query: { range } } })
      .then((r) => {
        if (current() && r.data) metrics = r.data;
      })
      .catch(() => {});
    void api
      .GET('/api/v1/clients')
      .then((r) => {
        if (current() && r.data) clients = r.data.clients ?? [];
      })
      .catch(() => {});
    void getRecoveryReadiness()
      .then((r) => {
        if (!current()) return;
        readiness = r.data ?? null;
        readinessChecked = true;
      })
      .catch(() => {
        if (!current()) return;
        readiness = null;
        readinessChecked = true;
      });
    const st = await api.GET('/api/v1/status').catch(() => null);
    if (!current()) return;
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
      const res = await api.POST('/api/v1/shares/apply');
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
    const res = await api.POST('/api/v1/shares/{name}/disconnect', { params: { path: { name: share } } });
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
    <div class="status-line">
      <span class="status-dot" aria-hidden="true"></span>
      <span class="status-text">{status.text}</span>
      {#if looks.length > 0}
        <button class="btn sm" type="button" data-opens-notices onclick={() => (notices.open = true)}>Show</button>
      {/if}
    </div>
    {#if drift}
      <div class="drift">
        <span class="look-text">{driftExplanation(!readOnly)}</span>
        {#if !readOnly}
          <button class="btn primary sm" type="button" disabled={applyBusy} onclick={reapplyShares}>
            {applyBusy ? 'Putting them back…' : 'Put them back'}
          </button>
        {/if}
      </div>
    {/if}
    {#if applyResult}
      <div class="notice {applyResult.ok ? 'ok' : 'bad'}" style="margin: 0;">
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

  <section class="activity" aria-labelledby="ov-activity">
    <div class="between">
      <h2 id="ov-activity">Activity</h2>
      <select style="width: 96px;" aria-label="Activity time range" bind:value={range} onchange={() => load(false)}>
        <option value="1h">1h</option>
        <option value="24h">24h</option>
        <option value="7d">7d</option>
        <option value="30d">30d</option>
        <option value="90d">90d</option>
        <option value="1y">1y</option>
        <option value="2y">2y</option>
      </select>
    </div>
    {#if metrics}
      <div class="tiles">
        {#each charts as ch}
          {@const pts = metrics.series?.[ch.key]}
          {@const poly = svgPoints(pts)}
            <div class="tile">
              <div class="between" style="margin-bottom: 6px;">
                <span class="muted small">{ch.label}</span>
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
      <div class="between">
        <h2 id="ov-space">Space</h2>
        <a class="btn sm" href="#/storage">Open Storage</a>
      </div>
      {#if pools === null}
        <p class="muted flat">Checking the disks…</p>
      {:else if pools.length === 0}
        <p class="muted flat">No storage yet.</p>
        <div><a class="btn primary sm" href="#/storage">Set up storage</a></div>
      {:else}
        <ul class="lines">
          {#each space.rows as row}
            {@const fill = poolFill(row.pool, fmtBytes)}
            <li class="pool">
              <div class="between">
                <span><strong>{row.title}</strong> {#if row.pool.mountpoint}<span class="path muted small">{row.pool.mountpoint}</span>{/if}</span>
                <span class="muted small">{fill.text}</span>
              </div>
              {#if row.pool.sizeBytes > 0}
                <div class="meter {fill.cls}" role="meter" aria-label="{row.title} used" aria-valuemin="0" aria-valuemax="100" aria-valuenow={fill.pct}>
                  <span style="width: {fill.pct}%"></span>
                </div>
              {/if}
              {#if poolTrend(row.pool)}
                {@const trend = poolTrend(row.pool)!}
                <div class="trend">
                  {#if trend.points}
                    <svg viewBox="0 0 72 16" width="72" height="16" aria-hidden="true">
                      <polyline fill="none" stroke="var(--muted)" stroke-width="1.25" stroke-linejoin="round" stroke-linecap="round" points={trend.points} />
                    </svg>
                  {/if}
                  <span class="muted small">{trend.text}</span>
                </div>
              {/if}
              {#if row.parts.length > 0}
                <ul class="parts">
                  {#each row.parts as part}
                    {@const pf = poolFill(part.pool, fmtBytes)}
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
            </li>
          {/each}
        </ul>
        {#if space.idle > 0}
          <p class="muted small flat">
            {space.idle === 1 ? '1 filesystem is' : `${space.idle} filesystems are`} not in use. <a href="#/storage">Open Storage</a>
          </p>
        {/if}
      {/if}
    </section>

    <section class="block" aria-labelledby="ov-protection">
      <div class="between">
        <h2 id="ov-protection">Protection</h2>
        <a class="btn sm" href="#/protection">Open Protection</a>
      </div>
      {#if !readinessChecked}
        <p class="muted flat">Checking protection…</p>
      {:else if !readiness}
        <p class="muted flat">Protection status is not available right now.</p>
      {:else if groups.length === 0}
        <p class="muted flat">Nothing to protect yet.</p>
        <div><a class="btn primary sm" href="#/shares">Create a share</a></div>
      {:else}
        <ul class="lines">
          {#each groups as g}
            <li>
              <div class="line-main">
                <strong>{g.line}</strong>
                <span class="muted small">{g.names.join(', ')}</span>
              </div>
              <span class="badge state {g.tone}">{toneBadge(g.tone, g.names.length)}</span>
            </li>
          {/each}
        </ul>
      {/if}
      {#if readiness && !readiness.hasConfigBackup}
        <p class="muted small flat">No copy of the settings has been saved. <a href="#/system/config">Save one</a></p>
      {/if}
    </section>

    <section class="block" aria-labelledby="ov-connected">
      <h2 id="ov-connected">Connected now</h2>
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

{#if data}
  <footer class="about" aria-label="About this server">
    <span>{data.host.hostname}</span>
    <span><span class="svc {data.host.smb.active ? 'on' : 'off'}" aria-hidden="true"></span>Windows and Mac sharing {data.host.smb.active ? 'running' : 'stopped'}</span>
    <span><span class="svc {data.host.nfs.active ? 'on' : 'off'}" aria-hidden="true"></span>Linux sharing {data.host.nfs.active ? 'running' : 'stopped'}</span>
    <span>
      {data.shareCount} {data.shareCount === 1 ? 'share' : 'shares'},
      {data.poolCount} {data.poolCount === 1 ? 'pool' : 'pools'},
      {data.diskCount} {data.diskCount === 1 ? 'disk' : 'disks'},
      {data.jobCount} {data.jobCount === 1 ? 'scheduled job' : 'scheduled jobs'},
      {data.userCount} {data.userCount === 1 ? 'share user' : 'share users'}
    </span>
    <a href="/api/docs" target="_blank">API reference</a>
    <a href="/metrics" target="_blank">Prometheus metrics</a>
  </footer>
{/if}

<style>
  .head { margin-bottom: 14px; align-items: center; }
  .head h1 { margin: 0; }
  .flat { margin: 0; }
  h2 { margin: 0; font-size: 13px; font-weight: 500; color: var(--muted); }

  /* The one line that answers "is everything OK?". */
  .status { display: flex; flex-direction: column; gap: 12px; margin-bottom: 26px; }
  .status-line { display: flex; align-items: center; gap: 11px; }
  .status-dot { flex: none; width: 10px; height: 10px; border-radius: 50%; background: var(--ok); }
  .status-text { font-size: 22px; font-weight: 600; letter-spacing: -0.02em; line-height: 1.2; }
  .status.hold .status-dot { background: var(--warn); }
  .status.broken .status-dot { background: var(--bad); }
  .drift { display: flex; align-items: center; justify-content: space-between; gap: 8px 14px; flex-wrap: wrap; padding: 10px 12px; border-radius: 8px; border: 1px solid var(--border); background: var(--surface); }
  .look-text { flex: 1 1 260px; min-width: 0; overflow-wrap: anywhere; }

  .activity { display: grid; gap: 12px; margin-bottom: 30px; }
  .tiles { display: grid; gap: 14px 28px; grid-template-columns: repeat(auto-fit, minmax(min(100%, 170px), 1fr)); }
  .tile { padding-top: 10px; border-top: 1px solid var(--border); }
  .tile strong { font-weight: 600; }

  .cols { display: grid; gap: 30px 44px; grid-template-columns: repeat(auto-fit, minmax(min(100%, 320px), 1fr)); align-items: start; }
  .block { display: flex; flex-direction: column; gap: 12px; min-width: 0; padding-top: 12px; border-top: 1px solid var(--border); }
  .lines { list-style: none; margin: 0; padding: 0; display: grid; }
  .lines li { display: flex; align-items: center; justify-content: space-between; gap: 6px 12px; flex-wrap: wrap; padding: 10px 0; border-top: 1px solid var(--border); min-width: 0; }
  .lines li:first-child { border-top: 0; padding-top: 0; }
  .lines li:last-child { padding-bottom: 0; }
  .lines strong { font-weight: 550; }
  .line-main { display: flex; flex-direction: column; gap: 2px; min-width: 0; flex: 1 1 200px; overflow-wrap: anywhere; }
  .lines li.pool { display: grid; grid-template-columns: minmax(0, 1fr); gap: 7px; }
  .parts { list-style: none; margin: 2px 0 0; padding: 0 0 0 12px; border-left: 1px solid var(--border); display: grid; gap: 6px; }
  .lines .parts li { display: grid; grid-template-columns: minmax(56px, auto) minmax(40px, 1fr) auto; align-items: center; gap: 10px; padding: 0; border: 0; font-size: 13px; }
  .meter.thin { height: 4px; }
  .trend { display: flex; justify-content: flex-end; align-items: center; gap: 8px; }
  .trend svg { display: block; flex: none; }
  .warn-note { border-color: var(--warn); color: var(--warn); margin: 0; }
  .about { display: flex; flex-wrap: wrap; gap: 6px 22px; margin-top: 40px; padding-top: 14px; border-top: 1px solid var(--border); font-size: 12.5px; color: var(--muted); }
  .about a { color: inherit; }
  .about a:hover { color: var(--text); }
  .svc { display: inline-block; width: 7px; height: 7px; border-radius: 50%; margin-right: 6px; vertical-align: 1px; background: var(--ok); }
  .svc.off { background: var(--bad); }
</style>
