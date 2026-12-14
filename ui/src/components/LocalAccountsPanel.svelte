<script lang="ts">
  import { api, apiErr } from '../lib/client';
  import {
    buildCreateAccountPayload,
    buildResetAccountPasswordPayload,
    buildUpdateAccountRolePayload,
    formatShortTimestamp,
    isCurrentAccount,
    isLastProtectedAdmin,
    type Account,
    type AccountRole,
    type SessionInfo,
  } from '../lib/accounts';
  import { clearDirty, confirmDiscard, setDirty } from '../lib/dirty.svelte';
  import { confirmAction, toast } from '../lib/ui.svelte';
  import MoreMenu from './MoreMenu.svelte';

  let {
    accounts = [],
    session = null,
    hasSSOAdminRule = false,
    loading = false,
    onChanged,
  }: {
    accounts?: Account[];
    session?: SessionInfo | null;
    hasSSOAdminRule?: boolean;
    loading?: boolean;
    onChanged?: () => void | Promise<void>;
  } = $props();

  // Create account form
  let newName = $state('');
  let newRole = $state<AccountRole>('viewer');
  let newPassword = $state('');
  let newPasswordConfirm = $state('');
  let creating = $state(false);
  let createErr = $state('');
  let createOpen = $state(false);

  // Per-account reset password state
  let resetTarget = $state<string | null>(null);
  let resetPassword = $state('');
  let resetPasswordConfirm = $state('');
  let resetErr = $state('');
  let busyAccount = $state<string | null>(null);

  async function openReset(name: string) {
    if (resetTarget && resetTarget !== name && !(await confirmDiscard(['account-reset-password']))) return;
    resetTarget = name;
    resetPassword = '';
    resetPasswordConfirm = '';
    resetErr = '';
  }

  async function closeReset(force = false) {
    if (!force && !(await confirmDiscard(['account-reset-password']))) return;
    resetTarget = null;
    resetPassword = '';
    resetPasswordConfirm = '';
    resetErr = '';
  }

  $effect(() => {
    setDirty(
      'account-create',
      newName.trim().length > 0 || newPassword.length > 0 || newPasswordConfirm.length > 0,
      'the new local account',
    );
    setDirty(
      'account-reset-password',
      Boolean(resetTarget) && (resetPassword.length > 0 || resetPasswordConfirm.length > 0),
      'the account password reset',
    );
    return () => {
      clearDirty('account-create');
      clearDirty('account-reset-password');
    };
  });

  async function createAccount(e: SubmitEvent) {
    e.preventDefault();
    createErr = '';
    const built = buildCreateAccountPayload({
      name: newName,
      role: newRole,
      password: newPassword,
      confirmPassword: newPasswordConfirm,
    });
    if (!built.ok) {
      createErr = built.error;
      return;
    }
    creating = true;
    const res = await api.POST('/api/v1/accounts', { body: built.body });
    creating = false;
    if (res.error) {
      createErr = apiErr(res.error);
      toast.err(createErr);
      return;
    }
    const createdName = res.data?.name ?? built.body.name;
    newName = '';
    newRole = 'viewer';
    newPassword = '';
    newPasswordConfirm = '';
    createOpen = false;
    toast.ok(`Account "${createdName}" created.`);
    await onChanged?.();
  }

  async function toggleRole(account: Account) {
    const nextRole: AccountRole = account.role === 'admin' ? 'viewer' : 'admin';
    const built = buildUpdateAccountRolePayload(nextRole);
    if (!built.ok) {
      toast.err(built.error);
      return;
    }
    const self = isCurrentAccount(account, session);
    const title = `Change "${account.name}" to ${nextRole}?`;
    const message =
      nextRole === 'viewer'
        ? self
          ? 'You can only look from now on, until another admin changes you back.'
          : `"${account.name}" can only look from now on.`
        : `"${account.name}" can change everything from now on.`;
    const ok = await confirmAction({
      title,
      message,
      confirmLabel: nextRole === 'viewer' ? 'Make viewer' : 'Make admin',
      danger: nextRole === 'viewer' && self,
    });
    if (!ok) return;

    busyAccount = account.name;
    const res = await api.PUT('/api/v1/accounts/{name}', {
      params: { path: { name: account.name } },
      body: built.body,
    });
    busyAccount = null;
    if (res.error) {
      toast.err(apiErr(res.error));
      return;
    }
    toast.ok(`Updated "${account.name}" role to ${nextRole}.`);
    await onChanged?.();
  }

  async function submitResetPassword(e: SubmitEvent, account: Account) {
    e.preventDefault();
    resetErr = '';
    const built = buildResetAccountPasswordPayload({
      password: resetPassword,
      confirmPassword: resetPasswordConfirm,
    });
    if (!built.ok) {
      resetErr = built.error;
      return;
    }
    const self = isCurrentAccount(account, session);
    const ok = await confirmAction({
      title: `Set a new password for "${account.name}"?`,
      message: self
        ? 'Your other devices and the assistants you approved are signed out. This browser stays signed in.'
        : `"${account.name}" is signed out everywhere, and the assistants it approved are disconnected.`,
      confirmLabel: 'Set password',
    });
    if (!ok) return;

    busyAccount = account.name;
    const res = await api.PUT('/api/v1/accounts/{name}/password', {
      params: { path: { name: account.name } },
      body: built.body,
    });
    busyAccount = null;
    if (res.error) {
      resetErr = apiErr(res.error);
      toast.err(resetErr);
      return;
    }
    void closeReset(true);
    toast.ok(`New password set for "${account.name}".`);
    await onChanged?.();
  }

  async function deleteAccount(account: Account) {
    const self = isCurrentAccount(account, session);
    const ok = await confirmAction({
      title: `Delete the account "${account.name}"?`,
      message: self
        ? 'You are signed out at once, and the assistants you approved are disconnected.'
        : `"${account.name}" is signed out everywhere, and the assistants it approved are disconnected.`,
      confirmLabel: 'Delete account',
      danger: true,
    });
    if (!ok) return;

    busyAccount = account.name;
    const res = await api.DELETE('/api/v1/accounts/{name}', {
      params: { path: { name: account.name } },
    });
    busyAccount = null;
    if (res.error) {
      toast.err(apiErr(res.error));
      return;
    }
    if (resetTarget === account.name) void closeReset(true);
    toast.ok(`Deleted "${account.name}".`);
    await onChanged?.();
  }

  function accountActions(acc: Account) {
    const lastAdmin = isLastProtectedAdmin(acc, accounts, hasSSOAdminRule);
    const acts = [];
    if (acc.role === 'admin') {
      if (!lastAdmin) acts.push({ id: 'role', label: 'Make viewer', hint: 'Can look, never change' });
    } else {
      acts.push({ id: 'role', label: 'Make admin', hint: 'Can change everything' });
    }
    if (!lastAdmin) acts.push({ id: 'delete', label: 'Delete', hint: 'Remove it and sign it out', danger: true });
    return acts;
  }

  function onAccountAction(acc: Account, id: string) {
    if (id === 'role') void toggleRole(acc);
    else if (id === 'delete') void deleteAccount(acc);
  }

  async function closeCreate() {
    if (!(await confirmDiscard(['account-create']))) return;
    newName = '';
    newRole = 'viewer';
    newPassword = '';
    newPasswordConfirm = '';
    createErr = '';
    createOpen = false;
  }
</script>

<div class="stack">
  <div class="page-head">
    <h2>People</h2>
    {#if !createOpen}<button class="btn primary" type="button" onclick={() => (createOpen = true)}>New account</button>{/if}
  </div>

  {#if session?.passwordDisabled}
    <div class="notice warn-note">Password sign-in is off. Only single sign-on works right now.</div>
  {/if}

  {#if createOpen}
    <form class="card stack panel" onsubmit={createAccount}>
      <div class="card-top">
        <h2>New account</h2>
        <button class="btn sm" type="button" onclick={closeCreate} disabled={creating}>Cancel</button>
      </div>
      {#if createErr}<div class="notice bad flat">{createErr}</div>{/if}
      <label class="field">
        Name
        <input type="text" bind:value={newName} placeholder="family" maxlength="32" autocomplete="off" autocapitalize="none" spellcheck="false" required disabled={creating} />
      </label>
      <fieldset class="bare">
        <legend class="field-title">They can</legend>
        <div class="choices">
          <label class="choice" class:picked={newRole === 'viewer'}>
            <input type="radio" name="new-role" value="viewer" bind:group={newRole} disabled={creating} />
            <span>Look <span class="muted small block">Viewer: sees everything, changes nothing</span></span>
          </label>
          <label class="choice" class:picked={newRole === 'admin'}>
            <input type="radio" name="new-role" value="admin" bind:group={newRole} disabled={creating} />
            <span>Change everything <span class="muted small block">Admin</span></span>
          </label>
        </div>
      </fieldset>
      <div class="grid-2">
        <label class="field">
          <span>Password <span class="muted small">8 or more characters</span></span>
          <input type="password" bind:value={newPassword} minlength="8" maxlength="256" autocomplete="new-password" required disabled={creating} />
        </label>
        <label class="field">
          Confirm password
          <input type="password" bind:value={newPasswordConfirm} minlength="8" maxlength="256" autocomplete="new-password" required disabled={creating} />
        </label>
      </div>
      <div><button class="btn primary" type="submit" disabled={creating}>{creating ? 'Creating…' : 'Create account'}</button></div>
    </form>
  {/if}

  {#if loading && accounts.length === 0}
    <p class="muted flat">Loading…</p>
  {:else if accounts.length === 0}
    {#if !createOpen}
      <div class="card empty">
        <strong>No accounts yet</strong>
        <span class="muted">Add one for each person who uses this console.</span>
      </div>
    {/if}
  {:else}
    <ul class="cards-grid">
      {#each accounts as acc (acc.name)}
        {@const lastAdmin = isLastProtectedAdmin(acc, accounts, hasSSOAdminRule)}
        {@const isBusy = busyAccount === acc.name}
        {@const self = isCurrentAccount(acc, session)}
        <li class="card" data-account={acc.name}>
          <div class="card-top">
            <span class="card-title">{acc.name}{#if self}<span class="muted small you">you</span>{/if}</span>
            <span class="badge state {acc.role === 'admin' ? 'on' : ''}">{acc.role === 'admin' ? 'Admin' : 'Viewer'}</span>
          </div>
          <span class="muted small">{lastAdmin ? 'The last admin, so it cannot be removed. ' : ''}Changed {formatShortTimestamp(acc.updatedAt || acc.createdAt)}</span>

          {#if resetTarget === acc.name}
            <form class="stack" onsubmit={(e) => submitResetPassword(e, acc)}>
              {#if resetErr}<div class="notice bad flat">{resetErr}</div>{/if}
              <div class="grid-2">
                <label class="field">
                  <span>New password <span class="muted small">8 or more characters</span></span>
                  <input type="password" bind:value={resetPassword} minlength="8" maxlength="256" autocomplete="new-password" required disabled={isBusy} />
                </label>
                <label class="field">
                  Confirm new password
                  <input type="password" bind:value={resetPasswordConfirm} minlength="8" maxlength="256" autocomplete="new-password" required disabled={isBusy} />
                </label>
              </div>
              <div class="card-acts">
                <button class="btn primary" type="submit" disabled={isBusy}>{isBusy ? 'Saving…' : 'Save password'}</button>
                <button class="btn" type="button" onclick={() => void closeReset(false)} disabled={isBusy}>Cancel</button>
              </div>
            </form>
          {:else}
            <div class="card-acts">
              <button class="btn primary" type="button" disabled={isBusy} onclick={() => openReset(acc.name)}>Set password</button>
              <MoreMenu actions={accountActions(acc)} disabled={isBusy} onPick={(id) => onAccountAction(acc, id)} />
            </div>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
</div>

<style>
  .flat { margin: 0; }
  .block { display: block; }
  .bare { border: 0; margin: 0; padding: 0; min-width: 0; }
  .you { margin-left: 8px; font-weight: 400; }
  .warn-note { border-color: var(--warn); color: var(--warn); margin: 0; }
</style>
