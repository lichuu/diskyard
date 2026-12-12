<script lang="ts">
  import { onMount } from 'svelte';
  import { api, apiErr } from './lib/client';
  import type { components } from './lib/api.gen';
  import Overview from './views/Overview.svelte';
  import Shares from './views/Shares.svelte';
  import Storage from './views/Storage.svelte';
  import Protection from './views/Protection.svelte';
  import System from './views/System.svelte';

  type Session = components['schemas']['SessionInfo'];
  type Section = 'overview' | 'shares' | 'storage' | 'protection' | 'system';

  const nav: { id: Section; label: string }[] = [
    { id: 'overview', label: 'Overview' },
    { id: 'shares', label: 'Shares' },
    { id: 'storage', label: 'Storage' },
    { id: 'protection', label: 'Protection' },
    { id: 'system', label: 'System' },
  ];

  let session = $state<Session | null>(null);
  let section = $state<Section>('overview');
  let password = $state('');
  let authErr = $state('');
  let liveTick = $state(0);

  async function checkSession() {
    const res = await api.GET('/api/v1/session');
    if (res.data) {
      session = res.data;
      if (session.authenticated) connectSSE();
    }
  }

  let es: EventSource | null = null;
  function connectSSE() {
    if (es) return;
    es = new EventSource('/api/v1/events');
    for (const topic of ['shares', 'users', 'storage', 'jobs', 'config']) {
      es.addEventListener(topic, () => { liveTick += 1; });
    }
  }

  async function submitAuth(e: SubmitEvent) {
    e.preventDefault();
    authErr = '';
    const isSetup = session?.setupRequired;
    const res = isSetup
      ? await api.POST('/api/v1/auth/setup', { body: { password } })
      : await api.POST('/api/v1/auth/login', { body: { password } });
    if (res.error) {
      authErr = apiErr(res.error);
      return;
    }
    password = '';
    session = res.data;
    connectSSE();
  }

  async function signOut() {
    es?.close();
    es = null;
    await api.POST('/api/v1/auth/logout');
    await checkSession();
  }

  onMount(() => {
    checkSession();
    return () => es?.close();
  });
</script>

{#if !session}
  <div class="auth-wrap"><div class="muted">Connecting to diskyard…</div></div>
{:else if !session.authenticated}
  <div class="auth-wrap">
    <form class="card auth-card stack" onsubmit={submitAuth}>
      <div>
        <h1 style="margin: 0 0 4px;">diskyard <span class="badge">v2</span></h1>
        <p class="muted" style="margin: 0;">
          {session.setupRequired ? 'Set an admin password to initialize this server.' : 'Sign in to manage shares and storage.'}
        </p>
      </div>
      {#if authErr}<div class="notice bad" style="margin: 0;">{authErr}</div>{/if}
      <label class="field">
        Admin Password
        <input type="password" bind:value={password} minlength={session.setupRequired ? 8 : 1} required />
      </label>
      <button class="btn primary" type="submit">{session.setupRequired ? 'Initialize Admin Account' : 'Sign In'}</button>
      {#if session.oidcEnabled}
        <a class="btn" style="text-align:center; text-decoration:none;" href="/api/v1/auth/oidc/login">
          Sign in with {session.oidcName || 'SSO'}
        </a>
      {/if}
    </form>
  </div>
{:else}
  <div class="shell">
    <aside class="sidebar">
      <div class="brand">
        <span>diskyard</span>
        <span class="badge">v2</span>
      </div>
      {#each nav as item}
        <button class="nav-btn {section === item.id ? 'active' : ''}" onclick={() => (section = item.id)}>
          {item.label}
        </button>
      {/each}
      <div class="sidebar-foot">
        <div>Signed in as <strong>{session.actor}</strong></div>
        <div class="row">
          <a class="muted" href="/api/docs" target="_blank">OpenAPI</a>
          <button class="btn sm" onclick={signOut}>Sign out</button>
        </div>
      </div>
    </aside>

    <main class="main">
      {#key liveTick}
        {#if section === 'overview'}
          <Overview />
        {:else if section === 'shares'}
          <Shares />
        {:else if section === 'storage'}
          <Storage />
        {:else if section === 'protection'}
          <Protection />
        {:else}
          <System />
        {/if}
      {/key}
    </main>
  </div>
{/if}
