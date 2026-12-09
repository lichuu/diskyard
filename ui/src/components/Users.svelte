<script lang="ts">
  import { api, asApiError } from '../lib/api';
  import { canChange, confirm, fail, refresh, toast, ui } from '../lib/store.svelte';
  import { ago } from '../lib/format';
  import { list } from '../lib/summary';
  import type { User, View } from '../lib/types';
  import Modal from './Modal.svelte';
  import ShareAccount from './ShareAccount.svelte';

  let { data }: { data: View } = $props();

  let name = $state('');
  let password = $state('');
  let error = $state('');

  // The share user whose password is being changed, if any.
  let changing = $state<string | null>(null);
  let newPassword = $state('');
  let changeError = $state('');

  // With single sign-on, a share user can belong to a person, who then sets
  // its password themselves. The user being linked, if any.
  const people = $derived(!!ui.session?.methods?.oidc);
  const provider = $derived(ui.session?.methods?.oidcName || 'single sign-on');
  let linking = $state<string | null>(null);
  let email = $state('');
  let linkError = $state('');

  const owner = (u: User) =>
    !u.person ? ''
    : !u.person.signedIn ? `Waiting for ${u.person.email} to sign in`
    : `Belongs to ${u.person.email}${u.person.lastSeen ? `, signed in ${ago(u.person.lastSeen)}` : ''}`;

  function openLink(who: string) {
    email = '';
    linkError = '';
    linking = who;
  }

  async function link(e: SubmitEvent) {
    e.preventDefault();
    const who = linking!;
    try {
      await api('PUT', `users/${encodeURIComponent(who)}/person`, { email: email.trim() });
      linking = null;
      toast(`Linked ${who} to ${email.trim()}`);
      refresh();
    } catch (err) {
      const a = asApiError(err);
      if (a.status === 401) {
        linking = null;
        fail(a);
      } else linkError = a.message;
    }
  }

  async function unlink(u: User) {
    const ok = await confirm(
      `Unlink ${u.name} from ${u.person!.email}?`,
      'They can no longer change this password themselves. The share user and its password stay as they are.',
      'Unlink',
    );
    if (!ok) return;
    try {
      await api('DELETE', `users/${encodeURIComponent(u.name)}/person`);
      toast(`Unlinked ${u.name}`);
    } catch (err) {
      fail(err);
    }
    refresh();
  }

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
              <small>diskyard only manages lowercase names, so this account is shown and left alone.</small>
            </div>
          {:else}
            <div class="who"><b>{u.name}</b>
              <small>{used.length ? `Listed on ${list(used)}` : 'Not on any share yet'}</small>
              {#if u.person}<small>{owner(u)}</small>{/if}
            </div>
            {#if canChange()}
              <div class="acts">
                {#if u.person}
                  <button class="btn" type="button" onclick={() => unlink(u)}>Unlink</button>
                {:else if people}
                  <button class="btn" type="button" onclick={() => openLink(u.name)}>Link to a person</button>
                {/if}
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

{#if ui.session?.person}
  <section class="section own">
    <h2>Your own share account</h2>
    <ShareAccount />
  </section>
{/if}

{#if linking}
  <Modal kind="confirm" label={`Link ${linking} to a person`} onclose={() => (linking = null)}>
    <form onsubmit={link}>
      <h2>Link {linking} to a person</h2>
      <p>The person with this email at {provider} can then sign in to diskyard and set this share user's password themselves. Nothing else about the share user changes.</p>
      <label class="field"><span>Their email at {provider}</span>
        <input bind:value={email} type="email" autocomplete="off" spellcheck="false" required />
      </label>
      <p class="error" role="alert">{linkError}</p>
      <div class="foot">
        <button class="btn" type="button" onclick={() => (linking = null)}>Cancel</button>
        <button class="btn primary" type="submit">Link</button>
      </div>
    </form>
  </Modal>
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
