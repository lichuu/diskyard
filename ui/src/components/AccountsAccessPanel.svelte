<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr } from '../lib/client';
  import {
    isAdminSession,
    type Account,
    type OAuthGrant,
    type SessionInfo,
  } from '../lib/accounts';
  import LocalAccountsPanel from './LocalAccountsPanel.svelte';
  import OwnPasswordCard from './OwnPasswordCard.svelte';
  import ConnectedAppsPanel from './ConnectedAppsPanel.svelte';

  let {
    session = null,
    hasSSOAdminRule = false,
    refreshSignal = 0,
    onSessionMayHaveChanged,
  }: {
    session?: SessionInfo | null;
    hasSSOAdminRule?: boolean;
    refreshSignal?: number;
    onSessionMayHaveChanged?: () => void | Promise<void>;
  } = $props();

  let accounts = $state<Account[]>([]);
  let apps = $state<OAuthGrant[]>([]);
  let loading = $state(false);
  let err = $state('');

  let isAdmin = $derived(isAdminSession(session));

  async function loadAdminData(silent = false) {
    if (!isAdmin) {
      accounts = [];
      apps = [];
      return;
    }
    if (!silent) {
      loading = true;
      err = '';
    }
    const [accRes, appRes] = await Promise.all([
      api.GET('/api/v1/accounts'),
      api.GET('/api/v1/oauth/apps'),
    ]);
    loading = false;
    const errs: string[] = [];
    if (accRes.data) {
      accounts = accRes.data.accounts ?? [];
    } else if (accRes.error) {
      errs.push(apiErr(accRes.error));
    }
    if (appRes.data) {
      apps = appRes.data.apps ?? [];
    } else if (appRes.error) {
      errs.push(apiErr(appRes.error));
    }
    if (errs.length > 0 && !silent) {
      err = errs.join(' · ');
    }
  }

  async function handleMutation() {
    await onSessionMayHaveChanged?.();
    await loadAdminData(false);
  }

  let seenSignal = -1;
  let seenAdmin: boolean | null = null;
  $effect(() => {
    const admin = isAdmin;
    const sig = refreshSignal;
    if (seenAdmin !== admin || seenSignal !== sig) {
      const silent = seenAdmin === admin && seenSignal !== -1;
      seenAdmin = admin;
      seenSignal = sig;
      untrack(() => void loadAdminData(silent));
    }
  });
</script>

<div class="stack">
  {#if err}<div class="notice bad" style="margin: 0;">{err}</div>{/if}

  <OwnPasswordCard {session} onPasswordChanged={handleMutation} />

  {#if isAdmin}
    <LocalAccountsPanel
      {accounts}
      {session}
      {hasSSOAdminRule}
      {loading}
      onChanged={handleMutation}
    />

    <ConnectedAppsPanel
      {apps}
      {loading}
      onChanged={handleMutation}
    />
  {:else if session?.authenticated}
    <div class="card">
      <h2 style="margin: 0 0 6px;">Local Accounts &amp; Connected Apps</h2>
      <p class="muted" style="margin: 0; font-size: 12.5px;">
        Signed in with the <code>{session.role || 'viewer'}</code> role. Managing local console accounts and connected OAuth apps requires an administrator account.
      </p>
    </div>
  {/if}
</div>
