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
    const ok = await confirm(`Revoke ${k.name}?`, 'Anything using it stops working immediately. This can’t be undone.', 'Revoke key');
    if (!ok) return;
    try {
      await api('DELETE', `keys/${encodeURIComponent(k.id)}`);
      toast(`Revoked ${k.name}`);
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
    <p>For scripts and AI assistants.</p>
  </div>
</div>

{#if loadError}
  <div class="notice"><strong>Couldn’t load API keys.</strong><span>{loadError}</span></div>
{:else if keys}
  <form class="inline-form" onsubmit={add}>
    <label class="field"><span>Name</span>
      <input bind:value={name} type="text" autocomplete="off" spellcheck="false" required maxlength="32" placeholder="assistant" />
    </label>
    <label class="field"><span>Access</span>
      <select bind:value={role} aria-label="Access">
        <option value="viewer">Read-only</option>
        <option value="admin">Read and write</option>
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
              {k.role === 'admin' ? 'Read and write' : k.role === 'monitor' ? 'Health and metrics only' : 'Read-only'}, starts <span class="path">{k.prefix}</span>,
              created {when(k.createdAt)}, {k.lastUsedAt ? `last used ${ago(k.lastUsedAt)}` : 'never used'}
            </small>
          </div>
          <button class="btn danger" type="button" onclick={() => revoke(k)}>Revoke</button>
        </div>
      {/each}
    </div>
  {:else}
    <p class="muted">No keys yet.</p>
  {/if}

  <details class="howto">
    <summary>How to use a key</summary>
    <p>Send it as a bearer token.</p>
    <pre>curl -H "Authorization: Bearer dy_..." {location.origin}/api/state</pre>
    <p>MCP address: <span class="path">{mcpUrl}</span>.</p>
    <p class="muted">Keys can’t manage keys or read share passwords. Changes over MCP also need <span class="path">mcp_allow_changes</span> in the config.</p>
  </details>
{/if}
{/if}

{#if ui.session?.features?.oauth}<ConnectedApps />{/if}

{#if made}
  <Modal kind="confirm" label="Your new key" onclose={() => (made = null)}>
    <h2>Copy the key {made.entry.name} now</h2>
    <p>It won’t be shown again.</p>
    <label class="field"><span>Key</span>
      <textarea class="secret" rows="2" readonly spellcheck="false" onfocus={(e) => e.currentTarget.select()}>{made.key}</textarea>
    </label>
    <div class="foot">
      <button class="btn" type="button" onclick={copy}>{copied ? 'Copied' : 'Copy'}</button>
      <button class="btn primary" type="button" onclick={() => (made = null)}>Done</button>
    </div>
  </Modal>
{/if}
