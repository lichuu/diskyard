<script lang="ts">
  import { onMount } from 'svelte';
  import { api, apiErr } from './lib/client';
  import type { components } from './lib/api.gen';
  import Overview from './views/Overview.svelte';
  import Shares from './views/Shares.svelte';
  import Storage from './views/Storage.svelte';
  import Protection from './views/Protection.svelte';
  import System from './views/System.svelte';
  import ConfirmDialog from './components/ConfirmDialog.svelte';
  import Toasts from './components/Toasts.svelte';
  import Palette, { type PaletteAction } from './components/Palette.svelte';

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
  let liveTopic = $state('');
  let sseConnected = $state(false);
  let paletteOpen = $state(false);
  // Phone only: the sidebar footer and the palette trigger live behind one button at the end of the nav bar.
  let menuOpen = $state(false);
  let menuBtn = $state<HTMLButtonElement | null>(null);
  let menuPop = $state<HTMLDivElement | null>(null);
  let pendingNewShare = $state(false);

  const paletteItems: PaletteAction[] = [
    {
      id: 'nav-overview',
      label: 'Overview',
      description: 'Host status, live metrics, services, and connected clients',
      keywords: ['home', 'dashboard', 'status', 'metrics', 'clients'],
      run: () => { section = 'overview'; },
    },
    {
      id: 'nav-shares',
      label: 'Shares',
      description: 'Manage SMB & NFS shares, share users, and folder ACLs',
      keywords: ['smb', 'nfs', 'samba', 'exports', 'users', 'acl', 'folders'],
      run: () => { section = 'shares'; },
    },
    {
      id: 'action-new-share',
      label: 'New Share',
      description: 'Open the share editor to create a new SMB / NFS share',
      shortcut: 'Create',
      keywords: ['create', 'add', 'share', 'smb', 'nfs'],
      run: () => {
        section = 'shares';
        pendingNewShare = true;
      },
    },
    {
      id: 'nav-storage',
      label: 'Storage',
      description: 'Inspect disks, ZFS/Btrfs/mdadm/LVM/SnapRAID/mergerfs pools, and remote mounts',
      keywords: ['disks', 'pools', 'zfs', 'btrfs', 'snapraid', 'mergerfs', 'mdadm', 'lvm', 'mounts'],
      run: () => { section = 'storage'; },
    },
    {
      id: 'nav-protection',
      label: 'Protection',
      description: 'Scheduled jobs, ZFS/Btrfs snapshots, cloud remotes, and restic restore',
      keywords: ['jobs', 'backup', 'restic', 'restore', 'snapshots', 'rclone', 'cloud', 'scrub'],
      run: () => { section = 'protection'; },
    },
    {
      id: 'nav-system',
      label: 'System',
      description: 'Server settings, OIDC, alerts, API keys & MCP, and audit log',
      keywords: ['config', 'settings', 'oidc', 'alerts', 'keys', 'mcp', 'audit'],
      run: () => { section = 'system'; },
    },
  ];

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
    es.onopen = () => { sseConnected = true; };
    es.onerror = () => { sseConnected = false; };
    for (const topic of ['shares', 'users', 'storage', 'jobs', 'config']) {
      es.addEventListener(topic, () => {
        liveTopic = topic;
        liveTick += 1;
      });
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
    sseConnected = false;
    paletteOpen = false;
    menuOpen = false;
    await api.POST('/api/v1/auth/logout');
    await checkSession();
  }

  function onGlobalKeydown(e: KeyboardEvent) {
    if (!session?.authenticated || e.isComposing) return;
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
      e.preventDefault();
      menuOpen = false;
      paletteOpen = !paletteOpen;
    } else if (e.key === 'Escape' && menuOpen) {
      e.preventDefault();
      menuOpen = false;
      menuBtn?.focus();
    }
  }

  function onGlobalPointerdown(e: PointerEvent) {
    if (!menuOpen || !(e.target instanceof Node)) return;
    if (menuBtn?.contains(e.target) || menuPop?.contains(e.target)) return;
    menuOpen = false;
  }

  function openPaletteFromMenu() {
    menuOpen = false;
    paletteOpen = true;
  }

  onMount(() => {
    checkSession();
    return () => es?.close();
  });
</script>

<svelte:window onkeydown={onGlobalKeydown} onpointerdown={onGlobalPointerdown} />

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
      <button
        type="button"
        class="palette-trigger"
        onclick={() => (paletteOpen = true)}
        title="Open command palette"
      >
        <span>Jump to…</span>
        <kbd class="kbd">⌘K</kbd>
      </button>
      {#each nav as item}
        <button class="nav-btn {section === item.id ? 'active' : ''}" onclick={() => (section = item.id)}>
          {item.label}
        </button>
      {/each}
      <button
        type="button"
        class="nav-btn menu-btn {menuOpen ? 'active' : ''}"
        bind:this={menuBtn}
        aria-label="Menu"
        aria-haspopup="menu"
        aria-expanded={menuOpen}
        aria-controls="nav-menu"
        onclick={() => (menuOpen = !menuOpen)}
      >
        <svg viewBox="0 0 20 20" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" aria-hidden="true">
          <path d="M3.5 5.5h13M3.5 10h13M3.5 14.5h13" />
        </svg>
      </button>
      <div class="sidebar-foot">
        <div>
          <span class="live-dot {sseConnected ? 'ok' : 'warn'}" title={sseConnected ? 'Live updates connected' : 'Reconnecting live updates'}></span>
          Signed in as <strong>{session.actor}</strong>
        </div>
        <div class="row">
          <a class="muted" href="/api/docs" target="_blank">OpenAPI</a>
          <button class="btn sm" onclick={signOut}>Sign out</button>
        </div>
      </div>
    </aside>

    {#if menuOpen}
      <div id="nav-menu" class="nav-menu" role="menu" aria-label="Menu" bind:this={menuPop}>
        <div class="nav-menu-who">
          <span class="live-dot {sseConnected ? 'ok' : 'warn'}" title={sseConnected ? 'Live updates connected' : 'Reconnecting live updates'}></span>
          Signed in as <strong>{session.actor}</strong>
        </div>
        <button type="button" role="menuitem" class="menu-item" onclick={openPaletteFromMenu}>Jump to…</button>
        <a role="menuitem" class="menu-item" href="/api/docs" target="_blank" onclick={() => (menuOpen = false)}>OpenAPI</a>
        <button type="button" role="menuitem" class="menu-item" onclick={signOut}>Sign out</button>
      </div>
    {/if}

    <main class="main">
      {#if section === 'overview'}
        <Overview {liveTick} />
      {:else if section === 'shares'}
        <Shares
          {liveTick}
          {liveTopic}
          openNewShareRequest={pendingNewShare}
          onConsumedNewShare={() => { pendingNewShare = false; }}
        />
      {:else if section === 'storage'}
        <Storage {liveTick} {liveTopic} />
      {:else if section === 'protection'}
        <Protection {liveTick} {liveTopic} />
      {:else}
        <System {liveTick} {liveTopic} />
      {/if}
    </main>
  </div>

  <Palette bind:open={paletteOpen} items={paletteItems} />
  <ConfirmDialog />
  <Toasts />
{/if}
