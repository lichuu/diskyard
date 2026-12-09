<script lang="ts">
  import { onMount } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { canChange, fail, onLive } from '../lib/store.svelte';
  import { ago } from '../lib/format';
  import type { AlertsView } from '../lib/types';
  import PushSwitch from './PushSwitch.svelte';
  import AlertSettings from './AlertSettings.svelte';

  // Admins set where alerts go; viewers see the names and kinds only.
  const admin = canChange();

  let view = $state<AlertsView | null>(null);
  let sending = $state(false);
  let results = $state<{ destination: string; label?: string; ok: boolean; error?: string }[] | null>(null);
  let testError = $state('');

  async function load() {
    try {
      view = await api<AlertsView>('GET', 'alerts');
    } catch (err) {
      fail(err);
    }
  }
  onMount(() => {
    load();
    const off = [onLive('alerts', load), onLive('push', load)];
    return () => off.forEach((f) => f());
  });

  async function test() {
    sending = true;
    results = null;
    testError = '';
    try {
      results = (await api<{ results: typeof results }>('POST', 'alerts/test')).results;
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else testError = a.message;
    }
    sending = false;
  }

  const pushing = $derived((view?.pushSubscriptions ?? 0) > 0);
  const kinds: Record<string, string> = { ntfy: 'ntfy', discord: 'Discord', slack: 'Slack', json: 'Webhook (JSON)', email: 'Email', gotify: 'Gotify', pushover: 'Pushover', telegram: 'Telegram', apprise: 'Apprise' };
</script>

<div class="heading">
  <div>
    <h1>Alerts</h1>
    <p>What needs attention now, and where word is sent.</p>
  </div>
</div>

{#if !view}
  <p class="muted">Reading the alerts…</p>
{:else}
  {#if view.current.length === 0}
    <p class="allwell">Nothing needs attention{view.lastCheck ? `, checked ${ago(view.lastCheck)}` : ''}.</p>
  {:else}
    {#each view.current as a (a.key)}
      <div class="notice">
        <strong>{a.text}</strong>
        {#if a.since}<span class="small">Since {ago(a.since)}{view.configured || pushing ? (a.announced ? '; you were told' : '; not sent yet, it must be seen twice first') : ''}.</span>{/if}
      </div>
    {/each}
  {/if}

  <h2 class="section">Where alerts go</h2>
  <PushSwitch />
  {#if admin}
    <AlertSettings {kinds} />
    {#if view.configured}
      {#if view.lastError}
        <div class="notice section"><strong>The last alert could not be delivered.</strong><span>{view.lastError}{view.pending ? ` ${view.pending} waiting to be sent again.` : ''}</span></div>
      {/if}
      <div class="row section">
        <button class="btn" type="button" disabled={sending} onclick={test}>{sending ? 'Sending…' : 'Send a test to all'}</button>
      </div>
    {/if}
  {:else if !view.configured}
    <div class="empty">
      <h3>{pushing ? 'Alerts go to your devices only' : 'Alerts are not being sent anywhere'}</h3>
      <p class="muted">An admin can add ntfy, Discord, email and other places here. <a href="#/help/alerts/alerts">Help</a></p>
    </div>
  {:else}
    <div class="deck">
      {#each view.destinations as d (d.kind + d.name)}
        <div class="cover">
          <div><span class="name">{d.name || kinds[d.kind] || d.kind}</span> <span class="tag">{kinds[d.kind] ?? d.kind}</span></div>
          {#if d.to?.length}<span class="muted small">{d.to.join(', ')}</span>{/if}
        </div>
      {/each}
    </div>
    {#if view.lastError}
      <div class="notice section"><strong>The last alert could not be delivered.</strong><span>{view.lastError}{view.pending ? ` ${view.pending} waiting to be sent again.` : ''}</span></div>
    {/if}
  {/if}
  {#if testError}<p class="error" role="alert">{testError}</p>{/if}
  {#if results}
    <ul class="members results" aria-label="Test results">
      {#each results as r (r.destination)}
        <li>
          {#if r.label}<span>{r.label}</span>{:else}<span class="path">{r.destination}</span>{/if}
          <span class="state {r.ok ? 'healthy' : 'failed'}">{r.ok ? 'Sent' : 'Failed'}</span>
          {#if r.error}<span class="small bad">{r.error}</span>{/if}
        </li>
      {/each}
    </ul>
  {/if}
{/if}
