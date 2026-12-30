<script lang="ts">
  import { untrack } from 'svelte';
  import { api, apiErr, requestError } from '../lib/client';
  import {
    isAdminSession,
    type Account,
    type OAuthGrant,
    type SessionInfo,
  } from '../lib/accounts';
  import { answerOrder } from '../lib/latest';
  import type { SSOUser } from '../lib/people';
  import PeoplePanel from './PeoplePanel.svelte';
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
  let ssoUsers = $state<SSOUser[]>([]);
  let apps = $state<OAuthGrant[]>([]);
  let loading = $state(false);
  let err = $state('');

  let isAdmin = $derived(isAdminSession(session));
  // An admin who signed in through the provider has no password here, and
  // the People list already shows who they are.
  let showOwnPassword = $derived(!(isAdmin && session?.authMethod === 'oidc'));

  const loadOrder = answerOrder();

  async function loadAdminData(silent = false) {
    if (!isAdmin) {
      accounts = [];
      ssoUsers = [];
      apps = [];
      return;
    }
    if (!silent) {
      loading = true;
      err = '';
      loadOrder.forget();
    }
    const newest = loadOrder.ask();
    const [accRes, ssoRes, appRes] = await Promise.all([
      api.GET('/api/v1/accounts').catch(requestError),
      api.GET('/api/v1/sso-users').catch(requestError),
      api.GET('/api/v1/oauth/apps').catch(requestError),
    ]);
    loading = false;
    if (!newest()) return;
    const errs: string[] = [];
    if (accRes.data) {
      accounts = accRes.data.accounts ?? [];
    } else if (accRes.error) {
      errs.push(apiErr(accRes.error));
    }
    if (ssoRes.data) {
      ssoUsers = ssoRes.data.users ?? [];
    } else if (ssoRes.error) {
      errs.push(apiErr(ssoRes.error));
    }
    if (appRes.data) {
      apps = appRes.data.apps ?? [];
    } else if (appRes.error) {
      errs.push(apiErr(appRes.error));
    }
    if (errs.length > 0 && !silent) {
      err = errs.join(' ');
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

  {#if showOwnPassword}<OwnPasswordCard {session} onPasswordChanged={handleMutation} />{/if}

  {#if isAdmin}
    <PeoplePanel
      {accounts}
      {ssoUsers}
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
  {/if}
</div>
