<script lang="ts">
  import { api, asApiError } from '../lib/api';
  import { canChange, confirm, fail, refresh, toast } from '../lib/store.svelte';
  import { list } from '../lib/summary';
  import type { User, View } from '../lib/types';
  import Modal from './Modal.svelte';

  let { data }: { data: View } = $props();

  let name = $state('');
  let password = $state('');
  let error = $state('');

  // The share user whose password is being changed, if any.
  let changing = $state<string | null>(null);
  let newPassword = $state('');
  let changeError = $state('');

  // The server refuses to delete a user listed on any share, SMB on or off; say the same here.
  const listedOn = (u: User) => data.shares.filter((s) => s.smb.users && u.name in s.smb.users).map((s) => s.name);

  async function add(e: SubmitEvent) {
    e.preventDefault();
    error = '';
    const who = name.trim();
    try {
      await api('POST', 'users', { name: who, password });
      toast(`Added user ${who}`);
      name = '';
      password = '';
      refresh();
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) fail(a);
      else error = a.message;
    }
  }

  async function remove(u: User) {
    const ok = await confirm(
      `Delete user ${u.name}?`,
      u.managed
        ? 'Their share password and their account on this server are removed.'
        : 'Their share password is removed. Their account on this server existed before diskyard and is left alone.',
      'Delete user',
    );
    if (!ok) return;
    try {
      await api('DELETE', `users/${encodeURIComponent(u.name)}`);
      toast(`Deleted user ${u.name}`);
    } catch (err) {
      fail(err);
    }
    refresh();
  }

  function openChange(who: string) {
    newPassword = '';
    changeError = '';
    changing = who;
  }

  async function change(e: SubmitEvent) {
    e.preventDefault();
    const who = changing!;
    try {
      await api('PUT', `users/${encodeURIComponent(who)}/password`, { password: newPassword });
      changing = null;
      toast(`Changed the password for ${who}`);
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        changing = null;
        fail(a);
      } else changeError = a.message;
    }
  }
</script>

<div class="heading">
  <div>
    <h1>Share users</h1>
    <p>Accounts for signing in to SMB shares. They cannot sign in to diskyard or to the server.</p>
  </div>
</div>

{#if data.users === null && data.status && !data.status.samba.installed}
  <div class="empty">
    <h3>Samba is not installed</h3>
    <p class="muted">Share users are for SMB shares. Install Samba to add them.</p>
  </div>
{:else if data.users === null}
  <div class="notice"><strong>Share users could not be read.</strong><span>{data.usersError}</span></div>
{:else}
  {#if canChange()}
  <form class="inline-form" onsubmit={add}>
    <label class="field"><span>Name</span>
      <input bind:value={name} type="text" autocomplete="off" spellcheck="false" required maxlength="32" placeholder="scanner" />
    </label>
    <label class="field"><span>Password</span>
      <input bind:value={password} type="password" autocomplete="new-password" required minlength="8" />
    </label>
    <button class="btn primary" type="submit">Add user</button>
  </form>
  <p class="error" role="alert">{error}</p>
  {/if}

  {#if data.users.length}
    <div class="rows">
      {#each data.users as u (u.name)}
        {@const used = listedOn(u)}
        <div class="row">
          {#if u.unsupported}
            <div class="who"><b>{u.name}</b>
              <small>Samba has this account, but diskyard only manages lowercase names, so it is shown and left alone.</small>
            </div>
          {:else}
            <div class="who"><b>{u.name}</b>
              <small>{used.length ? `Listed on ${list(used)}` : 'Not on any share yet'}</small>
            </div>
            {#if canChange()}
              <div class="acts">
                <button class="btn" type="button" onclick={() => openChange(u.name)}>Change password</button>
                <button class="btn danger" type="button" onclick={() => remove(u)}>Delete</button>
              </div>
            {/if}
          {/if}
        </div>
      {/each}
    </div>
  {:else}
    <p class="muted">No users yet. Add one above, then give them access from a share.</p>
  {/if}
{/if}

{#if changing}
  <Modal kind="confirm" label={`New password for ${changing}`} onclose={() => (changing = null)}>
    <form onsubmit={change}>
      <h2>New password for {changing}</h2>
      <p>Devices that connect as this user need the new password from now on.</p>
      <label class="field"><span>New password</span>
        <input bind:value={newPassword} type="password" autocomplete="new-password" required minlength="8" />
      </label>
      <p class="error" role="alert">{changeError}</p>
      <div class="foot">
        <button class="btn" type="button" onclick={() => (changing = null)}>Cancel</button>
        <button class="btn primary" type="submit">Change password</button>
      </div>
    </form>
  </Modal>
{/if}
