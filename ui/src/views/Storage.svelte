<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr, fmtBytes } from '../lib/client';
  import { sortReplacementCandidates } from '../lib/helpers';
  import { diskHealthClass, diskHealthLabel, diskUsageLabel, fmtLastScrub, fmtPowerOn } from '../lib/disks';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import type { components } from '../lib/api.gen';

  type Report = components['schemas']['StorageReport'];
  type Pool = components['schemas']['Pool'];
  type PoolMember = components['schemas']['PoolMember'];
  type Plan = components['schemas']['StoragePlan'];
  type RemoteMount = components['schemas']['RemoteMount'];

  let { liveTick = 0, liveTopic = '' }: { liveTick?: number; liveTopic?: string } = $props();

  let subtab = $state<'pools' | 'remotes'>('pools');
  let report = $state<Report | null>(null);
  let mounts = $state<RemoteMount[]>([]);
  let plan = $state<Plan | null>(null);
  let confirmInput = $state('');
  let execLog = $state('');
  let err = $state('');
  let msg = $state('');

  // Explicit disk replacement picker state
  let replacePool = $state<Pool | null>(null);
  let replaceTargetMember = $state('');
  let replaceNewDev = $state('');

  let availableDisks = $derived((report?.disks ?? []).filter((d) => d.available));
  let replaceCandidates = $derived(replacePool ? sortReplacementCandidates(replacePool.members) : []);

  function memberId(m: PoolMember): string {
    return m.path || m.name;
  }

  function memberBadgeClass(state: string): string {
    const s = (state || '').toLowerCase();
    if (s === 'faulted' || s === 'offline' || s === 'unavail' || s === 'removed') return 'bad';
    if (s === 'degraded') return 'warn';
    if (s === 'online') return 'ok';
    return '';
  }

  function openReplacePicker(p: Pool) {
    err = '';
    replacePool = p;
    const sorted = sortReplacementCandidates(p.members);
    replaceTargetMember = sorted.length > 0 ? memberId(sorted[0]) : '';
    const preselected = selectedDevs.length === 1 && availableDisks.some((d) => d.path === selectedDevs[0])
      ? selectedDevs[0]
      : (availableDisks[0]?.path ?? '');
    replaceNewDev = preselected;
  }

  async function submitReplacePlan(e: SubmitEvent) {
    e.preventDefault();
    if (!replacePool) return;
    if (!replaceTargetMember) {
      err = 'Select the pool member disk you want to replace.';
      toast.err(err);
      return;
    }
    if (!replaceNewDev) {
      err = 'Select an available replacement disk.';
      toast.err(err);
      return;
    }
    const ok = await requestPlan('replace_disk', replacePool.kind, replacePool.name, [replaceNewDev], replaceTargetMember, replacePool.mountpoint ?? '');
    if (ok) {
      replacePool = null;
    }
  }

  // Create Pool form
  let poolName = $state('archive');
  let poolKind = $state('zfs');
  let poolLayout = $state('mirror');
  let selectedDevs = $state<string[]>([]);

  // Remote Mount form
  let rmName = $state('nas2-archive');
  let rmProto = $state<'nfs' | 'smb'>('nfs');
  let rmSource = $state('192.0.2.50:/srv/archive');
  let rmPoint = $state('/mnt/nas2');
  let rmUser = $state('');
  let rmPass = $state('');

  async function load(silent = false) {
    if (!silent) err = '';
    const [stRes, rmRes] = await Promise.all([
      api.GET('/api/v1/storage'),
      api.GET('/api/v1/remotes'),
    ]);
    if (stRes.error) {
      if (!silent) err = apiErr(stRes.error);
    } else {
      report = stRes.data;
    }
    if (rmRes.data) mounts = rmRes.data.mounts ?? [];
  }

  function toggleDev(path: string) {
    if (selectedDevs.includes(path)) selectedDevs = selectedDevs.filter((d) => d !== path);
    else selectedDevs = [...selectedDevs, path];
  }

  async function requestPlan(
    action: string,
    kind: string,
    pool: string,
    devices: string[],
    targetMember = '',
    mountpoint = '',
  ): Promise<boolean> {
    err = '';
    execLog = '';
    confirmInput = '';
    const res = await api.POST('/api/v1/storage/plan', {
      body: {
        action,
        kind,
        pool,
        layout: poolLayout,
        devices,
        targetMember: targetMember || undefined,
        mountpoint: mountpoint || undefined,
      },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
      return false;
    }
    plan = res.data;
    return true;
  }

  async function executePlan() {
    if (!plan) return;
    err = '';
    const summary = plan.summary;
    const res = await api.POST('/api/v1/storage/execute', {
      body: { planId: plan.planId, confirmPhrase: confirmInput.trim() },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
      return;
    }
    execLog = res.data.log;
    plan = null;
    replacePool = null;
    selectedDevs = [];
    toast.ok(`Executed storage plan: ${summary}`);
    await load();
  }

  async function addRemoteMount(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    msg = '';
    const res = await api.POST('/api/v1/remotes', {
      body: {
        mount: { id: '', name: rmName.trim(), protocol: rmProto, source: rmSource.trim(), mountpoint: rmPoint.trim(), username: rmUser.trim(), mounted: false },
        password: rmPass || undefined,
      },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Mounted ${rmSource} at ${rmPoint}.`;
      toast.ok(msg);
      rmPass = '';
      await load();
    }
  }

  async function deleteRemoteMount(m: RemoteMount) {
    if (!m.id) return;
    const ok = await confirmAction({
      title: `Remove remote mount "${m.name}"?`,
      message: `Unmount ${m.mountpoint} (${m.source}) and remove its saved configuration?`,
      confirmLabel: 'Remove Mount',
      danger: true,
    });
    if (!ok) return;
    const res = await api.DELETE('/api/v1/remotes/{id}', { params: { path: { id: m.id } } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Removed remote mount "${m.name}".`);
      await load();
    }
  }

  // Non-destructive live refresh: never clobbers open Storage Plan modal, confirmInput, or form fields.
  let seenTick = -1;
  $effect(() => {
    const tick = liveTick;
    const topic = liveTopic;
    if (seenTick === -1) {
      seenTick = tick;
      untrack(() => void load(false));
      return;
    }
    if (tick !== seenTick) {
      seenTick = tick;
      if (!topic || topic === 'storage' || topic === 'config') {
        untrack(() => void load(true));
      }
    }
  });
</script>

<div class="between" style="margin-bottom: 12px;">
  <h1 style="margin: 0;">Storage & Mounts</h1>
  <button class="btn sm" onclick={() => load(false)}>Rescan</button>
</div>

<div class="subtabs">
  <button class="subtab {subtab === 'pools' ? 'active' : ''}" onclick={() => (subtab = 'pools')}>Disks & Pools</button>
  <button class="subtab {subtab === 'remotes' ? 'active' : ''}" onclick={() => (subtab = 'remotes')}>Remote Mounts ({mounts.length})</button>
</div>

{#if err}<div class="notice bad">{err}</div>{/if}
{#if msg}<div class="notice ok">{msg}</div>{/if}

{#if subtab === 'pools'}
  {#if execLog}
    <div class="card" style="margin-bottom: 16px;">
      <div class="between" style="margin-bottom: 8px;">
        <h2 style="margin: 0;">Execution Log</h2>
        <button class="btn sm" type="button" onclick={() => (execLog = '')}>Dismiss</button>
      </div>
      <pre>{execLog}</pre>
    </div>
  {/if}

  {#if replacePool}
    <form class="card stack" style="margin-bottom: 16px; border-color: var(--warn);" onsubmit={submitReplacePlan}>
      <div class="between">
        <div>
          <h2 style="margin: 0 0 2px;">Replace Disk — {replacePool.name}</h2>
          <div class="muted" style="font-size: 12.5px;">
            Choose the exact {replacePool.kind.toUpperCase()} member to replace (unhealthy members listed first) and the new replacement disk.
          </div>
        </div>
        <button class="btn sm" type="button" onclick={() => (replacePool = null)}>Close</button>
      </div>

      <div class="stack" style="gap: 8px;">
        <div class="muted" style="font-size: 12.5px; font-weight: 600;">1. Member to Replace</div>
        {#each replaceCandidates as m}
          {@const id = memberId(m)}
          {@const totalErrs = (m.readErr ?? 0) + (m.writeErr ?? 0) + (m.cksumErr ?? 0)}
          <label
            class="row"
            style="padding: 8px 10px; border: 1px solid {replaceTargetMember === id ? 'var(--accent)' : 'var(--border)'}; border-radius: 8px; cursor: pointer; background: {replaceTargetMember === id ? 'var(--accent-bg)' : 'var(--bg)'};"
          >
            <input
              type="radio"
              name="replace-target-member"
              value={id}
              bind:group={replaceTargetMember}
              required
            />
            <strong>{m.name}</strong>
            {#if m.path && m.path !== m.name}
              <code class="muted">{m.path}</code>
            {/if}
            <span class="badge {memberBadgeClass(m.state)}">{m.state || 'unknown'}</span>
            {#if totalErrs > 0}
              <span class="badge bad">R:{m.readErr} W:{m.writeErr} C:{m.cksumErr}</span>
            {/if}
          </label>
        {/each}
      </div>

      <div class="stack" style="gap: 8px;">
        <div class="muted" style="font-size: 12.5px; font-weight: 600;">2. Replacement Physical Disk</div>
        {#if availableDisks.length === 0}
          <div class="notice bad" style="margin: 0;">
            No unused physical disks available. Attach a spare disk or wipe an unused disk before planning a replacement.
          </div>
        {:else}
          <label class="field">Available Disk
            <select bind:value={replaceNewDev} required>
              {#each availableDisks as d}
                <option value={d.path}>
                  {d.name} ({d.path}) — {fmtBytes(d.sizeBytes)}{d.model ? ` · ${d.model}` : ''}{d.serial ? ` · S/N ${d.serial}` : ''} [{diskHealthLabel(d)}]
                </option>
              {/each}
            </select>
          </label>
        {/if}
      </div>

      <div class="row">
        <button
          class="btn danger"
          type="submit"
          disabled={!replaceTargetMember || !replaceNewDev || availableDisks.length === 0}
        >
          Plan Disk Replacement
        </button>
        <button class="btn" type="button" onclick={() => (replacePool = null)}>Cancel</button>
      </div>
    </form>
  {/if}

  {#if plan}
    <div class="card stack" style="margin-bottom: 16px; border-color: var(--warn);">
      <div class="between">
        <h2 style="margin: 0;">Storage Plan Preview — {plan.summary}</h2>
        <span class="badge {plan.destructive ? 'bad' : 'ok'}">{plan.destructive ? 'DESTRUCTIVE' : 'NON-DESTRUCTIVE'}</span>
      </div>
      {#each plan.warnings ?? [] as w}
        <div class="notice bad" style="margin:0;">{w}</div>
      {/each}
      <pre>{(plan.steps ?? []).map((s) => `# ${s.description}\n${s.program} ${(s.args ?? []).join(' ')}`).join('\n\n')}</pre>
      <div class="row">
        <input type="text" style="max-width: 280px;" bind:value={confirmInput} placeholder={`Type "${plan.confirmPhrase}" to execute`} />
        <button class="btn {plan.destructive ? 'danger' : 'primary'}" disabled={confirmInput.trim() !== plan.confirmPhrase} onclick={executePlan}>Execute Plan</button>
        <button class="btn" onclick={() => (plan = null)}>Cancel</button>
      </div>
    </div>
  {/if}

  {#if report}
    <div class="stack">
      <div class="card">
        <h2>Pools & Arrays</h2>
        <div class="table-wrap">
          <table class="cards">
            <thead><tr><th>Pool</th><th>Kind</th><th>Layout</th><th>Usage</th><th>State</th><th>Last scrub</th><th></th></tr></thead>
            <tbody>
              {#each report.pools ?? [] as p}
                <tr>
                  <td><strong>{p.name}</strong><div class="muted" style="font-size:12px;"><code>{p.mountpoint || ''}</code> · {(p.members ?? []).map((m) => m.name).join(', ')}</div></td>
                  <td data-label="Kind">{p.kind.toUpperCase()}</td>
                  <td data-label="Layout">{p.layout || '—'}</td>
                  <td data-label="Usage">{fmtBytes(p.usedBytes)} / {fmtBytes(p.sizeBytes)}</td>
                  <td data-label="State"><span class="badge {p.state === 'online' ? 'ok' : 'bad'}">{p.state}</span></td>
                  <td data-label="Last scrub" style="font-size: 12.5px;">{fmtLastScrub(p.lastScrub)}</td>
                  <td class="row actions">
                    {#if p.canSync}
                      <button class="btn primary sm" onclick={() => requestPlan('sync_array', p.kind, p.name, [])}>Sync</button>
                    {/if}
                    {#if p.canScrub}
                      <button class="btn sm" onclick={() => requestPlan('scrub_pool', p.kind, p.name, [])}>Scrub</button>
                    {/if}
                    {#if selectedDevs.length > 0 && p.canModify}
                      <button class="btn sm" onclick={() => requestPlan('add_disk', p.kind, p.name, selectedDevs, '', p.mountpoint ?? '')}>Add ({selectedDevs.length})</button>
                    {/if}
                    {#if (p.members ?? []).length > 0 && ['zfs', 'btrfs', 'mdadm'].includes(p.kind)}
                      <button class="btn danger sm" onclick={() => openReplacePicker(p)}>
                        Replace Disk
                      </button>
                    {/if}
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      </div>

      <div class="card">
        <div class="between" style="margin-bottom: 10px;">
          <h2 style="margin: 0;">Physical Disks</h2>
          <div class="row">
            <input type="text" style="width: 115px;" bind:value={poolName} placeholder="pool name" />
            <select style="width: 90px;" bind:value={poolKind}>
              <option value="zfs">ZFS</option>
              <option value="btrfs">Btrfs</option>
              <option value="mdadm">mdadm</option>
              <option value="lvm">LVM</option>
            </select>
            <select style="width: 105px;" bind:value={poolLayout}>
              <option value="mirror">mirror</option>
              <option value="raidz1">raidz1</option>
              <option value="raidz2">raidz2</option>
              <option value="single">single</option>
            </select>
            <button class="btn primary sm" disabled={selectedDevs.length === 0} onclick={() => requestPlan('create_pool', poolKind, poolName, selectedDevs)}>
              Plan Pool ({selectedDevs.length})
            </button>
          </div>
        </div>
        <div class="table-wrap">
          <table class="cards">
            <thead><tr><th></th><th>Device</th><th>Model</th><th>Size</th><th>Temp</th><th>Powered on</th><th>Health</th><th>Usage</th><th></th></tr></thead>
            <tbody>
              {#each report.disks ?? [] as d}
                <tr>
                  <td class="pick">
                    {#if d.available}
                      <input type="checkbox" aria-label={`Select ${d.name}`} checked={selectedDevs.includes(d.path)} onchange={() => toggleDev(d.path)} />
                    {/if}
                  </td>
                  <td>
                    <strong>{d.name}</strong>
                    <div class="muted" style="font-size:12px;"><code>{d.path}</code></div>
                    {#if d.byId}<div class="muted" style="font-size:12px; overflow-wrap:anywhere;"><code>{d.byId}</code></div>{/if}
                  </td>
                  <td data-label="Model">
                    {d.model || '—'}
                    {#if d.serial}<div class="muted" style="font-size:12px;">S/N {d.serial}</div>{/if}
                  </td>
                  <td data-label="Size">{fmtBytes(d.sizeBytes)}</td>
                  <td data-label="Temp">{d.tempC != null ? `${d.tempC}°C` : '—'}</td>
                  <td data-label="Powered on">{fmtPowerOn(d.powerHours)}</td>
                  <td data-label="Health">
                    <span class="badge {diskHealthClass(d.health)}">{diskHealthLabel(d)}</span>
                    {#if d.healthNote}<div class="muted" style="font-size:12px;">{d.healthNote}</div>{/if}
                    {#if d.lastSelfTest}<div class="muted" style="font-size:12px;">Last self-test: {d.lastSelfTest}</div>{/if}
                  </td>
                  <td data-label="Usage">{diskUsageLabel(d)}</td>
                  <td class="actions">
                    {#if d.available}
                      <button class="btn danger sm" onclick={() => requestPlan('wipe_disk', 'disk', '', [d.path])}>Wipe</button>
                    {/if}
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      </div>
    </div>
  {/if}
{:else}
  <div class="grid-2">
    <div class="card">
      <h2>Mounted Remote Folders</h2>
      <div class="table-wrap">
        <table class="cards">
          <thead><tr><th>Name</th><th>Source</th><th>Mountpoint</th><th>Status</th><th></th></tr></thead>
          <tbody>
            {#each mounts as m}
              <tr>
                <td><strong>{m.name}</strong></td>
                <td data-label="Source"><code>{m.source}</code></td>
                <td data-label="Mountpoint"><code>{m.mountpoint}</code></td>
                <td data-label="Status"><span class="badge {m.mounted ? 'ok' : 'bad'}">{m.status || (m.mounted ? 'mounted' : 'disconnected')}</span></td>
                <td class="actions"><button class="btn danger sm" onclick={() => deleteRemoteMount(m)}>Remove</button></td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    </div>
    <form class="card stack" onsubmit={addRemoteMount}>
      <h2>Mount SMB / NFS Folder</h2>
      <label class="field">Name<input type="text" bind:value={rmName} required /></label>
      <label class="field">Protocol
        <select bind:value={rmProto}>
          <option value="nfs">NFS</option>
          <option value="smb">SMB / CIFS</option>
        </select>
      </label>
      <label class="field">Remote Source<input type="text" bind:value={rmSource} required /></label>
      <label class="field">Local Mountpoint<input type="text" bind:value={rmPoint} required /></label>
      {#if rmProto === 'smb'}
        <label class="field">SMB Username (optional)<input type="text" bind:value={rmUser} /></label>
        <label class="field">SMB Password<input type="password" bind:value={rmPass} /></label>
      {/if}
      <div><button class="btn primary" type="submit">Mount Folder</button></div>
    </form>
  </div>
{/if}
