<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import { svgPoints, latestMetricVal } from '../lib/helpers';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import type { components } from '../lib/api.gen';

  type Overview = components['schemas']['OverviewOutBody'];
  type MetricsHistory = components['schemas']['MetricsHistory'];
  type ConnectedClient = components['schemas']['ConnectedClient'];

  let { liveTick = 0 }: { liveTick?: number } = $props();

  let data = $state<Overview | null>(null);
  let metrics = $state<MetricsHistory | null>(null);
  let clients = $state<ConnectedClient[]>([]);
  let range = $state<'1h' | '24h' | '7d' | '30d'>('1h');
  let error = $state('');

  const charts = [
    { key: 'cpu_pct', label: 'CPU Usage', unit: '%', color: '#4c9aff' },
    { key: 'mem_pct', label: 'Memory Usage', unit: '%', color: '#36d399' },
    { key: 'disk_mbps', label: 'Disk Throughput', unit: 'MB/s', color: '#fbbf24' },
    { key: 'net_mbps', label: 'Network Throughput', unit: 'MB/s', color: '#a78bfa' },
  ];

  export async function load(silent = false) {
    if (!silent) error = '';
    const [stRes, mRes, cRes] = await Promise.all([
      api.GET('/api/v1/status'),
      api.GET('/api/v1/metrics/history', { params: { query: { range } } }),
      api.GET('/api/v1/clients'),
    ]);
    if (stRes.error) {
      if (!silent) error = apiErr(stRes.error);
    } else {
      data = stRes.data;
    }
    if (mRes.data) metrics = mRes.data;
    if (cRes.data) clients = cRes.data.clients ?? [];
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
    <select style="width: 90px;" bind:value={range} onchange={() => load(false)}>
      <option value="1h">1h</option>
      <option value="24h">24h</option>
      <option value="7d">7d</option>
      <option value="30d">30d</option>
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
    <h2>Connected Clients ({clients.length})</h2>
    {#if clients.length === 0}
      <p class="muted" style="margin: 0;">No active SMB or NFS client connections.</p>
    {:else}
      <div class="table-wrap">
        <table class="cards">
          <thead><tr><th>Protocol</th><th>User</th><th>Address</th><th>Share</th><th></th></tr></thead>
          <tbody>
            {#each clients as cl}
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
