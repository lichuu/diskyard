<script lang="ts">
  // Apps a person connected by signing in and approving them, and a way to
  // cut one off.
  import { api, asApiError } from '../lib/api';
  import { actorName, ago, whenShort } from '../lib/format';
  import { confirm, fail, toast } from '../lib/store.svelte';
  import type { OAuthGrant } from '../lib/types';

  let grants = $state<OAuthGrant[] | null>(null);
  let loadError = $state('');
  const mcpUrl = `${location.origin}/mcp`;

  async function load() {
    try {
      grants = (await api<{ grants: OAuthGrant[] | null }>('GET', 'oauth/grants')).grants ?? [];
      loadError = '';
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else loadError = a.message;
    }
  }
  load();

  async function revoke(g: OAuthGrant) {
    const name = g.client.name || 'this app';
    const ok = await confirm(`Disconnect ${name}?`, 'It stops working at once. To use it again, connect it from the app and approve it here.', 'Disconnect');
    if (!ok) return;
    try {
      await api('DELETE', `oauth/grants/${encodeURIComponent(g.id)}`);
      toast(`Disconnected ${name}`);
    } catch (err) {
      fail(err);
    }
    load();
  }
</script>

<section class="apps" aria-labelledby="apps-h">
  <h2 id="apps-h">Connected apps</h2>
  <p class="muted">An app that can sign in by itself needs no key. Give it the address <span class="path">{mcpUrl}</span>; it opens this site in a browser, and you approve it there.</p>
  {#if loadError}
    <div class="notice"><strong>The connected apps could not be read.</strong><span>{loadError}</span></div>
  {:else if grants?.length}
    <div class="rows">
      {#each grants as g (g.id)}
        <div class="row">
          <div class="who"><b>{g.client.name || 'Unnamed app'}</b>
            <small>
              {g.role === 'admin' ? 'Looks and changes' : 'Looks only'}{g.resource.endsWith('/api') ? ', through the API' : ''},
              approved by {actorName(g.approvedBy).name} {whenShort(g.createdAt)}, {g.lastUsedAt ? `last used ${ago(g.lastUsedAt)}` : 'never used'}
            </small>
          </div>
          <button class="btn danger" type="button" aria-label={`Disconnect ${g.client.name || 'unnamed app'}`} onclick={() => revoke(g)}>Disconnect</button>
        </div>
      {/each}
    </div>
  {:else if grants}
    <p class="muted">No apps are connected.</p>
  {/if}
</section>
