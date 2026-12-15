<script lang="ts">
  import { onMount } from 'svelte';
  import { api, apiErr } from './lib/client';
  import {
    getMyShareAccount,
    setMyShareAccountPassword,
    type ShareAccountInfo,
  } from './lib/recovery';
  import {
    buildLoginPayload,
    buildSetupPayload,
    isMemberSelfService,
    isPasswordLoginDisabled,
    isReadOnlySession,
    type SessionLike,
  } from './lib/access';
  import { clearAllDirty, confirmDiscard, installBeforeUnloadGuard, setDirty } from './lib/dirty.svelte';
  import {
    formatHash,
    makeRoute,
    parseHash,
    routesEqual,
    type AppRoute,
    type Section,
  } from './lib/router';
  import { dismissToast, resolveConfirm, toast, uiState } from './lib/ui.svelte';
  import Overview from './views/Overview.svelte';
  import Shares from './views/Shares.svelte';
  import Storage from './views/Storage.svelte';
  import Protection from './views/Protection.svelte';
  import System from './views/System.svelte';
  import ConfirmDialog from './components/ConfirmDialog.svelte';
  import Toasts from './components/Toasts.svelte';
  import Notifications from './components/Notifications.svelte';
  import { bellItems, notices, refreshNotices, resetNotices } from './lib/notices.svelte';
  import { headline } from './lib/overview';
  import LayoutDashboard from '@lucide/svelte/icons/layout-dashboard';
  import FolderOpen from '@lucide/svelte/icons/folder-open';
  import HardDrive from '@lucide/svelte/icons/hard-drive';
  import ShieldCheck from '@lucide/svelte/icons/shield-check';
  import Settings from '@lucide/svelte/icons/settings';
  import Search from '@lucide/svelte/icons/search';
  import LogOut from '@lucide/svelte/icons/log-out';
  import PanelLeft from '@lucide/svelte/icons/panel-left';
  import Palette, { type PaletteAction } from './components/Palette.svelte';

  const nav = [
    { id: 'overview', label: 'Overview', icon: LayoutDashboard },
    { id: 'shares', label: 'Shares', icon: FolderOpen },
    { id: 'storage', label: 'Storage', icon: HardDrive },
    { id: 'protection', label: 'Protection', icon: ShieldCheck },
    { id: 'system', label: 'System', icon: Settings },
  ] satisfies { id: Section; label: string; icon: typeof Settings }[];

  // The sidebar can shrink to its icons; the choice is kept on this device.
  let collapsed = $state(localStorage.getItem('diskyard.sidebar') === 'collapsed');
  function toggleSidebar() {
    collapsed = !collapsed;
    localStorage.setItem('diskyard.sidebar', collapsed ? 'collapsed' : 'open');
  }
  // On a phone the nav bar is the only bar, so the bell sits in it.
  const phone = window.matchMedia('(max-width: 780px)');
  let narrow = $state(phone.matches);
  phone.addEventListener('change', (e) => (narrow = e.matches));
  // The server's state, whatever this user put away in the bell.
  const serverTone = $derived(headline(bellItems()).tone);

  let session = $state<SessionLike | null>(null);
  let route = $state<AppRoute>({ section: 'overview', tab: null });
  const section = $derived(route.section);
  const isAdmin = $derived(Boolean(session?.authenticated && !isReadOnlySession(session)));
  let setupCode = $state('');
  let accountName = $state('');
  let password = $state('');
  let authErr = $state('');
  let authBusy = $state(false);
  let liveTick = $state(0);
  let liveTopic = $state('');
  let sseConnected = $state(false);
  let paletteOpen = $state(false);
  // Phone only: the sidebar footer and the palette trigger live behind one button at the end of the nav bar.
  let menuOpen = $state(false);
  let menuBtn = $state<HTMLButtonElement | null>(null);
  let menuPop = $state<HTMLDivElement | null>(null);
  let pendingNewShare = $state(false);

  // Non-admin SSO member self-service state
  let memberAccount = $state<ShareAccountInfo | null>(null);
  let memberLoading = $state(false);
  let memberErr = $state('');
  let memberMsg = $state('');
  let memberPass = $state('');
  let memberPassConfirm = $state('');
  let memberSaving = $state(false);
  $effect(() => {
    setDirty('member-password', Boolean(memberPass || memberPassConfirm), 'your share password');
  });

  // The page and tab live in the URL hash (#/shares/users), so Back, Forward,
  // reload and shared links work. Every change asks before dropping unsaved edits.
  function writeHash(next: AppRoute, replace: boolean) {
    const hash = formatHash(next);
    if (window.location.hash === hash) return;
    if (replace) window.history.replaceState(null, '', `${window.location.pathname}${window.location.search}${hash}`);
    else window.location.hash = hash;
  }

  function routeFromHash(signedInSession: SessionLike) {
    route = parseHash(window.location.hash, { isAdmin: !isReadOnlySession(signedInSession) });
    writeHash(route, true);
  }

  async function navigateTo(nextSection: Section, nextTab?: string | null): Promise<boolean> {
    const target = makeRoute(nextSection, nextTab, isAdmin);
    if (routesEqual(route, target)) return true;
    if (!(await confirmDiscard())) return false;
    route = target;
    writeHash(target, false);
    return true;
  }

  // Back, Forward, or a typed or pasted address.
  async function onHashChange() {
    if (!session?.authenticated || isMemberSelfService(session)) return;
    const target = parseHash(window.location.hash, { isAdmin });
    if (!routesEqual(route, target)) {
      if (!(await confirmDiscard())) {
        writeHash(route, true);
        return;
      }
      route = target;
    }
    writeHash(route, true);
  }

  const paletteItems: PaletteAction[] = [
    {
      id: 'nav-overview',
      label: 'Overview',
      description: 'Host status, live metrics, services, and connected clients',
      keywords: ['home', 'dashboard', 'status', 'metrics', 'clients'],
      run: () => { void navigateTo('overview'); },
    },
    {
      id: 'nav-shares',
      label: 'Shares',
      description: 'Manage SMB & NFS shares, share users, and folder ACLs',
      keywords: ['smb', 'nfs', 'samba', 'exports', 'users', 'acl', 'folders'],
      run: () => { void navigateTo('shares'); },
    },
    {
      id: 'action-new-share',
      label: 'New Share',
      description: 'Open the share editor to create a new SMB / NFS share',
      shortcut: 'Create',
      keywords: ['create', 'add', 'share', 'smb', 'nfs'],
      run: () => {
        void navigateTo('shares', 'shares').then((ok) => {
          if (ok) pendingNewShare = true;
        });
      },
    },
    {
      id: 'nav-storage',
      label: 'Storage',
      description: 'Inspect disks, ZFS/Btrfs/mdadm/LVM/SnapRAID/mergerfs pools, and remote mounts',
      keywords: ['disks', 'pools', 'zfs', 'btrfs', 'snapraid', 'mergerfs', 'mdadm', 'lvm', 'mounts'],
      run: () => { void navigateTo('storage'); },
    },
    {
      id: 'nav-protection',
      label: 'Protection',
      description: 'Scheduled jobs, ZFS/Btrfs snapshots, cloud remotes, and restic restore',
      keywords: ['jobs', 'backup', 'restic', 'restore', 'snapshots', 'rclone', 'cloud', 'scrub'],
      run: () => { void navigateTo('protection'); },
    },
    {
      id: 'nav-system',
      label: 'System',
      description: 'Server settings, OIDC, alerts, API keys & MCP, and audit log',
      keywords: ['config', 'settings', 'oidc', 'alerts', 'keys', 'mcp', 'audit'],
      run: () => { void navigateTo('system'); },
    },
  ];

  async function loadMemberAccount() {
    memberLoading = true;
    memberErr = '';
    const res = await getMyShareAccount();
    memberLoading = false;
    if (res.error) {
      memberErr = res.error;
      memberAccount = null;
    } else {
      memberAccount = res.data ?? { linked: false };
    }
  }

  async function submitMemberPassword(e: SubmitEvent) {
    e.preventDefault();
    memberErr = '';
    memberMsg = '';
    if (memberPass.length < 8) {
      memberErr = 'Password must be at least 8 characters.';
      return;
    }
    if (memberPass !== memberPassConfirm) {
      memberErr = 'Passwords do not match.';
      return;
    }
    memberSaving = true;
    const res = await setMyShareAccountPassword(memberPass);
    memberSaving = false;
    if (res.error) {
      memberErr = res.error;
      toast.err(res.error);
      return;
    }
    memberPass = '';
    memberPassConfirm = '';
    memberMsg = `SMB password updated for "${res.data?.shareUser || memberAccount?.shareUser || 'your share account'}".`;
    toast.ok(memberMsg);
  }

  async function checkSession() {
    const wasAuthenticated = Boolean(session?.authenticated);
    const res = await api.GET('/api/v1/session');
    if (res.data) {
      session = res.data;
      if (!session.authenticated) resetSessionUI(wasAuthenticated);
      else {
        if (isMemberSelfService(session)) {
          await loadMemberAccount();
        } else {
          routeFromHash(session);
          connectSSE();
        }
      }
    }
  }

  // The bell's list follows the server: on sign-in and on every live update,
  // at most every half minute.
  $effect(() => {
    void liveTick;
    if (session?.authenticated && !isMemberSelfService(session)) void refreshNotices();
  });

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
    const isSetup = Boolean(session?.setupRequired);
    if (isSetup) {
      const built = buildSetupPayload({ setupCode, name: accountName, password });
      if (!built.ok) {
        authErr = built.error;
        return;
      }
      authBusy = true;
      const res = await api.POST('/api/v1/auth/setup', { body: built.body });
      authBusy = false;
      if (res.error) {
        authErr = apiErr(res.error);
        return;
      }
      setupCode = '';
      accountName = '';
      password = '';
      session = res.data;
    } else {
      if (isPasswordLoginDisabled(session)) {
        authErr = 'Local password sign-in is disabled on this server. Sign in with single sign-on.';
        return;
      }
      const built = buildLoginPayload({ name: accountName, password });
      if (!built.ok) {
        authErr = built.error;
        return;
      }
      authBusy = true;
      const res = await api.POST('/api/v1/auth/login', { body: built.body });
      authBusy = false;
      if (res.error) {
        authErr = apiErr(res.error);
        return;
      }
      accountName = '';
      password = '';
      session = res.data;
    }
    if (isMemberSelfService(session)) {
      await loadMemberAccount();
    } else {
      routeFromHash(session);
      connectSSE();
    }
  }

  function resetSessionUI(clearHash = false) {
    es?.close();
    es = null;
    sseConnected = false;
    paletteOpen = false;
    menuOpen = false;
    setupCode = '';
    accountName = '';
    password = '';
    authErr = '';
    memberAccount = null;
    memberErr = '';
    memberMsg = '';
    memberPass = '';
    memberPassConfirm = '';
    route = { section: 'overview', tab: null };
    pendingNewShare = false;
    clearAllDirty();
    resetNotices();
    resolveConfirm(false);
    for (const item of uiState.toasts) dismissToast(item.id);
    if (clearHash && window.location.hash) {
      window.history.replaceState(null, '', `${window.location.pathname}${window.location.search}`);
    }
  }

  async function signOut() {
    try {
      sessionStorage.removeItem('diskyard.overview');
    } catch {
      // Nothing kept, nothing to remove.
    }
    if (!(await confirmDiscard())) return;
    await api.POST('/api/v1/auth/logout');
    resetSessionUI(true);
    await checkSession();
  }

  function onGlobalKeydown(e: KeyboardEvent) {
    if (!session?.authenticated || isMemberSelfService(session) || e.isComposing) return;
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
    const uninstallBeforeUnload = installBeforeUnloadGuard();
    window.addEventListener('hashchange', onHashChange);
    checkSession();
    return () => {
      es?.close();
      window.removeEventListener('hashchange', onHashChange);
      uninstallBeforeUnload();
    };
  });
</script>

<svelte:window onkeydown={onGlobalKeydown} onpointerdown={onGlobalPointerdown} />

{#if !session}
  <div class="auth-wrap"><div class="muted">Connecting to diskyard…</div></div>
{:else if !session.authenticated}
  <div class="auth-wrap">
    <form class="card auth-card stack" onsubmit={submitAuth}>
      <div>
        <h1 style="margin: 0 0 4px;">diskyard</h1>
        <p class="muted" style="margin: 0;">
          {session.setupRequired
            ? 'Initialize the first admin account with a one-time setup code from this server.'
            : 'Sign in to manage shares and storage.'}
        </p>
      </div>
      {#if authErr}<div class="notice bad" style="margin: 0;">{authErr}</div>{/if}
      {#if session.setupRequired}
        <div class="notice" style="margin: 0; font-size: 12.5px;">
          Run <code>sudo -u _diskyard diskyard setup-code</code> on the server to print a one-time setup code (valid for 1 hour).
        </div>
        <label class="field">
          One-Time Setup Code
          <input
            type="text"
            bind:value={setupCode}
            placeholder="XXXXXX-XXXXXX-XXXXXX-XXXXXX"
            maxlength="64"
            autocomplete="one-time-code"
            spellcheck="false"
            required
            disabled={authBusy}
          />
        </label>
        <label class="field">
          Admin Account Name (optional, defaults to admin)
          <input
            type="text"
            bind:value={accountName}
            placeholder="admin"
            maxlength="32"
            autocomplete="username"
            autocapitalize="none"
            spellcheck="false"
            disabled={authBusy}
          />
        </label>
        <label class="field">
          Admin Password (8+ characters)
          <input
            type="password"
            bind:value={password}
            minlength="8"
            maxlength="256"
            autocomplete="new-password"
            required
            disabled={authBusy}
          />
        </label>
        <button class="btn primary" type="submit" disabled={authBusy}>
          {authBusy ? 'Initializing…' : 'Initialize Admin Account'}
        </button>
        {#if session.oidcEnabled}
          <a class="btn" style="text-align:center; text-decoration:none;" href="/api/v1/auth/oidc/login">
            Sign in with {session.oidcName || 'SSO'}
          </a>
        {/if}
      {:else if isPasswordLoginDisabled(session)}
        {#if session.oidcEnabled}
          <a class="btn primary" style="text-align:center; text-decoration:none;" href="/api/v1/auth/oidc/login">
            Sign in with {session.oidcName || 'SSO'}
          </a>
        {:else}
          <div class="notice" style="margin: 0; font-size: 12.5px;">
            Local password sign-in is turned off on this server. Restore local access from the server CLI with
            <code>sudo diskyard passwd</code>.
          </div>
        {/if}
      {:else}
        <label class="field">
          Account Name
          <input
            type="text"
            bind:value={accountName}
            placeholder="admin"
            maxlength="32"
            autocomplete="username"
            autocapitalize="none"
            spellcheck="false"
            disabled={authBusy}
          />
        </label>
        <label class="field">
          Password
          <input
            type="password"
            bind:value={password}
            minlength="1"
            maxlength="256"
            autocomplete="current-password"
            required
            disabled={authBusy}
          />
        </label>
        <button class="btn primary" type="submit" disabled={authBusy}>
          {authBusy ? 'Signing In…' : 'Sign In'}
        </button>
        {#if session.oidcEnabled}
          <a class="btn" style="text-align:center; text-decoration:none;" href="/api/v1/auth/oidc/login">
            Sign in with {session.oidcName || 'SSO'}
          </a>
        {/if}
      {/if}
    </form>
  </div>
{:else if isMemberSelfService(session)}
  <div class="auth-wrap">
    <div class="card stack" style="width: 100%; max-width: 480px;">
      <div class="between">
        <div>
          <h1 style="margin: 0 0 2px;">My Share Account</h1>
          <div class="muted" style="font-size: 12.5px;">
            Signed in via SSO as <strong>{session.actor}</strong>
          </div>
        </div>
        <button class="btn sm" type="button" onclick={signOut}>Sign out</button>
      </div>

      {#if memberErr}<div class="notice bad" style="margin: 0;">{memberErr}</div>{/if}
      {#if memberMsg}<div class="notice ok" style="margin: 0;">{memberMsg}</div>{/if}

      {#if memberLoading}
        <p class="muted" style="margin: 0;" role="status">Loading your linked share account…</p>
      {:else if memberAccount?.linked}
        <div class="card stack" style="background: var(--bg); gap: 8px;">
          <div class="between">
            <span class="muted" style="font-size: 12.5px;">Samba Share Username</span>
            <strong><code>{memberAccount.shareUser}</code></strong>
          </div>
          <div class="between">
            <span class="muted" style="font-size: 12.5px;">Linked SSO Email</span>
            <code>{memberAccount.email || session.actor}</code>
          </div>
        </div>

        <form class="stack" onsubmit={submitMemberPassword}>
          <h2 style="margin: 0;">Set or Reset SMB Password</h2>
          <p class="muted" style="margin: 0; font-size: 12.5px;">
            Use this password with username <code>{memberAccount.shareUser}</code> when connecting to SMB shares from your devices.
          </p>
          <label class="field">New SMB Password (8+ characters)
            <input type="password" bind:value={memberPass} minlength="8" autocomplete="new-password" required disabled={memberSaving} />
          </label>
          <label class="field">Confirm SMB Password
            <input type="password" bind:value={memberPassConfirm} minlength="8" autocomplete="new-password" required disabled={memberSaving} />
          </label>
          <div class="row">
            <button class="btn primary" type="submit" disabled={memberSaving}>
              {memberSaving ? 'Updating Password…' : 'Update SMB Password'}
            </button>
            <button class="btn sm" type="button" onclick={loadMemberAccount} disabled={memberLoading || memberSaving}>Refresh</button>
          </div>
        </form>
      {:else}
        <div class="notice" style="margin: 0;">
          No Samba share user is linked to <code>{memberAccount?.email || session.actor}</code> yet.
          Ask your administrator to link your SSO email in <strong>Shares, Share users</strong>.
        </div>
        <div>
          <button class="btn sm" type="button" onclick={loadMemberAccount} disabled={memberLoading}>Check Again</button>
        </div>
      {/if}
    </div>
  </div>
  <Toasts />
{:else}
  <div class="shell" class:collapsed>
    <aside class="sidebar">
      <div class="brand">
        <img src="/favicon.svg" alt="" width="24" height="24" />
        <span class="brand-name">diskyard</span>
      </div>
      <div class="server" title={notices.host}>
        <span class="server-dot {serverTone}" aria-hidden="true"></span>
        <span>{notices.host || 'This server'}</span>
      </div>
      {#each nav as item}
        <button
          class="nav-btn {section === item.id ? 'active' : ''}"
          aria-current={section === item.id ? 'page' : undefined}
          title={collapsed ? item.label : undefined}
          onclick={() => void navigateTo(item.id)}
        >
          <item.icon size={16} strokeWidth={1.75} aria-hidden="true" />
          <span class="nav-label">{item.label}</span>
        </button>
      {/each}
      {#if narrow}<Notifications />{/if}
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
        <span class="foot-who" title="Signed in as {session.actor}">
          <span class="live-dot {sseConnected ? 'ok' : 'warn'}" title={sseConnected ? 'Live updates connected' : 'Reconnecting live updates'}></span>
          {session.actor}{#if isReadOnlySession(session)} <span class="badge">viewer</span>{/if}
        </span>
        <button type="button" class="icon-btn" aria-label="Sign out" title="Sign out" onclick={signOut}>
          <LogOut size={16} strokeWidth={1.75} aria-hidden="true" />
        </button>
        <button
          type="button"
          class="icon-btn"
          aria-label={collapsed ? 'Show the sidebar' : 'Shrink the sidebar'}
          aria-pressed={collapsed}
          title={collapsed ? 'Show the sidebar' : 'Shrink the sidebar'}
          onclick={toggleSidebar}
        >
          <PanelLeft size={16} strokeWidth={1.75} aria-hidden="true" />
        </button>
      </div>
    </aside>

    {#if menuOpen}
      <div id="nav-menu" class="nav-menu" role="menu" aria-label="Menu" bind:this={menuPop}>
        <div class="nav-menu-who">
          <span class="live-dot {sseConnected ? 'ok' : 'warn'}" title={sseConnected ? 'Live updates connected' : 'Reconnecting live updates'}></span>
          Signed in as <strong>{session.actor}</strong>
          {#if isReadOnlySession(session)}<span class="badge" style="margin-left: 4px;">viewer</span>{/if}
          {#if notices.host}<div class="nav-menu-host">Server <strong>{notices.host}</strong></div>{/if}
        </div>
        <button type="button" role="menuitem" class="menu-item" onclick={openPaletteFromMenu}>Jump to…</button>
        <button type="button" role="menuitem" class="menu-item" onclick={signOut}>Sign out</button>
      </div>
    {/if}

    <main class="main">
      <div class="topbar">
        <button type="button" class="palette-trigger" onclick={() => (paletteOpen = true)} title="Open command palette">
          <Search size={15} strokeWidth={1.75} aria-hidden="true" />
          <span>Jump to…</span>
          <kbd class="kbd">⌘K</kbd>
        </button>
        <div class="topbar-space"></div>
        {#if !narrow}<Notifications />{/if}
      </div>
      {#if section === 'overview'}
        <Overview {liveTick} readOnly={isReadOnlySession(session)} />
      {:else if section === 'shares'}
        <Shares
          {liveTick}
          {liveTopic}
          readOnly={isReadOnlySession(session)}
          tab={route.section === 'shares' ? route.tab : 'shares'}
          onSelectTab={(t) => navigateTo('shares', t)}
          openNewShareRequest={pendingNewShare}
          onConsumedNewShare={() => { pendingNewShare = false; }}
        />
      {:else if section === 'storage'}
        <Storage
          {liveTick}
          {liveTopic}
          readOnly={isReadOnlySession(session)}
          tab={route.section === 'storage' ? route.tab : 'pools'}
          onSelectTab={(t) => navigateTo('storage', t)}
        />
      {:else if section === 'protection'}
        <Protection
          {liveTick}
          {liveTopic}
          readOnly={isReadOnlySession(session)}
          tab={route.section === 'protection' ? route.tab : 'jobs'}
          onSelectTab={(t) => navigateTo('protection', t)}
        />
      {:else}
        <System
          {liveTick}
          {liveTopic}
          {session}
          tab={route.section === 'system' ? route.tab : (isAdmin ? 'config' : 'access')}
          onSelectTab={(t) => navigateTo('system', t)}
          refreshSession={checkSession}
        />
      {/if}
    </main>
  </div>

  <Palette bind:open={paletteOpen} items={isReadOnlySession(session) ? paletteItems.filter(item => item.id !== 'action-new-share') : paletteItems} />
  <ConfirmDialog />
  <Toasts />
{/if}
