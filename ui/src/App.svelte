<script lang="ts">
  import { onMount } from 'svelte';
  import { api } from './lib/api';
  import { pages as helpPages } from 'virtual:help';
  import { asking, canChange, isMember, navigate, openHelp, resume, signedOut, start, toasts, ui, type Tab } from './lib/store.svelte';
  import InstallApp from './components/InstallApp.svelte';
  import Modal from './components/Modal.svelte';
  import Palette, { type Entry } from './components/Palette.svelte';
  import Authorize from './components/Authorize.svelte';
  import Notices from './components/Notices.svelte';
  import PushPrompt from './components/PushPrompt.svelte';
  import SignIn from './components/SignIn.svelte';
  import Shares from './components/Shares.svelte';
  import Users from './components/Users.svelte';
  import Files from './components/Files.svelte';
  import Storage from './components/Storage.svelte';
  import Performance from './components/Performance.svelte';
  import Activity from './components/Activity.svelte';
  import Backups from './components/Backups.svelte';
  import Clients from './components/Clients.svelte';
  import Alerts from './components/Alerts.svelte';
  import Keys from './components/Keys.svelte';
  import Help from './components/Help.svelte';
  import Member from './components/Member.svelte';
  import ThemeSwitch from './components/ThemeSwitch.svelte';

  // On a small screen the bar at the bottom has room for a few sections; the
  // rest sit behind More, with the theme and Sign out.
  const allTabs: { id: Tab; label: string; short?: string; more?: boolean }[] = [
    { id: 'shares', label: 'Shares' },
    { id: 'users', label: 'Share users', short: 'Users' },
    { id: 'storage', label: 'Storage' },
    { id: 'performance', label: 'Performance', more: true },
    { id: 'backups', label: 'Backups', more: true },
    { id: 'clients', label: 'Connected', more: true },
    { id: 'alerts', label: 'Alerts', more: true },
    { id: 'files', label: 'Files', more: true },
    { id: 'activity', label: 'Activity', more: true },
    { id: 'keys', label: 'API keys', more: true },
  ];
  // Keys are an admin matter, and the demo has none.
  // An admin's page of keys also lists connected apps; someone who can only
  // look has no keys, but still sees and disconnects the apps they connected.
  const tabs = $derived(
    allTabs
      .filter((t) => t.id !== 'keys' || (ui.session?.features?.keys && canChange()) || ui.session?.features?.oauth)
      .map((t) => (t.id === 'keys' && !(ui.session?.features?.keys && canChange()) ? { ...t, label: 'Connected apps' } : t)),
  );
  // An address for a section this account has no tab for (API keys in the
  // demo) shows Shares, not an empty page.
  $effect(() => {
    if (ui.session && ui.view !== 'help' && !tabs.some((t) => t.id === ui.view)) {
      history.replaceState(null, '', '#/shares');
      ui.view = 'shares';
    }
  });
  // Some phones keep a tall strip at the top for their own clock and status
  // (a folding phone held open, for one). When there is one, the name moves up
  // into it and the sidebar keeps its whole height for the sections. CSS
  // cannot ask how tall the strip is, so it is measured.
  $effect(() => {
    const probe = document.createElement('div');
    probe.style.cssText = 'position:fixed;top:0;left:0;width:0;height:env(safe-area-inset-top);visibility:hidden';
    document.body.append(probe);
    const measure = () => document.documentElement.toggleAttribute('data-band', probe.offsetHeight >= 40);
    measure();
    addEventListener('resize', measure);
    return () => {
      removeEventListener('resize', measure);
      probe.remove();
    };
  });

  let moreOpen = $state(false);
  // Where a pull on the More sheet's handle began; pulling it down closes the sheet.
  let pullFrom = 0;
  const inMore = $derived(ui.view === 'help' || tabs.some((t) => t.more && t.id === ui.view));

  function go(id: Tab) {
    if (id === 'help') openHelp();
    else navigate(id);
    moreOpen = false;
  }

  // The Go to box: Ctrl K, or Cmd K on a Mac.
  let paletteOpen = $state(false);
  const mac = /Mac|iPhone|iPad/.test(navigator.platform);
  function setTheme(t: Theme) {
    window.diskyardTheme?.set(t);
    dispatchEvent(new Event('diskyard-theme'));
  }
  function entries(): Entry[] {
    const out: Entry[] = tabs.map((t) => ({ label: t.label, kind: 'Section', run: () => navigate(t.id) }));
    const open = (name: string) => {
      ui.wanted = name;
      navigate('shares');
    };
    if (canChange()) out.push({ label: 'New share', kind: 'Action', words: 'add create', run: () => open('') });
    for (const s of ui.data?.shares ?? []) out.push({ label: s.name, kind: 'Share', words: `${s.path} ${s.comment}`, run: () => open(s.name) });
    out.push({ label: 'Help', kind: 'Section', words: 'documentation docs manual guide', run: () => openHelp() });
    for (const p of helpPages) out.push({ label: p.title, kind: 'Help', words: p.sections.map((s) => s.title).join(' '), run: () => openHelp(p.id) });
    out.push(
      { label: 'Light theme', kind: 'Action', words: 'appearance colours', run: () => setTheme('light') },
      { label: 'Dark theme', kind: 'Action', words: 'appearance colours night', run: () => setTheme('dark') },
      { label: 'Match the system theme', kind: 'Action', words: 'appearance colours auto', run: () => setTheme('system') },
      { label: 'Sign out', kind: 'Action', words: 'log out leave', run: signOut },
    );
    return out;
  }

  onMount(() => {
    start();
    const keys = (e: KeyboardEvent) => {
      if (e.key.toLowerCase() !== 'k' || !(e.ctrlKey || e.metaKey) || e.altKey || e.shiftKey) return;
      if (!ui.session?.authenticated || !ui.data) return;
      e.preventDefault();
      if (!document.querySelector('dialog[open]')) paletteOpen = true;
    };
    addEventListener('keydown', keys);
    const seen = () => {
      if (document.visibilityState === 'visible') resume();
    };
    document.addEventListener('visibilitychange', seen);
    return () => {
      document.removeEventListener('visibilitychange', seen);
      removeEventListener('keydown', keys);
    };
  });

  async function signOut() {
    try {
      await api('POST', 'logout');
    } catch {
      // signing out of a dead session is fine
    }
    signedOut();
  }

  // The notice at the top of every page says what to do about drift; the dot
  // only shows where the detail is.
  const drifted = $derived(!!ui.data && !ui.data.status.inSync);

  function answer(ok: boolean) {
    const q = asking.current;
    asking.current = null;
    q?.resolve(ok);
  }
</script>

{#if ui.unreachable}
  <div class="signin"><div class="card">
    <div class="wordmark"><svg class="mark" viewBox="0 0 32 32" aria-hidden="true"><rect class="tile" width="32" height="32" rx="7.5"/><circle class="ring" cx="14.2" cy="19" r="6.3" fill="none" stroke-width="3.7"/><path class="ring" d="M20.5 7.2V25.3" stroke-width="3.7" stroke-linecap="round" fill="none"/><circle class="hub" cx="14.2" cy="19" r="2.29"/></svg>diskyard</div>
    <p class="error">diskyard could not be reached: {ui.unreachable}</p>
    <div><button class="btn" type="button" onclick={() => location.reload()}>Try again</button></div>
  </div></div>
{:else if !ui.session}
  <!-- nothing until the server has said whether anyone is signed in -->
{:else if ui.session.authenticated && isMember()}
  <Member onsignout={signOut} />
{:else if !ui.session.authenticated || !ui.data}
  <SignIn />
{:else if ui.authorize && ui.session.features?.oauth}
  {#key ui.authorize}<Authorize id={ui.authorize} />{/key}
{:else}
  <div class="shell">
    <header class="top">
      <div class="wordmark"><svg class="mark" viewBox="0 0 32 32" aria-hidden="true"><rect class="tile" width="32" height="32" rx="7.5"/><circle class="ring" cx="14.2" cy="19" r="6.3" fill="none" stroke-width="3.7"/><path class="ring" d="M20.5 7.2V25.3" stroke-width="3.7" stroke-linecap="round" fill="none"/><circle class="hub" cx="14.2" cy="19" r="2.29"/></svg>diskyard</div>
      <nav class="tabs" aria-label="Sections">
        {#each tabs as t (t.id)}
          <button class={t.more ? 'tab extra' : 'tab'} type="button" aria-current={ui.view === t.id ? 'page' : undefined} title={t.id === 'alerts' && ui.problems ? `${ui.problems} now` : undefined} onclick={() => go(t.id)}>{#if t.short}<span class="long">{t.label}</span><span class="short" aria-hidden="true">{t.short}</span>{:else}{t.label}{/if}{#if t.id === 'files' && drifted}<span class="flag"><span class="sr">, out of sync</span></span>{/if}{#if t.id === 'alerts' && ui.problems}<span class="count" aria-hidden="true">{ui.problems}</span>{/if}</button>
        {/each}
        <button class="tab more" type="button" aria-current={inMore ? 'page' : undefined} aria-haspopup="dialog" title={ui.problems ? `${ui.problems} alerts now` : undefined} onclick={() => (moreOpen = true)}>More{#if ui.problems}<span class="count" aria-hidden="true">{ui.problems}</span>{:else if drifted}<span class="flag"><span class="sr">, files out of sync</span></span>{/if}</button>
      </nav>
      <div class="status">
        <button class="btn quiet goto" type="button" aria-haspopup="dialog" aria-keyshortcuts={mac ? 'Meta+K' : 'Control+K'} onclick={() => (paletteOpen = true)}>Go to<kbd aria-hidden="true">{mac ? '⌘K' : 'Ctrl K'}</kbd></button>
        <button class="btn quiet" type="button" aria-current={ui.view === 'help' ? 'page' : undefined} onclick={() => go('help')}>Help</button>
        <InstallApp />
        <ThemeSwitch />
        <button class="btn quiet" type="button" onclick={signOut}>Sign out</button>
      </div>
    </header>
    <div class="page">
      {#if ui.session.demo}
        <p class="demo" role="note">
          <strong>Demo.</strong>
          This is a pretend server: nothing here changes a real one{ui.session.demoResetMinutes ? `, and the sample data comes back every ${ui.session.demoResetMinutes} minutes` : ''}.
        </p>
      {/if}
      {#if ui.session.role === 'viewer'}
        <p class="demo" role="note"><strong>Looking only.</strong> This account can see everything here but cannot change it.</p>
      {/if}
      <main>
        <PushPrompt />
        <Notices data={ui.data} />
        {#if ui.view === 'shares'}
          <Shares data={ui.data} />
        {:else if ui.view === 'users'}
          <Users data={ui.data} />
        {:else if ui.view === 'storage'}
          <Storage />
        {:else if ui.view === 'performance'}
          <Performance />
        {:else if ui.view === 'backups'}
          <Backups />
        {:else if ui.view === 'alerts'}
          <Alerts />
        {:else if ui.view === 'clients'}
          <Clients />
        {:else if ui.view === 'activity'}
          <Activity />
        {:else if ui.view === 'keys'}
          <Keys />
        {:else if ui.view === 'help'}
          <Help />
        {:else}
          <Files data={ui.data} />
        {/if}
      </main>
    </div>
  </div>
{/if}

{#if moreOpen}
  <Modal kind="confirm" label="More" onclose={() => (moreOpen = false)}>
    <!-- Pulling the handle down closes the sheet; the button inside it is what a keyboard or screen reader uses. -->
    <!-- svelte-ignore a11y_no_static_element_interactions -->
    <div class="more-head" ontouchstart={(e) => (pullFrom = e.touches[0].clientY)}
      ontouchend={(e) => { if (e.changedTouches[0].clientY - pullFrom > 40) moreOpen = false; }}>
      <h2 class="sr">More</h2>
      <button class="handle" type="button" aria-label="Close" onclick={() => (moreOpen = false)}></button>
    </div>
    <nav class="more-list" aria-label="More sections">
      {#each tabs.filter((t) => t.more) as t (t.id)}
        <button type="button" aria-current={ui.view === t.id ? 'page' : undefined} onclick={() => go(t.id)}>
          <span>{t.label}{#if t.id === 'files' && drifted}<span class="sr">, out of sync</span>{/if}{#if t.id === 'alerts' && ui.problems}<span class="sr">, {ui.problems} now</span>{/if}</span>
          {#if t.id === 'files' && drifted}<span class="flag" aria-hidden="true"></span>{/if}
          {#if t.id === 'alerts' && ui.problems}<span class="count" aria-hidden="true">{ui.problems}</span>{/if}
        </button>
      {/each}
      <button type="button" aria-current={ui.view === 'help' ? 'page' : undefined} onclick={() => go('help')}><span>Help</span></button>
    </nav>
    <div class="more-foot">
      <ThemeSwitch />
      <InstallApp />
      <button class="btn quiet" type="button" onclick={() => { moreOpen = false; signOut(); }}>Sign out</button>
    </div>
  </Modal>
{/if}

{#if paletteOpen}
  <Palette entries={entries()} onclose={() => (paletteOpen = false)} />
{/if}

{#if asking.current}
  {@const q = asking.current}
  <Modal kind="confirm" label={q.title} onclose={() => answer(false)}>
    <h2>{q.title}</h2>
    <p>{q.detail}</p>
    <div class="foot">
      <button class="btn" type="button" onclick={() => answer(false)}>Cancel</button>
      <button class="btn danger" type="button" onclick={() => answer(true)}>{q.action}</button>
    </div>
  </Modal>
{/if}

<div id="toasts" role="status" aria-live="polite">
  {#each toasts as t (t.id)}
    <div class={t.bad ? 'toast bad' : 'toast'}>{t.message}</div>
  {/each}
</div>
