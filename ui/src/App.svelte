<script lang="ts">
  import { onMount } from 'svelte';
  import { api } from './lib/api';
  import { asking, canChange, signedOut, start, toasts, ui, type Tab } from './lib/store.svelte';
  import Modal from './components/Modal.svelte';
  import Notices from './components/Notices.svelte';
  import SignIn from './components/SignIn.svelte';
  import Shares from './components/Shares.svelte';
  import Users from './components/Users.svelte';
  import Files from './components/Files.svelte';
  import Storage from './components/Storage.svelte';
  import Activity from './components/Activity.svelte';
  import Backups from './components/Backups.svelte';
  import Clients from './components/Clients.svelte';
  import Alerts from './components/Alerts.svelte';
  import Keys from './components/Keys.svelte';
  import ThemeSwitch from './components/ThemeSwitch.svelte';

  // On a small screen the bar at the bottom has room for a few sections; the
  // rest sit behind More, with the theme and Sign out.
  const allTabs: { id: Tab; label: string; more?: boolean }[] = [
    { id: 'shares', label: 'Shares' },
    { id: 'users', label: 'Users' },
    { id: 'storage', label: 'Storage' },
    { id: 'backups', label: 'Backups', more: true },
    { id: 'clients', label: 'Connected', more: true },
    { id: 'alerts', label: 'Alerts', more: true },
    { id: 'files', label: 'Files', more: true },
    { id: 'activity', label: 'Activity', more: true },
    { id: 'keys', label: 'API keys', more: true },
  ];
  // Keys are an admin matter, and the demo has none.
  const tabs = $derived(allTabs.filter((t) => t.id !== 'keys' || (ui.session?.features?.keys && canChange())));
  let moreOpen = $state(false);
  const inMore = $derived(tabs.some((t) => t.more && t.id === ui.view));

  function go(id: Tab) {
    ui.view = id;
    moreOpen = false;
  }

  onMount(start);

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
    <div class="wordmark">diskyard</div>
    <p class="error">diskyard could not be reached: {ui.unreachable}</p>
    <div><button class="btn" type="button" onclick={() => location.reload()}>Try again</button></div>
  </div></div>
{:else if !ui.session}
  <!-- nothing until the server has said whether anyone is signed in -->
{:else if !ui.session.authenticated || !ui.data}
  <SignIn />
{:else}
  <div class="shell">
    <header class="top">
      <div class="wordmark">diskyard</div>
      <nav class="tabs" aria-label="Sections">
        {#each tabs as t (t.id)}
          <button class={t.more ? 'tab extra' : 'tab'} type="button" aria-current={ui.view === t.id ? 'page' : undefined} onclick={() => go(t.id)}>{t.label}{#if t.id === 'files' && drifted}<span class="flag"><span class="sr">, out of sync</span></span>{/if}</button>
        {/each}
        <button class="tab more" type="button" aria-current={inMore ? 'page' : undefined} aria-haspopup="dialog" onclick={() => (moreOpen = true)}>More{#if drifted}<span class="flag"><span class="sr">, files out of sync</span></span>{/if}</button>
      </nav>
      <div class="status">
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
        <Notices data={ui.data} />
        {#if ui.view === 'shares'}
          <Shares data={ui.data} />
        {:else if ui.view === 'users'}
          <Users data={ui.data} />
        {:else if ui.view === 'storage'}
          <Storage />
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
        {:else}
          <Files data={ui.data} />
        {/if}
      </main>
    </div>
  </div>
{/if}

{#if moreOpen}
  <Modal kind="confirm" label="More" onclose={() => (moreOpen = false)}>
    <h2>More</h2>
    <div class="more-list">
      {#each tabs.filter((t) => t.more) as t (t.id)}
        <button class="btn" type="button" aria-current={ui.view === t.id ? 'page' : undefined} onclick={() => go(t.id)}>{t.label}{#if t.id === 'files' && drifted}<span class="flag"><span class="sr">, out of sync</span></span>{/if}</button>
      {/each}
      <ThemeSwitch />
      <button class="btn" type="button" onclick={() => { moreOpen = false; signOut(); }}>Sign out</button>
    </div>
  </Modal>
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
