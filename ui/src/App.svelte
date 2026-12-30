<script lang="ts">
  import { onMount } from 'svelte';
  import { api, apiErr, requestError } from './lib/client';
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
  import { connectLive } from './lib/live';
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
  import BookOpen from '@lucide/svelte/icons/book-open';
  import docsIndex from 'virtual:docs-index';
  import { docsPaletteItems } from './lib/docs';
  import Palette, { type PaletteAction } from './components/Palette.svelte';

  const nav = [
    { id: 'overview', label: 'Overview', icon: LayoutDashboard },
    { id: 'shares', label: 'Shares', icon: FolderOpen },
    { id: 'storage', label: 'Storage', icon: HardDrive },
    { id: 'protection', label: 'Protection', icon: ShieldCheck },
    { id: 'system', label: 'System', icon: Settings },
    { id: 'docs', label: 'Docs', icon: BookOpen },
  ] satisfies { id: Section; label: string; icon: typeof Settings }[];

  // The sidebar can shrink to its icons; the choice is kept on this device.
  let collapsed = $state(localStorage.getItem('diskyard.sidebar') === 'collapsed');
  function toggleSidebar() {
    collapsed = !collapsed;
    localStorage.setItem('diskyard.sidebar', collapsed ? 'collapsed' : 'open');
  }
  // On a phone the nav bar is the only bar, so the bell sits in it, beside the name.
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
  let connectErr = $state('');
  let authBusy = $state(false);
  let liveTick = $state(0);
  let liveTopic = $state('');
  let sseConnected = $state(false);
  let paletteOpen = $state(false);
  // Phone only: the sidebar footer and the palette trigger live behind one button beside the bell.
  let menuOpen = $state(false);
  let menuBtn = $state<HTMLButtonElement | null>(null);
  let menuPop = $state<HTMLDivElement | null>(null);
  let pendingNewShare = $state(false);

  // Non-admin SSO member self-service state
  let memberAccount = $state<ShareAccountInfo | null>(null);
  let memberLoading = $state(false);
  let memberErr = $state('');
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

  async function navigateTo(nextSection: Section, nextTab?: string | null, anchor?: string | null): Promise<boolean> {
    const target = makeRoute(nextSection, nextTab, isAdmin, anchor);
    if (routesEqual(route, target)) return true;
    if (!(await confirmDiscard())) return false;
    route = target;
    writeHash(target, false);
    return true;
  }

  // A plain click goes the way of the nav buttons, so unsaved edits are asked
  // about first; any other opens a tab as links do.
  function brandClick(e: MouseEvent) {
    if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    void navigateTo('overview');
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
      keywords: ['home', 'dashboard', 'status', 'metrics', 'clients'],
      run: () => { void navigateTo('overview'); },
    },
    {
      id: 'nav-shares',
      label: 'Shares',
      keywords: ['smb', 'nfs', 'samba', 'exports', 'users', 'acl', 'folders'],
      run: () => { void navigateTo('shares'); },
    },
    {
      id: 'action-new-share',
      label: 'New share',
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
      keywords: ['disks', 'pools', 'zfs', 'btrfs', 'snapraid', 'mergerfs', 'mdadm', 'lvm', 'mounts'],
      run: () => { void navigateTo('storage'); },
    },
    {
      id: 'nav-protection',
      label: 'Protection',
      keywords: ['jobs', 'backup', 'restic', 'restore', 'snapshots', 'rclone', 'cloud', 'scrub'],
      run: () => { void navigateTo('protection'); },
    },
    {
      id: 'nav-system',
      label: 'System',
      keywords: ['config', 'settings', 'oidc', 'alerts', 'keys', 'mcp', 'audit'],
      run: () => { void navigateTo('system'); },
    },
    {
      id: 'nav-docs',
      label: 'Docs',
      keywords: ['help', 'documentation', 'manual'],
      run: () => { void navigateTo('docs'); },
    },
    ...docsPaletteItems(docsIndex, (page, anchor) => { void navigateTo('docs', page, anchor); }),
  ];

  // The docs view and its pages load the first time they are opened.
  let docsView: Promise<typeof import('./views/Docs.svelte')> | null = null;
  function loadDocs() {
    docsView ??= import('./views/Docs.svelte');
    return docsView;
  }

  function openDocsFromMenu() {
    menuOpen = false;
    void navigateTo('docs');
  }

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
    toast.ok(`Password saved for "${res.data?.shareUser || memberAccount?.shareUser || 'your share account'}".`);
  }

  async function checkSession() {
    const wasAuthenticated = Boolean(session?.authenticated);
    const res = await api.GET('/api/v1/session').catch(requestError);
    if (res.error && !session) {
      connectErr = apiErr(res.error);
      setTimeout(checkSession, 5000);
    }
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

  let disconnect: (() => void) | null = null;
  function connectSSE() {
    disconnect ??= connectLive({
      onChange: (topic) => {
        liveTopic = topic;
        liveTick += 1;
      },
      onConnected: (connected) => { sseConnected = connected; },
    });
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
      const res = await api.POST('/api/v1/auth/setup', { body: built.body }).catch(requestError);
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
      const res = await api.POST('/api/v1/auth/login', { body: built.body }).catch(requestError);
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
    disconnect?.();
    disconnect = null;
    sseConnected = false;
    paletteOpen = false;
    menuOpen = false;
    setupCode = '';
    accountName = '';
    password = '';
    authErr = '';
    memberAccount = null;
    memberErr = '';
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
    const res = await api.POST('/api/v1/auth/logout').catch(requestError);
    if (res.error) {
      toast.err(apiErr(res.error));
      return;
    }
    session = null;
    connectErr = '';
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
      disconnect?.();
      window.removeEventListener('hashchange', onHashChange);
      uninstallBeforeUnload();
    };
  });
</script>

<svelte:window onkeydown={onGlobalKeydown} onpointerdown={onGlobalPointerdown} />

{#if !session}
  <div class="auth-wrap">
    {#if connectErr}<div class="notice bad" style="margin: 0;">{connectErr}</div>{:else}<div class="muted">Connecting to diskyard…</div>{/if}
  </div>
{:else if !session.authenticated}
  <div class="auth-wrap">
    <form class="card auth-card stack" onsubmit={submitAuth}>
      <h1 class="auth-brand"><img src="/favicon.svg" alt="" width="32" height="32" />diskyard</h1>
      {#if authErr}<div class="notice bad" style="margin: 0;">{authErr}</div>{/if}
      {#if session.setupRequired}
        <label class="field">
          <span>Setup code from <code>sudo -u _diskyard diskyard setup-code</code></span>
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
          Admin name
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
            minlength="8"
            maxlength="256"
            autocomplete="new-password"
            required
            disabled={authBusy}
          />
        </label>
        <button class="btn primary" type="submit" disabled={authBusy}>
          {authBusy ? 'Creating…' : 'Create admin'}
        </button>
        {#if session.oidcEnabled}
          <a class="btn" href="/api/v1/auth/oidc/login">
            Sign in with {session.oidcName || 'SSO'}
          </a>
        {/if}
      {:else if isPasswordLoginDisabled(session)}
        {#if session.oidcEnabled}
          <a class="btn primary" href="/api/v1/auth/oidc/login">
            Sign in with {session.oidcName || 'SSO'}
          </a>
        {:else}
          <div class="notice" style="margin: 0;">
            Password sign-in is off.
          </div>
        {/if}
      {:else}
        <label class="field">
          Name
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
          {authBusy ? 'Signing in…' : 'Sign In'}
        </button>
        {#if session.oidcEnabled}
          <a class="btn" href="/api/v1/auth/oidc/login">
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
        <h1 style="margin: 0;">{session.actor}</h1>
        <button class="btn sm" type="button" onclick={signOut}>Sign out</button>
      </div>

      {#if memberErr}<div class="notice bad" style="margin: 0;">{memberErr}</div>{/if}

      {#if memberLoading}
        <p class="muted" style="margin: 0;" role="status">Loading…</p>
      {:else if memberAccount?.linked}
        <form class="stack" onsubmit={submitMemberPassword} aria-label="SMB password for {memberAccount.shareUser}">
          <h2 style="margin: 0;">SMB password for <code>{memberAccount.shareUser}</code></h2>
          <label class="field">New password
            <input type="password" bind:value={memberPass} minlength="8" autocomplete="new-password" required disabled={memberSaving} />
          </label>
          <label class="field">Confirm password
            <input type="password" bind:value={memberPassConfirm} minlength="8" autocomplete="new-password" required disabled={memberSaving} />
          </label>
          <div class="row">
            <button class="btn primary" type="submit" disabled={memberSaving}>
              {memberSaving ? 'Saving…' : 'Save password'}
            </button>
          </div>
        </form>
      {:else}
        <div class="between">
          <span>No SMB user is linked to <code>{memberAccount?.email || session.actor}</code>.</span>
          <button class="btn sm" type="button" onclick={loadMemberAccount} disabled={memberLoading}>Check again</button>
        </div>
      {/if}
    </div>
  </div>
  <Toasts />
{:else}
  <div class={['shell', { collapsed: collapsed && !narrow }]}>
    <aside class="sidebar">
      <a class="brand" href="#/overview" aria-label="diskyard" onclick={brandClick}>
        <img src="/favicon.svg" alt="" width="24" height="24" />
        <span class="brand-name">diskyard</span>
      </a>
      <div class="server" title={notices.host}>
        <span class="server-dot {serverTone}" aria-hidden="true"></span>
        <span>{notices.host || 'This server'}</span>
      </div>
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
      {#each nav as item}
        <button
          class="nav-btn nav-{item.id} {section === item.id ? 'active' : ''}"
          aria-current={section === item.id ? 'page' : undefined}
          title={collapsed && !narrow ? item.label : undefined}
          onclick={() => void navigateTo(item.id)}
        >
          <item.icon size={16} strokeWidth={1.75} aria-hidden="true" />
          <span class="nav-label">{item.label}</span>
        </button>
      {/each}
      <div class="sidebar-foot">
        <span class="foot-who" title="Signed in as {session.actor}">
          <span class="live-dot {sseConnected ? 'ok' : 'warn'}" title={sseConnected ? 'Live updates connected' : 'Reconnecting live updates'}></span>
          <span class="foot-name">{session.actor}</span>
          {#if isReadOnlySession(session)}<span class="badge">Viewer</span>{/if}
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
          <strong>{session.actor}</strong>
          {#if isReadOnlySession(session)}<span class="badge" style="margin-left: 4px;">Viewer</span>{/if}
          {#if notices.host}<div class="nav-menu-host">{notices.host}</div>{/if}
        </div>
        <button type="button" role="menuitem" class="menu-item" onclick={openPaletteFromMenu}>Jump to…</button>
        <button type="button" role="menuitem" class="menu-item" aria-current={section === 'docs' ? 'page' : undefined} onclick={openDocsFromMenu}>Docs</button>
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
      {:else if section === 'docs'}
        {#await loadDocs() then mod}
          <mod.default page={route.section === 'docs' ? route.tab : null} anchor={route.section === 'docs' ? route.anchor ?? null : null} />
        {/await}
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
