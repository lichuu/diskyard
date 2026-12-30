<script lang="ts">
  import DocsLink from '../components/DocsLink.svelte';
  import { answerOrder } from '../lib/latest';
  import { untrack } from 'svelte';
  import { api, apiErr, requestError } from '../lib/client';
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
  import { confirmAction, submitOnce, toast, uiState } from '../lib/ui.svelte';
  import { alertHref, revealOf } from '../lib/attention';
  import { agoWords } from '../lib/people';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import { clearDirty, confirmDiscard, setDirty, trackDirty } from '../lib/dirty.svelte';
  import { DESTINATION_KINDS, destinationHealth, destinationKind, scopeWords } from '../lib/system';
  import AccountsAccessPanel from '../components/AccountsAccessPanel.svelte';
  import MoreMenu from '../components/MoreMenu.svelte';
  import AlertLimitsForm from '../components/AlertLimitsForm.svelte';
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
  const RULE_GROUPS = [
    { who: 'Admins', groups: 'adminGroupsText', emails: 'adminEmailsText', subjects: 'adminSubjectsText', example: 'admins' },
    { who: 'Viewers', groups: 'viewerGroupsText', emails: 'viewerEmailsText', subjects: 'viewerSubjectsText', example: 'viewers' },
    { who: 'Members', groups: 'memberGroupsText', emails: 'memberEmailsText', subjects: 'memberSubjectsText', example: 'family' },
  ] as const;
  let keys = $state<APIKey[]>([]);
  let audit = $state<AuditEntry[]>([]);
  let openAudit = $state<Record<number, boolean>>({});

  function toggleAudit(id: number) {
    openAudit = { ...openAudit, [id]: !openAudit[id] };
  }

  function auditLineClick(e: MouseEvent, id: number) {
    const target = e.target as Element | null;
    if (target?.closest('button, a, input, select, textarea, label, summary')) return;
    if (window.getSelection()?.toString()) return;
    toggleAudit(id);
  }

  function exactTime(iso: string): string {
    const t = Date.parse(iso);
    return Number.isFinite(t) ? new Date(t).toLocaleString() : iso;
  }
  let activeAlerts = $state<ActiveAlert[]>([]);
  let alertRoutes = $state<AlertRoute[]>([]);
  let alertSettings = $state<components['schemas']['AlertSettings'] | null>(null);

  // Alert destination form: closed, new (''), or editing a saved destination (its id).
  let routeForm = $state<string | null>(null);
  let editingRoute = $derived(routeForm ? alertRoutes.find((r) => r.id === routeForm) ?? null : null);
  let arName = $state('');
  let arEnabled = $state(true);
  let arKind = $state('ntfy');
  let arEndpoint = $state('');
  let arMeta = $derived(destinationKind(arKind));
  // A saved secret address is not sent back; left blank, the server keeps it.
  let keepEndpoint = $derived(Boolean(editingRoute?.secretFields?.includes('endpoint')) && editingRoute?.kind === arKind);
  let arSecret = $state('');
  let arChatId = $state('');
  let arSmtpFrom = $state('');
  let arSmtpTo = $state('');
  let arSmtpUser = $state('');
  let arFailEndpoint = $state('');
  let arAppriseTag = $state('');
  let arAppriseUrls = $state('');
  let arPushoverApiUrl = $state('');

  let keyForm = $state(false);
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

  function hydrateConfig(data: Config) {
    cfg = data;
    shareRootsText = (data.shareRoots ?? []).join(', ');
    oidcForm = oidcConfigToFormState(data.oidc);
    configDirty = false;
  }

  const loadOrder = answerOrder();
  async function load(silent = false) {
    if (!silent) {
      err = '';
      loadOrder.forget();
    }
    const newest = loadOrder.ask();
    const [cRes, alRes, kRes, aRes] = await Promise.all([
      api.GET('/api/v1/config').catch(requestError),
      api.GET('/api/v1/alerts').catch(requestError),
      admin ? api.GET('/api/v1/keys').catch(requestError) : null,
      api.GET('/api/v1/audit', { params: { query: { limit: 100 } } }).catch(requestError),
    ]);
    if (!silent) accessRefreshSignal += 1;
    if (!newest()) return;
    if (cRes.data && !configDirty) {
      hydrateConfig(cRes.data);
    } else if (cRes.error && !silent) {
      err = apiErr(cRes.error);
    }
    if (alRes.data) {
      activeAlerts = alRes.data.active ?? [];
      alertRoutes = alRes.data.routes ?? [];
      alertSettings = alRes.data.settings ?? null;
    }
    if (kRes?.data) keys = kRes.data.keys ?? [];
    if (aRes.data) audit = aRes.data.entries ?? [];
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
    }).catch(requestError);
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
    toast.ok(`Downloaded diskyard-config-${stamp}.json.`);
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
      title: `Restore settings from "${importFileName || 'backup.json'}"?`,
      message: 'Settings, shares, scheduled jobs, alert destinations, remote mounts and user links are set back to what the file holds.',
      confirmLabel: 'Restore',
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

  // Counts the destination forms opened, so a late save leaves a newer one.
  let routeFormNumber = 0;

  async function saveAlertRoute(e: SubmitEvent) {
    e.preventDefault();
    const number = routeFormNumber;
    err = '';
    const name = arName.trim();
    const editing = editingRoute;
    const cfgRes = buildAlertRouteConfig(arKind, {
      chatId: arChatId,
      smtpFrom: arSmtpFrom,
      smtpTo: arSmtpTo,
      smtpUsername: arSmtpUser,
      failEndpoint: arFailEndpoint,
      appriseTag: arAppriseTag,
      appriseUrls: arAppriseUrls,
      pushoverApiUrl: arPushoverApiUrl,
    }, editing?.kind === arKind ? editing.config : undefined);
    if (!cfgRes.ok) {
      err = cfgRes.error;
      toast.err(err);
      return;
    }
    const res = await api.POST('/api/v1/alerts/routes', {
      body: {
        route: {
          id: editing?.id ?? '',
          name,
          kind: arKind,
          enabled: arEnabled,
          endpoint: arEndpoint.trim(),
          minLevel: editing?.minLevel ?? 'warning',
          hasSecret: false,
          config: cfgRes.config,
        },
        secret: arSecret || undefined,
      },
    }).catch(requestError);
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok(`Saved "${name}".`);
      if (number === routeFormNumber) {
        clearDirty('alert-route');
        arSecret = '';
        routeForm = null;
      }
      await load();
    }
  }

  async function openRouteForm(r: AlertRoute | null) {
    if (routeForm !== null && !(await confirmDiscard(['alert-route']))) return;
    clearDirty('alert-route');
    routeFormNumber++;
    const c = r?.config ?? {};
    arName = r?.name ?? '';
    arEnabled = r?.enabled ?? true;
    arKind = r?.kind ?? 'ntfy';
    arEndpoint = r?.secretFields?.includes('endpoint') ? '' : r?.endpoint ?? '';
    arSecret = '';
    arChatId = c.chatId ?? '';
    arSmtpFrom = c.from ?? '';
    arSmtpTo = c.to ?? '';
    arSmtpUser = c.username ?? '';
    arFailEndpoint = c.failEndpoint ?? '';
    arAppriseTag = c.tag ?? '';
    arAppriseUrls = '';
    arPushoverApiUrl = '';
    routeForm = r?.id ?? '';
  }

  async function closeRouteForm() {
    if (!(await confirmDiscard(['alert-route']))) return;
    clearDirty('alert-route');
    routeForm = null;
  }

  async function closeKeyForm() {
    if (!(await confirmDiscard(['api-key']))) return;
    clearDirty('api-key');
    keyForm = false;
  }

  function routeAction(r: AlertRoute, id: string) {
    if (id === 'edit') void openRouteForm(r);
    else if (id === 'delete') void deleteAlertRoute(r);
  }

  async function onPushPick(id: string) {
    if (id === 'test') await testPush();
    else if (id === 'off') await disablePush();
  }

  let testingRoutes = $state<Record<string, boolean>>({});
  async function testAlertRoute(id: string) {
    if (testingRoutes[id]) return;
    testingRoutes[id] = true;
    err = '';
    const res = await api.POST('/api/v1/alerts/routes/{id}/test', { params: { path: { id } } }).catch(requestError);
    delete testingRoutes[id];
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      toast.ok('Test sent.');
    }
  }

  async function deleteAlertRoute(r: AlertRoute) {
    if (!r.id) return;
    const ok = await confirmAction({
      title: `Delete "${r.name}"?`,
      message: 'Alerts stop going there.',
      confirmLabel: 'Delete',
      danger: true,
    });
    if (!ok) return;
    const res = await api.DELETE('/api/v1/alerts/routes/{id}', { params: { path: { id: r.id } } }).catch(requestError);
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
    const res = await api.POST('/api/v1/keys', { body: { name, scopes } }).catch(requestError);
    if (res.error) {
      err = apiErr(res.error);
      toast.err(err);
    } else {
      mintedToken = res.data.token;
      newKeyName = '';
      newKeyScope = 'read';
      clearDirty('api-key');
      keyForm = false;
      toast.ok(`API key "${name}" created. Copy it now.`);
      await load();
    }
  }

  async function revokeKey(k: APIKey) {
    const ok = await confirmAction({
      title: `Revoke API key "${k.name}"?`,
      message: `Anything using the key that starts "${k.prefix}…" stops working at once.`,
      confirmLabel: 'Revoke',
      danger: true,
    });
    if (!ok) return;
    const res = await api.DELETE('/api/v1/keys/{id}', { params: { path: { id: k.id } } }).catch(requestError);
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
      oidcSecret = '';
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

<div class="page-head head">
  <h1>System</h1>
  <div class="head-acts">
    <button class="btn sm" onclick={() => load(false)}>Refresh</button>
    <DocsLink section="system" label="System" />
  </div>
</div>

<div class="subtabs">
  {#if admin}<button class="subtab {subtab === 'config' ? 'active' : ''}" onclick={() => selectSubtab('config')}>Settings</button>{/if}
  <button class="subtab {subtab === 'access' ? 'active' : ''}" onclick={() => selectSubtab('access')}>Accounts</button>
  <button class="subtab {subtab === 'alerts' ? 'active' : ''}" onclick={() => selectSubtab('alerts')}>Alerts</button>
  {#if admin}<button class="subtab {subtab === 'keys' ? 'active' : ''}" onclick={() => selectSubtab('keys')}>API keys</button>{/if}
  <button class="subtab {subtab === 'audit' ? 'active' : ''}" onclick={() => selectSubtab('audit')}>History</button>
</div>

{#snippet serverLinks()}
  <p class="small flat links">
    <a href="/api/docs" target="_blank">API reference</a>
    <a href="/metrics" target="_blank">Prometheus metrics</a>
  </p>
{/snippet}

{#if err}<div class="notice bad" role="alert">{err}</div>{/if}
{#if msg}<div class="notice ok">{msg}</div>{/if}

{#if subtab === 'config' && cfg}
  <div class="stack">
    <form
      class="card stack"
      onsubmit={submitOnce(saveConfig)}
      oninput={() => { configDirty = true; }}
      onchange={() => { configDirty = true; }}
    >
      <div class="card-top">
        <h2>Server</h2>
        {#if configDirty}<span class="badge state hold">Not saved</span>{:else}<span class="muted small">Diskyard {session.version}</span>{/if}
      </div>
      {#if cfg.declarative}<p class="muted small flat">Set by the server's config file.</p>{/if}
      <div class="grid-2">
        <label class="field">Server address for shares<input type="text" bind:value={cfg.shareHost} placeholder="nas.example.com" /></label>
        <label class="field">Folders that can be shared<input type="text" bind:value={shareRootsText} placeholder="/mnt, /srv" /></label>
      </div>
      <details class="reveal">
        <summary>Single sign-on: {oidcForm.enabled ? `on${oidcForm.name ? `, ${oidcForm.name}` : ''}` : 'off'}</summary>
        <div class="stack sso">
          <label class="tick"><input type="checkbox" bind:checked={oidcForm.enabled} /><span>Single sign-on (OIDC)</span></label>
          {#if oidcForm.enabled}
            <div class="grid-2">
              <label class="field">Provider name<input type="text" bind:value={oidcForm.name} placeholder="Pocket ID" /></label>
              <label class="field">Issuer URL<input type="text" bind:value={oidcForm.issuer} placeholder="https://id.example.com" /></label>
              <label class="field">Client ID<input type="text" bind:value={oidcForm.clientId} /></label>
              <label class="field">Client secret<input type="password" bind:value={oidcSecret} placeholder={cfg.oidc?.hasSecret ? 'Saved' : ''} /></label>
              <label class="field">Redirect URL<input type="text" bind:value={oidcForm.redirectUrl} placeholder="https://nas.example.com/api/v1/auth/oidc/callback" /></label>
            </div>
            <label class="tick">
              <input type="checkbox" bind:checked={oidcForm.disablePassword} />
              <span>Disable password sign-in</span>
            </label>
            {#each RULE_GROUPS as g (g.who)}
              <div class="well">
                <span class="well-name">{g.who}</span>
                <div class="rule-fields">
                  <label class="field">Groups<textarea rows="2" aria-label="{g.who}: groups" bind:value={oidcForm[g.groups]} placeholder={`${g.example}\nnas-${g.example}`}></textarea></label>
                  <label class="field">Verified emails<textarea rows="2" aria-label="{g.who}: verified emails" bind:value={oidcForm[g.emails]} placeholder={`${g.example}@example.com\nnas@example.com`}></textarea></label>
                  <label class="field">Subjects (sub)<textarea rows="2" aria-label="{g.who}: subjects" bind:value={oidcForm[g.subjects]}></textarea></label>
                </div>
              </div>
            {/each}
            <p class="small flat">Saving signs out everyone signed in with single sign-on.</p>
          {/if}
        </div>
      </details>
      <div><button class="btn primary" type="submit" disabled={cfg.declarative}>Save</button></div>
    </form>

    <section class="card stack" aria-labelledby="sys-backup">
      <h2 id="sys-backup">Settings backup</h2>
      {#if redactedSecretsNote.length > 0}
        <div class="notice warn-note">Not in the file: {redactedSecretsNote.join(', ')}. Enter them again after a restore.</div>
      {/if}
      <div class="card-acts">
        <button class="btn primary" type="button" disabled={exportingConfig} onclick={downloadConfigBackup}>
          {exportingConfig ? 'Downloading…' : 'Download backup'}
        </button>
      </div>
      <details class="reveal">
        <summary>Restore from a backup file</summary>
        <form class="row" onsubmit={restoreConfigBackup}>
          <label class="field grow">Backup file
            <input type="file" accept=".json,application/json" onchange={onImportFileChange} disabled={cfg.declarative || importingConfig} />
          </label>
          <button class="btn" type="submit" disabled={cfg.declarative || importingConfig || !importFileText}>
            {importingConfig ? 'Restoring…' : 'Restore'}
          </button>
        </form>
      </details>
    </section>
  </div>
{:else if subtab === 'access'}
  <AccountsAccessPanel
    {session}
    hasSSOAdminRule={Boolean(cfg?.oidc?.enabled && oidcRuleCounts.admin > 0)}
    refreshSignal={accessRefreshSignal}
    onSessionMayHaveChanged={refreshSession}
  />
  <!-- The API keys tab is for admins; a viewer finds the same two links here. -->
  {#if !admin}<div class="apart">{@render serverLinks()}</div>{/if}
{:else if subtab === 'alerts'}
  <div class="stack">
    <section class="card stack" aria-labelledby="sys-now">
      <div class="card-top">
        <h2 id="sys-now">Alerts now</h2>
        {#if activeAlerts.length === 0}<span class="badge state on">All clear</span>{/if}
      </div>
      {#if activeAlerts.length > 0}
        <ul class="alert-rows" aria-labelledby="sys-now">
          {#each activeAlerts as al (al.key)}
            <li>
              <a class="link-row" href={alertHref(al)} onclick={() => (uiState.reveal = revealOf(al.key) ?? null)}>
                <span class="alert-text">{al.message}</span>
                <span class="badge state {al.level === 'critical' ? 'broken' : 'hold'}">{al.level === 'critical' ? 'Critical' : 'Warning'}</span>
                <ChevronRight class="chev" size={15} strokeWidth={1.75} aria-hidden="true" />
              </a>
            </li>
          {/each}
        </ul>
      {/if}
    </section>

    {#if admin && alertSettings}
      <AlertLimitsForm settings={alertSettings} onSaved={(s) => (alertSettings = s)} />
    {/if}

    <div class="page-head">
      <h2>Where alerts go</h2>
      {#if admin && routeForm === null}
        <button class="btn primary" type="button" onclick={() => openRouteForm(null)}>Add destination</button>
      {/if}
    </div>

    {#if routeForm !== null}
      <form class="card stack panel" onsubmit={submitOnce(saveAlertRoute)} {@attach trackDirty({ id: 'alert-route', label: 'the alert destination' })}>
        <div class="card-top">
          <h2>{editingRoute ? `Edit ${editingRoute.name}` : 'New destination'}</h2>
          <button class="btn sm" type="button" onclick={closeRouteForm}>Cancel</button>
        </div>
        <label class="field">Name<input type="text" bind:value={arName} placeholder="My phone" required /></label>
        <fieldset class="bare">
          <legend class="field-title">Type</legend>
          <div class="choices kinds">
            {#each DESTINATION_KINDS as k (k.value)}
              <label class={['choice', { picked: arKind === k.value }]}>
                <input type="radio" name="ar-kind" value={k.value} bind:group={arKind} />
                <span>{k.label}</span>
              </label>
            {/each}
          </div>
        </fieldset>
        <div class="grid-2">
          <label class="field">{arMeta.endpoint}<input type="text" bind:value={arEndpoint} placeholder={keepEndpoint ? 'Saved' : arMeta.placeholder} required={!keepEndpoint} /></label>
          {#if arKind === 'telegram'}
            <label class="field">Chat ID<input type="text" bind:value={arChatId} placeholder="-1001234567890" required /></label>
          {:else if arKind === 'smtp'}
            <label class="field">From<input type="email" bind:value={arSmtpFrom} placeholder="nas@example.com" required /></label>
            <label class="field">To<input type="email" bind:value={arSmtpTo} placeholder="me@example.com" required /></label>
            <label class="field">User name<input type="text" bind:value={arSmtpUser} autocomplete="off" /></label>
          {:else if arKind === 'heartbeat'}
            <label class="field">Failure ping address<input type="text" bind:value={arFailEndpoint} placeholder="https://hc-ping.com/…/fail" /></label>
          {:else if arKind === 'apprise'}
            <label class="field">Tag<input type="text" bind:value={arAppriseTag} /></label>
            <label class="field">Service URLs (optional)<input type="password" bind:value={arAppriseUrls} autocomplete="new-password" placeholder={editingRoute?.secretFields?.includes('urls') ? 'Saved' : ''} /></label>
          {:else if arKind === 'pushover'}
            <label class="field">Custom API address (optional)<input type="url" bind:value={arPushoverApiUrl} autocomplete="off" placeholder={editingRoute?.secretFields?.includes('apiUrl') ? 'Saved' : ''} /></label>
          {/if}
          {#if arMeta.secret}
            <label class="field">{arMeta.secret}
              <input type="password" bind:value={arSecret} autocomplete="new-password" placeholder={editingRoute?.hasSecret && editingRoute.kind === arKind ? 'Saved' : ''} />
            </label>
          {/if}
        </div>
        <label class="tick"><input type="checkbox" bind:checked={arEnabled} /><span>Enable destination</span></label>
        <div><button class="btn primary" type="submit">Save destination</button></div>
      </form>
    {/if}

    <ul class="cards-grid">
      <li class="card">
        <div class="card-top">
          <span class="card-title">This device</span>
          {#if !pushSupported}
            <span class="badge">Not supported</span>
          {:else if pushPermission === 'denied'}
            <span class="badge state broken">Blocked</span>
          {:else if pushSubscribed}
            <span class="badge state on">On</span>
          {:else}
            <span class="badge">Off</span>
          {/if}
        </div>
        {#if !pushSupported}
          <p class="muted small flat">On iPhone and iPad, open diskyard from the Home Screen.</p>
        {:else if pushPermission === 'denied'}
          <p class="muted small flat">Allow notifications for this site in the browser settings.</p>
        {/if}
        {#if pushNote}<p class="muted small flat">{pushNote}</p>{/if}
        {#if pushSupported}
          <div class="card-acts">
            {#if pushSubscribed}
              <button class="btn primary" type="button" onclick={testPush} disabled={pushBusy !== ''}>{pushBusy === 'test' ? 'Sending…' : 'Send a test'}</button>
              <MoreMenu
                actions={[{ id: 'off', label: 'Turn off' }]}
                disabled={pushBusy !== ''}
                onPick={onPushPick}
              />
            {:else}
              <button class="btn primary" type="button" onclick={enablePush} disabled={pushBusy !== '' || pushPermission === 'denied'}>{pushBusy === 'enable' ? 'Turning on…' : 'Turn on'}</button>
              <MoreMenu
                actions={[{ id: 'test', label: 'Send a test' }]}
                disabled={pushBusy !== ''}
                onPick={onPushPick}
              />
            {/if}
          </div>
        {/if}
      </li>
      {#if admin}
        {#each alertRoutes as r (r.id)}
          {const health = $derived(destinationHealth(r))}
          <li class="card">
            <div class="card-top">
              <span class="card-title">{r.name}</span>
              <span class="badge state {health.tone}">{health.label}</span>
            </div>
            <div class="where">
              <span>{destinationKind(r.kind).label}</span>
              <span class="path muted">{r.endpoint}</span>
            </div>
            {#if health.tone === 'broken' && r.lastError}<p class="small flat bad-text">{r.lastError}</p>{/if}
            <div class="card-acts">
              <button class="btn primary" type="button" disabled={!r.id || !r.endpoint || testingRoutes[r.id]} onclick={() => r.id && testAlertRoute(r.id)}>Send a test</button>
              <MoreMenu
                actions={[
                  { id: 'edit', label: 'Edit' },
                  { id: 'delete', label: 'Delete', danger: true },
                ]}
                onPick={(id) => routeAction(r, id)}
              />
            </div>
          </li>
        {/each}
      {/if}
    </ul>
  </div>
{:else if subtab === 'keys'}
  <div class="stack">
    <div class="page-head">
      <h2>API keys</h2>
      {#if !keyForm}<button class="btn primary" type="button" onclick={() => { keyForm = true; mintedToken = ''; }}>New API key</button>{/if}
    </div>

    {#if mintedToken}
      <div class="notice ok stack tight" role="status">
        <strong>Copy the key now. It is shown once.</strong>
        <code class="path">{mintedToken}</code>
      </div>
    {/if}

    {#if keyForm}
      <form class="card stack panel" onsubmit={submitOnce(createKey)} {@attach trackDirty({ id: 'api-key', label: 'the new API key' })}>
        <div class="card-top">
          <h2>New API key</h2>
          <button class="btn sm" type="button" onclick={closeKeyForm}>Cancel</button>
        </div>
        <label class="field">Name<input type="text" bind:value={newKeyName} placeholder="home-assistant" required /></label>
        <fieldset class="bare">
          <legend class="field-title">Access</legend>
          <div class="segmented" role="radiogroup" aria-label="Access">
            <label class={{ picked: newKeyScope === 'read' }}>
              <input type="radio" name="key-scope" value="read" bind:group={newKeyScope} />Read
            </label>
            <label class={{ picked: newKeyScope === 'admin' }}>
              <input type="radio" name="key-scope" value="admin" bind:group={newKeyScope} />Read and write
            </label>
          </div>
        </fieldset>
        <div><button class="btn primary" type="submit">Create key</button></div>
      </form>
    {/if}

    {#if keys.length === 0}
      {#if !keyForm}
        <p class="muted flat">No API keys.</p>
      {/if}
    {:else}
      <ul class="cards-grid">
        {#each keys as k (k.id)}
          <li class="card">
            <div class="card-top">
              <span class="card-title">{k.name}</span>
              <span class="path muted small">{k.prefix}…</span>
            </div>
            <span>{scopeWords(k.scopes)}</span>
            <div class="card-acts">
              <MoreMenu
                actions={[{ id: 'revoke', label: 'Revoke', danger: true }]}
                onPick={() => revokeKey(k)}
              />
            </div>
          </li>
        {/each}
      </ul>
    {/if}

    <details class="reveal">
      <summary>Connect an AI assistant</summary>
      <ul class="facts small">
        <li>Over the network: <code>POST /api/v1/mcp</code> with <code>Authorization: Bearer dky_…</code></li>
        <li>Over SSH: <code>diskyard mcp [--allow-changes]</code></li>
      </ul>
    </details>
    {@render serverLinks()}
  </div>
{:else if audit.length === 0}
  <p class="muted flat">Nothing yet.</p>
{:else}
  <ul class="rows audit-rows" aria-label="History">
    {#each audit as a (a.id)}
      {const open = $derived(!!openAudit[a.id])}
      {const detailId = $derived(`audit-${a.id}`)}
      <li class={['row', { open }]} data-audit={a.id}>
        <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions (the toggle button is the keyboard way in) -->
        <div class="row-line" onclick={(e) => auditLineClick(e, a.id)}>
          <button class="row-toggle" type="button" aria-expanded={open} aria-controls={detailId} aria-label="{open ? 'Close' : 'Open'} {a.action}{a.target ? ` on ${a.target}` : ''}" onclick={() => toggleAudit(a.id)}>
            <ChevronRight size={16} strokeWidth={1.75} aria-hidden="true" />
          </button>
          <span class="row-title"><code>{a.action}</code></span>
          <span class="row-cell wide path" title={a.target}>{a.target}</span>
          <span class="row-cell wide muted">{a.actor}</span>
          <span class="row-cell wide muted" title={exactTime(a.timestamp)}>{agoWords(a.timestamp) || exactTime(a.timestamp)}</span>
          <!-- Phones: the same facts on one line under the action. -->
          <span class="row-cell joined muted">{[a.target, a.actor, agoWords(a.timestamp) || exactTime(a.timestamp)].filter(Boolean).join(', ')}</span>
          <span class="row-end">
            {#if a.outcome !== 'ok'}<span class="badge state broken">{a.outcome === 'denied' ? 'Denied' : 'Failed'}</span>{/if}
          </span>
        </div>
        {#if open}
          <div class="row-detail" id={detailId}>
            <dl class="kv">
              <dt>Time</dt><dd>{exactTime(a.timestamp)}</dd>
              <dt>By</dt><dd>{a.actor}{a.role ? `, ${a.role}` : ''}</dd>
              {#if a.target}<dt>On</dt><dd class="path">{a.target}</dd>{/if}
              <dt>Result</dt><dd>{a.outcome}</dd>
              {#if a.detail}<dt>Detail</dt><dd class="detail">{a.detail}</dd>{/if}
            </dl>
          </div>
        {/if}
      </li>
    {/each}
  </ul>
{/if}

<style>
  .head { margin-bottom: 12px; align-items: center; }
  .head h1 { margin: 0; }
  .head-acts { display: flex; gap: 8px; align-items: center; }
  h2 { margin: 0; }
  .flat { margin: 0; }
  .links { display: flex; flex-wrap: wrap; gap: 4px 18px; }
  .apart { margin-top: 16px; }
  .grow { flex: 1 1 240px; min-width: 0; }
  .audit-rows { --row-cols: 20px minmax(0, 1.1fr) minmax(0, 1.4fr) minmax(0, 0.8fr) minmax(0, 0.8fr) 72px; }
  .audit-rows .row-line { cursor: pointer; }
  .audit-rows .joined { display: none; }
  @media (max-width: 640px), (min-width: 781px) and (max-width: 1040px) {
    .audit-rows .wide { display: none; }
    .audit-rows .joined { display: block; white-space: normal; overflow-wrap: anywhere; }
  }
  .kv .detail { white-space: pre-wrap; }
  .bad-text { color: var(--bad); overflow-wrap: anywhere; }
  .warn-note { border-color: var(--warn); color: var(--warn); margin: 0; }
  .tight { gap: 6px; margin: 0; }
  .bare { border: 0; margin: 0; padding: 0; min-width: 0; }
  .sso { gap: 12px; }
  .rule-fields { display: grid; gap: 8px; grid-template-columns: repeat(auto-fit, minmax(min(100%, 200px), 1fr)); margin-top: 6px; }
  .kinds { grid-template-columns: repeat(auto-fill, minmax(min(100%, 150px), 1fr)); }
  .where { display: flex; flex-direction: column; gap: 2px; min-width: 0; overflow-wrap: anywhere; }
  .alert-rows { list-style: none; margin: 0; padding: 0; display: grid; }
  .alert-rows li + li { border-top: 1px solid var(--hairline); }
  .alert-text { flex: 1 1 auto; min-width: 0; overflow-wrap: anywhere; }
  .alert-rows .badge { flex: none; }
  .alert-rows :global(.chev) { margin-left: 0; }
  .card-top h2 { min-width: 0; overflow-wrap: anywhere; }
</style>
