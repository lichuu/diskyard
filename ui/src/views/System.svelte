<script lang="ts">
  import { onMount } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import type { components } from '../lib/api.gen';

  type Config = components['schemas']['SystemConfig'];
  type APIKey = components['schemas']['APIKey'];
  type AuditEntry = components['schemas']['AuditEntry'];
  type ActiveAlert = components['schemas']['ActiveAlert'];
  type AlertRoute = components['schemas']['AlertRoute'];

  let subtab = $state<'config' | 'alerts' | 'keys' | 'audit'>('config');
  let cfg = $state<Config | null>(null);
  let shareRootsText = $state('');
  let oidcEnabled = $state(false);
  let oidcName = $state('Pocket ID');
  let oidcIssuer = $state('');
  let oidcClientId = $state('');
  let oidcRedirectUrl = $state('');
  let oidcGroupsText = $state('');
  let oidcSecret = $state('');
  let keys = $state<APIKey[]>([]);
  let audit = $state<AuditEntry[]>([]);
  let activeAlerts = $state<ActiveAlert[]>([]);
  let alertRoutes = $state<AlertRoute[]>([]);

  // Alert Route form
  let arName = $state('Ops ntfy');
  let arKind = $state('ntfy');
  let arEndpoint = $state('https://ntfy.sh/my-diskyard');
  let arSecret = $state('');

  let newKeyName = $state('');
  let newKeyScope = $state('read');
  let mintedToken = $state('');
  let msg = $state('');
  let err = $state('');

  async function load() {
    err = '';
    const [cRes, alRes, kRes, aRes] = await Promise.all([
      api.GET('/api/v1/config'),
      api.GET('/api/v1/alerts'),
      api.GET('/api/v1/keys'),
      api.GET('/api/v1/audit', { params: { query: { limit: 100 } } }),
    ]);
    if (cRes.data) {
      cfg = cRes.data;
      shareRootsText = (cRes.data.shareRoots ?? []).join(', ');
      if (cRes.data.oidc) {
        oidcEnabled = cRes.data.oidc.enabled;
        oidcName = cRes.data.oidc.name || 'SSO';
        oidcIssuer = cRes.data.oidc.issuer || '';
        oidcClientId = cRes.data.oidc.clientId || '';
        oidcRedirectUrl = cRes.data.oidc.redirectUrl || '';
        oidcGroupsText = (cRes.data.oidc.adminGroups ?? []).join(', ');
      }
    }
    if (alRes.data) {
      activeAlerts = alRes.data.active ?? [];
      alertRoutes = alRes.data.routes ?? [];
    }
    if (kRes.data) keys = kRes.data.keys ?? [];
    if (aRes.data) audit = aRes.data.entries ?? [];
  }

  async function saveConfig(e: SubmitEvent) {
    e.preventDefault();
    if (!cfg) return;
    err = '';
    const roots = shareRootsText.split(',').map((s) => s.trim()).filter(Boolean);
    const adminGroups = oidcGroupsText.split(',').map((s) => s.trim()).filter(Boolean);
    const res = await api.PUT('/api/v1/config', {
      body: {
        config: {
          ...cfg,
          shareRoots: roots,
          oidc: {
            enabled: oidcEnabled,
            name: oidcName.trim(),
            issuer: oidcIssuer.trim(),
            clientId: oidcClientId.trim(),
            redirectUrl: oidcRedirectUrl.trim(),
            adminGroups,
            hasSecret: cfg.oidc?.hasSecret ?? false,
          },
        },
        oidcClientSecret: oidcSecret || undefined,
      },
    });
    if (res.error) err = apiErr(res.error);
    else {
      oidcSecret = '';
      msg = 'Unified SQLite configuration saved (no restart required).';
      await load();
    }
  }

  async function saveAlertRoute(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    const res = await api.POST('/api/v1/alerts/routes', {
      body: {
        route: { id: '', name: arName.trim(), kind: arKind, enabled: true, endpoint: arEndpoint.trim(), minLevel: 'warning', hasSecret: false },
        secret: arSecret || undefined,
      },
    });
    if (res.error) err = apiErr(res.error);
    else {
      msg = `Alert destination "${arName}" saved.`;
      arSecret = '';
      await load();
    }
  }

  async function testAlertRoute(id: string) {
    err = '';
    const res = await api.POST('/api/v1/alerts/routes/{id}/test', { params: { path: { id } } });
    if (res.error) err = apiErr(res.error);
    else msg = 'Test notification sent successfully.';
  }

  async function deleteAlertRoute(id: string) {
    const res = await api.DELETE('/api/v1/alerts/routes/{id}', { params: { path: { id } } });
    if (res.error) err = apiErr(res.error);
    else await load();
  }

  async function createKey(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    mintedToken = '';
    const scopes = newKeyScope === 'admin' ? ['admin'] : ['read'];
    const res = await api.POST('/api/v1/keys', { body: { name: newKeyName.trim(), scopes } });
    if (res.error) err = apiErr(res.error);
    else {
      mintedToken = res.data.token;
      newKeyName = '';
      await load();
    }
  }

  async function revokeKey(id: string) {
    const res = await api.DELETE('/api/v1/keys/{id}', { params: { path: { id } } });
    if (res.error) err = apiErr(res.error);
    else await load();
  }

  onMount(load);
</script>

<h1>System</h1>

<div class="subtabs">
  <button class="subtab {subtab === 'config' ? 'active' : ''}" onclick={() => (subtab = 'config')}>Unified Config</button>
  <button class="subtab {subtab === 'alerts' ? 'active' : ''}" onclick={() => (subtab = 'alerts')}>Alerts ({activeAlerts.length})</button>
  <button class="subtab {subtab === 'keys' ? 'active' : ''}" onclick={() => (subtab = 'keys')}>API Keys & MCP ({keys.length})</button>
  <button class="subtab {subtab === 'audit' ? 'active' : ''}" onclick={() => (subtab = 'audit')}>Audit Log ({audit.length})</button>
</div>

{#if err}<div class="notice bad">{err}</div>{/if}
{#if msg}<div class="notice ok">{msg}</div>{/if}

{#if subtab === 'config' && cfg}
  <form class="card stack" onsubmit={saveConfig}>
    <h2>Unified SQLite Configuration</h2>
    <p class="muted" style="margin: 0;">Single source of truth — no split between <code>config.json</code> and <code>settings.json</code>.</p>
    <div class="grid-2">
      <label class="field">Allowed Share Roots (comma-separated)<input type="text" bind:value={shareRootsText} /></label>
      <label class="field">Share Hostname<input type="text" bind:value={cfg.shareHost} placeholder="nas.example.com" /></label>
      <label class="field">Samba Include Path<input type="text" bind:value={cfg.sambaInclude} /></label>
      <label class="field">NFS Exports Path<input type="text" bind:value={cfg.nfsExports} /></label>
    </div>
    <hr style="border: none; border-top: 1px solid var(--border); margin: 4px 0;" />
    <div class="between">
      <h2 style="margin: 0;">Single Sign-On (External OIDC)</h2>
      <label class="check"><input type="checkbox" bind:checked={oidcEnabled} /> Enable OIDC</label>
    </div>
    {#if oidcEnabled}
      <div class="grid-2">
        <label class="field">Provider Label<input type="text" bind:value={oidcName} placeholder="Pocket ID" /></label>
        <label class="field">Issuer URL<input type="text" bind:value={oidcIssuer} placeholder="https://id.example.com" /></label>
        <label class="field">Client ID<input type="text" bind:value={oidcClientId} /></label>
        <label class="field">Redirect URL<input type="text" bind:value={oidcRedirectUrl} placeholder="https://nas.example.com/api/v1/auth/oidc/callback" /></label>
        <label class="field">Admin Groups (comma-separated)<input type="text" bind:value={oidcGroupsText} placeholder="admins, storage-ops" /></label>
        <label class="field">Client Secret ({cfg.oidc?.hasSecret ? 'stored encrypted — leave blank to keep' : 'optional for PKCE public client'})<input type="password" bind:value={oidcSecret} /></label>
      </div>
    {/if}
    <div><button class="btn primary" type="submit" disabled={cfg.declarative}>Save Configuration</button></div>
  </form>
{:else if subtab === 'alerts'}
  <div class="stack">
    <div class="card">
      <h2>Active Alerts</h2>
      {#if activeAlerts.length === 0}
        <p class="muted" style="margin: 0;">All systems healthy — no active alerts.</p>
      {:else}
        <table>
          <thead><tr><th>Level</th><th>Source</th><th>Message</th></tr></thead>
          <tbody>
            {#each activeAlerts as al}
              <tr>
                <td><span class="badge {al.level === 'critical' ? 'bad' : 'warn'}">{al.level}</span></td>
                <td>{al.source}</td>
                <td>{al.message}</td>
              </tr>
            {/each}
          </tbody>
        </table>
      {/if}
    </div>
    <div class="grid-2">
      <div class="card">
        <h2>Notification Destinations</h2>
        <table>
          <thead><tr><th>Name</th><th>Kind</th><th></th></tr></thead>
          <tbody>
            {#each alertRoutes as r}
              <tr>
                <td><strong>{r.name}</strong><div class="muted" style="font-size:12px;"><code>{r.endpoint}</code></div></td>
                <td><code>{r.kind}</code></td>
                <td class="row" style="justify-content: flex-end;">
                  <button class="btn sm" onclick={() => r.id && testAlertRoute(r.id)}>Test</button>
                  <button class="btn danger sm" onclick={() => r.id && deleteAlertRoute(r.id)}>Delete</button>
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
      <form class="card stack" onsubmit={saveAlertRoute}>
        <h2>Add Alert Destination</h2>
        <label class="field">Name<input type="text" bind:value={arName} required /></label>
        <label class="field">Channel
          <select bind:value={arKind}>
            <option value="ntfy">ntfy</option>
            <option value="discord">Discord Webhook</option>
            <option value="slack">Slack Webhook</option>
            <option value="gotify">Gotify</option>
            <option value="telegram">Telegram</option>
            <option value="webhook">Generic Webhook</option>
            <option value="smtp">SMTP Email</option>
          </select>
        </label>
        <label class="field">Endpoint / URL<input type="text" bind:value={arEndpoint} required /></label>
        <label class="field">Token / Password (encrypted at rest)<input type="password" bind:value={arSecret} /></label>
        <div><button class="btn primary" type="submit">Save Destination</button></div>
      </form>
    </div>
  </div>
{:else if subtab === 'keys'}
  {#if mintedToken}
    <div class="notice ok">
      <strong>Copy this API key now (shown once):</strong><br />
      <code>{mintedToken}</code>
    </div>
  {/if}
  <div class="grid-2">
    <div class="card stack">
      <h2>Scoped API Keys & MCP</h2>
      <table>
        <thead><tr><th>Name</th><th>Prefix</th><th>Scopes</th><th></th></tr></thead>
        <tbody>
          {#each keys as k}
            <tr>
              <td><strong>{k.name}</strong></td>
              <td><code>{k.prefix}…</code></td>
              <td>{(k.scopes ?? []).join(', ')}</td>
              <td style="text-align:right;"><button class="btn danger sm" onclick={() => revokeKey(k.id)}>Revoke</button></td>
            </tr>
          {/each}
        </tbody>
      </table>
      <div class="muted" style="font-size: 12px;">
        Connect AI assistants via HTTP MCP at <code>POST /api/v1/mcp</code> with <code>Authorization: Bearer dky_...</code>, or via SSH stdio using <code>diskyard mcp [--allow-changes]</code>.
      </div>
    </div>
    <form class="card stack" onsubmit={createKey}>
      <h2>New API Key</h2>
      <label class="field">Name<input type="text" bind:value={newKeyName} placeholder="mcp-assistant" required /></label>
      <label class="field">Scope
        <select bind:value={newKeyScope}>
          <option value="read">Read-only</option>
          <option value="admin">Full Admin (MCP + Storage + Users)</option>
        </select>
      </label>
      <div><button class="btn primary" type="submit">Create Key</button></div>
    </form>
  </div>
{:else}
  <div class="card">
    <h2>Audit Log</h2>
    <table>
      <thead><tr><th>Time</th><th>Actor</th><th>Action</th><th>Target</th><th>Outcome</th></tr></thead>
      <tbody>
        {#each audit as a}
          <tr>
            <td class="muted" style="font-size:12px;">{a.timestamp.slice(0, 19).replace('T', ' ')}</td>
            <td>{a.actor}</td>
            <td><code>{a.action}</code></td>
            <td>{a.target || '—'}</td>
            <td><span class="badge {a.outcome === 'ok' ? 'ok' : 'bad'}">{a.outcome}</span></td>
          </tr>
        {/each}
      </tbody>
    </table>
  </div>
{/if}
