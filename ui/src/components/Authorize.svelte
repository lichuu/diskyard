<script lang="ts">
  // The page an app sends a person to when it wants to use diskyard for
  // them: who is asking, where the answer goes, and how much it may do.
  import { api, asApiError } from '../lib/api';
  import { fail, leaveAuthorize } from '../lib/store.svelte';
  import type { OAuthRequest } from '../lib/types';

  let { id }: { id: string } = $props();

  let req = $state<OAuthRequest | null>(null);
  let gone = $state('');
  let role = $state<'viewer' | 'admin'>('viewer');
  let busy = $state(false);
  let problem = $state('');

  const base = () => `oauth/requests/${encodeURIComponent(id)}`;
  api<OAuthRequest>('GET', base())
    .then((r) => (req = r))
    .catch((err) => {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else gone = a.message;
    });

  const name = $derived(req?.client.name || 'An app');
  const canChange = $derived(!!req?.roles.includes('admin'));
  const what = $derived(req?.resource.endsWith('/api') ? 'the diskyard API' : 'diskyard');

  async function answer(how: 'approve' | 'deny') {
    busy = true;
    problem = '';
    try {
      const r = await api<{ redirect: string }>('POST', `${base()}/${how}`, how === 'approve' ? { role } : {});
      location.assign(r.redirect);
    } catch (err) {
      busy = false;
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else if (a.status === 404) gone = a.message;
      else problem = a.message;
    }
  }
</script>

<div class="signin"><div class="card authorize">
  <div class="wordmark"><svg class="mark" viewBox="0 0 32 32" aria-hidden="true"><rect class="tile" width="32" height="32" rx="7.5"/><circle class="ring" cx="14.2" cy="19" r="6.3" fill="none" stroke-width="3.7"/><path class="ring" d="M20.5 7.2V25.3" stroke-width="3.7" stroke-linecap="round" fill="none"/><circle class="hub" cx="14.2" cy="19" r="2.29"/></svg>diskyard</div>

  {#if gone}
    <h1>This app cannot be connected</h1>
    <p class="muted">{gone}</p>
    <div><button class="btn" type="button" onclick={leaveAuthorize}>Go to diskyard</button></div>
  {:else if !req}
    <p class="muted">Reading the request…</p>
  {:else}
    <h1>Connect {name} to {what}?</h1>
    <dl class="facts">
      {#if req.client.metadata && req.client.idHost}
        <dt>The app comes from</dt>
        <dd><span class="path">{req.client.idHost}</span></dd>
      {/if}
      <dt>Your answer goes to</dt>
      <dd>{#if req.client.redirectLocal}An app on the computer this browser is on<span class="path">{req.client.redirectHost}</span>{:else}<span class="path">{req.client.redirectHost}</span>{/if}</dd>
    </dl>
    <p class="muted small">The name is what the app calls itself{#if req.client.uri} (<span class="path">{req.client.uri}</span>){/if}. Connect it only if you started this yourself, just now.</p>

    {#if req.changesOff}
      <p class="muted">This app can only look. Changes over MCP are turned off on this server.</p>
    {:else}
      <div class="choices" role="radiogroup" aria-label="What the app may do">
        <label class="choice">
          <input type="radio" name="role" aria-label="Look only" aria-describedby="role-viewer" checked={role === 'viewer'} onchange={() => (role = 'viewer')} />
          <b>Look only</b><small id="role-viewer">It can read shares, storage, backups and alerts.</small>
        </label>
        {#if canChange}
          <label class="choice">
            <input type="radio" name="role" aria-label="Look and change" aria-describedby="role-admin" checked={role === 'admin'} onchange={() => (role = 'admin')} />
            <b>Look and change</b><small id="role-admin">It can also change shares and share users, as you can.</small>
          </label>
        {/if}
      </div>
    {/if}

    {#if problem}<p class="error" role="alert">{problem}</p>{/if}
    <div class="foot">
      <button class="btn" type="button" disabled={busy} onclick={() => answer('deny')}>Do not connect</button>
      <button class="btn primary" type="button" disabled={busy} onclick={() => answer('approve')}>{busy ? 'Connecting…' : 'Connect'}</button>
    </div>
    <p class="muted small">Disconnect it at any time under {canChange ? 'API keys' : 'Connected apps'}. It never sees a password.</p>
  {/if}
</div></div>
