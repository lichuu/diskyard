<script lang="ts">
  // Shown once in the installed app: an offer to turn notifications on. It is
  // an offer with a button because a phone only asks for permission after a tap.
  import { api, asApiError } from '../lib/api';
  import { pushCapable, subscribeHere } from '../lib/push';
  import { app, fail, toast, ui } from '../lib/store.svelte';
  import type { PushView } from '../lib/types';

  const KEY = 'diskyard:push-asked';
  const asked = () => {
    try {
      return localStorage.getItem(KEY) === '1';
    } catch {
      return true; // nowhere to remember the answer, so do not nag
    }
  };
  const remember = () => {
    try {
      localStorage.setItem(KEY, '1');
    } catch {
      // asked again next time
    }
  };

  let key = $state('');
  let busy = $state(false);
  let problem = $state('');

  const wanted = app.installed && pushCapable && isSecureContext && ui.session?.features?.push !== false && Notification.permission === 'default' && !asked();
  if (wanted) {
    api<PushView>('GET', 'push')
      .then((v) => (key = v.available ? v.publicKey : ''))
      .catch(() => {});
  }

  async function turnOn() {
    busy = true;
    problem = '';
    try {
      const r = await subscribeHere(key);
      if (r === 'denied' || r === 'default') {
        remember();
        key = '';
        toast('Notifications were not allowed. You can turn them on later under Alerts.');
      } else {
        remember();
        key = '';
        toast('Notifications are on for this device');
      }
    } catch (err) {
      const e = asApiError(err);
      if (e.status === 401) fail(e);
      else problem = e.message || 'Notifications could not be turned on.';
    }
    busy = false;
  }

  function later() {
    remember();
    key = '';
    toast('You can turn notifications on later under Alerts');
  }
</script>

{#if key}
  <div class="notice calm">
    <strong>Get alerts on this device</strong>
    <span>diskyard can send a notification here when a disk starts failing, a backup goes stale or a file service stops. Nothing else is ever sent.</span>
    {#if problem}<span class="bad" role="alert">{problem}</span>{/if}
    <div class="row">
      <button class="btn primary" type="button" disabled={busy} onclick={turnOn}>{busy ? 'Turning on…' : 'Turn on notifications'}</button>
      <button class="btn quiet" type="button" disabled={busy} onclick={later}>Not now</button>
    </div>
  </div>
{/if}
