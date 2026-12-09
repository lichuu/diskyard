<script lang="ts">
  import { api, asApiError } from '../lib/api';
  import { confirm, fail, toast } from '../lib/store.svelte';
  import { ago, when } from '../lib/format';
  import type { ApiKey, ApiKeyCreated, ApiKeyList } from '../lib/types';
  import { canChange, ui } from '../lib/store.svelte';
  import ConnectedApps from './ConnectedApps.svelte';
  import Modal from './Modal.svelte';

  let keys = $state<ApiKey[] | null>(null);
  let loadError = $state('');

  let name = $state('');
  let role = $state<'viewer' | 'admin' | 'monitor'>('viewer');
  let error = $state('');

  // The key just made. It is held only here, and only until the dialog closes.
  let made = $state<ApiKeyCreated | null>(null);
  let copied = $state(false);

  const mcpUrl = `${location.origin}/mcp`;

  async function load() {
    try {
      keys = (await api<ApiKeyList>('GET', 'keys')).keys ?? [];
      loadError = '';
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else loadError = a.message;
    }
  }
  const hasKeys = !!ui.session?.features?.keys && canChange();
  if (hasKeys) load();

  async function add(e: SubmitEvent) {
    e.preventDefault();
    error = '';
    try {
      made = await api<ApiKeyCreated>('POST', 'keys', { name: name.trim(), role });
      copied = false;
      name = '';
      role = 'viewer';
      load();
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else error = a.message;
    }
  }

  async function revoke(k: ApiKey) {
    const ok = await confirm(`Revoke the key ${k.name}?`, 'Anything using this key stops working at once. This cannot be undone; make a new key if it is needed again.', 'Revoke key');
    if (!ok) return;
    try {
      await api('DELETE', `keys/${encodeURIComponent(k.id)}`);
      toast(`Revoked the key ${k.name}`);
    } catch (err) {
      fail(err);
    }
    load();
  }

  async function copy() {
    if (!made) return;
    try {
      await navigator.clipboard.writeText(made.key);
      copied = true;
    } catch {
      // No clipboard without HTTPS: the field is selectable, so copying by hand still works.
      copied = false;
    }
  }
</script>

{#if hasKeys}
<div class="heading">
  <div>
    <h1>API keys</h1>
    <p>A key lets a script or an AI assistant use diskyard without your password. Each key either only looks, or can also change things.</p>
  </div>
</div>

{#if loadError}
  <div class="notice"><strong>The keys could not be read.</strong><span>{loadError}</span></div>
{:else if keys}
  <form class="inline-form" onsubmit={add}>
    <label class="field"><span>Name</span>
      <input bind:value={name} type="text" autocomplete="off" spellcheck="false" required maxlength="32" placeholder="assistant" />
    </label>
    <label class="field"><span>May</span>
      <select bind:value={role} aria-label="What the key may do">
        <option value="viewer">Look only</option>
        <option value="admin">Look and change</option>
        <option value="monitor">Health and metrics only</option>
      </select>
    </label>
    <button class="btn primary" type="submit">Create key</button>
  </form>
  <p class="error" role="alert">{error}</p>

  {#if keys.length}
    <div class="rows">
      {#each keys as k (k.id)}
        <div class="row">
          <div class="who"><b>{k.name}</b>
            <small>
              {k.role === 'admin' ? 'Looks and changes' : k.role === 'monitor' ? 'Reads health and metrics only' : 'Looks only'}, starts <span class="path">{k.prefix}</span>,
              made {when(k.createdAt)}, {k.lastUsedAt ? `last used ${ago(k.lastUsedAt)}` : 'never used'}
            </small>
          </div>
          <button class="btn danger" type="button" onclick={() => revoke(k)}>Revoke</button>
        </div>
      {/each}
    </div>
  {:else}
    <p class="muted">No keys yet. Name one after what will use it, so the activity log says who made each change.</p>
  {/if}

  <section class="howto">
    <h2>Using a key</h2>
    <p>Send it as a bearer token. For an AI assistant, the MCP address is <span class="path">{mcpUrl}</span>.</p>
    <pre>curl -H "Authorization: Bearer dy_..." {location.origin}/api/state</pre>
    <p class="muted">A key cannot create or revoke keys, and no key can read or set a share password. Over MCP, changes also need <span class="path">mcp_allow_changes</span> turned on in the config.</p>
  </section>
{/if}
{/if}

{#if ui.session?.features?.oauth}<ConnectedApps />{/if}

{#if made}
  <Modal kind="confirm" label="Your new key" onclose={() => (made = null)}>
    <h2>Copy the key {made.entry.name} now</h2>
    <p>This is the only time it is shown. diskyard keeps a fingerprint of it, not the key itself.</p>
    <label class="field"><span>Key</span>
      <textarea class="secret" rows="2" readonly spellcheck="false" onfocus={(e) => e.currentTarget.select()}>{made.key}</textarea>
    </label>
    <div class="foot">
      <button class="btn" type="button" onclick={copy}>{copied ? 'Copied' : 'Copy'}</button>
      <button class="btn primary" type="button" onclick={() => (made = null)}>Done</button>
    </div>
  </Modal>
{/if}
