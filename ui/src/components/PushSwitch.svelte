<script lang="ts">
  // Notifications on this device, and the list of devices that get them.
  import { onMount } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { deviceLabel, keyBytes } from '../lib/device';
  import { ago } from '../lib/format';
  import { app, canChange, confirm, fail, onLive, toast } from '../lib/store.svelte';
  import type { PushSubscriptionInfo, PushView } from '../lib/types';

  let view = $state<PushView | null>(null);
  let here = $state<string | null>(null); // this device's entry, when it is on
  let busy = $state(false);
  let problem = $state('');
  let results = $state<{ id: string; label: string; ok: boolean; gone: boolean; error?: string }[] | null>(null);

  const ios = /iPhone|iPad|iPod/.test(navigator.userAgent) || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1);
  const can = 'serviceWorker' in navigator && 'PushManager' in window && 'Notification' in window;
  let blocked = $state(can && Notification.permission === 'denied');

  // Why this device cannot have notifications, in words; '' when it can.
  const cannot = $derived.by(() => {
    if (!isSecureContext) return 'Notifications need diskyard to be opened over HTTPS.';
    if (!can) return ios && !app.installed
      ? 'On an iPhone or iPad, add diskyard to the Home Screen first (Share, then “Add to Home Screen”), and turn notifications on from there.'
      : 'This browser cannot show notifications from a web page.';
    if (blocked) return 'Notifications from this page are blocked in the browser’s settings. Allow them there, then come back.';
    return '';
  });

  const worker = () => Promise.race([
    navigator.serviceWorker.ready,
    new Promise<never>((_, no) => setTimeout(() => no(new Error('The page’s background worker did not start. Reload and try again.')), 8000)),
  ]);

  async function send(sub: PushSubscription): Promise<PushSubscriptionInfo> {
    return api<PushSubscriptionInfo>('POST', 'push/subscriptions', { ...sub.toJSON(), label: deviceLabel(navigator.userAgent, navigator.maxTouchPoints) });
  }

  async function load() {
    try {
      view = await api<PushView>('GET', 'push');
    } catch (err) {
      fail(err);
      return;
    }
    if (!view.available || !can || Notification.permission !== 'granted') return;
    // The browser may already hold a subscription: tell the server again, so
    // one it forgot comes back and this device can be marked in the list.
    try {
      const sub = await (await worker()).pushManager.getSubscription();
      const mine = sub ? await send(sub) : null;
      here = mine?.id ?? null;
      if (mine && !view.subscriptions.some((s) => s.id === mine.id)) view = await api<PushView>('GET', 'push');
    } catch {
      here = null; // the list still shows; turning it on again will say why
    }
  }
  onMount(() => {
    load();
    return onLive('push', load);
  });

  async function turnOn() {
    if (!view) return;
    busy = true;
    problem = '';
    try {
      const allowed = await Notification.requestPermission();
      if (allowed !== 'granted') {
        blocked = allowed === 'denied';
        if (!blocked) problem = 'Notifications were not allowed, so nothing was turned on.';
        return;
      }
      const reg = await worker();
      const options = { userVisibleOnly: true, applicationServerKey: keyBytes(view.publicKey) };
      let sub: PushSubscription;
      try {
        sub = await reg.pushManager.subscribe(options);
      } catch {
        // Left over from another server key: drop it and ask afresh.
        await (await reg.pushManager.getSubscription())?.unsubscribe();
        sub = await reg.pushManager.subscribe(options);
      }
      here = (await send(sub)).id;
      view = await api<PushView>('GET', 'push');
      toast('Notifications are on for this device');
    } catch (err) {
      const e = asApiError(err);
      if (e.status === 401) fail(e);
      else problem = e.message || 'Notifications could not be turned on.';
    } finally {
      busy = false;
    }
  }

  async function remove(s: PushSubscriptionInfo) {
    const self = s.id === here;
    if (!self && !(await confirm(`Stop notifications to ${s.label || 'that device'}?`, 'It can be turned on again from that device.', 'Stop notifications'))) return;
    busy = true;
    problem = '';
    try {
      if (self) await (await (await worker()).pushManager.getSubscription())?.unsubscribe();
      await api('DELETE', `push/subscriptions/${encodeURIComponent(s.id)}`);
      if (self) here = null;
      view = await api<PushView>('GET', 'push');
      toast(self ? 'Notifications are off for this device' : `Stopped notifications to ${s.label || 'that device'}`);
    } catch (err) {
      fail(err);
    } finally {
      busy = false;
    }
  }

  async function test() {
    busy = true;
    results = null;
    problem = '';
    try {
      results = (await api<{ results: NonNullable<typeof results> }>('POST', 'push/test')).results;
    } catch (err) {
      const e = asApiError(err);
      if (e.status === 401) fail(e);
      else problem = e.message;
    } finally {
      busy = false;
    }
  }

  const mine = $derived(view?.subscriptions.find((s) => s.id === here) ?? null);
</script>

{#if view?.available}
  <section class="push" aria-labelledby="push-h">
    <h3 id="push-h">Notifications on your devices</h3>
    {#if mine}
      <p class="muted">This device gets a notification when something starts or stops needing attention.</p>
    {:else if cannot}
      <p class="muted">{cannot}</p>
    {:else}
      <p class="muted">Get a notification here when a disk starts failing, a backup goes stale or a file service stops. Nothing else is ever sent.</p>
      <div class="row"><button class="btn primary" type="button" disabled={busy} onclick={turnOn}>{busy ? 'Turning on…' : 'Turn on notifications'}</button></div>
    {/if}
    {#if problem}<p class="error" role="alert">{problem}</p>{/if}

    {#if view.subscriptions.length}
      <ul class="members devices" aria-label="Devices that get notifications">
        {#each view.subscriptions as s (s.id)}
          <li>
            <span class="who"><b>{s.label || 'A browser'}</b>{#if s.id === here}<span class="tag">This device</span>{/if}{#if s.owner && !s.mine}<span class="muted small">{s.owner}</span>{/if}</span>
            <span class="muted small">Added {ago(s.createdAt)}{#if s.lastError}; <span class="bad">the last one failed: {s.lastError}</span>{/if}</span>
            <button class="btn quiet" type="button" disabled={busy} onclick={() => remove(s)} aria-label={s.id === here ? 'Turn off notifications for this device' : `Stop notifications to ${s.label || 'that device'}`}>{s.id === here ? 'Turn off' : 'Remove'}</button>
          </li>
        {/each}
      </ul>
      {#if canChange()}
        <div class="row"><button class="btn" type="button" disabled={busy} onclick={test}>Send a test notification</button></div>
      {/if}
    {/if}
    {#if results}
      <ul class="members results" aria-label="Test notification results">
        {#each results as r (r.id)}
          <li>
            <span>{r.label || 'A browser'}</span>
            <span class="state {r.ok ? 'healthy' : 'failed'}">{r.ok ? 'Sent' : r.gone ? 'Gone' : 'Failed'}</span>
            {#if r.error}<span class="small bad">{r.error}</span>{/if}
          </li>
        {/each}
      </ul>
    {/if}
  </section>
{/if}
