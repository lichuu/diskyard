<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import {
    driftConfirmOptions,
    driftExplanation,
    formatApplySharesOutcome,
  } from '../lib/drift';
  import { svgPoints, latestMetricVal } from '../lib/helpers';
  import { getRecoveryReadiness, type RecoveryReadiness } from '../lib/recovery';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import type { components } from '../lib/api.gen';

  type Overview = components['schemas']['OverviewOutBody'];
  type MetricsHistory = components['schemas']['MetricsHistory'];
  type ConnectedClient = components['schemas']['ConnectedClient'];
  type MetricRange = '1h' | '24h' | '7d' | '30d' | '90d' | '1y' | '2y';

  let { liveTick = 0, readOnly = false }: { liveTick?: number; readOnly?: boolean } = $props();

  let data = $state<Overview | null>(null);
  let metrics = $state<MetricsHistory | null>(null);
  let clients = $state<ConnectedClient[]>([]);
  // An entry with an error is not a client: that protocol's list could not be read.
  const listedClients = $derived(clients.filter((c) => !c.error));
  const unknownClients = $derived(clients.filter((c) => c.error));
  let readiness = $state<RecoveryReadiness | null>(null);
  let latestLoad = 0;
  let range = $state<MetricRange>('1h');
  let error = $state('');
  let applyBusy = $state(false);
  let applyResult = $state<{ ok: boolean; summary: string; warnings: string[] } | null>(null);

  const charts = [
    { key: 'cpu_pct', label: 'CPU Usage', unit: '%', color: '#4c9aff' },
    { key: 'mem_pct', label: 'Memory Usage', unit: '%', color: '#36d399' },
    { key: 'disk_mbps', label: 'Disk Throughput', unit: 'MB/s', color: '#fbbf24' },
    { key: 'net_mbps', label: 'Network Throughput', unit: 'MB/s', color: '#a78bfa' },
  ];

  function readinessBadgeClass(status?: string): string {
    const s = (status || '').toLowerCase();
    if (s === 'protected' || s === 'ok' || s === 'healthy') return 'ok';
    if (s === 'warning' || s === 'degraded' || s === 'partial' || s === 'overdue' || s === 'stale' || s === 'disabled' || s === 'canceled') return 'warn';
    if (s === 'at_risk' || s === 'bad' || s === 'critical' || s === 'error' || s === 'failed') return 'bad';
    return '';
  }

  function readinessLabel(status?: string): string {
    const s = (status || '').toLowerCase();
    if (s === 'protected') return 'Protected';
    if (s === 'warning') return 'Needs Attention';
    if (s === 'at_risk') return 'At Risk';
    return status || 'Unknown';
  }

  function fmtTime(iso?: string): string {
    if (!iso) return 'Never';
    return new Date(iso).toLocaleString();
  }

  export async function load(silent = false) {
    if (!silent) error = '';
    const request = ++latestLoad;
    const results = await Promise.all([
      api.GET('/api/v1/status'),
      api.GET('/api/v1/metrics/history', { params: { query: { range } } }),
      api.GET('/api/v1/clients'),
      getRecoveryReadiness(),
    ]).catch(() => null);
    if (request !== latestLoad) return;
    if (!results) {
      readiness = null;
      if (!data) error = 'Could not load the overview. Try refreshing.';
      return;
    }
    const [stRes, mRes, cRes, rRes] = results;
    readiness = rRes.data ?? null;
    if (stRes.error) {
      if (!silent) error = apiErr(stRes.error);
    } else {
      data = stRes.data;
    }
    if (mRes.data) metrics = mRes.data;
    if (cRes.data) clients = cRes.data.clients ?? [];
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
        applyResult = { ok: false, summary: `The shares were not applied: ${apiErr(res.error)}`, warnings: [] };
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
      title: `Disconnect clients on "${share}"?`,
      message: `Active SMB sessions connected to "${share}" will be closed immediately.`,
      confirmLabel: 'Disconnect',
      danger: true,
    });
    if (!ok) return;
    const res = await api.POST('/api/v1/shares/{name}/disconnect', { params: { path: { name: share } } });
    if (res.error) {
      error = apiErr(res.error);
      toast.err(error);
    } else {
      toast.ok(`Disconnected SMB clients from "${share}".`);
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

<div class="between" style="margin-bottom: 16px;">
  <h1 style="margin: 0;">Overview</h1>
  <div class="row">
    <select style="width: 96px;" aria-label="Metrics time range" bind:value={range} onchange={() => load(false)}>
      <option value="1h">1h</option>
      <option value="24h">24h</option>
      <option value="7d">7d</option>
      <option value="30d">30d</option>
      <option value="90d">90d</option>
      <option value="1y">1y</option>
      <option value="2y">2y</option>
    </select>
    <button class="btn sm" onclick={() => load(false)}>Refresh</button>
  </div>
</div>

{#if error}
  <div class="notice bad">{error}</div>
{/if}

{#if data}
  <div class="grid-4">
    <div class="card">
      <div class="muted">Host</div>
      <div class="stat-val" style="font-size: 18px;">{data.host.hostname}</div>
      <span class="badge">{data.host.mode} agent</span>
    </div>
    <div class="card">
      <div class="muted">Shares</div>
      <div class="stat-val">{data.shareCount}</div>
      <span class="badge {data.host.inSync ? 'ok' : 'warn'}">{data.host.inSync ? 'In sync' : 'Drift detected'}</span>
    </div>
    <div class="card">
      <div class="muted">Storage</div>
      <div class="stat-val">{data.poolCount} {data.poolCount === 1 ? 'pool' : 'pools'}</div>
      <span class="muted">{data.diskCount} {data.diskCount === 1 ? 'disk' : 'disks'}</span>
    </div>
    <div class="card">
      <div class="muted">Scheduled Jobs</div>
      <div class="stat-val">{data.jobCount}</div>
      <span class="muted">{data.userCount} {data.userCount === 1 ? 'share user' : 'share users'}</span>
    </div>
  </div>

  {#if !data.host.inSync || applyResult}
    <div class="drift {data.host.inSync ? '' : 'card warn'}" role="status" aria-label="Share drift">
      {#if !data.host.inSync}
        <div class="drift-text">
          <strong>Samba and NFS differ from the saved shares</strong>
          <p>{driftExplanation(!readOnly)}</p>
        </div>
        {#if !readOnly}
          <button class="btn primary sm" type="button" disabled={applyBusy} onclick={reapplyShares}>
            {applyBusy ? 'Re-applying…' : 'Re-apply Shares'}
          </button>
        {/if}
      {/if}
      {#if applyResult}
        <div class="notice {applyResult.ok ? 'ok' : 'bad'} drift-result">
          {applyResult.summary}
          {#each applyResult.warnings as w}<div>{w}</div>{/each}
        </div>
      {/if}
    </div>
  {/if}

  {#if readiness}
    <div class="card stack" style="margin-bottom: 20px;">
      <div class="between">
        <div>
          <h2 style="margin: 0 0 2px;">Recovery Readiness</h2>
          <div class="muted" style="font-size: 12.5px;">
            {readiness.poolHealthSummary || 'Pool health unavailable.'}
            {#if !readiness.hasConfigBackup}No configuration export recorded.{/if}
          </div>
        </div>
        <span class="badge {readinessBadgeClass(readiness.overallStatus)}">
          {readinessLabel(readiness.overallStatus)}
        </span>
      </div>

      {#if (readiness.shares ?? []).length === 0}
        <p class="muted" style="margin: 0;">No shares configured yet.</p>
      {:else}
        <div class="table-wrap">
          <table class="cards">
            <thead>
              <tr>
                <th>Share</th>
                <th>Last Snapshot</th>
                <th>Last Backup</th>
                <th>Last Repository Check</th>
                <th>Status</th>
              </tr>
            </thead>
            <tbody>
              {#each readiness.shares ?? [] as sh}
                <tr>
                  <td>
                    <strong>{sh.name}</strong>
                    <div class="muted" style="font-size: 12px;"><code>{sh.path}</code></div>
                  </td>
                  <td data-label="Snapshot">
                    {#if sh.lastSnapshotAt}
                      <span>{fmtTime(sh.lastSnapshotAt)}</span>
                      <span class="muted cell-note">({sh.snapshotCount})</span>
                    {:else}
                      <span class="muted">None ({sh.snapshotCount})</span>
                    {/if}
                  </td>
                  <td data-label="Backup">
                    {#if sh.lastBackupAt}
                      <span>{fmtTime(sh.lastBackupAt)}</span>
                      {#if sh.lastBackupStatus}
                        <span class="badge {readinessBadgeClass(sh.lastBackupStatus)}" style="margin-left: 6px;">{sh.lastBackupStatus}</span>
                      {/if}
                    {:else}
                      <span class="muted">No backup</span>
                    {/if}
                  </td>
                  <td data-label="Repository check" class="long">
                    {#if sh.lastVerifiedAt}
                      <span>{fmtTime(sh.lastVerifiedAt)}</span>
                      {#if sh.lastVerifiedSummary}
                        <span class="muted cell-note" style="font-size: 12px;">{sh.lastVerifiedSummary}</span>
                      {/if}
                    {:else}
                      <span class="muted">Not verified yet</span>
                    {/if}
                  </td>
                  <td data-label="Status">
                    <span class="badge {readinessBadgeClass(sh.status)}">{readinessLabel(sh.status)}</span>
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    </div>
  {:else}
    <div class="notice" role="status">Recovery status unavailable. Refresh to check again.</div>
  {/if}

  {#if metrics}
    <div class="grid-4" style="margin-bottom: 20px;">
      {#each charts as ch}
        {@const pts = metrics.series?.[ch.key]}
        {@const poly = svgPoints(pts)}
        <div class="card">
          <div class="between" style="margin-bottom: 6px;">
            <span class="muted" style="font-size: 12px;">{ch.label}</span>
            <strong>{latestMetricVal(pts, ch.unit)}</strong>
          </div>
          <svg viewBox="0 0 260 68" style="width: 100%; height: 68px; display: block;">
            {#if poly}
              <polyline fill="none" stroke={ch.color} stroke-width="2" points={poly} />
            {/if}
          </svg>
        </div>
      {/each}
      {#if (metrics.series?.['storage_used_pct']?.length ?? 0) > 0}
        {@const pts = metrics.series?.['storage_used_pct']}
        {@const poly = svgPoints(pts)}
        <div class="card">
          <div class="between" style="margin-bottom: 6px;">
            <span class="muted" style="font-size: 12px;">Pool Utilization</span>
            <strong>{latestMetricVal(pts, '%')}</strong>
          </div>
          <svg viewBox="0 0 260 68" style="width: 100%; height: 68px; display: block;">
            {#if poly}
              <polyline fill="none" stroke="#f472b6" stroke-width="2" points={poly} />
            {/if}
          </svg>
        </div>
      {/if}
    </div>
  {/if}

  <div class="grid-2">
    <div class="card">
      <h2>File Services</h2>
      <table>
        <tbody>
          <tr>
            <td><strong>SMB ({data.host.smb.name})</strong></td>
            <td><span class="badge {data.host.smb.active ? 'ok' : 'bad'}">{data.host.smb.active ? 'Active' : 'Stopped'}</span></td>
          </tr>
          <tr>
            <td><strong>NFS ({data.host.nfs.name})</strong></td>
            <td><span class="badge {data.host.nfs.active ? 'ok' : 'bad'}">{data.host.nfs.active ? 'Active' : 'Stopped'}</span></td>
          </tr>
          <tr>
            <td><strong>smb.conf include</strong></td>
            <td><span class="badge {data.host.includeActive ? 'ok' : 'warn'}">{data.host.includeActive ? 'Configured' : 'Run diskyard setup'}</span></td>
          </tr>
        </tbody>
      </table>
    </div>

    <div class="card">
      <h2>System Health</h2>
      {#if (data.problems ?? []).length === 0}
        <p class="muted" style="margin-top: 0;">No active storage or service problems.</p>
      {:else}
        <ul>
          {#each data.problems ?? [] as p}
            <li>{p}</li>
          {/each}
        </ul>
      {/if}
      <div class="muted" style="font-size: 12.5px;">
        <a href="/metrics" target="_blank">Prometheus /metrics</a>
      </div>
    </div>
  </div>

  <div class="card" style="margin-top: 16px;">
    <h2>Connected Clients ({listedClients.length}{unknownClients.length > 0 ? '+?' : ''})</h2>
    {#each unknownClients as u}
      <div class="notice" style="border-color: var(--warn); color: var(--warn);">
        {u.protocol.toUpperCase()} clients: unknown. {u.error}
      </div>
    {/each}
    {#if listedClients.length === 0}
      {@const known = ['smb', 'nfs'].filter((p) => !unknownClients.some((u) => u.protocol === p))}
      {#if known.length > 0}
        <p class="muted" style="margin: 0;">No active {known.map((p) => p.toUpperCase()).join(' or ')} client connections.</p>
      {/if}
    {:else}
      <div class="table-wrap">
        <table class="cards">
          <thead><tr><th>Protocol</th><th>User</th><th>Address</th><th>Share</th><th></th></tr></thead>
          <tbody>
            {#each listedClients as cl}
              <tr>
                <td><span class="badge">{cl.protocol.toUpperCase()}</span></td>
                <td data-label="User">{cl.username || '—'}</td>
                <td data-label="Address"><code>{cl.address}</code></td>
                <td data-label="Share"><strong>{cl.share || '—'}</strong></td>
                <td class="actions">
                  {#if cl.protocol === 'smb' && cl.share}
                    <button class="btn danger sm" onclick={() => disconnectShare(cl.share!)}>Disconnect Share</button>
                  {/if}
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    {/if}
  </div>
{/if}

<style>
  .drift { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 10px 16px; margin-bottom: 20px; }
  .drift.warn { border-color: var(--warn); }
  .drift-text { flex: 1 1 320px; min-width: 0; }
  .drift-text p { margin: 4px 0 0; font-size: 12.5px; color: var(--muted); }
  .drift-result { flex: 1 1 100%; margin: 0; }
</style>
