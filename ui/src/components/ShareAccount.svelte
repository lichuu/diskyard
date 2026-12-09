<script lang="ts">
  // The share account of the person signed in: its name, a new password,
  // and the shares it can open. Shown alone to a member, and at the foot of
  // Share users to an admin or viewer who signed in with single sign-on.
  import { onMount } from 'svelte';
  import { api, asApiError } from '../lib/api';
  import { fail, refresh, toast, ui } from '../lib/store.svelte';
  import type { ShareAccount } from '../lib/types';

  let account = $state<ShareAccount | null>(null);
  let loadError = $state('');
  let password = $state('');
  let error = $state('');
  let busy = $state(false);

  async function load() {
    try {
      account = await api<ShareAccount>('GET', 'me/share-account');
      loadError = '';
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else loadError = a.message;
    }
  }
  onMount(load);

  async function save(e: SubmitEvent) {
    e.preventDefault();
    const had = account?.user;
    busy = true;
    error = '';
    try {
      await api('PUT', 'me/share-account/password', { password });
      password = '';
      await load();
      toast(had ? 'Changed your share password' : `Created your share account, ${account?.user}`);
      // An admin's list of share users has a new entry.
      if (!had && ui.data) refresh();
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else error = a.message;
    }
    busy = false;
  }
</script>

{#if loadError}
  <div class="notice"><strong>Your share account could not be read.</strong><span>{loadError}</span></div>
{:else if account}
  <section class="account">
    {#if account.user}
      <p class="lead">You sign in to shares as <b class="path">{account.user}</b>.</p>
      <form class="inline-form" onsubmit={save}>
        <label class="field"><span>New password</span>
          <input bind:value={password} type="password" autocomplete="new-password" required minlength="8" />
        </label>
        <button class="btn primary" type="submit" disabled={busy}>Change my password</button>
      </form>
      <p class="error" role="alert">{error}</p>
      <p class="muted small">Nobody can read your password here, only replace it. After a change, every device that connects as {account.user} needs the new one.</p>
    {:else if account.blocked}
      <div class="notice"><strong>You have no share account yet.</strong><span>{account.blocked}</span></div>
    {:else}
      <p class="lead">You have no share account yet. Choose a password and one is made for you, named <b class="path">{account.suggested}</b>.</p>
      <form class="inline-form" onsubmit={save}>
        <label class="field"><span>Share password</span>
          <input bind:value={password} type="password" autocomplete="new-password" required minlength="8" />
        </label>
        <button class="btn primary" type="submit" disabled={busy}>Create my share account</button>
      </form>
      <p class="error" role="alert">{error}</p>
    {/if}
  </section>

  {#if account.user}
    <section class="account">
      <h2>Shares you can open</h2>
      {#if account.shares?.length}
        <div class="rows">
          {#each account.shares as s (s.name)}
            <div class="row">
              <div class="who"><b>{s.name}</b>
                <small>{s.access === 'write' ? 'Read and write' : 'Read only'}{s.comment ? `. ${s.comment}` : ''}</small>
              </div>
              <span class="path">\\{account.host}\{s.name}</span>
            </div>
          {/each}
        </div>
        <p class="muted small">In Windows, type the address into File Explorer's address bar. On a Mac or a phone, write it as <span class="path keep">smb://{account.host}/{account.shares[0].name}</span>. Sign in as {account.user}.</p>
      {:else}
        <p class="muted">No share lists you yet. Ask whoever runs this server to add {account.user} to a share.</p>
      {/if}
    </section>
  {/if}
{/if}
