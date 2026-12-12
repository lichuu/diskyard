<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import {
    buildOIDCConfig,
    countOIDCRules,
    defaultOIDCFormState,
    oidcConfigToFormState,
    validateOIDCConfig,
    type OIDCFormState,
  } from '../lib/access';
  import { buildAlertRouteConfig, urlBase64ToUint8Array } from '../lib/helpers';
  import {
    deletePushSubscription,
    exportConfigBundle,
    getVapidPublicKey,
    importConfigBundle,
    savePushSubscription,
    sendTestPush,
  } from '../lib/recovery';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import { clearDirty, confirmDiscard, setDirty, trackDirty } from '../lib/dirty.svelte';
  import AccountsAccessPanel from '../components/AccountsAccessPanel.svelte';
  import type { components } from '../lib/api.gen';

  type Config = components['schemas']['SystemConfig'];
  type APIKey = components['schemas']['APIKey'];
  type AuditEntry = components['schemas']['AuditEntry'];
  type ActiveAlert = components['schemas']['ActiveAlert'];
  type AlertRoute = components['schemas']['AlertRoute'];
  type SessionInfo = components['schemas']['SessionInfo'];

  type SystemTab = 'config' | 'access' | 'alerts' | 'keys' | 'audit';
  let { liveTick, liveTopic, session, refreshSession, tab, onSelectTab }: {
    liveTick: number;
    liveTopic: string;
    session: SessionInfo;
    refreshSession: () => Promise<void>;
    tab?: SystemTab;
    onSelectTab?: (tab: SystemTab) => unknown;
  } = $props();
  const admin = $derived(session.role === 'admin');

  let localSubtab = $state<SystemTab>(untrack(() => admin ? 'config' : 'access'));
  const subtab = $derived(tab ?? localSubtab);
  async function selectSubtab(next: SystemTab) {
    if (next === subtab) return;
    if (onSelectTab) await onSelectTab(next);
    else if (await confirmDiscard()) localSubtab = next;
  }
  let accessRefreshSignal = $state(0);
  let cfg = $state<Config | null>(null);
  let configDirty = $state(false);
  let shareRootsText = $state('');
  let oidcForm = $state<OIDCFormState>(defaultOIDCFormState());
  let oidcSecret = $state('');
  let oidcRuleCounts = $derived(countOIDCRules(buildOIDCConfig(oidcForm, cfg?.oidc)));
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

  // Browser & phone Web Push for this device
  const pushSupported =
    typeof window !== 'undefined' && 'serviceWorker' in navigator && 'PushManager' in window && 'Notification' in window;
  let pushPermission = $state<NotificationPermission>(pushSupported ? Notification.permission : 'default');
  let pushSubscribed = $state(false);
  let pushBusy = $state('');
  let pushNote = $state('');

  async function pushRegistration(): Promise<ServiceWorkerRegistration | undefined> {
    return navigator.serviceWorker.getRegistration('/');
  }

  async function refreshPushState() {
    if (!pushSupported) return;
    pushPermission = Notification.permission;
    try {
      const reg = await pushRegistration();
      pushSubscribed = Boolean(await reg?.pushManager.getSubscription());
    } catch {
      pushSubscribed = false;
    }
  }

  function sameKey(a: ArrayBuffer | null | undefined, b: Uint8Array): boolean {
    if (!a || a.byteLength !== b.byteLength) return false;
    const av = new Uint8Array(a);
    return av.every((v, i) => v === b[i]);
  }

  async function enablePush() {
    if (!pushSupported) return;
    if (!window.isSecureContext) {
      toast.err('Push notifications need the console to be served over HTTPS (or localhost).');
      return;
    }
    pushBusy = 'enable';
    pushNote = '';
    try {
      const permission = await Notification.requestPermission();
      pushPermission = permission;
      if (permission !== 'granted') {
        throw new Error('Notifications are blocked for this site. Allow them in your browser settings and try again.');
      }
      const keyRes = await getVapidPublicKey();
      if (keyRes.error || !keyRes.data?.publicKey) {
        throw new Error(keyRes.error ?? 'Server did not return a VAPID public key.');
      }
      const applicationServerKey = urlBase64ToUint8Array(keyRes.data.publicKey);
      await navigator.serviceWorker.register('/sw.js', { scope: '/' });
      const reg = await navigator.serviceWorker.ready;
      let sub = await reg.pushManager.getSubscription();
      // A subscription made with an older server key can never be delivered to.
      if (sub && !sameKey(sub.options.applicationServerKey, applicationServerKey)) {
        await sub.unsubscribe();
        sub = null;
      }
      sub ??= await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey });
      const saveRes = await savePushSubscription(sub.toJSON());
      if (saveRes.error) {
        await sub.unsubscribe().catch(() => false);
        throw new Error(saveRes.error);
      }
      pushSubscribed = true;
      toast.ok('Push notifications enabled on this device.');
    } catch (e) {
      const text = e instanceof Error ? e.message : String(e);
      pushNote = text;
      toast.err(text);
      await refreshPushState();
    } finally {
      pushBusy = '';
    }
  }

  async function disablePush() {
    if (!pushSupported) return;
    pushBusy = 'disable';
    pushNote = '';
    try {
      const reg = await pushRegistration();
      const sub = await reg?.pushManager.getSubscription();
      if (sub) {
        const endpoint = sub.endpoint;
        await sub.unsubscribe();
        const res = await deletePushSubscription(endpoint);
        if (res.error) throw new Error(`Unsubscribed locally, but the server could not forget this device: ${res.error}`);
      }
      pushSubscribed = false;
      toast.ok('Push notifications disabled on this device.');
    } catch (e) {
      const text = e instanceof Error ? e.message : String(e);
      pushNote = text;
      toast.err(text);
      await refreshPushState();
    } finally {
      pushBusy = '';
    }
  }

  async function testPush() {
    pushBusy = 'test';
    pushNote = '';
    const res = await sendTestPush();
    pushBusy = '';
    if (res.error || !res.data) {
      pushNote = res.error ?? 'Test push failed.';
      toast.err(pushNote);
      return;
    }
    const { sent, pruned, failed, detail } = res.data;
    if (sent + pruned + failed === 0) {
      pushNote = 'No devices are subscribed for your account yet. Enable push on this device first.';
      toast.info(pushNote);
      return;
    }
    const summary = `Test push: ${sent} sent${pruned ? `, ${pruned} expired removed` : ''}${failed ? `, ${failed} failed` : ''}.`;
    pushNote = failed && detail ? `${summary} ${detail}` : summary;
    if (failed) toast.err(summary);
    else toast.ok(summary);
  }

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
    oidcForm = oidcConfigToFormState(data.oidc);
    configDirty = false;
  }

  async function load(silent = false) {
    if (!silent) err = '';
    const [cRes, alRes, kRes, aRes] = await Promise.all([
      api.GET('/api/v1/config'),
      api.GET('/api/v1/alerts'),
      admin ? api.GET('/api/v1/keys') : null,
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
    if (kRes?.data) keys = kRes.data.keys ?? [];
    if (aRes.data) audit = aRes.data.entries ?? [];
    if (!silent) accessRefreshSignal += 1;
  }

  async function saveConfig(e: SubmitEvent) {
    e.preventDefault();
    if (!cfg) return;
    err = '';
    const roots = shareRootsText.split(',').map((s) => s.trim()).filter(Boolean);
    const nextOidc = buildOIDCConfig(oidcForm, cfg.oidc);
    const oidcErr = validateOIDCConfig(nextOidc);
    if (oidcErr) {
      err = oidcErr;
      toast.err(oidcErr);
      return;
    }
    const res = await api.PUT('/api/v1/config', {
      body: {
        config: {
          ...cfg,
          shareRoots: roots,
          oidc: nextOidc,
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
      clearDirty('alert-route');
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
      clearDirty('api-key');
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

  // Discarding unsaved server settings reloads them from the server.
  $effect(() => {
    setDirty('system-config', configDirty, 'the server settings', () => {
      configDirty = false;
      void load();
    });
  });
  $effect(() => () => clearDirty('system-config'));

  // Non-destructive SSE live refresh: preserves unsaved config edits and form inputs.
  let seenTick = -1;
  $effect(() => {
    const tick = liveTick;
    const topic = liveTopic;
    if (seenTick === -1) {
      seenTick = tick;
      untrack(() => {
        void load(false);
        void refreshPushState();
      });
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
  {#if admin}<button class="subtab {subtab === 'config' ? 'active' : ''}" onclick={() => selectSubtab('config')}>General</button>{/if}
  <button class="subtab {subtab === 'access' ? 'active' : ''}" onclick={() => selectSubtab('access')}>Access</button>
  <button class="subtab {subtab === 'alerts' ? 'active' : ''}" onclick={() => selectSubtab('alerts')}>Alerts ({activeAlerts.length})</button>
  {#if admin}<button class="subtab {subtab === 'keys' ? 'active' : ''}" onclick={() => selectSubtab('keys')}>API Keys & MCP ({keys.length})</button>{/if}
  <button class="subtab {subtab === 'audit' ? 'active' : ''}" onclick={() => selectSubtab('audit')}>Audit Log ({audit.length})</button>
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
        <label class="check"><input type="checkbox" bind:checked={oidcForm.enabled} /> Enable OIDC</label>
      </div>
      {#if !oidcForm.enabled && oidcRuleCounts.total > 0}
        <p class="muted" style="margin: 0; font-size: 12.5px;">
          OIDC is currently off. {oidcRuleCounts.total} saved access {oidcRuleCounts.total === 1 ? 'rule' : 'rules'}
          ({oidcRuleCounts.admin} admin, {oidcRuleCounts.viewer} viewer, {oidcRuleCounts.member} member) will be preserved when saving other settings.
        </p>
      {/if}
      {#if oidcForm.enabled}
        <div class="grid-2">
          <label class="field">Provider Label<input type="text" bind:value={oidcForm.name} placeholder="Pocket ID" /></label>
          <label class="field">Issuer URL<input type="text" bind:value={oidcForm.issuer} placeholder="https://id.example.com" /></label>
          <label class="field">Client ID<input type="text" bind:value={oidcForm.clientId} /></label>
          <label class="field">Redirect URL<input type="text" bind:value={oidcForm.redirectUrl} placeholder="https://nas.example.com/api/v1/auth/oidc/callback" /></label>
          <label class="field">Client Secret ({cfg.oidc?.hasSecret ? 'stored encrypted — leave blank to keep' : 'optional for PKCE public client'})<input type="password" bind:value={oidcSecret} /></label>
          <div class="field" style="justify-content: center;">
            <label class="check">
              <input type="checkbox" bind:checked={oidcForm.disablePassword} />
              Disable local password sign-in (SSO only)
            </label>
            <span class="muted" style="font-size: 12px;">
              Requires at least one Admin rule below so administrators cannot be locked out.
            </span>
          </div>
        </div>

        <div class="notice" style="margin: 0; font-size: 12.5px;">
          <strong>Deny by default:</strong> Only provider accounts matching at least one rule below can sign in.
          Enter one rule per line. Empty fields grant no access. Emails match only when verified by the provider.
          Precedence: <strong>Admin</strong> → <strong>Viewer</strong> (read-only console) → <strong>Member</strong> (SMB password self-service).
          Saving OIDC changes signs out active SSO sessions.
        </div>

        <div class="stack" style="gap: 12px;">
          <div class="stack" style="gap: 8px;">
            <div class="between">
              <strong style="font-size: 13px;">Admin Access</strong>
              <span class="muted" style="font-size: 12px;">Full console &amp; server administration ({oidcRuleCounts.admin} {oidcRuleCounts.admin === 1 ? 'rule' : 'rules'})</span>
            </div>
            <div class="grid-2">
              <label class="field">Admin Groups<textarea rows="2" bind:value={oidcForm.adminGroupsText} placeholder="admins"></textarea></label>
              <label class="field">Admin Emails (verified)<textarea rows="2" bind:value={oidcForm.adminEmailsText} placeholder="alice@example.com"></textarea></label>
              <label class="field">Admin Subjects (<code>sub</code> claim)<textarea rows="2" bind:value={oidcForm.adminSubjectsText} placeholder="oidc-subject-id"></textarea></label>
            </div>
          </div>

          <div class="stack" style="gap: 8px;">
            <div class="between">
              <strong style="font-size: 13px;">Viewer Access</strong>
              <span class="muted" style="font-size: 12px;">Read-only console access ({oidcRuleCounts.viewer} {oidcRuleCounts.viewer === 1 ? 'rule' : 'rules'})</span>
            </div>
            <div class="grid-2">
              <label class="field">Viewer Groups<textarea rows="2" bind:value={oidcForm.viewerGroupsText} placeholder="auditors"></textarea></label>
              <label class="field">Viewer Emails (verified)<textarea rows="2" bind:value={oidcForm.viewerEmailsText} placeholder="bob@example.com"></textarea></label>
              <label class="field">Viewer Subjects (<code>sub</code> claim)<textarea rows="2" bind:value={oidcForm.viewerSubjectsText} placeholder="oidc-subject-id"></textarea></label>
            </div>
          </div>

          <div class="stack" style="gap: 8px;">
            <div class="between">
              <strong style="font-size: 13px;">Member Access</strong>
              <span class="muted" style="font-size: 12px;">Self-service SMB password only ({oidcRuleCounts.member} {oidcRuleCounts.member === 1 ? 'rule' : 'rules'})</span>
            </div>
            <div class="grid-2">
              <label class="field">Member Groups<textarea rows="2" bind:value={oidcForm.memberGroupsText} placeholder="family"></textarea></label>
              <label class="field">Member Emails (verified)<textarea rows="2" bind:value={oidcForm.memberEmailsText} placeholder="carol@example.com"></textarea></label>
              <label class="field">Member Subjects (<code>sub</code> claim)<textarea rows="2" bind:value={oidcForm.memberSubjectsText} placeholder="oidc-subject-id"></textarea></label>
            </div>
          </div>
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
{:else if subtab === 'access'}
  <AccountsAccessPanel
    {session}
    hasSSOAdminRule={Boolean(cfg?.oidc?.enabled && oidcRuleCounts.admin > 0)}
    refreshSignal={accessRefreshSignal}
    onSessionMayHaveChanged={refreshSession}
  />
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
    <div class="card stack push-card">
      <div class="between">
        <h2 style="margin: 0;">Browser &amp; Phone Push Notifications</h2>
        {#if !pushSupported}
          <span class="badge">Not supported</span>
        {:else if pushPermission === 'denied'}
          <span class="badge bad">Blocked</span>
        {:else if pushSubscribed}
          <span class="badge ok">On for this device</span>
        {:else}
          <span class="badge">Off</span>
        {/if}
      </div>
      {#if !pushSupported}
        <p class="muted" style="margin: 0;">
          This browser cannot receive Web Push. On iPhone and iPad, add diskyard to the Home Screen first, then open it from there.
        </p>
      {:else}
        <p class="muted" style="margin: 0;">
          Get alerts on this browser or phone even when the console is closed. Each device you enable receives every alert.
        </p>
        {#if pushPermission === 'denied'}
          <p class="muted" style="margin: 0;">Notifications are blocked for this site; allow them in your browser's site settings.</p>
        {/if}
        <div class="row">
          {#if pushSubscribed}
            <button class="btn sm" onclick={disablePush} disabled={pushBusy !== ''}>
              {pushBusy === 'disable' ? 'Disabling…' : 'Disable Push'}
            </button>
          {:else}
            <button class="btn primary sm" onclick={enablePush} disabled={pushBusy !== '' || pushPermission === 'denied'}>
              {pushBusy === 'enable' ? 'Enabling…' : 'Enable Push on This Device'}
            </button>
          {/if}
          <button class="btn sm" onclick={testPush} disabled={pushBusy !== ''}>
            {pushBusy === 'test' ? 'Sending…' : 'Send Test Push'}
          </button>
        </div>
      {/if}
      {#if pushNote}
        <div class="muted" style="font-size: 12.5px;">{pushNote}</div>
      {/if}
    </div>
    {#if admin}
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
      <form class="card stack" onsubmit={saveAlertRoute} use:trackDirty={{ id: 'alert-route', label: 'the new alert destination' }}>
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
    {/if}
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
    <form class="card stack" onsubmit={createKey} use:trackDirty={{ id: 'api-key', label: 'the new API key' }}>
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
