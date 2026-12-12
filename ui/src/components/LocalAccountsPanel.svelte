<script lang="ts">
  import { api, apiErr } from '../lib/client';
  import {
    accountStatusInfo,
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
    toast.ok(`Local account "${createdName}" created.`);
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
          ? 'Your open sessions will immediately become read-only viewer sessions, and you will lose administrator access until another admin restores it.'
          : `Open sessions for "${account.name}" will immediately become read-only viewer sessions.`
        : `Open sessions for "${account.name}" will immediately gain full administrator access.`;
    const ok = await confirmAction({
      title,
      message,
      confirmLabel: nextRole === 'viewer' ? 'Make Viewer' : 'Make Admin',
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
      title: `Reset password for "${account.name}"?`,
      message: self
        ? 'Your other sessions and connected assistants approved by this account will be disconnected. This browser session will stay signed in.'
        : `"${account.name}" will be signed out everywhere and any connected assistants it approved will be disconnected.`,
      confirmLabel: 'Reset Password',
      danger: true,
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
    toast.ok(`Password reset for "${account.name}".`);
    await onChanged?.();
  }

  async function deleteAccount(account: Account) {
    const self = isCurrentAccount(account, session);
    const ok = await confirmAction({
      title: `Delete local account "${account.name}"?`,
      message: self
        ? 'This removes your own local account, signs you out immediately, and disconnects any assistants you approved.'
        : `This removes "${account.name}", signs out all of its sessions, and disconnects any assistants it approved.`,
      confirmLabel: 'Delete Account',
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
    toast.ok(`Deleted local account "${account.name}".`);
    await onChanged?.();
  }
</script>

<div class="stack">
  {#if session?.passwordDisabled}
    <div class="notice" style="margin: 0; border-color: var(--warn); color: var(--warn); font-size: 12.5px;">
      Local password sign-in is currently turned off (SSO-only mode in <strong>General → Single Sign-On</strong>).
      Local accounts remain stored and can still be managed here.
    </div>
  {/if}

  <div class="grid-2">
    <div class="card stack">
      <div class="between">
        <h2 style="margin: 0;">Local Console Accounts ({accounts.length})</h2>
        {#if loading}<span class="muted" style="font-size: 12px;">Loading…</span>{/if}
      </div>

      {#if !loading && accounts.length === 0}
        <p class="muted" style="margin: 0;">No local console accounts configured.</p>
      {:else}
        <div class="table-wrap">
          <table class="cards">
            <thead>
              <tr>
                <th>Account</th>
                <th>Role</th>
                <th>Status</th>
                <th>Updated</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              {#each accounts as acc (acc.name)}
                {@const status = accountStatusInfo(acc, accounts, session, hasSSOAdminRule)}
                {@const lastAdmin = isLastProtectedAdmin(acc, accounts, hasSSOAdminRule)}
                {@const isBusy = busyAccount === acc.name}
                <tr>
                  <td>
                    <strong>{acc.name}</strong>
                    {#if isCurrentAccount(acc, session)}
                      <span class="badge ok" style="margin-left: 6px;">you</span>
                    {/if}
                  </td>
                  <td data-label="Role">
                    <span class="badge {acc.role === 'admin' ? 'ok' : ''}">{acc.role}</span>
                  </td>
                  <td data-label="Status">
                    <span class="badge {status.tone}">{status.label}</span>
                    {#if status.note}
                      <span class="muted cell-note" style="font-size: 12px;">{status.note}</span>
                    {/if}
                  </td>
                  <td data-label="Updated" class="muted" style="font-size: 12px;">
                    {formatShortTimestamp(acc.updatedAt || acc.createdAt)}
                  </td>
                  <td class="actions">
                    <button
                      type="button"
                      class="btn sm"
                      disabled={isBusy || (lastAdmin && acc.role === 'admin')}
                      title={lastAdmin ? 'Create another admin or an SSO admin rule first' : undefined}
                      onclick={() => toggleRole(acc)}
                    >
                      {acc.role === 'admin' ? 'Make Viewer' : 'Make Admin'}
                    </button>
                    <button
                      type="button"
                      class="btn sm"
                      disabled={isBusy}
                      onclick={() => (resetTarget === acc.name ? closeReset() : openReset(acc.name))}
                    >
                      {resetTarget === acc.name ? 'Cancel Reset' : 'Reset Password'}
                    </button>
                    <button
                      type="button"
                      class="btn danger sm"
                      disabled={isBusy || lastAdmin}
                      title={lastAdmin ? 'Cannot delete the last admin account' : undefined}
                      onclick={() => deleteAccount(acc)}
                    >
                      Delete
                    </button>
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}

      {#if resetTarget}
        {@const targetAcc = accounts.find((a) => a.name === resetTarget)}
        {#if targetAcc}
          <form
            class="card stack"
            style="background: var(--bg); gap: 10px;"
            onsubmit={(e) => submitResetPassword(e, targetAcc)}
          >
            <div class="between">
              <strong style="font-size: 13px;">Reset Password for <code>{targetAcc.name}</code></strong>
              <button type="button" class="btn sm" onclick={() => void closeReset(false)} disabled={busyAccount === targetAcc.name}>
                Cancel
              </button>
            </div>
            {#if resetErr}<div class="notice bad" style="margin: 0;">{resetErr}</div>{/if}
            <div class="grid-2">
              <label class="field">
                New Password (8+ characters)
                <input
                  type="password"
                  bind:value={resetPassword}
                  minlength="8"
                  maxlength="256"
                  autocomplete="new-password"
                  required
                  disabled={busyAccount === targetAcc.name}
                />
              </label>
              <label class="field">
                Confirm New Password
                <input
                  type="password"
                  bind:value={resetPasswordConfirm}
                  minlength="8"
                  maxlength="256"
                  autocomplete="new-password"
                  required
                  disabled={busyAccount === targetAcc.name}
                />
              </label>
            </div>
            <div class="row">
              <button class="btn primary sm" type="submit" disabled={busyAccount === targetAcc.name}>
                {busyAccount === targetAcc.name ? 'Resetting…' : 'Set New Password'}
              </button>
              <span class="muted" style="font-size: 12px;">
                Signs out active sessions and disconnects assistants approved by this account.
              </span>
            </div>
          </form>
        {/if}
      {/if}
    </div>

    <form class="card stack" onsubmit={createAccount}>
      <h2 style="margin: 0;">New Local Account</h2>
      {#if createErr}<div class="notice bad" style="margin: 0;">{createErr}</div>{/if}
      <label class="field">
        Account Name
        <input
          type="text"
          bind:value={newName}
          placeholder="ops-viewer"
          maxlength="32"
          autocomplete="off"
          autocapitalize="none"
          spellcheck="false"
          required
          disabled={creating}
        />
      </label>
      <label class="field">
        Role
        <select bind:value={newRole} disabled={creating}>
          <option value="viewer">Viewer (read-only console)</option>
          <option value="admin">Admin (full administration)</option>
        </select>
      </label>
      <label class="field">
        Password (8+ characters)
        <input
          type="password"
          bind:value={newPassword}
          minlength="8"
          maxlength="256"
          autocomplete="new-password"
          required
          disabled={creating}
        />
      </label>
      <label class="field">
        Confirm Password
        <input
          type="password"
          bind:value={newPasswordConfirm}
          minlength="8"
          maxlength="256"
          autocomplete="new-password"
          required
          disabled={creating}
        />
      </label>
      <div>
        <button class="btn primary" type="submit" disabled={creating}>
          {creating ? 'Creating…' : 'Create Account'}
        </button>
      </div>
    </form>
  </div>
</div>
