<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import { buildAlertRouteConfig } from '../lib/helpers';
  import { exportConfigBundle, importConfigBundle } from '../lib/recovery';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import type { components } from '../lib/api.gen';

  type Config = components['schemas']['SystemConfig'];
  type APIKey = components['schemas']['APIKey'];
  type AuditEntry = components['schemas']['AuditEntry'];
  type ActiveAlert = components['schemas']['ActiveAlert'];
  type AlertRoute = components['schemas']['AlertRoute'];

  let { liveTick = 0, liveTopic = '' }: { liveTick?: number; liveTopic?: string } = $props();

  let subtab = $state<'config' | 'alerts' | 'keys' | 'audit'>('config');
  let cfg = $state<Config | null>(null);
  let configDirty = $state(false);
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
  let arChatId = $state('');
  let arSmtpFrom = $state('');
  let arSmtpTo = $state('');
  let arSmtpUser = $state('');
  let arFailEndpoint = $state('');
  let arAppriseTag = $state('');

  let newKeyName = $state('');
  let newKeyScope = $state('read');
  let mintedToken = $state('');
  let msg = $state('');
  let err = $state('');

  // Configuration Backup & Recovery
  let exportingConfig = $state(false);
  let importingConfig = $state(false);
  let importFileName = $state('');
  let importFileText = $state('');
  let redactedSecretsNote = $state<string[]>([]);

  let arEndpointMeta = $derived.by(() => {
    switch (arKind) {
      case 'pushover':
        return {
          endpointLabel: 'Pushover User / Group Key',
          endpointPlaceholder: 'uQiRzpo4DXghDmr9QzzfQu27cmVRsG',
          secretLabel: 'Pushover Application API Token (encrypted at rest)',
        };
      case 'apprise':
        return {
          endpointLabel: 'Apprise Notify Endpoint URL',
          endpointPlaceholder: 'https://apprise.example.com/notify/diskyard',
          secretLabel: 'Token / Basic Auth (optional, encrypted at rest)',
        };
      case 'heartbeat':
        return {
          endpointLabel: 'Heartbeat Ping URL (Gatus / Uptime Kuma / Healthchecks)',
          endpointPlaceholder: 'https://hc-ping.com/00000000-0000-0000-0000-000000000000',
          secretLabel: 'Bearer Token (optional, encrypted at rest)',
        };
      case 'telegram':
        return {
          endpointLabel: 'Bot API sendMessage URL',
          endpointPlaceholder: 'https://api.telegram.org/bot<token>/sendMessage',
          secretLabel: 'Not used for Telegram',
        };
      case 'smtp':
        return {
          endpointLabel: 'SMTP Server (host:port)',
          endpointPlaceholder: 'mail.example.com:587',
          secretLabel: 'SMTP Password (encrypted at rest)',
        };
      default:
        return {
          endpointLabel: 'Endpoint / URL',
          endpointPlaceholder: 'https://ntfy.sh/my-diskyard',
          secretLabel: 'Token / Password (encrypted at rest)',
        };
    }
  });

  function hydrateConfig(data: Config) {
    cfg = data;
    shareRootsText = (data.shareRoots ?? []).join(', ');
    if (data.oidc) {
      oidcEnabled = data.oidc.enabled;
      oidcName = data.oidc.name || 'SSO';
      oidcIssuer = data.oidc.issuer || '';
      oidcClientId = data.oidc.clientId || '';
      oidcRedirectUrl = data.oidc.redirectUrl || '';
      oidcGroupsText = (data.oidc.adminGroups ?? []).join(', ');
    }
    configDirty = false;
  }

  async function load(silent = false) {
    if (!silent) err = '';
    const [cRes, alRes, kRes, aRes] = await Promise.all([
      api.GET('/api/v1/config'),
      api.GET('/api/v1/alerts'),
      api.GET('/api/v1/keys'),
      api.GET('/api/v1/audit', { params: { query: { limit: 100 } } }),
    ]);
    if (cRes.data && (!silent || !configDirty)) {
      hydrateConfig(cRes.data);
    } else if (cRes.error && !silent) {
      err = apiErr(cRes.error);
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
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      oidcSecret = '';
      configDirty = false;
      msg = 'Configuration saved.';
      toast.ok(msg);
      await load();
    }
  }

  async function downloadConfigBackup() {
    err = '';
    msg = '';
    redactedSecretsNote = [];
    exportingConfig = true;
    const res = await exportConfigBundle();
    exportingConfig = false;
    if (res.error || !res.data) {
      err = res.error || 'Failed to export configuration bundle.';
      toast.err(err);
      return;
    }
    const json = JSON.stringify(res.data, null, 2);
    const blob = new Blob([json], { type: 'application/json' });
    const url = URL.createObjectURL(blob);
    const stamp = new Date().toISOString().slice(0, 10);
    const a = document.createElement('a');
    a.href = url;
    a.download = `diskyard-config-${stamp}.json`;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
    if (Array.isArray(res.data.redactedSecrets) && res.data.redactedSecrets.length > 0) {
      redactedSecretsNote = res.data.redactedSecrets;
    }
    msg = `Downloaded configuration backup diskyard-config-${stamp}.json.`;
    toast.ok(msg);
  }

  async function onImportFileChange(e: Event) {
    const input = e.currentTarget as HTMLInputElement;
    const file = input.files?.[0];
    if (!file) {
      importFileName = '';
      importFileText = '';
      return;
    }
    importFileName = file.name;
    importFileText = await file.text();
  }

  async function restoreConfigBackup(e: SubmitEvent) {
    e.preventDefault();
    const form = e.currentTarget as HTMLFormElement | null;
    err = '';
    msg = '';
    if (!importFileText.trim()) {
      err = 'Choose a Diskyard JSON configuration backup file first.';
      toast.err(err);
      return;
    }
    let parsed: unknown;
    try {
      parsed = JSON.parse(importFileText);
    } catch {
      err = 'Selected file is not valid JSON.';
      toast.err(err);
      return;
    }
    const ok = await confirmAction({
      title: `Restore configuration from "${importFileName || 'backup.json'}"?`,
      message: 'This restores system settings, shares, scheduled jobs, alert destinations, remote mounts, and user links from the backup and re-applies SMB/NFS configs.',
      confirmLabel: 'Restore Configuration',
      danger: true,
    });
    if (!ok) return;
    importingConfig = true;
    const res = await importConfigBundle(parsed);
    importingConfig = false;
    if (res.error) {
      err = res.error;
      toast.err(err);
      return;
    }
    importFileName = '';
    importFileText = '';
    form?.reset();
    msg = res.data?.summary || 'Configuration restored and applied.';
    toast.ok(msg);
    redactedSecretsNote = res.data?.counts?.redactedSecrets ?? [];
    for (const w of res.data?.warnings ?? []) toast.warn(w);
    await load();
  }

  async function saveAlertRoute(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    const name = arName.trim();
    const cfgRes = buildAlertRouteConfig(arKind, {
      chatId: arChatId,
      smtpFrom: arSmtpFrom,
      smtpTo: arSmtpTo,
      smtpUsername: arSmtpUser,
      failEndpoint: arFailEndpoint,
      appriseTag: arAppriseTag,
    });
    if (!cfgRes.ok) {
      err = cfgRes.error;
      toast.err(err);
      return;
    }
    const res = await api.POST('/api/v1/alerts/routes', {
      body: {
        route: {
          id: '',
          name,
          kind: arKind,
          enabled: true,
          endpoint: arEndpoint.trim(),
          minLevel: 'warning',
          hasSecret: false,
          config: cfgRes.config,
        },
        secret: arSecret || undefined,
      },
    });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = `Alert destination "${name}" saved.`;
      toast.ok(msg);
      arSecret = '';
      await load();
    }
  }

  async function testAlertRoute(id: string) {
    err = '';
    const res = await api.POST('/api/v1/alerts/routes/{id}/test', { params: { path: { id } } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      msg = 'Test notification sent successfully.';
      toast.ok(msg);
    }
  }

  async function deleteAlertRoute(r: AlertRoute) {
    if (!r.id) return;
    const ok = await confirmAction({
      title: `Delete alert destination "${r.name}"?`,
      message: `Stop sending ${r.kind} notifications to ${r.endpoint}?`,
      confirmLabel: 'Delete Destination',
      danger: true,
    });
    if (!ok) return;
    const res = await api.DELETE('/api/v1/alerts/routes/{id}', { params: { path: { id: r.id } } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Deleted alert destination "${r.name}".`);
      await load();
    }
  }

  async function createKey(e: SubmitEvent) {
    e.preventDefault();
    err = '';
    mintedToken = '';
    const name = newKeyName.trim();
    const scopes = newKeyScope === 'admin' ? ['admin'] : ['read'];
    const res = await api.POST('/api/v1/keys', { body: { name, scopes } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      mintedToken = res.data.token;
      newKeyName = '';
      toast.ok(`API key "${name}" created — copy the token shown once.`);
      await load();
    }
  }

  async function revokeKey(k: APIKey) {
    const ok = await confirmAction({
      title: `Revoke API key "${k.name}"?`,
      message: `Clients and MCP integrations using prefix "${k.prefix}…" will immediately lose access.`,
      confirmLabel: 'Revoke Key',
      danger: true,
    });
    if (!ok) return;
    const res = await api.DELETE('/api/v1/keys/{id}', { params: { path: { id: k.id } } });
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Revoked API key "${k.name}".`);
      await load();
    }
  }

  // Non-destructive SSE live refresh: preserves unsaved config edits and form inputs.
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
      if (!topic || topic === 'config' || topic === 'jobs' || topic === 'storage') {
        untrack(() => void load(true));
      }
    }
  });
</script>

<div class="between" style="margin-bottom: 12px;">
  <h1 style="margin: 0;">System</h1>
  <button class="btn sm" onclick={() => load(false)}>Refresh</button>
</div>

<div class="subtabs">
  <button class="subtab {subtab === 'config' ? 'active' : ''}" onclick={() => (subtab = 'config')}>General</button>
  <button class="subtab {subtab === 'alerts' ? 'active' : ''}" onclick={() => (subtab = 'alerts')}>Alerts ({activeAlerts.length})</button>
  <button class="subtab {subtab === 'keys' ? 'active' : ''}" onclick={() => (subtab = 'keys')}>API Keys & MCP ({keys.length})</button>
  <button class="subtab {subtab === 'audit' ? 'active' : ''}" onclick={() => (subtab = 'audit')}>Audit Log ({audit.length})</button>
</div>

{#if err}<div class="notice bad">{err}</div>{/if}
{#if msg}<div class="notice ok">{msg}</div>{/if}

{#if subtab === 'config' && cfg}
  <div class="stack">
    <form
      class="card stack"
      onsubmit={saveConfig}
      oninput={() => { configDirty = true; }}
      onchange={() => { configDirty = true; }}
    >
      <div class="between">
        <h2 style="margin: 0;">Server Settings</h2>
        {#if configDirty}<span class="badge warn">Unsaved changes</span>{/if}
      </div>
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

    <div class="card stack">
      <div>
        <h2 style="margin: 0 0 4px;">Configuration Backup &amp; Recovery</h2>
        <p class="muted" style="margin: 0; font-size: 12.5px;">
          Export a portable JSON bundle of settings, shares, jobs, alert routes, remote mounts, and user links (secrets are redacted for safety), or restore a saved bundle onto this host.
        </p>
      </div>

      {#if redactedSecretsNote.length > 0}
        <div class="notice" style="margin: 0; border-color: var(--warn); color: var(--warn);">
          Exported bundle excludes encrypted secrets ({redactedSecretsNote.join(', ')}). Re-enter those credentials after restoring on a fresh host.
        </div>
      {/if}

      <div class="grid-2">
        <div class="stack" style="gap: 8px;">
          <strong style="font-size: 13px;">Export Backup</strong>
          <span class="muted" style="font-size: 12.5px;">Download the current Diskyard configuration as a JSON file.</span>
          <div>
            <button class="btn primary sm" type="button" disabled={exportingConfig} onclick={downloadConfigBackup}>
              {exportingConfig ? 'Exporting…' : 'Download JSON Backup'}
            </button>
          </div>
        </div>

        <form class="stack" style="gap: 8px;" onsubmit={restoreConfigBackup}>
          <strong style="font-size: 13px;">Restore Backup</strong>
          <label class="field">Configuration JSON File
            <input type="file" accept=".json,application/json" onchange={onImportFileChange} disabled={cfg.declarative || importingConfig} />
          </label>
          <div class="row">
            <button class="btn danger sm" type="submit" disabled={cfg.declarative || importingConfig || !importFileText}>
              {importingConfig ? 'Restoring…' : 'Restore Configuration'}
            </button>
            {#if importFileName}
              <span class="muted" style="font-size: 12px;">Selected: <code>{importFileName}</code></span>
            {/if}
          </div>
        </form>
      </div>
    </div>
  </div>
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
        <div class="table-wrap"><table class="cards">
          <thead><tr><th>Name</th><th>Kind</th><th></th></tr></thead>
          <tbody>
            {#each alertRoutes as r}
              <tr>
                <td><strong>{r.name}</strong><div class="muted" style="font-size:12px;"><code>{r.endpoint}</code></div></td>
                <td data-label="Kind"><code>{r.kind}</code></td>
                <td class="row actions">
                  <button class="btn sm" onclick={() => r.id && testAlertRoute(r.id)}>Test</button>
                  <button class="btn danger sm" onclick={() => deleteAlertRoute(r)}>Delete</button>
                </td>
              </tr>
            {/each}
          </tbody>
        </table></div>
      </div>
      <form class="card stack" onsubmit={saveAlertRoute}>
        <h2>Add Alert Destination</h2>
        <label class="field">Name<input type="text" bind:value={arName} required /></label>
        <label class="field">Channel
          <select bind:value={arKind}>
            <option value="ntfy">ntfy</option>
            <option value="pushover">Pushover</option>
            <option value="apprise">Apprise</option>
            <option value="heartbeat">Heartbeat (Gatus / Uptime Kuma / Healthchecks)</option>
            <option value="discord">Discord Webhook</option>
            <option value="slack">Slack Webhook</option>
            <option value="gotify">Gotify</option>
            <option value="telegram">Telegram</option>
            <option value="webhook">Generic Webhook</option>
            <option value="smtp">SMTP Email</option>
          </select>
        </label>
        <label class="field">{arEndpointMeta.endpointLabel}<input type="text" bind:value={arEndpoint} placeholder={arEndpointMeta.endpointPlaceholder} required /></label>
        {#if arKind === 'telegram'}
          <label class="field">Chat ID<input type="text" bind:value={arChatId} placeholder="-1001234567890" required /></label>
        {:else if arKind === 'smtp'}
          <label class="field">From<input type="email" bind:value={arSmtpFrom} placeholder="nas@example.com" required /></label>
          <label class="field">To<input type="email" bind:value={arSmtpTo} placeholder="ops@example.com" required /></label>
          <label class="field">Username (optional)<input type="text" bind:value={arSmtpUser} autocomplete="off" /></label>
        {:else if arKind === 'heartbeat'}
          <label class="field">Failure URL (optional)<input type="text" bind:value={arFailEndpoint} placeholder="https://hc-ping.com/…/fail" /></label>
        {:else if arKind === 'apprise'}
          <label class="field">Tag (optional)<input type="text" bind:value={arAppriseTag} /></label>
        {/if}
        {#if arKind !== 'telegram'}
          <label class="field">{arEndpointMeta.secretLabel}<input type="password" bind:value={arSecret} /></label>
        {/if}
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
      <div class="table-wrap"><table class="cards">
        <thead><tr><th>Name</th><th>Prefix</th><th>Scopes</th><th></th></tr></thead>
        <tbody>
          {#each keys as k}
            <tr>
              <td><strong>{k.name}</strong></td>
              <td data-label="Prefix"><code>{k.prefix}…</code></td>
              <td data-label="Scopes">{(k.scopes ?? []).join(', ')}</td>
              <td class="actions"><button class="btn danger sm" onclick={() => revokeKey(k)}>Revoke</button></td>
            </tr>
          {/each}
        </tbody>
      </table></div>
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
    <div class="table-wrap">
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
  </div>
{/if}
